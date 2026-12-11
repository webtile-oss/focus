#!/usr/bin/env python3
"""Two-stage multi-teacher distillation for guardd Ettin students (17m / 32m).

Stage 1 (Embedding alignment):
  - Mean-pooled ModernBERT student in bf16 (no custom code).
  - Per-teacher linear projection heads (h -> d_t) for each active dense teacher
    (F2LLM-v2-330M 896d, google/embeddinggemma-2 768d) across MRL prefixes,
    trained with cosine loss on cached L2-normalized teacher query & document embeddings.
  - All projection heads are discarded after Stage 1 / never exported.

Stage 2 (Contrastive + Ranking distillation with GradCache):
  - Exact GradCache for large effective batch size (default 128 queries + 640 docs/step)
    under <2 GB peak VRAM on RTX 3080.
  - True Matryoshka Representation Learning (MRL) over {64, 128, 256} (and 384 for 32m).
  - Joint InfoNCE (1 positive vs 4 NV-Retriever hard negatives + in-batch negatives, tau=0.05)
    plus scale-aligned z-scored Margin-MSE against the active teacher ensemble
    (any subset of {f2llm, gemma2, lateon} for full run and leave-one-teacher-out ablations).

Export:
  - Clean GoMLX-compatible artifact in <out_dir>/export/:
    model.safetensors (fp32), config.json, tokenizer.json, tokenizer_config.json,
    special_tokens_map.json, and export_meta.json (mean pooling, L2 norm, no custom code).
  - Verified by reloading cleanly offline with trust_remote_code=False, use_kernels=False.
"""

from __future__ import annotations

import argparse
import datetime as dt
import json
import math
import shutil
import sys
import time
from pathlib import Path
from typing import Any

import numpy as np
import pyarrow.parquet as pq

sys.path.insert(0, str(Path(__file__).resolve().parent.parent))
import common  # noqa: E402


def parse_mrl_dims(hidden_size: int, override: str | None) -> list[int]:
    if override:
        dims = sorted({int(x.strip()) for x in override.split(",") if x.strip()})
        if any(d <= 0 or d > hidden_size for d in dims):
            raise ValueError(f"invalid mrl dims {dims} for hidden_size={hidden_size}")
        return dims
    base = [64, 128, 256]
    if hidden_size > 256:
        base.append(hidden_size)
    return [d for d in base if d <= hidden_size]


def mean_pool(hidden: Any, attention_mask: Any) -> Any:
    mask = attention_mask.unsqueeze(-1).to(hidden.dtype)
    return (hidden * mask).sum(dim=1) / mask.sum(dim=1).clamp(min=1e-6)


def cosine_loss(pred: Any, target: Any) -> Any:
    import torch.nn.functional as F

    p = F.normalize(pred.float(), p=2, dim=-1)
    t = F.normalize(target.float(), p=2, dim=-1)
    return (1.0 - (p * t).sum(dim=-1)).mean()


def atomic_torch_save(obj: dict[str, Any], path: Path) -> None:
    import torch

    tmp = path.with_suffix(path.suffix + ".tmp")
    torch.save(obj, tmp)
    tmp.replace(path)


def encode_texts_grad(
    model: Any,
    tokenizer: Any,
    texts: list[str],
    max_len: int,
    device: Any,
) -> Any:
    import torch

    enc = tokenizer(
        texts,
        padding=True,
        truncation=True,
        max_length=max_len,
        return_tensors="pt",
    ).to(device)
    with torch.amp.autocast("cuda", dtype=torch.bfloat16, enabled=(device.type == "cuda")):
        out = model(**enc)
        pooled = mean_pool(out.last_hidden_state, enc["attention_mask"])
    return pooled


