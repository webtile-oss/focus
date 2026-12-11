"""Decontaminate the MTEB(Code, v1) train splits and cut per-task validation slices.

Run 3, task T3 (Joxo 06b4a539). Source of truth: embed/PLAN-RUN3.md sections 4 and 6,
embed/data/mteb_train/inventory.json (pinned dataset revisions) and owner decision E-1.

Train sources: the train splits of the six tasks in TRAIN_TASKS at the revisions that
mteb 2.28.2 pins (checked against inventory.json). CosQA is excluded (canary).

Test side (a training text must not match any of it):
  - the evaluation queries and evaluation-qrels positives of all 12 MTEB(Code, v1) tasks,
    including CodeEditSearchRetrieval's Hub split named 'train' (its evaluation split);
  - FocusBench dev, run-2 dev-large and FocusBench test (corpus variants and queries).
FocusBench test is hashed inside this process only: its text, ids and snippets are never
printed, logged, stored or summarised; only counts leave this script (bench/README.md).

Checks: exact SHA-256 (first 128 bits) of the normalised text, and MinHash (128
permutations, 5-gram token shingles, LSH 18 bands x 7 rows) with an estimated Jaccard of
0.8 or more. normalize_text, sha256_16, minhash_sig and the FocusBench corpus variants are
imported from run 2's build_data.py, so the hashes are identical to run 2.

A train pair is removed when its query or its positive document hits the test side.
Matches against non-positive documents of the MTEB test corpora (CoIR shares one corpus
across splits) are counted per task and never removed: that is an owner decision.

Validation slices (seed 20261211): the upstream 'valid' split where one exists
(CodeTransOcean Contest and DL), otherwise max(5%, 500) of the decontaminated train
queries. Each slice corpus is its positives plus distractors sampled from the remaining
training positives (owner decision, option A), sized so the corpus:query ratio matches the
task's MTEB test split.
"""

from __future__ import annotations

import argparse
import datetime as dt
import importlib
import json
import math
import multiprocessing as mp
import os
import resource
import sys
import time
from collections.abc import Iterable
from dataclasses import dataclass
from pathlib import Path

import numpy as np
import pyarrow.parquet as pq

EMBED_DIR = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(EMBED_DIR / "data"))
# Run 2's hashing, imported unchanged so run-3 hashes equal run-2 hashes.
build_data = importlib.import_module("build_data")
MINHASH_BANDS: int = build_data.MINHASH_BANDS
MINHASH_PERM: int = build_data.MINHASH_PERM
MINHASH_ROWS: int = build_data.MINHASH_ROWS
MINHASH_THRESHOLD: float = build_data.MINHASH_THRESHOLD
minhash_sig = build_data.minhash_sig
normalize_text = build_data.normalize_text
sha256_16 = build_data.sha256_16
verify_focusbench_test_sha = build_data.verify_focusbench_test_sha
focusbench_variants = build_data._extract_focusbench_variants

MAIN_EMBED = Path("/home/bokroxy/Documents/GitHub/webtile-focus/embed")
INVENTORY_PATH = Path(__file__).resolve().parent / "inventory.json"
BENCHMARK = "MTEB(Code, v1)"
TRAIN_TASKS = (
    "AppsRetrieval",
    "CodeFeedbackMT",
    "CodeFeedbackST",
    "CodeTransOceanContest",
    "CodeTransOceanDL",
    "SyntheticText2SQL",
)
UPSTREAM_VALID_SPLIT = {"CodeTransOceanContest": "valid", "CodeTransOceanDL": "valid"}
SEED = 20261211
HOLDOUT_FRACTION = 0.05
HOLDOUT_MIN = 500
EXCLUDED_REPOS = (
    "charmbracelet/bubbletea",
    "encode/httpx",
    "honojs/hono",
    "clap-rs/clap",
)

# Test-side sources of the removal index, one bit each.
SOURCES = (
    "mteb_test_query",
    "mteb_test_positive",
    "focusbench_dev",
    "focusbench_devlarge",
    "focusbench_test",
)
BIT = {name: np.uint64(1 << i) for i, name in enumerate(SOURCES)}
NO_SELF = np.uint64(np.iinfo(np.uint64).max)
HASH_CHUNK = 2000
PAIR_FLUSH = 4_000_000
AGREE_CHUNK = 400_000
_BAND_MULT = np.random.default_rng(20261211).integers(
    1, np.iinfo(np.int64).max, size=(MINHASH_ROWS,), dtype=np.uint64
) | np.uint64(1)


def log(msg: str) -> None:
    stamp = dt.datetime.now(dt.UTC).strftime("%H:%M:%S")
    print(f"[{stamp}] {msg}", flush=True)


# --------------------------------------------------------------------------- hashing


@dataclass
class Hashed:
    hi: np.ndarray
    lo: np.ndarray
    sigs: np.ndarray
    has_sig: np.ndarray
    nonempty: np.ndarray

    def take(self, rows: np.ndarray) -> Hashed:
        return Hashed(
            self.hi[rows],
            self.lo[rows],
            self.sigs[rows],
            self.has_sig[rows],
            self.nonempty[rows],
        )


def hash_chunk(texts: list[str]):
    n = len(texts)
    hi = np.zeros(n, dtype=np.uint64)
    lo = np.zeros(n, dtype=np.uint64)
    sigs = np.zeros((n, MINHASH_PERM), dtype=np.uint32)
    has_sig = np.zeros(n, dtype=bool)
    nonempty = np.zeros(n, dtype=bool)
    for i, text in enumerate(texts):
        norm = normalize_text(text or "")
        if not norm:
            continue
        nonempty[i] = True
        hi[i], lo[i] = np.frombuffer(sha256_16(norm), dtype="<u8")
        sig = minhash_sig(norm)
        if sig is not None:
            sigs[i] = sig
            has_sig[i] = True
    return hi, lo, sigs, has_sig, nonempty


def hash_texts(pool, texts: list[str]) -> Hashed:
    chunks = [texts[i : i + HASH_CHUNK] for i in range(0, len(texts), HASH_CHUNK)]
    parts = list(pool.imap(hash_chunk, chunks)) if chunks else []
    if not parts:
        return Hashed(
            np.zeros(0, np.uint64),
            np.zeros(0, np.uint64),
            np.zeros((0, MINHASH_PERM), np.uint32),
            np.zeros(0, bool),
            np.zeros(0, bool),
        )
    return Hashed(*(np.concatenate([p[k] for p in parts]) for k in range(5)))


def band_keys(sigs: np.ndarray) -> np.ndarray:
    """Vectorised 64-bit key per LSH band (18 bands x 7 rows, as in run 2)."""
    out = np.empty((sigs.shape[0], MINHASH_BANDS), dtype=np.uint64)
    for start in range(0, sigs.shape[0], 200_000):
        block = sigs[start : start + 200_000].astype(np.uint64)
        for b in range(MINHASH_BANDS):
            cols = block[:, b * MINHASH_ROWS : (b + 1) * MINHASH_ROWS]
            h = (cols * _BAND_MULT[None, :]).sum(axis=1, dtype=np.uint64)
            h ^= h >> np.uint64(29)
            h *= np.uint64(0xBF58476D1CE4E5B9)
            h ^= np.uint64(b + 1)
            out[start : start + block.shape[0], b] = h
    return out


