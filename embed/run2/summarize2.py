#!/usr/bin/env python3
"""Stage 10 of pipeline2: run-2 summary with paired bootstrap comparisons.

Reads the FocusBench JSON files of one run (dev and dev-large), the MTEB(Code, v1) files of the two students and the
screened teacher files, then writes SUMMARY2.md and SUMMARY2.json in the run directory.

Two tables that are NOT comparable with each other are written separately:
- Full-corpus retrieval (bm25-ident, granite-untuned, granite-final, ettin-32m): each model retrieves from the whole
  split corpus. Deltas are candidate minus untuned granite-small-r2 (same split, same protocol), with 95% paired
  bootstrap CIs over queries (eval/focus_eval.paired_bootstrap_delta).
- Pool reranking (mxbai-rerank-base-v2): a cross-encoder reranking the 100-symbol pool of granite-small-r2 and
  BM25-ident. It is a reference for how much a reranker adds, not a retriever; no deltas are computed against it.

MTEB(Code, v1) is compared with the granite-small-r2 mean recorded in RESULTS-run1.md (54.43); granite-untuned is
not re-run on MTEB in this pipeline. The FocusBench test split is never read here.
"""

from __future__ import annotations

import argparse
import json
import sys
from pathlib import Path
from typing import Any

EMBED = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(EMBED / "eval"))

TEACHER_DEV = EMBED / "runs" / "run2-teacher-screen" / "focusbench" / "dev" / "mixedbread-ai__mxbai-rerank-base-v2.json"
TEACHER_NAME = "mixedbread-ai/mxbai-rerank-base-v2 (pool reranker)"
RETRIEVERS = ["bm25-ident", "granite-untuned", "granite-final", "ettin-32m"]
STUDENTS = ["granite-final", "ettin-32m"]
MTEB_GRANITE_RUN1 = 54.43  # RESULTS-run1.md, MTEB(Code, v1) 12-task mean of granite-small-r2
EXPECTED_MTEB_TASKS = 12


def load(path: Path) -> dict[str, Any] | None:
    return json.loads(path.read_text(encoding="utf-8")) if path.exists() else None


def alone_q(rec: dict[str, Any]) -> dict[str, float]:
    return rec["metrics"]["per_query_ndcg"]


def hybrid_q(rec: dict[str, Any]) -> dict[str, float] | None:
    if "hybrid_rrf" in rec:
        return rec["hybrid_rrf"]["metrics"]["per_query_ndcg"]
    return None


def pooled(rec: dict[str, Any] | None, key: str) -> float | None:
    if rec is None:
        return None
    if key == "alone":
        return float(rec["metrics"]["pooled_ndcg_at_10"]["mean"])
    if "hybrid_rrf" not in rec:
        return None
    return float(rec["hybrid_rrf"]["metrics"]["pooled_ndcg_at_10"]["mean"])


def fmt(value: float | None) -> str:
    return f"{value:.2f}" if value is not None else "n/a"


def delta_cell(rec: dict[str, Any], ref: dict[str, Any], paired_bootstrap_delta: Any) -> tuple[str, str]:
    d_alone = paired_bootstrap_delta(alone_q(rec), alone_q(ref))
    alone = f"{d_alone['delta']:+.2f} [{d_alone['ci95_lo']:+.2f}, {d_alone['ci95_hi']:+.2f}]"
    rq, cq = hybrid_q(rec), hybrid_q(ref)
    if rq is None or cq is None:
        return alone, "n/a"
    d_h = paired_bootstrap_delta(rq, cq)
    return alone, f"{d_h['delta']:+.2f} [{d_h['ci95_lo']:+.2f}, {d_h['ci95_hi']:+.2f}]"


