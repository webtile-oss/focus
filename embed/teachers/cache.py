#!/usr/bin/env python3
"""Resumable, bf16, length-sorted teacher embedding cache for guardd distillation.

Teachers (Owner Option B, all pinned in models.lock.json, use_kernels=False, trust_remote_code=False):
- f2llm  : codefuse-ai/F2LLM-v2-330M (Qwen3, last-token EOS pooling, 896d, fp16 memmap)
- gemma2 : google/embeddinggemma-2 (text-only vision_config=None, audio_config=None, bf16 ONLY,
           mean pooling, 768d, fp16 memmap)
- lateon : lightonai/LateOn-Code-pretrain (ModernBERT + 1_Dense 768->128 linear safetensors,
           NO pylate, [Q]/[D] prefixes, punctuation skiplist masking on docs, per-token int8
           + fp16 scale binary store with int64 offsets)

Every split (train_q, val_q, docs) is processed in resumable chunks with length-sorted dynamic
padding (restored to exact original row/doc indices before flushing) and strict finiteness checks.
"""

from __future__ import annotations

import argparse
import datetime as dt
import json
import os
import sys
import time
from pathlib import Path
from typing import Any

import numpy as np
import pyarrow.parquet as pq

sys.path.insert(0, str(Path(__file__).resolve().parent.parent))
import common  # noqa: E402

TEACHER_REPOS = {
    "f2llm": "codefuse-ai/F2LLM-v2-330M",
    "gemma2": "google/embeddinggemma-2",
    "lateon": "lightonai/LateOn-Code-pretrain",
}

F2LLM_QUERY_PREFIX = "Instruct: Given a question, retrieve passages that can help answer the question.\nQuery: "


def atomic_write_json(path: Path, data: dict[str, Any]) -> None:
    tmp = path.with_suffix(path.suffix + ".tmp")
    tmp.write_text(json.dumps(data, indent=2, sort_keys=True) + "\n", encoding="utf-8")
    tmp.replace(path)


class DenseTeacher:
    def __init__(self, teacher: str, snap: Path, device: Any) -> None:
        import torch
        from transformers import AutoConfig, AutoModel, AutoTokenizer

        self.teacher = teacher
        self.device = device
        self.dtype = torch.bfloat16 if device.type == "cuda" else torch.float32
        self.tokenizer = AutoTokenizer.from_pretrained(str(snap), trust_remote_code=False, local_files_only=True)

        if teacher == "gemma2":
            cfg = AutoConfig.from_pretrained(str(snap), trust_remote_code=False, local_files_only=True)
            cfg.vision_config = None
            cfg.audio_config = None
            self.model = AutoModel.from_pretrained(
                str(snap),
                config=cfg,
                dtype=self.dtype,
                trust_remote_code=False,
                use_kernels=False,
                local_files_only=True,
            ).to(device).eval()
            self.dim = int(getattr(cfg.text_config, "embedding_dim", 768))
        elif teacher == "f2llm":
            self.model = AutoModel.from_pretrained(
                str(snap),
                dtype=self.dtype,
                trust_remote_code=False,
                use_kernels=False,
                local_files_only=True,
            ).to(device).eval()
            self.dim = int(self.model.config.hidden_size)
        else:
            raise ValueError(teacher)

    def format_batch(self, texts: list[str], is_query: bool) -> list[str]:
        if self.teacher == "f2llm":
            return [F2LLM_QUERY_PREFIX + t for t in texts] if is_query else texts
        if self.teacher == "gemma2":
            if is_query:
                return [f"task: code retrieval | query: {t}" for t in texts]
            return [f"title: none | text: {t}" for t in texts]
        raise ValueError(self.teacher)

    def encode_chunk(self, texts: list[str], is_query: bool, batch_size: int, max_len: int) -> np.ndarray:
        import torch
        import torch.nn.functional as F

        n = len(texts)
        if n == 0:
            return np.zeros((0, self.dim), dtype=np.float16)

        formatted = self.format_batch(texts, is_query=is_query)
        order = sorted(range(n), key=lambda i: len(formatted[i]))
        ordered = [formatted[i] for i in order]

        out_ordered = np.empty((n, self.dim), dtype=np.float16)
        with torch.inference_mode():
            for s in range(0, n, batch_size):
                e = min(s + batch_size, n)
                batch = ordered[s:e]
                enc = self.tokenizer(
                    batch,
                    padding=True,
                    truncation=True,
                    max_length=max_len,
                    return_tensors="pt",
                ).to(self.device)

                if self.teacher == "f2llm" and self.tokenizer.eos_token_id is not None:
                    ids = enc["input_ids"]
                    mask = enc["attention_mask"]
                    last_pos = mask.sum(dim=1) - 1
                    eos_id = int(self.tokenizer.eos_token_id)
                    rows = torch.arange(ids.size(0), device=ids.device)
                    need_eos = ids[rows, last_pos] != eos_id
                    if need_eos.any():
                        ids[rows[need_eos], last_pos[need_eos]] = eos_id

                hidden = self.model(**enc).last_hidden_state
                if self.teacher == "f2llm":
                    pos = enc["attention_mask"].sum(dim=1) - 1
                    pooled = hidden[torch.arange(hidden.size(0), device=hidden.device), pos]
                else:
                    mask = enc["attention_mask"].unsqueeze(-1).to(hidden.dtype)
                    pooled = (hidden * mask).sum(dim=1) / mask.sum(dim=1).clamp(min=1e-6)

                pooled = F.normalize(pooled.float(), p=2, dim=-1)
                if not torch.isfinite(pooled).all():
                    raise RuntimeError(f"Non-finite embeddings from teacher {self.teacher}!")
                out_ordered[s:e] = pooled.cpu().numpy().astype(np.float16)

        out = np.empty_like(out_ordered)
        out[order] = out_ordered
        return out


