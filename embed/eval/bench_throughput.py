#!/usr/bin/env python3
"""Measure steady-state 2,000-item GPU throughput and peak VRAM for all 3 teachers and both students.

Runs strictly offline on real guardd-formatted items from --data-dir (e.g. runs/smoke/data)
with warmup excluded from timing, and projects exact GPU-hour budgets for the 1.2M full run.
"""

from __future__ import annotations

import argparse
import datetime as dt
import gc
import json
import sys
import time
from pathlib import Path
from typing import Any

import numpy as np
import pyarrow.parquet as pq

sys.path.insert(0, str(Path(__file__).resolve().parent.parent))
sys.path.insert(0, str(Path(__file__).resolve().parent.parent / "teachers"))
sys.path.insert(0, str(Path(__file__).resolve().parent.parent / "train"))

import common  # noqa: E402


def bench_teacher(teacher: str, queries: list[str], docs: list[str], batch_size: int, device: Any) -> dict[str, Any]:
    import torch
    from cache import TEACHER_REPOS, DenseTeacher, LateOnTeacher  # noqa: E402

    repo = TEACHER_REPOS[teacher]
    sha = common.locked_sha("models", repo)
    snap = common.local_model_snapshot(repo, revision=sha, offline=True)

    gc.collect()
    torch.cuda.empty_cache()
    torch.cuda.reset_peak_memory_stats()

    if teacher == "lateon":
        runner: Any = LateOnTeacher(snap, device)
        # Warmup
        runner.encode_chunk_int8(queries[:64], is_query=True, batch_size=batch_size * 2, max_len=128)
        runner.encode_chunk_int8(docs[:64], is_query=False, batch_size=batch_size, max_len=384)
        torch.cuda.synchronize()
        torch.cuda.reset_peak_memory_stats()

        t0 = time.monotonic()
        qv, _ = runner.encode_chunk_int8(queries, is_query=True, batch_size=batch_size * 2, max_len=128)
        torch.cuda.synchronize()
        tq = time.monotonic() - t0

        t1 = time.monotonic()
        dv, _ = runner.encode_chunk_int8(docs, is_query=False, batch_size=batch_size, max_len=384)
        torch.cuda.synchronize()
        td = time.monotonic() - t1

        avg_q_toks = float(np.mean([v.shape[0] for v in qv]))
        avg_d_toks = float(np.mean([v.shape[0] for v in dv]))
        extra = {
            "avg_q_toks": round(avg_q_toks, 1),
            "avg_d_toks": round(avg_d_toks, 1),
            "est_disk_gb_1p2m": round((1_210_000 * avg_q_toks + 1_250_000 * avg_d_toks) * 130 / 1e9, 2),
        }
    else:
        runner = DenseTeacher(teacher, snap, device)
        runner.encode_chunk(queries[:64], is_query=True, batch_size=batch_size * 2, max_len=128)
        runner.encode_chunk(docs[:64], is_query=False, batch_size=batch_size, max_len=384)
        torch.cuda.synchronize()
        torch.cuda.reset_peak_memory_stats()

        t0 = time.monotonic()
        runner.encode_chunk(queries, is_query=True, batch_size=batch_size * 2, max_len=128)
        torch.cuda.synchronize()
        tq = time.monotonic() - t0

        t1 = time.monotonic()
        runner.encode_chunk(docs, is_query=False, batch_size=batch_size, max_len=384)
        torch.cuda.synchronize()
        td = time.monotonic() - t1
        extra = {}

    peak_gb = round(torch.cuda.max_memory_allocated() / 1e9, 2)
    del runner
    gc.collect()
    torch.cuda.empty_cache()

    q_rate = len(queries) / max(tq, 1e-6)
    d_rate = len(docs) / max(td, 1e-6)
    est_h = (1_210_000 / q_rate + 1_250_000 / d_rate) / 3600.0
    res = {
        "repo": repo,
        "sha": sha,
        "n_queries": len(queries),
        "n_docs": len(docs),
        "query_texts_per_s": round(q_rate, 1),
        "doc_texts_per_s": round(d_rate, 1),
        "combined_texts_per_s": round((len(queries) + len(docs)) / max(tq + td, 1e-6), 1),
        "peak_vram_gb": peak_gb,
        "est_gpu_hours_1p2m": round(est_h, 2),
        **extra,
    }
    print(
        f"[bench:teacher:{teacher}] q={res['query_texts_per_s']} txt/s, d={res['doc_texts_per_s']} txt/s, "
        f"peak={peak_gb} GB, est_1.2M={res['est_gpu_hours_1p2m']} GPU-h",
        flush=True,
    )
    return res