def expand(left: np.ndarray, right: np.ndarray):
    """Turn per-query [left, right) ranges into flat (query row, position) pairs."""
    counts = (right - left).astype(np.int64)
    total = int(counts.sum())
    qi = np.repeat(np.arange(left.shape[0], dtype=np.int64), counts)
    starts = np.repeat(left.astype(np.int64) - (np.cumsum(counts) - counts), counts)
    pos = np.arange(total, dtype=np.int64) + starts
    return qi, pos


class HashIndex:
    """Sorted exact-hash table plus MinHash LSH tables; each entry carries a uint64 payload."""

    def __init__(self) -> None:
        self._parts: list[tuple[Hashed, np.ndarray]] = []

    def add(self, hashed: Hashed, payload: np.ndarray) -> None:
        keep = np.flatnonzero(hashed.nonempty)
        self._parts.append((hashed.take(keep), payload[keep].astype(np.uint64)))

    def build(self) -> None:
        hi = np.concatenate([h.hi for h, _ in self._parts])
        lo = np.concatenate([h.lo for h, _ in self._parts])
        payload = np.concatenate([p for _, p in self._parts])
        has_sig = np.concatenate([h.has_sig for h, _ in self._parts])
        sigs = np.concatenate([h.sigs[h.has_sig] for h, _ in self._parts])
        self._parts.clear()
        order = np.argsort(hi, kind="stable")
        self.hi, self.lo, self.ex_payload = hi[order], lo[order], payload[order]
        self.sigs = sigs
        self.sig_payload = payload[has_sig]
        keys = band_keys(sigs)
        self.band_order = []
        self.band_keys = []
        for b in range(MINHASH_BANDS):
            ob = np.argsort(keys[:, b], kind="stable").astype(np.int64)
            self.band_order.append(ob)
            self.band_keys.append(keys[ob, b])
        self.n_exact = int(self.hi.shape[0])
        self.n_sigs = int(self.sigs.shape[0])

    def exact_matches(self, q: Hashed):
        rows = np.flatnonzero(q.nonempty)
        left = np.searchsorted(self.hi, q.hi[rows], "left")
        right = np.searchsorted(self.hi, q.hi[rows], "right")
        qi, pos = expand(left, right)
        keep = self.lo[pos] == q.lo[rows][qi]
        return rows[qi[keep]], self.ex_payload[pos[keep]]

    def minhash_matches(self, q: Hashed, stats: dict[str, int]):
        """Yield (query row, payload) for every index entry with estimated Jaccard >= 0.8."""
        if self.n_sigs == 0:
            return
        rows_all = np.flatnonzero(q.has_sig)
        qkeys = band_keys(q.sigs[rows_all])
        acc_q: list[np.ndarray] = []
        acc_i: list[np.ndarray] = []
        acc_n = 0
        for start in range(0, rows_all.shape[0], 512):
            rows = rows_all[start : start + 512]
            keys = qkeys[start : start + 512]
            for b in range(MINHASH_BANDS):
                kb = self.band_keys[b]
                left = np.searchsorted(kb, keys[:, b], "left")
                right = np.searchsorted(kb, keys[:, b], "right")
                qi, pos = expand(left, right)
                if qi.size == 0:
                    continue
                acc_q.append(rows[qi])
                acc_i.append(self.band_order[b][pos])
                acc_n += qi.size
                if acc_n >= PAIR_FLUSH:
                    yield from self._verify(q, acc_q, acc_i, stats)
                    acc_q, acc_i, acc_n = [], [], 0
        if acc_n:
            yield from self._verify(q, acc_q, acc_i, stats)

    def _verify(self, q: Hashed, acc_q, acc_i, stats: dict[str, int]):
        code = np.unique(
            np.concatenate(acc_q).astype(np.int64) * self.n_sigs + np.concatenate(acc_i)
        )
        qrow = code // self.n_sigs
        irow = code % self.n_sigs
        stats["candidate_pairs"] = stats.get("candidate_pairs", 0) + int(code.size)
        for s in range(0, code.size, AGREE_CHUNK):
            qr = qrow[s : s + AGREE_CHUNK]
            ir = irow[s : s + AGREE_CHUNK]
            agree = (self.sigs[ir] == q.sigs[qr]).mean(axis=1)
            hit = agree >= MINHASH_THRESHOLD
            if hit.any():
                yield qr[hit], self.sig_payload[ir[hit]]


def removal_masks(index: HashIndex, q: Hashed, stats: dict[str, int]):
    """Per text: OR of the source bits hit exactly, and OR of the bits hit by MinHash."""
    exact = np.zeros(q.hi.shape[0], dtype=np.uint64)
    rows, payload = index.exact_matches(q)
    np.bitwise_or.at(exact, rows, payload)
    near = np.zeros(q.hi.shape[0], dtype=np.uint64)
    for rows, payload in index.minhash_matches(q, stats):
        np.bitwise_or.at(near, rows, payload)
    return exact, near


def distractor_hits(
    index: HashIndex, q: Hashed, self_ref: np.ndarray, own_task: int, stats
):
    """Per text: bitmask of MTEB test tasks whose non-positive documents it matches
    (exact or MinHash), ignoring the text's own corpus entry (same task, same row)."""
    hit = np.zeros(q.hi.shape[0], dtype=np.uint64)
    same_task_other_doc = np.zeros(q.hi.shape[0], dtype=bool)

    def note(rows: np.ndarray, refs: np.ndarray) -> None:
        keep = refs != self_ref[rows]
        rows, refs = rows[keep], refs[keep]
        task = refs >> np.uint64(32)
        np.bitwise_or.at(hit, rows, np.uint64(1) << task)
        same_task_other_doc[rows[task == np.uint64(own_task)]] = True

    note(*index.exact_matches(q))
    for rows, refs in index.minhash_matches(q, stats):
        note(rows, refs)
    return hit, same_task_other_doc


# --------------------------------------------------------------------------- dataset loading


def snapshot(repo: str, revision: str) -> Path:
    from huggingface_hub import snapshot_download
    from huggingface_hub.errors import LocalEntryNotFoundError

    try:
        path = snapshot_download(
            repo, repo_type="dataset", revision=revision, local_files_only=True
        )
    except LocalEntryNotFoundError:
        path = snapshot_download(repo, repo_type="dataset", revision=revision)
    return Path(path)


def split_files(directory: Path, split: str) -> list[Path]:
    """mteb's rule: use the requested split if present, else the only split there is."""
    groups: dict[str, list[Path]] = {}
    for f in sorted(directory.glob("*.parquet")):
        groups.setdefault(f.name.split("-0")[0], []).append(f)
    if split in groups:
        return groups[split]
    if len(groups) == 1:
        return next(iter(groups.values()))
    raise RuntimeError(f"split {split} not found in {directory}: {sorted(groups)}")


