#!/usr/bin/env python3
"""Evaluate retrieval models on FocusBench (dev by default; locked test ONLY with --final).

Metrics: NDCG@10 and MRR@10 (x100), scored per repository (matching guardd's workspace search),
reported as pooled mean, macro-averaged mean across repositories, per-repository breakdown,
docstring-free vs documented target breakdown, and paired bootstrap 95% confidence intervals.

Supports:
- BM25 with identifier splitting (camelCase, PascalCase, snake_case, digits, punctuation)
- Static models (model2vec StaticModel from Hub pinned SHA or local exported directory)
- Exported guardd students (safetensors + tokenizer.json + export_meta.json, mean pooling + optional linear)
- Pinned Hub dense baselines (granite-embedding-small-english-r2, F2LLM-v2-80M, F2LLM-v2-330M, embeddinggemma-2)
- Hybrid Reciprocal Rank Fusion (RRF) combining any dense/static ranker with identifier-split BM25.

Test split protection:
- Never prints, logs, or saves test query text or per-query snippets.
- Refuses to read ~/.local/share/webtile-focusbench/focusbench-test/ unless --final is passed
  and every file passes bench/focusbench-test.sha256 verification.
"""

from __future__ import annotations

import argparse
import datetime as dt
import hashlib
import json
import math
import re
import sys
import time
from collections import defaultdict
from pathlib import Path
from typing import Any

import numpy as np

sys.path.insert(0, str(Path(__file__).resolve().parent.parent))
import common  # noqa: E402

EMBED_DIR = common.EMBED_DIR
FOCUSBENCH_DEV_DIR = EMBED_DIR / "bench/focusbench-dev"
FOCUSBENCH_TEST_DIR = Path.home() / ".local/share/webtile-focusbench/focusbench-test"
FOCUSBENCH_TEST_SHA = EMBED_DIR / "bench/focusbench-test.sha256"
DEFAULT_OUT_DIR = EMBED_DIR / "results/focusbench"

IDENT_SPLIT_RE = re.compile(
    r"[A-Z]+(?=[A-Z][a-z])|[A-Z]?[a-z]+|[A-Z]+(?![a-z])|[0-9]+"
)
RAW_WORD_RE = re.compile(r"[A-Za-z0-9_]+")


def verify_test_sha() -> None:
    if not FOCUSBENCH_TEST_SHA.exists():
        raise SystemExit(f"missing {FOCUSBENCH_TEST_SHA}")
    for line in FOCUSBENCH_TEST_SHA.read_text(encoding="utf-8").splitlines():
        line = line.strip()
        if not line:
            continue
        expected, path_str = line.split(None, 1)
        p = Path(path_str.strip())
        if not p.exists():
            raise SystemExit(f"missing test file {p.name}")
        got = hashlib.sha256(p.read_bytes()).hexdigest()
        if got != expected:
            raise SystemExit(f"SHA-256 mismatch on test file {p.name}")


def load_focusbench(
    split: str,
    allow_final: bool,
    bench_dir: Path | None = None,
) -> tuple[dict[str, list[dict]], dict[str, list[dict]], dict[str, dict[str, int]]]:
    if split == "test":
        if not allow_final:
            raise SystemExit("Refusing to evaluate FocusBench test split without explicit --final flag.")
        verify_test_sha()
        root = FOCUSBENCH_TEST_DIR
    elif split == "dev":
        root = FOCUSBENCH_DEV_DIR
    elif split == "devlarge":
        # Mined dev-large repositories (run 2): same file layout, built by data/issues/mine_issues.py.
        if bench_dir is None:
            raise SystemExit("--split devlarge needs --bench-dir")
        root = bench_dir
    else:
        raise SystemExit(f"unknown split: {split}")

    corpus_by_repo: dict[str, list[dict]] = defaultdict(list)
    with (root / "corpus.jsonl").open(encoding="utf-8") as fh:
        for line in fh:
            row = json.loads(line)
            corpus_by_repo[row["repo"]].append(row)

    queries_by_repo: dict[str, list[dict]] = defaultdict(list)
    with (root / "queries.jsonl").open(encoding="utf-8") as fh:
        for line in fh:
            row = json.loads(line)
            queries_by_repo[row["repo"]].append(row)

    qrels: dict[str, dict[str, int]] = defaultdict(dict)
    with (root / "qrels.jsonl").open(encoding="utf-8") as fh:
        for line in fh:
            row = json.loads(line)
            qrels[row["query-id"]][row["corpus-id"]] = int(row["score"])

    return dict(corpus_by_repo), dict(queries_by_repo), dict(qrels)


# --------------------------------------------------------------------------- metrics & bootstrap


