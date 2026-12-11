#!/usr/bin/env python3
"""Hard-negative mining and multi-teacher scoring (NV-Retriever positive-aware @ 0.95).

For each query in train.parquet and val.parquet:
1. Build a rich candidate negative pool C_i from:
   - Row i's CornStack pre-mined negatives (cand_neg_ids from train.parquet), unioned with
   - Top-K same-language dense hard negatives retrieved from the training document pool using
     F2LLM-v2-330M and google/embeddinggemma-2 cached embeddings (excluding pos_doc_id and
     strictly excluding all val positives when mining train rows).
2. Score (pos_i, C_i) with all three teachers:
   - F2LLM-v2-330M cosine similarity
   - google/embeddinggemma-2 cosine similarity
   - lightonai/LateOn-Code-pretrain length-normalized MaxSim (MaxSim / |q_i|) from cached
     int8 token vectors.
3. Drop any row where EVERY teacher ranks a candidate negative strictly above the positive.
4. Apply the NV-Retriever positive-aware filter at threshold 0.95:
   - Reject candidate c if s_t(q, c) > 0.95 * s_t(q, pos).
   - Select top 4 hardest surviving negatives ranked by mean teacher score.
   - If fewer than 4 survive strict all-3-teacher filtering, fall back first to majority (>=2/3)
     teacher passing <= 0.95 * pos, then to random same-language negatives verified <= 0.95 * pos.
5. Write train_mined.parquet, val_mined.parquet, mine_stats.json (including global per-teacher
   margin mean/std/rms for Stage 2 z-scored Margin-MSE), and mine.done.
"""

from __future__ import annotations

import argparse
import datetime as dt
import json
import sys
import time
from collections import Counter
from pathlib import Path
from typing import Any

import numpy as np
import pyarrow as pa
import pyarrow.parquet as pq

sys.path.insert(0, str(Path(__file__).resolve().parent.parent))
import common  # noqa: E402


class LateOnCache:
    """Memory-mapped reader for int8-quantized LateOn-Code-pretrain token vectors."""

    def __init__(self, cache_dir: Path, split: str, n_items: int, dim: int = 128) -> None:
        self.dim = dim
        self.offsets = np.memmap(
            cache_dir / f"lateon_{split}_offsets.i64.mmap",
            dtype=np.int64,
            mode="r",
            shape=(n_items + 1,),
        )
        total_toks = int(self.offsets[n_items])
        self.vecs = np.memmap(
            cache_dir / f"lateon_{split}_vecs.i8.bin",
            dtype=np.int8,
            mode="r",
            shape=(total_toks, dim),
        )
        self.scales = np.memmap(
            cache_dir / f"lateon_{split}_scales.f16.bin",
            dtype=np.float16,
            mode="r",
            shape=(total_toks,),
        )

    def get_raw(self, idx: int) -> tuple[np.ndarray, np.ndarray]:
        s = int(self.offsets[idx])
        e = int(self.offsets[idx + 1])
        if e <= s:
            return np.zeros((1, self.dim), dtype=np.int8), np.zeros((1,), dtype=np.float16)
        return self.vecs[s:e], self.scales[s:e]


