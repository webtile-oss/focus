"""Trainer configuration and the pre-registered sweep cells S1, S2, S3, S3b (PLAN-RUN3.md section 5.1).

A cell decides which loss terms are active in each stage. A JSON config may change the numeric
weight of an active term, but setting a non-zero weight on a term the cell switches off is an
error, so a run labelled S1 is always the S1 recipe.
"""

from __future__ import annotations

import dataclasses
import hashlib
import json
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any

# Loss terms. Stage A uses all but "spread"; stage B uses "infonce", "spread" and "self_embed".
LOSS_TERMS: tuple[str, ...] = (
    "teacher_embed",  # 1 - cos(W_{t,d} normalize(s[:d]), t), one head per teacher and MRL level
    "teacher_kl",  # KL(teacher score softmax || student score softmax) over the candidate list
    "self_embed",  # 1 - cos(normalize(s[:d]), normalize(b[:d])) against the frozen base, no head
    "self_kl",  # KL(base score softmax || student score softmax) over the candidate list
    "infonce",  # InfoNCE with hard negatives and in-batch negatives
    "spread",  # L_S = mean_{i!=j}(q_i.q_j)^2 + mean_{i!=j}(p_i.p_j)^2
)

CELLS = ("S1", "S2", "S3", "S3b")

# Default weights of the active terms. The plan leaves weights to the T9 sweep; these are
# starting values, not tuned results.
DEFAULT_WEIGHTS = {
    "teacher_embed": 1.0,
    "teacher_kl": 1.0,
    "self_embed": 1.0,
    "self_kl": 1.0,
    "infonce": 1.0,
    "spread": 1.0,
}
STAGE_A_INFONCE_WEIGHT = 0.1  # "InfoNCE at a small weight" (section 5, stage A item 4)

# Active terms per cell and stage (section 5.1). An absent stage B means the cell has no stage B.
CELL_TERMS: dict[str, dict[str, tuple[str, ...]]] = {
    "S1": {"A": ("teacher_kl", "self_kl", "infonce")},
    "S2": {"A": ("teacher_embed", "teacher_kl", "self_embed", "infonce")},
    "S3": {
        "A": ("teacher_embed", "teacher_kl", "self_embed", "infonce"),
        "B": ("infonce", "spread"),
    },
    "S3b": {
        "A": ("teacher_embed", "teacher_kl", "self_embed", "infonce"),
        "B": ("infonce", "spread", "self_embed"),
    },
}

# Keys that may differ between the run that wrote a checkpoint and the run that resumes it.
RUNTIME_KEYS = frozenset(
    {
        "out_dir",
        "data_dir",
        "model_path",
        "device",
        "checkpoint_minutes",
        "checkpoint_every_steps",
        "log_every_steps",
        "stop_after_steps",
        "micro_batch_queries",
        "micro_batch_docs",
    }
)


@dataclass
class StageConfig:
    batch_size: int = 512
    epochs: int = 1
    max_steps: int = 0  # 0: full schedule (epochs x batches per epoch)
    lr: float = 2e-5
    head_lr: float = 1e-3  # teacher heads are trained from random initialisation
    warmup_ratio: float = 0.05
    min_lr_ratio: float = 0.05
    weight_decay: float = 0.01
    weights: dict[str, float] = field(default_factory=dict)


@dataclass
class TrainConfig:
    data_dir: str = ""
    out_dir: str = ""
    cell: str = "S2"
    # None: google/embeddinggemma-2 at the pinned revision from the local HF cache.
    model_path: str | None = None
    seed: int = 20261211
    device: str = "cuda"
    bf16: bool = (
        True  # bf16 autocast on CUDA with fp32 master weights; fp16 is never used
    )
    gradient_checkpointing: bool = True
    mrl_dims: list[int] = field(default_factory=lambda: [768, 512, 256, 128])
    max_query_tokens: int = 512
    max_doc_tokens: int = (
        1024  # fixed by the throughput test (T8), between 1,024 and 2,048
    )
    query_prompt: str = "task: code retrieval | query: "
    document_prompt: str = "title: none | text: "
    negatives_per_query: int = 7
    min_batch_size: int = 2
    micro_batch_queries: int = 32
    micro_batch_docs: int = 8
    tau_infonce: float = 0.05
    kl_student_temperature: float = 0.05
    # Teacher score temperature per teacher name; "default" applies to teachers not listed.
    kl_teacher_temperature: dict[str, float] = field(
        default_factory=lambda: {"default": 0.05}
    )
    grad_clip: float = 1.0
    stage_a: StageConfig = field(default_factory=StageConfig)
    stage_b: StageConfig = field(default_factory=lambda: StageConfig(lr=5e-6))
    checkpoint_minutes: float = 30.0
    checkpoint_every_steps: int = 0  # 0: time-based checkpoints only
    snapshot_every_steps: int = (
        0  # model-only weight snapshots for checkpoint averaging (S4)
    )
    log_every_steps: int = 20
    stop_after_steps: int = (
        0  # testing only: stop without saving after this many steps in this process
    )

    def stage(self, name: str) -> StageConfig:
        return self.stage_a if name == "A" else self.stage_b

    def stages(self) -> list[str]:
        return list(CELL_TERMS[self.cell])

    def teacher_temperature(self, teacher: str) -> float:
        return float(
            self.kl_teacher_temperature.get(
                teacher, self.kl_teacher_temperature["default"]
            )
        )

    def to_dict(self) -> dict[str, Any]:
        return dataclasses.asdict(self)

    def schedule_hash(self) -> str:
        """Hash of every setting that changes the training schedule (resume must match it)."""
        d = {k: v for k, v in self.to_dict().items() if k not in RUNTIME_KEYS}
        return hashlib.sha256(json.dumps(d, sort_keys=True).encode()).hexdigest()


