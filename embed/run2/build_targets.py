#!/usr/bin/env python3
"""Stage 03 of pipeline2: ensemble the cross-encoder scores into per-query training targets.

score_teachers.py stores each teacher's CrossEncoder output, which is already a probability sigmoid(logit).
For each query, over its candidate set (positives and all candidate negatives):
- each teacher's logit is recovered from the stored probability (logit = log(p / (1 - p)), p clipped to
  [1e-7, 1 - 1e-7]) and z-scored within the query (mean and std over that query's candidates);
- the ensemble z is the mean over teachers, used as the Margin-MSE target (train.py maps it onto the cosine scale);
- the ensemble probability is the mean over teachers of the stored probabilities. A negative whose ensemble
  probability exceeds POS_AWARE times the best positive's probability is dropped as a probable false negative
  (positive-aware filter, NV-Retriever style, threshold 0.95). The filter is applied only when the best positive
  reaches REF_GUARD (0.5); below that a ratio of two small probabilities says little, so no negative is dropped.

Queries left with no negative after the filter are dropped and counted. Output: targets.parquet.
The stored scores are checked against the current queries.parquet and docs.parquet (SHA-256 in each
teacher's scores.done.json), so targets are never built from scores of other input tables.
"""

from __future__ import annotations

import argparse
import json
import sys
import time
from collections import Counter
from pathlib import Path

import numpy as np
import pyarrow as pa
import pyarrow.parquet as pq

EMBED = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(EMBED))
sys.path.insert(0, str(Path(__file__).resolve().parent))
from score_teachers import input_fingerprint  # noqa: E402

POS_AWARE = 0.95
REF_GUARD = 0.5
PROB_EPS = 1e-7
EPS = 1e-6


def stored_logit(prob: np.ndarray) -> np.ndarray:
    p = np.clip(prob, PROB_EPS, 1.0 - PROB_EPS)
    return np.log(p / (1.0 - p))


def load_checked_scores(run_dir: Path, data_dir: Path, teachers: list[str], pairs: np.ndarray) -> list[np.ndarray]:
    fp = input_fingerprint(data_dir)
    pairs_meta = json.loads((run_dir / "teacher_pairs.meta.json").read_text(encoding="utf-8"))
    if pairs_meta["inputs"] != fp:
        raise SystemExit("teacher_pairs.npy was built from other queries/docs; rerun stage 02 from scratch")
    scores = []
    for t in teachers:
        done = json.loads((run_dir / "teacher" / t / "scores.done.json").read_text(encoding="utf-8"))
        if done["inputs"] != fp:
            raise SystemExit(f"{t}: scores were computed from other queries/docs; delete teacher/{t} and rerun stage 02")
        s = np.load(run_dir / "teacher" / t / "scores.npy")
        if s.shape[0] != pairs.shape[0]:
            raise SystemExit(f"{t}: {s.shape[0]} scores for {pairs.shape[0]} pairs")
        scores.append(s.astype(np.float64))
    return scores


