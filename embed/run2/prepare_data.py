#!/usr/bin/env python3
"""Stage 00 of pipeline2: build the run-2 training and dev-large data.

Inputs
- data/issues/cache/pairs/*.jsonl.gz: mined (issue query, changed symbol, same-file negatives) rows of
  the train repositories (written by data/issues/mine_issues.py).
- data/issues/cache/holdout/*.json.gz: FocusBench-style dev-large queries, qrels and HEAD corpora of the
  held-out repositories.
- data/train.parquet + data/docs.parquet: run-1 CornStack rows (docstring dropout already applied to half).
- Bare clones of the train repositories under REPOS_DIR (needed for steps 3 and 4; full mode refuses to run without them).

Steps
1. Select repositories whose mining status is "done" (full mode requires every train repository to be done).
2. Decontaminate every row and holdout query and corpus symbol against the 12 MTEB(Code, v1) corpora, FocusBench
   dev/test (SHA-256 plus MinHash, data/build_data.py) and the run-2 dev-large corpus and queries. FocusBench test
   is hash-only.
3. Group rows into queries: one query per (repo, issue, query text) with all its changed-symbol keys.
4. Resolve every positive at the repository's pinned HEAD, exactly as the dev-large qrels are resolved
   (bf.resolve_at_pin). Mined rows carry the symbol text of the PR's base or merge snapshot; training uses the text at
   the pin, so that the training, dev-large and LSP index texts agree. A positive that does not resolve, or whose
   pinned text is a decontamination hit, is dropped; a query with no resolved positive is dropped.
5. Retrieve same-repository negatives: BM25 with identifier splitting over each train repository's symbols at its
   pinned commit, top RET_K not equal to a resolved positive and not a decontamination hit. These are teacher-scored
   in stage 02, then filtered positive-aware in stage 03.
6. Write docs.parquet (deduplicated texts), queries.parquet (positive, mined and retrieved negative doc ids; qid is
   unique but not contiguous after drops) and devlarge/{queries,qrels,corpus}.jsonl in FocusBench format.

Holdout queries and corpus items carry their text under "text"; decontam_holdout_chunk reads "query", so this script
wraps them. data/issues/mine_issues.py cmd_decontam wraps the queries the same way.
"""

from __future__ import annotations

import argparse
import concurrent.futures
import gzip
import hashlib
import importlib.util
import json
import multiprocessing as mp
import random
import sys
import time
from collections import Counter, defaultdict
from pathlib import Path
from typing import Any

import pyarrow as pa
import pyarrow.parquet as pq

EMBED = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(EMBED))
sys.path.insert(0, str(EMBED / "eval"))
import common  # noqa: E402

ISSUES = EMBED / "data" / "issues"
MINE_CACHE = ISSUES / "cache"
REPOS_JSON = ISSUES / "repos.json"
REPOS_DIR = Path("/home/bokroxy/.local/state/pi/embed-repos")  # bare clones from mining; durable, outside TMPDIR
CS_TRAIN = EMBED / "data" / "train.parquet"
CS_DOCS = EMBED / "data" / "docs.parquet"


def load_module(name: str, path: Path) -> Any:
    spec = importlib.util.spec_from_file_location(name, path)
    if spec is None or spec.loader is None:
        raise ImportError(f"cannot load {path}")
    module = importlib.util.module_from_spec(spec)
    sys.modules[name] = module
    spec.loader.exec_module(module)
    return module


mine: Any = load_module("mine_issues", ISSUES / "mine_issues.py")
bf: Any = mine.bf
build_data: Any = load_module("build_data", EMBED / "data" / "build_data.py")

import focus_eval  # pyright: ignore[reportMissingImports]  # noqa: E402

RET_K = 8  # retrieved same-repository negatives per query
MINED_CAP = 8  # mined same-file negatives kept per query before teacher scoring
CS_NEG_CAP = 8  # CornStack negatives per row
DEV_SMALL_REPOS = 2  # smoke: repositories per language


def log(msg: str) -> None:
    print(f"[prepare_data {time.strftime('%H:%M:%S')}] {msg}", flush=True)


def clone_dir(repo: str) -> Path:
    return REPOS_DIR / f"{mine.slug(repo)}.git"