def _stage_from_dict(d: dict[str, Any], base: StageConfig) -> StageConfig:
    unknown = set(d) - {f.name for f in dataclasses.fields(StageConfig)}
    if unknown:
        raise ValueError(f"unknown stage config keys: {sorted(unknown)}")
    return dataclasses.replace(base, **d)


def apply_cell(cfg: TrainConfig, user_weights: dict[str, dict[str, float]]) -> None:
    """Set stage weights from the cell, then apply user weights for active terms only."""
    if cfg.cell not in CELL_TERMS:
        raise ValueError(f"unknown cell {cfg.cell!r}; expected one of {CELLS}")
    for stage_name in ("A", "B"):
        active = CELL_TERMS[cfg.cell].get(stage_name, ())
        weights: dict[str, float] = dict.fromkeys(LOSS_TERMS, 0.0)
        for t in active:
            weights[t] = DEFAULT_WEIGHTS[t]
        if stage_name == "A" and "infonce" in active:
            weights["infonce"] = STAGE_A_INFONCE_WEIGHT
        for t, w in user_weights.get(stage_name, {}).items():
            if t not in LOSS_TERMS:
                raise ValueError(f"unknown loss term {t!r}")
            if t not in active and float(w) != 0.0:
                raise ValueError(
                    f"cell {cfg.cell} has no {t!r} term in stage {stage_name}"
                )
            weights[t] = float(w)
        cfg.stage(stage_name).weights = weights


def validate(cfg: TrainConfig) -> None:
    if not cfg.data_dir or not cfg.out_dir:
        raise ValueError("data_dir and out_dir are required")
    if sorted(cfg.mrl_dims, reverse=True) != cfg.mrl_dims or len(
        set(cfg.mrl_dims)
    ) != len(cfg.mrl_dims):
        raise ValueError(f"mrl_dims must be strictly decreasing, got {cfg.mrl_dims}")
    for name in cfg.stages():
        st = cfg.stage(name)
        if st.batch_size < cfg.min_batch_size:
            raise ValueError(
                f"stage {name}: batch_size {st.batch_size} < min_batch_size"
            )
        if st.lr <= 0 or st.epochs < 1:
            raise ValueError(f"stage {name}: lr and epochs must be positive")
    if "default" not in cfg.kl_teacher_temperature:
        raise ValueError("kl_teacher_temperature needs a 'default' entry")


def build_config(cell: str, overrides: dict[str, Any] | None = None) -> TrainConfig:
    """Build a config for a cell. `overrides` uses the TrainConfig field names; stage_a / stage_b
    are dicts of StageConfig fields, and their "weights" entry may only touch active terms."""
    overrides = dict(overrides or {})
    stage_a = overrides.pop("stage_a", {})
    stage_b = overrides.pop("stage_b", {})
    unknown = set(overrides) - {f.name for f in dataclasses.fields(TrainConfig)}
    if unknown:
        raise ValueError(f"unknown config keys: {sorted(unknown)}")
    if overrides.setdefault("cell", cell) != cell:
        raise ValueError(f"cell given twice: {cell!r} and {overrides['cell']!r}")
    cfg = TrainConfig(**overrides)
    user_weights = {
        "A": dict(stage_a.pop("weights", {})),
        "B": dict(stage_b.pop("weights", {})),
    }
    cfg.stage_a = _stage_from_dict(stage_a, cfg.stage_a)
    cfg.stage_b = _stage_from_dict(stage_b, cfg.stage_b)
    apply_cell(cfg, user_weights)
    validate(cfg)
    return cfg


def load_config(
    cell: str, path: Path | None, extra: dict[str, Any] | None = None
) -> TrainConfig:
    overrides: dict[str, Any] = {}
    if path is not None:
        overrides = json.loads(path.read_text(encoding="utf-8"))
    for k, v in (extra or {}).items():
        if v is not None:
            overrides[k] = v
    return build_config(cell, overrides)