def compute_stage2_loss(
    q_emb: Any,
    d_emb: Any,
    t_margins_z: Any,
    mrl_dims: list[int],
    tau: float,
    lambda_mmse: float,
    margin_ref_mean: float = 0.20,
    margin_ref_std: float = 0.10,
) -> tuple[Any, float, float]:
    """Compute MRL InfoNCE + z-scored Margin-MSE over leaf embeddings (B, h) and (B, 5, h).

    Each active teacher's margins are globally z-scored ((m_t - mu_t) / sigma_t) and averaged
    into `t_margins_z` so all teachers contribute with equal variance regardless of score scale.
    We map `t_margins_z` onto a clean positive cosine-margin reference scale
    (`margin_ref_mean + margin_ref_std * t_margins_z`, clamped >= 0) and apply MSE against
    the student's cosine margins — avoiding division by student std (which amplifies noise).
    """
    import torch
    import torch.nn.functional as F

    bsz = q_emb.size(0)
    diag_mask = torch.eye(bsz, device=q_emb.device, dtype=torch.bool)
    targets = torch.zeros(bsz, device=q_emb.device, dtype=torch.long)

    target_margin = (margin_ref_mean + margin_ref_std * t_margins_z.float()).clamp(min=0.0, max=0.8)

    total_loss = q_emb.new_zeros((), dtype=torch.float32)
    infonce_sum = 0.0
    mmse_sum = 0.0

    for m in mrl_dims:
        qm = F.normalize(q_emb[:, :m].float(), p=2, dim=-1)  # (B, m)
        dm = F.normalize(d_emb[:, :, :m].float(), p=2, dim=-1)  # (B, 5, m)

        # Own pos + 4 hard negatives: (B, 5)
        s_own = (qm.unsqueeze(1) * dm).sum(dim=-1)
        # In-batch negatives from other queries' positives: (B, B)
        s_inb = qm @ dm[:, 0, :].T
        s_inb = s_inb.masked_fill(diag_mask, -1e4)

        logits = torch.cat([s_own, s_inb], dim=1) / tau
        l_nce = F.cross_entropy(logits, targets)

        # Z-scored teacher ensemble Margin-MSE on well-conditioned cosine-margin scale
        m_student = s_own[:, 0:1] - s_own[:, 1:]  # (B, 4)
        l_mmse = F.mse_loss(m_student, target_margin)

        total_loss = total_loss + (l_nce + lambda_mmse * l_mmse)
        infonce_sum += float(l_nce.detach().item())
        mmse_sum += float(l_mmse.detach().item())

    n_m = float(len(mrl_dims))
    return total_loss / n_m, infonce_sum / n_m, mmse_sum / n_m


