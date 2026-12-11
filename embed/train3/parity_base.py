#!/usr/bin/env python3
"""Export parity check on the real model (CPU, fp32, local HF cache only).

Exports the UNTRAINED pinned embeddinggemma-2 base through train3/export.py, loads the export with
LocalStudentEncoder (embed/eval/focus_eval.py, the loader behind mteb_run.py --model-kind student)
and compares it with HubDenseEncoder on the same five short texts. HubDenseEncoder adds the Gemma
prompts itself; LocalStudentEncoder adds none, so it receives the already-prompted strings and both
models see identical input. Pass: cosine >= 0.9999 for every text.

Usage (from embed/): CUDA_VISIBLE_DEVICES="" .venv-ml/bin/python train3/parity_base.py --export-dir <dir>
"""

from __future__ import annotations

import argparse
import json
import sys
from pathlib import Path

import numpy as np

EMBED_DIR = Path(__file__).resolve().parent.parent
sys.path.insert(0, str(EMBED_DIR))
sys.path.insert(0, str(EMBED_DIR / "eval"))

QUERIES = [
    "parse command line flags",
    "retry an http request with backoff",
    "read a json config file",
]
DOCUMENTS = [
    "func ParseFlags(args []string) error {\n\treturn nil\n}",
    "def load_config(path):\n    with open(path) as fh:\n        return json.load(fh)",
]
THRESHOLD = 0.9999


def main() -> None:
    ap = argparse.ArgumentParser(
        description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter
    )
    ap.add_argument("--export-dir", type=Path, required=True)
    args = ap.parse_args()
    import common

    common.harden_env(offline=True, cpu_only=True)
    import torch
    from focus_eval import HubDenseEncoder, LocalStudentEncoder

    from train3 import export, modeling

    device = torch.device("cpu")
    model, tokenizer = modeling.load_student(modeling.resolve_student_dir(None), device)
    meta = export.export_student(
        model,
        tokenizer,
        args.export_dir,
        [768, 512, 256, 128],
        {"note": "untrained base"},
    )
    del model

    hub = HubDenseEncoder(
        modeling.STUDENT_REPO,
        device="cpu",
        revision=modeling.STUDENT_REVISION,
        offline=True,
    )
    local = LocalStudentEncoder(args.export_dir, device="cpu")
    hub_q = hub.encode(QUERIES, is_query=True)
    hub_d = hub.encode(DOCUMENTS, is_query=False)
    local_q = local.encode(hub._format_texts(QUERIES, is_query=True))
    local_d = local.encode(hub._format_texts(DOCUMENTS, is_query=False))
    cos = np.concatenate([(hub_q * local_q).sum(-1), (hub_d * local_d).sum(-1)])
    report = {
        "texts": [
            *(f"query: {q}" for q in QUERIES),
            *(f"document: {d[:40]}" for d in DOCUMENTS),
        ],
        "cosine": [round(float(c), 7) for c in cos],
        "min_cosine": round(float(cos.min()), 7),
        "dim": int(hub_q.shape[1]),
        "threshold": THRESHOLD,
        "pass": bool(cos.min() >= THRESHOLD),
        "export_reload_max_abs_diff": meta["export_reload_max_abs_diff"],
        "dtype": "float32",
        "device": "cpu",
    }
    print(json.dumps(report, indent=2))
    if not report["pass"]:
        raise SystemExit(1)


if __name__ == "__main__":
    main()
