#!/usr/bin/env python3
"""Mine in-domain training pairs from GitHub issues and merged pull requests (run 2).

Stages (each resumable; GitHub responses and per-repository results are cached):

  select   Pick permissive, popular, non-fork Go, Python, TypeScript, JavaScript and Rust
           repositories with at least MIN_LINKED merged pull requests that close an issue of
           the same repository. Hold out about 10% of each language as "dev-large" repositories.
           Writes data/issues/repos.json.
  mine     Per repository: bare blobless clone, `git backfill` to a complete local history,
           GraphQL search of linked merged PRs, changed-symbol extraction with tree-sitter.
           Train repositories give (query, positive symbol, hard negatives) rows. Holdout
           repositories give FocusBench-style queries over the HEAD corpus.
  decontam Build the SHA-256 + MinHash index (build_data.py) over all 12 MTEB(Code, v1)
           corpora, FocusBench dev and FocusBench test (hash-only), then drop or edit every row
           that matches. Writes train.parquet and the devlarge_* files.

Usage (run from embed/ with .venv-ml; long runs are detached with systemd-run):
  mine_issues.py select
  mine_issues.py mine [--workers 6] [--repos owner/name,...] [--limit N]
  mine_issues.py decontam [--workers 8]

Query text, positive symbols and the symbol format come from bench/build_focusbench.py, so a
training query is built exactly like a FocusBench query. The test split is never opened here.
"""

from __future__ import annotations

import argparse
import concurrent.futures
import gzip
import hashlib
import importlib.util
import json
import multiprocessing as mp
import os
import posixpath
import re
import subprocess
import sys
import time
import traceback
from collections import Counter, OrderedDict
from dataclasses import dataclass, field
from datetime import UTC, datetime
from pathlib import Path
from typing import Any

HERE = Path(__file__).resolve().parent
EMBED = HERE.parents[1]


def load_module(name: str, path: Path) -> Any:
    spec = importlib.util.spec_from_file_location(name, path)
    if spec is None or spec.loader is None:
        raise ImportError(f"cannot load {path}")
    module = importlib.util.module_from_spec(spec)
    sys.modules[name] = module  # dataclasses look the module up while it executes
    spec.loader.exec_module(module)
    return module


bf: Any = load_module("build_focusbench", EMBED / "bench" / "build_focusbench.py")

# Types from the dynamically loaded build_focusbench module (typed loosely; see load_module).
Symbol = Any
FileDiff = Any
BlobReader = Any

REPOS_JSON = HERE / "repos.json"
CACHE = HERE / "cache"
REPO_ROOT_DEFAULT = Path("/home/bokroxy/.local/state/pi/embed-repos")  # durable; outside the pipeline TMPDIR

LANGS = ("go", "python", "typescript", "javascript", "rust")
LICENSES = (
    "mit",
    "apache-2.0",
    "bsd-2-clause",
    "bsd-3-clause",
    "isc",
    "unlicense",
    "mpl-2.0",
)
EXCLUDED = {
    "spf13/cobra",
    "pallets/click",
    "colinhacks/zod",
    "burntsushi/ripgrep",
    "charmbracelet/bubbletea",
    "encode/httpx",
    "honojs/hono",
    "clap-rs/clap",
}
MIN_STARS = 200
SIZE_CAP_KB = 200_000
PER_LANG_QUOTA = 150
MIN_LINKED = 50
HOLDOUT_FRACTION = 0.10
NEG_PER_POSITIVE = 30
SIBLING_FILES = 20
MAX_CHANGED_FILES = 40
MAX_DIFF_LINES = 6000
SEARCH_CHUNK = 20
FILE_CACHE_LIMIT = 1500

EXT_LANG = {
    ".go": "go",
    ".py": "python",
    ".rs": "rust",
    ".ts": "typescript",
    ".mts": "typescript",
    ".cts": "typescript",
    ".tsx": "typescript",
    ".js": "javascript",
    ".jsx": "javascript",
    ".mjs": "javascript",
    ".cjs": "javascript",
}
EXTRACTORS = {
    "go": bf.go_symbols,
    "python": bf.python_symbols,
    "rust": bf.rust_symbols,
    "typescript": bf.typescript_symbols,
    "javascript": bf.typescript_symbols,
}
JS_TEST_RE = re.compile(r"\.(test|spec|bench)\.[cm]?jsx?$")

SEARCH_PR_QUERY = """
query($q: String!, $after: String) {
  search(query: $q, type: ISSUE, first: 100, after: $after) {
    issueCount
    pageInfo { hasNextPage endCursor }
    nodes {
      ... on PullRequest {
        number
        title
        mergedAt
        changedFiles
        baseRefName
        commits { totalCount }
        mergeCommit { oid parents(first: 2) { totalCount nodes { oid } } }
        closingIssuesReferences(first: 5) {
          nodes { number title body repository { nameWithOwner } }
        }
      }
    }
  }
  rateLimit { cost remaining resetAt }
}
"""


def now_iso() -> str:
    return datetime.now(UTC).isoformat(timespec="seconds")


def slug(repo: str) -> str:
    owner, name = repo.split("/")
    return f"{owner}__{name}"


def read_json(path: Path) -> Any:
    try:
        return json.loads(path.read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError) as exc:
        raise RuntimeError(f"cannot read {path}: {exc}") from exc


