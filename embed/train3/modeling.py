"""Student encoder: the google/embeddinggemma-2 text backbone, loaded like HubDenseEncoder in
embed/eval/focus_eval.py (AutoConfig with vision_config=None and audio_config=None, AutoModel,
mean pooling over the attention mask). The 512-to-768 embedding projection is part of the text
model, so the pooled output is the 768-dimensional embedding. Callers L2-normalise.
"""

from __future__ import annotations

import contextlib
import sys
from collections.abc import Iterator
from pathlib import Path
from typing import Any

EMBED_DIR = Path(__file__).resolve().parent.parent
if str(EMBED_DIR) not in sys.path:
    sys.path.insert(0, str(EMBED_DIR))

STUDENT_REPO = "google/embeddinggemma-2"
STUDENT_REVISION = "f9972ac22e696a105c482202646979e33e4b5a1e"


def resolve_student_dir(model_path: str | None) -> Path:
    """Local directory of the student weights: `model_path`, or the pinned Hub snapshot."""
    if model_path:
        return Path(model_path)
    import common

    sha = common.locked_sha("models", STUDENT_REPO)
    if sha != STUDENT_REVISION:
        raise RuntimeError(
            f"models.lock.json pins {STUDENT_REPO} at {sha}, trainer expects {STUDENT_REVISION}"
        )
    return common.local_model_snapshot(
        STUDENT_REPO, revision=STUDENT_REVISION, offline=True
    )


def load_student(model_dir: Path, device: Any) -> tuple[Any, Any]:
    """Load the text-only student in fp32 (master weights) and its tokenizer."""
    import torch
    from transformers import AutoConfig, AutoModel, AutoTokenizer

    cfg = AutoConfig.from_pretrained(
        str(model_dir), trust_remote_code=False, local_files_only=True
    )
    cfg.vision_config = None
    cfg.audio_config = None
    model = AutoModel.from_pretrained(
        str(model_dir),
        config=cfg,
        dtype=torch.float32,
        trust_remote_code=False,
        use_kernels=False,
        local_files_only=True,
    ).to(device)
    tokenizer = AutoTokenizer.from_pretrained(
        str(model_dir), trust_remote_code=False, local_files_only=True
    )
    return model, tokenizer


def embedding_dim(model: Any) -> int:
    return int(model.config.text_config.embedding_dim)


def enable_gradient_checkpointing(model: Any) -> None:
    ckpt_kwargs = {"use_reentrant": False}
    if hasattr(model, "activation_checkpointing_enable"):
        model.activation_checkpointing_enable(
            activation_checkpointing_kwargs=ckpt_kwargs
        )
    else:
        model.gradient_checkpointing_enable(gradient_checkpointing_kwargs=ckpt_kwargs)


def mean_pool(hidden: Any, attention_mask: Any) -> Any:
    mask = attention_mask.unsqueeze(-1).to(hidden.dtype)
    return (hidden * mask).sum(dim=1) / mask.sum(dim=1).clamp(min=1e-6)


@contextlib.contextmanager
def autocast(device: Any, bf16: bool) -> Iterator[None]:
    """bf16 autocast on CUDA only; CPU runs stay fp32. fp16 is never used (model card)."""
    import torch

    with torch.autocast(
        device_type=device.type,
        dtype=torch.bfloat16,
        enabled=bf16 and device.type == "cuda",
    ):
        yield


def prompt_token_count(tokenizer: Any, prompt: str) -> int:
    if not prompt:
        return 0
    return len(tokenizer(prompt, add_special_tokens=False)["input_ids"])


def tokenize(tokenizer: Any, texts: list[str], max_length: int) -> Any:
    return tokenizer(
        texts, padding=True, truncation=True, max_length=max_length, return_tensors="pt"
    )


def encode_pooled(model: Any, enc: Any, device: Any, bf16: bool) -> Any:
    """Mean-pooled embedding in fp32, not normalised. Gradients follow the caller's grad mode."""
    batch = {k: v.to(device) for k, v in enc.items()}
    with autocast(device, bf16):
        hidden = model(
            input_ids=batch["input_ids"], attention_mask=batch["attention_mask"]
        ).last_hidden_state
        pooled = mean_pool(hidden, batch["attention_mask"])
    return pooled.float()
