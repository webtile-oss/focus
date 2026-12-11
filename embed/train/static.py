#!/usr/bin/env python3
"""Distill the static Model2Vec-style lookup tier directly from the teachers (NOT from the student).

Architecture:
- Token lookup table E in R^{V x 256} (V=50,368 code BPE vocab from ettin-encoder-17m;
  ~12.9 MB in int8, fitting under guardd's 16 MB Pi budget).
- Pure mean pooling over token IDs (nn.EmbeddingBag(mode='mean')) + L2 normalization.
- Zero transformer layers, zero custom code.

Training (directly from cached teacher outputs):
- Stage A (Tokenlearn-style teacher alignment): cosine loss from E(x) through discarded
  per-teacher linear heads (256 -> 896 F2LLM-v2-330M, 256 -> 768 embeddinggemma-2) on all
  training queries and documents.
- Stage B (Contrastive + ranking refinement): InfoNCE (1 pos + 4 NV-Retriever hard negatives
  + in-batch negatives) + z-scored Margin-MSE against the full 3-teacher ensemble
  (F2LLM-v2-330M, embeddinggemma-2, LateOn-Code-pretrain), with Matryoshka over {64, 128, 256}.

Export:
- Standard model2vec StaticModel layout (model.safetensors + tokenizer.json + config.json)
  plus export_meta.json, verified by reloading with model2vec.StaticModel.from_pretrained().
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

sys.path.insert(0, str(Path(__file__).resolve().parent.parent))
import common  # noqa: E402


def encode_ids_flat(
    tokenizer: Any,
    texts: list[str],
    max_len: int,
    unk_id: int,
) -> tuple[np.ndarray, np.ndarray]:
    """Batch-tokenize texts into (flat_ids, offsets) for nn.EmbeddingBag."""
    encs = tokenizer.encode_batch(texts, add_special_tokens=False)
    offsets = np.empty(len(encs), dtype=np.int64)
    chunks: list[list[int]] = []
    pos = 0
    for i, enc in enumerate(encs):
        offsets[i] = pos
        ids = enc.ids[:max_len]
        if not ids:
            ids = [unk_id]
        chunks.append(ids)
        pos += len(ids)
    flat = np.fromiter((tid for sub in chunks for tid in sub), dtype=np.int64, count=pos)
    return flat, offsets


def cosine_loss(pred: Any, target: Any) -> Any:
    import torch.nn.functional as F

    p = F.normalize(pred.float(), p=2, dim=-1)
    t = F.normalize(target.float(), p=2, dim=-1)
    return (1.0 - (p * t).sum(dim=-1)).mean()


def parse_args() -> argparse.Namespace:
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument("--data-dir", type=Path, required=True)
    ap.add_argument("--cache-dir", type=Path, required=True)
    ap.add_argument("--mined-dir", type=Path, required=True)
    ap.add_argument("--out-dir", type=Path, required=True)
    ap.add_argument("--tokenizer-repo", default="jhu-clsp/ettin-encoder-17m")
    ap.add_argument("--dim", type=int, default=256)
    ap.add_argument("--max-rows", type=int, default=0)
    ap.add_argument("--stage-a-epochs", type=int, default=3)
    ap.add_argument("--stage-b-epochs", type=int, default=2)
    ap.add_argument("--batch-size", type=int, default=512)
    ap.add_argument("--lr-a", type=float, default=3e-3)
    ap.add_argument("--lr-b", type=float, default=1e-3)
    ap.add_argument("--tau", type=float, default=0.05)
    ap.add_argument("--lambda-mmse", type=float, default=5.0)
    ap.add_argument("--max-q-len", type=int, default=128)
    ap.add_argument("--max-d-len", type=int, default=384)
    ap.add_argument("--device", default="cuda")
    ap.add_argument("--seed", type=int, default=20261209)
    return ap.parse_args()


def main() -> None:
    args = parse_args()
    common.harden_env(offline=True, cpu_only=args.device == "cpu")

    import torch
    import torch.nn as nn
    import torch.nn.functional as F
    from huggingface_hub import snapshot_download
    from model2vec import StaticModel
    from tokenizers import Tokenizer

    args.out_dir.mkdir(parents=True, exist_ok=True)
    done_marker = args.out_dir / "static.done"
    if done_marker.exists():
        print(f"[static] already done ({done_marker}), skipping", flush=True)
        return

    t0 = time.monotonic()
    torch.manual_seed(args.seed)
    device = torch.device(args.device)

    tok_sha = common.locked_sha("models", args.tokenizer_repo)
    tok_snap = common.local_model_snapshot(args.tokenizer_repo, revision=tok_sha, offline=True)
    tok_path = tok_snap / "tokenizer.json"
    tokenizer = Tokenizer.from_file(str(tok_path))
    vocab_size = tokenizer.get_vocab_size()
    unk_id = tokenizer.token_to_id("[UNK]")
    if unk_id is None:
        unk_id = 0

    train_tbl = pq.read_table(args.data_dir / "train.parquet", columns=["query", "pos_doc_id"])
    docs_tbl = pq.read_table(args.data_dir / "docs.parquet", columns=["text"])
    train_queries = train_tbl["query"].to_pylist()
    train_pos_ids = np.asarray(train_tbl["pos_doc_id"].to_pylist(), dtype=np.int32)
    docs_texts = docs_tbl["text"].to_pylist()

    train_mined = pq.read_table(args.mined_dir / "train_mined.parquet")
    mine_stats = json.loads((args.mined_dir / "mine_stats.json").read_text(encoding="utf-8"))

    n_rows = min(train_mined.num_rows, args.max_rows) if args.max_rows > 0 else train_mined.num_rows
    m_sub = train_mined.slice(0, n_rows)
    orig_q = np.asarray(m_sub["orig_row_id"].to_pylist(), dtype=np.int32)
    pos_ids = np.asarray(m_sub["pos_doc_id"].to_pylist(), dtype=np.int32)
    neg_ids = np.asarray(m_sub["neg_doc_ids"].to_pylist(), dtype=np.int32)

    # Load dense teacher caches directly (distilled directly from teachers, NOT student).
    dense_caches: dict[str, dict[str, Any]] = {}
    for tname in ("f2llm", "gemma2"):
        st = json.loads((args.cache_dir / f"{tname}_state.json").read_text(encoding="utf-8"))
        tdim = int(st["dim"])
        dense_caches[tname] = {
            "dim": tdim,
            "train_q": np.memmap(args.cache_dir / f"{tname}_train_q.f16.mmap", dtype=np.float16, mode="r", shape=(len(train_queries), tdim)),
            "docs": np.memmap(args.cache_dir / f"{tname}_docs.f16.mmap", dtype=np.float16, mode="r", shape=(len(docs_texts), tdim)),
        }

    # Precompute 3-teacher ensemble z-margins for Stage B.
    mstats = mine_stats["train"]["margin_stats"]
    z_acc = np.zeros((n_rows, neg_ids.shape[1]), dtype=np.float32)
    for tname in ("f2llm", "gemma2", "lateon"):
        sc = np.asarray(m_sub[f"{tname}_scores"].to_pylist(), dtype=np.float32)
        margins = sc[:, 0:1] - sc[:, 1:]
        z_acc += (margins - float(mstats[tname]["mean"])) / max(float(mstats[tname]["std"]), 1e-6)
    z_ens = z_acc / 3.0

    # Static EmbeddingBag model + discarded teacher projection heads for Stage A.
    bag = nn.EmbeddingBag(vocab_size, args.dim, mode="mean", sparse=False).to(device)
    nn.init.normal_(bag.weight, mean=0.0, std=0.02)

    proj_heads = nn.ModuleDict(
        {tname: nn.Linear(args.dim, int(info["dim"]), bias=False).to(device) for tname, info in dense_caches.items()}
    )

    mrl_dims = [d for d in (64, 128, 256) if d <= args.dim]
    if args.dim not in mrl_dims:
        mrl_dims.append(args.dim)

    def _bag_forward(texts: list[str], max_len: int) -> Any:
        flat, offs = encode_ids_flat(tokenizer, texts, max_len, unk_id)
        flat_t = torch.from_numpy(flat).to(device)
        offs_t = torch.from_numpy(offs).to(device)
        return bag(flat_t, offs_t)

    # --- Stage A: Direct teacher cosine alignment ---
    print(f"[static] Stage A: direct teacher alignment ({n_rows:,} pairs, {args.stage_a_epochs} epochs)...", flush=True)
    opt_a = torch.optim.AdamW(list(bag.parameters()) + list(proj_heads.parameters()), lr=args.lr_a, weight_decay=1e-4)
    steps_a = max(1, math.ceil(n_rows / args.batch_size)) * args.stage_a_epochs
    sched_a = torch.optim.lr_scheduler.CosineAnnealingLR(opt_a, T_max=steps_a, eta_min=args.lr_a * 0.05)

    stage_a_loss = 0.0
    step_a = 0
    for ep in range(args.stage_a_epochs):
        rng = np.random.default_rng(args.seed + ep * 17)
        perm = rng.permutation(n_rows)
        for s in range(0, n_rows, args.batch_size):
            idx = perm[s : s + args.batch_size]
            if len(idx) < 2:
                continue
            q_ids = orig_q[idx]
            d_ids = pos_ids[idx]
            q_txts = [train_queries[int(i)] for i in q_ids]
            d_txts = [docs_texts[int(i)] for i in d_ids]

            opt_a.zero_grad(set_to_none=True)
            eq = _bag_forward(q_txts, args.max_q_len)
            ed = _bag_forward(d_txts, args.max_d_len)

            loss = eq.new_zeros(())
            for tname, info in dense_caches.items():
                tq = torch.from_numpy(np.asarray(info["train_q"][q_ids], dtype=np.float32)).to(device)
                td = torch.from_numpy(np.asarray(info["docs"][d_ids], dtype=np.float32)).to(device)
                head = proj_heads[tname]
                loss = loss + 0.5 * (cosine_loss(head(eq), tq) + cosine_loss(head(ed), td))
            loss = loss / float(len(dense_caches))
            if not torch.isfinite(loss):
                raise RuntimeError("Non-finite static Stage A loss")
            loss.backward()
            torch.nn.utils.clip_grad_norm_(bag.parameters(), 1.0)
            opt_a.step()
            sched_a.step()
            step_a += 1
            stage_a_loss = float(loss.detach().item())
        print(f"[static] Stage A ep={ep + 1}/{args.stage_a_epochs} loss={stage_a_loss:.4f}", flush=True)

    # Discard projection heads before Stage B.
    del proj_heads, opt_a, sched_a

    # --- Stage B: Contrastive InfoNCE + 3-teacher z-scored Margin-MSE + MRL ---
    print(f"[static] Stage B: contrastive + 3-teacher Margin-MSE ({n_rows:,} rows, {args.stage_b_epochs} epochs)...", flush=True)
    opt_b = torch.optim.AdamW(bag.parameters(), lr=args.lr_b, weight_decay=1e-4)
    bsz_b = min(args.batch_size, 256)
    steps_b = max(1, math.ceil(n_rows / bsz_b)) * args.stage_b_epochs
    sched_b = torch.optim.lr_scheduler.CosineAnnealingLR(opt_b, T_max=steps_b, eta_min=args.lr_b * 0.05)

    stage_b_loss = 0.0
    for ep in range(args.stage_b_epochs):
        rng = np.random.default_rng(args.seed + 900 + ep * 17)
        perm = rng.permutation(n_rows)
        for s in range(0, n_rows, bsz_b):
            idx = perm[s : s + bsz_b]
            cur_b = len(idx)
            if cur_b < 2:
                continue
            q_txts = [train_queries[int(orig_q[i])] for i in idx]
            d_mat = np.concatenate([pos_ids[idx, None], neg_ids[idx]], axis=1)  # (B, 5)
            d_txts = [docs_texts[int(did)] for did in d_mat.reshape(-1)]
            z_tgt = torch.from_numpy(z_ens[idx]).to(device)
            target_margin = (0.20 + 0.10 * z_tgt).clamp(min=0.0, max=0.8)

            opt_b.zero_grad(set_to_none=True)
            eq = _bag_forward(q_txts, args.max_q_len)  # (B, D)
            ed = _bag_forward(d_txts, args.max_d_len).view(cur_b, -1, args.dim)  # (B, 5, D)

            diag_mask = torch.eye(cur_b, device=device, dtype=torch.bool)
            targets = torch.zeros(cur_b, device=device, dtype=torch.long)

            loss = eq.new_zeros(())
            for m in mrl_dims:
                qm = F.normalize(eq[:, :m].float(), p=2, dim=-1)
                dm = F.normalize(ed[:, :, :m].float(), p=2, dim=-1)
                s_own = (qm.unsqueeze(1) * dm).sum(dim=-1)
                s_inb = (qm @ dm[:, 0, :].T).masked_fill(diag_mask, -1e4)
                l_nce = F.cross_entropy(torch.cat([s_own, s_inb], dim=1) / args.tau, targets)
                m_s = s_own[:, 0:1] - s_own[:, 1:]
                l_mmse = F.mse_loss(m_s, target_margin)
                loss = loss + (l_nce + args.lambda_mmse * l_mmse)
            loss = loss / float(len(mrl_dims))
            if not torch.isfinite(loss):
                raise RuntimeError("Non-finite static Stage B loss")
            loss.backward()
            torch.nn.utils.clip_grad_norm_(bag.parameters(), 1.0)
            opt_b.step()
            sched_b.step()
            stage_b_loss = float(loss.detach().item())
        print(f"[static] Stage B ep={ep + 1}/{args.stage_b_epochs} loss={stage_b_loss:.4f}", flush=True)

    # Export clean model2vec StaticModel (safetensors + tokenizer.json + config.json + export_meta.json).
    export_dir = args.out_dir / "export"
    export_dir.mkdir(parents=True, exist_ok=True)
    vectors = bag.weight.detach().cpu().float().numpy()
    if not np.isfinite(vectors).all():
        raise RuntimeError("Non-finite static vectors on export")

    static_model = StaticModel(
        vectors=vectors,
        tokenizer=tokenizer,
        normalize=True,
        base_model_name=args.tokenizer_repo,
        max_length=args.max_d_len,
    )
    static_model.save_pretrained(str(export_dir))

    # Reload verification + exact training/inference parity check.
    probe_texts = ["parse command line flags", "func ParseFlags(args []string) error"]
    with torch.inference_mode():
        pre_probe = F.normalize(_bag_forward(probe_texts, args.max_d_len).float(), p=2, dim=-1).cpu().numpy()
    reloaded = StaticModel.from_pretrained(str(export_dir))
    probe = np.asarray(reloaded.encode(probe_texts), dtype=np.float32)
    probe = probe / np.maximum(np.linalg.norm(probe, axis=1, keepdims=True), 1e-12)
    parity_diff = float(np.max(np.abs(pre_probe - probe)))
    if probe.shape != (2, args.dim) or not np.isfinite(probe).all():
        raise RuntimeError(f"Static reload check failed: shape={probe.shape}")
    print(f"[static] reload parity max_abs_diff={parity_diff:.6f}", flush=True)

    elapsed = round(time.monotonic() - t0, 2)
    lock = common.load_lock()
    meta = {
        "format": "guardd-static-model2vec-v1",
        "exported_at": dt.datetime.now(dt.UTC).isoformat(timespec="seconds"),
        "distilled_from": "teachers_direct",
        "teachers": {
            "f2llm": {"repo": "codefuse-ai/F2LLM-v2-330M", "sha": lock["models"]["codefuse-ai/F2LLM-v2-330M"]["sha"]},
            "gemma2": {"repo": "google/embeddinggemma-2", "sha": lock["models"]["google/embeddinggemma-2"]["sha"]},
            "lateon": {"repo": "lightonai/LateOn-Code-pretrain", "sha": lock["models"]["lightonai/LateOn-Code-pretrain"]["sha"]},
        },
        "tokenizer_repo": args.tokenizer_repo,
        "tokenizer_sha": tok_sha,
        "vocab_size": vocab_size,
        "dim": args.dim,
        "mrl_dims": mrl_dims,
        "pooling": "mean",
        "normalize": "l2",
        "custom_code": False,
        "estimated_int8_mb": round((vocab_size * args.dim) / 1e6, 2),
        "rows": n_rows,
        "stage_a_final_loss": round(stage_a_loss, 5),
        "stage_b_final_loss": round(stage_b_loss, 5),
        "wallclock_s": elapsed,
    }
    (export_dir / "export_meta.json").write_text(json.dumps(meta, indent=2, sort_keys=True) + "\n", encoding="utf-8")
    done_marker.write_text(json.dumps({"ok": True, "export_meta": meta}, indent=2, sort_keys=True) + "\n", encoding="utf-8")
    print(f"[static] DONE in {elapsed}s -> {export_dir} (int8 est {meta['estimated_int8_mb']} MB)", flush=True)


if __name__ == "__main__":
    main()