class LateOnTeacher:
    """Plain transformers + 1_Dense safetensors multi-vector ColBERT teacher (NO pylate)."""

    def __init__(self, snap: Path, device: Any) -> None:
        import torch
        from safetensors.torch import load_file
        from transformers import AutoModel, AutoTokenizer

        self.device = device
        self.dtype = torch.bfloat16 if device.type == "cuda" else torch.float32
        self.tokenizer = AutoTokenizer.from_pretrained(str(snap), trust_remote_code=False, local_files_only=True)
        self.model = AutoModel.from_pretrained(
            str(snap),
            torch_dtype=self.dtype,
            trust_remote_code=False,
            use_kernels=False,
            local_files_only=True,
        ).to(device).eval()
        dense_st = load_file(str(snap / "1_Dense/model.safetensors"))
        self.dense_w = dense_st["linear.weight"].to(device=device, dtype=self.dtype)
        self.dim = int(self.dense_w.shape[0])

        st_cfg = json.loads((snap / "config_sentence_transformers.json").read_text(encoding="utf-8"))
        self.q_prefix = str(st_cfg.get("query_prefix", "[Q] "))
        self.d_prefix = str(st_cfg.get("document_prefix", "[D] "))
        skiplist = set(st_cfg.get("skiplist_words", []))
        skip_ids: set[int] = set()
        for w in skiplist:
            ids = self.tokenizer.encode(w, add_special_tokens=False)
            if len(ids) == 1:
                skip_ids.add(int(ids[0]))
        self.skip_tensor = torch.tensor(sorted(skip_ids), device=device, dtype=torch.long)

    def encode_chunk_int8(
        self, texts: list[str], is_query: bool, batch_size: int, max_len: int
    ) -> tuple[list[np.ndarray], list[np.ndarray]]:
        """Return per-item lists of (int8 [L_i, 128], fp16 scale [L_i]) in original order."""
        import torch
        import torch.nn.functional as F

        n = len(texts)
        if n == 0:
            return [], []

        prefix = self.q_prefix if is_query else self.d_prefix
        formatted = [prefix + t for t in texts]
        order = sorted(range(n), key=lambda i: len(formatted[i]))
        ordered = [formatted[i] for i in order]

        vecs_ord: list[np.ndarray] = [None] * n  # type: ignore[list-item]
        scales_ord: list[np.ndarray] = [None] * n  # type: ignore[list-item]

        with torch.inference_mode():
            for s in range(0, n, batch_size):
                e = min(s + batch_size, n)
                batch = ordered[s:e]
                enc = self.tokenizer(
                    batch,
                    padding=True,
                    truncation=True,
                    max_length=max_len,
                    return_tensors="pt",
                ).to(self.device)
                hidden = self.model(**enc).last_hidden_state
                proj = F.linear(hidden, self.dense_w)
                normed = F.normalize(proj.float(), p=2, dim=-1)
                if not torch.isfinite(normed).all():
                    raise RuntimeError("Non-finite token embeddings from LateOn-Code-pretrain!")

                mask = enc["attention_mask"].bool()
                if not is_query and self.skip_tensor.numel() > 0:
                    mask = mask & (~torch.isin(enc["input_ids"], self.skip_tensor))

                # Quantize per-token to symmetric int8 with fp16 max-abs scale.
                absmax = normed.abs().amax(dim=-1, keepdim=True).clamp(min=1e-6)
                q_i8 = torch.round(normed / absmax * 127.0).clamp(-127.0, 127.0).to(torch.int8)
                sc_f16 = absmax.squeeze(-1).to(torch.float16)

                q_cpu = q_i8.cpu().numpy()
                sc_cpu = sc_f16.cpu().numpy()
                m_cpu = mask.cpu().numpy()

                for bi in range(e - s):
                    keep = m_cpu[bi]
                    if not keep.any():
                        keep[0] = True
                    vecs_ord[s + bi] = q_cpu[bi][keep]
                    scales_ord[s + bi] = sc_cpu[bi][keep]

        vecs_out: list[np.ndarray] = [None] * n  # type: ignore[list-item]
        scales_out: list[np.ndarray] = [None] * n  # type: ignore[list-item]
        for ord_i, orig_i in enumerate(order):
            vecs_out[orig_i] = vecs_ord[ord_i]
            scales_out[orig_i] = scales_ord[ord_i]
        return vecs_out, scales_out