def write_json(path: Path, data: Any) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    tmp = path.with_suffix(path.suffix + ".tmp")
    tmp.write_text(
        json.dumps(data, indent=2, sort_keys=True, ensure_ascii=False) + "\n",
        encoding="utf-8",
    )
    tmp.replace(path)


def load_repos() -> list[dict]:
    return read_json(REPOS_JSON)["repos"]


# --------------------------------------------------------------------------- GitHub


def gql(query: str, **variables: str) -> dict | None:
    """Run a GraphQL query through gh; sleep through the hourly point budget."""
    cmd = ["gh", "api", "graphql", "-f", f"query={query}"]
    for key, value in variables.items():
        cmd += ["-F", f"{key}={value}"]
    last_error = "no attempt made"
    for attempt in range(8):
        res = subprocess.run(cmd, capture_output=True, text=True, check=False)
        last_error = (res.stderr or res.stdout).strip()[:300]
        if res.returncode == 0:
            try:
                data = json.loads(res.stdout)
            except json.JSONDecodeError:
                data = None
                last_error = f"invalid JSON: {res.stdout[:200]}"
            if data is not None and data.get("errors"):
                last_error = f"GraphQL errors: {str(data['errors'])[:300]}"
                data = None
            if data is not None and data.get("data") is not None:
                limit = data["data"].get("rateLimit")
                if limit and limit["remaining"] < 150:
                    reset = datetime.fromisoformat(limit["resetAt"])
                    wait = max(30.0, (reset - datetime.now(UTC)).total_seconds() + 10)
                    print(
                        f"  graphql budget low ({limit['remaining']}); sleeping {wait:.0f}s",
                        file=sys.stderr,
                        flush=True,
                    )
                    time.sleep(min(wait, 3700))
                return data
        time.sleep(15 * (attempt + 1))
    print(f"  graphql failed after retries: {last_error}", file=sys.stderr, flush=True)
    return None


def search_pages(repo: str, query_suffix: str, cache_dir: Path, tag: str) -> list[dict]:
    """All linked merged PR nodes matching one search slice, cached page by page."""
    cache_dir.mkdir(parents=True, exist_ok=True)
    query = f"repo:{repo} is:pr is:merged linked:issue{query_suffix}"
    nodes: list[dict] = []
    after: str | None = None
    page = 0
    while True:
        page_file = cache_dir / f"{tag}-page-{page:04d}.json"
        if page_file.exists():
            data = read_json(page_file)
        else:
            variables = {"q": query}
            if after:
                variables["after"] = after
            data = gql(SEARCH_PR_QUERY, **variables)
            if data is None:
                raise RuntimeError(f"search failed for {repo} {tag} page {page}")
            write_json(page_file, data)
        search = data["data"]["search"]
        nodes.extend(n for n in search["nodes"] if n and "number" in n)
        if not search["pageInfo"]["hasNextPage"]:
            break
        after = search["pageInfo"]["endCursor"]
        page += 1
    return nodes


def fetch_linked_prs(repo: str) -> list[dict]:
    """Linked merged PRs of one repository. Slices by merge year above 1,000 results."""
    cache_dir = CACHE / "graphql" / slug(repo)
    count_file = cache_dir / "issue-count.json"
    if count_file.exists():
        total = read_json(count_file)["issueCount"]
    else:
        data = gql(SEARCH_PR_QUERY, q=f"repo:{repo} is:pr is:merged linked:issue")
        if data is None:
            raise RuntimeError(f"count failed for {repo}")
        total = data["data"]["search"]["issueCount"]
        cache_dir.mkdir(parents=True, exist_ok=True)
        write_json(count_file, {"issueCount": total})
    if total <= 1000:
        return search_pages(repo, "", cache_dir, "all")
    nodes: list[dict] = []
    for year in range(2008, datetime.now(UTC).year + 1):
        nodes.extend(
            search_pages(
                repo, f" merged:{year}-01-01..{year}-12-31", cache_dir, f"y{year}"
            )
        )
    return nodes


def count_linked_batch(repos: list[str]) -> dict[str, int]:
    fields = []
    for i, repo in enumerate(repos):
        fields.append(
            f'r{i}: search(query: "repo:{repo} is:pr is:merged linked:issue", '
            f"type: ISSUE, first: 1) {{ issueCount }}"
        )
    query = "query { " + " ".join(fields) + " rateLimit { remaining resetAt } }"
    data = gql(query)
    if data is None:
        raise RuntimeError("count batch failed")
    out: dict[str, int] = {}
    for i, repo in enumerate(repos):
        node = data["data"].get(f"r{i}")
        out[repo] = int(node["issueCount"]) if node else 0
    return out


# --------------------------------------------------------------------------- select


