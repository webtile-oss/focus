#!/usr/bin/env python3
"""Throughput test for the run-3 trainer (T8): tokens per second and GPU-hours per epoch.

Each measured step is one real GradCache training step of the trainer (bf16 autocast, fp32 master
weights, gradient checkpointing, AdamW): B queries of exactly --query-len tokens and B x
--docs-per-query documents of exactly --doc-len tokens, with the stage A loss (teacher embedding
matching through 768/512/256/128 -> --teacher-dim heads, score KL, InfoNCE) and optionally the
frozen-base forward pass for self-distillation (--with-base). Inputs are random token ids at full
length with no padding, so the numbers are a worst case for real texts, which are often shorter.

GPU-hours per epoch = (--n-queries / B) x measured seconds per step / 3600. The default
--n-queries is the FocusBench-domain query count from PLAN-RUN3.md section 3 (133,104); pass the
real count once T7 has built the data.

Usage (from embed/; one GPU job at a time, check `nvidia-smi` and webtile-* units first):
    .venv-ml/bin/python train3/throughput.py --device cuda --doc-lens 1024 2048 --out runs/t8/throughput.json
CPU smoke test of the code path with a tiny random model (no GPU, no download):
    .venv-ml/bin/python train3/throughput.py --tiny --device cpu --query-len 16 --doc-lens 32 --batch-queries 4
"""

from __future__ import annotations

import argparse
import json
import os
import sys
import time
from pathlib import Path
from typing import Any

import torch

sys.path.insert(0, str(Path(__file__).resolve().parent.parent))
from train3 import gradcache, losses, modeling, tiny

PLAN_FOCUSBENCH_QUERIES = 133_104


def random_chunks(
    n: int, length: int, micro: int, vocab: int, gen: torch.Generator
) -> list[dict[str, torch.Tensor]]:
    ids = torch.randint(10, vocab, (n, length), generator=gen)
    return [
        {
            "input_ids": ids[i : i + micro],
            "attention_mask": torch.ones_like(ids[i : i + micro]),
        }
        for i in range(0, n, micro)
    ]


def measure(
    args: argparse.Namespace, model: Any, base: Any, doc_len: int, device: torch.device
) -> dict[str, Any]:
    dims = args.mrl_dims
    b, k = args.batch_queries, args.docs_per_query
    vocab = int(model.config.text_config.vocab_size)
    gen = torch.Generator().manual_seed(0)
    heads = torch.nn.ModuleDict(
        {str(d): torch.nn.Linear(d, args.teacher_dim, bias=False) for d in dims}
    ).to(device)
    head_map = {d: heads[str(d)] for d in dims}
    opt = torch.optim.AdamW(
        [{"params": model.parameters()}, {"params": heads.parameters(), "lr": 1e-3}],
        lr=1e-5,
    )
    cand_cols = torch.arange(b * k, device=device).view(b, k)
    batch = {
        "cand_cols": cand_cols,
        "cand_mask": torch.ones(b, k, dtype=torch.bool, device=device),
        "pos_col": cand_cols[:, 0].clone(),
        "posmask": torch.zeros(b, b * k, dtype=torch.bool, device=device).scatter_(
            1, cand_cols[:, :1], True
        ),
        "teacher_q": torch.randn(b, args.teacher_dim, device=device),
        "teacher_docs": torch.randn(b * k, args.teacher_dim, device=device),
        "teacher_scores": torch.randn(b, k, device=device),
    }
    weights = {
        "teacher_embed": 1.0,
        "teacher_kl": 1.0,
        "infonce": 0.1,
        "self_embed": 1.0 if base is not None else 0.0,
    }
    if device.type == "cuda":
        torch.cuda.reset_peak_memory_stats(device)
    times: list[float] = []
    for step in range(args.warmup + args.steps):
        q_chunks = random_chunks(b, args.query_len, args.micro_q, vocab, gen)
        d_chunks = random_chunks(b * k, doc_len, args.micro_d, vocab, gen)
        if device.type == "cuda":
            torch.cuda.synchronize(device)
        t0 = time.perf_counter()
        base_q = base_d = None
        if base is not None:
            with torch.no_grad():
                base_q = torch.cat(
                    [modeling.encode_pooled(base, c, device, True) for c in q_chunks]
                )
                base_d = torch.cat(
                    [modeling.encode_pooled(base, c, device, True) for c in d_chunks]
                )

        def loss_fn(
            leaves: list[torch.Tensor], bq: Any = base_q, bd: Any = base_d
        ) -> Any:
            return losses.combined_loss(
                leaves[0],
                leaves[1],
                batch,
                weights,
                dims,
                0.05,
                0.05,
                0.05,
                head_map,
                bq,
                bd,
            )

        opt.zero_grad(set_to_none=True)
        gradcache.gradcache_step(
            lambda enc: modeling.encode_pooled(model, enc, device, True),
            [q_chunks, d_chunks],
            loss_fn,
            device,
        )
        opt.step()
        if device.type == "cuda":
            torch.cuda.synchronize(device)
        if step >= args.warmup:
            times.append(time.perf_counter() - t0)
    step_s = sum(times) / len(times)
    q_tokens, d_tokens = b * args.query_len, b * k * doc_len
    hours = (args.n_queries / b) * step_s / 3600.0
    return {
        "doc_len": doc_len,
        "query_len": args.query_len,
        "batch_queries": b,
        "docs_per_query": k,
        "with_base": base is not None,
        "step_seconds": round(step_s, 4),
        "step_seconds_all": [round(t, 4) for t in times],
        "tokens_per_step": q_tokens + d_tokens,
        "tokens_per_s": round((q_tokens + d_tokens) / step_s, 1),
        "queries_per_s": round(b / step_s, 3),
        "n_queries": args.n_queries,
        "gpu_hours_per_epoch": round(hours, 3),
        "peak_memory_gib": round(torch.cuda.max_memory_allocated(device) / 2**30, 3)
        if device.type == "cuda"
        else None,
    }