def read_rows(files: list[Path], columns: Iterable[str]) -> dict[str, list]:
    out: dict[str, list] = {}
    for f in files:
        names = pq.read_schema(f).names
        id_col = "_id" if "_id" in names else "id"
        cols = [c for c in (id_col, *columns) if c in names]
        table = pq.read_table(f, columns=cols)
        for c in cols:
            out.setdefault("_id" if c == id_col else c, []).extend(table[c].to_pylist())
    return out


def task_subsets(snap: Path) -> list[str]:
    """'' for single-subset datasets, else the language prefixes ('go-', 'java-', ...)."""
    if (snap / "corpus").is_dir():
        return [""]
    return sorted({d.name[: -len("corpus")] for d in snap.glob("*-corpus")})


def qrels_dir(snap: Path, prefix: str) -> Path:
    if (snap / f"{prefix}qrels").is_dir():
        return snap / f"{prefix}qrels"
    return snap / "data"


def load_qrels(snap: Path, prefix: str, split: str) -> list[tuple[str, str, int]]:
    files = split_files(qrels_dir(snap, prefix), split)
    rows = read_rows(files, ("query-id", "corpus-id", "score"))
    return list(
        zip(
            map(str, rows["query-id"]),
            map(str, rows["corpus-id"]),
            map(int, rows["score"]),
            strict=True,
        )
    )


def doc_variants(title: str | None, text: str | None) -> list[str]:
    text = text or ""
    return [text, f"{title} {text}"] if title else [text]


# --------------------------------------------------------------------------- test side


def build_test_side(pool, tasks: list[dict], args) -> tuple[HashIndex, HashIndex, dict]:
    removal = HashIndex()
    distract = HashIndex()
    info: dict = {"mteb": {}, "focusbench": {}}

    for t_idx, task in enumerate(tasks):
        t0 = time.monotonic()
        snap = snapshot(task["dataset"], task["revision"])
        split = task["eval_split"]
        st: dict[str, int] = {
            "test_queries": 0,
            "test_positive_docs": 0,
            "corpus_docs": 0,
            "non_positive_docs": 0,
            "subsets": 0,
        }
        for prefix in task_subsets(snap):
            st["subsets"] += 1
            qrels = load_qrels(snap, prefix, split)
            qids = {q for q, _, _ in qrels}
            pos_ids = {c for _, c, s in qrels if s > 0}
            queries = read_rows(split_files(snap / f"{prefix}queries", split), ["text"])
            q_texts = [
                t
                for i, t in zip(queries["_id"], queries["text"], strict=True)
                if str(i) in qids
            ]
            st["test_queries"] += len(q_texts)
            h = hash_texts(pool, q_texts)
            removal.add(h, np.full(len(q_texts), BIT["mteb_test_query"]))
            corpus = read_rows(
                split_files(snap / f"{prefix}corpus", split), ["title", "text"]
            )
            titles = corpus.get("title") or [None] * len(corpus["_id"])
            pos_texts: list[str] = []
            neg_texts: list[str] = []
            neg_refs: list[int] = []
            for i, (did, title, text) in enumerate(
                zip(corpus["_id"], titles, corpus["text"], strict=True)
            ):
                row = st["corpus_docs"] + i
                variants = doc_variants(title, text)
                if str(did) in pos_ids:
                    pos_texts.extend(variants)
                else:
                    neg_texts.extend(variants)
                    neg_refs.extend([(t_idx << 32) | row] * len(variants))
            st["corpus_docs"] += len(corpus["_id"])
            st["test_positive_docs"] += sum(
                1 for d in corpus["_id"] if str(d) in pos_ids
            )
            st["non_positive_docs"] += len(corpus["_id"]) - sum(
                1 for d in corpus["_id"] if str(d) in pos_ids
            )
            removal.add(
                hash_texts(pool, pos_texts),
                np.full(len(pos_texts), BIT["mteb_test_positive"]),
            )
            distract.add(
                hash_texts(pool, neg_texts), np.asarray(neg_refs, dtype=np.uint64)
            )
            del corpus, pos_texts, neg_texts, neg_refs, queries, q_texts
        info["mteb"][task["task"]] = {
            **st,
            "seconds": round(time.monotonic() - t0, 1),
        }
        log(f"test side {task['task']}: {info['mteb'][task['task']]}")

    fb_sets = (
        ("focusbench_dev", args.focusbench_dev),
        ("focusbench_devlarge", args.devlarge),
        ("focusbench_test", args.focusbench_test),
    )
    for name, directory in fb_sets:
        texts: list[str] = []
        rows = 0
        for fname in ("corpus.jsonl", "queries.jsonl"):
            with (directory / fname).open(encoding="utf-8") as fh:
                for line in fh:
                    rec = json.loads(line)
                    rows += 1
                    text = rec.get("text") or ""
                    if fname == "corpus.jsonl":
                        texts.extend(focusbench_variants(text))
                    else:
                        texts.append(text)
        h = hash_texts(pool, texts)
        removal.add(h, np.full(len(texts), BIT[name]))
        info["focusbench"][name] = {
            "rows": rows,
            "hashed_texts": int(h.nonempty.sum()),
        }
        log(f"test side {name}: rows={rows} hashed_texts={int(h.nonempty.sum())}")
        del texts, h

    t0 = time.monotonic()
    removal.build()
    distract.build()
    info["removal_index"] = {"exact": removal.n_exact, "minhash": removal.n_sigs}
    info["distractor_index"] = {"exact": distract.n_exact, "minhash": distract.n_sigs}
    log(
        f"indexes built in {time.monotonic() - t0:.1f}s: "
        f"removal={info['removal_index']} distractor={info['distractor_index']}"
    )
    return removal, distract, info


# --------------------------------------------------------------------------- train side


def meta_strings(value) -> str:
    return json.dumps(value, ensure_ascii=False).lower() if value else ""


def load_coir_split(snap: Path, split: str):
    """Pairs, query texts and positive-document texts of one CoIR split, plus the row of
    each document in the shared corpus (the row MTEB's test corpus gives it)."""
    qrels = [(q, c, s) for q, c, s in load_qrels(snap, "", split) if s > 0]
    qids = {q for q, _, _ in qrels}
    dids = {c for _, c, _ in qrels}
    queries = read_rows(
        split_files(snap / "queries", split), ["text", "meta_information"]
    )
    corpus = read_rows(
        split_files(snap / "corpus", split), ["text", "title", "meta_information"]
    )
    q_meta = queries.get("meta_information") or [None] * len(queries["_id"])
    c_meta = corpus.get("meta_information") or [None] * len(corpus["_id"])
    c_title = corpus.get("title") or [""] * len(corpus["_id"])
    qmap = {
        str(i): (t, meta_strings(m))
        for i, t, m in zip(queries["_id"], queries["text"], q_meta, strict=True)
        if str(i) in qids
    }
    dmap = {}
    doc_row = {}
    for row, (i, t, ti, m) in enumerate(
        zip(corpus["_id"], corpus["text"], c_title, c_meta, strict=True)
    ):
        doc_row[str(i)] = row
        if str(i) in dids:
            dmap[str(i)] = (t, ti or "", meta_strings(m))
    missing = len(qids - qmap.keys()) + len(dids - dmap.keys())
    if missing:
        raise RuntimeError(f"{snap.name}/{split}: {missing} qrels ids without text")
    return qrels, qmap, dmap, doc_row