def ndcg_at_k(ranked_ids: list[str], rels: dict[str, int], k: int = 10) -> float:
    dcg = 0.0
    for idx, doc_id in enumerate(ranked_ids[:k]):
        rel = rels.get(doc_id, 0)
        if rel > 0:
            dcg += (2.0**rel - 1.0) / math.log2(idx + 2.0)
    ideal_rels = sorted((r for r in rels.values() if r > 0), reverse=True)[:k]
    if not ideal_rels:
        return 0.0
    idcg = sum((2.0**r - 1.0) / math.log2(idx + 2.0) for idx, r in enumerate(ideal_rels))
    return (dcg / idcg) if idcg > 0.0 else 0.0


def mrr_at_k(ranked_ids: list[str], rels: dict[str, int], k: int = 10) -> float:
    for idx, doc_id in enumerate(ranked_ids[:k]):
        if rels.get(doc_id, 0) > 0:
            return 1.0 / (idx + 1.0)
    return 0.0


def bootstrap_ci(values: np.ndarray, n_resamples: int = 2000, seed: int = 20261209) -> dict[str, float]:
    if len(values) == 0:
        return {"mean": 0.0, "ci95_lo": 0.0, "ci95_hi": 0.0}
    rng = np.random.default_rng(seed)
    idx = rng.integers(0, len(values), size=(n_resamples, len(values)))
    means = values[idx].mean(axis=1)
    lo, hi = np.percentile(means, [2.5, 97.5])
    return {
        "mean": round(float(values.mean()), 3),
        "ci95_lo": round(float(lo), 3),
        "ci95_hi": round(float(hi), 3),
    }


def paired_bootstrap_delta(
    a_scores: dict[str, float],
    b_scores: dict[str, float],
    n_resamples: int = 2000,
    seed: int = 20261209,
) -> dict[str, float]:
    qids = sorted(set(a_scores.keys()) & set(b_scores.keys()))
    if not qids:
        return {"n": 0, "delta": 0.0, "ci95_lo": 0.0, "ci95_hi": 0.0, "p_a_gt_b": 0.0}
    diffs = np.asarray([a_scores[q] - b_scores[q] for q in qids], dtype=np.float64)
    rng = np.random.default_rng(seed)
    idx = rng.integers(0, len(diffs), size=(n_resamples, len(diffs)))
    means = diffs[idx].mean(axis=1)
    lo, hi = np.percentile(means, [2.5, 97.5])
    return {
        "n": len(qids),
        "delta": round(float(diffs.mean()), 3),
        "ci95_lo": round(float(lo), 3),
        "ci95_hi": round(float(hi), 3),
        "p_a_gt_b": round(float((means > 0.0).mean()), 4),
    }


def score_rankings(
    rankings: dict[str, list[str]],
    corpus_by_repo: dict[str, list[dict]],
    queries_by_repo: dict[str, list[dict]],
    qrels: dict[str, dict[str, int]],
) -> dict[str, Any]:
    has_doc_map: dict[str, bool] = {}
    for rows in corpus_by_repo.values():
        for r in rows:
            has_doc_map[r["_id"]] = bool(r.get("has_doc", False))

    per_query_ndcg: dict[str, float] = {}
    per_query_mrr: dict[str, float] = {}
    per_repo_ndcg: dict[str, list[float]] = defaultdict(list)
    per_repo_mrr: dict[str, list[float]] = defaultdict(list)
    nodoc_ndcg: list[float] = []
    hasdoc_ndcg: list[float] = []

    for repo, qrows in sorted(queries_by_repo.items()):
        for q in qrows:
            qid = q["_id"]
            rels = qrels.get(qid, {})
            ranked = rankings.get(qid, [])
            n10 = 100.0 * ndcg_at_k(ranked, rels, k=10)
            m10 = 100.0 * mrr_at_k(ranked, rels, k=10)
            per_query_ndcg[qid] = round(n10, 4)
            per_query_mrr[qid] = round(m10, 4)
            per_repo_ndcg[repo].append(n10)
            per_repo_mrr[repo].append(m10)
            target_docs = [cid for cid, sc in rels.items() if sc > 0]
            if target_docs and all(not has_doc_map.get(cid, False) for cid in target_docs):
                nodoc_ndcg.append(n10)
            elif target_docs:
                hasdoc_ndcg.append(n10)

    all_ndcg = np.asarray(list(per_query_ndcg.values()), dtype=np.float64)
    all_mrr = np.asarray(list(per_query_mrr.values()), dtype=np.float64)

    per_repo_summary: dict[str, Any] = {}
    for repo in sorted(per_repo_ndcg):
        per_repo_summary[repo] = {
            "n_queries": len(per_repo_ndcg[repo]),
            "ndcg_at_10": bootstrap_ci(np.asarray(per_repo_ndcg[repo], dtype=np.float64)),
            "mrr_at_10": bootstrap_ci(np.asarray(per_repo_mrr[repo], dtype=np.float64)),
        }

    macro_ndcg = float(np.mean([v["ndcg_at_10"]["mean"] for v in per_repo_summary.values()])) if per_repo_summary else 0.0
    macro_mrr = float(np.mean([v["mrr_at_10"]["mean"] for v in per_repo_summary.values()])) if per_repo_summary else 0.0

    return {
        "n_queries": len(per_query_ndcg),
        "pooled_ndcg_at_10": bootstrap_ci(all_ndcg),
        "pooled_mrr_at_10": bootstrap_ci(all_mrr),
        "macro_ndcg_at_10": round(macro_ndcg, 3),
        "macro_mrr_at_10": round(macro_mrr, 3),
        "nodoc_queries": len(nodoc_ndcg),
        "nodoc_ndcg_at_10": bootstrap_ci(np.asarray(nodoc_ndcg, dtype=np.float64)),
        "hasdoc_queries": len(hasdoc_ndcg),
        "hasdoc_ndcg_at_10": bootstrap_ci(np.asarray(hasdoc_ndcg, dtype=np.float64)),
        "per_repo": per_repo_summary,
        "per_query_ndcg": per_query_ndcg,
        "per_query_mrr": per_query_mrr,
    }


