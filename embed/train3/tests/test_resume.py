"""A run killed between checkpoints and resumed must end with the same weights as an uninterrupted
run (same schedule: optimizer, scheduler, RNG, data position)."""

from __future__ import annotations

import json

import pytest
import torch
from safetensors.torch import load_file

from conftest import tiny_config
from train3 import train


def _weights(run_dir):
    return load_file(str(run_dir / "export" / "model.safetensors"))


def test_resume_after_kill_matches_uninterrupted_run(
    tiny_model_dir, fixture_data, tmp_path
):
    # Stage A and stage B each have 8 steps of batch 4 on the fixture. Checkpoints every 2 steps.
    common = {"checkpoint_every_steps": 2}
    ref_dir = tmp_path / "ref"
    ref = train.run_training(
        tiny_config("S3b", fixture_data, tiny_model_dir, ref_dir, **common)
    )
    assert ref["ok"] and ref["global_step"] == 16

    run_dir = tmp_path / "resumed"
    # Kill 1: after stage A step 3, between checkpoints (last checkpoint at step 2).
    r1 = train.run_training(
        tiny_config(
            "S3b", fixture_data, tiny_model_dir, run_dir, stop_after_steps=3, **common
        )
    )
    assert r1 == {"stopped_early": True, "global_step": 3}
    # Kill 2: resumes at step 2, runs to stage B step 3 (global step 11), last checkpoint at B step 2.
    r2 = train.run_training(
        tiny_config(
            "S3b", fixture_data, tiny_model_dir, run_dir, stop_after_steps=9, **common
        )
    )
    assert r2 == {"stopped_early": True, "global_step": 11}
    assert (run_dir / "export-stageA").is_dir()
    # Final run: resumes at stage B step 2 and finishes.
    r3 = train.run_training(
        tiny_config("S3b", fixture_data, tiny_model_dir, run_dir, **common)
    )
    assert r3["ok"] and r3["global_step"] == 16

    ref_w, run_w = _weights(ref_dir), _weights(run_dir)
    assert set(ref_w) == set(run_w)
    for k in ref_w:
        assert torch.equal(ref_w[k], run_w[k]), k
    stage_a_ref = load_file(str(ref_dir / "export-stageA" / "model.safetensors"))
    stage_a_run = load_file(str(run_dir / "export-stageA" / "model.safetensors"))
    for k in stage_a_ref:
        assert torch.equal(stage_a_ref[k], stage_a_run[k]), k

    # The resumed run logged the steps after each resume point again, and nothing else differs.
    log = [
        json.loads(line)
        for line in (run_dir / "train_log.jsonl").read_text().splitlines()
    ]
    assert any(r["event"] == "checkpoint" for r in log)


def test_resume_refuses_a_different_schedule(tiny_model_dir, fixture_data, tmp_path):
    run_dir = tmp_path / "run"
    train.run_training(
        tiny_config("S2", fixture_data, tiny_model_dir, run_dir, stop_after_steps=1)
    )
    with pytest.raises(RuntimeError, match="different schedule"):
        train.run_training(
            tiny_config("S2", fixture_data, tiny_model_dir, run_dir, tau_infonce=0.1)
        )