def meta_of(repo: str) -> dict[str, Any]:
    path = MINE_CACHE / "meta" / f"{mine.slug(repo)}.json"
    return json.loads(path.read_text(encoding="utf-8")) if path.exists() else {}


def select_repos(mode: str, allow_partial: bool) -> tuple[list[dict], list[dict], dict[str, int]]:
    doc = json.loads(REPOS_JSON.read_text(encoding="utf-8"))
    train, dev_large = [], []
    pending = Counter()
    for entry in doc["repos"]:
        meta = meta_of(entry["repo"])
        done = meta.get("status") == "done" and meta.get("pinned_head")
        if entry.get("split") == "devlarge":
            holdout = MINE_CACHE / "holdout" / f"{mine.slug(entry['repo'])}.json.gz"
            if done and holdout.exists():
                dev_large.append(entry | {"pinned_head": meta["pinned_head"]})
            else:
                pending["devlarge"] += 1
        else:
            if done:
                train.append(entry | {"pinned_head": meta["pinned_head"]})
            else:
                pending["train"] += 1
    if mode == "full" and pending["train"] and not allow_partial:
        raise SystemExit(f"mining incomplete: {pending['train']} train repositories not done (use --allow-partial)")
    if mode == "smoke":
        def first_n(rows: list[dict]) -> list[dict]:
            out: list[dict] = []
            for lang in sorted({r["lang"] for r in rows}):
                out.extend(sorted((r for r in rows if r["lang"] == lang), key=lambda r: r["repo"])[:DEV_SMALL_REPOS])
            return out

        train = first_n(train)
        dev_large = first_n(dev_large)
    return train, dev_large, dict(pending)


def load_pairs(repos: list[dict]) -> list[dict]:
    rows: list[dict] = []
    for entry in repos:
        path = MINE_CACHE / "pairs" / f"{mine.slug(entry['repo'])}.jsonl.gz"
        if not path.exists():
            continue
        with gzip.open(path, "rt", encoding="utf-8") as fh:
            rows.extend(json.loads(line) for line in fh)
    return rows


def load_holdouts(repos: list[dict]) -> list[dict]:
    out = []
    for entry in repos:
        path = MINE_CACHE / "holdout" / f"{mine.slug(entry['repo'])}.json.gz"
        with gzip.open(path, "rt", encoding="utf-8") as fh:
            out.append(json.load(fh))
    return out


def decontam_train(rows: list[dict], workers: int) -> tuple[list[dict], Counter]:
    stats: Counter = Counter()
    if workers > 1 and len(rows) > 5000:
        results = mine.run_pool(mine.decontam_pairs_chunk, mine.chunked(rows, 400), workers)
    else:
        results = [mine.decontam_pairs_chunk(rows)]
    kept: list[dict] = []
    for chunk_rows, chunk_stats in results:
        kept.extend(chunk_rows)
        stats.update(chunk_stats)
    return kept, stats


def decontam_holdouts(holds: list[dict], workers: int) -> tuple[dict[str, list], Counter]:
    stats: Counter = Counter()
    queries = [q for h in holds for q in h["queries"]]
    qrels = [r for h in holds for r in h["qrels"]]
    corpus = [d for h in holds for d in h["corpus"]]

    def check_items(items: list[dict]) -> list[dict]:
        if workers > 1 and len(items) > 5000:
            pooled = mine.run_pool(mine.decontam_holdout_chunk, mine.chunked(items, 400), workers)
        else:
            pooled = [mine.decontam_holdout_chunk(items)]
        kept_items: list[dict] = []
        for chunk_items, chunk_stats in pooled:
            kept_items.extend(chunk_items)
            stats.update(chunk_stats)
        return kept_items

    kept_q = check_items([{"query": q["text"], **q} for q in queries])
    kept_q = [{k: v for k, v in q.items() if k != "query"} for q in kept_q]
    kept_ids = {q["_id"] for q in kept_q}
    kept_corpus = check_items([{"query": d["text"], **d} for d in corpus])
    kept_corpus = [{k: v for k, v in d.items() if k != "query"} for d in kept_corpus]
    corpus_ids = {d["_id"] for d in kept_corpus}
    kept_qrels = [r for r in qrels if r["query-id"] in kept_ids and r["corpus-id"] in corpus_ids]
    stats["devlarge_queries"] = len(kept_q)
    stats["devlarge_qrels"] = len(kept_qrels)
    stats["devlarge_corpus"] = len(kept_corpus)
    return {"queries": kept_q, "qrels": kept_qrels, "corpus": kept_corpus}, stats


