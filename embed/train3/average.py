#!/usr/bin/env python3
"""Checkpoint averaging for sweep cell S4 (PLAN-RUN3.md section 5.1): the unweighted average of
two checkpoints from one run (the final one and an earlier one chosen on the validation proxy),
or of the final checkpoints of several seeds.

Each input is an export directory (holding model.safetensors) or a weight snapshot file from
<run>/snapshots/. Every input must have the same tensor names and shapes. The output is a complete
export directory: averaged model.safetensors plus config, tokenizer and export_meta.json copied
from --template (an export directory of the same architecture), with the inputs recorded.

Usage (from embed/):
    .venv-ml/bin/python train3/average.py --inputs runA/export runA/snapshots/stageB-step0004000.safetensors \
        --template runA/export --out runA/export-avg
"""

from __future__ import annotations

import argparse
import hashlib
import json
import shutil
import sys
from pathlib import Path
from typing import Any

import torch

sys.path.insert(0, str(Path(__file__).resolve().parent.parent))
from train3 import export

TEMPLATE_FILES = (
    "config.json",
    "tokenizer.json",
    "tokenizer_config.json",
    "special_tokens_map.json",
    "tokenizer.model",
)


def weights_path(p: Path) -> Path:
    return p / "model.safetensors" if p.is_dir() else p


def sha256_file(path: Path) -> str:
    h = hashlib.sha256()
    with path.open("rb") as fh:
        for block in iter(lambda: fh.read(1 << 20), b""):
            h.update(block)
    return h.hexdigest()


def average_state_dicts(paths: list[Path]) -> dict[str, torch.Tensor]:
    """Unweighted mean of the tensors in each safetensors file, accumulated in float64."""
    from safetensors.torch import load_file

    if len(paths) < 2:
        raise ValueError("averaging needs at least two inputs")
    acc: dict[str, torch.Tensor] = {}
    for i, path in enumerate(paths):
        sd = load_file(str(path))
        if i == 0:
            acc = {k: v.double().clone() for k, v in sd.items()}
            continue
        if set(sd) != set(acc):
            raise ValueError(f"{path}: tensor names differ from {paths[0]}")
        for k, v in sd.items():
            if v.shape != acc[k].shape:
                raise ValueError(
                    f"{path}: {k} has shape {tuple(v.shape)}, expected {tuple(acc[k].shape)}"
                )
            acc[k] += v.double()
    return {k: (v / len(paths)).float() for k, v in acc.items()}


def write_average(inputs: list[Path], template: Path, out: Path) -> dict[str, Any]:
    paths = [weights_path(p) for p in inputs]
    avg = average_state_dicts(paths)
    out.mkdir(parents=True, exist_ok=True)
    for name in TEMPLATE_FILES:
        if (template / name).exists():
            shutil.copyfile(template / name, out / name)
    export.save_weights(avg, out / "model.safetensors")
    meta = json.loads((template / "export_meta.json").read_text(encoding="utf-8"))
    meta.pop("export_reload_max_abs_diff", None)
    meta["averaging"] = {
        "method": "unweighted mean",
        "inputs": [{"path": str(p), "sha256": sha256_file(p)} for p in paths],
        "template": str(template),
    }
    meta["safetensors_bytes"] = (out / "model.safetensors").stat().st_size
    (out / "export_meta.json").write_text(
        json.dumps(meta, indent=2, sort_keys=True) + "\n", encoding="utf-8"
    )
    return meta


def main() -> None:
    ap = argparse.ArgumentParser(
        description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter
    )
    ap.add_argument("--inputs", type=Path, nargs="+", required=True)
    ap.add_argument("--template", type=Path, required=True)
    ap.add_argument("--out", type=Path, required=True)
    args = ap.parse_args()
    import common

    common.harden_env(offline=True, cpu_only=True)
    meta = write_average(args.inputs, args.template, args.out)
    print(f"averaged {len(meta['averaging']['inputs'])} checkpoints into {args.out}")


if __name__ == "__main__":
    main()