def cmd_select(_args: argparse.Namespace) -> None:
    search_dir = CACHE / "search"
    search_dir.mkdir(parents=True, exist_ok=True)
    pool: dict[str, dict] = {}
    star_tiers = [(">=1000", "1000+"), (f"{MIN_STARS}..999", f"{MIN_STARS}-999")]
    for lang in LANGS:
        for lic in LICENSES:
            for stars, tag in star_tiers:
                out = search_dir / f"{lang}__{lic}__{tag}.json"
                if not out.exists():
                    cmd = [
                        "gh",
                        "search",
                        "repos",
                        "--language",
                        lang,
                        "--license",
                        lic,
                        "--stars",
                        stars,
                        "--archived=false",
                        "--include-forks=false",
                        "--visibility=public",
                        "--limit",
                        "1000",
                        "--json",
                        "fullName,language,license,stargazersCount,size,defaultBranch,isFork,isArchived",
                    ]
                    res = subprocess.run(
                        cmd, capture_output=True, text=True, check=False
                    )
                    if res.returncode != 0:
                        raise RuntimeError(f"gh search failed: {res.stderr.strip()}")
                    out.write_text(res.stdout, encoding="utf-8")
                for r in read_json(out):
                    name = r["fullName"]
                    if (
                        name.lower() in EXCLUDED
                        or r.get("isFork")
                        or r.get("isArchived")
                    ):
                        continue
                    if (r.get("license") or {}).get("key") not in LICENSES:
                        continue
                    if (r.get("language") or "").lower() != lang:
                        continue
                    if r["size"] > SIZE_CAP_KB or r["stargazersCount"] < MIN_STARS:
                        continue
                    pool.setdefault(
                        name,
                        {
                            "repo": name,
                            "lang": lang,
                            "license": r["license"]["key"],
                            "stars": r["stargazersCount"],
                            "size_kb": r["size"],
                            "default_branch": r.get("defaultBranch"),
                        },
                    )
    print(f"candidate pool after filters: {len(pool)}", flush=True)

    counts_file = CACHE / "select-counts.json"
    counts: dict[str, int] = read_json(counts_file) if counts_file.exists() else {}
    accepted: list[dict] = []
    for lang in LANGS:
        cands = sorted(
            (c for c in pool.values() if c["lang"] == lang),
            key=lambda c: (-c["stars"], c["repo"]),
        )
        got = 0
        for i in range(0, len(cands), SEARCH_CHUNK):
            if got >= PER_LANG_QUOTA:
                break
            chunk = [
                c["repo"]
                for c in cands[i : i + SEARCH_CHUNK]
                if c["repo"] not in counts
            ]
            if chunk:
                counts.update(count_linked_batch(chunk))
                write_json(counts_file, counts)
            for c in cands[i : i + SEARCH_CHUNK]:
                c["linked_merged_prs"] = counts[c["repo"]]
                if c["linked_merged_prs"] >= MIN_LINKED and got < PER_LANG_QUOTA:
                    accepted.append(c)
                    got += 1
        print(f"  {lang}: pool {len(cands)}, accepted {got}", flush=True)

    for lang in LANGS:
        group = sorted(
            (c for c in accepted if c["lang"] == lang),
            key=lambda c: hashlib.sha256(c["repo"].encode()).hexdigest(),
        )
        n_hold = max(1, round(HOLDOUT_FRACTION * len(group)))
        for idx, c in enumerate(group):
            c["split"] = "devlarge" if idx < n_hold else "train"
    accepted.sort(key=lambda c: (LANGS.index(c["lang"]), -c["stars"], c["repo"]))
    for c in accepted:
        c.setdefault("pinned_head", None)
        c.setdefault("status", "pending")
    doc = {
        "generated": now_iso(),
        "criteria": {
            "licenses": list(LICENSES),
            "min_stars": MIN_STARS,
            "size_cap_kb": SIZE_CAP_KB,
            "per_language_quota": PER_LANG_QUOTA,
            "min_linked_merged_prs": MIN_LINKED,
            "holdout_fraction": HOLDOUT_FRACTION,
            "excluded": sorted(EXCLUDED),
            "source": "gh search repos + GraphQL search(linked:issue) counts",
        },
        "repos": accepted,
    }
    write_json(REPOS_JSON, doc)
    print(f"wrote {REPOS_JSON}: {len(accepted)} repos", flush=True)


# --------------------------------------------------------------------------- symbols


def file_lang(path: str) -> str | None:
    if path.endswith(".d.ts"):
        return None
    lang = EXT_LANG.get(os.path.splitext(path)[1].lower())
    if lang is None or any(part in bf.SKIP_DIRS for part in path.split("/")[:-1]):
        return None
    return lang


def is_test(path: str, lang: str) -> bool:
    if bf.is_test_path(path, "typescript" if lang == "javascript" else lang):
        return True
    return lang == "javascript" and JS_TEST_RE.search(path.lower()) is not None


def extract(lang: str, path: str, src: bytes) -> list[Symbol]:
    try:
        parser = bf.get_ts_parser(lang, path)
        root = parser.parse(src).root_node
        syms = EXTRACTORS[lang](path, src, root)
    except (RuntimeError, ValueError, KeyError):
        return []
    best: dict[tuple[str, str, str], Symbol] = {}
    for sym in syms:
        cur = best.get(sym.key)
        if cur is None or (sym.end - sym.start) > (cur.end - cur.start):
            best[sym.key] = sym
    return [s for s in best.values() if not s.in_test_scope]


def git_text(repo_dir: Path, *args: str, check: bool = True) -> str:
    """Run git and decode stdout leniently: some diffs contain non-UTF-8 bytes."""
    res = subprocess.run(
        ["git", "-C", str(repo_dir), *args], capture_output=True, check=False
    )
    if check and res.returncode != 0:
        raise RuntimeError(
            f"git {' '.join(args)} failed: {res.stderr.decode(errors='replace')}"
        )
    return res.stdout.decode("utf-8", errors="replace")


@dataclass
class FileSyms:
    syms: list[Symbol]
    commit: str
    path: str


@dataclass
class Positive:
    sym: Symbol
    at: str  # "parent" (symbol before the PR) or "merge" (symbol introduced by the PR)
    file: FileSyms
    negatives: list[tuple[tuple[str, str, str], str]] = field(default_factory=list)