def run_stage1(
    model: Any,
    tokenizer: Any,
    train_queries: list[str],
    train_pos_ids: np.ndarray,
    val_queries: list[str],
    val_pos_ids: np.ndarray,
    docs_texts: list[str],
    row_indices: np.ndarray,
    dense_caches: dict[str, dict[str, Any]],
    mrl_dims: list[int],
    args: argparse.Namespace,
    device: Any,
) -> dict[str, Any]:
    """Stage 1: Align student representations to active dense teachers via projection heads."""
    import torch
    import torch.nn as nn

    done_path = args.out_dir / "stage1.done"
    ckpt_path = args.out_dir / "ckpt_stage1.pt"
    if done_path.exists():
        print(f"[stage1] already complete ({done_path}); loading weights", flush=True)
        st = torch.load(args.out_dir / "stage1_model.pt", map_location="cpu", weights_only=True)
        model.load_state_dict(st)
        return json.loads(done_path.read_text(encoding="utf-8"))

    if not dense_caches:
        raise RuntimeError("Stage 1 requires at least one dense teacher (f2llm or gemma2)")

    hidden = int(model.config.hidden_size)
    # Per-teacher x per-MRL-dim linear projection heads (discarded after Stage 1).
    proj_heads = nn.ModuleDict()
    for tname, tinfo in dense_caches.items():
        tdim = int(tinfo["dim"])
        for m in mrl_dims:
            proj_heads[f"{tname}_{m}"] = nn.Linear(m, tdim, bias=False).to(device)

    all_params = list(model.parameters()) + list(proj_heads.parameters())
    optimizer = torch.optim.AdamW(all_params, lr=args.stage1_lr, weight_decay=0.01)

    n_rows = len(row_indices)
    steps_per_epoch = max(1, math.ceil(n_rows / args.stage1_batch_size))
    total_steps = steps_per_epoch * args.stage1_epochs
    warmup_steps = max(1, int(0.05 * total_steps))

    def _lr_lambda(step: int) -> float:
        if step < warmup_steps:
            return float(step + 1) / float(warmup_steps)
        prog = float(step - warmup_steps) / float(max(1, total_steps - warmup_steps))
        return max(0.05, 0.5 * (1.0 + math.cos(math.pi * min(1.0, prog))))

    scheduler = torch.optim.lr_scheduler.LambdaLR(optimizer, _lr_lambda)

    start_epoch = 0
    resume_step_in_epoch = 0
    global_step = 0
    if ckpt_path.exists():
        ck = torch.load(ckpt_path, map_location="cpu", weights_only=False)
        model.load_state_dict(ck["model"])
        proj_heads.load_state_dict(ck["proj_heads"])
        optimizer.load_state_dict(ck["optimizer"])
        scheduler.load_state_dict(ck["scheduler"])
        start_epoch = int(ck["epoch"])
        resume_step_in_epoch = int(ck["step_in_epoch"])
        global_step = int(ck["global_step"])
        print(f"[stage1] resumed from epoch={start_epoch} step_in_epoch={resume_step_in_epoch} global={global_step}", flush=True)

    t0 = time.monotonic()
    steps_this_run = 0
    last_train_loss = 0.0
    val_loss = 0.0
    model.train()
    proj_heads.train()
    if device.type == "cuda":
        torch.cuda.reset_peak_memory_stats()

    for epoch in range(start_epoch, args.stage1_epochs):
        rng = np.random.default_rng(args.seed + epoch * 101)
        perm = row_indices[rng.permutation(n_rows)]
        for step_i in range(steps_per_epoch):
            if epoch == start_epoch and step_i < resume_step_in_epoch:
                continue
            s = step_i * args.stage1_batch_size
            b_idx = perm[s : s + args.stage1_batch_size]
            if len(b_idx) < 2:
                continue
            q_batch = [train_queries[int(i)] for i in b_idx]
            d_ids = [int(train_pos_ids[int(i)]) for i in b_idx]
            d_batch = [docs_texts[did] for did in d_ids]

            optimizer.zero_grad(set_to_none=True)
            eq = encode_texts_grad(model, tokenizer, q_batch, args.max_q_len, device)
            ed = encode_texts_grad(model, tokenizer, d_batch, args.max_d_len, device)

            # 1) Per-teacher projection-head cosine alignment (across MRL dims)
            cos_loss_sum = eq.new_zeros((), dtype=torch.float32)
            n_terms = 0
            for tname, tinfo in dense_caches.items():
                tq = torch.from_numpy(np.asarray(tinfo["train_q"][b_idx], dtype=np.float32)).to(device)
                td = torch.from_numpy(np.asarray(tinfo["docs"][d_ids], dtype=np.float32)).to(device)
                for m in mrl_dims:
                    head = proj_heads[f"{tname}_{m}"]
                    pq_m = head(eq[:, :m].float())
                    pd_m = head(ed[:, :m].float())
                    cos_loss_sum = cos_loss_sum + 0.5 * (cosine_loss(pq_m, tq) + cosine_loss(pd_m, td))
                    n_terms += 1

            # 2) Direct in-batch MRL InfoNCE on exported student embeddings (prevents anisotropic
            #    cone collapse when distilling from high-cosine teachers like embeddinggemma-2).
            import torch.nn.functional as F  # noqa: PLC0415

            nce_loss_sum = eq.new_zeros((), dtype=torch.float32)
            labels = torch.arange(len(b_idx), device=device, dtype=torch.long)
            for m in mrl_dims:
                qm = F.normalize(eq[:, :m].float(), p=2, dim=-1)
                dm = F.normalize(ed[:, :m].float(), p=2, dim=-1)
                nce_loss_sum = nce_loss_sum + F.cross_entropy((qm @ dm.T) / args.tau, labels)

            loss = (cos_loss_sum / float(n_terms)) + 0.25 * (nce_loss_sum / float(len(mrl_dims)))
            if not torch.isfinite(loss):
                raise RuntimeError(f"Non-finite Stage 1 loss at step {global_step}")
            loss.backward()
            torch.nn.utils.clip_grad_norm_(all_params, 1.0)
            optimizer.step()
            scheduler.step()
            global_step += 1
            steps_this_run += 1
            last_train_loss = float(loss.detach().item())

            if global_step % args.log_steps == 0 or step_i == steps_per_epoch - 1:
                el = time.monotonic() - t0
                rate = (steps_this_run * args.stage1_batch_size) / max(el, 1e-6)
                print(
                    f"[stage1] ep={epoch + 1}/{args.stage1_epochs} step={global_step}/{total_steps} "
                    f"loss={last_train_loss:.4f} lr={scheduler.get_last_lr()[0]:.2e} rate={rate:.1f} pairs/s",
                    flush=True,
                )

            if global_step % args.save_steps == 0:
                atomic_torch_save(
                    {
                        "model": model.state_dict(),
                        "proj_heads": proj_heads.state_dict(),
                        "optimizer": optimizer.state_dict(),
                        "scheduler": scheduler.state_dict(),
                        "epoch": epoch,
                        "step_in_epoch": step_i + 1,
                        "global_step": global_step,
                    },
                    ckpt_path,
                )

        # End-of-epoch validation cosine loss (capped to 2048 val pairs for speed).
        model.eval()
        proj_heads.eval()
        val_n = min(len(val_queries), 2048)
        v_losses: list[float] = []
        with torch.inference_mode():
            for vs in range(0, val_n, args.stage1_batch_size):
                ve = min(vs + args.stage1_batch_size, val_n)
                v_idx = np.arange(vs, ve, dtype=np.int32)
                vq = [val_queries[int(i)] for i in v_idx]
                vd_ids = [int(val_pos_ids[int(i)]) for i in v_idx]
                vd = [docs_texts[did] for did in vd_ids]
                eq = encode_texts_grad(model, tokenizer, vq, args.max_q_len, device)
                ed = encode_texts_grad(model, tokenizer, vd, args.max_d_len, device)
                vl = 0.0
                nt = 0
                for tname, tinfo in dense_caches.items():
                    tq = torch.from_numpy(np.asarray(tinfo["val_q"][v_idx], dtype=np.float32)).to(device)
                    td = torch.from_numpy(np.asarray(tinfo["docs"][vd_ids], dtype=np.float32)).to(device)
                    for m in mrl_dims:
                        head = proj_heads[f"{tname}_{m}"]
                        vl += float(0.5 * (cosine_loss(head(eq[:, :m].float()), tq) + cosine_loss(head(ed[:, :m].float()), td)))
                        nt += 1
                v_losses.append(vl / max(1, nt))
        val_loss = float(np.mean(v_losses)) if v_losses else 0.0
        print(f"[stage1] epoch {epoch + 1} val_loss={val_loss:.4f}", flush=True)
        model.train()
        proj_heads.train()

        # Save clean epoch boundary checkpoint.
        atomic_torch_save(
            {
                "model": model.state_dict(),
                "proj_heads": proj_heads.state_dict(),
                "optimizer": optimizer.state_dict(),
                "scheduler": scheduler.state_dict(),
                "epoch": epoch + 1,
                "step_in_epoch": 0,
                "global_step": global_step,
            },
            ckpt_path,
        )

    elapsed = round(time.monotonic() - t0, 2)
    peak_gb = round(torch.cuda.max_memory_allocated() / 1e9, 2) if device.type == "cuda" else 0.0
    atomic_torch_save(model.state_dict(), args.out_dir / "stage1_model.pt")
    summary = {
        "stage": 1,
        "epochs": args.stage1_epochs,
        "rows": n_rows,
        "steps": global_step,
        "final_train_loss": round(last_train_loss, 5),
        "val_loss": round(val_loss, 5),
        "wallclock_s": elapsed,
        "pairs_per_s": round((n_rows * args.stage1_epochs) / max(elapsed, 1e-6), 1),
        "peak_vram_gb": peak_gb,
        "dense_teachers": sorted(dense_caches.keys()),
    }
    done_path.write_text(json.dumps(summary, indent=2, sort_keys=True) + "\n", encoding="utf-8")
    return summary


