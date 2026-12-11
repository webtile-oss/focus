#!/usr/bin/env python3
"""Stage 04-05 of pipeline2: fine-tune one student (granite-small-r2 or ettin-encoder-32m) on run-2 targets.

Loss per step (GradCache, effective batch B queries, bf16 autocast, fp32 master weights):
- Multi-positive InfoNCE over the batch. Each (query, positive) pair is one slot whose softmax ranges over every
  document in the batch except the query's other positives: its own mined and retrieved negatives plus other
  queries' positives and negatives (in-batch negatives). Averaged over slots and over Matryoshka dims.
- Margin-MSE (weight --lambda-mmse) on the full-dimension cosine margin cos(q,p) - cos(q,n), against the
  z-scored teacher ensemble margin times --margin-scale. Lambda 0 disables it. Teacher scores are never vector targets.
- Matryoshka dims (default 64,128,256 plus the hidden size): InfoNCE is averaged over the dims.

Batches mix two pools (--cornstack-ratio): issue queries (primary) and CornStack queries (docstring-dropout rows).
The ratio is the CornStack share of each batch's queries.

Export (out-dir/export): model.safetensors (fp32), config.json, tokenizer.json, export_meta.json. Pooling is read from
the student's sentence-transformers 1_Pooling config (granite-small-r2: CLS) or defaults to mean (Ettin). The
exported pooling is recorded in export_meta.json and reloaded (trust_remote_code=False) for a parity check.
"""

from __future__ import annotations

import argparse
import datetime as dt
import json
import math
import sys
import time
from pathlib import Path
from typing import Any

import numpy as np
import pyarrow.parquet as pq

EMBED = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(EMBED))
import common  # noqa: E402

MARGIN_SCALE_DEFAULT = 0.05


def log(msg: str) -> None:
    print(f"[train {time.strftime('%H:%M:%S')}] {msg}", flush=True)


def detect_pooling(snap: Path) -> str:
    cfg_path = snap / "1_Pooling" / "config.json"
    if not cfg_path.exists():
        return "mean"
    cfg = json.loads(cfg_path.read_text(encoding="utf-8"))
    if cfg.get("pooling_mode_cls_token"):
        return "cls"
    if cfg.get("pooling_mode_mean_tokens"):
        return "mean"
    raise ValueError(f"unsupported pooling config in {cfg_path}")


def pool(hidden: Any, mask: Any, mode: str) -> Any:
    if mode == "cls":
        return hidden[:, 0]
    m = mask.unsqueeze(-1).to(hidden.dtype)
    return (hidden * m).sum(dim=1) / m.sum(dim=1).clamp(min=1e-6)


def encode(model: Any, tokenizer: Any, texts: list[str], max_len: int, mode: str, device: Any, grad: bool) -> Any:
    import torch

    enc = tokenizer(texts, padding=True, truncation=True, max_length=max_len, return_tensors="pt").to(device)
    with torch.set_grad_enabled(grad), torch.amp.autocast("cuda", dtype=torch.bfloat16, enabled=device.type == "cuda"):
        hidden = model(**enc).last_hidden_state
        return pool(hidden, enc["attention_mask"], mode)


def loss_terms(
    q: Any,
    d: Any,
    slot_q: Any,
    slot_d: Any,
    posmask: Any,
    mm_q: Any,
    mm_pos: Any,
    mm_neg: Any,
    mm_target: Any,
    mrl_dims: list[int],
    tau: float,
    lambda_mmse: float,
) -> tuple[Any, float, float]:
    import torch
    import torch.nn.functional as F

    nce_total = q.new_zeros((), dtype=torch.float32)
    for m in mrl_dims:
        qm = F.normalize(q[:, :m].float(), p=2, dim=-1)
        dm = F.normalize(d[:, :m].float(), p=2, dim=-1)
        logits = (qm @ dm.T)[slot_q] / tau  # (S, D): one row per (query, positive) slot
        mask = posmask[slot_q].clone()
        mask[torch.arange(mask.size(0), device=mask.device), slot_d] = False  # keep the slot's own positive
        logits = logits.masked_fill(mask, -1e4)
        nce_total = nce_total + F.cross_entropy(logits, slot_d)
    nce = nce_total / float(len(mrl_dims))

    qf = F.normalize(q.float(), p=2, dim=-1)
    df = F.normalize(d.float(), p=2, dim=-1)
    if mm_q.numel() > 0:
        margin = (qf[mm_q] * df[mm_pos]).sum(-1) - (qf[mm_q] * df[mm_neg]).sum(-1)
        mmse = F.mse_loss(margin, mm_target)
    else:
        mmse = q.new_zeros((), dtype=torch.float32)
    total = nce + lambda_mmse * mmse
    return total, float(nce.detach().item()), float(mmse.detach().item())