def main() -> None:
    ap = argparse.ArgumentParser(
        description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter
    )
    ap.add_argument("--device", default="cuda")
    ap.add_argument("--model-path", help="default: pinned embeddinggemma-2 snapshot")
    ap.add_argument(
        "--tiny",
        action="store_true",
        help="tiny random model (CPU smoke test of this script)",
    )
    ap.add_argument("--query-len", type=int, default=512)
    ap.add_argument("--doc-lens", type=int, nargs="+", default=[1024, 2048])
    ap.add_argument("--batch-queries", type=int, default=64)
    ap.add_argument(
        "--docs-per-query", type=int, default=8, help="positive plus hard negatives"
    )
    ap.add_argument("--micro-q", type=int, default=32)
    ap.add_argument("--micro-d", type=int, default=4)
    ap.add_argument("--teacher-dim", type=int, default=2560)
    ap.add_argument(
        "--with-base",
        action="store_true",
        help="include the frozen-base forward (self-distillation)",
    )
    ap.add_argument("--steps", type=int, default=3)
    ap.add_argument("--warmup", type=int, default=1)
    ap.add_argument("--n-queries", type=int, default=PLAN_FOCUSBENCH_QUERIES)
    ap.add_argument("--out", type=Path)
    args = ap.parse_args()
    import common

    common.harden_env(offline=True, cpu_only=args.device == "cpu")
    device = torch.device(args.device)
    if args.tiny:
        model_dir = tiny.write_tiny_model(
            Path(os.environ["TMPDIR"]) / "train3-throughput-tiny"
        )
        args.mrl_dims = tiny.TINY_MRL_DIMS
    else:
        model_dir = modeling.resolve_student_dir(args.model_path)
        args.mrl_dims = [768, 512, 256, 128]
    model, _tok = modeling.load_student(model_dir, device)
    modeling.enable_gradient_checkpointing(model)
    model.train()
    base = None
    if args.with_base:
        base, _ = modeling.load_student(model_dir, device)
        base = (
            (base.to(torch.bfloat16) if device.type == "cuda" else base)
            .eval()
            .requires_grad_(False)
        )
    results = [measure(args, model, base, dl, device) for dl in args.doc_lens]
    report = {
        "device": torch.cuda.get_device_name(device)
        if device.type == "cuda"
        else "cpu",
        "model_dir": str(model_dir),
        "tiny": args.tiny,
        "note": "random token ids at full length, no padding: worst case for real texts",
        "results": results,
    }
    text = json.dumps(report, indent=2)
    print(text)
    if args.out:
        args.out.parent.mkdir(parents=True, exist_ok=True)
        args.out.write_text(text + "\n", encoding="utf-8")


if __name__ == "__main__":
    main()