def write_jsonl(path: Path, rows: list[dict]) -> None:
    with path.open("w", encoding="utf-8") as fh:
        for row in rows:
            fh.write(json.dumps(row, ensure_ascii=False, sort_keys=True) + "\n")


class DocTable:
    """Deduplicated text store; a document is identified by the SHA-256 of its text."""

    def __init__(self) -> None:
        self.ids: dict[str, int] = {}
        self.texts: list[str] = []
        self.repos: list[str] = []

    def add(self, text: str, repo: str) -> int:
        digest = hashlib.sha256(text.encode("utf-8")).hexdigest()
        found = self.ids.get(digest)
        if found is not None:
            return found
        self.ids[digest] = len(self.texts)
        self.texts.append(text)
        self.repos.append(repo)
        return len(self.texts) - 1


def retrieve_for_repo(job: dict[str, Any]) -> tuple[dict[str, dict[str, Any]], Counter]:
    """Worker: build the repository's symbol corpus at its pinned commit; resolve each query's positives there
    and retrieve BM25 negatives. Returns ({qid: {"pos": [pinned text or None per pos key], "ret": [texts]}}, stats).
    """
    repo = job["repo"]
    short = bf.repo_short(repo)
    bare = Path(job["dir"])
    pin = job["pin"]
    stats: Counter = Counter()
    corpus: dict[str, dict[str, Any]] = {}
    syms: list[Any] = []
    with bf.BlobReader(bare) as blobs:
        ctx = mine.RepoCtx(repo=repo, short=short, lang=job["lang"], dir=bare, blobs=blobs)
        listing = mine.git_text(bare, "ls-tree", "-r", "-l", pin)
        for line in listing.splitlines():
            meta, path = line.split("\t", 1)
            parts = meta.split()
            flang = mine.file_lang(path)
            if parts[1] != "blob" or flang is None or mine.is_test(path, flang):
                continue
            if parts[3] != "-" and int(parts[3]) > bf.MAX_FILE_BYTES:
                continue
            for sym in ctx.file_syms(pin, path) or []:
                did = bf.doc_id(short, sym.key)
                corpus[did] = {"_id": did, "text": bf.corpus_text(sym), "repo": repo}
                syms.append(sym)
    if not corpus:
        return {}, stats
    text_by_key = {s.key: bf.corpus_text(s) for s in syms}
    moved: dict[tuple[str, str, str], list[tuple[str, str, str]]] = {}
    for s in syms:
        moved.setdefault((s.kind, s.name, s.path.rsplit("/", 1)[-1]), []).append(s.key)

    qrows = [{"_id": q["qid"], "text": q["query"], "repo": repo} for q in job["queries"]]
    ranks = focus_eval.rank_bm25({repo: list(corpus.values())}, {repo: qrows}, top_k=job["top_k"])
    out: dict[str, dict[str, Any]] = {}
    for q in job["queries"]:
        pinned: list[str | None] = []
        resolved_keys: list[tuple[str, str, str]] = []
        for key, orig_text in zip(q["pos_keys"], q["pos_texts"], strict=True):
            mapped = bf.resolve_at_pin(tuple(key), text_by_key, moved)
            if mapped is None:
                stats["pos_unresolved"] += 1
                pinned.append(None)
                continue
            text = text_by_key[mapped]
            hit = mine.IDX.check(text) if mine.IDX is not None else None
            if hit is not None:
                stats["pos_pinned_decontam_hit"] += 1
                pinned.append(None)
                continue
            stats["pos_resolved"] += 1
            if text != orig_text:
                stats["pos_text_changed"] += 1
            pinned.append(text)
            resolved_keys.append(mapped)
        excl_ids = {bf.doc_id(short, k) for k in resolved_keys}
        excl_text = {t for t in pinned if t is not None}
        picks: list[str] = []
        for did in ranks.get(q["qid"], []):
            text = corpus[did]["text"]
            if did in excl_ids or text in excl_text:
                continue
            if mine.IDX is not None and mine.IDX.check(text) is not None:
                stats["ret_negative_decontam_removed"] += 1
                continue
            picks.append(text)
            if len(picks) >= job["k"]:
                break
        out[q["qid"]] = {"pos": pinned, "ret": picks}
    return out, stats