def run_stage2(
    model: Any,
    tokenizer: Any,
    train_queries: list[str],
    val_queries: list[str],
    docs_texts: list[str],
    train_mined: pa.Table,
    val_mined: pa.Table,
    mine_stats: dict[str, Any],
    active_teachers: list[str],
    mrl_dims: list[int],
    args: argparse.Namespace,
    device: Any,
) -> dict[str, Any]:
    """Stage 2: GradCache InfoNCE + z-scored Margin-MSE + true MRL over {64, 128, 256[, 384]}."""
    import torch

    done_path = args.out_dir / "stage2.done"
    ckpt_path = args.out_dir / "ckpt_stage2.pt"
    if done_path.exists():
        print(f"[stage2] already complete ({done_path}); loading weights", flush=True)
        st = torch.load(args.out_dir / "stage2_model.pt", map_location="cpu", weights_only=True)
        model.load_state_dict(st)
        return json.loads(done_path.read_text(encoding="utf-8"))

    # Precompute target ensemble z-scored margins per row for active_teachers.
    def _prep_split(tbl: pa.Table, max_rows: int) -> tuple[np.ndarray, np.ndarray, np.ndarray, np.ndarray]:
        n = min(tbl.num_rows, max_rows) if max_rows > 0 else tbl.num_rows
        t_sub = tbl.slice(0, n)
        orig_q = np.asarray(t_sub["orig_row_id"].to_pylist(), dtype=np.int32)
        pos_id = np.asarray(t_sub["pos_doc_id"].to_pylist(), dtype=np.int32)
        neg_ids = np.asarray(t_sub["neg_doc_ids"].to_pylist(), dtype=np.int32)  # (N, 4)

        mstats = mine_stats["train"]["margin_stats"]
        z_acc = np.zeros((n, neg_ids.shape[1]), dtype=np.float32)
        for tname in active_teachers:
            sc = np.asarray(t_sub[f"{tname}_scores"].to_pylist(), dtype=np.float32)  # (N, 5)
            margins = sc[:, 0:1] - sc[:, 1:]  # (N, 4)
            mu = float(mstats[tname]["mean"])
            sd = max(float(mstats[tname]["std"]), 1e-6)
            z_acc += (margins - mu) / sd
        z_ens = z_acc / float(len(active_teachers))
        return orig_q, pos_id, neg_ids, z_ens

    tr_q_ids, tr_pos, tr_negs, tr_zens = _prep_split(train_mined, args.max_rows)
    va_q_ids, va_pos, va_negs, va_zens = _prep_split(val_mined, 2048)

    n_rows = len(tr_q_ids)
    bsz = args.stage2_batch_size
    steps_per_epoch = max(1, math.ceil(n_rows / bsz))
    total_steps = steps_per_epoch * args.stage2_epochs
    warmup_steps = max(1, int(0.05 * total_steps))

    optimizer = torch.optim.AdamW(model.parameters(), lr=args.stage2_lr, weight_decay=0.01)

    def _lr_lambda(step: int) -> float:
        if step < warmup_steps:
            return float(step + 1) / float(warmup_steps)
        prog = float(step - warmup_steps) / float(max(1, total_steps - warmup_steps))
        return max(0.05, 0.5 * (1.0 + math.cos(math.pi * min(1.0, prog))))

    scheduler = torch.optim.lr_scheduler.LambdaLR(optimizer, _lr_lambda)

    start_epoch = 0
    resume_step_in_epoch = 0
    global_step = 0
    if ckpt_path.exists():
        ck = torch.load(ckpt_path, map_location="cpu", weights_only=False)
        model.load_state_dict(ck["model"])
        optimizer.load_state_dict(ck["optimizer"])
        scheduler.load_state_dict(ck["scheduler"])
        start_epoch = int(ck["epoch"])
        resume_step_in_epoch = int(ck["step_in_epoch"])
        global_step = int(ck["global_step"])
        print(f"[stage2] resumed from epoch={start_epoch} step_in_epoch={resume_step_in_epoch} global={global_step}", flush=True)

    t0 = time.monotonic()
    steps_this_run = 0
    last_loss = 0.0
    last_nce = 0.0
    last_mmse = 0.0
    val_loss = 0.0
    model.train()
    if device.type == "cuda":
        torch.cuda.reset_peak_memory_stats()

    micro_q = args.stage2_micro_q
    micro_d = args.stage2_micro_d

    for epoch in range(start_epoch, args.stage2_epochs):
        rng = np.random.default_rng(args.seed + 500 + epoch * 101)
        perm = rng.permutation(n_rows)
        for step_i in range(steps_per_epoch):
            if epoch == start_epoch and step_i < resume_step_in_epoch:
                continue
            s = step_i * bsz
            idx = perm[s : s + bsz]
            cur_b = len(idx)
            if cur_b < 2:
                continue

            q_texts = [train_queries[int(tr_q_ids[i])] for i in idx]
            d_ids_mat = np.concatenate([tr_pos[idx, None], tr_negs[idx]], axis=1)  # (B, 5)
            d_flat_texts = [docs_texts[int(did)] for did in d_ids_mat.reshape(-1)]
            z_tgt = torch.from_numpy(tr_zens[idx]).to(device)  # (B, 4)

            # --- GradCache Pass 1: no_grad representations ---
            q_chunks: list[Any] = []
            d_chunks: list[Any] = []
            with torch.no_grad():
                for qs in range(0, cur_b, micro_q):
                    q_chunks.append(encode_texts_grad(model, tokenizer, q_texts[qs : qs + micro_q], args.max_q_len, device).detach())
                n_df = len(d_flat_texts)
                for ds in range(0, n_df, micro_d):
                    d_chunks.append(encode_texts_grad(model, tokenizer, d_flat_texts[ds : ds + micro_d], args.max_d_len, device).detach())

            q_leaf = torch.cat(q_chunks, dim=0).detach().requires_grad_(True)  # (B, h)
            d_leaf = torch.cat(d_chunks, dim=0).view(cur_b, -1, q_leaf.size(-1)).detach().requires_grad_(True)  # (B, 5, h)

            loss, l_nce, l_mmse = compute_stage2_loss(
                q_leaf, d_leaf, z_tgt, mrl_dims, tau=args.tau, lambda_mmse=args.lambda_mmse
            )
            if not torch.isfinite(loss):
                raise RuntimeError(f"Non-finite Stage 2 loss at step {global_step}")
            loss.backward()

            grad_q = q_leaf.grad.detach()
            grad_d = d_leaf.grad.detach().view(len(d_flat_texts), -1)

            # --- GradCache Pass 2: micro-batched backward ---
            optimizer.zero_grad(set_to_none=True)
            for qs in range(0, cur_b, micro_q):
                qe = min(qs + micro_q, cur_b)
                eq = encode_texts_grad(model, tokenizer, q_texts[qs:qe], args.max_q_len, device)
                (eq.float() * grad_q[qs:qe].float()).sum().backward()

            n_df = len(d_flat_texts)
            for ds in range(0, n_df, micro_d):
                de = min(ds + micro_d, n_df)
                ed = encode_texts_grad(model, tokenizer, d_flat_texts[ds:de], args.max_d_len, device)
                (ed.float() * grad_d[ds:de].float()).sum().backward()

            torch.nn.utils.clip_grad_norm_(model.parameters(), 1.0)
            optimizer.step()
            scheduler.step()
            global_step += 1
            steps_this_run += 1

            last_loss = float(loss.detach().item())
            last_nce = l_nce
            last_mmse = l_mmse

            if global_step % args.log_steps == 0 or step_i == steps_per_epoch - 1:
                el = time.monotonic() - t0
                rate = (steps_this_run * bsz) / max(el, 1e-6)
                print(
                    f"[stage2] ep={epoch + 1}/{args.stage2_epochs} step={global_step}/{total_steps} "
                    f"loss={last_loss:.4f} nce={last_nce:.4f} mmse={last_mmse:.4f} "
                    f"lr={scheduler.get_last_lr()[0]:.2e} rate={rate:.1f} rows/s",
                    flush=True,
                )

            if global_step % args.save_steps == 0:
                atomic_torch_save(
                    {
                        "model": model.state_dict(),
                        "optimizer": optimizer.state_dict(),
                        "scheduler": scheduler.state_dict(),
                        "epoch": epoch,
                        "step_in_epoch": step_i + 1,
                        "global_step": global_step,
                    },
                    ckpt_path,
                )

        # Validation pass
        model.eval()
        v_losses: list[float] = []
        with torch.inference_mode():
            for vs in range(0, len(va_q_ids), bsz):
                ve = min(vs + bsz, len(va_q_ids))
                if ve - vs < 2:
                    continue
                vq = [val_queries[int(va_q_ids[i])] for i in range(vs, ve)]
                vd_ids = np.concatenate([va_pos[vs:ve, None], va_negs[vs:ve]], axis=1)
                vd = [docs_texts[int(did)] for did in vd_ids.reshape(-1)]
                eq = torch.cat(
                    [encode_texts_grad(model, tokenizer, vq[i : i + micro_q], args.max_q_len, device) for i in range(0, len(vq), micro_q)],
                    dim=0,
                )
                ed = torch.cat(
                    [encode_texts_grad(model, tokenizer, vd[i : i + micro_d], args.max_d_len, device) for i in range(0, len(vd), micro_d)],
                    dim=0,
                ).view(ve - vs, -1, eq.size(-1))
                zt = torch.from_numpy(va_zens[vs:ve]).to(device)
                vl, _, _ = compute_stage2_loss(eq, ed, zt, mrl_dims, tau=args.tau, lambda_mmse=args.lambda_mmse)
                v_losses.append(float(vl.item()))
        val_loss = float(np.mean(v_losses)) if v_losses else 0.0
        print(f"[stage2] epoch {epoch + 1} val_loss={val_loss:.4f}", flush=True)
        model.train()

        atomic_torch_save(
            {
                "model": model.state_dict(),
                "optimizer": optimizer.state_dict(),
                "scheduler": scheduler.state_dict(),
                "epoch": epoch + 1,
                "step_in_epoch": 0,
                "global_step": global_step,
            },
            ckpt_path,
        )

    elapsed = round(time.monotonic() - t0, 2)
    peak_gb = round(torch.cuda.max_memory_allocated() / 1e9, 2) if device.type == "cuda" else 0.0
    atomic_torch_save(model.state_dict(), args.out_dir / "stage2_model.pt")
    summary = {
        "stage": 2,
        "epochs": args.stage2_epochs,
        "rows": n_rows,
        "steps": global_step,
        "final_train_loss": round(last_loss, 5),
        "final_nce": round(last_nce, 5),
        "final_mmse": round(last_mmse, 5),
        "val_loss": round(val_loss, 5),
        "wallclock_s": elapsed,
        "rows_per_s": round((n_rows * args.stage2_epochs) / max(elapsed, 1e-6), 1),
        "peak_vram_gb": peak_gb,
        "active_teachers": active_teachers,
        "mrl_dims": mrl_dims,
    }
    done_path.write_text(json.dumps(summary, indent=2, sort_keys=True) + "\n", encoding="utf-8")
    return summary