# --------------------------------------------------------------------------- BM25 with identifier splitting


def identifier_split_tokens(text: str, stemmer: Any | None = None) -> list[str]:
    """Tokenize code and NL with camelCase/snake_case/digit identifier splitting."""
    out: list[str] = []
    for raw in RAW_WORD_RE.findall(text):
        low = raw.lower()
        parts: list[str] = []
        for seg in raw.split("_"):
            if not seg:
                continue
            subs = IDENT_SPLIT_RE.findall(seg)
            if subs:
                parts.extend(s.lower() for s in subs)
            else:
                parts.append(seg.lower())
        if len(parts) > 1:
            out.append(low)
            out.extend(parts)
        elif parts:
            out.append(parts[0])
        else:
            out.append(low)
    if stemmer is not None and out:
        out = stemmer.stemWords(out)
    return out


def rank_bm25(
    corpus_by_repo: dict[str, list[dict]],
    queries_by_repo: dict[str, list[dict]],
    top_k: int = 100,
    use_stemmer: bool = True,
) -> dict[str, list[str]]:
    import bm25s
    import Stemmer

    stemmer = Stemmer.Stemmer("english") if use_stemmer else None
    rankings: dict[str, list[str]] = {}
    for repo, docs in sorted(corpus_by_repo.items()):
        qrows = queries_by_repo.get(repo, [])
        if not qrows:
            continue
        doc_ids = [d["_id"] for d in docs]
        corpus_toks = [identifier_split_tokens(d["text"], stemmer) for d in docs]
        query_toks = [identifier_split_tokens(q["text"], stemmer) for q in qrows]
        retriever = bm25s.BM25()
        retriever.index(corpus_toks, show_progress=False)
        k = min(top_k, len(doc_ids))
        res_idx, _res_scores = retriever.retrieve(query_toks, k=k, show_progress=False)
        for qi, q in enumerate(qrows):
            rankings[q["_id"]] = [doc_ids[int(di)] for di in res_idx[qi]]
    return rankings


# --------------------------------------------------------------------------- dense / static encoders

MAX_LENGTH_CAP = 8192


def resolve_max_length(tokenizer: Any, model: Any, cap: int = MAX_LENGTH_CAP) -> int:
    """Model's own maximum input length (tokenizer and config limits), capped at `cap`."""
    cands = [cap]
    mml = getattr(tokenizer, "model_max_length", None)
    if isinstance(mml, int) and 0 < mml < 1_000_000:
        cands.append(mml)
    cfg = getattr(model, "config", None)
    for c in (cfg, getattr(cfg, "text_config", None)):
        mpe = getattr(c, "max_position_embeddings", None) if c is not None else None
        if isinstance(mpe, int) and mpe > 0:
            cands.append(mpe)
    return min(cands)


