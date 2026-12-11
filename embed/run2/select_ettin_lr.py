#!/usr/bin/env python3
"""Stage 08b of pipeline2: pick the ettin-encoder-32m learning rate from dev-large results only.

The ettin student is an MLM-only checkpoint, so the granite learning rate is not assumed to fit it. Each candidate
learning rate is trained for the sweep length (SWEEP_EPOCHS) and scored on dev-large by eval/focus_eval.py. The rule
is the same as the CornStack sweep: the highest +BM25 (RRF) pooled NDCG@10 on dev-large; ties go to alone NDCG@10,
then to the lower learning rate. FocusBench dev and test are never read here.
"""

from __future__ import annotations

import argparse
import json
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
from select_sweep import load_cell  # noqa: E402


def main() -> None:
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--cells", required=True, help="cell spec: lr:path,... (path = dev-large JSON)")
    ap.add_argument("--out", type=Path, required=True)
    args = ap.parse_args()

    cells = []
    for spec in args.cells.split(","):
        lr, path = spec.split(":", 1)
        rec = load_cell(Path(path))
        rec |= {"lr": float(lr)}
        cells.append(rec)
    if not cells:
        raise SystemExit("no learning-rate cells")
    best = max(
        cells,
        key=lambda c: (c["hybrid_devlarge_ndcg10"], c["alone_devlarge_ndcg10"], -c["lr"]),
    )
    out = {
        "selection_split": "devlarge",
        "rule": "max +BM25 RRF pooled NDCG@10 on dev-large; ties: alone NDCG@10, then lower learning rate",
        "cells": cells,
        "winner": {"lr": best["lr"]},
    }
    args.out.parent.mkdir(parents=True, exist_ok=True)
    args.out.write_text(json.dumps(out, indent=2, sort_keys=True) + "\n", encoding="utf-8")
    print(json.dumps(out["winner"]), flush=True)


if __name__ == "__main__":
    main()
