#!/usr/bin/env python3
"""Build decontaminated, guardd-formatted training and validation datasets from CornStack.

Memory-safe architecture (<6 GB total RSS across 8 forked workers, zero swap):
1. Download explicit pinned CornStack shards (Go 8, JS 6, Python 6, Java 3, PHP 1, Ruby 1;
   25 shards, ~28.5 GB compressed < 30 GB cap) using hf_hub_download and models.lock.json SHAs.
2. Build a compact NumPy-backed decontamination index (~2.2 GB read-only C buffers, zero
   Python dict CoW overhead on fork()):
   - Exact 128-bit SHA-256 on normalized text (sorted uint64 hi/lo arrays).
   - 128-perm MinHash LSH (18 bands x 7 rows, sorted uint64 band arrays + uint32 sig matrix,
     verified Jaccard >= 0.80).
   Covers all 12 MTEB(Code, v1) snapshots from results/g1.json (incl. CodeEditSearchRetrieval
   train split), FocusBench dev, and FocusBench test (HASH-ONLY; test text never printed or kept).
3. Process shards in parallel via fork() workers; each worker writes its clean formatted rows to
   a per-shard temp parquet under $TMPDIR/build_data_shards/ (returning only counts).
4. Merge language-by-language to build disjoint train.parquet (~1.2M rows), val.parquet (10k rows),
   docs.parquet (unique guardd-formatted symbols with deterministic 50% docstring dropout),
   and DATA.md.
"""

from __future__ import annotations

import argparse
import concurrent.futures
import datetime as dt
import gc
import gzip
import hashlib
import json
import multiprocessing as mp
import os
import re
import struct
import sys
import textwrap
import time
from collections import Counter, defaultdict
from dataclasses import dataclass
from pathlib import Path
from typing import Any

import numpy as np
import pyarrow as pa
import pyarrow.parquet as pq
import xxhash

sys.path.insert(0, str(Path(__file__).resolve().parent.parent))
import common  # noqa: E402

EMBED_DIR = common.EMBED_DIR
DATA_DIR = EMBED_DIR / "data"
G1_PATH = EMBED_DIR / "results/g1.json"
FOCUSBENCH_DEV_DIR = EMBED_DIR / "bench/focusbench-dev"
FOCUSBENCH_TEST_DIR = Path.home() / ".local/share/webtile-focusbench/focusbench-test"
FOCUSBENCH_TEST_SHA = EMBED_DIR / "bench/focusbench-test.sha256"

BODY_LINES = 40
MIN_QUERY_CHARS = 8
MIN_CODE_CHARS = 24
MAX_CAND_NEGS = 12
MIN_INPOOL_NEGS_FALLBACK = 4

SHARD_SPECS: list[tuple[str, str, int, str]] = [
    ("go", "nomic-ai/cornstack-go-v1", 8, "module.go"),
    ("javascript", "nomic-ai/cornstack-javascript-v1", 6, "module.js"),
    ("python", "nomic-ai/cornstack-python-v1", 6, "module.py"),
    ("java", "nomic-ai/cornstack-java-v1", 3, "Module.java"),
    ("php", "nomic-ai/cornstack-php-v1", 1, "module.php"),
    ("ruby", "nomic-ai/cornstack-ruby-v1", 1, "module.rb"),
]
LANG_DEFAULT_PATH = {lang: path for lang, _, _, path in SHARD_SPECS}

MINHASH_PERM = 128
MINHASH_BANDS = 18
MINHASH_ROWS = 7
MINHASH_THRESHOLD = 0.80
MERSENNE_PRIME = (1 << 61) - 1
MAX_HASH32 = (1 << 32) - 1

_RNG = np.random.default_rng(20261209)
_MH_A31 = (_RNG.integers(1, MERSENNE_PRIME, size=(MINHASH_PERM,), dtype=np.uint64) & np.uint64(0x7FFFFFFF))[None, :]
_MH_B31 = (_RNG.integers(0, MERSENNE_PRIME, size=(MINHASH_PERM,), dtype=np.uint64) & np.uint64(0x7FFFFFFF))[None, :]

WS_RE = re.compile(r"\s+")
TOKEN_RE = re.compile(r"[a-z0-9_]+")
U64_PAIR = struct.Struct("<QQ")


def normalize_text(text: str) -> str:
    return WS_RE.sub(" ", text).strip().lower()


def sha256_16(norm: str) -> bytes:
    return hashlib.sha256(norm.encode("utf-8", errors="ignore")).digest()[:16]


def minhash_sig(norm: str) -> np.ndarray | None:
    """Compute a 128-perm uint32 MinHash signature over 5-gram token shingles."""
    tokens = TOKEN_RE.findall(norm)
    if len(tokens) >= 5:
        shingles = {
            xxhash.xxh64_intdigest(" ".join(tokens[i : i + 5]).encode("utf-8")) & 0xFFFFFFFF
            for i in range(len(tokens) - 4)
        }
    elif len(norm) >= 20:
        shingles = {
            xxhash.xxh64_intdigest(norm[i : i + 5].encode("utf-8")) & 0xFFFFFFFF
            for i in range(len(norm) - 4)
        }
    else:
        return None
    if not shingles:
        return None
    vals = np.fromiter(shingles, dtype=np.uint64, count=len(shingles))[:, None]
    hashes = ((vals * _MH_A31 + _MH_B31) % np.uint64(4294967311)) & np.uint64(MAX_HASH32)
    return hashes.min(axis=0).astype(np.uint32)


def band_keys_u64(sig: np.ndarray) -> np.ndarray:
    out = np.empty(MINHASH_BANDS, dtype=np.uint64)
    raw = sig.tobytes()
    stride = MINHASH_ROWS * 4
    for b in range(MINHASH_BANDS):
        out[b] = xxhash.xxh64_intdigest(raw[b * stride : (b + 1) * stride], seed=b + 1)
    return out