def group_train_rows(rows: list[dict], docs: DocTable) -> dict[tuple[str, int, str], dict[str, Any]]:
    """One group per (repo, issue, query text). Positives keep their mined key and text; they are resolved at the pin
    in build_issue_queries. Mined negatives are added to the document table here."""
    groups: dict[tuple[str, int, str], dict[str, Any]] = {}
    for row in rows:
        key = (row["repo"], int(row["issue"]), row["query"])
        g = groups.setdefault(
            key,
            {"repo": row["repo"], "lang": row["lang"], "query": row["query"], "pos_keys": [], "pos_texts": [], "mined": []},
        )
        pos_key = (row["path"], row["kind"], row["name"])
        if pos_key not in g["pos_keys"]:
            g["pos_keys"].append(pos_key)
            g["pos_texts"].append(row["pos_text"])
        for text in row["negatives"]:
            if text == row["pos_text"]:
                continue
            g["mined"].append(docs.add(text, row["repo"]))
    for g in groups.values():
        g["mined"] = list(dict.fromkeys(g["mined"]))
    return groups


def build_issue_queries(
    groups: dict[tuple[str, int, str], dict[str, Any]],
    repos_meta: dict[str, dict[str, Any]],
    docs: DocTable,
    workers: int,
    rng: random.Random,
) -> tuple[list[dict[str, Any]], Counter]:
    stats: Counter = Counter()
    candidates: list[dict[str, Any]] = []
    by_repo: dict[str, list[dict[str, Any]]] = defaultdict(list)
    for key in sorted(groups):
        g = groups[key]
        qid = str(len(candidates))
        mined = g["mined"]
        if len(mined) > MINED_CAP:
            mined = rng.sample(mined, MINED_CAP)
        q = {
            "qid": qid,
            "source": "issue",
            "repo": g["repo"],
            "lang": g["lang"],
            "query": g["query"],
            "pos_ids": [],
            "mined_ids": mined,
            "ret_ids": [],
            "pos_keys": g["pos_keys"],
            "pos_texts": g["pos_texts"],
        }
        candidates.append(q)
        by_repo[g["repo"]].append(q)
    stats["pos_keys_total"] = sum(len(q["pos_keys"]) for q in candidates)
    jobs = []
    for repo, qs in sorted(by_repo.items()):
        meta = repos_meta[repo]
        bare = clone_dir(repo)
        if not (bare / "HEAD").exists():
            stats["retrieval_no_clone_repos"] += 1
            continue
        jobs.append(
            {
                "repo": repo,
                "lang": qs[0]["lang"],
                "dir": str(bare),
                "pin": meta["pinned_head"],
                "top_k": RET_K * 4 + 8,
                "k": RET_K,
                "queries": [
                    {"qid": q["qid"], "query": q["query"], "pos_keys": q["pos_keys"], "pos_texts": q["pos_texts"]}
                    for q in qs
                ],
            }
        )
    stats["retrieval_repos"] = len(jobs)
    ctx = mp.get_context("fork")
    results: dict[str, dict[str, Any]] = {}
    if jobs:
        if workers > 1:
            with concurrent.futures.ProcessPoolExecutor(max_workers=workers, mp_context=ctx) as pool:
                outputs = list(pool.map(retrieve_for_repo, jobs))
        else:
            outputs = [retrieve_for_repo(job) for job in jobs]
        for res, res_stats in outputs:
            results.update(res)
            stats.update(res_stats)

    kept: list[dict[str, Any]] = []
    for q in candidates:
        res = results.get(q["qid"])
        if res is None:
            stats["drop_query_no_pinned_corpus"] += 1
            continue
        pinned_texts = [t for t in res["pos"] if t is not None]
        if not pinned_texts:
            stats["drop_query_no_resolved_positive"] += 1
            continue
        q["pos_texts"] = list(dict.fromkeys(pinned_texts))
        q["pos_ids"] = [docs.add(t, q["repo"]) for t in q["pos_texts"]]
        pos_set = set(q["pos_ids"])
        q["mined_ids"] = [m for m in q["mined_ids"] if m not in pos_set]
        q["ret_ids"] = [docs.add(t, q["repo"]) for t in res["ret"]]
        kept.append(q)
    stats["issue_queries_with_retrieved"] = sum(1 for q in kept if q["ret_ids"])
    return kept, stats