def check_split(
    pool,
    removal,
    distract,
    qrels,
    qmap,
    dmap,
    doc_row,
    t_idx,
    stats,
):
    """Hash every query and positive once; return per-id hit records."""
    q_ids = sorted({q for q, _, _ in qrels}, key=lambda x: (len(x), x))
    d_ids = sorted({c for _, c, _ in qrels}, key=lambda x: (len(x), x))
    qh = hash_texts(pool, [qmap[i][0] for i in q_ids])
    dh = hash_texts(pool, [dmap[i][0] for i in d_ids])
    q_ex, q_mh = removal_masks(removal, qh, stats)
    d_ex, d_mh = removal_masks(removal, dh, stats)
    no_self = np.full(len(q_ids), NO_SELF, dtype=np.uint64)
    d_self = np.asarray([(t_idx << 32) | doc_row[i] for i in d_ids], dtype=np.uint64)
    q_dis, q_same = distractor_hits(distract, qh, no_self, t_idx, stats)
    d_dis, d_same = distractor_hits(distract, dh, d_self, t_idx, stats)
    return {
        "q_ids": q_ids,
        "d_ids": d_ids,
        "q_pos": {i: k for k, i in enumerate(q_ids)},
        "d_pos": {i: k for k, i in enumerate(d_ids)},
        "qh": qh,
        "dh": dh,
        "q_ex": q_ex,
        "q_mh": q_mh,
        "d_ex": d_ex,
        "d_mh": d_mh,
        "q_dis": q_dis,
        "q_same": q_same,
        "d_dis": d_dis,
        "d_same": d_same,
    }


def unique_texts(h: Hashed) -> int:
    pairs = np.stack([h.hi[h.nonempty], h.lo[h.nonempty]], axis=1)
    return int(np.unique(pairs, axis=0).shape[0])


def repo_flag(meta: str) -> bool:
    return any(r in meta for r in EXCLUDED_REPOS)


def hit_counts(chk, which: str, ids: Iterable[str]) -> dict[str, int]:
    pos = chk[f"{which}_pos"]
    rows = np.asarray([pos[i] for i in ids], dtype=np.int64)
    ex = chk[f"{which}_ex"][rows] if rows.size else np.zeros(0, np.uint64)
    mh = chk[f"{which}_mh"][rows] if rows.size else np.zeros(0, np.uint64)
    out = {
        "checked": int(rows.size),
        "exact_hits": int((ex != 0).sum()),
        "minhash_only_hits": int(((ex == 0) & (mh != 0)).sum()),
    }
    for name, bit in BIT.items():
        out[f"hits_{name}"] = int((((ex | mh) & bit) != 0).sum())
    return out


def pair_mask(chk, pairs, field: str) -> np.ndarray:
    q = np.asarray([chk["q_pos"][p[0]] for p in pairs], dtype=np.int64)
    d = np.asarray([chk["d_pos"][p[1]] for p in pairs], dtype=np.int64)
    if not len(pairs):
        return np.zeros(0, np.uint64)
    return chk[f"q_{field}"][q] | chk[f"d_{field}"][d]


def distractor_counts(chk, q_ids, d_ids, task_names, own_task) -> dict:
    qr = np.asarray([chk["q_pos"][i] for i in q_ids], dtype=np.int64)
    dr = np.asarray([chk["d_pos"][i] for i in d_ids], dtype=np.int64)
    out: dict = {}
    for side, rows in (("queries", qr), ("docs", dr)):
        dis = chk[f"{side[0]}_dis"][rows] if rows.size else np.zeros(0, np.uint64)
        same = chk[f"{side[0]}_same"][rows] if rows.size else np.zeros(0, bool)
        per_task = {}
        for k, name in enumerate(task_names):
            n = int(((dis & np.uint64(1 << k)) != 0).sum())
            if n:
                per_task[name] = n
        out[side] = {
            "checked": int(rows.size),
            "any_match": int((dis != 0).sum()),
            "same_task_other_doc": int(same.sum()),
            "other_task_corpus": int(((dis & ~np.uint64(1 << own_task)) != 0).sum()),
            "by_test_task": per_task,
        }
    return out


def write_jsonl(path: Path, rows: Iterable[dict]) -> int:
    path.parent.mkdir(parents=True, exist_ok=True)
    n = 0
    with path.open("w", encoding="utf-8") as fh:
        for row in rows:
            fh.write(json.dumps(row, ensure_ascii=False) + "\n")
            n += 1
    return n


def write_split(out: Path, pairs, qmap, dmap, extra_doc_ids=()) -> dict[str, int]:
    q_order = list(dict.fromkeys(p[0] for p in pairs))
    d_order = list(dict.fromkeys([p[1] for p in pairs] + list(extra_doc_ids)))
    return {
        "queries": write_jsonl(
            out / "queries.jsonl", ({"_id": i, "text": qmap[i][0]} for i in q_order)
        ),
        "corpus": write_jsonl(
            out / "corpus.jsonl",
            ({"_id": i, "title": dmap[i][1], "text": dmap[i][0]} for i in d_order),
        ),
        "qrels": write_jsonl(
            out / "qrels.jsonl",
            ({"query-id": q, "corpus-id": c, "score": s} for q, c, s in pairs),
        ),
    }


