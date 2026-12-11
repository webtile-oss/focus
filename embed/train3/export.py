"""Export the student in the run-2 export format (guardd-gomlx-encoder-v1), loadable by
LocalStudentEncoder in embed/eval/focus_eval.py and so by eval/mteb_run.py --model-kind student.

Directory contents: model.safetensors (fp32, text backbone only: no vision or audio tower and no
teacher heads), config.json (EmbeddingGemma2Model with vision_config and audio_config null),
tokenizer files, export_meta.json (mean pooling, L2 norm, no final linear, no custom code).
The export is reloaded with plain AutoModel.from_pretrained, as LocalStudentEncoder does, and the
probe embeddings must match the in-memory model.
"""

from __future__ import annotations

import copy
import datetime as dt
import json
from pathlib import Path
from typing import Any

import torch
import torch.nn.functional as F

from train3 import modeling

EXPORT_FORMAT = "guardd-gomlx-encoder-v1"
PROBES = [
    "parse command line flags and return error",
    "module.go function ParseFlags\nfunc ParseFlags(args []string) error\n\n{\n\treturn nil\n}",
]
RELOAD_TOLERANCE = (
    1e-4  # fp32 on both sides; run 2 allowed 1e-2 because it compared bf16 on CUDA
)


def _probe(model: Any, tokenizer: Any, device: torch.device) -> torch.Tensor:
    model.eval()
    with torch.inference_mode():
        enc = modeling.tokenize(tokenizer, PROBES, 128)
        return F.normalize(
            modeling.encode_pooled(model, enc, device, bf16=False), dim=-1
        ).cpu()


def export_config(model: Any) -> Any:
    cfg = copy.deepcopy(model.config)
    cfg.vision_config = None
    cfg.audio_config = None
    cfg.architectures = ["EmbeddingGemma2Model"]
    return cfg


def save_weights(state: dict[str, torch.Tensor], path: Path) -> None:
    from safetensors.torch import save_file

    save_file(
        {k: v.detach().cpu().float().contiguous() for k, v in state.items()},
        str(path),
        metadata={"format": "pt"},
    )


def build_meta(
    model: Any, mrl_dims: list[int], extra: dict[str, Any]
) -> dict[str, Any]:
    tc = model.config.text_config
    meta = {
        "format": EXPORT_FORMAT,
        "exported_at": dt.datetime.now(dt.UTC).isoformat(timespec="seconds"),
        "student_base_repo": modeling.STUDENT_REPO,
        "student_base_sha": modeling.STUDENT_REVISION,
        "architecture": "EmbeddingGemma2Model",
        "weights_file": "model.safetensors",
        "weights_dtype": "float32",
        "tokenizer_file": "tokenizer.json",
        "pooling": "mean",
        "normalize": "l2",
        "final_linear": None,
        "custom_code": False,
        "teacher_heads_exported": False,
        "hidden_size": int(tc.hidden_size),
        "embedding_dim": int(tc.embedding_dim),
        "num_hidden_layers": int(tc.num_hidden_layers),
        "vocab_size": int(tc.vocab_size),
        "mrl_dims": list(mrl_dims),
    }
    meta.update(extra)
    return meta


def verify_export(export_dir: Path, reference: torch.Tensor) -> float:
    """Reload like LocalStudentEncoder (no config edits) and compare probe embeddings."""
    from transformers import AutoModel, AutoTokenizer

    tok = AutoTokenizer.from_pretrained(
        str(export_dir), trust_remote_code=False, local_files_only=True
    )
    mdl = AutoModel.from_pretrained(
        str(export_dir),
        dtype=torch.float32,
        trust_remote_code=False,
        use_kernels=False,
        local_files_only=True,
    )
    if (
        getattr(mdl, "vision_tower", None) is not None
        or getattr(mdl, "audio_tower", None) is not None
    ):
        raise RuntimeError(f"{export_dir}: reloaded model has a vision or audio tower")
    post = _probe(mdl, tok, torch.device("cpu"))
    max_diff = float((reference - post).abs().max())
    if not torch.isfinite(post).all() or max_diff > RELOAD_TOLERANCE:
        raise RuntimeError(
            f"export reload verification failed for {export_dir}: max_diff={max_diff}"
        )
    return max_diff


def export_student(
    model: Any,
    tokenizer: Any,
    export_dir: Path,
    mrl_dims: list[int],
    extra_meta: dict[str, Any],
) -> dict[str, Any]:
    """Write the export and verify it. `model` is the student only; teacher heads live outside it
    and are never written."""
    export_dir.mkdir(parents=True, exist_ok=True)
    device = next(model.parameters()).device
    was_training = model.training
    reference = _probe(model, tokenizer, device)
    save_weights(model.state_dict(), export_dir / "model.safetensors")
    export_config(model).save_pretrained(str(export_dir))
    tokenizer.save_pretrained(str(export_dir))
    meta = build_meta(model, mrl_dims, extra_meta)
    meta["export_reload_max_abs_diff"] = verify_export(export_dir, reference)
    meta["safetensors_bytes"] = (export_dir / "model.safetensors").stat().st_size
    (export_dir / "export_meta.json").write_text(
        json.dumps(meta, indent=2, sort_keys=True) + "\n", encoding="utf-8"
    )
    if was_training:
        model.train()
    return meta