def export_clean_student(
    model: Any,
    tokenizer: Any,
    student_repo: str,
    student_sha: str,
    active_teachers: list[str],
    mrl_dims: list[int],
    stage1_summary: dict[str, Any],
    stage2_summary: dict[str, Any],
    export_dir: Path,
    device: Any,
) -> dict[str, Any]:
    """Export clean GoMLX-compatible safetensors + tokenizer.json + export_meta.json and verify reload."""
    import torch
    import torch.nn.functional as F
    from safetensors.torch import save_file
    from transformers import AutoModel, AutoTokenizer

    export_dir.mkdir(parents=True, exist_ok=True)
    model.eval()

    # Pre-export probe embeddings for exact reload verification.
    probe_texts = [
        "parse command line flags and return error",
        "module.go function ParseFlags\nfunc ParseFlags(args []string) error\n\n{\n\treturn nil\n}",
    ]
    with torch.inference_mode():
        pre_emb = F.normalize(encode_texts_grad(model, tokenizer, probe_texts, 128, device).float(), dim=-1).cpu()

    # Save clean fp32 safetensors (pure encoder, zero MLM/projection heads, zero custom code).
    state_fp32 = {k: v.detach().cpu().float().contiguous() for k, v in model.state_dict().items()}
    save_file(state_fp32, str(export_dir / "model.safetensors"))

    cfg = model.config
    cfg.architectures = ["ModernBertModel"]
    cfg.torch_dtype = "float32"
    cfg.save_pretrained(str(export_dir))
    tokenizer.save_pretrained(str(export_dir))

    lock = common.load_lock()
    teacher_shas = {
        "f2llm": {"repo": "codefuse-ai/F2LLM-v2-330M", "sha": lock["models"]["codefuse-ai/F2LLM-v2-330M"]["sha"]},
        "gemma2": {"repo": "google/embeddinggemma-2", "sha": lock["models"]["google/embeddinggemma-2"]["sha"]},
        "lateon": {"repo": "lightonai/LateOn-Code-pretrain", "sha": lock["models"]["lightonai/LateOn-Code-pretrain"]["sha"]},
    }

    meta = {
        "format": "guardd-gomlx-encoder-v1",
        "exported_at": dt.datetime.now(dt.UTC).isoformat(timespec="seconds"),
        "student_base_repo": student_repo,
        "student_base_sha": student_sha,
        "architecture": "ModernBertModel",
        "weights_file": "model.safetensors",
        "weights_dtype": "float32",
        "tokenizer_file": "tokenizer.json",
        "pooling": "mean",
        "normalize": "l2",
        "final_linear": None,
        "custom_code": False,
        "hidden_size": int(cfg.hidden_size),
        "num_hidden_layers": int(cfg.num_hidden_layers),
        "vocab_size": int(cfg.vocab_size),
        "mrl_dims": mrl_dims,
        "max_query_tokens": 128,
        "max_doc_tokens": 384,
        "active_teachers": {t: teacher_shas[t] for t in active_teachers},
        "stage1": stage1_summary,
        "stage2": stage2_summary,
    }

    # Verify reload cleanly with trust_remote_code=False, use_kernels=False, local_files_only=True.
    re_tok = AutoTokenizer.from_pretrained(str(export_dir), trust_remote_code=False, local_files_only=True)
    re_mdl = AutoModel.from_pretrained(
        str(export_dir),
        dtype=torch.bfloat16 if device.type == "cuda" else torch.float32,
        trust_remote_code=False,
        use_kernels=False,
        local_files_only=True,
    ).to(device).eval()
    with torch.inference_mode():
        post_emb = F.normalize(encode_texts_grad(re_mdl, re_tok, probe_texts, 128, device).float(), dim=-1).cpu()
    max_diff = float((pre_emb - post_emb).abs().max().item())
    if max_diff > 1e-2 or not torch.isfinite(post_emb).all():
        raise RuntimeError(f"Export reload verification failed: max_diff={max_diff}")
    meta["export_reload_max_abs_diff"] = round(max_diff, 6)
    meta["safetensors_bytes"] = (export_dir / "model.safetensors").stat().st_size

    (export_dir / "export_meta.json").write_text(json.dumps(meta, indent=2, sort_keys=True) + "\n", encoding="utf-8")
    print(
        f"[export] verified clean GoMLX artifact in {export_dir} "
        f"({meta['safetensors_bytes'] / 1e6:.1f} MB, reload max_diff={max_diff:.6f})",
        flush=True,
    )
    return meta