class DecontamIndex:
    """Compact read-only NumPy exact SHA-256 + MinHash LSH index (~2.2 GB, fork-CoW safe)."""

    def __init__(self) -> None:
        self._exact_dict: dict[bytes, int] = {}
        self._sigs: list[np.ndarray] = []
        self._sig_sources: list[int] = []

        # Finalized contiguous read-only NumPy arrays:
        self.exact_hi: np.ndarray | None = None
        self.exact_lo: np.ndarray | None = None
        self.exact_src: np.ndarray | None = None
        self.sig_mat: np.ndarray | None = None
        self.sig_src: np.ndarray | None = None
        self.band_keys: list[np.ndarray] = []
        self.band_vals: list[np.ndarray] = []
        self.n_exact: int = 0
        self.n_sigs: int = 0

    def add_batch(self, items: list[tuple[bytes, np.ndarray | None]], source_id: int) -> int:
        added = 0
        ed = self._exact_dict
        for digest, sig in items:
            if digest not in ed:
                ed[digest] = source_id
                if sig is not None:
                    self._sigs.append(sig)
                    self._sig_sources.append(source_id)
                added += 1
        return added

    def finalize(self) -> None:
        # 1. Pack exact 128-bit hashes into sorted (hi, lo, src) NumPy arrays (~50 MB for 3M items).
        n_ex = len(self._exact_dict)
        self.n_exact = n_ex
        hi = np.empty(n_ex, dtype=np.uint64)
        lo = np.empty(n_ex, dtype=np.uint64)
        src = np.empty(n_ex, dtype=np.int8)
        for i, (d, s) in enumerate(self._exact_dict.items()):
            h0, h1 = U64_PAIR.unpack(d)
            hi[i] = h0
            lo[i] = h1
            src[i] = s
        self._exact_dict.clear()
        order = np.argsort(hi, kind="mergesort")
        self.exact_hi = np.ascontiguousarray(hi[order])
        self.exact_lo = np.ascontiguousarray(lo[order])
        self.exact_src = np.ascontiguousarray(src[order])
        del hi, lo, src, order

        # 2. Pack MinHash signatures & 18 sorted NumPy band lookup tables (~2.1 GB for 3M items).
        n_sig = len(self._sigs)
        self.n_sigs = n_sig
        if n_sig > 0:
            self.sig_mat = np.ascontiguousarray(np.stack(self._sigs, axis=0))
            self.sig_src = np.ascontiguousarray(np.asarray(self._sig_sources, dtype=np.int8))
        else:
            self.sig_mat = np.zeros((0, MINHASH_PERM), dtype=np.uint32)
            self.sig_src = np.zeros((0,), dtype=np.int8)
        self._sigs.clear()
        self._sig_sources.clear()

        self.band_keys = []
        self.band_vals = []
        if n_sig > 0:
            all_bkeys = np.empty((MINHASH_BANDS, n_sig), dtype=np.uint64)
            for i in range(n_sig):
                all_bkeys[:, i] = band_keys_u64(self.sig_mat[i])
            for b in range(MINHASH_BANDS):
                kb = all_bkeys[b]
                ord_b = np.argsort(kb, kind="mergesort")
                self.band_keys.append(np.ascontiguousarray(kb[ord_b]))
                self.band_vals.append(np.ascontiguousarray(ord_b.astype(np.int32)))
            del all_bkeys
        else:
            for _ in range(MINHASH_BANDS):
                self.band_keys.append(np.zeros((0,), dtype=np.uint64))
                self.band_vals.append(np.zeros((0,), dtype=np.int32))
        gc.collect()

    def _lookup_exact(self, digest: bytes) -> int | None:
        assert self.exact_hi is not None and self.exact_lo is not None and self.exact_src is not None
        h0, h1 = U64_PAIR.unpack(digest)
        pos = int(np.searchsorted(self.exact_hi, np.uint64(h0), side="left"))
        n = self.n_exact
        while pos < n and int(self.exact_hi[pos]) == h0:
            if int(self.exact_lo[pos]) == h1:
                return int(self.exact_src[pos])
            pos += 1
        return None

    def check(self, text: str, ignore_source: int | None = None) -> tuple[int, str] | None:
        """Return (source, "exact" | "minhash") of the first hit, or None. ignore_source skips one source entirely
        (the dev-large holdout check ignores source 4, its own corpus), in both the exact and the MinHash lookup."""
        norm = normalize_text(text)
        if not norm:
            return None
        digest = sha256_16(norm)
        src = self._lookup_exact(digest)
        if src is not None and src != ignore_source:
            return (src, "exact")
        if self.n_sigs == 0 or self.sig_mat is None or self.sig_src is None:
            return None
        sig = minhash_sig(norm)
        if sig is None:
            return None
        bkeys = band_keys_u64(sig)
        cands: set[int] = set()
        for b in range(MINHASH_BANDS):
            kb = self.band_keys[b]
            k = bkeys[b]
            lo = int(np.searchsorted(kb, k, side="left"))
            if lo < self.n_sigs and kb[lo] == k:
                hi = int(np.searchsorted(kb, k, side="right"))
                # Cap extreme bucket collisions only if pathological (>256 identical band hashes)
                hi = min(hi, lo + 256)
                cands.update(self.band_vals[b][lo:hi].tolist())
        if not cands:
            return None
        cand_idx = np.fromiter(cands, dtype=np.int32, count=len(cands))
        if ignore_source is not None:
            cand_idx = cand_idx[self.sig_src[cand_idx] != ignore_source]
            if cand_idx.size == 0:
                return None
        matches = (self.sig_mat[cand_idx] == sig[None, :]).mean(axis=1)
        best_pos = int(np.argmax(matches))
        if float(matches[best_pos]) >= MINHASH_THRESHOLD:
            return (int(self.sig_src[cand_idx[best_pos]]), "minhash")
        return None


def _hash_texts_worker(texts: list[str]) -> list[tuple[bytes, np.ndarray | None]]:
    out: list[tuple[bytes, np.ndarray | None]] = []
    seen: set[bytes] = set()
    for t in texts:
        norm = normalize_text(t)
        if not norm:
            continue
        d = sha256_16(norm)
        if d in seen:
            continue
        seen.add(d)
        out.append((d, minhash_sig(norm)))
    return out


def verify_focusbench_test_sha() -> None:
    if not FOCUSBENCH_TEST_SHA.exists():
        raise RuntimeError(f"missing {FOCUSBENCH_TEST_SHA}")
    for line in FOCUSBENCH_TEST_SHA.read_text(encoding="utf-8").splitlines():
        line = line.strip()
        if not line:
            continue
        expected, path_str = line.split(None, 1)
        p = Path(path_str.strip())
        if not p.exists():
            raise RuntimeError(f"FocusBench test file missing: {p}")
        got = hashlib.sha256(p.read_bytes()).hexdigest()
        if got != expected:
            raise RuntimeError(f"FocusBench test SHA mismatch on {p.name}")


def _extract_focusbench_variants(text: str) -> list[str]:
    variants = [text]
    lines = text.splitlines()
    if len(lines) >= 3:
        variants.append("\n".join(lines[1:]))
    if len(lines) >= 4:
        variants.append("\n".join(lines[3:]))
    return variants


