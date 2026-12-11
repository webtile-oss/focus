#!/usr/bin/env python3
"""Second-stage teacher screen on FocusBench dev (the locked test split is never loaded).

--kind cross   A cross-encoder reranks a per-query pool of 100 symbols. The pool is the top 100 of the
               RRF fusion of granite-embedding-small-english-r2 and BM25-ident. Its "alone" score is the
               reranker's order over that pool; its "+BM25" score fuses that order with BM25-ident,
               restricted to the same pool, by RRF.
--kind maxsim  LateOn-Code multi-vector MaxSim over the full corpus, with the int8 token path of
               lateon_focus.py. Its "+BM25" score is RRF over the full corpus, as in focus_eval.py.

Metrics come from focus_eval.score_rankings (NDCG@10 and MRR@10 x100, per repository, docstring-free and
documented splits). The pool recall is reported for cross-encoders. Wallclock covers the scorer's model load
and scoring, not the shared candidate pool. Peak VRAM is torch.cuda.max_memory_allocated during scoring.

Usage (from embed/, GPU job, one at a time):
    .venv-ml/bin/python eval/rerank_focus.py --kind cross --model BAAI/bge-reranker-v2-m3 --out <json>
"""

from __future__ import annotations

import argparse
import json
import sys
import time
from pathlib import Path
from typing import Any

import numpy as np

sys.path.insert(0, str(Path(__file__).resolve().parent.parent))
sys.path.insert(0, str(Path(__file__).resolve().parent))

import common

GRANITE_SMALL_REPO = "ibm-granite/granite-embedding-small-english-r2"
MIB = 1024 * 1024


def build_pool(
    corpus_by_repo: dict[str, list[dict]],
    queries_by_repo: dict[str, list[dict]],
    pool_k: int,
) -> tuple[dict[str, list[str]], dict[str, list[str]]]:
    import torch
    from focus_eval import HubDenseEncoder, fuse_rrf, rank_bm25, rank_dense

    bm25 = rank_bm25(corpus_by_repo, queries_by_repo)
    granite = HubDenseEncoder(GRANITE_SMALL_REPO, device="cuda", offline=True)
    dense = rank_dense(granite, corpus_by_repo, queries_by_repo, batch_size=64)
    del granite
    torch.cuda.empty_cache()
    return fuse_rrf(dense, bm25, top_k=pool_k), bm25


def pool_recall(
    pool: dict[str, list[str]],
    queries_by_repo: dict[str, list[dict]],
    qrels: dict[str, dict[str, int]],
) -> dict[str, Any]:
    recalls: list[float] = []
    hits: list[bool] = []
    for qrows in queries_by_repo.values():
        for q in qrows:
            rels = {cid for cid, score in qrels.get(q["_id"], {}).items() if score > 0}
            if not rels:
                continue
            found = rels & set(pool.get(q["_id"], []))
            recalls.append(len(found) / len(rels))
            hits.append(bool(found))
    return {
        "n_queries": len(recalls),
        "recall_at_100": round(100.0 * float(np.mean(recalls)), 3),
        "hit_at_100": round(100.0 * float(np.mean(hits)), 3),
    }


def score_cross(
    model_repo: str,
    corpus_by_repo: dict[str, list[dict]],
    queries_by_repo: dict[str, list[dict]],
    pool: dict[str, list[str]],
    batch_size: int,
    max_length: int,
) -> dict[str, list[str]]:
    import torch
    from sentence_transformers import CrossEncoder

    snap = common.local_model_snapshot(model_repo, offline=True)
    doc_text = {d["_id"]: d["text"] for docs in corpus_by_repo.values() for d in docs}
    q_rows = [q for qrows in queries_by_repo.values() for q in qrows]
    q_text = {q["_id"]: q["text"] for q in q_rows}

    model = CrossEncoder(
        str(snap),
        device="cuda",
        model_kwargs={"dtype": torch.bfloat16},
        trust_remote_code=False,
        use_kernels=False,
        local_files_only=True,
        max_length=max_length,
    )
    pairs: list[tuple[str, str]] = []
    owners: list[tuple[str, str]] = []
    for q in q_rows:
        for did in pool.get(q["_id"], []):
            pairs.append((q_text[q["_id"]], doc_text[did]))
            owners.append((q["_id"], did))
    scores = model.predict(
        pairs, batch_size=batch_size, show_progress_bar=False, convert_to_numpy=True
    )
    nonfinite = int((~np.isfinite(np.asarray(scores, dtype=np.float64))).sum())
    if nonfinite:
        raise RuntimeError(f"{model_repo}: {nonfinite} non-finite scores of {len(scores)}; rankings would be undefined")

    per_query: dict[str, list[tuple[float, str]]] = {}
    for (qid, did), score in zip(owners, scores, strict=True):
        per_query.setdefault(qid, []).append((float(score), did))
    return {
        qid: [did for _, did in sorted(items, key=lambda kv: -kv[0])]
        for qid, items in per_query.items()
    }


