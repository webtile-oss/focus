#!/usr/bin/env python3
"""Stage 02 of pipeline2: cross-encoder teacher scores for every training candidate.

The pair table is the union, over all training queries, of (query, positive), (query, mined negative) and
(query, retrieved negative). It is written once to pairs.npy and shared by all teachers. Each teacher runs
alone on the GPU in bf16 (its own pinned weights, trust_remote_code=False), scores its pairs in chunks
(resumable: finished chunks are kept), and writes scores.npy aligned with pairs.npy.

CrossEncoder.predict returns the sigmoid of the relevance logit (sentence-transformers default activation), so the
stored scores are probabilities in [0, 1], not logits. build_targets.py converts them back to logits before z-scoring.
The training loss uses the scores only through per-query z-scores and a positive-aware negative filter, never as
vector targets. Every output records the SHA-256 of queries.parquet and docs.parquet it was computed from
(input_fingerprint); build_targets.py refuses scores whose fingerprint differs from the current inputs.
"""

from __future__ import annotations

import argparse
import hashlib
import json
import sys
import time
from pathlib import Path
from typing import Any

import numpy as np
import pyarrow.parquet as pq

EMBED = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(EMBED))
import common  # noqa: E402

TEACHERS = {
    "mxbai": "mixedbread-ai/mxbai-rerank-base-v2",
    "gte": "Alibaba-NLP/gte-reranker-modernbert-base",
    "bgem3": "BAAI/bge-reranker-v2-m3",
}
CHUNK = 20000
MAX_PAIR_LEN = 512
FINGERPRINT_FILES = ("queries.parquet", "docs.parquet")


def sha256_file(path: Path) -> str:
    digest = hashlib.sha256()
    with path.open("rb") as fh:
        for block in iter(lambda: fh.read(1 << 20), b""):
            digest.update(block)
    return digest.hexdigest()


def input_fingerprint(data_dir: Path) -> dict[str, str]:
    """SHA-256 of every table that the pair table and the teacher scores depend on."""
    return {name: sha256_file(data_dir / name) for name in FINGERPRINT_FILES}


def log(msg: str) -> None:
    print(f"[score_teachers {time.strftime('%H:%M:%S')}] {msg}", flush=True)


def build_pairs(data_dir: Path, pairs_path: Path, fingerprint: dict[str, str]) -> tuple[np.ndarray, list[str], list[str]]:
    """Return (pairs[P,2] of query row index and doc row index, query texts, doc texts). Written once per input."""
    q = pq.read_table(data_dir / "queries.parquet", columns=["qid", "pos_ids", "mined_ids", "ret_ids", "query"])
    d = pq.read_table(data_dir / "docs.parquet", columns=["text"])
    doc_texts = d["text"].to_pylist()
    query_texts = q["query"].to_pylist()
    meta_path = pairs_path.with_suffix(".meta.json")
    if pairs_path.exists():
        if not meta_path.exists() or json.loads(meta_path.read_text(encoding="utf-8"))["inputs"] != fingerprint:
            raise SystemExit(f"{pairs_path} was built from other queries/docs; delete it and the teacher/ directory, then rerun")
        arr = np.load(pairs_path)
    else:
        rows: list[tuple[int, int]] = []
        pos = q["pos_ids"].to_pylist()
        mined = q["mined_ids"].to_pylist()
        ret = q["ret_ids"].to_pylist()
        for i in range(len(query_texts)):
            seen: set[int] = set()
            for did in pos[i] + mined[i] + ret[i]:
                if did not in seen:
                    seen.add(did)
                    rows.append((i, did))
        arr = np.asarray(rows, dtype=np.int64).reshape(-1, 2)
        tmp = pairs_path.with_suffix(".tmp.npy")
        np.save(tmp, arr)
        tmp.replace(pairs_path)
        meta_path.write_text(json.dumps({"inputs": fingerprint, "pairs": int(arr.shape[0])}, indent=2, sort_keys=True) + "\n", encoding="utf-8")
    if arr.shape[0] and (int(arr[:, 0].max()) >= len(query_texts) or int(arr[:, 1].max()) >= len(doc_texts)):
        raise SystemExit(f"{pairs_path}: row index outside queries.parquet or docs.parquet")
    return arr, query_texts, doc_texts