def cache_dense_teacher(
    teacher_name: str,
    snap: Path,
    sha: str,
    splits_data: list[tuple[str, list[str], bool, int]],
    args: argparse.Namespace,
    device: Any,
) -> dict[str, Any]:
    import torch

    state_path = args.cache_dir / f"{teacher_name}_state.json"
    done_path = args.cache_dir / f"{teacher_name}.done"
    if done_path.exists():
        print(f"[cache:{teacher_name}] already done ({done_path}), skipping", flush=True)
        return json.loads(done_path.read_text(encoding="utf-8"))

    t_load = time.monotonic()
    if device.type == "cuda":
        torch.cuda.reset_peak_memory_stats()

    runner = DenseTeacher(teacher_name, snap, device)
    dim = runner.dim
    load_s = round(time.monotonic() - t_load, 2)
    t0 = time.monotonic()

    if state_path.exists():
        state = json.loads(state_path.read_text(encoding="utf-8"))
        if state.get("sha") != sha or int(state.get("dim", -1)) != dim:
            raise RuntimeError(f"{state_path} mismatch vs current sha/dim")
    else:
        state = {
            "teacher": teacher_name,
            "repo": TEACHER_REPOS[teacher_name],
            "sha": sha,
            "dim": dim,
            "splits": {name: {"n": len(txts), "done": 0} for name, txts, _, _ in splits_data},
        }
        atomic_write_json(state_path, state)

    total_encoded = 0
    for split_name, texts, is_query, max_len in splits_data:
        n = len(texts)
        sp = state["splits"][split_name]
        if int(sp["n"]) != n:
            raise RuntimeError(f"{teacher_name}/{split_name}: count mismatch {sp['n']} vs {n}")
        done = int(sp["done"])
        mmap_path = args.cache_dir / f"{teacher_name}_{split_name}.f16.mmap"
        expected_bytes = n * dim * 2
        mode = "r+" if (mmap_path.exists() and mmap_path.stat().st_size == expected_bytes and done > 0) else "w+"
        if mode == "w+":
            done = 0
            sp["done"] = 0
        mm = np.memmap(mmap_path, dtype=np.float16, mode=mode, shape=(n, dim))
        if done >= n:
            print(f"[cache:{teacher_name}] {split_name} already complete ({n:,})", flush=True)
            continue

        t_sp = time.monotonic()
        bs = args.batch_size * 2 if is_query else args.batch_size
        for s in range(done, n, args.chunk_size):
            e = min(s + args.chunk_size, n)
            vecs = runner.encode_chunk(texts[s:e], is_query=is_query, batch_size=bs, max_len=max_len)
            mm[s:e] = vecs
            mm.flush()
            sp["done"] = e
            atomic_write_json(state_path, state)
            total_encoded += (e - s)
            el = time.monotonic() - t_sp
            rate = (e - done) / max(el, 1e-6)
            print(
                f"[cache:{teacher_name}] {split_name}: {e:,}/{n:,} ({100.0 * e / max(1, n):.1f}%) "
                f"rate={rate:.1f} texts/s",
                flush=True,
            )

    elapsed = round(time.monotonic() - t0, 2)
    peak_gb = round(torch.cuda.max_memory_allocated() / 1e9, 2) if device.type == "cuda" else 0.0
    summary = {
        "teacher": teacher_name,
        "repo": TEACHER_REPOS[teacher_name],
        "sha": sha,
        "dim": dim,
        "encoded_this_run": total_encoded,
        "total_items": sum(len(x[1]) for x in splits_data),
        "load_s": load_s,
        "wallclock_s": elapsed,
        "texts_per_s": round(total_encoded / max(elapsed, 1e-6), 1),
        "peak_vram_gb": peak_gb,
        "finished_at": dt.datetime.now(dt.UTC).isoformat(timespec="seconds"),
    }
    atomic_write_json(done_path, summary)
    print(
        f"[cache:{teacher_name}] DONE {total_encoded:,} texts in {elapsed}s "
        f"({summary['texts_per_s']} texts/s, peak VRAM {peak_gb} GB)",
        flush=True,
    )
    return summary


