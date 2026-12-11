"""Export round trip through LocalStudentEncoder (the eval/mteb_run.py student loader) and
checkpoint averaging."""

from __future__ import annotations

import json

import torch
import torch.nn.functional as F
from focus_eval import LocalStudentEncoder
from safetensors.torch import load_file

from train3 import average, export, modeling, tiny

TEXTS = [
    "parse flag error",
    "load config file path read",
    "retry request timeout",
    "cache key value map",
]


def _student(tiny_model_dir):
    model, tok = modeling.load_student(tiny_model_dir, torch.device("cpu"))
    torch.manual_seed(3)
    with torch.no_grad():
        for p in model.parameters():
            p.add_(0.01 * torch.randn_like(p))  # differ from the saved initial weights
    return model, tok


def test_export_round_trip_with_local_student_encoder(tiny_model_dir, tmp_path):
    model, tok = _student(tiny_model_dir)
    heads = torch.nn.Linear(
        48, 24
    )  # a teacher head exists in training but must never be exported
    out = tmp_path / "export"
    meta = export.export_student(model, tok, out, tiny.TINY_MRL_DIMS, {"note": "test"})
    del heads

    enc = LocalStudentEncoder(out, device="cpu", max_length=64)
    got = torch.from_numpy(enc.encode(TEXTS))
    with torch.inference_mode():
        want = F.normalize(
            modeling.encode_pooled(
                model, modeling.tokenize(tok, TEXTS, 64), torch.device("cpu"), False
            )
        )
    assert got.shape == (len(TEXTS), 48)
    assert float((got * want).sum(-1).min()) >= 0.9999
    assert float((got - want).abs().max()) < 1e-5

    keys = set(load_file(str(out / "model.safetensors")))
    assert keys == set(model.state_dict())
    assert all(k.startswith("language_model.") for k in keys)
    on_disk = json.loads((out / "export_meta.json").read_text())
    assert on_disk["pooling"] == "mean" and on_disk["normalize"] == "l2"
    assert (
        on_disk["teacher_heads_exported"] is False and on_disk["final_linear"] is None
    )
    assert on_disk["format"] == "guardd-gomlx-encoder-v1"
    assert meta["export_reload_max_abs_diff"] <= export.RELOAD_TOLERANCE
    cfg = json.loads((out / "config.json").read_text())
    assert cfg["vision_config"] is None and cfg["audio_config"] is None
    assert not (out / "projection.safetensors").exists()


def test_average_of_two_checkpoints_is_unweighted_mean(tiny_model_dir, tmp_path):
    m1, tok = _student(tiny_model_dir)
    m2, _ = modeling.load_student(tiny_model_dir, torch.device("cpu"))
    e1 = tmp_path / "e1"
    export.export_student(m1, tok, e1, tiny.TINY_MRL_DIMS, {})
    snap = tmp_path / "snap.safetensors"
    export.save_weights(m2.state_dict(), snap)

    out = tmp_path / "avg"
    meta = average.write_average([e1, snap], e1, out)
    avg = load_file(str(out / "model.safetensors"))
    w1, w2 = load_file(str(e1 / "model.safetensors")), load_file(str(snap))
    for k, v in avg.items():
        assert torch.allclose(v, (w1[k] + w2[k]) / 2, atol=1e-7), k
    assert meta["averaging"]["method"] == "unweighted mean"
    assert len(meta["averaging"]["inputs"]) == 2
    # The averaged directory is itself a loadable export.
    enc = LocalStudentEncoder(out, device="cpu", max_length=64)
    assert enc.encode(TEXTS).shape == (len(TEXTS), 48)


def test_average_of_identical_seeds_is_identity(tiny_model_dir, tmp_path):
    model, tok = _student(tiny_model_dir)
    e1 = tmp_path / "seed1"
    export.export_student(model, tok, e1, tiny.TINY_MRL_DIMS, {})
    out = tmp_path / "avg"
    average.write_average([e1, e1, e1], e1, out)
    a, b = (
        load_file(str(out / "model.safetensors")),
        load_file(str(e1 / "model.safetensors")),
    )
    for k in a:
        assert torch.allclose(a[k], b[k], atol=1e-7), k