def build_decontam_index(
    n_workers: int,
    devlarge_corpus: list[dict[str, Any]] | None = None,
    devlarge_queries: list[dict[str, Any]] | None = None,
) -> tuple[DecontamIndex, dict[str, float]]:
    """Index the 12 MTEB(Code, v1) datasets (source 1), FocusBench dev (2), FocusBench test hashes (3) and,
    when given, the run-2 dev-large corpus and queries (4). Dev-large is the selection split of run 2, so training
    data must not overlap it. Corpus texts get the same variants as FocusBench dev."""
    t0 = time.monotonic()
    verify_focusbench_test_sha()
    g1 = json.loads(G1_PATH.read_text(encoding="utf-8"))
    datasets_local = g1.get("datasets_local") or []
    if len(datasets_local) != 12:
        raise RuntimeError(f"expected 12 local MTEB datasets in {G1_PATH}, got {len(datasets_local)}")

    idx = DecontamIndex()
    stats: dict[str, float] = {}

    # 1. FocusBench test (HASH-ONLY: stream, hash, discard raw text immediately; never log).
    test_items: list[tuple[bytes, np.ndarray | None]] = []
    test_raw_count = 0
    for fname in ("corpus.jsonl", "queries.jsonl"):
        p = FOCUSBENCH_TEST_DIR / fname
        buf: list[str] = []
        with p.open(encoding="utf-8") as fh:
            for line in fh:
                row = json.loads(line)
                test_raw_count += 1
                txt = row.get("text") or ""
                if fname == "corpus.jsonl":
                    buf.extend(_extract_focusbench_variants(txt))
                else:
                    buf.append(txt)
                if len(buf) >= 2000:
                    test_items.extend(_hash_texts_worker(buf))
                    buf.clear()
        if buf:
            test_items.extend(_hash_texts_worker(buf))
            buf.clear()
    stats["focusbench_test_raw_rows"] = test_raw_count
    stats["focusbench_test_unique_hashed"] = idx.add_batch(test_items, source_id=3)
    test_items.clear()

    # 2. FocusBench dev
    dev_buf: list[str] = []
    dev_raw_count = 0
    for fname in ("corpus.jsonl", "queries.jsonl"):
        p = FOCUSBENCH_DEV_DIR / fname
        with p.open(encoding="utf-8") as fh:
            for line in fh:
                row = json.loads(line)
                dev_raw_count += 1
                txt = row.get("text") or ""
                if fname == "corpus.jsonl":
                    dev_buf.extend(_extract_focusbench_variants(txt))
                else:
                    dev_buf.append(txt)
    dev_items = _hash_texts_worker(dev_buf)
    stats["focusbench_dev_raw_rows"] = dev_raw_count
    stats["focusbench_dev_unique_hashed"] = idx.add_batch(dev_items, source_id=2)
    dev_buf.clear()
    dev_items.clear()

    # 3. All 12 MTEB(Code, v1) datasets (corpus + queries + train splits).
    mteb_chunks: list[list[str]] = []
    mteb_raw_rows = 0
    cur_chunk: list[str] = []
    for ds in datasets_local:
        snap = Path(ds["local_path"])
        if not snap.is_dir():
            raise RuntimeError(f"missing MTEB local snapshot: {snap}")
        for pf in sorted(snap.rglob("*.parquet")):
            schema_names = pq.read_schema(pf).names
            cols = [c for c in ("text", "title", "context") if c in schema_names]
            if not cols:
                continue
            table = pq.read_table(pf, columns=cols)
            mteb_raw_rows += table.num_rows
            for col in cols:
                for val in table[col].to_pylist():
                    if isinstance(val, str) and len(val) >= 8:
                        cur_chunk.append(val)
                        if len(cur_chunk) >= 8000:
                            mteb_chunks.append(cur_chunk)
                            cur_chunk = []
    if cur_chunk:
        mteb_chunks.append(cur_chunk)

    mteb_unique = 0
    with mp.Pool(processes=min(n_workers, max(1, len(mteb_chunks)))) as pool:
        for batch_items in pool.imap_unordered(_hash_texts_worker, mteb_chunks, chunksize=2):
            mteb_unique += idx.add_batch(batch_items, source_id=1)
    mteb_chunks.clear()

    # 4. Run-2 dev-large corpus and queries (the selection split; same variants as FocusBench dev).
    devlarge_texts: list[str] = []
    for row in devlarge_corpus or []:
        devlarge_texts.extend(_extract_focusbench_variants(row.get("text") or ""))
    devlarge_texts.extend(row.get("text") or "" for row in devlarge_queries or [])
    devlarge_chunks = [devlarge_texts[i : i + 8000] for i in range(0, len(devlarge_texts), 8000)]
    devlarge_unique = 0
    with mp.Pool(processes=min(n_workers, max(1, len(devlarge_chunks)))) as pool:
        for batch_items in pool.imap_unordered(_hash_texts_worker, devlarge_chunks, chunksize=2):
            devlarge_unique += idx.add_batch(batch_items, source_id=4)
    stats["devlarge_raw_texts"] = len(devlarge_texts)
    stats["devlarge_unique_hashed"] = devlarge_unique
    devlarge_texts.clear()

    idx.finalize()
    stats["mteb_raw_rows"] = mteb_raw_rows
    stats["mteb_unique_hashed"] = mteb_unique
    stats["total_exact_hashes"] = idx.n_exact
    stats["total_minhash_sigs"] = idx.n_sigs
    stats["decontam_index_build_s"] = round(time.monotonic() - t0, 1)
    print(
        f"[decontam] built NumPy index in {stats['decontam_index_build_s']}s: "
        f"exact={idx.n_exact:,}, minhash={idx.n_sigs:,} "
        f"(mteb_rows={mteb_raw_rows:,}, fb_dev={dev_raw_count:,}, fb_test={test_raw_count:,})",
        flush=True,
    )
    return idx, stats


# --------------------------------------------------------------------------- tree-sitter formatter

_TS_PARSERS: dict[str, Any] = {}


def _get_parser(lang: str) -> Any:
    if lang not in _TS_PARSERS:
        import tree_sitter
        from tree_sitter_language_pack import get_language

        _TS_PARSERS[lang] = tree_sitter.Parser(get_language(lang))
    return _TS_PARSERS[lang]


def _text_of(src: bytes, node: Any) -> str:
    return src[node.start_byte : node.end_byte].decode("utf-8", errors="replace")


def _collapse(text: str, limit: int = 400) -> str:
    return WS_RE.sub(" ", text).strip()[:limit]


def _first_lines(text: str, n: int = BODY_LINES) -> str:
    return "\n".join(text.splitlines()[:n])


def _preceding_comments(node: Any, src: bytes, accept) -> str:
    lines: list[str] = []
    cur = node.prev_sibling
    expect_row = node.start_point[0]
    while cur is not None:
        if cur.type in ("attribute_item", "decorator", "modifiers") and cur.end_point[0] >= expect_row - 1:
            expect_row = cur.start_point[0]
            cur = cur.prev_sibling
            continue
        if "comment" not in cur.type or cur.end_point[0] < expect_row - 1:
            break
        t = _text_of(src, cur)
        if not accept(t):
            break
        lines.insert(0, t)
        expect_row = cur.start_point[0]
        cur = cur.prev_sibling
    return "\n".join(lines).strip()


def _split_sig_body(src: bytes, node: Any, body_node: Any) -> tuple[str, str]:
    if body_node is None:
        lines = _text_of(src, node).strip().splitlines()
        return _collapse(lines[0] if lines else ""), "\n".join(lines[1:])
    sig = src[node.start_byte : body_node.start_byte].decode("utf-8", errors="replace")
    return _collapse(sig.rstrip().rstrip(":{").rstrip()), _text_of(src, body_node)


def _py_docstring(src: bytes, body: Any) -> tuple[str, int]:
    if body is None or not body.named_children:
        return "", 0
    first = body.named_children[0]
    is_doc = first.type == "docstring" or (
        first.type == "expression_statement"
        and first.named_children
        and first.named_children[0].type == "string"
    )
    if is_doc:
        rows = first.end_point[0] - body.start_point[0] + 1
        return _text_of(src, first).strip(), rows
    return "", 0


@dataclass
class ParsedSymbol:
    kind: str
    name: str
    signature: str
    doc: str
    body: str
    parsed_ok: bool


def _extract_go(code: str) -> ParsedSymbol | None:
    wrapped = code if code.lstrip().startswith("package ") else "package p\n" + code
    src = wrapped.encode("utf-8", errors="replace")
    root = _get_parser("go").parse(src).root_node
    for child in root.named_children:
        if child.type == "function_declaration":
            nn = child.child_by_field_name("name")
            if nn is None:
                continue
            doc = _preceding_comments(child, src, lambda t: t.startswith(("//", "/*")))
            sig, body = _split_sig_body(src, child, child.child_by_field_name("body"))
            return ParsedSymbol("function", _text_of(src, nn), sig, doc, _first_lines(body), True)
        if child.type == "method_declaration":
            nn = child.child_by_field_name("name")
            rn = child.child_by_field_name("receiver")
            if nn is None:
                continue
            name = _text_of(src, nn)
            if rn is not None:
                rt = _text_of(src, rn).strip("()")
                rt = (rt.split()[-1] if rt.split() else rt).lstrip("*")
                rt = re.sub(r"\[.*\]$", "", rt)
                if rt:
                    name = f"{rt}.{name}"
            doc = _preceding_comments(child, src, lambda t: t.startswith(("//", "/*")))
            sig, body = _split_sig_body(src, child, child.child_by_field_name("body"))
            return ParsedSymbol("method", name, sig, doc, _first_lines(body), True)
        if child.type == "type_declaration":
            for spec in child.named_children:
                if spec.type in ("type_spec", "type_alias"):
                    nn = spec.child_by_field_name("name")
                    if nn is None:
                        continue
                    doc = _preceding_comments(child, src, lambda t: t.startswith(("//", "/*")))
                    sig, body = _split_sig_body(src, spec, None)
                    return ParsedSymbol("type", _text_of(src, nn), sig, doc, _first_lines(body), True)
    return None