def build_batch(
    rows: list[int],
    rng: np.random.Generator,
    pos_ids: list[list[int]],
    pos_z: list[list[float]],
    neg_ids: list[list[int]],
    neg_z: list[list[float]],
    negs_per_query: int,
    margin_scale: float,
) -> dict[str, Any]:
    doc_col: dict[int, int] = {}
    doc_order: list[int] = []

    def col(did: int) -> int:
        if did not in doc_col:
            doc_col[did] = len(doc_order)
            doc_order.append(did)
        return doc_col[did]

    slot_q: list[int] = []
    slot_d: list[int] = []
    pos_cols_per_q: list[list[int]] = []
    mm_q: list[int] = []
    mm_pos: list[int] = []
    mm_neg: list[int] = []
    mm_target: list[float] = []
    neg_cols_per_q: list[list[int]] = []
    for qi, r in enumerate(rows):
        pcols = [col(p) for p in pos_ids[r]]
        pos_cols_per_q.append(pcols)
        nids = neg_ids[r]
        if len(nids) >= negs_per_query:
            picks = rng.choice(len(nids), size=negs_per_query, replace=False)
        else:
            picks = rng.choice(len(nids), size=negs_per_query, replace=True)
        ncols = []
        for k in picks:
            ncol = col(nids[int(k)])
            ncols.append(ncol)
            for pj, pcol in enumerate(pcols):
                mm_q.append(qi)
                mm_pos.append(pcol)
                mm_neg.append(ncol)
                mm_target.append(margin_scale * (pos_z[r][pj] - neg_z[r][int(k)]))
        neg_cols_per_q.append(ncols)
        for pcol in pcols:
            slot_q.append(qi)
            slot_d.append(pcol)
    n_q = len(rows)
    n_d = len(doc_order)
    posmask = np.zeros((n_q, n_d), dtype=bool)
    for qi, pcols in enumerate(pos_cols_per_q):
        posmask[qi, pcols] = True
    return {
        "doc_ids": doc_order,
        "slot_q": np.asarray(slot_q, dtype=np.int64),
        "slot_d": np.asarray(slot_d, dtype=np.int64),
        "posmask": posmask,
        "mm_q": np.asarray(mm_q, dtype=np.int64),
        "mm_pos": np.asarray(mm_pos, dtype=np.int64),
        "mm_neg": np.asarray(mm_neg, dtype=np.int64),
        "mm_target": np.asarray(mm_target, dtype=np.float32),
    }