def score_maxsim(
    model_repo: str,
    corpus_by_repo: dict[str, list[dict]],
    queries_by_repo: dict[str, list[dict]],
    batch_size: int,
    doc_max_len: int,
    query_max_len: int,
    top_k: int,
) -> dict[str, list[str]]:
    import torch
    from lateon_focus import maxsim_scores

    from teachers.cache import LateOnTeacher

    device = torch.device("cuda")
    teacher = LateOnTeacher(
        common.local_model_snapshot(model_repo, offline=True), device
    )
    rankings: dict[str, list[str]] = {}
    for repo, docs in sorted(corpus_by_repo.items()):
        queries = queries_by_repo.get(repo, [])
        if not queries:
            continue
        d_i8, d_sc = teacher.encode_chunk_int8(
            [d["text"] for d in docs], False, batch_size, doc_max_len
        )
        q_i8, q_sc = teacher.encode_chunk_int8(
            [q["text"] for q in queries], True, batch_size, query_max_len
        )
        d_t = [
            (
                torch.from_numpy(v).to(device).half()
                * torch.from_numpy(s).to(device)[:, None]
                / 127.0
            )
            for v, s in zip(d_i8, d_sc, strict=True)
        ]
        ids = [d["_id"] for d in docs]
        for q, v, s in zip(queries, q_i8, q_sc, strict=True):
            qv = (
                torch.from_numpy(v).to(device).half()
                * torch.from_numpy(s).to(device)[:, None]
                / 127.0
            )
            scores = maxsim_scores(qv, d_t)
            rankings[q["_id"]] = [ids[int(i)] for i in np.argsort(-scores)[:top_k]]
    return rankings


def parse_args() -> argparse.Namespace:
    ap = argparse.ArgumentParser(
        description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter
    )
    ap.add_argument("--kind", choices=["cross", "maxsim"], required=True)
    ap.add_argument(
        "--model",
        required=True,
        help="Pinned Hub repo id (must be in models.lock.json)",
    )
    ap.add_argument("--out", type=Path, required=True)
    ap.add_argument("--split", choices=["dev", "devlarge"], default="dev")
    ap.add_argument("--bench-dir", type=Path, help="Directory with queries/qrels/corpus .jsonl for --split devlarge")
    ap.add_argument("--pool-k", type=int, default=100)
    ap.add_argument("--batch-size", type=int, default=32)
    ap.add_argument(
        "--max-length",
        type=int,
        default=512,
        help="Cross-encoder pair length cap (tokens)",
    )
    ap.add_argument(
        "--doc-max-len", type=int, default=512, help="MaxSim document token cap"
    )
    ap.add_argument(
        "--query-max-len", type=int, default=64, help="MaxSim query token cap"
    )
    return ap.parse_args()