def score_teacher(
    name: str,
    repo_id: str,
    pairs: np.ndarray,
    query_texts: list[str],
    doc_texts: list[str],
    out_dir: Path,
    batch_size: int,
    device: str,
    fingerprint: dict[str, str],
) -> dict[str, Any]:
    import torch
    from sentence_transformers import CrossEncoder

    out_dir.mkdir(parents=True, exist_ok=True)
    done_path = out_dir / "scores.done.json"
    inputs_path = out_dir / "inputs.json"
    if inputs_path.exists() and json.loads(inputs_path.read_text(encoding="utf-8")) != fingerprint:
        raise SystemExit(f"{name}: chunks in {out_dir} were computed from other inputs; delete {out_dir} and rerun")
    inputs_path.write_text(json.dumps(fingerprint, indent=2, sort_keys=True) + "\n", encoding="utf-8")
    if done_path.exists():
        log(f"{name}: already scored ({done_path})")
        summary = json.loads(done_path.read_text(encoding="utf-8"))
        if summary.get("inputs") != fingerprint:
            raise SystemExit(f"{name}: scores.done.json was computed from other inputs")
        return summary

    snap = common.local_model_snapshot(repo_id, offline=True)
    model = CrossEncoder(
        str(snap),
        device=device,
        model_kwargs={"dtype": torch.bfloat16},
        trust_remote_code=False,
        local_files_only=True,
        max_length=MAX_PAIR_LEN,
    )
    n = len(pairs)
    n_chunks = (n + CHUNK - 1) // CHUNK
    t0 = time.monotonic()
    if device == "cuda":
        torch.cuda.reset_peak_memory_stats()
    for c in range(n_chunks):
        chunk_path = out_dir / f"chunk_{c:05d}.npy"
        if chunk_path.exists():
            continue
        block = pairs[c * CHUNK : (c + 1) * CHUNK]
        texts = [(query_texts[int(qi)], doc_texts[int(di)]) for qi, di in block]
        scores = model.predict(texts, batch_size=batch_size, show_progress_bar=False, convert_to_numpy=True)
        tmp = chunk_path.with_suffix(".tmp.npy")
        np.save(tmp, np.asarray(scores, dtype=np.float32))
        tmp.replace(chunk_path)
        done = (c + 1) * CHUNK
        el = time.monotonic() - t0
        log(f"{name}: chunk {c + 1}/{n_chunks} pairs={min(done, n)}/{n} rate={min(done, n) / max(el, 1e-6):.1f} pairs/s")
    elapsed = time.monotonic() - t0
    scores_all = np.concatenate([np.load(out_dir / f"chunk_{c:05d}.npy") for c in range(n_chunks)])
    if scores_all.shape[0] != n or not np.isfinite(scores_all).all():
        raise RuntimeError(f"{name}: score table invalid (shape {scores_all.shape}, expected {n})")
    np.save(out_dir / "scores.npy", scores_all)
    peak = round(torch.cuda.max_memory_allocated() / 2**20, 1) if device == "cuda" else 0.0
    summary = {
        "teacher": name,
        "repo": repo_id,
        "sha": common.locked_sha("models", repo_id),
        "pairs": n,
        "inputs": fingerprint,
        "seconds": round(elapsed, 1),
        "pairs_per_s": round(n / max(elapsed, 1e-6), 2),
        "peak_vram_mib": peak,
        "score_mean": round(float(scores_all.mean()), 4),
        "score_std": round(float(scores_all.std()), 4),
    }
    done_path.write_text(json.dumps(summary, indent=2, sort_keys=True) + "\n", encoding="utf-8")
    del model
    torch.cuda.empty_cache() if device == "cuda" else None
    log(f"{name}: done {summary['pairs_per_s']} pairs/s peak={peak} MiB")
    return summary


def main() -> None:
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--teacher", choices=sorted(TEACHERS), required=True)
    ap.add_argument("--data-dir", type=Path, required=True)
    ap.add_argument("--run-dir", type=Path, required=True)
    ap.add_argument("--batch-size", type=int, default=32)
    ap.add_argument("--device", default="cuda")
    args = ap.parse_args()
    common.harden_env(offline=True, cpu_only=args.device == "cpu")
    fingerprint = input_fingerprint(args.data_dir)
    pairs, query_texts, doc_texts = build_pairs(args.data_dir, args.run_dir / "teacher_pairs.npy", fingerprint)
    log(f"pairs={len(pairs)} queries={len(query_texts)} docs={len(doc_texts)}")
    out = args.run_dir / "teacher" / args.teacher
    score_teacher(args.teacher, TEACHERS[args.teacher], pairs, query_texts, doc_texts, out, args.batch_size, args.device, fingerprint)


if __name__ == "__main__":
    main()