def export_student(
    model: Any,
    tokenizer: Any,
    student_repo: str,
    student_sha: str,
    pooling: str,
    mrl_dims: list[int],
    summary: dict[str, Any],
    export_dir: Path,
    device: Any,
) -> dict[str, Any]:
    import torch
    import torch.nn.functional as F
    from safetensors.torch import save_file
    from transformers import AutoModel, AutoTokenizer

    export_dir.mkdir(parents=True, exist_ok=True)
    model.eval()
    probes = [
        "parse command line flags and return error",
        "module.go function ParseFlags\nfunc ParseFlags(args []string) error\n\n{\n\treturn nil\n}",
    ]
    with torch.inference_mode():
        pre = F.normalize(encode(model, tokenizer, probes, 128, pooling, device, grad=False).float(), dim=-1).cpu()
    state = {k: v.detach().cpu().float().contiguous() for k, v in model.state_dict().items()}
    save_file(state, str(export_dir / "model.safetensors"))
    cfg = model.config
    cfg.architectures = ["ModernBertModel"]
    cfg.torch_dtype = "float32"
    cfg.save_pretrained(str(export_dir))
    tokenizer.save_pretrained(str(export_dir))
    meta = {
        "format": "guardd-gomlx-encoder-v1",
        "exported_at": dt.datetime.now(dt.UTC).isoformat(timespec="seconds"),
        "student_base_repo": student_repo,
        "student_base_sha": student_sha,
        "architecture": "ModernBertModel",
        "weights_file": "model.safetensors",
        "weights_dtype": "float32",
        "tokenizer_file": "tokenizer.json",
        "pooling": pooling,
        "normalize": "l2",
        "final_linear": None,
        "custom_code": False,
        "hidden_size": int(cfg.hidden_size),
        "num_hidden_layers": int(cfg.num_hidden_layers),
        "vocab_size": int(cfg.vocab_size),
        "mrl_dims": mrl_dims,
        "teachers": ["mixedbread-ai/mxbai-rerank-base-v2", "Alibaba-NLP/gte-reranker-modernbert-base", "BAAI/bge-reranker-v2-m3"],
        "train": summary,
    }
    re_tok = AutoTokenizer.from_pretrained(str(export_dir), trust_remote_code=False, local_files_only=True)
    re_mdl = AutoModel.from_pretrained(
        str(export_dir),
        dtype=torch.bfloat16 if device.type == "cuda" else torch.float32,
        trust_remote_code=False,
        use_kernels=False,
        local_files_only=True,
    ).to(device).eval()
    with torch.inference_mode():
        post = F.normalize(encode(re_mdl, re_tok, probes, 128, pooling, device, grad=False).float(), dim=-1).cpu()
    max_diff = float((pre - post).abs().max().item())
    if max_diff > 1e-2 or not torch.isfinite(post).all():
        raise RuntimeError(f"export reload verification failed: max_diff={max_diff}")
    meta["export_reload_max_abs_diff"] = round(max_diff, 6)
    meta["safetensors_bytes"] = (export_dir / "model.safetensors").stat().st_size
    (export_dir / "export_meta.json").write_text(json.dumps(meta, indent=2, sort_keys=True) + "\n", encoding="utf-8")
    log(f"export verified: {export_dir} ({meta['safetensors_bytes'] / 1e6:.1f} MB, pooling={pooling}, max_diff={max_diff:.6f})")
    return meta


def parse_args() -> argparse.Namespace:
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--student", required=True, help="pinned Hub repo, e.g. ibm-granite/granite-embedding-small-english-r2")
    ap.add_argument("--data-dir", type=Path, required=True)
    ap.add_argument("--targets", type=Path, required=True, help="targets.parquet from build_targets.py")
    ap.add_argument("--out-dir", type=Path, required=True)
    ap.add_argument("--cornstack-ratio", type=float, default=0.3)
    ap.add_argument("--lambda-mmse", type=float, default=1.0)
    ap.add_argument("--margin-scale", type=float, default=MARGIN_SCALE_DEFAULT)
    ap.add_argument("--negs-per-query", type=int, default=4)
    ap.add_argument("--batch-size", type=int, default=128)
    ap.add_argument("--micro-q", type=int, default=64)
    ap.add_argument("--micro-d", type=int, default=32)
    ap.add_argument("--epochs", type=int, default=1)
    ap.add_argument("--max-issue-queries", type=int, default=0)
    ap.add_argument("--max-cornstack-queries", type=int, default=0)
    ap.add_argument("--lr", type=float, default=1e-4)
    ap.add_argument("--tau", type=float, default=0.05)
    ap.add_argument("--max-q-len", type=int, default=128)
    ap.add_argument("--max-d-len", type=int, default=384)
    ap.add_argument("--mrl-dims", default="", help="comma-separated; default 64,128,256 plus hidden size")
    ap.add_argument("--log-steps", type=int, default=20)
    ap.add_argument("--device", default="cuda")
    ap.add_argument("--seed", type=int, default=20261210)
    return ap.parse_args()


