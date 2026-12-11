"""GradCache (Gao et al., 2021) without the external dependency.

The loss over a large batch needs every embedding at once, but the encoder graph for 512 queries
and their documents does not fit in 10 GB. GradCache splits the step in three:

1. Encode every chunk without a graph and keep only the embeddings, plus each chunk's RNG state.
2. Compute the loss on those embeddings as leaf tensors and backpropagate to the leaves (and to any
   parameters the loss itself owns, such as the teacher heads).
3. Re-encode each chunk with a graph under the same RNG state and backpropagate the cached leaf
   gradient through it. The encoder parameters then hold the same gradient as one full-batch pass.
"""

from __future__ import annotations

import contextlib
from collections.abc import Callable, Iterator, Sequence
from typing import Any

import torch


class RandState:
    """CPU and CUDA RNG state at one point, so a chunk's re-encoding sees the same dropout masks."""

    def __init__(self, device: torch.device) -> None:
        self.device = device
        self.cpu = torch.get_rng_state()
        self.cuda = torch.cuda.get_rng_state(device) if device.type == "cuda" else None

    @contextlib.contextmanager
    def restored(self) -> Iterator[None]:
        devices = [self.device] if self.device.type == "cuda" else []
        with torch.random.fork_rng(devices=devices):
            torch.set_rng_state(self.cpu)
            if self.cuda is not None:
                torch.cuda.set_rng_state(self.cuda, self.device)
            yield


def gradcache_step(
    encode_chunk: Callable[[Any], torch.Tensor],
    chunk_groups: Sequence[Sequence[Any]],
    loss_fn: Callable[[list[torch.Tensor]], tuple[torch.Tensor, Any]],
    device: torch.device,
) -> tuple[torch.Tensor, Any]:
    """Run one GradCache forward/backward. Gradients accumulate into the parameters' .grad.

    chunk_groups: one list of encoder inputs per embedding group (for example queries and
    documents); each group's chunk embeddings are concatenated in order and passed to `loss_fn`
    as one leaf tensor. Returns the detached loss and the auxiliary value from `loss_fn`.
    """
    leaves: list[torch.Tensor] = []
    states: list[list[RandState]] = []
    for group in chunk_groups:
        outs: list[torch.Tensor] = []
        group_states: list[RandState] = []
        for chunk in group:
            group_states.append(RandState(device))
            with torch.no_grad():
                outs.append(encode_chunk(chunk))
        states.append(group_states)
        leaves.append(torch.cat(outs, dim=0).detach().requires_grad_(True))

    loss, aux = loss_fn(leaves)
    if not torch.isfinite(loss):
        raise FloatingPointError(f"non-finite loss {float(loss)}")
    if (
        not loss.requires_grad
    ):  # no active term for this batch: nothing to backpropagate
        return loss.detach(), aux
    loss.backward()

    for group, group_states, leaf in zip(chunk_groups, states, leaves, strict=True):
        if leaf.grad is None:
            continue
        grad = leaf.grad
        offset = 0
        for chunk, state in zip(group, group_states, strict=True):
            with state.restored():
                out = encode_chunk(chunk)
            n = out.size(0)
            torch.autograd.backward(
                out, grad_tensors=grad[offset : offset + n].to(out.dtype)
            )
            offset += n
    return loss.detach(), aux