def bench_student(
    repo: str,
    queries: list[str],
    docs: list[str],
    s1_bs: int,
    s2_bs: int,
    s2_micro_q: int,
    s2_micro_d: int,
    device: Any,
) -> dict[str, Any]:
    import torch
    import torch.nn as nn
    from distill import compute_stage2_loss, cosine_loss, encode_texts_grad, parse_mrl_dims  # noqa: E402
    from transformers import AutoModel, AutoTokenizer

    sha = common.locked_sha("models", repo)
    snap = str(common.local_model_snapshot(repo, revision=sha, offline=True))

    gc.collect()
    torch.cuda.empty_cache()
    torch.cuda.reset_peak_memory_stats()

    tok = AutoTokenizer.from_pretrained(snap, trust_remote_code=False, local_files_only=True)
    model = AutoModel.from_pretrained(snap, dtype=torch.float32, trust_remote_code=False, use_kernels=False, local_files_only=True).to(device).train()
    mrl_dims = parse_mrl_dims(int(model.config.hidden_size), None)

    # --- Stage 1 steady-state benchmark on 2,000 pairs ---
    proj = nn.ModuleDict(
        {
            f"{t}_{m}": nn.Linear(m, d, bias=False).to(device)
            for t, d in (("f2llm", 896), ("gemma2", 768))
            for m in mrl_dims
        }
    )
    opt = torch.optim.AdamW(list(model.parameters()) + list(proj.parameters()), lr=3e-4)

    n = len(queries)
    # Warmup 2 steps
    for step_i in range(2):
        qb = queries[step_i * s1_bs : (step_i + 1) * s1_bs]
        db = docs[step_i * s1_bs : (step_i + 1) * s1_bs]
        opt.zero_grad(set_to_none=True)
        eq = encode_texts_grad(model, tok, qb, 128, device)
        ed = encode_texts_grad(model, tok, db, 384, device)
        loss = eq.new_zeros(())
        for t, d in (("f2llm", 896), ("gemma2", 768)):
            tq = torch.randn((len(qb), d), device=device)
            td = torch.randn((len(db), d), device=device)
            for m in mrl_dims:
                loss = loss + 0.5 * (cosine_loss(proj[f"{t}_{m}"](eq[:, :m].float()), tq) + cosine_loss(proj[f"{t}_{m}"](ed[:, :m].float()), td))
        (loss / (2 * len(mrl_dims))).backward()
        opt.step()

    torch.cuda.synchronize()
    torch.cuda.reset_peak_memory_stats()
    t0 = time.monotonic()
    s1_count = 0
    for s in range(0, n, s1_bs):
        qb = queries[s : s + s1_bs]
        db = docs[s : s + s1_bs]
        if len(qb) < 2:
            continue
        opt.zero_grad(set_to_none=True)
        eq = encode_texts_grad(model, tok, qb, 128, device)
        ed = encode_texts_grad(model, tok, db, 384, device)
        loss = eq.new_zeros(())
        for t, d in (("f2llm", 896), ("gemma2", 768)):
            tq = torch.randn((len(qb), d), device=device)
            td = torch.randn((len(db), d), device=device)
            for m in mrl_dims:
                loss = loss + 0.5 * (cosine_loss(proj[f"{t}_{m}"](eq[:, :m].float()), tq) + cosine_loss(proj[f"{t}_{m}"](ed[:, :m].float()), td))
        (loss / (2 * len(mrl_dims))).backward()
        opt.step()
        s1_count += len(qb)
    torch.cuda.synchronize()
    t_s1 = time.monotonic() - t0
    s1_peak = round(torch.cuda.max_memory_allocated() / 1e9, 2)
    del proj, opt
    gc.collect()
    torch.cuda.empty_cache()

    # --- Stage 2 steady-state benchmark on 2,000 rows (1 pos + 4 hard negatives, GradCache) ---
    opt2 = torch.optim.AdamW(model.parameters(), lr=1e-4)

    def _s2_step(start: int, end: int) -> None:
        cur_b = end - start
        qb = queries[start:end]
        # 5 docs per query (1 pos + 4 negs drawn cyclically from real docs)
        df = [docs[(start + i + j * 37) % len(docs)] for i in range(cur_b) for j in range(5)]
        z_tgt = torch.randn((cur_b, 4), device=device)
        q_chunks, d_chunks = [], []
        with torch.no_grad():
            for qs in range(0, cur_b, s2_micro_q):
                q_chunks.append(encode_texts_grad(model, tok, qb[qs : qs + s2_micro_q], 128, device).detach())
            for ds in range(0, len(df), s2_micro_d):
                d_chunks.append(encode_texts_grad(model, tok, df[ds : ds + s2_micro_d], 384, device).detach())
        q_leaf = torch.cat(q_chunks, dim=0).detach().requires_grad_(True)
        d_leaf = torch.cat(d_chunks, dim=0).view(cur_b, 5, -1).detach().requires_grad_(True)
        loss, _, _ = compute_stage2_loss(q_leaf, d_leaf, z_tgt, mrl_dims, tau=0.05, lambda_mmse=1.0)
        loss.backward()
        gq = q_leaf.grad.detach()
        gd = d_leaf.grad.detach().view(len(df), -1)
        opt2.zero_grad(set_to_none=True)
        for qs in range(0, cur_b, s2_micro_q):
            qe = min(qs + s2_micro_q, cur_b)
            eq = encode_texts_grad(model, tok, qb[qs:qe], 128, device)
            (eq.float() * gq[qs:qe].float()).sum().backward()
        for ds in range(0, len(df), s2_micro_d):
            de = min(ds + s2_micro_d, len(df))
            ed = encode_texts_grad(model, tok, df[ds:de], 384, device)
            (ed.float() * gd[ds:de].float()).sum().backward()
        torch.nn.utils.clip_grad_norm_(model.parameters(), 1.0)
        opt2.step()

    _s2_step(0, min(s2_bs, n))
    torch.cuda.synchronize()
    torch.cuda.reset_peak_memory_stats()

    t1 = time.monotonic()
    s2_count = 0
    for s in range(0, n, s2_bs):
        e = min(s + s2_bs, n)
        if e - s < 2:
            continue
        _s2_step(s, e)
        s2_count += (e - s)
    torch.cuda.synchronize()
    t_s2 = time.monotonic() - t1
    s2_peak = round(torch.cuda.max_memory_allocated() / 1e9, 2)

    del model, tok, opt2
    gc.collect()
    torch.cuda.empty_cache()

    s1_rate = s1_count / max(t_s1, 1e-6)
    s2_rate = s2_count / max(t_s2, 1e-6)
    # Full run assumes ~1.1M surviving mined rows (after all-3-teachers drop):
    # Stage 1 = 2 epochs, Stage 2 = 1 epoch with 4 hard negatives.
    est_s1_h = (2 * 1_100_000 / s1_rate) / 3600.0
    est_s2_h = (1 * 1_100_000 / s2_rate) / 3600.0
    res = {
        "repo": repo,
        "sha": sha,
        "mrl_dims": mrl_dims,
        "n_items": n,
        "stage1_pairs_per_s": round(s1_rate, 1),
        "stage1_peak_vram_gb": s1_peak,
        "stage2_rows_per_s": round(s2_rate, 1),
        "stage2_peak_vram_gb": s2_peak,
        "est_stage1_gpu_hours_1p1m_2ep": round(est_s1_h, 2),
        "est_stage2_gpu_hours_1p1m_1ep": round(est_s2_h, 2),
        "est_total_gpu_hours": round(est_s1_h + est_s2_h, 2),
    }
    print(
        f"[bench:student:{repo}] S1={res['stage1_pairs_per_s']} pairs/s ({s1_peak} GB), "
        f"S2(4-neg)={res['stage2_rows_per_s']} rows/s ({s2_peak} GB), "
        f"est_total={res['est_total_gpu_hours']} GPU-h",
        flush=True,
    )
    return res