def main() -> None:
    args = parse_args()
    common.harden_env(offline=True)

    import torch
    from focus_eval import (
        fuse_rrf,
        load_focusbench,
        paired_bootstrap_delta,
        rank_bm25,
        score_rankings,
    )

    corpus_by_repo, queries_by_repo, qrels = load_focusbench(
        args.split, allow_final=False, bench_dir=args.bench_dir
    )

    if args.kind == "cross":
        pool, bm25 = build_pool(corpus_by_repo, queries_by_repo, args.pool_k)
        recall = pool_recall(pool, queries_by_repo, qrels)
        pool_sets = {qid: set(ids) for qid, ids in pool.items()}
        bm25_in_pool = {
            qid: [d for d in bm25.get(qid, []) if d in pool_sets.get(qid, set())]
            for qid in pool
        }
        torch.cuda.empty_cache()
        torch.cuda.reset_peak_memory_stats()
        t0 = time.monotonic()
        rankings = score_cross(
            args.model,
            corpus_by_repo,
            queries_by_repo,
            pool,
            args.batch_size,
            args.max_length,
        )
        elapsed = time.monotonic() - t0
        peak_mib = torch.cuda.max_memory_allocated() / MIB
        fused = fuse_rrf(rankings, bm25_in_pool, top_k=args.pool_k)
        bm25_metrics = score_rankings(bm25, corpus_by_repo, queries_by_repo, qrels)
    else:
        recall = None
        bm25 = rank_bm25(corpus_by_repo, queries_by_repo)
        torch.cuda.empty_cache()
        torch.cuda.reset_peak_memory_stats()
        t0 = time.monotonic()
        rankings = score_maxsim(
            args.model,
            corpus_by_repo,
            queries_by_repo,
            args.batch_size,
            args.doc_max_len,
            args.query_max_len,
            top_k=100,
        )
        elapsed = time.monotonic() - t0
        peak_mib = torch.cuda.max_memory_allocated() / MIB
        fused = fuse_rrf(rankings, bm25, top_k=100)
        bm25_metrics = score_rankings(bm25, corpus_by_repo, queries_by_repo, qrels)

    alone = score_rankings(rankings, corpus_by_repo, queries_by_repo, qrels)
    hybrid = score_rankings(fused, corpus_by_repo, queries_by_repo, qrels)
    result: dict[str, Any] = {
        "benchmark": f"FocusBench-{args.split}",
        "kind": args.kind,
        "model": args.model,
        "slug": common.model_slug(args.model),
        "pool": (
            {
                "source": f"RRF top-100 of {GRANITE_SMALL_REPO} and BM25-ident",
                "k": args.pool_k,
                **recall,
            }
            if recall is not None
            else None
        ),
        "batch_size": args.batch_size,
        "max_length": args.max_length if args.kind == "cross" else args.doc_max_len,
        "wallclock_s": round(elapsed, 2),
        "peak_vram_mib_allocated": round(peak_mib, 1),
        "metrics": alone,
        "hybrid_rrf": {
            "metrics": hybrid,
            "delta_vs_bm25_ndcg": paired_bootstrap_delta(
                hybrid["per_query_ndcg"], bm25_metrics["per_query_ndcg"]
            ),
        },
        "bm25_reference": {
            "pooled_ndcg_at_10": bm25_metrics["pooled_ndcg_at_10"],
            "nodoc_ndcg_at_10": bm25_metrics["nodoc_ndcg_at_10"],
            "hasdoc_ndcg_at_10": bm25_metrics["hasdoc_ndcg_at_10"],
        },
    }
    args.out.parent.mkdir(parents=True, exist_ok=True)
    args.out.write_text(
        json.dumps(result, indent=2, sort_keys=True) + "\n", encoding="utf-8"
    )

    p_n = alone["pooled_ndcg_at_10"]
    h_n = hybrid["pooled_ndcg_at_10"]
    print(
        f"[FocusBench-{args.split}] {args.kind} {args.model}: NDCG@10={p_n['mean']:.2f} "
        f"+BM25={h_n['mean']:.2f} nodoc={alone['nodoc_ndcg_at_10']['mean']:.2f} "
        f"hasdoc={alone['hasdoc_ndcg_at_10']['mean']:.2f} "
        f"wall={elapsed:.1f}s peakVRAM={peak_mib:.0f}MiB"
        + (f" pool_recall@100={recall['recall_at_100']:.2f}" if recall else ""),
        flush=True,
    )


if __name__ == "__main__":
    main()