@dataclass
class RepoCtx:
    repo: str
    short: str
    lang: str
    dir: Path
    blobs: BlobReader
    file_cache: OrderedDict = field(default_factory=OrderedDict)
    ls_cache: dict = field(default_factory=dict)

    def file_syms(self, commit: str, path: str) -> list[Symbol] | None:
        key = (commit, path)
        if key in self.file_cache:
            self.file_cache.move_to_end(key)
            return self.file_cache[key]
        lang = file_lang(path)
        if lang is None or is_test(path, lang):
            return None
        src = self.blobs.read(f"{commit}:{path}")
        if src is None or len(src) > bf.MAX_FILE_BYTES:
            return None
        syms = extract(lang, path, src)
        self.file_cache[key] = syms
        if len(self.file_cache) > FILE_CACHE_LIMIT:
            self.file_cache.popitem(last=False)
        return syms

    def siblings(self, commit: str, directory: str) -> list[str]:
        key = (commit, directory)
        if key not in self.ls_cache:
            spec = f"{commit}:{directory}" if directory else commit
            res = git_text(self.dir, "ls-tree", "--name-only", spec, check=False)
            names = sorted(res.split("\n")) if res.strip() else []
            paths = [
                posixpath.join(directory, n) if directory else n for n in names if n
            ]
            self.ls_cache[key] = paths
        return self.ls_cache[key]


def build_negatives(
    ctx: RepoCtx,
    key: tuple[str, str, str],
    pos: Positive,
    excluded: set[tuple[str, str, str]],
) -> list[tuple[tuple[str, str, str], str]]:
    same = [s for s in pos.file.syms if s.key not in excluded and s.key != key]
    same.sort(key=lambda s: abs(s.start - pos.sym.start))
    out = [(s.key, bf.corpus_text(s)) for s in same[:NEG_PER_POSITIVE]]
    if len(out) >= NEG_PER_POSITIVE:
        return out
    directory = posixpath.dirname(pos.file.path)
    seen_files = 0
    for path in ctx.siblings(pos.file.commit, directory):
        if path == pos.file.path or seen_files >= SIBLING_FILES:
            continue
        syms = ctx.file_syms(pos.file.commit, path)
        if not syms:
            continue
        seen_files += 1
        for s in syms:
            if s.key in excluded:
                continue
            out.append((s.key, bf.corpus_text(s)))
            if len(out) >= NEG_PER_POSITIVE:
                return out
    return out


def merge_files(
    ctx: RepoCtx, base: str, merge: str, fd: FileDiff, lang: str
) -> tuple[FileSyms | None, FileSyms | None, set, set]:
    """Old and new symbols of one changed file, and the keys the PR changed on each side."""
    old_syms: list[Symbol] = []
    if fd.old_path is not None:
        old_syms = list(ctx.file_syms(base, fd.old_path) or [])
    new_syms: list[Symbol] = []
    if fd.new_path is not None:
        new_syms = list(ctx.file_syms(merge, fd.new_path) or [])
    old_keys: set[tuple[str, str, str]] = set()
    for lo, hi, insertion in fd.old_ranges:
        if insertion:
            hit = bf.innermost(old_syms, lo, hi)
            if hit is not None:
                old_keys.add(hit.key)
            continue
        for row in range(lo, hi + 1):
            hit = bf.innermost(old_syms, row, row)
            if hit is not None:
                old_keys.add(hit.key)
    before = {(fd.new_path, s.kind, s.name) for s in old_syms}
    new_keys: set[tuple[str, str, str]] = set()
    for lo, hi in fd.new_ranges:
        for row in range(lo, hi + 1):
            hit = bf.innermost(new_syms, row, row)
            if hit is not None and hit.key not in before:
                new_keys.add(hit.key)
    old_file = FileSyms(old_syms, base, fd.old_path) if fd.old_path else None
    new_file = FileSyms(new_syms, merge, fd.new_path) if fd.new_path else None
    return old_file, new_file, old_keys, new_keys


def pr_positives(
    ctx: RepoCtx, node: dict, with_negatives: bool
) -> tuple[dict | None, str]:
    """Changed symbols of one PR, keyed by symbol key, or the reason the PR was dropped.

    choose_base requires the merge commit to be an ancestor of the pinned HEAD, which is the
    FocusBench rule; the name of the base branch is not checked.
    """
    if node["changedFiles"] > MAX_CHANGED_FILES:
        return None, "too_many_files"
    base, why = bf.choose_base(ctx.dir, node)
    if base is None:
        return None, why
    merge = node["mergeCommit"]["oid"]
    diff = git_text(
        ctx.dir, "diff", "-U0", "-M", "--no-ext-diff", "--no-color", base, merge
    )
    if diff.count("\n") > MAX_DIFF_LINES:
        return None, "diff_too_large"
    positives: dict[tuple[str, str, str], Positive] = {}
    for fd in bf.parse_diff(diff):
        path = fd.new_path or fd.old_path
        if path is None:
            continue
        lang = file_lang(path)
        if lang is None or is_test(path, lang):
            continue
        old_file, new_file, old_keys, new_keys = merge_files(ctx, base, merge, fd, lang)
        if old_file is None and new_file is None:
            return None, "blob_missing"
        if old_file is not None:
            for key in old_keys:
                sym = next((s for s in old_file.syms if s.key == key), None)
                if sym is not None:
                    positives.setdefault(key, Positive(sym, "parent", old_file))
        if new_file is not None:
            for key in new_keys:
                sym = next((s for s in new_file.syms if s.key == key), None)
                if sym is not None:
                    positives.setdefault(key, Positive(sym, "merge", new_file))
        if len(positives) > bf.MAX_SYMBOLS:
            return None, "symbol_count_gt3"
    if not bf.MIN_SYMBOLS <= len(positives) <= bf.MAX_SYMBOLS:
        return None, "symbol_count_0" if not positives else "symbol_count_gt3"
    if with_negatives:
        excluded = set(positives)
        for key, pos in positives.items():
            pos.negatives = build_negatives(ctx, key, pos, excluded)
    return positives, "ok"


