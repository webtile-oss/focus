"""Shard format validation, one-family batches, and the sweep-cell term switches."""

from __future__ import annotations

import json
import shutil

import numpy as np
import pytest

from conftest import tiny_config
from train3 import config, shards


def test_fixture_shards_validate_and_batches_hold_one_group(fixture_data):
    data = shards.ShardSet(fixture_data)
    groups = data.groups()
    assert set(groups) == {"repo:acme/alpha", "repo:acme/beta", "apps", "cornstack"}
    b1 = shards.epoch_batches(groups, 4, 2, seed=7, stage_index=0, epoch=0)
    b2 = shards.epoch_batches(groups, 4, 2, seed=7, stage_index=0, epoch=0)
    assert b1 == b2
    assert b1 != shards.epoch_batches(groups, 4, 2, seed=7, stage_index=0, epoch=1)
    for batch in b1:
        assert len({data.pairs[i].group for i in batch}) == 1
    assert sorted(i for b in b1 for i in b) == list(range(len(data.pairs)))


def test_build_batch_shapes_and_teacher_targets(fixture_data):
    data = shards.ShardSet(fixture_data)
    rows = data.groups()["repo:acme/alpha"][:3]
    plan = shards.build_batch(
        data, rows, np.random.default_rng(0), negatives_per_query=4
    )
    assert (
        plan["family"] == "focusbench"
        and plan["teacher"] == "papr"
        and plan["score_teacher"] == "mxbai"
    )
    assert plan["cand_cols"].shape == (3, 5) and plan["cand_mask"].all()
    assert plan["teacher_q"].shape == (3, 24)
    assert plan["teacher_docs"].shape == (len(plan["doc_ids"]), 24)
    assert plan["teacher_scores"].shape == (3, 5)
    for i, row in enumerate(rows):
        pos_doc = plan["doc_ids"][plan["pos_col"][i]]
        assert pos_doc in data.pairs[row].positive_ids
        assert plan["posmask"][i, plan["pos_col"][i]]
    corn = shards.build_batch(
        data, data.groups()["cornstack"][:2], np.random.default_rng(0), 4
    )
    assert (
        corn["teacher_q"] is None
        and corn["teacher_scores"] is None
        and corn["self_distill"]
    )


def test_missing_teacher_vector_is_rejected(fixture_data, tmp_path):
    broken = tmp_path / "broken"
    shutil.copytree(fixture_data, broken)
    ids_path = broken / "teachers/papr/vectors-00000.ids.txt"
    ids = ids_path.read_text().splitlines()
    ids[0] = "not-a-text"
    ids_path.write_text("\n".join(ids) + "\n")
    with pytest.raises(ValueError, match="no papr vector"):
        shards.ShardSet(broken)


def test_wrong_vector_dtype_is_rejected(fixture_data, tmp_path):
    broken = tmp_path / "broken"
    shutil.copytree(fixture_data, broken)
    path = broken / "teachers/papr/vectors-00000.npy"
    np.save(path, np.load(path).astype(np.float32))
    with pytest.raises(ValueError, match="float16"):
        shards.ShardSet(broken)


def test_cells_switch_the_planned_terms():
    s1 = config.build_config("S1", {"data_dir": "d", "out_dir": "o"})
    assert s1.stages() == ["A"]
    assert {k for k, v in s1.stage_a.weights.items() if v} == {
        "teacher_kl",
        "self_kl",
        "infonce",
    }
    s2 = config.build_config("S2", {"data_dir": "d", "out_dir": "o"})
    assert {k for k, v in s2.stage_a.weights.items() if v} == {
        "teacher_embed",
        "teacher_kl",
        "self_embed",
        "infonce",
    }
    assert s2.stage_a.weights["infonce"] == config.STAGE_A_INFONCE_WEIGHT
    s3 = config.build_config("S3", {"data_dir": "d", "out_dir": "o"})
    assert s3.stages() == ["A", "B"]
    assert {k for k, v in s3.stage_b.weights.items() if v} == {"infonce", "spread"}
    assert s3.stage_b.lr < s3.stage_a.lr
    s3b = config.build_config("S3b", {"data_dir": "d", "out_dir": "o"})
    assert {k for k, v in s3b.stage_b.weights.items() if v} == {
        "infonce",
        "spread",
        "self_embed",
    }
    tuned = config.build_config(
        "S2",
        {"data_dir": "d", "out_dir": "o", "stage_a": {"weights": {"teacher_kl": 0.5}}},
    )
    assert tuned.stage_a.weights["teacher_kl"] == 0.5
    with pytest.raises(ValueError, match="no 'self_kl'"):
        config.build_config(
            "S2",
            {"data_dir": "d", "out_dir": "o", "stage_a": {"weights": {"self_kl": 1.0}}},
        )


def test_s1_run_uses_score_kl_from_base_and_no_heads(
    tiny_model_dir, fixture_data, tmp_path
):
    from train3 import train

    out = tmp_path / "s1"
    res = train.run_training(
        tiny_config("S1", fixture_data, tiny_model_dir, out, log_every_steps=1)
    )
    assert res["ok"]
    log = [
        json.loads(line) for line in (out / "train_log.jsonl").read_text().splitlines()
    ]
    parts = set().union(*(r["parts"] for r in log if r["event"] == "step"))
    assert parts == {"teacher_kl", "self_kl", "infonce"}
    meta = json.loads((out / "export" / "export_meta.json").read_text())
    assert meta["train3"]["cell"] == "S1" and list(meta["train3"]["stages"]) == ["A"]