def process_task(pool, removal, distract, task, t_idx, test_info, task_names, args):
    name = task["task"]
    t0 = time.monotonic()
    snap = snapshot(task["dataset"], task["revision"])
    stats: dict[str, int] = {}
    rec: dict = {"task": name, "dataset": task["dataset"], "revision": task["revision"]}

    # 1. Train split: repository filter, then the test-side check of every query and doc.
    qrels, qmap, dmap, doc_row = load_coir_split(snap, "train")
    rec["train_rows_in"] = len(qrels)
    rec["train_queries_in"] = len(qmap)
    rec["train_docs_in"] = len(dmap)
    chk = check_split(pool, removal, distract, qrels, qmap, dmap, doc_row, t_idx, stats)
    repo_drop = np.asarray(
        [repo_flag(qmap[q][1]) or repo_flag(dmap[c][2]) for q, c, _ in qrels],
        dtype=bool,
    )
    ex = pair_mask(chk, qrels, "ex")
    mh = pair_mask(chk, qrels, "mh")
    hit = (ex | mh) != 0
    removed = hit | repo_drop
    rec["repo_filter_removed_pairs"] = int(repo_drop.sum())
    rec["query_check"] = hit_counts(chk, "q", chk["q_ids"])
    rec["doc_check"] = hit_counts(chk, "d", chk["d_ids"])
    rec["pairs_removed"] = int(removed.sum())
    rec["pairs_removed_exact"] = int((ex != 0).sum())
    rec["pairs_removed_minhash_only"] = int(((ex == 0) & (mh != 0)).sum())
    rec["pairs_removed_by_source"] = {
        s: int((((ex | mh) & b) != 0).sum()) for s, b in BIT.items()
    }
    clean = [p for p, r in zip(qrels, removed, strict=True) if not r]
    rec["pairs_after_decontam"] = len(clean)
    removed_log = [
        {
            "task": name,
            "query_id": q,
            "corpus_id": c,
            "exact_sources": [s for s, b in BIT.items() if int(e) & int(b)],
            "minhash_sources": [s for s, b in BIT.items() if int(m) & int(b)],
            "repo_filter": bool(rd),
        }
        for (q, c, _), e, m, rd, r in zip(
            qrels, ex, mh, repo_drop, removed, strict=True
        )
        # FocusBench test hits are counted only, never listed (bench/README.md).
        if r and not (int(e | m) & int(BIT["focusbench_test"]))
    ]
    rec["removed_listed"] = len(removed_log)
    rec["removed_unlisted_focusbench_test"] = rec["pairs_removed"] - len(removed_log)

    rng = np.random.default_rng(SEED)
    test_st = test_info["mteb"][name]
    target_ratio = test_st["corpus_docs"] / test_st["test_queries"]
    val: dict = {
        "seed": SEED,
        "target_ratio": round(target_ratio, 4),
        "target_ratio_source": (
            f"MTEB test split: {test_st['corpus_docs']} corpus documents (the whole "
            f"shared corpus, as mteb loads it) / {test_st['test_queries']} test queries"
        ),
    }

    # 2. Validation slice.
    if name in UPSTREAM_VALID_SPLIT:
        split = UPSTREAM_VALID_SPLIT[name]
        v_qrels, v_qmap, v_dmap, _ = load_coir_split(snap, split)
        v_chk = check_split(
            pool, removal, distract, v_qrels, v_qmap, v_dmap, doc_row, t_idx, stats
        )
        v_ex = pair_mask(v_chk, v_qrels, "ex")
        v_mh = pair_mask(v_chk, v_qrels, "mh")
        v_rd = np.asarray(
            [repo_flag(v_qmap[q][1]) or repo_flag(v_dmap[c][2]) for q, c, _ in v_qrels],
            dtype=bool,
        )
        v_removed = ((v_ex | v_mh) != 0) | v_rd
        val_pairs = [p for p, r in zip(v_qrels, v_removed, strict=True) if not r]
        val.update(
            source=f"upstream '{split}' split",
            rows_in=len(v_qrels),
            query_check=hit_counts(v_chk, "q", v_chk["q_ids"]),
            doc_check=hit_counts(v_chk, "d", v_chk["d_ids"]),
            pairs_removed=int(v_removed.sum()),
            pairs_removed_by_source={
                s: int((((v_ex | v_mh) & b) != 0).sum()) for s, b in BIT.items()
            },
        )
        train_pairs = clean
        val_qmap, val_dmap, val_chk = v_qmap, v_dmap, v_chk
    else:
        clean_q = list(dict.fromkeys(p[0] for p in clean))
        n_hold = max(math.ceil(HOLDOUT_FRACTION * len(clean_q)), HOLDOUT_MIN)
        picked = np.sort(rng.choice(len(clean_q), size=n_hold, replace=False))
        val_q = {clean_q[i] for i in picked}
        val_pairs = [p for p in clean if p[0] in val_q]
        val_docs = {p[1] for p in val_pairs}
        # Validation positives leave training too, also where another query uses them.
        train_pairs = [p for p in clean if p[0] not in val_q and p[1] not in val_docs]
        val.update(
            source=(
                f"held out max({HOLDOUT_FRACTION:.0%} of {len(clean_q)} decontaminated "
                f"train queries, {HOLDOUT_MIN}) = {n_hold}"
            ),
            rows_in=len(val_pairs),
            pairs_removed=0,
            note_decontam=(
                "drawn from train pairs that already passed the test-side check"
            ),
        )
        val_qmap, val_dmap, val_chk = qmap, dmap, chk

    val_q_ids = list(dict.fromkeys(p[0] for p in val_pairs))
    val_pos = list(dict.fromkeys(p[1] for p in val_pairs))

    # 3. Validation-side removal: a train pair goes when its query or positive matches
    # a validation query or positive (exact or MinHash >= 0.8, the test-side rule).
    vi = HashIndex()
    vq_rows = np.asarray([val_chk["q_pos"][i] for i in val_q_ids], dtype=np.int64)
    vd_rows = np.asarray([val_chk["d_pos"][i] for i in val_pos], dtype=np.int64)
    vi.add(val_chk["qh"].take(vq_rows), np.ones(vq_rows.size, np.uint64))
    vi.add(val_chk["dh"].take(vd_rows), np.ones(vd_rows.size, np.uint64))
    vi.build()
    pre_q = list(dict.fromkeys(p[0] for p in train_pairs))
    pre_d = list(dict.fromkeys(p[1] for p in train_pairs))
    val_side: dict = {"pairs_before": len(train_pairs)}
    hit_ids: dict[str, set[str]] = {}
    for side, ids, which in (("queries", pre_q, "q"), ("docs", pre_d, "d")):
        rows = np.asarray([chk[f"{which}_pos"][i] for i in ids], dtype=np.int64)
        h = chk[f"{which}h"].take(rows)
        ex, mh = removal_masks(vi, h, stats)
        val_side[side] = {
            "exact_hits": int((ex != 0).sum()),
            "minhash_only_hits": int(((ex == 0) & (mh != 0)).sum()),
        }
        hit_ids[which] = {ids[k] for k in np.flatnonzero((ex | mh) != 0)}
    train_pairs = [
        p for p in train_pairs if p[0] not in hit_ids["q"] and p[1] not in hit_ids["d"]
    ]
    val_side["pairs_removed"] = val_side["pairs_before"] - len(train_pairs)
    rec["val_side_removal"] = val_side

    # 4. Slice corpus: positives plus distractors from the remaining training positives.
    val_pos_set = set(val_pos)
    pool_docs = [
        d for d in dict.fromkeys(p[1] for p in train_pairs) if d not in val_pos_set
    ]
    n_corpus_target = round(target_ratio * len(val_q_ids))
    n_dist = max(0, min(n_corpus_target - len(val_pos), len(pool_docs)))
    dist_idx = np.sort(rng.choice(len(pool_docs), size=n_dist, replace=False))
    distractors = [pool_docs[i] for i in dist_idx]
    corpus_size = len(val_pos) + len(distractors)
    val.update(
        queries=len(val_q_ids),
        positives=len(val_pos),
        distractors=n_dist,
        corpus=corpus_size,
        ratio_reached=round(corpus_size / max(1, len(val_q_ids)), 4),
        corpus_target=n_corpus_target,
        distractor_pool=len(pool_docs),
        distractor_source=(
            "random sample of the remaining training positives (owner decision, "
            "option A): the student trains on these documents as positives of other "
            "queries, exactly as the MTEB test corpus contains every train document "
            "as a distractor"
        ),
    )
    if n_dist < n_corpus_target - len(val_pos):
        val["ratio_note"] = (
            f"target ratio not reachable: only {len(pool_docs)} remaining training "
            f"positives for {len(val_q_ids)} validation queries"
        )
    tq = list(dict.fromkeys(p[0] for p in train_pairs))
    td = list(dict.fromkeys(p[1] for p in train_pairs))
    tq_rows = np.asarray([chk["q_pos"][i] for i in tq], dtype=np.int64)
    td_rows = np.asarray([chk["d_pos"][i] for i in td], dtype=np.int64)

    # 5. Distractor overlap with the MTEB test corpora (counted, never removed).
    rec["train_distractor_overlap"] = distractor_counts(chk, tq, td, task_names, t_idx)
    rec["val_distractor_overlap"] = distractor_counts(
        val_chk, val_q_ids, val_pos, task_names, t_idx
    )
    rec["train_docs_in_own_test_corpus"] = sum(1 for d in td if d in doc_row)
    rec["val_positives_in_own_test_corpus"] = sum(1 for d in val_pos if d in doc_row)

    rec["train_pairs_final"] = len(train_pairs)
    rec["train_queries_final"] = len(tq)
    rec["train_docs_final"] = len(td)
    rec["train_unique_query_texts"] = unique_texts(chk["qh"].take(tq_rows))
    rec["train_unique_doc_texts"] = unique_texts(chk["dh"].take(td_rows))
    rec["val"] = val
    rec["minhash_candidate_pairs"] = stats.get("candidate_pairs", 0)

    # 6. Write the clean train set and the slice.
    out = args.out_dir
    rec["train_files"] = write_split(out / "train" / name, train_pairs, qmap, dmap)
    merged_dmap = {**dmap, **val_dmap}
    rec["val_files"] = write_split(
        out / "val" / name, val_pairs, val_qmap, merged_dmap, distractors
    )
    write_jsonl(out / "removed" / f"{name}.jsonl", removed_log)
    ids_path = args.report_dir / "val" / name / "query_ids.txt"
    ids_path.parent.mkdir(parents=True, exist_ok=True)
    ids_path.write_text("\n".join(val_q_ids) + "\n", encoding="utf-8")
    rec["seconds"] = round(time.monotonic() - t0, 1)
    log(
        f"{name}: in={rec['train_rows_in']} removed={rec['pairs_removed']} "
        f"val_q={val['queries']} train_final={rec['train_pairs_final']} "
        f"({rec['seconds']}s)"
    )
    return rec