def token_budget_spans(
    tokenizer: Any, texts: list[str], max_length: int, batch_size: int, token_budget: int | None
) -> list[tuple[int, int]]:
    """Split texts into [start, end) batches whose padded token count stays within token_budget.

    Without a budget this is plain fixed-size batching (the previous behaviour). Callers should pass
    length-sorted texts so that padding stays small. Lengths are taken in chunks with return_length
    so token ids for a large corpus are never held in memory at once. A single text longer than the
    budget still forms its own batch of one.
    """
    n = len(texts)
    if not token_budget:
        return [(i, min(i + batch_size, n)) for i in range(0, n, batch_size)]
    lengths: list[int] = []
    for i in range(0, n, 8192):
        enc = tokenizer(
            texts[i : i + 8192],
            truncation=True,
            max_length=max_length,
            return_length=True,
            return_attention_mask=False,
        )
        lengths.extend(int(x) for x in enc["length"])
    spans: list[tuple[int, int]] = []
    start = 0
    while start < n:
        end = start + 1
        longest = lengths[start]
        while end < n and end - start < batch_size:
            cand = max(longest, lengths[end])
            if cand * (end - start + 1) > token_budget:
                break
            longest = cand
            end += 1
        spans.append((start, end))
        start = end
    return spans


class LocalStudentEncoder:
    """Plain transformers + safetensors student encoder (mean pooling + optional linear + L2 norm)."""

    def __init__(
        self,
        model_dir: Path,
        device: str,
        max_length: int | None = 512,
        truncate_dim: int | None = None,
        token_budget: int | None = None,
    ) -> None:
        import torch
        from safetensors.torch import load_file
        from transformers import AutoModel, AutoTokenizer

        self.device = torch.device(device)
        self.dtype = torch.bfloat16 if self.device.type == "cuda" else torch.float32
        self.truncate_dim = truncate_dim
        self.token_budget = token_budget
        meta_path = model_dir / "export_meta.json"
        self.meta = json.loads(meta_path.read_text(encoding="utf-8")) if meta_path.exists() else {}
        self.tokenizer = AutoTokenizer.from_pretrained(str(model_dir), trust_remote_code=False, local_files_only=True)
        self.model = AutoModel.from_pretrained(
            str(model_dir),
            dtype=self.dtype,
            trust_remote_code=False,
            use_kernels=False,
            local_files_only=True,
        ).to(self.device)
        self.model.eval()
        self.max_length = max_length or resolve_max_length(self.tokenizer, self.model)
        self.pooling = self.meta.get("pooling", "mean")
        if self.pooling not in ("mean", "cls"):
            raise ValueError(f"{model_dir}: unsupported pooling {self.pooling!r}")
        # Run-3 exports (embed/train3) record the prompts the student trained with; run-2 exports have
        # none, so they keep encoding raw text. query_by_family is keyed by family name; MTEB families are
        # named after their MTEB task so the per-task query prompt applies when the wrapper passes the task.
        prompts = self.meta.get("prompts") or {}
        self.query_prompt = str(prompts.get("query") or "")
        self.document_prompt = str(prompts.get("document") or "")
        self.query_prompt_by_task = dict(prompts.get("query_by_family") or {})
        self.proj_w = None
        self.proj_b = None
        proj_path = model_dir / "projection.safetensors"
        if proj_path.exists():
            st = load_file(str(proj_path))
            self.proj_w = st["weight"].to(device=self.device, dtype=self.dtype)
            if "bias" in st:
                self.proj_b = st["bias"].to(device=self.device, dtype=self.dtype)

    def encode(
        self, texts: list[str], batch_size: int = 128, is_query: bool = False, task_name: str | None = None
    ) -> np.ndarray:
        import torch
        import torch.nn.functional as F

        if is_query:
            prefix = self.query_prompt_by_task.get(task_name or "", self.query_prompt)
        else:
            prefix = self.document_prompt
        if prefix:
            texts = [prefix + t for t in texts]
        max_len = self.max_length
        outs: list[np.ndarray] = []
        spans = token_budget_spans(self.tokenizer, texts, max_len, batch_size, self.token_budget)
        with torch.inference_mode():
            for start, end in spans:
                batch = texts[start:end]
                enc = self.tokenizer(
                    batch,
                    padding=True,
                    truncation=True,
                    max_length=max_len,
                    return_tensors="pt",
                ).to(self.device)
                hidden = self.model(**enc).last_hidden_state
                if self.pooling == "cls":
                    pooled = hidden[:, 0]
                else:
                    mask = enc["attention_mask"].unsqueeze(-1).to(hidden.dtype)
                    pooled = (hidden * mask).sum(dim=1) / mask.sum(dim=1).clamp(min=1e-6)
                if self.proj_w is not None:
                    pooled = F.linear(pooled, self.proj_w, self.proj_b)
                if self.truncate_dim is not None:
                    pooled = pooled[:, : self.truncate_dim]
                pooled = F.normalize(pooled.float(), p=2, dim=-1)
                outs.append(pooled.cpu().numpy().astype(np.float32))
        return np.concatenate(outs, axis=0) if outs else np.zeros((0, 1), dtype=np.float32)