def _extract_python(code: str) -> ParsedSymbol | None:
    clean = textwrap.dedent(code)
    src = clean.encode("utf-8", errors="replace")
    root = _get_parser("python").parse(src).root_node
    for child in root.named_children:
        node = child
        if child.type == "decorated_definition":
            node = child.child_by_field_name("definition")
            if node is None:
                continue
        if node.type in ("function_definition", "class_definition"):
            nn = node.child_by_field_name("name")
            if nn is None:
                continue
            body = node.child_by_field_name("body")
            doc, skip = _py_docstring(src, body)
            sig, body_txt = _split_sig_body(src, node, body)
            if skip and body is not None:
                body_txt = "\n".join(_text_of(src, body).splitlines()[skip:])
            kind = "class" if node.type == "class_definition" else "function"
            if kind == "function" and ("(self" in sig or "(cls" in sig):
                kind = "method"
            return ParsedSymbol(kind, _text_of(src, nn), sig, doc, _first_lines(body_txt), True)
    return None


def _extract_js(code: str) -> ParsedSymbol | None:
    parser = _get_parser("javascript")
    for candidate, wrapped in ((code, False), (f"class _C {{\n{code}\n}}", True)):
        src = candidate.encode("utf-8", errors="replace")
        root = parser.parse(src).root_node
        container = root
        if wrapped:
            cls = next((c for c in root.named_children if c.type == "class_declaration"), None)
            if cls is None or cls.child_by_field_name("body") is None:
                continue
            container = cls.child_by_field_name("body")
        for child in container.named_children:
            span = child
            node = child
            if child.type == "export_statement":
                node = child.child_by_field_name("declaration") or child
            t = node.type
            doc = _preceding_comments(span, src, lambda s: s.startswith(("/**", "/*", "//")))
            if t in ("function_declaration", "generator_function_declaration", "method_definition"):
                nn = node.child_by_field_name("name")
                if nn is None:
                    continue
                sig, body = _split_sig_body(src, node, node.child_by_field_name("body"))
                kind = "method" if t == "method_definition" else "function"
                return ParsedSymbol(kind, _text_of(src, nn), sig, doc, _first_lines(body), True)
            if t == "class_declaration":
                nn = node.child_by_field_name("name")
                if nn is None:
                    continue
                sig, body = _split_sig_body(src, node, node.child_by_field_name("body"))
                return ParsedSymbol("class", _text_of(src, nn), sig, doc, _first_lines(body), True)
            if t in ("lexical_declaration", "variable_declaration"):
                for d in node.named_children:
                    if d.type == "variable_declarator":
                        nn = d.child_by_field_name("name")
                        val = d.child_by_field_name("value")
                        if nn is not None and val is not None and val.type in (
                            "arrow_function",
                            "function_expression",
                            "generator_function",
                        ):
                            sig, body = _split_sig_body(src, d, val.child_by_field_name("body"))
                            return ParsedSymbol("function", _text_of(src, nn), sig, doc, _first_lines(body), True)
    return None


def _extract_java(code: str) -> ParsedSymbol | None:
    parser = _get_parser("java")
    for candidate, wrapped in ((f"class _C {{\n{code}\n}}", True), (code, False)):
        src = candidate.encode("utf-8", errors="replace")
        root = parser.parse(src).root_node
        container = root
        if wrapped:
            cls = next((c for c in root.named_children if c.type == "class_declaration"), None)
            if cls is None or cls.child_by_field_name("body") is None:
                continue
            container = cls.child_by_field_name("body")
        for child in container.named_children:
            if child.type in ("method_declaration", "constructor_declaration"):
                nn = child.child_by_field_name("name")
                if nn is None:
                    continue
                doc = _preceding_comments(child, src, lambda s: s.startswith(("/**", "/*", "//")))
                sig, body = _split_sig_body(src, child, child.child_by_field_name("body"))
                return ParsedSymbol("method", _text_of(src, nn), sig, doc, _first_lines(body), True)
            if not wrapped and child.type in ("class_declaration", "interface_declaration", "enum_declaration"):
                nn = child.child_by_field_name("name")
                if nn is None:
                    continue
                doc = _preceding_comments(child, src, lambda s: s.startswith(("/**", "/*", "//")))
                sig, body = _split_sig_body(src, child, child.child_by_field_name("body"))
                kind = child.type.split("_")[0]
                return ParsedSymbol(kind, _text_of(src, nn), sig, doc, _first_lines(body), True)
    return None


def _extract_php(code: str) -> ParsedSymbol | None:
    parser = _get_parser("php")
    stripped = code.lstrip()
    base = code if stripped.startswith("<?") else "<?php\n" + code
    candidates = [(base, False), (f"<?php\nclass _C {{\n{stripped.removeprefix('<?php')}\n}}", True)]
    for candidate, wrapped in candidates:
        src = candidate.encode("utf-8", errors="replace")
        root = parser.parse(src).root_node
        container = root
        if wrapped:
            cls = next((c for c in root.named_children if c.type == "class_declaration"), None)
            if cls is None or cls.child_by_field_name("body") is None:
                continue
            container = cls.child_by_field_name("body")
        for child in container.named_children:
            if child.type in ("function_definition", "method_declaration", "class_declaration"):
                nn = child.child_by_field_name("name")
                if nn is None:
                    continue
                doc = _preceding_comments(child, src, lambda s: s.startswith(("/**", "/*", "//", "#")))
                sig, body = _split_sig_body(src, child, child.child_by_field_name("body"))
                kind = {"function_definition": "function", "method_declaration": "method", "class_declaration": "class"}[child.type]
                return ParsedSymbol(kind, _text_of(src, nn), sig, doc, _first_lines(body), True)
    return None


def _extract_ruby(code: str) -> ParsedSymbol | None:
    src = code.encode("utf-8", errors="replace")
    root = _get_parser("ruby").parse(src).root_node
    for child in root.named_children:
        if child.type in ("method", "singleton_method", "class", "module"):
            nn = child.child_by_field_name("name")
            if nn is None:
                continue
            doc = _preceding_comments(child, src, lambda s: s.startswith("#"))
            body_node = child.child_by_field_name("body")
            sig, body = _split_sig_body(src, child, body_node)
            kind = "method" if child.type == "singleton_method" else ("function" if child.type == "method" else child.type)
            return ParsedSymbol(kind, _text_of(src, nn), sig, doc, _first_lines(body), True)
    return None


_EXTRACTORS = {
    "go": _extract_go,
    "javascript": _extract_js,
    "python": _extract_python,
    "java": _extract_java,
    "php": _extract_php,
    "ruby": _extract_ruby,
}

_FALLBACK_NAME_RE = re.compile(r"\b(?:def|func|function|class|interface|struct|type)\s+(?:\([^)]*\)\s*)?([A-Za-z_][A-Za-z0-9_]*)")