def build_cornstack(n_rows: int, docs: DocTable, rng: random.Random) -> tuple[list[dict[str, Any]], Counter]:
    stats: Counter = Counter()
    if n_rows <= 0:
        return [], stats
    tbl = pq.read_table(CS_TRAIN, columns=["lang", "query", "pos_doc_id", "pos_text", "cand_neg_ids", "doc_dropped"])
    picks = rng.sample(range(tbl.num_rows), min(n_rows, tbl.num_rows))
    sub = tbl.take(pa.array(sorted(picks)))
    needed: set[int] = set()
    langs = sub["lang"].to_pylist()
    queries_raw = sub["query"].to_pylist()
    pos_texts = sub["pos_text"].to_pylist()
    pos_doc_ids = sub["pos_doc_id"].to_pylist()
    cand_lists = sub["cand_neg_ids"].to_pylist()
    dropped = sub["doc_dropped"].to_pylist()
    for i, cands in enumerate(cand_lists):
        needed.update(int(c) for c in cands if int(c) != int(pos_doc_ids[i]))
    texts_by_id: dict[int, str] = {}
    if needed:
        dtbl = pq.read_table(CS_DOCS, columns=["doc_id", "text"])
        ids = dtbl["doc_id"].to_pylist()
        want = needed
        dtexts = dtbl["text"]
        for pos_i, did in enumerate(ids):
            if did in want:
                texts_by_id[did] = dtexts[pos_i].as_py()
    out: list[dict[str, Any]] = []
    for i in range(len(queries_raw)):
        negs = [int(c) for c in cand_lists[i] if int(c) != int(pos_doc_ids[i]) and int(c) in texts_by_id]
        negs = list(dict.fromkeys(negs))[:CS_NEG_CAP]
        pos = docs.add(pos_texts[i], f"cornstack/{langs[i]}")
        out.append(
            {
                "qid": f"cs{i}",
                "source": "cornstack",
                "repo": f"cornstack/{langs[i]}",
                "lang": langs[i],
                "query": queries_raw[i],
                "pos_ids": [pos],
                "mined_ids": [docs.add(texts_by_id[n], f"cornstack/{langs[i]}") for n in negs],
                "ret_ids": [],
                "doc_dropped": bool(dropped[i]),
            }
        )
    stats["cornstack_rows"] = len(out)
    stats["cornstack_rows_doc_dropped"] = sum(1 for r in out if r["doc_dropped"])
    return out, stats