class StaticEncoder:
    def __init__(self, model_name_or_path: str, revision: str | None = None, local_only: bool = False) -> None:
        from model2vec import StaticModel

        p = Path(model_name_or_path)
        if p.is_dir():
            self.model = StaticModel.from_pretrained(str(p))
        else:
            rev = revision or common.locked_sha("models", model_name_or_path)
            snap = str(common.local_model_snapshot(model_name_or_path, revision=rev, offline=local_only))
            self.model = StaticModel.from_pretrained(snap)

    def encode(self, texts: list[str], batch_size: int = 512, is_query: bool = False) -> np.ndarray:
        vecs = np.asarray(self.model.encode(texts), dtype=np.float32)
        norms = np.linalg.norm(vecs, axis=1, keepdims=True)
        return vecs / np.maximum(norms, 1e-12)


# Hub candidates whose pooling and prompts come from their sentence-transformers files
# (1_Pooling/config.json and config_sentence_transformers.json, the card's machine-readable form).
CARD_CONFIG_REPOS = frozenset(
    {
        "ibm-granite/granite-embedding-english-r2",
        "Alibaba-NLP/gte-modernbert-base",
        "Shuu12121/CodeSearch-ModernBERT-Crow-Plus",
        "Qwen/Qwen3-Embedding-0.6B",
        "BAAI/bge-code-v1",
        "Kwaipilot/OASIS-code-embedding-1.5B",
    }
)
# bge-code-v1 ships no sentence-transformers query prompt; its card's code-retrieval template is used.
CARD_QUERY_TEMPLATE_FALLBACK = {
    "BAAI/bge-code-v1": "<instruct>Given a web search query, retrieve relevant code that can help answer the query.\n<query>",
}
POOLING_MODE_KEYS = {"cls": "pooling_mode_cls_token", "mean": "pooling_mode_mean_tokens", "last": "pooling_mode_lasttoken"}


def card_pooling(snap: Path) -> str:
    cfg = json.loads((snap / "1_Pooling" / "config.json").read_text(encoding="utf-8"))
    modes = [name for name, key in POOLING_MODE_KEYS.items() if cfg.get(key)]
    if len(modes) != 1:
        raise ValueError(f"{snap}: expected exactly one pooling mode, found {modes}")
    return modes[0]


def card_prompts(snap: Path, repo_id: str) -> tuple[str, str]:
    cfg_path = snap / "config_sentence_transformers.json"
    prompts = json.loads(cfg_path.read_text(encoding="utf-8")).get("prompts", {}) if cfg_path.exists() else {}
    query = prompts.get("query") or CARD_QUERY_TEMPLATE_FALLBACK.get(repo_id, "")
    return query, prompts.get("document", "")


def last_token_index(attention_mask: Any) -> Any:
    """Index of each row's last real token, correct for right and left padding."""
    import torch

    seq_len = attention_mask.size(1)
    if bool(attention_mask[:, -1].all()):
        return torch.full((attention_mask.size(0),), seq_len - 1, device=attention_mask.device, dtype=torch.long)
    return attention_mask.sum(dim=1) - 1