def issue_from_node(node: dict, repo: str) -> list[dict]:
    return [
        i
        for i in node["closingIssuesReferences"]["nodes"]
        if i["repository"]["nameWithOwner"].lower() == repo.lower()
    ]


# --------------------------------------------------------------------------- per repository


@dataclass
class IssueAcc:
    issue: dict
    prs: list[int] = field(default_factory=list)
    positives: dict[tuple[str, str, str], Positive] = field(default_factory=dict)


def collect_issues(
    ctx: RepoCtx, nodes: list[dict], with_negatives: bool, stats: Counter
) -> dict[int, IssueAcc]:
    issues: dict[int, IssueAcc] = {}
    for node in nodes:
        linked = issue_from_node(node, ctx.repo)
        stats["prs_total"] += 1
        if not linked:
            stats["drop_pr_no_same_repo_issue"] += 1
            continue
        stats["prs_linked_same_repo_issue"] += 1
        try:
            positives, why = pr_positives(ctx, node, with_negatives)
        except (UnicodeDecodeError, RuntimeError, ValueError):
            stats["drop_pr_git_error"] += 1
            continue
        if positives is None:
            stats[f"drop_pr_{why}"] += 1
            continue
        stats["prs_with_1_to_3_symbols"] += 1
        for iss in linked:
            acc = issues.setdefault(iss["number"], IssueAcc(issue=iss))
            acc.prs.append(node["number"])
            for key, pos in positives.items():
                acc.positives.setdefault(key, pos)
    return issues


def fetch_nodes_cached(repo: str) -> list[dict]:
    return fetch_linked_prs(repo)


def mine_train(ctx: RepoCtx, issues: dict[int, IssueAcc], stats: Counter) -> list[dict]:
    rows: list[dict] = []
    seen_text: set[str] = set()
    for num in sorted(issues):
        acc = issues[num]
        keys = set(acc.positives)
        if len(keys) > bf.MAX_SYMBOLS:
            stats["drop_issue_union_gt3"] += 1
            continue
        text, source = bf.build_query(acc.issue, keys)
        if len(text.split()) < bf.MIN_QUERY_WORDS:
            stats["drop_issue_query_too_short"] += 1
            continue
        norm = text.lower()
        if norm in seen_text:
            stats["drop_issue_duplicate_text"] += 1
            continue
        seen_text.add(norm)
        stats[f"query_source_{source}"] += 1
        for key in sorted(keys):
            pos = acc.positives[key]
            negs = [t for k, t in pos.negatives if k not in keys]
            rows.append(
                {
                    "repo": ctx.repo,
                    "lang": file_lang(key[0]) or ctx.lang,
                    "issue": num,
                    "prs": sorted(set(acc.prs)),
                    "query": text,
                    "query_source": source,
                    "n_targets": len(keys),
                    "path": key[0],
                    "kind": key[1],
                    "name": key[2],
                    "pos_at": pos.at,
                    "pos_text": bf.corpus_text(pos.sym),
                    "pos_doc": pos.sym.doc,
                    "pos_has_doc": bool(pos.sym.doc),
                    "negatives": negs,
                }
            )
    stats["pairs"] = len(rows)
    stats["queries"] = len({(r["issue"]) for r in rows})
    return rows


def mine_holdout(ctx: RepoCtx, issues: dict[int, IssueAcc], stats: Counter) -> dict:
    """FocusBench protocol: corpus = every supported symbol at HEAD, qrels resolved at HEAD."""
    listing = git_text(ctx.dir, "ls-tree", "-r", "-l", "HEAD")
    corpus: list[Symbol] = []
    for line in listing.splitlines():
        meta, path = line.split("\t", 1)
        parts = meta.split()
        lang = file_lang(path)
        if parts[1] != "blob" or lang is None or is_test(path, lang):
            continue
        if parts[3] != "-" and int(parts[3]) > bf.MAX_FILE_BYTES:
            continue
        syms = ctx.file_syms("HEAD", path)
        if syms:
            corpus.extend(syms)
    corpus_by_key = {s.key: s for s in corpus}
    moved: dict[tuple[str, str, str], list[tuple[str, str, str]]] = {}
    for s in corpus:
        moved.setdefault((s.kind, s.name, s.path.rsplit("/", 1)[-1]), []).append(s.key)
    queries, qrels = [], []
    seen_text: set[str] = set()
    for num in sorted(issues):
        acc = issues[num]
        keys = set(acc.positives)
        if len(keys) > bf.MAX_SYMBOLS:
            stats["drop_issue_union_gt3"] += 1
            continue
        live = set()
        for key in keys:
            mapped = bf.resolve_at_pin(key, corpus_by_key, moved)
            if mapped is not None:
                live.add(mapped)
        if not live:
            stats["drop_issue_targets_gone_at_head"] += 1
            continue
        text, source = bf.build_query(acc.issue, keys)
        if len(text.split()) < bf.MIN_QUERY_WORDS:
            stats["drop_issue_query_too_short"] += 1
            continue
        if text.lower() in seen_text:
            stats["drop_issue_duplicate_text"] += 1
            continue
        seen_text.add(text.lower())
        qid = f"{ctx.short}-issue{num}"
        queries.append(
            {
                "_id": qid,
                "text": text,
                "repo": ctx.repo,
                "issue": num,
                "prs": sorted(set(acc.prs)),
                "source": source,
            }
        )
        for key in sorted(live):
            qrels.append(
                {"query-id": qid, "corpus-id": bf.doc_id(ctx.short, key), "score": 1}
            )
    docs = [
        {
            "_id": bf.doc_id(ctx.short, s.key),
            "title": "",
            "text": bf.corpus_text(s),
            "repo": ctx.repo,
            "path": s.path,
            "kind": s.kind,
            "name": s.name,
            "has_doc": bool(s.doc),
        }
        for s in sorted(corpus, key=lambda s: (s.path, s.start, s.kind, s.name))
    ]
    stats["queries"] = len(queries)
    stats["qrels"] = len(qrels)
    stats["corpus_symbols"] = len(docs)
    return {"queries": queries, "qrels": qrels, "corpus": docs}