def cache_lateon_teacher(
    snap: Path,
    sha: str,
    splits_data: list[tuple[str, list[str], bool, int]],
    args: argparse.Namespace,
    device: Any,
) -> dict[str, Any]:
    import torch

    state_path = args.cache_dir / "lateon_state.json"
    done_path = args.cache_dir / "lateon.done"
    if done_path.exists():
        print(f"[cache:lateon] already done ({done_path}), skipping", flush=True)
        return json.loads(done_path.read_text(encoding="utf-8"))

    t_load = time.monotonic()
    if device.type == "cuda":
        torch.cuda.reset_peak_memory_stats()

    runner = LateOnTeacher(snap, device)
    dim = runner.dim
    load_s = round(time.monotonic() - t_load, 2)
    t0 = time.monotonic()

    if state_path.exists():
        state = json.loads(state_path.read_text(encoding="utf-8"))
        if state.get("sha") != sha or int(state.get("dim", -1)) != dim:
            raise RuntimeError(f"{state_path} mismatch vs current sha/dim")
    else:
        state = {
            "teacher": "lateon",
            "repo": TEACHER_REPOS["lateon"],
            "sha": sha,
            "dim": dim,
            "splits": {name: {"n": len(txts), "done": 0, "total_toks": 0} for name, txts, _, _ in splits_data},
        }
        atomic_write_json(state_path, state)

    total_encoded = 0
    for split_name, texts, is_query, max_len in splits_data:
        n = len(texts)
        sp = state["splits"][split_name]
        if int(sp["n"]) != n:
            raise RuntimeError(f"lateon/{split_name}: count mismatch {sp['n']} vs {n}")
        done = int(sp["done"])
        total_toks = int(sp["total_toks"])

        off_path = args.cache_dir / f"lateon_{split_name}_offsets.i64.mmap"
        vec_path = args.cache_dir / f"lateon_{split_name}_vecs.i8.bin"
        sc_path = args.cache_dir / f"lateon_{split_name}_scales.f16.bin"

        expected_off_bytes = (n + 1) * 8
        resuming = (
            done > 0
            and off_path.exists()
            and off_path.stat().st_size == expected_off_bytes
            and vec_path.exists()
            and sc_path.exists()
        )
        if resuming:
            off_mm = np.memmap(off_path, dtype=np.int64, mode="r+", shape=(n + 1,))
            total_toks = int(off_mm[done])
            # Truncate any partial tail from an interrupted previous run.
            with vec_path.open("r+b") as vf:
                vf.truncate(total_toks * dim)
            with sc_path.open("r+b") as sf:
                sf.truncate(total_toks * 2)
        else:
            done = 0
            total_toks = 0
            sp["done"] = 0
            sp["total_toks"] = 0
            off_mm = np.memmap(off_path, dtype=np.int64, mode="w+", shape=(n + 1,))
            off_mm[0] = 0
            off_mm.flush()
            vec_path.write_bytes(b"")
            sc_path.write_bytes(b"")

        if done >= n:
            print(f"[cache:lateon] {split_name} already complete ({n:,}, {total_toks:,} toks)", flush=True)
            continue

        t_sp = time.monotonic()
        bs = args.batch_size * 2 if is_query else args.batch_size
        with vec_path.open("ab") as vf, sc_path.open("ab") as sf:
            for s in range(done, n, args.chunk_size):
                e = min(s + args.chunk_size, n)
                vecs_list, scales_list = runner.encode_chunk_int8(
                    texts[s:e], is_query=is_query, batch_size=bs, max_len=max_len
                )
                cat_v = np.concatenate(vecs_list, axis=0)
                cat_s = np.concatenate(scales_list, axis=0)
                vf.write(cat_v.tobytes())
                sf.write(cat_s.tobytes())
                vf.flush()
                sf.flush()

                cur_off = total_toks
                for i, v in enumerate(vecs_list):
                    cur_off += v.shape[0]
                    off_mm[s + i + 1] = cur_off
                off_mm.flush()
                total_toks = cur_off

                sp["done"] = e
                sp["total_toks"] = total_toks
                atomic_write_json(state_path, state)
                total_encoded += (e - s)

                el = time.monotonic() - t_sp
                rate = (e - done) / max(el, 1e-6)
                avg_tok = total_toks / max(1, e)
                print(
                    f"[cache:lateon] {split_name}: {e:,}/{n:,} ({100.0 * e / max(1, n):.1f}%) "
                    f"rate={rate:.1f} texts/s avg_toks={avg_tok:.1f}",
                    flush=True,
                )

    elapsed = round(time.monotonic() - t0, 2)
    peak_gb = round(torch.cuda.max_memory_allocated() / 1e9, 2) if device.type == "cuda" else 0.0
    disk_bytes = sum(
        (args.cache_dir / f"lateon_{name}_{suf}").stat().st_size
        for name, _, _, _ in splits_data
        for suf in ("vecs.i8.bin", "scales.f16.bin", "offsets.i64.mmap")
    )
    summary = {
        "teacher": "lateon",
        "repo": TEACHER_REPOS["lateon"],
        "sha": sha,
        "dim": dim,
        "encoded_this_run": total_encoded,
        "total_items": sum(len(x[1]) for x in splits_data),
        "total_tokens": {name: int(state["splits"][name]["total_toks"]) for name, _, _, _ in splits_data},
        "disk_gb": round(disk_bytes / 1e9, 3),
        "load_s": load_s,
        "wallclock_s": elapsed,
        "texts_per_s": round(total_encoded / max(elapsed, 1e-6), 1),
        "peak_vram_gb": peak_gb,
        "finished_at": dt.datetime.now(dt.UTC).isoformat(timespec="seconds"),
    }
    atomic_write_json(done_path, summary)
    print(
        f"[cache:lateon] DONE {total_encoded:,} texts in {elapsed}s "
        f"({summary['texts_per_s']} texts/s, disk={summary['disk_gb']} GB, peak VRAM {peak_gb} GB)",
        flush=True,
    )
    return summary