# --------------------------------------------------------------------------- reports


def benchmark_tasks():
    import mteb  # pyright: ignore[reportMissingImports]

    inventory = {
        t["task"]: t
        for t in json.loads(INVENTORY_PATH.read_text(encoding="utf-8"))["tasks"]
    }
    tasks = []
    for t in mteb.get_benchmark(BENCHMARK).tasks:
        m = t.metadata
        if len(m.eval_splits) != 1:
            raise RuntimeError(
                f"{m.name}: expected one eval split, got {m.eval_splits}"
            )
        row = {
            "task": m.name,
            "dataset": m.dataset["path"],
            "revision": m.dataset["revision"],
            "eval_split": m.eval_splits[0],
        }
        inv = inventory.get(m.name)
        if inv is None or (
            inv["dataset"],
            inv["dataset_revision"],
            inv["eval_split"],
        ) != (
            row["dataset"],
            row["revision"],
            row["eval_split"],
        ):
            raise RuntimeError(f"{m.name}: mteb pin differs from inventory.json")
        tasks.append(row)
    if len(tasks) != 12:
        raise RuntimeError(f"expected 12 tasks in {BENCHMARK}, got {len(tasks)}")
    return tasks, mteb.__version__


def peak_rss_gb() -> dict[str, float]:
    self_kb = resource.getrusage(resource.RUSAGE_SELF).ru_maxrss
    child_kb = resource.getrusage(resource.RUSAGE_CHILDREN).ru_maxrss
    return {
        "main_process_gb": round(self_kb / 1024**2, 2),
        "largest_worker_gb": round(child_kb / 1024**2, 2),
    }