def ensure_clone(repo: str, repo_root: Path, meta: dict) -> Path:
    """Blobless bare clone of the default branch, then a full local history via backfill."""
    repo_root.mkdir(parents=True, exist_ok=True)
    base_dir = repo_root / f"{slug(repo)}.git"
    if not (base_dir / "HEAD").exists():
        subprocess.run(
            [
                "git",
                "clone",
                "--bare",
                "--filter=blob:none",
                "--single-branch",
                "--no-tags",
                f"https://github.com/{repo}.git",
                str(base_dir),
            ],
            check=True,
            capture_output=True,
            text=True,
            timeout=3600,
            env={**os.environ, "GIT_TERMINAL_PROMPT": "0"},
        )
    if not meta.get("backfilled"):
        subprocess.run(
            ["git", "-C", str(base_dir), "backfill"],
            check=True,
            capture_output=True,
            text=True,
            timeout=7200,
            env={**os.environ, "GIT_TERMINAL_PROMPT": "0"},
        )
        meta["backfilled"] = True
    return base_dir


def mine_repo(entry: dict, repo_root: Path) -> dict:
    """Process one repository and write its outputs. Runs in a worker process."""
    repo = entry["repo"]
    key = slug(repo)
    meta_file = CACHE / "meta" / f"{key}.json"
    meta = read_json(meta_file) if meta_file.exists() else {}
    stats: Counter = Counter()
    t0 = time.monotonic()
    try:
        repo_dir = ensure_clone(repo, repo_root, meta)
        pin = bf.git(repo_dir, "rev-parse", "HEAD").strip()
        default_branch = bf.git(repo_dir, "symbolic-ref", "--short", "HEAD").strip()
        meta.update({"pinned_head": pin, "default_branch": default_branch})
        nodes = fetch_nodes_cached(repo)
        stats["search_nodes"] = len(nodes)
        with bf.BlobReader(repo_dir) as blobs:
            ctx = RepoCtx(
                repo=repo,
                short=bf.repo_short(repo),
                lang=entry["lang"],
                dir=repo_dir,
                blobs=blobs,
            )
            train = entry.get("split") != "devlarge"
            issues = collect_issues(ctx, nodes, train, stats)
            stats["issues_with_same_repo_prs"] = len(issues)
            if train:
                rows = mine_train(ctx, issues, stats)
                out = CACHE / "pairs" / f"{key}.jsonl.gz"
                out.parent.mkdir(parents=True, exist_ok=True)
                with gzip.open(
                    out.with_suffix(".tmp.gz"), "wt", encoding="utf-8"
                ) as fh:
                    for row in rows:
                        fh.write(json.dumps(row, ensure_ascii=False) + "\n")
                out.with_suffix(".tmp.gz").replace(out)
            else:
                holdout = mine_holdout(ctx, issues, stats)
                out = CACHE / "holdout" / f"{key}.json.gz"
                out.parent.mkdir(parents=True, exist_ok=True)
                with gzip.open(
                    out.with_suffix(".tmp.gz"), "wt", encoding="utf-8"
                ) as fh:
                    json.dump(holdout, fh, ensure_ascii=False)
                out.with_suffix(".tmp.gz").replace(out)
        meta.pop("error", None)  # a retry that succeeds drops the earlier failure
        meta.pop("traceback", None)
        meta.update(
            {
                "status": "done",
                "stats": dict(stats),
                "seconds": round(time.monotonic() - t0, 1),
                "finished": now_iso(),
            }
        )
    except Exception as exc:  # noqa: BLE001 - record and continue with the next repository
        meta.update(
            {
                "status": "error",
                "error": f"{type(exc).__name__}: {exc}",
                "traceback": traceback.format_exc()[-2000:],
                "stats": dict(stats),
                "seconds": round(time.monotonic() - t0, 1),
                "finished": now_iso(),
            }
        )
    meta_file.parent.mkdir(parents=True, exist_ok=True)
    write_json(meta_file, meta)
    return {"repo": repo, "status": meta["status"], "stats": dict(stats)}