def main() -> None:
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--mode", choices=["smoke", "full"], required=True)
    ap.add_argument("--out-dir", type=Path, required=True)
    ap.add_argument("--workers", type=int, default=4, help="decontam/retrieval workers; 8 ran out of RAM on a 31 GB host, 6 measured ~27.5 GB used at half scale")
    ap.add_argument("--cornstack-rows", type=int, default=0, help="CornStack rows sampled from data/train.parquet")
    ap.add_argument("--allow-partial", action="store_true", help="full mode: accept unfinished mining")
    ap.add_argument(
        "--train-subset-every", type=int, default=1,
        help="probe only: keep every Nth train repository (sorted); the pipeline never sets this",
    )
    ap.add_argument("--seed", type=int, default=20261210)
    args = ap.parse_args()
    common.harden_env(offline=True, cpu_only=True)
    t0 = time.monotonic()
    rng = random.Random(args.seed)
    args.out_dir.mkdir(parents=True, exist_ok=True)
    (args.out_dir / "devlarge").mkdir(exist_ok=True)

    train_repos, dev_repos, pending = select_repos(args.mode, args.allow_partial)
    if args.train_subset_every > 1:
        train_repos = train_repos[:: args.train_subset_every]
    log(f"repos: train={len(train_repos)} devlarge={len(dev_repos)} pending={pending}")
    missing_clones = [r["repo"] for r in train_repos if not (clone_dir(r["repo"]) / "HEAD").exists()]
    if args.mode == "full" and missing_clones:
        raise SystemExit(f"{len(missing_clones)} train repository clones missing under {REPOS_DIR}; restore them before a full run")
    repos_meta = {r["repo"]: r for r in train_repos}

    rows = load_pairs(train_repos)
    holds = load_holdouts(dev_repos)
    log(f"raw mined rows={len(rows)} holdout repos={len(holds)} missing clones={len(missing_clones)}")

    log("building decontamination index (MTEB(Code, v1), FocusBench dev, FocusBench test hashes, dev-large)")
    mine.IDX, idx_stats = build_data.build_decontam_index(
        args.workers,
        [c for h in holds for c in h["corpus"]],
        [{"text": q["text"]} for h in holds for q in h["queries"]],
    )
    log(f"index ready: {idx_stats}")
    kept_rows, row_stats = decontam_train(rows, args.workers)
    dev_data, hold_stats = decontam_holdouts(holds, args.workers)
    log(f"decontam: train kept {len(kept_rows)}/{len(rows)}; devlarge {hold_stats}")

    docs = DocTable()
    groups = group_train_rows(kept_rows, docs)
    queries, ret_stats = build_issue_queries(groups, repos_meta, docs, args.workers, rng)
    cs_queries, cs_stats = build_cornstack(args.cornstack_rows, docs, rng)
    all_queries = queries + cs_queries

    qtbl = pa.table(
        {
            "qid": pa.array([q["qid"] for q in all_queries], pa.string()),
            "source": pa.array([q["source"] for q in all_queries], pa.string()),
            "repo": pa.array([q["repo"] for q in all_queries], pa.string()),
            "lang": pa.array([q["lang"] for q in all_queries], pa.string()),
            "query": pa.array([q["query"] for q in all_queries], pa.string()),
            "pos_ids": pa.array([q["pos_ids"] for q in all_queries], pa.list_(pa.int32())),
            "mined_ids": pa.array([q["mined_ids"] for q in all_queries], pa.list_(pa.int32())),
            "ret_ids": pa.array([q["ret_ids"] for q in all_queries], pa.list_(pa.int32())),
        }
    )
    pq.write_table(qtbl, args.out_dir / "queries.parquet", compression="zstd")
    dtbl = pa.table(
        {
            "doc_id": pa.array(range(len(docs.texts)), pa.int32()),
            "repo": pa.array(docs.repos, pa.string()),
            "text": pa.array(docs.texts, pa.string()),
        }
    )
    pq.write_table(dtbl, args.out_dir / "docs.parquet", compression="zstd")

    write_jsonl(args.out_dir / "devlarge" / "queries.jsonl", dev_data["queries"])
    write_jsonl(args.out_dir / "devlarge" / "qrels.jsonl", dev_data["qrels"])
    write_jsonl(args.out_dir / "devlarge" / "corpus.jsonl", dev_data["corpus"])

    counts = Counter()
    counts["train_repos"] = len(train_repos)
    counts["train_subset_every"] = args.train_subset_every
    counts["devlarge_repos"] = len(dev_repos)
    counts.update({f"mining_pending_{k}": v for k, v in pending.items()})
    counts["raw_pairs"] = len(rows)
    counts["kept_pairs"] = len(kept_rows)
    counts.update({f"decontam_train_{k}": v for k, v in row_stats.items()})
    counts.update({f"decontam_devlarge_{k}": v for k, v in hold_stats.items()})
    counts["issue_queries"] = len(queries)
    counts["issue_positives"] = sum(len(q["pos_ids"]) for q in queries)
    counts["issue_mined_negatives"] = sum(len(q["mined_ids"]) for q in queries)
    counts["issue_retrieved_negatives"] = sum(len(q["ret_ids"]) for q in queries)
    counts["docs"] = len(docs.texts)
    counts.update(ret_stats)
    counts.update(cs_stats)
    stats_out = {
        "mode": args.mode,
        "generated": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
        "seconds": round(time.monotonic() - t0, 1),
        "ret_k": RET_K,
        "mined_cap": MINED_CAP,
        "cs_neg_cap": CS_NEG_CAP,
        "index": idx_stats,
        "counts": dict(sorted(counts.items())),
    }
    (args.out_dir / "stats.json").write_text(json.dumps(stats_out, indent=2, sort_keys=True) + "\n", encoding="utf-8")
    log(f"done in {time.monotonic() - t0:.0f}s: {dict(sorted(counts.items()))}")


if __name__ == "__main__":
    main()