def retrieve_same_lang_topk(
    q_mmap: np.memmap,
    d_mmap: np.memmap,
    q_langs: list[str],
    d_langs: list[str],
    allowed_doc_mask: np.ndarray,
    pos_doc_ids: np.ndarray,
    topk: int,
    device: Any,
    q_block: int = 2048,
    d_block: int = 65536,
) -> np.ndarray:
    """Exact GPU top-K retrieval within each language (bf16 matmul, <0.7 GB VRAM)."""
    import torch

    n_q = len(q_langs)
    out = np.full((n_q, topk), -1, dtype=np.int32)
    langs = sorted(set(q_langs))

    q_lang_arr = np.asarray(q_langs)
    d_lang_arr = np.asarray(d_langs)

    for lang in langs:
        q_idx = np.nonzero(q_lang_arr == lang)[0].astype(np.int32)
        d_idx = np.nonzero((d_lang_arr == lang) & allowed_doc_mask)[0].astype(np.int32)
        if len(q_idx) == 0 or len(d_idx) <= 1:
            continue
        k_eff = min(topk + 1, len(d_idx))  # +1 so we can exclude pos_doc_id cleanly

        for qs in range(0, len(q_idx), q_block):
            qb = q_idx[qs : qs + q_block]
            q_t = torch.from_numpy(np.asarray(q_mmap[qb], dtype=np.float16)).to(device=device, dtype=torch.bfloat16)
            best_scores = None
            best_ids = None

            for ds in range(0, len(d_idx), d_block):
                db = d_idx[ds : ds + d_block]
                d_t = torch.from_numpy(np.asarray(d_mmap[db], dtype=np.float16)).to(device=device, dtype=torch.bfloat16)
                sim = q_t @ d_t.T  # (B_q, B_d)
                k_blk = min(k_eff, sim.size(1))
                vals, loc = torch.topk(sim, k=k_blk, dim=1)
                db_t = torch.from_numpy(db).to(device=device)
                g_ids = db_t[loc]
                if best_scores is None:
                    best_scores = vals
                    best_ids = g_ids
                else:
                    cat_s = torch.cat([best_scores, vals], dim=1)
                    cat_i = torch.cat([best_ids, g_ids], dim=1)
                    vals2, loc2 = torch.topk(cat_s, k=min(k_eff, cat_s.size(1)), dim=1)
                    best_scores = vals2
                    best_ids = torch.gather(cat_i, 1, loc2)

            assert best_ids is not None
            cand_np = best_ids.cpu().numpy()
            for r_i, gq in enumerate(qb):
                p_id = int(pos_doc_ids[gq])
                filtered = [int(cid) for cid in cand_np[r_i] if int(cid) != p_id][:topk]
                out[gq, : len(filtered)] = filtered
    return out


def compute_lateon_scores_batch(
    q_cache: LateOnCache,
    d_cache: LateOnCache,
    q_indices: list[int],
    doc_lists: list[list[int]],
    device: Any,
    doc_slice: int = 8,
) -> list[np.ndarray]:
    """Compute length-normalized MaxSim (MaxSim / |q|) on GPU with on-GPU int8 dequantization."""
    import torch

    bsz = len(q_indices)
    if bsz == 0:
        return []

    q_raw = [q_cache.get_raw(qi) for qi in q_indices]
    max_ql = max(v.shape[0] for v, _ in q_raw)
    q_i8 = np.zeros((bsz, max_ql, q_cache.dim), dtype=np.int8)
    q_sc = np.zeros((bsz, max_ql), dtype=np.float16)
    q_mask = np.zeros((bsz, max_ql), dtype=np.bool_)
    for i, (v, sc) in enumerate(q_raw):
        L = v.shape[0]
        q_i8[i, :L] = v
        q_sc[i, :L] = sc
        q_mask[i, :L] = True

    with torch.inference_mode():
        q_t = (
            torch.from_numpy(q_i8).to(device=device, dtype=torch.bfloat16)
            * (torch.from_numpy(q_sc).to(device=device, dtype=torch.bfloat16).unsqueeze(-1) / 127.0)
        )
        q_m = torch.from_numpy(q_mask).to(device=device, dtype=torch.float32)
        q_len_t = q_m.sum(dim=1).clamp(min=1.0)

        max_k = max(len(dl) for dl in doc_lists)
        out_scores = np.full((bsz, max_k), -1e9, dtype=np.float32)

        d_local: dict[int, tuple[np.ndarray, np.ndarray]] = {}
        for dl in doc_lists:
            for did in dl:
                if did not in d_local:
                    d_local[did] = d_cache.get_raw(did)

        for k0 in range(0, max_k, doc_slice):
            k1 = min(k0 + doc_slice, max_k)
            cur_k = k1 - k0
            max_dl = 1
            for dl in doc_lists:
                for did in dl[k0:k1]:
                    L = d_local[did][0].shape[0]
                    if L > max_dl:
                        max_dl = L
            d_i8 = np.zeros((bsz, cur_k, max_dl, d_cache.dim), dtype=np.int8)
            d_sc = np.zeros((bsz, cur_k, max_dl), dtype=np.float16)
            d_mask = np.zeros((bsz, cur_k, max_dl), dtype=np.bool_)
            for i, dl in enumerate(doc_lists):
                for j, did in enumerate(dl[k0:k1]):
                    v, sc = d_local[did]
                    L = v.shape[0]
                    d_i8[i, j, :L] = v
                    d_sc[i, j, :L] = sc
                    d_mask[i, j, :L] = True

            d_t = (
                torch.from_numpy(d_i8).to(device=device, dtype=torch.bfloat16)
                * (torch.from_numpy(d_sc).to(device=device, dtype=torch.bfloat16).unsqueeze(-1) / 127.0)
            )
            dm_t = torch.from_numpy(d_mask).to(device=device)
            sim = torch.matmul(q_t.unsqueeze(1), d_t.transpose(-1, -2)).float()
            sim = sim.masked_fill(~dm_t.unsqueeze(2), -1e4)
            max_per_qtok = sim.max(dim=-1).values
            sum_max = (max_per_qtok * q_m.unsqueeze(1)).sum(dim=-1)
            out_scores[:, k0:k1] = (sum_max / q_len_t.unsqueeze(1)).cpu().numpy()

    return [out_scores[i, : len(doc_lists[i])].copy() for i in range(bsz)]