def format_guardd_symbol(lang: str, code: str, drop_doc: bool) -> tuple[str, bool, bool]:
    path = LANG_DEFAULT_PATH[lang]
    sym: ParsedSymbol | None = None
    try:
        sym = _EXTRACTORS[lang](code)
    except Exception:
        sym = None
    if sym is None:
        lines = code.strip().splitlines()
        sig = _collapse(lines[0] if lines else "")
        m = _FALLBACK_NAME_RE.search(sig)
        name = m.group(1) if m else "symbol"
        body = _first_lines("\n".join(lines[1:]))
        sym = ParsedSymbol("function", name, sig, "", body, False)

    had_raw_doc = bool(sym.doc)
    doc_out = "" if drop_doc else sym.doc
    formatted = f"{path} {sym.kind} {sym.name}\n{sym.signature}\n{doc_out}\n{sym.body}"
    return formatted, had_raw_doc, sym.parsed_ok


def deterministic_drop_doc(raw_code_digest: bytes) -> bool:
    return (raw_code_digest[0] & 1) == 1


# --------------------------------------------------------------------------- disk-streamed shard worker

_WORKER_DECONTAM: DecontamIndex | None = None


def _init_shard_worker(decontam: DecontamIndex) -> None:
    global _WORKER_DECONTAM
    _WORKER_DECONTAM = decontam


def _process_shard(task: tuple[str, str, int, int, str]) -> dict[str, Any]:
    """Read one shard, decontaminate & format up to `quota` rows, and spill to a temp parquet."""
    lang, path_str, quota, scan_limit, out_parquet_str = task
    decontam = _WORKER_DECONTAM
    assert decontam is not None
    counts: Counter[str] = Counter()

    q_hashes: list[bytes] = []
    queries: list[str] = []
    d_hashes: list[bytes] = []
    fmt_poses: list[str] = []
    had_docs: list[bool] = []
    drop_docs: list[bool] = []
    neg_hashes_col: list[list[bytes]] = []
    top_neg_hashes_col: list[list[bytes]] = []
    top_neg_codes_col: list[list[str]] = []

    seen_pos: set[bytes] = set()
    with gzip.open(path_str, "rt", encoding="utf-8", errors="replace") as fh:
        for line_idx, line in enumerate(fh):
            if scan_limit > 0 and line_idx >= scan_limit:
                break
            if len(queries) >= quota:
                break
            counts["raw_scanned"] += 1
            try:
                rec = json.loads(line)
            except json.JSONDecodeError:
                counts["drop_bad_json"] += 1
                continue
            query = (rec.get("query") or "").strip()
            doc = (rec.get("document") or "").strip()
            if len(query) < MIN_QUERY_CHARS or len(doc) < MIN_CODE_CHARS:
                counts["drop_too_short"] += 1
                continue

            q_hash = sha256_16(normalize_text(query))
            d_hash = sha256_16(normalize_text(doc))
            if d_hash in seen_pos:
                counts["drop_dup_pos_in_shard"] += 1
                continue

            hit_q = decontam.check(query)
            if hit_q is not None:
                counts[f"drop_decontam_q_src{hit_q[0]}_{hit_q[1]}"] += 1
                continue
            hit_d = decontam.check(doc)
            if hit_d is not None:
                counts[f"drop_decontam_d_src{hit_d[0]}_{hit_d[1]}"] += 1
                continue

            drop_doc = deterministic_drop_doc(d_hash)
            fmt_pos, had_raw_doc, parsed_ok = format_guardd_symbol(lang, doc, drop_doc)
            hit_fmt = decontam.check(fmt_pos)
            if hit_fmt is not None:
                counts[f"drop_decontam_fmt_src{hit_fmt[0]}_{hit_fmt[1]}"] += 1
                continue

            counts["parse_ok" if parsed_ok else "parse_fallback"] += 1
            if had_raw_doc:
                counts["pos_had_raw_doc"] += 1
            if drop_doc:
                counts["pos_doc_dropped"] += 1

            negs = rec.get("negatives") or []
            nhs: list[bytes] = []
            tnh: list[bytes] = []
            tnc: list[str] = []
            seen_nh: set[bytes] = {d_hash}
            for ncode in negs:
                if not isinstance(ncode, str) or len(ncode) < MIN_CODE_CHARS:
                    continue
                nh = sha256_16(normalize_text(ncode))
                if nh in seen_nh:
                    continue
                seen_nh.add(nh)
                nhs.append(nh)
                if len(tnh) < 3:
                    tnh.append(nh)
                    tnc.append(ncode)

            seen_pos.add(d_hash)
            q_hashes.append(q_hash)
            queries.append(query)
            d_hashes.append(d_hash)
            fmt_poses.append(fmt_pos)
            had_docs.append(had_raw_doc)
            drop_docs.append(drop_doc)
            neg_hashes_col.append(nhs)
            top_neg_hashes_col.append(tnh)
            top_neg_codes_col.append(tnc)
            counts["kept"] += 1

    tbl = pa.table(
        {
            "q_hash": pa.array(q_hashes, type=pa.binary(16)),
            "query": pa.array(queries, type=pa.string()),
            "d_hash": pa.array(d_hashes, type=pa.binary(16)),
            "fmt_pos": pa.array(fmt_poses, type=pa.string()),
            "had_raw_doc": pa.array(had_docs, type=pa.bool_()),
            "drop_doc": pa.array(drop_docs, type=pa.bool_()),
            "neg_hashes": pa.array(neg_hashes_col, type=pa.list_(pa.binary(16))),
            "top_neg_hashes": pa.array(top_neg_hashes_col, type=pa.list_(pa.binary(16))),
            "top_neg_codes": pa.array(top_neg_codes_col, type=pa.list_(pa.string())),
        }
    )
    pq.write_table(tbl, out_parquet_str, compression="zstd")
    return {"lang": lang, "shard": Path(path_str).name, "parquet": out_parquet_str, "counts": dict(counts)}


def _format_extra_negs_worker(items: list[tuple[str, bytes, str]]) -> list[tuple[str, bytes, str, bool, bool] | None]:
    decontam = _WORKER_DECONTAM
    assert decontam is not None
    out: list[tuple[str, bytes, str, bool, bool] | None] = []
    for lang, nh, ncode in items:
        if decontam.check(ncode) is not None:
            out.append(None)
            continue
        drop_doc = deterministic_drop_doc(nh)
        fmt, had_doc, parsed_ok = format_guardd_symbol(lang, ncode, drop_doc)
        if decontam.check(fmt) is not None:
            out.append(None)
            continue
        out.append((lang, nh, fmt, had_doc, parsed_ok))
    return out


# --------------------------------------------------------------------------- download & main


def download_shards(smoke: bool, max_workers: int = 4) -> list[tuple[str, str, str, str, Path, int]]:
    from huggingface_hub import hf_hub_download

    lock = common.load_lock()
    plan: list[tuple[str, str, str, str]] = []
    if smoke:
        repo = "nomic-ai/cornstack-ruby-v1"
        plan.append(("ruby", repo, lock["datasets"][repo]["sha"], "shard-00000.jsonl.gz"))
    else:
        for lang, repo, n_shards, _ in SHARD_SPECS:
            sha = lock["datasets"][repo]["sha"]
            for i in range(n_shards):
                plan.append((lang, repo, sha, f"shard-{i:05d}.jsonl.gz"))

    def _dl(item: tuple[str, str, str, str]) -> tuple[str, str, str, str, Path, int]:
        lang, repo, sha, fname = item
        t0 = time.monotonic()
        p = Path(hf_hub_download(repo, fname, revision=sha, repo_type="dataset"))
        sz = p.stat().st_size
        print(f"[download] {repo}/{fname} ({sz / 1e9:.3f} GB) ready in {time.monotonic() - t0:.1f}s", flush=True)
        return (lang, repo, sha, fname, p, sz)

    results: list[tuple[str, str, str, str, Path, int]] = []
    with concurrent.futures.ThreadPoolExecutor(max_workers=max_workers) as ex:
        for fut in [ex.submit(_dl, item) for item in plan]:
            results.append(fut.result())

    total_bytes = sum(r[5] for r in results)
    print(f"[download] {len(results)} shards ready, total {total_bytes / 1e9:.2f} GB decimal", flush=True)
    if not smoke and total_bytes > 30_000_000_000:
        raise RuntimeError(f"compressed shard total {total_bytes / 1e9:.2f} GB exceeds 30 GB cap")
    return results