def sync_repos_json() -> None:
    """Copy each repository's pinned HEAD, default branch and mining status into repos.json."""
    doc = read_json(REPOS_JSON)
    for entry in doc["repos"]:
        meta_file = CACHE / "meta" / f"{slug(entry['repo'])}.json"
        if not meta_file.exists():
            continue
        meta = read_json(meta_file)
        entry["pinned_head"] = meta.get("pinned_head")
        entry["default_branch"] = meta.get("default_branch")
        entry["status"] = meta.get("status", "pending")
    doc["synced"] = now_iso()
    write_json(REPOS_JSON, doc)


def cmd_mine(args: argparse.Namespace) -> None:
    try:
        mine_todo(args)
    finally:
        sync_repos_json()


def mine_todo(args: argparse.Namespace) -> None:
    repo_root = Path(os.environ.get("REPOS_DIR", REPO_ROOT_DEFAULT))
    wanted = (
        {r.strip() for r in args.repos.split(",") if r.strip()} if args.repos else None
    )
    todo = []
    for entry in load_repos():
        if wanted is not None and entry["repo"] not in wanted:
            continue
        meta_file = CACHE / "meta" / f"{slug(entry['repo'])}.json"
        if (
            meta_file.exists()
            and read_json(meta_file).get("status") == "done"
            and not args.force
        ):
            continue
        todo.append(entry)
    if args.limit:
        todo = todo[: args.limit]
    print(
        f"[{now_iso()}] mining {len(todo)} repositories with {args.workers} workers",
        flush=True,
    )
    done = 0
    with concurrent.futures.ProcessPoolExecutor(max_workers=args.workers) as pool:
        futures = {pool.submit(mine_repo, e, repo_root): e["repo"] for e in todo}
        for fut in concurrent.futures.as_completed(futures):
            done += 1
            try:
                res = fut.result()
            except Exception as exc:  # noqa: BLE001
                print(
                    f"[{done}/{len(todo)}] {futures[fut]}: worker failed {exc}",
                    flush=True,
                )
                continue
            s = res["stats"]
            print(
                f"[{done}/{len(todo)}] {res['repo']}: {res['status']} "
                f"pairs={s.get('pairs', 0)} queries={s.get('queries', 0)} "
                f"prs_linked={s.get('prs_linked_same_repo_issue', 0)}",
                flush=True,
            )
    print(f"[{now_iso()}] mine finished", flush=True)


# --------------------------------------------------------------------------- decontam

IDX: Any = None
SRC_NAME = {1: "mteb", 2: "focusbench_dev", 3: "focusbench_test", 4: "devlarge"}
DEVLARGE_SOURCE = 4  # the holdout check must not match dev-large against its own corpus (source 4)


def decontam_pairs_chunk(rows: list[dict]) -> tuple[list[dict], Counter]:
    stats: Counter = Counter()
    out: list[dict] = []
    if IDX is None:
        raise RuntimeError("decontamination index not built")
    for row in rows:
        hit = IDX.check(row["query"])
        if hit is not None:
            stats[f"drop_query_{SRC_NAME[hit[0]]}_{hit[1]}"] += 1
            continue
        hit = IDX.check(row["pos_text"])
        if hit is not None:
            stats[f"drop_positive_{SRC_NAME[hit[0]]}_{hit[1]}"] += 1
            continue
        kept = []
        for text in row["negatives"]:
            hit = IDX.check(text)
            if hit is not None:
                stats[f"negative_removed_{SRC_NAME[hit[0]]}_{hit[1]}"] += 1
            else:
                kept.append(text)
        row["negatives"] = kept
        out.append(row)
    return out, stats


def decontam_holdout_chunk(items: list[dict]) -> tuple[list[dict], Counter]:
    stats: Counter = Counter()
    out: list[dict] = []
    if IDX is None:
        raise RuntimeError("decontamination index not built")
    for item in items:
        hit = IDX.check(item["query"], ignore_source=DEVLARGE_SOURCE)
        if hit is not None:
            stats[f"drop_{SRC_NAME[hit[0]]}_{hit[1]}"] += 1
            continue
        out.append(item)
    return out, stats


def chunked(items: list, size: int) -> list[list]:
    return [items[i : i + size] for i in range(0, len(items), size)]


def load_pairs() -> list[dict]:
    rows: list[dict] = []
    for path in sorted((CACHE / "pairs").glob("*.jsonl.gz")):
        try:
            with gzip.open(path, "rt", encoding="utf-8") as fh:
                rows.extend(json.loads(line) for line in fh)
        except (OSError, json.JSONDecodeError) as exc:
            raise RuntimeError(f"cannot read {path}: {exc}") from exc
    return rows


def load_holdouts() -> list[dict]:
    out: list[dict] = []
    for path in sorted((CACHE / "holdout").glob("*.json.gz")):
        try:
            with gzip.open(path, "rt", encoding="utf-8") as fh:
                out.append(json.load(fh))
        except (OSError, json.JSONDecodeError) as exc:
            raise RuntimeError(f"cannot read {path}: {exc}") from exc
    return out


def run_pool(func: Any, chunks: list[list], workers: int) -> list[tuple[list, Counter]]:
    ctx = mp.get_context("fork")
    with concurrent.futures.ProcessPoolExecutor(
        max_workers=workers, mp_context=ctx
    ) as pool:
        return list(pool.map(func, chunks))