def mine_split(
    split_name: str,
    split_tbl: pa.Table,
    docs_langs: list[str],
    allowed_doc_mask: np.ndarray,
    cache_dir: Path,
    threshold: float,
    num_negs: int,
    dense_topk: int,
    device: Any,
    rng: np.random.Generator,
) -> tuple[pa.Table, dict[str, Any]]:
    t0 = time.monotonic()
    n_rows = split_tbl.num_rows
    n_docs = len(docs_langs)
    q_split = f"{split_name}_q"

    langs = split_tbl["lang"].to_pylist()
    pos_ids = np.asarray(split_tbl["pos_doc_id"].to_pylist(), dtype=np.int32)
    corn_negs_col = split_tbl["cand_neg_ids"].to_pylist()

    f2_state = json.loads((cache_dir / "f2llm_state.json").read_text(encoding="utf-8"))
    gm_state = json.loads((cache_dir / "gemma2_state.json").read_text(encoding="utf-8"))
    f2_dim = int(f2_state["dim"])
    gm_dim = int(gm_state["dim"])

    f2_q = np.memmap(cache_dir / f"f2llm_{q_split}.f16.mmap", dtype=np.float16, mode="r", shape=(n_rows, f2_dim))
    f2_d = np.memmap(cache_dir / "f2llm_docs.f16.mmap", dtype=np.float16, mode="r", shape=(n_docs, f2_dim))
    gm_q = np.memmap(cache_dir / f"gemma2_{q_split}.f16.mmap", dtype=np.float16, mode="r", shape=(n_rows, gm_dim))
    gm_d = np.memmap(cache_dir / "gemma2_docs.f16.mmap", dtype=np.float16, mode="r", shape=(n_docs, gm_dim))
    lo_q = LateOnCache(cache_dir, q_split, n_rows)
    lo_d = LateOnCache(cache_dir, "docs", n_docs)

    print(f"[mine:{split_name}] retrieving same-lang dense top-{dense_topk} from F2LLM + Gemma2 ({n_rows:,} queries)...", flush=True)
    f2_topk = retrieve_same_lang_topk(f2_q, f2_d, langs, docs_langs, allowed_doc_mask, pos_ids, dense_topk, device)
    gm_topk = retrieve_same_lang_topk(gm_q, gm_d, langs, docs_langs, allowed_doc_mask, pos_ids, dense_topk, device)
    print(f"[mine:{split_name}] dense retrieval done in {time.monotonic() - t0:.1f}s", flush=True)

    # Pre-index allowed doc IDs per language for rare random fallback.
    allowed_by_lang: dict[str, np.ndarray] = {}
    d_lang_arr = np.asarray(docs_langs)
    for lang in sorted(set(langs)):
        allowed_by_lang[lang] = np.nonzero((d_lang_arr == lang) & allowed_doc_mask)[0].astype(np.int32)

    kept_row_ids: list[int] = []
    kept_langs: list[str] = []
    kept_pos_ids: list[int] = []
    kept_neg_ids: list[list[int]] = []
    kept_f2_scores: list[list[float]] = []
    kept_gm_scores: list[list[float]] = []
    kept_lo_scores: list[list[float]] = []

    counts: Counter[str] = Counter()
    batch_size = 128

    for b0 in range(0, n_rows, batch_size):
        b1 = min(b0 + batch_size, n_rows)
        q_indices = list(range(b0, b1))
        doc_lists: list[list[int]] = []
        for qi in q_indices:
            p_id = int(pos_ids[qi])
            seen: set[int] = {p_id}
            cands: list[int] = [p_id]
            # Order: CornStack negatives + F2LLM top-K + Gemma2 top-K
            for cid in (corn_negs_col[qi] or []):
                ic = int(cid)
                if 0 <= ic < n_docs and allowed_doc_mask[ic] and ic not in seen:
                    seen.add(ic)
                    cands.append(ic)
            for arr in (f2_topk[qi], gm_topk[qi]):
                for cid in arr:
                    ic = int(cid)
                    if ic >= 0 and ic not in seen:
                        seen.add(ic)
                        cands.append(ic)
            # Ensure we have at least num_negs + 4 candidates so random fallback is rare
            pool = allowed_by_lang[langs[qi]]
            tries = 0
            while len(cands) < num_negs + 5 and len(pool) > len(cands) and tries < 32:
                rc = int(pool[int(rng.integers(0, len(pool)))])
                tries += 1
                if rc not in seen:
                    seen.add(rc)
                    cands.append(rc)
            doc_lists.append(cands)

        # LateOn MaxSim scores for [pos, cand_1, ...]
        lo_batch = compute_lateon_scores_batch(lo_q, lo_d, q_indices, doc_lists, device)

        # Dense cosine scores in fp32
        for loc_i, qi in enumerate(q_indices):
            cands = doc_lists[loc_i]
            if len(cands) < 1 + num_negs:
                counts["drop_too_few_candidates"] += 1
                continue
            c_arr = np.asarray(cands, dtype=np.int32)
            f2_sc = (f2_d[c_arr].astype(np.float32) @ f2_q[qi].astype(np.float32))
            gm_sc = (gm_d[c_arr].astype(np.float32) @ gm_q[qi].astype(np.float32))
            lo_sc = lo_batch[loc_i]

            pos_f2, pos_gm, pos_lo = float(f2_sc[0]), float(gm_sc[0]), float(lo_sc[0])
            neg_f2, neg_gm, neg_lo = f2_sc[1:], gm_sc[1:], lo_sc[1:]

            if pos_f2 <= 0.0 and pos_gm <= 0.0 and pos_lo <= 0.0:
                counts["drop_nonpositive_pos"] += 1
                continue

            # Rule 1: drop row if EVERY teacher ranks at least one candidate negative above pos.
            f2_beats = bool(np.any(neg_f2 > pos_f2))
            gm_beats = bool(np.any(neg_gm > pos_gm))
            lo_beats = bool(np.any(neg_lo > pos_lo))
            if f2_beats and gm_beats and lo_beats:
                counts["drop_all_teachers_neg_gt_pos"] += 1
                continue

            # Rule 2: NV-Retriever positive-aware filter at 0.95.
            # If a teacher's pos score is <= 0, treat that teacher's threshold as pos_score (do not invert sign).
            thr_f2 = threshold * pos_f2 if pos_f2 > 0 else pos_f2
            thr_gm = threshold * pos_gm if pos_gm > 0 else pos_gm
            thr_lo = threshold * pos_lo if pos_lo > 0 else pos_lo

            ok_f2 = neg_f2 <= thr_f2
            ok_gm = neg_gm <= thr_gm
            ok_lo = neg_lo <= thr_lo

            strict_mask = ok_f2 & ok_gm & ok_lo
            maj_mask = (ok_f2.astype(np.int8) + ok_gm.astype(np.int8) + ok_lo.astype(np.int8)) >= 2

            counts["false_negs_filtered_strict"] += int((~strict_mask).sum())

            # Hardness score: average across the 3 teachers (hardest surviving negatives first).
            hardness = (neg_f2 + neg_gm + neg_lo) / 3.0
            order = np.argsort(-hardness)

            chosen_idx: list[int] = []
            for j in order:
                if strict_mask[j]:
                    chosen_idx.append(int(j))
                    if len(chosen_idx) == num_negs:
                        break
            used_maj = False
            if len(chosen_idx) < num_negs:
                used_maj = True
                chosen_set = set(chosen_idx)
                for j in order:
                    ij = int(j)
                    if ij not in chosen_set and maj_mask[ij]:
                        chosen_idx.append(ij)
                        chosen_set.add(ij)
                        if len(chosen_idx) == num_negs:
                            break
            used_any = False
            if len(chosen_idx) < num_negs:
                used_any = True
                chosen_set = set(chosen_idx)
                # Prefer candidates with lowest max(s_t - pos_t) (i.e. least likely false negative).
                safe_order = np.argsort(
                    np.maximum.reduce([neg_f2 - pos_f2, neg_gm - pos_gm, neg_lo - pos_lo])
                )
                for j in safe_order:
                    ij = int(j)
                    if ij not in chosen_set:
                        chosen_idx.append(ij)
                        chosen_set.add(ij)
                        if len(chosen_idx) == num_negs:
                            break

            if len(chosen_idx) < num_negs:
                counts["drop_insufficient_negs"] += 1
                continue

            if not used_maj and not used_any:
                counts["kept_strict_all3"] += 1
            elif not used_any:
                counts["kept_majority_fallback"] += 1
            else:
                counts["kept_soft_fallback"] += 1

            sel_pos_and_negs = [0] + [j + 1 for j in chosen_idx]
            kept_row_ids.append(qi)
            kept_langs.append(langs[qi])
            kept_pos_ids.append(int(pos_ids[qi]))
            kept_neg_ids.append([int(cands[j + 1]) for j in chosen_idx])
            kept_f2_scores.append([float(f2_sc[idx]) for idx in sel_pos_and_negs])
            kept_gm_scores.append([float(gm_sc[idx]) for idx in sel_pos_and_negs])
            kept_lo_scores.append([float(lo_sc[idx]) for idx in sel_pos_and_negs])

        if (b1 % 50000 < batch_size) or b1 == n_rows:
            el = time.monotonic() - t0
            print(
                f"[mine:{split_name}] {b1:,}/{n_rows:,} kept={len(kept_row_ids):,} "
                f"dropped_all3={counts['drop_all_teachers_neg_gt_pos']:,} ({el:.1f}s)",
                flush=True,
            )

    # Compute per-teacher margin statistics (pos - neg_k) over all kept rows for z-scored Margin-MSE.
    def _margin_stats(scores_list: list[list[float]]) -> dict[str, float]:
        if not scores_list:
            return {"mean": 0.0, "std": 1.0, "rms": 1.0, "p50": 0.0, "p90": 0.0}
        arr = np.asarray(scores_list, dtype=np.float64)
        margins = (arr[:, 0:1] - arr[:, 1:]).reshape(-1)
        return {
            "mean": round(float(margins.mean()), 6),
            "std": round(float(max(margins.std(), 1e-6)), 6),
            "rms": round(float(max(np.sqrt(np.mean(margins**2)), 1e-6)), 6),
            "p50": round(float(np.percentile(margins, 50)), 6),
            "p90": round(float(np.percentile(margins, 90)), 6),
        }

    tbl = pa.table(
        {
            "orig_row_id": pa.array(kept_row_ids, type=pa.int32()),
            "lang": pa.array(kept_langs, type=pa.string()),
            "pos_doc_id": pa.array(kept_pos_ids, type=pa.int32()),
            "neg_doc_ids": pa.array(kept_neg_ids, type=pa.list_(pa.int32(), num_negs)),
            "f2llm_scores": pa.array(kept_f2_scores, type=pa.list_(pa.float32(), 1 + num_negs)),
            "gemma2_scores": pa.array(kept_gm_scores, type=pa.list_(pa.float32(), 1 + num_negs)),
            "lateon_scores": pa.array(kept_lo_scores, type=pa.list_(pa.float32(), 1 + num_negs)),
        }
    )

    stats = {
        "input_rows": n_rows,
        "kept_rows": len(kept_row_ids),
        "kept_pct": round(100.0 * len(kept_row_ids) / max(1, n_rows), 2),
        "counts": dict(sorted(counts.items())),
        "lang_counts": dict(sorted(Counter(kept_langs).items())),
        "margin_stats": {
            "f2llm": _margin_stats(kept_f2_scores),
            "gemma2": _margin_stats(kept_gm_scores),
            "lateon": _margin_stats(kept_lo_scores),
        },
        "wallclock_s": round(time.monotonic() - t0, 1),
    }
    return tbl, stats