def parse_args() -> argparse.Namespace:
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument("--smoke", action="store_true")
    ap.add_argument("--train-size", type=int, default=1_200_000)
    ap.add_argument("--val-size", type=int, default=10_000)
    ap.add_argument("--out-dir", type=Path, default=DATA_DIR)
    ap.add_argument("--workers", type=int, default=min(8, os.cpu_count() or 4))
    ap.add_argument("--download-workers", type=int, default=4)
    return ap.parse_args()


def main() -> None:
    common.harden_env()
    args = parse_args()
    t_start = time.monotonic()

    train_target = 2000 if args.smoke else args.train_size
    val_target = 200 if args.smoke else args.val_size
    total_target = train_target + val_target

    args.out_dir.mkdir(parents=True, exist_ok=True)
    tmp_shards_dir = Path(os.environ["TMPDIR"]) / f"build_data_shards_{'smoke' if args.smoke else 'full'}"
    tmp_shards_dir.mkdir(parents=True, exist_ok=True)

    downloaded = download_shards(smoke=args.smoke, max_workers=args.download_workers)
    decontam, decontam_stats = build_decontam_index(n_workers=args.workers)

    n_shards = len(downloaded)
    per_shard_quota = int((total_target / n_shards) * 1.20) + 50
    scan_limit = 6000 if args.smoke else 0

    tasks = [
        (lang, str(path), per_shard_quota, scan_limit, str(tmp_shards_dir / f"{lang}__{fname}.parquet"))
        for lang, _, _, fname, path, _ in downloaded
    ]
    print(f"[shards] processing {len(tasks)} shards (quota={per_shard_quota:,}/shard, workers={args.workers})...", flush=True)

    agg_counts: Counter[str] = Counter()
    shard_parquets_by_lang: dict[str, list[Path]] = defaultdict(list)

    gc.collect()
    gc.freeze()
    ctx = mp.get_context("fork")
    with ctx.Pool(processes=min(args.workers, len(tasks)), initializer=_init_shard_worker, initargs=(decontam,)) as pool:
        for res in pool.imap_unordered(_process_shard, tasks):
            for k, v in res["counts"].items():
                agg_counts[k] += v
            shard_parquets_by_lang[res["lang"]].append(Path(res["parquet"]))
            print(
                f"  done {res['lang']}/{res['shard']}: scanned={res['counts'].get('raw_scanned', 0):,} "
                f"kept={res['counts'].get('kept', 0):,}",
                flush=True,
            )

    # Merge ONE language at a time to keep RAM low.
    rng = np.random.default_rng(20261209)
    if args.smoke:
        lang_quotas = [("ruby", train_target, val_target)]
    else:
        lang_quotas = []
        tr_rem, va_rem = train_target, val_target
        for i, (lang, _, w, _) in enumerate(SHARD_SPECS):
            if i == len(SHARD_SPECS) - 1:
                lang_quotas.append((lang, tr_rem, va_rem))
            else:
                tq = int(round(train_target * w / 25))
                vq = int(round(val_target * w / 25))
                lang_quotas.append((lang, tq, vq))
                tr_rem -= tq
                va_rem -= vq

    docs_id_col: list[int] = []
    docs_lang_col: list[str] = []
    docs_text_col: list[str] = []
    docs_had_col: list[bool] = []
    docs_drop_col: list[bool] = []
    docs_pos_col: list[bool] = []

    train_lang_col: list[str] = []
    train_query_col: list[str] = []
    train_pos_id_col: list[int] = []
    train_pos_text_col: list[str] = []
    train_drop_col: list[bool] = []
    train_had_col: list[bool] = []
    train_cand_negs_col: list[list[int]] = []

    val_lang_col: list[str] = []
    val_query_col: list[str] = []
    val_pos_id_col: list[int] = []
    val_pos_text_col: list[str] = []
    val_drop_col: list[bool] = []
    val_had_col: list[bool] = []
    val_cand_negs_col: list[list[int]] = []

    # Pending extra negs per train row index (for rows with < 4 in-pool hits).
    extra_neg_needed: dict[bytes, tuple[str, str]] = {}
    train_row_extra_hashes: dict[int, list[bytes]] = {}

    seen_pos_global: set[bytes] = set()
    seen_q_global: set[bytes] = set()
    dup_cross_shard = 0

    for lang, tq, vq in lang_quotas:
        pfiles = sorted(shard_parquets_by_lang[lang])
        tables = [pq.read_table(pf) for pf in pfiles]
        lang_tbl = pa.concat_tables(tables) if len(tables) > 1 else tables[0]
        del tables

        n_lang = lang_tbl.num_rows
        qh_arr = lang_tbl["q_hash"].to_pylist()
        dh_arr = lang_tbl["d_hash"].to_pylist()
        order = rng.permutation(n_lang)

        chosen_idx: list[int] = []
        for idx_i in order:
            ii = int(idx_i)
            qh = qh_arr[ii]
            dh = dh_arr[ii]
            if dh in seen_pos_global or qh in seen_q_global:
                dup_cross_shard += 1
                continue
            seen_pos_global.add(dh)
            seen_q_global.add(qh)
            chosen_idx.append(ii)
            if len(chosen_idx) >= tq + vq:
                break

        n_val = min(vq, len(chosen_idx) // 10 if len(chosen_idx) < tq + vq else vq)
        val_idx = chosen_idx[:n_val]
        tr_idx = chosen_idx[n_val : n_val + tq]

        q_col = lang_tbl["query"].to_pylist()
        fp_col = lang_tbl["fmt_pos"].to_pylist()
        hd_col = lang_tbl["had_raw_doc"].to_pylist()
        dd_col = lang_tbl["drop_doc"].to_pylist()
        nh_col = lang_tbl["neg_hashes"].to_pylist()
        tnh_col = lang_tbl["top_neg_hashes"].to_pylist()
        tnc_col = lang_tbl["top_neg_codes"].to_pylist()

        # Language-scoped positive hash -> doc_id maps (CornStack negatives are same-language!).
        tr_pos_map: dict[bytes, int] = {}
        va_pos_map: dict[bytes, int] = {}

        for ii in tr_idx:
            did = len(docs_id_col)
            tr_pos_map[dh_arr[ii]] = did
            docs_id_col.append(did)
            docs_lang_col.append(lang)
            docs_text_col.append(fp_col[ii])
            docs_had_col.append(bool(hd_col[ii]))
            docs_drop_col.append(bool(dd_col[ii]))
            docs_pos_col.append(True)

        for ii in val_idx:
            did = len(docs_id_col)
            va_pos_map[dh_arr[ii]] = did
            docs_id_col.append(did)
            docs_lang_col.append(lang)
            docs_text_col.append(fp_col[ii])
            docs_had_col.append(bool(hd_col[ii]))
            docs_drop_col.append(bool(dd_col[ii]))
            docs_pos_col.append(True)

        for ii in tr_idx:
            pos_id = tr_pos_map[dh_arr[ii]]
            hits = [tr_pos_map[h] for h in (nh_col[ii] or []) if h in tr_pos_map and tr_pos_map[h] != pos_id][:MAX_CAND_NEGS]
            tr_row_idx = len(train_lang_col)
            if len(hits) < MIN_INPOOL_NEGS_FALLBACK:
                need = min(2, MIN_INPOOL_NEGS_FALLBACK - len(hits))
                want_h: list[bytes] = []
                for nh, ncode in zip(tnh_col[ii] or [], tnc_col[ii] or [], strict=True):
                    if nh in tr_pos_map or nh in va_pos_map:
                        continue
                    if nh not in extra_neg_needed:
                        extra_neg_needed[nh] = (lang, ncode)
                    want_h.append(nh)
                    if len(want_h) >= need:
                        break
                if want_h:
                    train_row_extra_hashes[tr_row_idx] = want_h

            train_lang_col.append(lang)
            train_query_col.append(q_col[ii])
            train_pos_id_col.append(pos_id)
            train_pos_text_col.append(fp_col[ii])
            train_had_col.append(bool(hd_col[ii]))
            train_drop_col.append(bool(dd_col[ii]))
            train_cand_negs_col.append(hits)

        for ii in val_idx:
            pos_id = va_pos_map[dh_arr[ii]]
            hits = []
            for h in (nh_col[ii] or []):
                nid = tr_pos_map.get(h)
                if nid is None:
                    nid = va_pos_map.get(h)
                if nid is not None and nid != pos_id:
                    hits.append(nid)
                    if len(hits) >= MAX_CAND_NEGS:
                        break
            val_lang_col.append(lang)
            val_query_col.append(q_col[ii])
            val_pos_id_col.append(pos_id)
            val_pos_text_col.append(fp_col[ii])
            val_had_col.append(bool(hd_col[ii]))
            val_drop_col.append(bool(dd_col[ii]))
            val_cand_negs_col.append(hits)

        print(f"[merge:{lang}] train={len(tr_idx):,}, val={len(val_idx):,}, extra_negs_so_far={len(extra_neg_needed):,}", flush=True)
        del lang_tbl, qh_arr, dh_arr, q_col, fp_col, hd_col, dd_col, nh_col, tnh_col, tnc_col
        gc.collect()

    agg_counts["drop_dup_cross_shard"] = dup_cross_shard

    # Format & decontaminate extra non-positive CornStack negatives (rare <2% rows).
    extra_hash_to_id: dict[bytes, int] = {}
    extra_dropped_decontam = 0
    if extra_neg_needed:
        print(f"[extra_negs] formatting & decontaminating {len(extra_neg_needed):,} extra negatives...", flush=True)
        extra_items = [(lang, nh, ncode) for nh, (lang, ncode) in extra_neg_needed.items()]
        extra_neg_needed.clear()
        chunk_sz = max(500, len(extra_items) // max(1, args.workers * 2))
        chunks = [extra_items[i : i + chunk_sz] for i in range(0, len(extra_items), chunk_sz)]
        with ctx.Pool(processes=min(args.workers, len(chunks)), initializer=_init_shard_worker, initargs=(decontam,)) as pool:
            for out_batch in pool.imap_unordered(_format_extra_negs_worker, chunks):
                for entry in out_batch:
                    if entry is None:
                        extra_dropped_decontam += 1
                        continue
                    lang, nh, fmt, had_doc, parsed_ok = entry
                    did = len(docs_id_col)
                    extra_hash_to_id[nh] = did
                    docs_id_col.append(did)
                    docs_lang_col.append(lang)
                    docs_text_col.append(fmt)
                    docs_had_col.append(had_doc)
                    docs_drop_col.append(deterministic_drop_doc(nh))
                    docs_pos_col.append(False)
                    agg_counts["extra_neg_parse_ok" if parsed_ok else "extra_neg_parse_fallback"] += 1

    for tr_row_idx, want_h in train_row_extra_hashes.items():
        hits = train_cand_negs_col[tr_row_idx]
        seen_ids = set(hits)
        for nh in want_h:
            eid = extra_hash_to_id.get(nh)
            if eid is not None and eid not in seen_ids:
                hits.append(eid)
                seen_ids.add(eid)
    train_row_extra_hashes.clear()

    # Deterministic global shuffle of train split across languages.
    n_train = len(train_lang_col)
    perm = rng.permutation(n_train)
    train_lang_col = [train_lang_col[int(i)] for i in perm]
    train_query_col = [train_query_col[int(i)] for i in perm]
    train_pos_id_col = [train_pos_id_col[int(i)] for i in perm]
    train_pos_text_col = [train_pos_text_col[int(i)] for i in perm]
    train_had_col = [train_had_col[int(i)] for i in perm]
    train_drop_col = [train_drop_col[int(i)] for i in perm]
    train_cand_negs_col = [train_cand_negs_col[int(i)] for i in perm]

    # Write docs.parquet
    docs_tbl = pa.table(
        {
            "doc_id": pa.array(docs_id_col, type=pa.int32()),
            "lang": pa.array(docs_lang_col, type=pa.string()),
            "text": pa.array(docs_text_col, type=pa.string()),
            "had_raw_doc": pa.array(docs_had_col, type=pa.bool_()),
            "doc_dropped": pa.array(docs_drop_col, type=pa.bool_()),
            "is_positive": pa.array(docs_pos_col, type=pa.bool_()),
        }
    )
    pq.write_table(docs_tbl, args.out_dir / "docs.parquet", compression="zstd")
    n_docs_total = len(docs_id_col)

    def _write_split(
        path: Path,
        langs: list[str],
        qs: list[str],
        pids: list[int],
        ptxts: list[str],
        hads: list[bool],
        drops: list[bool],
        negs: list[list[int]],
    ) -> dict[str, Any]:
        tbl = pa.table(
            {
                "row_id": pa.array(range(len(langs)), type=pa.int32()),
                "lang": pa.array(langs, type=pa.string()),
                "query": pa.array(qs, type=pa.string()),
                "pos_doc_id": pa.array(pids, type=pa.int32()),
                "pos_text": pa.array(ptxts, type=pa.string()),
                "cand_neg_ids": pa.array(negs, type=pa.list_(pa.int32())),
                "doc_dropped": pa.array(drops, type=pa.bool_()),
            }
        )
        pq.write_table(tbl, path, compression="zstd")
        nlens = [len(x) for x in negs]
        return {
            "rows": len(langs),
            "lang_counts": dict(sorted(Counter(langs).items())),
            "pos_had_raw_doc": sum(1 for x in hads if x),
            "pos_doc_dropped": sum(1 for x in drops if x),
            "mean_cand_negs": round(sum(nlens) / max(1, len(nlens)), 2),
            "pct_ge4_cand_negs": round(100.0 * sum(1 for x in nlens if x >= 4) / max(1, len(nlens)), 2),
            "bytes": path.stat().st_size,
        }

    train_stats = _write_split(
        args.out_dir / "train.parquet",
        train_lang_col, train_query_col, train_pos_id_col, train_pos_text_col,
        train_had_col, train_drop_col, train_cand_negs_col,
    )
    val_stats = _write_split(
        args.out_dir / "val.parquet",
        val_lang_col, val_query_col, val_pos_id_col, val_pos_text_col,
        val_had_col, val_drop_col, val_cand_negs_col,
    )

    elapsed_s = round(time.monotonic() - t_start, 1)
    meta = {
        "built_at": dt.datetime.now(dt.UTC).isoformat(timespec="seconds"),
        "smoke": args.smoke,
        "elapsed_s": elapsed_s,
        "shards": [
            {"lang": lang, "repo": repo, "sha": sha, "file": fname, "bytes": sz}
            for lang, repo, sha, fname, _, sz in downloaded
        ],
        "total_compressed_bytes": sum(r[5] for r in downloaded),
        "decontam_index": decontam_stats,
        "scan_counts": dict(sorted(agg_counts.items())),
        "extra_negs_added": len(extra_hash_to_id),
        "extra_negs_dropped_decontam": extra_dropped_decontam,
        "docs_total": n_docs_total,
        "docs_parquet_bytes": (args.out_dir / "docs.parquet").stat().st_size,
        "train": train_stats,
        "val": val_stats,
    }
    (args.out_dir / "data_meta.json").write_text(json.dumps(meta, indent=2, sort_keys=True) + "\n", encoding="utf-8")

    # Write DATA.md
    sc = agg_counts
    mteb_ex = sc["drop_decontam_q_src1_exact"] + sc["drop_decontam_d_src1_exact"] + sc["drop_decontam_fmt_src1_exact"]
    mteb_mh = sc["drop_decontam_q_src1_minhash"] + sc["drop_decontam_d_src1_minhash"] + sc["drop_decontam_fmt_src1_minhash"]
    fbd_ex = sc["drop_decontam_q_src2_exact"] + sc["drop_decontam_d_src2_exact"] + sc["drop_decontam_fmt_src2_exact"]
    fbd_mh = sc["drop_decontam_q_src2_minhash"] + sc["drop_decontam_d_src2_minhash"] + sc["drop_decontam_fmt_src2_minhash"]
    fbt_ex = sc["drop_decontam_q_src3_exact"] + sc["drop_decontam_d_src3_exact"] + sc["drop_decontam_fmt_src3_exact"]
    fbt_mh = sc["drop_decontam_q_src3_minhash"] + sc["drop_decontam_d_src3_minhash"] + sc["drop_decontam_fmt_src3_minhash"]

    lines = [
        "# Training Data Card (`embed/data/`)",
        "",
        f"Built: `{meta['built_at']}` ({'SMOKE' if args.smoke else 'FULL'} build, wallclock {elapsed_s}s).",
        "",
        "## Source Shards (CornStack, Apache-2.0)",
        "",
        f"Total compressed size: **{meta['total_compressed_bytes'] / 1e9:.2f} GB** (decimal; cap 30.00 GB) across {len(downloaded)} pinned shards.",
        "",
        "| Language | Dataset | Pinned SHA | Shards | Compressed GB |",
        "| --- | --- | --- | ---: | ---: |",
    ]
    by_repo: dict[tuple[str, str, str], list[int]] = defaultdict(list)
    for lang, repo, sha, _fn, _p, sz in downloaded:
        by_repo[(lang, repo, sha)].append(sz)
    for (lang, repo, sha), sizes in sorted(by_repo.items()):
        lines.append(f"| {lang} | `{repo}` | `{sha}` | {len(sizes)} | {sum(sizes) / 1e9:.3f} |")

    lines += [
        "",
        "## Decontamination",
        "",
        f"Exact 128-bit SHA-256 on whitespace-normalized lowercase text + 128-perm MinHash LSH (18 bands x 7 rows, 5-gram token shingles, verified Jaccard >= {MINHASH_THRESHOLD}).",
        f"Indexed: **{decontam_stats['total_exact_hashes']:,}** unique exact hashes and **{decontam_stats['total_minhash_sigs']:,}** MinHash signatures from:",
        f"- All 12 MTEB(Code, v1) local snapshots (including `CodeEditSearchRetrieval` train split): {decontam_stats['mteb_raw_rows']:,} raw rows ({decontam_stats['mteb_unique_hashed']:,} unique text/title/context entries hashed).",
        f"- FocusBench dev: {decontam_stats['focusbench_dev_raw_rows']:,} raw rows ({decontam_stats['focusbench_dev_unique_hashed']:,} unique full+body entries hashed).",
        f"- FocusBench test (hash-only, SHA-256 verified against `bench/focusbench-test.sha256`, zero text printed or retained): {decontam_stats['focusbench_test_raw_rows']:,} raw rows ({decontam_stats['focusbench_test_unique_hashed']:,} unique full+body entries hashed).",
        "",
        "| Filter | Rows Dropped |",
        "| --- | ---: |",
        f"| Raw rows scanned | {sc['raw_scanned']:,} |",
        f"| Too short / bad JSON | {sc['drop_too_short'] + sc['drop_bad_json']:,} |",
        f"| Duplicate positive (within / across shards) | {sc['drop_dup_pos_in_shard'] + sc['drop_dup_cross_shard']:,} |",
        f"| Decontam MTEB(Code, v1) exact SHA-256 | {mteb_ex:,} |",
        f"| Decontam MTEB(Code, v1) MinHash >= 0.80 | {mteb_mh:,} |",
        f"| Decontam FocusBench dev exact SHA-256 | {fbd_ex:,} |",
        f"| Decontam FocusBench dev MinHash >= 0.80 | {fbd_mh:,} |",
        f"| Decontam FocusBench test exact SHA-256 (hash-only) | {fbt_ex:,} |",
        f"| Decontam FocusBench test MinHash >= 0.80 (hash-only) | {fbt_mh:,} |",
        f"| Extra candidate negatives dropped by decontam | {extra_dropped_decontam:,} |",
        "",
        "## Symbol Formatting & Docstring Dropout",
        "",
        "Every positive and candidate negative is parsed with `tree-sitter` into the exact `guardd` symbol format (`<path> <kind> <name>\\n<signature>\\n<doc>\\n<first 40 lines of body>`).",
        f"- Tree-sitter parsed cleanly: **{sc['parse_ok']:,}** / {sc['parse_ok'] + sc['parse_fallback']:,} ({100.0 * sc['parse_ok'] / max(1, sc['parse_ok'] + sc['parse_fallback']):.2f}%).",
        f"- Deterministic 50% docstring dropout applied to train rows: **{train_stats['pos_doc_dropped']:,}** / {train_stats['rows']:,} ({100.0 * train_stats['pos_doc_dropped'] / max(1, train_stats['rows']):.2f}%).",
        f"- Train positives that contained a raw doc comment before dropout: **{train_stats['pos_had_raw_doc']:,}** ({100.0 * train_stats['pos_had_raw_doc'] / max(1, train_stats['rows']):.2f}%).",
        "",
        "## Output Splits",
        "",
        f"- `train.parquet`: **{train_stats['rows']:,}** rows ({train_stats['bytes'] / 1e6:.1f} MB), mean CornStack candidate negatives in pool: **{train_stats['mean_cand_negs']}** ({train_stats['pct_ge4_cand_negs']}% with >= 4).",
        f"- `val.parquet`: **{val_stats['rows']:,}** rows ({val_stats['bytes'] / 1e6:.1f} MB), strictly document- and query-disjoint from train.",
        f"- `docs.parquet`: **{n_docs_total:,}** unique formatted symbols ({meta['docs_parquet_bytes'] / 1e6:.1f} MB), including {len(extra_hash_to_id):,} extra non-positive CornStack negatives.",
        "",
        "### Language Distribution (`train.parquet`)",
        "",
        "| Language | Train Rows | Share | Val Rows |",
        "| --- | ---: | ---: | ---: |",
    ]
    for lang, cnt in sorted(train_stats["lang_counts"].items()):
        share = 100.0 * cnt / max(1, train_stats["rows"])
        vcnt = val_stats["lang_counts"].get(lang, 0)
        lines.append(f"| {lang} | {cnt:,} | {share:.2f}% | {vcnt:,} |")

    (args.out_dir / "DATA.md").write_text("\n".join(lines) + "\n", encoding="utf-8")
    print(f"[done] wrote {args.out_dir}/{{docs,train,val}}.parquet and DATA.md in {elapsed_s}s", flush=True)


if __name__ == "__main__":
    main()