def render_markdown(report: dict) -> str:
    recs = report["tasks"]
    test = report["test_side"]
    lines = [
        "# MTEB(Code, v1) train splits: decontamination and validation slices (T3)",
        "",
        (
            f"Generated {report['finished_utc']} by `embed/data/mteb_train/decontam.py` "
            f"(Joxo task 06b4a539), mteb {report['mteb_version']}, seed {SEED}. Every "
            "number below comes from that run. Wall time "
            f"{report['wall_seconds']} s; peak resident memory: main process "
            f"{report['peak_rss']['main_process_gb']} GB, largest worker "
            f"{report['peak_rss']['largest_worker_gb']} GB."
        ),
        "",
        (
            "Large outputs (gitignored, main checkout): "
            "`embed/runs/run3/mteb_train/train/<task>/{queries,corpus,qrels}.jsonl`, "
            "`val/<task>/{queries,corpus,qrels}.jsonl`, `removed/<task>.jsonl` (removed "
            "train ids and the test source hit; FocusBench test hits are counted only, never "
            "listed) and `decontam_stats.json` (every count). Committed here: this file, "
            "`decontam.py`, and `val/<task>/{stats.json,query_ids.txt}`."
        ),
        "",
        "## Method",
        "",
        (
            "- **Train sources** (owner decision E-1): the train splits of the six tasks below "
            "at the revisions mteb pins, checked against `inventory.json`. Pairs are the "
            "`default` config's train qrels with score > 0; texts come from the `queries` and "
            "`corpus` configs. Every train corpus document is the positive of exactly one "
            "train query (1:1 in all six). CosQA is excluded (canary). "
            "CodeEditSearchRetrieval's Hub split named `train` is its evaluation split and is "
            "treated as test data."
        ),
        (
            "- **Test side**: the evaluation queries (those with evaluation qrels) and the "
            "evaluation-qrels positive documents of all 12 MTEB(Code, v1) tasks; every "
            "FocusBench dev, run-2 dev-large and FocusBench test query and corpus text (corpus "
            "texts also as the two header-stripped variants run 2 used). FocusBench test was "
            "first verified with `sha256sum -c embed/bench/focusbench-test.sha256` (3 files, "
            "OK) and again inside the script."
        ),
        (
            "- **Checks**: exact SHA-256 (first 128 bits) of the normalised text "
            "(whitespace collapsed, lower case), and MinHash with 128 permutations over "
            "5-gram token shingles (character 5-grams for texts under 5 tokens), LSH with 18 "
            "bands of 7 rows, a hit when the estimated Jaccard over all 128 permutations is "
            "0.8 or more. Hash functions are imported from run 2's `build_data.py`. Every "
            "train query and every train positive is checked, and every validation query and "
            "positive."
        ),
        (
            "- **Removal rule**: a train pair is removed when its query or its positive "
            "document hits any test-side text, or when a record names one of the FocusBench "
            "test repositories (charmbracelet/bubbletea, encode/httpx, honojs/hono, "
            "clap-rs/clap). None of the six sources has a repository field; the filter scans "
            "every `meta_information` value (Apps: problem URL; CodeFeedbackST and "
            "CodeTransOceanContest: resource; CodeTransOceanDL: framework)."
        ),
        (
            "- **Shared-corpus distractors**: matches against non-positive documents of the "
            "MTEB test corpora are counted, never removed (owner decision). A training "
            "document's own entry in its task's corpus (same task, same row) is not counted "
            "as a match, because it is there by construction; that structural count is "
            "reported separately."
        ),
        (
            f"- **Validation slices** (seed {SEED}): CodeTransOcean Contest and DL use the "
            "upstream `valid` split, checked against the test side like train data. The "
            f"others hold out max({HOLDOUT_FRACTION:.0%}, {HOLDOUT_MIN}) of the "
            "decontaminated train queries; those queries and their positives leave the "
            "training set. Slice corpus = positives plus distractors sampled from the "
            "remaining training positives (owner decision, option A): the student trains on "
            "these documents as positives of other queries, exactly as the MTEB test corpus "
            "contains every train document as a distractor. Validation-side removal (owner "
            "decision): every remaining train pair whose query or positive matches a "
            "validation query or validation positive, exact or MinHash >= 0.8, is removed "
            "from training before the distractors are drawn. Distractor count = round(target "
            "ratio x slice queries) - slice positives, capped by the available pool. Target "
            "ratio = MTEB test corpus size (the whole shared corpus, as mteb loads it) / "
            "number of test queries."
        ),
        "",
        "## Per task: decontamination of the train split",
        "",
        (
            "Query and doc columns count unique texts; `exact` = an exact hit, `MinHash` = a "
            "MinHash hit without an exact hit. Removed counts are pairs."
        ),
        "",
        (
            "| Task (source) | Train rows in | Query exact | Query MinHash | Doc exact | "
            "Doc MinHash | Repo filter | Removed (test side) | After decontam | Moved to "
            "val | Removed (validation side) | Train final |"
        ),
        "| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |",
    ]
    tot = dict.fromkeys(("in", "rm", "after", "moved", "vrm", "final"), 0)
    for r in recs:
        vrm = r["val_side_removal"]["pairs_removed"]
        moved = r["pairs_after_decontam"] - r["val_side_removal"]["pairs_before"]
        lines.append(
            f"| {r['task']} (`{r['dataset']}` @ `{r['revision'][:8]}`) | "
            f"{r['train_rows_in']:,} | {r['query_check']['exact_hits']:,} | "
            f"{r['query_check']['minhash_only_hits']:,} | "
            f"{r['doc_check']['exact_hits']:,} | "
            f"{r['doc_check']['minhash_only_hits']:,} | "
            f"{r['repo_filter_removed_pairs']:,} | {r['pairs_removed']:,} | "
            f"{r['pairs_after_decontam']:,} | {moved:,} | {vrm:,} | "
            f"{r['train_pairs_final']:,} |"
        )
        tot["in"] += r["train_rows_in"]
        tot["rm"] += r["pairs_removed"]
        tot["after"] += r["pairs_after_decontam"]
        tot["moved"] += moved
        tot["vrm"] += vrm
        tot["final"] += r["train_pairs_final"]
    lines += [
        (
            f"| **Total** | {tot['in']:,} | | | | | | {tot['rm']:,} | {tot['after']:,} | "
            f"{tot['moved']:,} | {tot['vrm']:,} | {tot['final']:,} |"
        ),
        "",
        "## Removed train pairs by test source",
        "",
        (
            "A pair counts under every source its query or document hit, so a row can sum to "
            "more than the pairs removed."
        ),
        "",
        "| Task | "
        + " | ".join(SOURCES)
        + " | Removed (exact) | Removed (MinHash only) |",
        "| --- | " + " | ".join("---:" for _ in SOURCES) + " | ---: | ---: |",
    ]
    for r in recs:
        by = r["pairs_removed_by_source"]
        lines.append(
            f"| {r['task']} | "
            + " | ".join(f"{by[s]:,}" for s in SOURCES)
            + f" | {r['pairs_removed_exact']:,} | {r['pairs_removed_minhash_only']:,} |"
        )
    lines += [
        "",
        "## Shared-corpus distractor overlap (counted, NOT removed: owner decision)",
        "",
        (
            "Clean training texts (after removal and the validation hold-out) that match, "
            "exactly or by MinHash, a non-positive document of an MTEB(Code, v1) test corpus. "
            "`Same task` = another document of the task's own test corpus; `Other tasks` = a "
            "document of another task's test corpus. The structural column counts training "
            "documents that are themselves documents of their own task's MTEB test corpus "
            "(CoIR shares one corpus across splits, so every one of them is a distractor in "
            "the test run)."
        ),
        "",
        (
            "| Task | Train docs that are own-test-corpus docs (structural) | Train queries "
            "matching | of which same task | of which other tasks | Train docs matching | "
            "of which same task | of which other tasks | Matched test corpora (queries; docs) |"
        ),
        "| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | --- |",
    ]
    for r in recs:
        o = r["train_distractor_overlap"]
        q, d = o["queries"], o["docs"]
        where = "; ".join(
            ", ".join(f"{k} {v:,}" for k, v in x["by_test_task"].items()) or "none"
            for x in (q, d)
        )
        lines.append(
            f"| {r['task']} | {r['train_docs_in_own_test_corpus']:,} of "
            f"{r['train_docs_final']:,} | {q['any_match']:,} | "
            f"{q['same_task_other_doc']:,} | {q['other_task_corpus']:,} | "
            f"{d['any_match']:,} | {d['same_task_other_doc']:,} | "
            f"{d['other_task_corpus']:,} | {where} |"
        )
    lines += [
        "",
        (
            "Validation slices, same check (queries; positives matching a non-positive test "
            "document other than their own entry):"
        ),
        "",
    ]
    for r in recs:
        o = r["val_distractor_overlap"]
        lines.append(
            f"- {r['task']}: queries {o['queries']['any_match']:,} of "
            f"{o['queries']['checked']:,}; positives {o['docs']['any_match']:,} of "
            f"{o['docs']['checked']:,}; positives that are own-test-corpus docs "
            f"{r['val_positives_in_own_test_corpus']:,}."
        )
    lines += [
        "",
        "## Validation slices",
        "",
        (
            "| Task | Source | Queries | Positives | Distractors | Corpus | Target ratio "
            "(test corpus / test queries) | Ratio reached | Slice pairs removed by "
            "test-side check |"
        ),
        "| --- | --- | ---: | ---: | ---: | ---: | --- | ---: | ---: |",
    ]
    for r in recs:
        v = r["val"]
        t = test["mteb"][r["task"]]
        lines.append(
            f"| {r['task']} | {v['source']} | {v['queries']:,} | {v['positives']:,} | "
            f"{v['distractors']:,} | {v['corpus']:,} | {v['target_ratio']} "
            f"({t['corpus_docs']:,} / {t['test_queries']:,}) | {v['ratio_reached']} | "
            f"{v['pairs_removed']:,} |"
        )
    notes = [
        f"- {r['task']}: {r['val']['ratio_note']}."
        for r in recs
        if "ratio_note" in r["val"]
    ]
    if notes:
        lines += ["", *notes]
    lines += [
        "",
        (
            "Validation-side removal (removed from training): unique train texts that "
            "match a validation query or validation positive. The CoIR train splits contain "
            "internal duplicates, so a held-out query or positive can also exist under "
            "another id in training; those pairs are removed here."
        ),
        "",
    ]
    for r in recs:
        o = r["val_side_removal"]
        lines.append(
            f"- {r['task']}: train queries {o['queries']['exact_hits']:,} exact + "
            f"{o['queries']['minhash_only_hits']:,} MinHash only; train docs "
            f"{o['docs']['exact_hits']:,} exact + {o['docs']['minhash_only_hits']:,} "
            f"MinHash only; pairs removed {o['pairs_removed']:,}."
        )
    lines += [
        "",
        (
            "Internal duplicates of the CoIR train splits (reported, not deduplicated beyond "
            "the rules above; T7 decides): distinct normalised texts among the final train "
            "queries and documents."
        ),
        "",
    ]
    for r in recs:
        lines.append(
            f"- {r['task']}: queries {r['train_unique_query_texts']:,} distinct of "
            f"{r['train_queries_final']:,}; documents {r['train_unique_doc_texts']:,} "
            f"distinct of {r['train_docs_final']:,}."
        )
    fb = test["focusbench"]
    fbt_q = sum(r["query_check"]["hits_focusbench_test"] for r in recs)
    fbt_d = sum(r["doc_check"]["hits_focusbench_test"] for r in recs)
    fbt_p = sum(r["pairs_removed_by_source"]["focusbench_test"] for r in recs)
    fbt_v = sum(
        r["val"].get("pairs_removed_by_source", {}).get("focusbench_test", 0)
        for r in recs
    )
    lines += [
        "",
        "## Test side indexed",
        "",
        (
            "| MTEB task | Subsets | Test queries | Test positives | Corpus docs | "
            "Non-positive docs (distractor index) |"
        ),
        "| --- | ---: | ---: | ---: | ---: | ---: |",
    ]
    for name, t in test["mteb"].items():
        lines.append(
            f"| {name} | {t['subsets']} | {t['test_queries']:,} | "
            f"{t['test_positive_docs']:,} | {t['corpus_docs']:,} | "
            f"{t['non_positive_docs']:,} |"
        )
    lines += [
        "",
        (
            f"FocusBench dev: {fb['focusbench_dev']['rows']:,} rows, "
            f"{fb['focusbench_dev']['hashed_texts']:,} hashed texts. Dev-large: "
            f"{fb['focusbench_devlarge']['rows']:,} rows, "
            f"{fb['focusbench_devlarge']['hashed_texts']:,} hashed texts. Removal index: "
            f"{test['removal_index']['exact']:,} exact entries, "
            f"{test['removal_index']['minhash']:,} MinHash signatures. Distractor index: "
            f"{test['distractor_index']['exact']:,} exact entries, "
            f"{test['distractor_index']['minhash']:,} MinHash signatures."
        ),
        "",
        "## FocusBench test check (counts only)",
        "",
        (
            f"Files verified against `embed/bench/focusbench-test.sha256`. Rows hashed: "
            f"{fb['focusbench_test']['rows']:,}; texts hashed: "
            f"{fb['focusbench_test']['hashed_texts']:,}. Train queries hitting it: {fbt_q:,}; "
            f"train positives hitting it: {fbt_d:,}; train pairs removed for it: {fbt_p:,}; "
            f"validation pairs removed for it: {fbt_v:,}. Train pairs removed by the "
            f"repository filter: {sum(r['repo_filter_removed_pairs'] for r in recs):,}. No "
            "FocusBench test text, id or snippet was printed, logged or stored."
        ),
        "",
        "## Not done in this task",
        "",
        (
            "- Run-2 training data, CornStack and commit-message data were not re-checked "
            "against this test side (out of scope for T3 run 3)."
        ),
        "- Shared-corpus distractor matches are counted, not removed: owner decision.",
        (
            "- Near-duplicates inside a training split (for example SyntheticText2SQL's "
            "similar SQL answers) are not deduplicated here; that is T7's build step."
        ),
        (
            "- SyntheticText2SQL's `context` column and the `meta_information` fields are not "
            "copied to the outputs (MTEB embeds only `text`); T7 can join them back by id."
        ),
        "",
    ]
    return "\n".join(lines)