def main() -> None:
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--data-dir", type=Path, required=True)
    ap.add_argument("--run-dir", type=Path, required=True)
    ap.add_argument("--teachers", default="mxbai,gte,bgem3")
    ap.add_argument("--pos-aware", type=float, default=POS_AWARE)
    args = ap.parse_args()

    t0 = time.monotonic()
    teachers = [t.strip() for t in args.teachers.split(",") if t.strip()]
    pairs = np.load(args.run_dir / "teacher_pairs.npy")

    q = pq.read_table(args.data_dir / "queries.parquet")
    qids = q["qid"].to_pylist()
    sources = q["source"].to_pylist()
    langs = q["lang"].to_pylist()
    queries = q["query"].to_pylist()
    pos_all = q["pos_ids"].to_pylist()
    n_queries = len(qids)
    if len(set(qids)) != n_queries:
        raise SystemExit("queries.parquet: qid is not unique")
    if pairs.shape[0] and int(pairs[:, 0].max()) >= n_queries:
        raise SystemExit("teacher_pairs.npy refers to query rows outside queries.parquet")
    scores = load_checked_scores(args.run_dir, args.data_dir, teachers, pairs)

    # pairs are generated grouped by query index in ascending order (score_teachers.build_pairs).
    bounds = np.searchsorted(pairs[:, 0], np.arange(n_queries + 1))
    # Per-teacher z-scores (of logits) and ensemble probabilities, per pair.
    z_sum = np.zeros(pairs.shape[0])
    p_sum = np.zeros(pairs.shape[0])
    for s in scores:
        logit = stored_logit(s)
        z = np.zeros_like(logit)
        for i in range(n_queries):
            a, b = bounds[i], bounds[i + 1]
            if b - a >= 2:
                seg = logit[a:b]
                z[a:b] = (seg - seg.mean()) / max(seg.std(), EPS)
        z_sum += z
        p_sum += s
    z_ens = z_sum / len(scores)
    p_ens = p_sum / len(scores)

    counts: Counter = Counter()
    out = {
        "qid": [], "source": [], "lang": [], "query": [],
        "pos_ids": [], "pos_z": [], "neg_ids": [], "neg_z": [],
    }
    for i in range(n_queries):
        a, b = bounds[i], bounds[i + 1]
        if b <= a:
            counts["drop_no_candidates"] += 1
            continue
        dids = pairs[a:b, 1]
        pos = {int(x) for x in pos_all[i]}
        is_pos = np.array([int(d) in pos for d in dids], dtype=bool)
        if not is_pos.any():
            counts["drop_no_positive_candidate"] += 1
            continue
        ref = float(p_ens[a:b][is_pos].max())
        if ref < REF_GUARD:
            neg_mask = ~is_pos
            counts["positive_aware_guard_off"] += 1
        else:
            neg_mask = (~is_pos) & (p_ens[a:b] <= args.pos_aware * ref)
        counts["negatives_removed_positive_aware"] += int(((~is_pos) & ~neg_mask).sum())
        if not neg_mask.any():
            counts["drop_no_negative_after_filter"] += 1
            continue
        out["qid"].append(qids[i])
        out["source"].append(sources[i])
        out["lang"].append(langs[i])
        out["query"].append(queries[i])
        out["pos_ids"].append([int(x) for x in dids[is_pos]])
        out["pos_z"].append([float(x) for x in z_ens[a:b][is_pos]])
        out["neg_ids"].append([int(x) for x in dids[neg_mask]])
        out["neg_z"].append([float(x) for x in z_ens[a:b][neg_mask]])
        counts[f"kept_{sources[i]}"] += 1
        counts["kept_negatives"] += int(neg_mask.sum())

    table = pa.table(
        {
            "qid": pa.array(out["qid"], pa.string()),
            "source": pa.array(out["source"], pa.string()),
            "lang": pa.array(out["lang"], pa.string()),
            "query": pa.array(out["query"], pa.string()),
            "pos_ids": pa.array(out["pos_ids"], pa.list_(pa.int32())),
            "pos_z": pa.array(out["pos_z"], pa.list_(pa.float32())),
            "neg_ids": pa.array(out["neg_ids"], pa.list_(pa.int32())),
            "neg_z": pa.array(out["neg_z"], pa.list_(pa.float32())),
        }
    )
    pq.write_table(table, args.run_dir / "targets.parquet", compression="zstd")
    summary = {
        "teachers": teachers,
        "pos_aware_threshold": args.pos_aware,
        "pos_aware_ref_guard": REF_GUARD,
        "score_input": "stored probabilities; logit = log(p/(1-p)), p clipped to [1e-7, 1-1e-7]",
        "pairs": int(pairs.shape[0]),
        "queries_in": n_queries,
        "queries_out": len(out["qid"]),
        "seconds": round(time.monotonic() - t0, 1),
        "counts": dict(sorted(counts.items())),
    }
    (args.run_dir / "targets_stats.json").write_text(json.dumps(summary, indent=2, sort_keys=True) + "\n", encoding="utf-8")
    print(json.dumps(summary, indent=2, sort_keys=True), flush=True)


if __name__ == "__main__":
    main()
