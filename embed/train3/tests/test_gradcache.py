"""GradCache must give the same gradients as one plain full-batch backward pass."""

from __future__ import annotations

import copy

import numpy as np
import pytest
import torch

from train3 import gradcache, losses, modeling, shards, tiny

ALL_TERMS = {
    "teacher_embed": 1.0,
    "teacher_kl": 1.0,
    "self_embed": 1.0,
    "self_kl": 1.0,
    "infonce": 1.0,
    "spread": 1.0,
}


def _setup(tiny_model_dir, fixture_data, checkpointing: bool):
    dev = torch.device("cpu")
    data = shards.ShardSet(fixture_data)
    model, tok = modeling.load_student(tiny_model_dir, dev)
    base = copy.deepcopy(model).eval()
    # Perturb the student so it differs from the base and self-distillation has a gradient.
    with torch.no_grad():
        for p in model.parameters():
            p.add_(0.01 * torch.randn_like(p))
    if checkpointing:
        modeling.enable_gradient_checkpointing(model)
    model.train()
    rows = [i for i, r in enumerate(data.pairs) if r.family == "apps"][:5]
    plan = shards.build_batch(
        data, rows, np.random.default_rng(0), negatives_per_query=4
    )
    q_texts = data.texts.get(plan["query_ids"])
    d_texts = data.texts.get(plan["doc_ids"])
    batch = {
        k: torch.from_numpy(plan[k])
        for k in ("cand_cols", "cand_mask", "pos_col", "posmask")
    }
    batch.update(
        {
            k: torch.from_numpy(plan[k])
            for k in ("teacher_q", "teacher_docs", "teacher_scores")
        }
    )
    torch.manual_seed(1)
    heads = {d: torch.nn.Linear(d, 24, bias=False) for d in tiny.TINY_MRL_DIMS}
    return dev, model, base, tok, q_texts, d_texts, batch, heads


def _grads(model, heads):
    out = {
        n: p.grad.detach().clone()
        for n, p in model.named_parameters()
        if p.grad is not None
    }
    out.update({f"head{d}": h.weight.grad.detach().clone() for d, h in heads.items()})
    return out


@pytest.mark.parametrize("checkpointing", [False, True])
def test_gradcache_gradients_equal_full_batch(
    tiny_model_dir, fixture_data, checkpointing
):
    dev, model, base, tok, q_texts, d_texts, batch, heads = _setup(
        tiny_model_dir, fixture_data, checkpointing
    )
    dims = tiny.TINY_MRL_DIMS
    with torch.no_grad():
        base_q = modeling.encode_pooled(
            base, modeling.tokenize(tok, q_texts, 32), dev, False
        )
        base_d = modeling.encode_pooled(
            base, modeling.tokenize(tok, d_texts, 64), dev, False
        )

    def loss_fn(leaves):
        return losses.combined_loss(
            leaves[0],
            leaves[1],
            batch,
            ALL_TERMS,
            dims,
            0.05,
            0.05,
            0.05,
            heads,
            base_q,
            base_d,
        )

    # Plain full batch: one graph over every query and document.
    model.zero_grad(set_to_none=True)
    q = modeling.encode_pooled(model, modeling.tokenize(tok, q_texts, 32), dev, False)
    d = modeling.encode_pooled(model, modeling.tokenize(tok, d_texts, 64), dev, False)
    full_loss, full_parts = loss_fn([q, d])
    full_loss.backward()
    assert set(full_parts) == set(ALL_TERMS)
    full = _grads(model, heads)

    # GradCache with chunks of 2 queries and 3 documents.
    model.zero_grad(set_to_none=True)
    for h in heads.values():
        h.zero_grad(set_to_none=True)
    q_chunks = [
        modeling.tokenize(tok, q_texts[i : i + 2], 32)
        for i in range(0, len(q_texts), 2)
    ]
    d_chunks = [
        modeling.tokenize(tok, d_texts[i : i + 3], 64)
        for i in range(0, len(d_texts), 3)
    ]
    gc_loss, _ = gradcache.gradcache_step(
        lambda enc: modeling.encode_pooled(model, enc, dev, False),
        [q_chunks, d_chunks],
        loss_fn,
        dev,
    )
    cached = _grads(model, heads)

    assert float(gc_loss) == pytest.approx(float(full_loss.detach()), rel=1e-5)
    assert set(cached) == set(full)
    assert len(full) > 50
    # fp32 sums in a different order: allow 1e-4 of each tensor's largest gradient magnitude.
    for name, g in full.items():
        scale = float(g.abs().max())
        assert scale > 0, name
        assert float((cached[name] - g).abs().max()) <= 1e-4 * scale, name