class HubDenseEncoder:
    """Explicit transformers encoder for pinned Hub baselines (bf16, use_kernels=False, no trust_remote_code)."""

    def __init__(
        self,
        repo_id: str,
        device: str,
        revision: str | None = None,
        max_length: int | None = 512,
        offline: bool = False,
        token_budget: int | None = None,
    ) -> None:
        import torch
        from transformers import AutoConfig, AutoModel, AutoTokenizer

        self.repo_id = repo_id
        self.device = torch.device(device)
        self.dtype = torch.bfloat16 if self.device.type == "cuda" else torch.float32
        self.token_budget = token_budget
        rev = revision or common.locked_sha("models", repo_id)
        snap = str(common.local_model_snapshot(repo_id, revision=rev, offline=offline))
        self.force_eos = repo_id.startswith("codefuse-ai/F2LLM-v2-")
        self.query_prompt = ""
        self.document_prompt = ""

        self.tokenizer = AutoTokenizer.from_pretrained(
            snap, trust_remote_code=False, local_files_only=True
        )
        if repo_id == "google/embeddinggemma-2":
            cfg = AutoConfig.from_pretrained(
                snap, trust_remote_code=False, local_files_only=True
            )
            cfg.vision_config = None
            cfg.audio_config = None
            self.model = AutoModel.from_pretrained(
                snap,
                config=cfg,
                dtype=self.dtype,
                trust_remote_code=False,
                use_kernels=False,
                local_files_only=True,
            ).to(self.device)
            self.pooling = "mean"
        elif repo_id.startswith("codefuse-ai/F2LLM-v2-"):
            self.model = AutoModel.from_pretrained(
                snap,
                dtype=self.dtype,
                trust_remote_code=False,
                use_kernels=False,
                local_files_only=True,
            ).to(self.device)
            self.pooling = "last"
        elif repo_id == "ibm-granite/granite-embedding-small-english-r2":
            self.model = AutoModel.from_pretrained(
                snap,
                dtype=self.dtype,
                trust_remote_code=False,
                use_kernels=False,
                local_files_only=True,
            ).to(self.device)
            self.pooling = "cls"
        elif repo_id in CARD_CONFIG_REPOS:
            self.model = AutoModel.from_pretrained(
                snap,
                dtype=self.dtype,
                trust_remote_code=False,
                use_kernels=False,
                local_files_only=True,
            ).to(self.device)
            self.pooling = card_pooling(Path(snap))
            self.query_prompt, self.document_prompt = card_prompts(Path(snap), repo_id)
        else:
            raise ValueError(f"unsupported Hub dense model: {repo_id}")
        self.model.eval()
        self.max_length = max_length or resolve_max_length(self.tokenizer, self.model)

    def _format_texts(self, texts: list[str], is_query: bool, titles: list[str] | None = None) -> list[str]:
        if self.repo_id == "google/embeddinggemma-2":
            if is_query:
                return [f"task: code retrieval | query: {t}" for t in texts]
            tlist = titles or ["none"] * len(texts)
            return [f"title: {ti or 'none'} | text: {tx}" for ti, tx in zip(tlist, texts, strict=True)]
        if self.repo_id.startswith("codefuse-ai/F2LLM-v2-"):
            if is_query:
                prefix = "Instruct: Given a question, retrieve passages that can help answer the question.\nQuery: "
                return [prefix + t for t in texts]
            return texts
        prompt = self.query_prompt if is_query else self.document_prompt
        return [prompt + t for t in texts] if prompt else texts

    def encode(self, texts: list[str], batch_size: int = 64, is_query: bool = False, titles: list[str] | None = None) -> np.ndarray:
        import torch
        import torch.nn.functional as F

        formatted = self._format_texts(texts, is_query=is_query, titles=titles)
        max_len = self.max_length
        outs: list[np.ndarray] = []
        spans = token_budget_spans(self.tokenizer, formatted, max_len, batch_size, self.token_budget)
        with torch.inference_mode():
            for start, end in spans:
                batch = formatted[start:end]
                enc = self.tokenizer(
                    batch,
                    padding=True,
                    truncation=True,
                    max_length=max_len,
                    return_tensors="pt",
                ).to(self.device)
                if self.force_eos and self.tokenizer.eos_token_id is not None:
                    # Ensure truncated sequences still terminate with EOS for F2LLM-v2 last-token pooling.
                    ids = enc["input_ids"]
                    mask = enc["attention_mask"]
                    last_pos = mask.sum(dim=1) - 1
                    eos_id = int(self.tokenizer.eos_token_id)
                    rows_idx = torch.arange(ids.size(0), device=ids.device)
                    needs_eos = ids[rows_idx, last_pos] != eos_id
                    if needs_eos.any():
                        ids[rows_idx[needs_eos], last_pos[needs_eos]] = eos_id
                out = self.model(**enc)
                hidden = out.last_hidden_state
                if self.pooling == "cls":
                    pooled = hidden[:, 0]
                elif self.pooling == "last":
                    pos = last_token_index(enc["attention_mask"])
                    pooled = hidden[torch.arange(hidden.size(0), device=hidden.device), pos]
                else:
                    mask = enc["attention_mask"].unsqueeze(-1).to(hidden.dtype)
                    pooled = (hidden * mask).sum(dim=1) / mask.sum(dim=1).clamp(min=1e-6)
                pooled = F.normalize(pooled.float(), p=2, dim=-1)
                if not torch.isfinite(pooled).all():
                    raise RuntimeError(f"Non-finite embeddings detected from {self.repo_id}")
                outs.append(pooled.cpu().numpy().astype(np.float32))
        return np.concatenate(outs, axis=0) if outs else np.zeros((0, 1), dtype=np.float32)