def parse_args() -> argparse.Namespace:
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument("--student", required=True, help="Pinned HF repo, e.g. jhu-clsp/ettin-encoder-17m")
    ap.add_argument("--data-dir", type=Path, required=True)
    ap.add_argument("--cache-dir", type=Path, required=True)
    ap.add_argument("--mined-dir", type=Path, required=True)
    ap.add_argument("--out-dir", type=Path, required=True)
    ap.add_argument("--teachers", default="f2llm,gemma2,lateon", help="Comma-separated active teachers")
    ap.add_argument("--max-rows", type=int, default=0, help="Optional cap on training rows (e.g. 250000 for ablations)")
    ap.add_argument("--mrl-dims", default=None, help="Comma-separated MRL dims override")
    ap.add_argument("--stage1-epochs", type=int, default=2)
    ap.add_argument("--stage1-batch-size", type=int, default=64)
    ap.add_argument("--stage1-lr", type=float, default=3e-4)
    ap.add_argument("--stage2-epochs", type=int, default=1)
    ap.add_argument("--stage2-batch-size", type=int, default=128)
    ap.add_argument("--stage2-micro-q", type=int, default=64)
    ap.add_argument("--stage2-micro-d", type=int, default=32)
    ap.add_argument("--stage2-lr", type=float, default=1e-4)
    ap.add_argument("--tau", type=float, default=0.05)
    ap.add_argument("--lambda-mmse", type=float, default=5.0)
    ap.add_argument("--max-q-len", type=int, default=128)
    ap.add_argument("--max-d-len", type=int, default=384)
    ap.add_argument("--save-steps", type=int, default=1000)
    ap.add_argument("--log-steps", type=int, default=50)
    ap.add_argument("--device", default="cuda")
    ap.add_argument("--seed", type=int, default=20261209)
    return ap.parse_args()