def parse_args() -> argparse.Namespace:
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument("--teacher", choices=["f2llm", "gemma2", "lateon"], required=True)
    ap.add_argument("--data-dir", type=Path, required=True)
    ap.add_argument("--cache-dir", type=Path, required=True)
    ap.add_argument("--batch-size", type=int, default=64)
    ap.add_argument("--chunk-size", type=int, default=16384)
    ap.add_argument("--max-q-len", type=int, default=128)
    ap.add_argument("--max-d-len", type=int, default=384)
    ap.add_argument("--limit", type=int, default=0, help="Optional cap on items per split (e.g. 2000 for throughput probe)")
    ap.add_argument("--device", default="cuda")
    ap.add_argument("--offline", action="store_true")
    return ap.parse_args()


def main() -> None:
    args = parse_args()
    common.harden_env(offline=args.offline, cpu_only=args.device == "cpu")
    import torch
    from huggingface_hub import snapshot_download  # noqa: F401

    args.cache_dir.mkdir(parents=True, exist_ok=True)
    device = torch.device(args.device)

    repo = TEACHER_REPOS[args.teacher]
    sha = common.locked_sha("models", repo)
    snap = common.local_model_snapshot(repo, revision=sha, offline=args.offline)

    train_q = pq.read_table(args.data_dir / "train.parquet", columns=["query"])["query"].to_pylist()
    val_q = pq.read_table(args.data_dir / "val.parquet", columns=["query"])["query"].to_pylist()
    docs = pq.read_table(args.data_dir / "docs.parquet", columns=["text"])["text"].to_pylist()

    if args.limit > 0:
        train_q = train_q[: args.limit]
        val_q = val_q[: min(len(val_q), args.limit)]
        docs = docs[: args.limit]

    splits_data = [
        ("train_q", train_q, True, args.max_q_len),
        ("val_q", val_q, True, args.max_q_len),
        ("docs", docs, False, args.max_d_len),
    ]

    if args.teacher == "lateon":
        cache_lateon_teacher(snap, sha, splits_data, args, device)
    else:
        cache_dense_teacher(args.teacher, snap, sha, splits_data, args, device)


if __name__ == "__main__":
    main()