def rank_dense(
    encoder: Any,
    corpus_by_repo: dict[str, list[dict]],
    queries_by_repo: dict[str, list[dict]],
    batch_size: int = 64,
    top_k: int = 100,
) -> dict[str, list[str]]:
    rankings: dict[str, list[str]] = {}
    for repo, docs in sorted(corpus_by_repo.items()):
        qrows = queries_by_repo.get(repo, [])
        if not qrows:
            continue
        doc_ids = [d["_id"] for d in docs]
        doc_texts = [d["text"] for d in docs]
        doc_titles = [d.get("path") or "none" for d in docs]
        q_texts = [q["text"] for q in qrows]

        if isinstance(encoder, HubDenseEncoder):
            c_emb = encoder.encode(doc_texts, batch_size=batch_size, is_query=False, titles=doc_titles)
            q_emb = encoder.encode(q_texts, batch_size=batch_size, is_query=True)
        else:
            c_emb = encoder.encode(doc_texts, batch_size=batch_size, is_query=False)
            q_emb = encoder.encode(q_texts, batch_size=batch_size, is_query=True)

        scores = q_emb @ c_emb.T
        k = min(top_k, len(doc_ids))
        for qi, q in enumerate(qrows):
            row = scores[qi]
            if k < len(doc_ids):
                top_idx = np.argpartition(-row, k - 1)[:k]
                top_idx = top_idx[np.argsort(-row[top_idx])]
            else:
                top_idx = np.argsort(-row)
            rankings[q["_id"]] = [doc_ids[int(di)] for di in top_idx]
    return rankings


def fuse_rrf(
    dense_rankings: dict[str, list[str]],
    bm25_rankings: dict[str, list[str]],
    rrf_k: int = 60,
    w_dense: float = 1.0,
    w_bm25: float = 1.0,
    top_k: int = 100,
) -> dict[str, list[str]]:
    fused: dict[str, list[str]] = {}
    for qid in sorted(set(dense_rankings.keys()) | set(bm25_rankings.keys())):
        scores: dict[str, float] = defaultdict(float)
        for rank, doc_id in enumerate(dense_rankings.get(qid, []), start=1):
            scores[doc_id] += w_dense / (rrf_k + rank)
        for rank, doc_id in enumerate(bm25_rankings.get(qid, []), start=1):
            scores[doc_id] += w_bm25 / (rrf_k + rank)
        ranked = sorted(scores.items(), key=lambda kv: (-kv[1], kv[0]))[:top_k]
        fused[qid] = [doc_id for doc_id, _ in ranked]
    return fused


def parse_args() -> argparse.Namespace:
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument("--model-kind", choices=["bm25", "static", "student", "hf"], required=True)
    ap.add_argument("--model", required=True, help="Model name, 'bm25-ident', or local path")
    ap.add_argument("--name", help="Output slug override")
    ap.add_argument("--split", choices=["dev", "devlarge", "test"], default="dev")
    ap.add_argument("--bench-dir", type=Path, help="Directory with queries/qrels/corpus .jsonl for --split devlarge")
    ap.add_argument("--final", action="store_true", help="Required to evaluate the locked FocusBench test split")
    ap.add_argument("--device", default="cuda" if Path("/dev/nvidia0").exists() else "cpu")
    ap.add_argument("--batch-size", type=int, default=64)
    ap.add_argument("--max-length", type=int, default=512)
    ap.add_argument("--truncate-dim", type=int, default=None)
    ap.add_argument("--hybrid-rrf", action="store_true", help="Also compute hybrid RRF with identifier-split BM25")
    ap.add_argument("--rrf-k", type=int, default=60)
    ap.add_argument("--w-dense", type=float, default=1.0)
    ap.add_argument("--w-bm25", type=float, default=1.0)
    ap.add_argument("--compare-to", type=Path, help="Optional baseline FocusBench result JSON for paired bootstrap CI")
    ap.add_argument("--out-dir", type=Path, default=DEFAULT_OUT_DIR)
    ap.add_argument("--offline", action="store_true")
    return ap.parse_args()