def main() -> None:
    args = parse_args()
    common.harden_env(offline=True, cpu_only=args.device == "cpu")
    import torch
    from huggingface_hub import snapshot_download
    from transformers import AutoModel, AutoTokenizer

    args.out_dir.mkdir(parents=True, exist_ok=True)
    export_done = args.out_dir / "distill.done"
    if export_done.exists():
        print(f"[distill] already done ({export_done}), skipping", flush=True)
        return

    torch.manual_seed(args.seed)
    if torch.cuda.is_available():
        torch.cuda.manual_seed_all(args.seed)
        torch.backends.cuda.matmul.allow_tf32 = True

    active_teachers = [t.strip() for t in args.teachers.split(",") if t.strip()]
    valid_t = {"f2llm", "gemma2", "lateon"}
    if not active_teachers or any(t not in valid_t for t in active_teachers):
        raise SystemExit(f"invalid --teachers {args.teachers!r}")

    device = torch.device(args.device)
    student_sha = common.locked_sha("models", args.student)
    snap = str(common.local_model_snapshot(args.student, revision=student_sha, offline=True))

    tokenizer = AutoTokenizer.from_pretrained(snap, trust_remote_code=False, local_files_only=True)
    # Load in float32 master weights on GPU (17m = 68 MB, 32m = 128 MB) and run forward in bf16 autocast
    # for numerically stable AdamW updates without fp16 overflow or bf16 weight-update rounding loss.
    model = AutoModel.from_pretrained(
        snap,
        dtype=torch.float32,
        trust_remote_code=False,
        use_kernels=False,
        local_files_only=True,
    ).to(device)
    mrl_dims = parse_mrl_dims(int(model.config.hidden_size), args.mrl_dims)
    print(
        f"[distill] student={args.student} @ {student_sha[:12]} h={model.config.hidden_size} "
        f"L={model.config.num_hidden_layers} teachers={active_teachers} mrl={mrl_dims}",
        flush=True,
    )

    # Load data texts & teacher caches.
    train_tbl = pq.read_table(args.data_dir / "train.parquet", columns=["query", "pos_doc_id"])
    val_tbl = pq.read_table(args.data_dir / "val.parquet", columns=["query", "pos_doc_id"])
    docs_tbl = pq.read_table(args.data_dir / "docs.parquet", columns=["text"])

    train_queries = train_tbl["query"].to_pylist()
    train_pos_ids = np.asarray(train_tbl["pos_doc_id"].to_pylist(), dtype=np.int32)
    val_queries = val_tbl["query"].to_pylist()
    val_pos_ids = np.asarray(val_tbl["pos_doc_id"].to_pylist(), dtype=np.int32)
    docs_texts = docs_tbl["text"].to_pylist()

    train_mined = pq.read_table(args.mined_dir / "train_mined.parquet")
    val_mined = pq.read_table(args.mined_dir / "val_mined.parquet")
    mine_stats = json.loads((args.mined_dir / "mine_stats.json").read_text(encoding="utf-8"))

    # Use mined surviving row indices for Stage 1 as well so Stage 1 only aligns clean pairs!
    s1_rows = np.asarray(train_mined["orig_row_id"].to_pylist(), dtype=np.int32)
    if args.max_rows > 0:
        s1_rows = s1_rows[: args.max_rows]

    dense_caches: dict[str, dict[str, Any]] = {}
    for tname in active_teachers:
        if tname not in ("f2llm", "gemma2"):
            continue
        st = json.loads((args.cache_dir / f"{tname}_state.json").read_text(encoding="utf-8"))
        dim = int(st["dim"])
        dense_caches[tname] = {
            "dim": dim,
            "train_q": np.memmap(args.cache_dir / f"{tname}_train_q.f16.mmap", dtype=np.float16, mode="r", shape=(len(train_queries), dim)),
            "val_q": np.memmap(args.cache_dir / f"{tname}_val_q.f16.mmap", dtype=np.float16, mode="r", shape=(len(val_queries), dim)),
            "docs": np.memmap(args.cache_dir / f"{tname}_docs.f16.mmap", dtype=np.float16, mode="r", shape=(len(docs_texts), dim)),
        }

    s1_summary = run_stage1(
        model, tokenizer, train_queries, train_pos_ids, val_queries, val_pos_ids,
        docs_texts, s1_rows, dense_caches, mrl_dims, args, device,
    )
    s2_summary = run_stage2(
        model, tokenizer, train_queries, val_queries, docs_texts,
        train_mined, val_mined, mine_stats, active_teachers, mrl_dims, args, device,
    )
    export_meta = export_clean_student(
        model, tokenizer, args.student, student_sha, active_teachers, mrl_dims,
        s1_summary, s2_summary, args.out_dir / "export", device,
    )
    export_done.write_text(json.dumps({"ok": True, "export_meta": export_meta}, indent=2, sort_keys=True) + "\n", encoding="utf-8")


if __name__ == "__main__":
    main()
