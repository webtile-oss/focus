#!/usr/bin/env python3
"""Stage 06 of pipeline2: pick the CornStack-ratio and lambda cell from dev-large results only.

Reads the dev-large FocusBench JSON of each sweep cell (written by eval/focus_eval.py --split devlarge) and picks
the cell with the highest +BM25 (RRF) pooled NDCG@10. Ties go to the higher alone NDCG@10, then to the lower
CornStack ratio. FocusBench dev and test are never read here.
"""

from __future__ import annotations

import argparse
import json
from pathlib import Path
from typing import Any


def load_cell(path: Path) -> dict[str, Any]:
    d = json.loads(path.read_text(encoding="utf-8"))
    if d.get("benchmark") != "FocusBench-devlarge":
        raise SystemExit(f"{path}: not a dev-large result ({d.get('benchmark')!r})")
    hybrid = d["hybrid_rrf"]["metrics"]["pooled_ndcg_at_10"]["mean"]
    alone = d["metrics"]["pooled_ndcg_at_10"]["mean"]
    return {"path": str(path), "hybrid_devlarge_ndcg10": hybrid, "alone_devlarge_ndcg10": alone}


def main() -> None:
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--cells", required=True, help="cell spec: ratio:lambda:path,... (path = dev-large JSON)")
    ap.add_argument("--out", type=Path, required=True)
    args = ap.parse_args()

    cells = []
    for spec in args.cells.split(","):
        ratio, lam, path = spec.split(":", 2)
        rec = load_cell(Path(path))
        rec |= {"cornstack_ratio": float(ratio), "lambda_mmse": float(lam)}
        cells.append(rec)
    if not cells:
        raise SystemExit("no sweep cells")
    best = max(
        cells,
        key=lambda c: (c["hybrid_devlarge_ndcg10"], c["alone_devlarge_ndcg10"], -c["cornstack_ratio"]),
    )
    out = {
        "selection_split": "devlarge",
        "rule": "max +BM25 RRF pooled NDCG@10 on dev-large; ties: alone NDCG@10, then lower CornStack ratio",
        "cells": cells,
        "winner": {"cornstack_ratio": best["cornstack_ratio"], "lambda_mmse": best["lambda_mmse"]},
    }
    args.out.parent.mkdir(parents=True, exist_ok=True)
    args.out.write_text(json.dumps(out, indent=2, sort_keys=True) + "\n", encoding="utf-8")
    print(json.dumps(out["winner"]), flush=True)


if __name__ == "__main__":
    main()