def main() -> None:
    args = parse_args()
    cpu_only = args.model_kind in ("bm25", "static") or args.device == "cpu"
    common.harden_env(offline=args.offline, cpu_only=cpu_only)

    corpus_by_repo, queries_by_repo, qrels = load_focusbench(args.split, allow_final=args.final, bench_dir=args.bench_dir)
    t0 = time.monotonic()

    if args.model_kind == "bm25":
        rankings = rank_bm25(corpus_by_repo, queries_by_repo)
    elif args.model_kind == "static":
        enc = StaticEncoder(args.model, local_only=args.offline)
        rankings = rank_dense(enc, corpus_by_repo, queries_by_repo, batch_size=max(256, args.batch_size))
    elif args.model_kind == "student":
        enc = LocalStudentEncoder(
            Path(args.model),
            device=args.device,
            max_length=args.max_length,
            truncate_dim=args.truncate_dim,
        )
        rankings = rank_dense(enc, corpus_by_repo, queries_by_repo, batch_size=args.batch_size)
    elif args.model_kind == "hf":
        enc = HubDenseEncoder(
            args.model,
            device=args.device,
            max_length=args.max_length,
            offline=args.offline,
        )
        rankings = rank_dense(enc, corpus_by_repo, queries_by_repo, batch_size=args.batch_size)
    else:
        raise SystemExit(f"unknown model-kind: {args.model_kind}")

    elapsed = round(time.monotonic() - t0, 2)
    metrics = score_rankings(rankings, corpus_by_repo, queries_by_repo, qrels)

    slug = args.name or common.model_slug(args.model)
    if args.truncate_dim is not None:
        slug = f"{slug}__d{args.truncate_dim}"

    result: dict[str, Any] = {
        "benchmark": f"FocusBench-{args.split}",
        "model_kind": args.model_kind,
        "model": args.model,
        "slug": slug,
        "truncate_dim": args.truncate_dim,
        "wallclock_s": elapsed,
        "finished_at": dt.datetime.now(dt.UTC).isoformat(timespec="seconds"),
        "metrics": metrics,
    }

    if args.hybrid_rrf and args.model_kind != "bm25":
        bm25_ranks = rank_bm25(corpus_by_repo, queries_by_repo)
        fused_ranks = fuse_rrf(rankings, bm25_ranks, rrf_k=args.rrf_k, w_dense=args.w_dense, w_bm25=args.w_bm25)
        fused_metrics = score_rankings(fused_ranks, corpus_by_repo, queries_by_repo, qrels)
        bm25_metrics = score_rankings(bm25_ranks, corpus_by_repo, queries_by_repo, qrels)
        result["hybrid_rrf"] = {
            "rrf_k": args.rrf_k,
            "w_dense": args.w_dense,
            "w_bm25": args.w_bm25,
            "metrics": fused_metrics,
            "delta_vs_bm25_ndcg": paired_bootstrap_delta(fused_metrics["per_query_ndcg"], bm25_metrics["per_query_ndcg"]),
            "delta_vs_dense_ndcg": paired_bootstrap_delta(fused_metrics["per_query_ndcg"], metrics["per_query_ndcg"]),
        }

    if args.compare_to and args.compare_to.exists():
        base = json.loads(args.compare_to.read_text(encoding="utf-8"))
        bm = base["metrics"]
        result["paired_vs_baseline"] = {
            "baseline_slug": base.get("slug", args.compare_to.stem),
            "ndcg_at_10": paired_bootstrap_delta(metrics["per_query_ndcg"], bm["per_query_ndcg"]),
            "mrr_at_10": paired_bootstrap_delta(metrics["per_query_mrr"], bm["per_query_mrr"]),
        }

    out_dir = args.out_dir / args.split
    out_dir.mkdir(parents=True, exist_ok=True)
    out_path = out_dir / f"{slug}.json"
    out_path.write_text(json.dumps(result, indent=2, sort_keys=True) + "\n", encoding="utf-8")

    p_n = metrics["pooled_ndcg_at_10"]
    p_m = metrics["pooled_mrr_at_10"]
    print(
        f"[FocusBench-{args.split}] {slug}: "
        f"NDCG@10={p_n['mean']:.2f} [{p_n['ci95_lo']:.2f}, {p_n['ci95_hi']:.2f}] "
        f"MRR@10={p_m['mean']:.2f} [{p_m['ci95_lo']:.2f}, {p_m['ci95_hi']:.2f}] "
        f"macro_NDCG@10={metrics['macro_ndcg_at_10']:.2f} "
        f"nodoc_NDCG@10={metrics['nodoc_ndcg_at_10']['mean']:.2f} ({elapsed}s)",
        flush=True,
    )
    if "hybrid_rrf" in result:
        hn = result["hybrid_rrf"]["metrics"]["pooled_ndcg_at_10"]
        dv = result["hybrid_rrf"]["delta_vs_bm25_ndcg"]
        print(
            f"  +BM25 RRF: NDCG@10={hn['mean']:.2f} [{hn['ci95_lo']:.2f}, {hn['ci95_hi']:.2f}] "
            f"(delta vs BM25: {dv['delta']:+.2f} [{dv['ci95_lo']:+.2f}, {dv['ci95_hi']:+.2f}])",
            flush=True,
        )
    if "paired_vs_baseline" in result:
        pb = result["paired_vs_baseline"]["ndcg_at_10"]
        print(
            f"  vs {result['paired_vs_baseline']['baseline_slug']}: "
            f"delta NDCG@10={pb['delta']:+.2f} [{pb['ci95_lo']:+.2f}, {pb['ci95_hi']:+.2f}]",
            flush=True,
        )


if __name__ == "__main__":
    main()