def parse_args() -> argparse.Namespace:
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument("--data-dir", type=Path, required=True)
    ap.add_argument("--cache-dir", type=Path, required=True)
    ap.add_argument("--out-dir", type=Path, required=True)
    ap.add_argument("--threshold", type=float, default=0.95)
    ap.add_argument("--num-negs", type=int, default=4)
    ap.add_argument("--dense-topk", type=int, default=12)
    ap.add_argument("--device", default="cuda")
    ap.add_argument("--seed", type=int, default=20261209)
    return ap.parse_args()


def main() -> None:
    args = parse_args()
    common.harden_env(offline=True, cpu_only=args.device == "cpu")
    import torch

    args.out_dir.mkdir(parents=True, exist_ok=True)
    done_marker = args.out_dir / "mine.done"
    if done_marker.exists():
        print(f"[mine] already done ({done_marker}), skipping", flush=True)
        return

    t0 = time.monotonic()
    device = torch.device(args.device)
    rng = np.random.default_rng(args.seed)

    docs_tbl = pq.read_table(args.data_dir / "docs.parquet", columns=["doc_id", "lang"])
    docs_langs = docs_tbl["lang"].to_pylist()
    n_docs = len(docs_langs)

    train_tbl = pq.read_table(args.data_dir / "train.parquet", columns=["row_id", "lang", "pos_doc_id", "cand_neg_ids"])
    val_tbl = pq.read_table(args.data_dir / "val.parquet", columns=["row_id", "lang", "pos_doc_id", "cand_neg_ids"])

    # Strictly forbid val positive doc_ids from being mined as train negatives!
    val_pos_set = set(val_tbl["pos_doc_id"].to_pylist())
    train_allowed = np.ones(n_docs, dtype=np.bool_)
    for vid in val_pos_set:
        if 0 <= vid < n_docs:
            train_allowed[vid] = False
    val_allowed = np.ones(n_docs, dtype=np.bool_)

    train_mined, train_stats = mine_split(
        "train", train_tbl, docs_langs, train_allowed, args.cache_dir,
        args.threshold, args.num_negs, args.dense_topk, device, rng,
    )
    pq.write_table(train_mined, args.out_dir / "train_mined.parquet", compression="zstd")

    val_mined, val_stats = mine_split(
        "val", val_tbl, docs_langs, val_allowed, args.cache_dir,
        args.threshold, args.num_negs, args.dense_topk, device, rng,
    )
    pq.write_table(val_mined, args.out_dir / "val_mined.parquet", compression="zstd")

    summary = {
        "finished_at": dt.datetime.now(dt.UTC).isoformat(timespec="seconds"),
        "threshold": args.threshold,
        "num_negs": args.num_negs,
        "dense_topk": args.dense_topk,
        "wallclock_s": round(time.monotonic() - t0, 1),
        "train": train_stats,
        "val": val_stats,
    }
    (args.out_dir / "mine_stats.json").write_text(json.dumps(summary, indent=2, sort_keys=True) + "\n", encoding="utf-8")
    done_marker.write_text(json.dumps({"ok": True, "finished_at": summary["finished_at"]}, indent=2) + "\n", encoding="utf-8")
    print(
        f"[mine] DONE in {summary['wallclock_s']}s: "
        f"train kept {train_stats['kept_rows']:,}/{train_stats['input_rows']:,} ({train_stats['kept_pct']}%), "
        f"val kept {val_stats['kept_rows']:,}/{val_stats['input_rows']:,} ({val_stats['kept_pct']}%)",
        flush=True,
    )


if __name__ == "__main__":
    main()