def main() -> None:
    from focus_eval import paired_bootstrap_delta  # pyright: ignore[reportMissingImports]

    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--run-dir", type=Path, required=True)
    ap.add_argument("--embed-dir", type=Path, default=EMBED)
    args = ap.parse_args()
    fb = args.run_dir / "results" / "focusbench"

    summary: dict[str, Any] = {"run_dir": str(args.run_dir), "splits": {}, "mteb": {}}
    lines = [f"# Run-2 summary ({args.run_dir.name})", "",
             "NDCG@10 x100, pooled over queries. FocusBench test was not read.", ""]

    for split in ("dev", "devlarge"):
        recs: dict[str, dict[str, Any] | None] = {m: load(fb / split / f"{m}.json") for m in RETRIEVERS}
        if split == "dev":
            teacher = load(TEACHER_DEV)
        else:
            teacher = load(args.run_dir / "results" / "teacher" / "devlarge_mxbai.json")
        granite = recs["granite-untuned"]

        lines += [f"## {split}: full-corpus retrieval", "",
                  "| Model | Alone | +BM25 RRF | Alone vs granite-untuned | +BM25 vs granite-untuned |",
                  "| --- | ---: | ---: | --- | --- |"]
        rows: dict[str, Any] = {}
        for name in RETRIEVERS:
            rec = recs[name]
            if rec is None:
                lines.append(f"| {name} | not run | | | |")
                rows[name] = None
                continue
            a, h = pooled(rec, "alone"), pooled(rec, "hybrid")
            if rec is granite or granite is None:
                d_alone = d_hyb = "reference" if rec is granite else "n/a"
            else:
                d_alone, d_hyb = delta_cell(rec, granite, paired_bootstrap_delta)
            lines.append(f"| {name} | {fmt(a)} | {fmt(h)} | {d_alone} | {d_hyb} |")
            rows[name] = {"alone": a, "hybrid": h}
        lines.append("")

        lines += [f"## {split}: pool reranking (not comparable with the table above)", "",
                  "| Model | Alone | +BM25 RRF |", "| --- | ---: | ---: |"]
        if teacher is None:
            lines.append(f"| {TEACHER_NAME} | not run | |")
            rows["teacher"] = None
        else:
            a, h = pooled(teacher, "alone"), pooled(teacher, "hybrid")
            lines.append(f"| {TEACHER_NAME} | {fmt(a)} | {fmt(h)} |")
            rows["teacher"] = {"alone": a, "hybrid": h}
        lines.append("")

        # Owner bar: a student must beat every measured full-corpus row. Shown, not decided (decision D1 open).
        full_rows = {k: v for k, v in rows.items() if k != "teacher" and v is not None}
        lines += [f"Bar on {split} (full-corpus rows; D1 open, not a verdict):", ""]
        for name in STUDENTS:
            cand = rows.get(name)
            if cand is None:
                lines.append(f"- {name}: not run")
                continue
            others = {k: v for k, v in full_rows.items() if k != name}
            best_a = max(v["alone"] for v in others.values() if v["alone"] is not None) if others else None
            best_h = max(v["hybrid"] for v in others.values() if v["hybrid"] is not None) if others else None
            lines.append(
                f"- {name}: alone {fmt(cand['alone'])} vs best other {fmt(best_a)}; "
                f"+BM25 {fmt(cand['hybrid'])} vs best other {fmt(best_h)}"
            )
        lines.append("")
        summary["splits"][split] = rows

    lines += ["## MTEB(Code, v1), 12-task mean", "",
              f"Bar: granite-small-r2 {MTEB_GRANITE_RUN1:.2f} (RESULTS-run1.md; not re-run here).", "",
              "| Model | MTEB mean | vs bar |", "| --- | ---: | --- |"]
    mteb_dir = args.run_dir / "results" / "mteb"
    for name in STUDENTS:
        rec = load(mteb_dir / f"{name}.json") or load(mteb_dir / f"{name}__subset.json")
        if rec is None or rec.get("mean") is None:
            lines.append(f"| {name} | not run | not evaluated |")
            summary["mteb"][name] = None
            continue
        mean = float(rec["mean"])
        n_tasks = int(rec.get("n_tasks") or 0)
        if n_tasks != EXPECTED_MTEB_TASKS:
            verdict = f"not comparable ({n_tasks} tasks, bar needs {EXPECTED_MTEB_TASKS})"
        else:
            verdict = "pass" if mean > MTEB_GRANITE_RUN1 else "fail"
        lines.append(f"| {name} | {mean:.2f} ({n_tasks} tasks) | {verdict} ({mean - MTEB_GRANITE_RUN1:+.2f}) |")
        summary["mteb"][name] = {"mean": mean, "n_tasks": n_tasks, "verdict": verdict}
    lines.append("")
    lines += ["Teacher rows are the pool reranker of the run-2 screen (dev) or the same reranker on dev-large (run 2),",
              "scored over the 100-symbol pool of granite-small-r2 and BM25-ident. They are not full-corpus retrievers.", ""]
    (args.run_dir / "SUMMARY2.md").write_text("\n".join(lines) + "\n", encoding="utf-8")
    (args.run_dir / "SUMMARY2.json").write_text(json.dumps(summary, indent=2, sort_keys=True) + "\n", encoding="utf-8")
    print("\n".join(lines), flush=True)


if __name__ == "__main__":
    main()