def main() -> None:
    ap = argparse.ArgumentParser(description=(__doc__ or "").split("\n")[0])
    ap.add_argument("--workers", type=int, default=4)
    ap.add_argument("--out-dir", type=Path, default=MAIN_EMBED / "runs/run3/mteb_train")
    ap.add_argument("--report-dir", type=Path, default=Path(__file__).resolve().parent)
    ap.add_argument(
        "--focusbench-dev", type=Path, default=MAIN_EMBED / "bench/focusbench-dev"
    )
    ap.add_argument(
        "--devlarge",
        type=Path,
        default=MAIN_EMBED / "runs/run2-20261210-full/data/devlarge",
    )
    ap.add_argument(
        "--focusbench-test",
        type=Path,
        default=Path.home() / ".local/share/webtile-focusbench/focusbench-test",
    )
    args = ap.parse_args()
    if not os.environ.get("TMPDIR", "").startswith(str(Path.home())):
        raise RuntimeError("TMPDIR must be a disk-backed directory under $HOME")
    t_start = time.monotonic()
    started = dt.datetime.now(dt.UTC).isoformat(timespec="seconds")

    verify_focusbench_test_sha()
    log("FocusBench test files verified against embed/bench/focusbench-test.sha256")
    tasks, mteb_version = benchmark_tasks()
    log(f"mteb {mteb_version}: 12 task pins match inventory.json")
    task_names = [t["task"] for t in tasks]

    ctx = mp.get_context("fork")
    with ctx.Pool(processes=args.workers) as pool:
        removal, distract, test_info = build_test_side(pool, tasks, args)
        recs = []
        for name in TRAIN_TASKS:
            t_idx = task_names.index(name)
            recs.append(
                process_task(
                    pool,
                    removal,
                    distract,
                    tasks[t_idx],
                    t_idx,
                    test_info,
                    task_names,
                    args,
                )
            )

    report = {
        "started_utc": started,
        "finished_utc": dt.datetime.now(dt.UTC).isoformat(timespec="seconds"),
        "wall_seconds": round(time.monotonic() - t_start, 1),
        "peak_rss": peak_rss_gb(),
        "mteb_version": mteb_version,
        "seed": SEED,
        "minhash": {
            "permutations": MINHASH_PERM,
            "bands": MINHASH_BANDS,
            "rows": MINHASH_ROWS,
            "threshold": MINHASH_THRESHOLD,
        },
        "test_side": test_info,
        "tasks": recs,
    }
    args.out_dir.mkdir(parents=True, exist_ok=True)
    (args.out_dir / "decontam_stats.json").write_text(
        json.dumps(report, indent=2) + "\n", encoding="utf-8"
    )
    for r in recs:
        val_stats = {
            "task": r["task"],
            "dataset": r["dataset"],
            "revision": r["revision"],
            **r["val"],
            "distractor_overlap": r["val_distractor_overlap"],
            "train_removed_for_validation_overlap": r["val_side_removal"],
            "files": r["val_files"],
            "query_ids": "query_ids.txt",
        }
        path = args.report_dir / "val" / r["task"] / "stats.json"
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(json.dumps(val_stats, indent=2) + "\n", encoding="utf-8")
    (args.report_dir / "DECONTAM.md").write_text(
        render_markdown(report), encoding="utf-8"
    )
    log(f"done in {report['wall_seconds']} s, peak {report['peak_rss']}")


if __name__ == "__main__":
    main()