def main() -> None:
    args = parse_args()
    if not 0.0 <= args.cornstack_ratio < 1.0:
        raise SystemExit("--cornstack-ratio must be in [0, 1)")
    if args.lambda_mmse < 0:
        raise SystemExit("--lambda-mmse must be >= 0")
    args.out_dir.mkdir(parents=True, exist_ok=True)
    done = args.out_dir / "train.done.json"
    if done.exists():
        log(f"already done ({done})")
        return
    common.harden_env(offline=True, cpu_only=args.device == "cpu")
    import torch
    from transformers import AutoModel, AutoTokenizer

    torch.manual_seed(args.seed)
    rng = np.random.default_rng(args.seed)
    device = torch.device(args.device)
    student_sha = common.locked_sha("models", args.student)
    snap = common.local_model_snapshot(args.student, revision=student_sha, offline=True)
    pooling = detect_pooling(snap)
    tokenizer = AutoTokenizer.from_pretrained(str(snap), trust_remote_code=False, local_files_only=True)
    weights_format = "safetensors" if (snap / "model.safetensors").exists() else "pytorch_bin"
    model = AutoModel.from_pretrained(
        str(snap), dtype=torch.float32, trust_remote_code=False, use_kernels=False, local_files_only=True
    ).to(device)
    hidden = int(model.config.hidden_size)
    if args.mrl_dims:
        mrl_dims = sorted({int(x) for x in args.mrl_dims.split(",") if x.strip()})
    else:
        mrl_dims = [d for d in (64, 128, 256) if d < hidden] + [hidden]
    if any(d <= 0 or d > hidden for d in mrl_dims):
        raise SystemExit(f"invalid mrl dims {mrl_dims} for hidden={hidden}")
    log(f"student={args.student}@{student_sha[:12]} hidden={hidden} layers={model.config.num_hidden_layers} "
        f"pooling={pooling} mrl={mrl_dims} cs_ratio={args.cornstack_ratio} lambda={args.lambda_mmse}")

    tgt = pq.read_table(args.targets)
    sources = tgt["source"].to_pylist()
    queries = tgt["query"].to_pylist()
    pos_ids = tgt["pos_ids"].to_pylist()
    pos_z = tgt["pos_z"].to_pylist()
    neg_ids = tgt["neg_ids"].to_pylist()
    neg_z = tgt["neg_z"].to_pylist()
    issue_rows = [i for i, s in enumerate(sources) if s == "issue"]
    cs_rows = [i for i, s in enumerate(sources) if s == "cornstack"]
    if args.max_issue_queries:
        issue_rows = issue_rows[: args.max_issue_queries]
    if args.max_cornstack_queries:
        cs_rows = cs_rows[: args.max_cornstack_queries]
    if not issue_rows:
        raise SystemExit("no issue queries in targets")
    if args.cornstack_ratio > 0 and not cs_rows:
        raise SystemExit("cornstack-ratio > 0 but no cornstack queries in targets")
    docs_text = pq.read_table(args.data_dir / "docs.parquet", columns=["text"])["text"].to_pylist()

    n_cs = int(round(args.batch_size * args.cornstack_ratio))
    n_is = args.batch_size - n_cs
    steps_per_epoch = math.ceil(len(issue_rows) / n_is)
    total_steps = steps_per_epoch * args.epochs
    warmup = max(1, int(0.05 * total_steps))
    optimizer = torch.optim.AdamW(model.parameters(), lr=args.lr, weight_decay=0.01)

    def lr_lambda(step: int) -> float:
        if step < warmup:
            return (step + 1) / warmup
        prog = (step - warmup) / max(1, total_steps - warmup)
        return max(0.05, 0.5 * (1.0 + math.cos(math.pi * min(1.0, prog))))

    scheduler = torch.optim.lr_scheduler.LambdaLR(optimizer, lr_lambda)
    model.train()
    if device.type == "cuda":
        torch.cuda.reset_peak_memory_stats()

    is_perm: list[int] = []
    cs_perm: list[int] = []
    is_ptr = 0
    cs_ptr = 0
    step = 0
    last: dict[str, float] = {}
    t0 = time.monotonic()
    rows_seen = 0
    for _epoch in range(args.epochs):
        for _ in range(steps_per_epoch):
            if is_ptr + n_is > len(is_perm):
                is_perm = list(rng.permutation(issue_rows))
                is_ptr = 0
            batch_rows = is_perm[is_ptr : is_ptr + n_is]
            is_ptr += n_is
            if n_cs > 0:
                if cs_ptr + n_cs > len(cs_perm):
                    cs_perm = list(rng.permutation(cs_rows))
                    cs_ptr = 0
                batch_rows = batch_rows + cs_perm[cs_ptr : cs_ptr + n_cs]
                cs_ptr += n_cs
            b = build_batch(
                batch_rows, rng, pos_ids, pos_z, neg_ids, neg_z, args.negs_per_query, args.margin_scale
            )
            q_texts = [queries[r] for r in batch_rows]
            d_texts = [docs_text[did] for did in b["doc_ids"]]

            with torch.no_grad():
                q_chunks = [
                    encode(model, tokenizer, q_texts[i : i + args.micro_q], args.max_q_len, pooling, device, grad=False)
                    for i in range(0, len(q_texts), args.micro_q)
                ]
                d_chunks = [
                    encode(model, tokenizer, d_texts[i : i + args.micro_d], args.max_d_len, pooling, device, grad=False)
                    for i in range(0, len(d_texts), args.micro_d)
                ]
            q_leaf = torch.cat(q_chunks, dim=0).detach().requires_grad_(True)
            d_leaf = torch.cat(d_chunks, dim=0).detach().requires_grad_(True)
            slot_q_t = torch.from_numpy(b["slot_q"]).to(device)
            slot_d_t = torch.from_numpy(b["slot_d"]).to(device)
            posmask_t = torch.from_numpy(b["posmask"]).to(device)
            mm_q_t = torch.from_numpy(b["mm_q"]).to(device)
            mm_pos_t = torch.from_numpy(b["mm_pos"]).to(device)
            mm_neg_t = torch.from_numpy(b["mm_neg"]).to(device)
            mm_tgt_t = torch.from_numpy(b["mm_target"]).to(device)
            loss, l_nce, l_mm = loss_terms(
                q_leaf, d_leaf, slot_q_t, slot_d_t, posmask_t, mm_q_t, mm_pos_t, mm_neg_t, mm_tgt_t,
                mrl_dims, args.tau, args.lambda_mmse,
            )
            if not torch.isfinite(loss):
                raise RuntimeError(f"non-finite loss at step {step}")
            loss.backward()
            if q_leaf.grad is None or d_leaf.grad is None:
                raise RuntimeError(f"no gradient reached the GradCache leaves at step {step}")
            grad_q = q_leaf.grad.detach()
            grad_d = d_leaf.grad.detach()

            optimizer.zero_grad(set_to_none=True)
            for i in range(0, len(q_texts), args.micro_q):
                e = encode(model, tokenizer, q_texts[i : i + args.micro_q], args.max_q_len, pooling, device, grad=True)
                (e.float() * grad_q[i : i + args.micro_q]).sum().backward()
            for i in range(0, len(d_texts), args.micro_d):
                e = encode(model, tokenizer, d_texts[i : i + args.micro_d], args.max_d_len, pooling, device, grad=True)
                (e.float() * grad_d[i : i + args.micro_d]).sum().backward()
            torch.nn.utils.clip_grad_norm_(model.parameters(), 1.0)
            optimizer.step()
            scheduler.step()
            step += 1
            rows_seen += len(batch_rows)
            last = {"loss": float(loss.detach().item()), "nce": l_nce, "mmse": l_mm}
            if step % args.log_steps == 0 or step == total_steps:
                el = time.monotonic() - t0
                log(f"step {step}/{total_steps} loss={last['loss']:.4f} nce={l_nce:.4f} mmse={l_mm:.4f} "
                    f"lr={scheduler.get_last_lr()[0]:.2e} rate={rows_seen / max(el, 1e-6):.1f} queries/s")

    elapsed = round(time.monotonic() - t0, 2)
    peak_gb = round(torch.cuda.max_memory_allocated() / 2**30, 3) if device.type == "cuda" else 0.0
    summary = {
        "student": args.student,
        "student_sha": student_sha,
        "weights_format": weights_format,
        "lr": args.lr,
        "pooling": pooling,
        "cornstack_ratio": args.cornstack_ratio,
        "lambda_mmse": args.lambda_mmse,
        "margin_scale": args.margin_scale,
        "batch_size": args.batch_size,
        "effective_queries_per_step": args.batch_size,
        "negs_per_query": args.negs_per_query,
        "tau": args.tau,
        "epochs": args.epochs,
        "steps": step,
        "issue_queries": len(issue_rows),
        "cornstack_queries": len(cs_rows) if args.cornstack_ratio > 0 else 0,
        "queries_seen": rows_seen,
        "final_loss": round(last.get("loss", 0.0), 5),
        "final_nce": round(last.get("nce", 0.0), 5),
        "final_mmse": round(last.get("mmse", 0.0), 5),
        "wallclock_s": elapsed,
        "queries_per_s": round(rows_seen / max(elapsed, 1e-6), 2),
        "peak_vram_gib": peak_gb,
    }
    meta = export_student(model, tokenizer, args.student, student_sha, pooling, mrl_dims, summary, args.out_dir / "export", device)
    (args.out_dir / "train_summary.json").write_text(json.dumps(summary, indent=2, sort_keys=True) + "\n", encoding="utf-8")
    done.write_text(json.dumps({"ok": True, "export_reload_max_abs_diff": meta["export_reload_max_abs_diff"]}, indent=2) + "\n", encoding="utf-8")


if __name__ == "__main__":
    main()