def cmd_decontam(args: argparse.Namespace) -> None:
    global IDX
    build_data = load_module("build_data", EMBED / "data" / "build_data.py")
    t0 = time.monotonic()
    holds = load_holdouts()
    devlarge_corpus = [d for h in holds for d in h["corpus"]]
    devlarge_queries = [{"text": q["text"]} for h in holds for q in h["queries"]]
    IDX, idx_stats = build_data.build_decontam_index(args.workers, devlarge_corpus, devlarge_queries)
    print(f"index ready: {idx_stats}", flush=True)

    rows = load_pairs()
    raw_rows = len(rows)
    results = run_pool(decontam_pairs_chunk, chunked(rows, 400), args.workers)
    kept: list[dict] = []
    stats: Counter = Counter({"raw_pairs": raw_rows})
    for chunk_rows, chunk_stats in results:
        kept.extend(chunk_rows)
        stats.update(chunk_stats)
    kept.sort(key=lambda r: (r["repo"], r["issue"], r["path"], r["name"]))
    stats["kept_pairs"] = len(kept)
    stats["kept_queries"] = len({(r["repo"], r["issue"]) for r in kept})
    write_train(kept)

    queries = [q for h in holds for q in h["queries"]]
    qrels = [r for h in holds for r in h["qrels"]]
    corpus = [d for h in holds for d in h["corpus"]]
    # Holdout queries carry their text under "text"; the decontam chunk reads "query" (as corpus items are wrapped).
    hits_q = run_pool(
        decontam_holdout_chunk,
        [[{"query": q["text"], **q} for q in c] for c in chunked(queries, 400)],
        args.workers,
    )
    kept_q_ids: set[str] = set()
    kept_queries: list[dict] = []
    for chunk_items, chunk_stats in hits_q:
        kept_queries.extend({k: v for k, v in item.items() if k != "query"} for item in chunk_items)
        stats.update({f"devlarge_queries_{k}": v for k, v in chunk_stats.items()})
    kept_q_ids = {q["_id"] for q in kept_queries}
    kept_qrels = [r for r in qrels if r["query-id"] in kept_q_ids]
    corpus_hits = run_pool(
        decontam_holdout_chunk,
        [[{"query": d["text"], **d} for d in c] for c in chunked(corpus, 400)],
        args.workers,
    )
    pos_ids = {r["corpus-id"] for r in kept_qrels}
    corpus_kept = []
    for chunk_items, chunk_stats in corpus_hits:
        corpus_kept.extend(
            {k: v for k, v in item.items() if k != "query"} for item in chunk_items
        )
        stats.update({f"devlarge_corpus_{k}": v for k, v in chunk_stats.items()})
    corpus_ids = {d["_id"] for d in corpus_kept}
    kept_qrels = [r for r in kept_qrels if r["corpus-id"] in corpus_ids]
    write_jsonl(HERE / "devlarge_queries.jsonl", kept_queries)
    write_jsonl(HERE / "devlarge_qrels.jsonl", kept_qrels)
    write_jsonl(HERE / "devlarge_corpus.jsonl", corpus_kept)
    stats["devlarge_queries"] = len(kept_queries)
    stats["devlarge_qrels"] = len(kept_qrels)
    stats["devlarge_corpus"] = len(corpus_kept)
    stats["devlarge_positive_docs_present"] = len(pos_ids & corpus_ids)
    write_json(
        HERE / "stats.json",
        {
            "generated": now_iso(),
            "index": idx_stats,
            "counts": dict(sorted(stats.items())),
            "seconds": round(time.monotonic() - t0, 1),
        },
    )
    print(
        f"decontam done in {time.monotonic() - t0:.0f}s: {dict(sorted(stats.items()))}",
        flush=True,
    )


def write_train(rows: list[dict]) -> None:
    import pyarrow as pa
    import pyarrow.parquet as pq

    schema = pa.schema(
        [
            ("repo", pa.string()),
            ("lang", pa.string()),
            ("issue", pa.int64()),
            ("prs", pa.list_(pa.int64())),
            ("query", pa.string()),
            ("query_source", pa.string()),
            ("n_targets", pa.int64()),
            ("path", pa.string()),
            ("kind", pa.string()),
            ("name", pa.string()),
            ("pos_at", pa.string()),
            ("pos_text", pa.string()),
            ("pos_doc", pa.string()),
            ("pos_has_doc", pa.bool_()),
            # large types: the negative texts exceed 2 GiB in one Arrow chunk (plain list<string> cannot be read back).
            ("negatives", pa.large_list(pa.large_string())),
        ]
    )
    table = pa.Table.from_pylist(rows, schema=schema)
    pq.write_table(table, HERE / "train.parquet", compression="zstd")


def write_jsonl(path: Path, rows: list[dict]) -> None:
    with path.open("w", encoding="utf-8") as fh:
        for row in rows:
            fh.write(json.dumps(row, ensure_ascii=False, sort_keys=True) + "\n")


def main() -> None:
    ap = argparse.ArgumentParser(
        description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter
    )
    sub = ap.add_subparsers(dest="cmd", required=True)
    sub.add_parser("select")
    m = sub.add_parser("mine")
    m.add_argument("--workers", type=int, default=6)
    m.add_argument("--repos", default="")
    m.add_argument("--limit", type=int, default=0)
    m.add_argument("--force", action="store_true")
    d = sub.add_parser("decontam")
    d.add_argument("--workers", type=int, default=8)
    args = ap.parse_args()
    if args.cmd == "select":
        cmd_select(args)
    elif args.cmd == "mine":
        cmd_mine(args)
    else:
        cmd_decontam(args)


if __name__ == "__main__":
    main()