def main() -> None:
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument("--data-dir", type=Path, required=True)
    ap.add_argument("--out", type=Path, required=True)
    ap.add_argument("--n", type=int, default=2000)
    args = ap.parse_args()

    common.harden_env(offline=True)
    import torch

    device = torch.device("cuda")
    torch.backends.cuda.matmul.allow_tf32 = True

    train_tbl = pq.read_table(args.data_dir / "train.parquet", columns=["query", "pos_text"])
    n = min(args.n, train_tbl.num_rows)
    queries = train_tbl["query"].to_pylist()[:n]
    docs = train_tbl["pos_text"].to_pylist()[:n]

    teachers = {
        "f2llm": bench_teacher("f2llm", queries, docs, batch_size=64, device=device),
        "gemma2": bench_teacher("gemma2", queries, docs, batch_size=64, device=device),
        "lateon": bench_teacher("lateon", queries, docs, batch_size=64, device=device),
    }
    students = {
        "ettin-17m": bench_student("jhu-clsp/ettin-encoder-17m", queries, docs, 64, 128, 64, 32, device),
        "ettin-32m": bench_student("jhu-clsp/ettin-encoder-32m", queries, docs, 32, 128, 32, 16, device),
    }

    # Ablations: 4 runs of 17m on 250k rows (2 ep S1 + 1 ep S2).
    s1_17 = students["ettin-17m"]["stage1_pairs_per_s"]
    s2_17 = students["ettin-17m"]["stage2_rows_per_s"]
    est_abl_h = round(4 * ((2 * 250_000 / s1_17) + (250_000 / s2_17)) / 3600.0, 2)

    t_sum = sum(v["est_gpu_hours_1p2m"] for v in teachers.values())
    total_no_32m = round(t_sum + 0.15 + students["ettin-17m"]["est_total_gpu_hours"] + est_abl_h + 0.25 + 1.0, 2)
    total_with_32m = round(total_no_32m + students["ettin-32m"]["est_total_gpu_hours"], 2)

    out = {
        "measured_at": dt.datetime.now(dt.UTC).isoformat(timespec="seconds"),
        "gpu": torch.cuda.get_device_name(0),
        "n_items": n,
        "teachers": teachers,
        "students": students,
        "estimates_gpu_hours": {
            "teacher_cache_f2llm": teachers["f2llm"]["est_gpu_hours_1p2m"],
            "teacher_cache_gemma2": teachers["gemma2"]["est_gpu_hours_1p2m"],
            "teacher_cache_lateon": teachers["lateon"]["est_gpu_hours_1p2m"],
            "mine_hard_negs_est": 0.15,
            "student_17m": students["ettin-17m"]["est_total_gpu_hours"],
            "ablations_4x250k_17m": est_abl_h,
            "static_tier_est": 0.25,
            "student_32m_conditional": students["ettin-32m"]["est_total_gpu_hours"],
            "evals_mteb_and_focusbench_est": 1.0,
            "total_without_32m": total_no_32m,
            "total_with_32m": total_with_32m,
        },
    }
    args.out.parent.mkdir(parents=True, exist_ok=True)
    args.out.write_text(json.dumps(out, indent=2, sort_keys=True) + "\n", encoding="utf-8")
    print(f"[bench] wrote {args.out}: total_without_32m={total_no_32m}h, total_with_32m={total_with_32m}h", flush=True)


if __name__ == "__main__":
    main()
