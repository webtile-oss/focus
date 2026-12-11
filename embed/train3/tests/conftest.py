"""Shared fixtures: a tiny random EmbeddingGemma 2 model and small random shards (no downloads)."""

from __future__ import annotations

import os
import sys
from pathlib import Path

import pytest

EMBED_DIR = Path(__file__).resolve().parents[2]
for p in (EMBED_DIR, EMBED_DIR / "eval"):
    if str(p) not in sys.path:
        sys.path.insert(0, str(p))
os.environ.setdefault("CUDA_VISIBLE_DEVICES", "")
os.environ.setdefault("HF_HUB_OFFLINE", "1")
os.environ.setdefault("TOKENIZERS_PARALLELISM", "false")

from train3 import config, fixtures, tiny


@pytest.fixture(scope="session")
def tiny_model_dir(tmp_path_factory: pytest.TempPathFactory) -> Path:
    return tiny.write_tiny_model(tmp_path_factory.mktemp("tiny-model"), seed=0)


@pytest.fixture(scope="session")
def fixture_data(tmp_path_factory: pytest.TempPathFactory) -> Path:
    return fixtures.write_fixture(
        tmp_path_factory.mktemp("shards"), queries_per_group=6, teacher_dim=24, seed=0
    )


def tiny_config(
    cell: str, data: Path, model: Path, out: Path, **overrides: object
) -> config.TrainConfig:
    base: dict[str, object] = {
        "data_dir": str(data),
        "out_dir": str(out),
        "model_path": str(model),
        "device": "cpu",
        "mrl_dims": tiny.TINY_MRL_DIMS,
        "max_query_tokens": 16,
        "max_doc_tokens": 32,
        "micro_batch_queries": 2,
        "micro_batch_docs": 3,
        "log_every_steps": 100,
        "checkpoint_minutes": 1e9,
        "stage_a": {"batch_size": 4},
        "stage_b": {"batch_size": 4},
    }
    base.update(overrides)
    return config.build_config(cell, base)
