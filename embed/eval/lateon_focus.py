"""Score the LateOn-Code-pretrain ranking teacher on FocusBench dev (MaxSim, per-repo search).

Teacher diagnostic only: answers whether the teacher itself handles guardd's
issue-style queries. Dev split only; the test split is never touched.

Usage (from embed/):
    .venv-ml/bin/python eval/lateon_focus.py --out runs/<run_id>/results/focusbench/dev/lateon-pretrain.json
"""

import argparse
import json
import sys
from pathlib import Path

import numpy as np

sys.path.insert(0, str(Path(__file__).resolve().parent.parent))
sys.path.insert(0, str(Path(__file__).resolve().parent))

from common import harden_env, local_model_snapshot  # noqa: E402

REPO_ID = "lightonai/LateOn-Code-pretrain"


def maxsim_scores(q_vec, d_vecs):
    """Length-normalised MaxSim of one query against a list of docs (all fp16 on GPU)."""
    scores = []
    for d in d_vecs:
        sim = q_vec @ d.T
        scores.append(float(sim.max(dim=1).values.mean()))
    return np.array(scores)


def main() -> None:
    ap = argparse.ArgumentParser()
    ap.add_argument("--out", type=Path, required=True)
    ap.add_argument("--batch-size", type=int, default=64)
    ap.add_argument("--doc-max-len", type=int, default=512)
    ap.add_argument("--query-max-len", type=int, default=64)
    args = ap.parse_args()
    harden_env(offline=True)

    import torch
    from focus_eval import load_focusbench, mrr_at_k, ndcg_at_k
    from teachers.cache import LateOnTeacher

    device = torch.device("cuda")
    teacher = LateOnTeacher(local_model_snapshot(REPO_ID), device)
    corpus_by_repo, queries_by_repo, qrels = load_focusbench("dev", allow_final=False)

    per_query = {}
    for repo, docs in corpus_by_repo.items():
        queries = queries_by_repo.get(repo, [])
        if not queries:
            continue
        d_i8, d_sc = teacher.encode_chunk_int8([d["text"] for d in docs], False, args.batch_size, args.doc_max_len)
        q_i8, q_sc = teacher.encode_chunk_int8([q["text"] for q in queries], True, args.batch_size, args.query_max_len)
        d_t = [
            (torch.from_numpy(v).to(device).half() * torch.from_numpy(s).to(device)[:, None] / 127.0)
            for v, s in zip(d_i8, d_sc, strict=True)
        ]
        ids = [d["_id"] for d in docs]
        for q, v, s in zip(queries, q_i8, q_sc, strict=True):
            qv = torch.from_numpy(v).to(device).half() * torch.from_numpy(s).to(device)[:, None] / 127.0
            scores = maxsim_scores(qv, d_t)
            ranked = [ids[i] for i in np.argsort(-scores)[:10]]
            rels = qrels.get(q["_id"], {})
            per_query[q["_id"]] = {"ndcg": ndcg_at_k(ranked, rels), "mrr": mrr_at_k(ranked, rels), "repo": repo}
        print(f"{repo}: {len(queries)} queries, {len(docs)} symbols", flush=True)

    ndcg = 100 * float(np.mean([v["ndcg"] for v in per_query.values()]))
    mrr = 100 * float(np.mean([v["mrr"] for v in per_query.values()]))
    per_repo = {}
    for v in per_query.values():
        per_repo.setdefault(v["repo"], []).append(v["ndcg"])
    out = {
        "model": REPO_ID,
        "split": "dev",
        "n_queries": len(per_query),
        "pooled_ndcg_at_10": round(ndcg, 3),
        "pooled_mrr_at_10": round(mrr, 3),
        "per_repo_ndcg_at_10": {k: round(100 * float(np.mean(v)), 3) for k, v in per_repo.items()},
    }
    args.out.parent.mkdir(parents=True, exist_ok=True)
    args.out.write_text(json.dumps(out, indent=2) + "\n", encoding="utf-8")
    print(f"[FocusBench-dev] {REPO_ID}: NDCG@10={ndcg:.2f} MRR@10={mrr:.2f} (n={len(per_query)})")


if __name__ == "__main__":
    main()
