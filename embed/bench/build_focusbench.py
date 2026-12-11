#!/usr/bin/env python3
"""Build FocusBench: natural-language issue queries over repository symbols.

Stages (rerunnable; GitHub responses are cached, so a rerun is deterministic):

  fetch  List merged pull requests and the issues they close (GitHub GraphQL via gh),
         caching every raw response page.
  build  Resolve the symbols each PR changed with tree-sitter, build the corpus of every
         symbol at the pinned commit, and write corpus.jsonl, queries.jsonl, qrels.jsonl.

Usage:
  build_focusbench.py fetch --split dev|test|all
  build_focusbench.py build --split dev|test|all

Tree-sitter (tree-sitter-language-pack) stands in for LSP textDocument/documentSymbol.
No ML model is used. Test-split queries are never printed; only counts are reported.
"""

from __future__ import annotations

import argparse
import hashlib
import json
import re
import subprocess
import sys
import time
from collections import Counter, defaultdict
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any

EMBED = Path(__file__).resolve().parents[1]
SHARE = Path.home() / ".local/share/webtile-focusbench"

SPLITS = {
    "dev": {
        "manifest": EMBED / "bench/repos-dev.json",
        "repos": EMBED / "data/focusbench/repos",
        "cache": EMBED / "data/focusbench/cache",
        "out": EMBED / "bench/focusbench-dev",
    },
    "test": {
        "manifest": SHARE / "repos-test.json",
        "repos": SHARE / "test-repos",
        "cache": SHARE / "cache",
        "out": SHARE / "focusbench-test",
    },
}
TEST_SHA_FILE = EMBED / "bench/focusbench-test.sha256"

BODY_LINES = 40
MIN_SYMBOLS = 1
MAX_SYMBOLS = 3
MIN_QUERY_WORDS = 3
TITLE_SHORT_WORDS = 5
MAX_FILE_BYTES = 1_000_000

LANG_EXTS = {
    "go": (".go",),
    "python": (".py",),
    "typescript": (".ts", ".tsx", ".mts", ".cts"),
    "rust": (".rs",),
}
SKIP_DIRS = {"node_modules", "vendor", "third_party", "dist", "build", "target", ".git", ".github"}
TEST_DIRS = {
    "test", "tests", "testing", "__tests__", "testdata", "test_data", "fixtures", "__fixtures__",
    "__snapshots__", "e2e", "bench", "benches", "benchmark", "benchmarks", "examples", "example",
    "docs", "doc", "playground", "sandbox",
}

PR_QUERY = """
query($owner: String!, $name: String!, $after: String) {
  repository(owner: $owner, name: $name) {
    pullRequests(states: MERGED, first: 100, after: $after,
                 orderBy: {field: CREATED_AT, direction: ASC}) {
      totalCount
      pageInfo { hasNextPage endCursor }
      nodes {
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


# --------------------------------------------------------------------------- helpers


def read_json(path: Path) -> dict:
    try:
        return json.loads(path.read_text())
    except (OSError, json.JSONDecodeError) as exc:
        raise RuntimeError(f"cannot read JSON from {path}: {exc}") from exc


def load_manifest(split: str) -> list[dict]:
    return read_json(SPLITS[split]["manifest"])["repos"]


def repo_short(repo: str) -> str:
    return repo.split("/")[1]


def git(repo_dir: Path, *args: str, check: bool = True) -> str:
    res = subprocess.run(
        ["git", "-C", str(repo_dir), *args], capture_output=True, text=True, check=False
    )
    if check and res.returncode != 0:
        raise RuntimeError(f"git {' '.join(args)} failed: {res.stderr.strip()}")
    return res.stdout


class BlobReader:
    """Read many blobs through one `git cat-file --batch` process."""

    def __init__(self, repo_dir: Path) -> None:
        self.proc = subprocess.Popen(
            ["git", "-C", str(repo_dir), "cat-file", "--batch"],
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
        )

    def read(self, spec: str) -> bytes | None:
        assert self.proc.stdin is not None and self.proc.stdout is not None
        self.proc.stdin.write(spec.encode() + b"\n")
        self.proc.stdin.flush()
        header = self.proc.stdout.readline().decode().split()
        if len(header) < 3 or header[1] != "blob":
            return None
        size = int(header[2])
        data = self.proc.stdout.read(size)
        self.proc.stdout.read(1)
        return data

    def close(self) -> None:
        if self.proc.stdin:
            self.proc.stdin.close()
        self.proc.wait()

    def __enter__(self) -> BlobReader:
        return self

    def __exit__(self, exc_type: object, exc_value: object, traceback: object) -> None:
        self.close()


def is_lang_file(path: str, lang: str) -> bool:
    if not path.endswith(LANG_EXTS[lang]) or path.endswith(".d.ts"):
        return False
    parts = path.split("/")
    return not any(p in SKIP_DIRS for p in parts[:-1])


def is_test_path(path: str, lang: str) -> bool:
    parts = path.lower().split("/")
    name = parts[-1]
    if any(p in TEST_DIRS for p in parts[:-1]):
        return True
    if lang == "go":
        return name.endswith("_test.go")
    if lang == "python":
        return name.startswith("test_") or name.endswith("_test.py") or name == "conftest.py"
    if lang == "typescript":
        return re.search(r"\.(test|spec|bench|test-d)\.[cm]?tsx?$", name) is not None
    if lang == "rust":
        return name in {"tests.rs", "test.rs"} or name.endswith(("_test.rs", "_tests.rs"))
    return False


# --------------------------------------------------------------------------- fetch


def fetch_repo(repo: str, cache_dir: Path) -> list[dict]:
    owner, name = repo.split("/")
    rdir = cache_dir / f"{owner}__{name}"
    rdir.mkdir(parents=True, exist_ok=True)
    nodes: list[dict] = []
    after: str | None = None
    page = 0
    while True:
        page_file = rdir / f"prs-page-{page:04d}.json"
        if page_file.exists():
            data = read_json(page_file)
        else:
            cmd = ["gh", "api", "graphql", "-f", f"query={PR_QUERY}", "-F", f"owner={owner}",
                   "-F", f"name={name}"]
            if after:
                cmd += ["-F", f"after={after}"]
            data = None
            for attempt in range(5):
                res = subprocess.run(cmd, capture_output=True, text=True, check=False)
                if res.returncode == 0:
                    try:
                        data = json.loads(res.stdout)
                    except json.JSONDecodeError:
                        data = None
                    if data is not None and "errors" not in data:
                        break
                print(f"  retry {attempt + 1}: {res.stderr.strip()[:200]}", file=sys.stderr)
                time.sleep(10 * (attempt + 1))
            if data is None or "errors" in data:
                raise RuntimeError(f"GraphQL failed for {repo} page {page}")
            page_file.write_text(json.dumps(data))
            rl = data["data"]["rateLimit"]
            if rl["remaining"] < 200:
                print(f"  rate limit low ({rl['remaining']}), sleeping 300 s", file=sys.stderr)
                time.sleep(300)
            time.sleep(0.5)
        prs = data["data"]["repository"]["pullRequests"]
        nodes.extend(prs["nodes"])
        if not prs["pageInfo"]["hasNextPage"]:
            break
        after = prs["pageInfo"]["endCursor"]
        page += 1
    return nodes


def cmd_fetch(split: str) -> None:
    cfg = SPLITS[split]
    for entry in load_manifest(split):
        nodes = fetch_repo(entry["repo"], cfg["cache"])
        linked = sum(1 for n in nodes if n["closingIssuesReferences"]["nodes"])
        short = repo_short(entry["repo"])
        print(f"[{split}] {short}: merged PRs {len(nodes)}, linked to issues {linked}")


# --------------------------------------------------------------------------- symbols


@dataclass
class Symbol:
    path: str
    kind: str
    name: str  # qualified name, e.g. Command.Execute or Foo::new
    start: int  # 0-based first row (includes decorators / export keyword)
    end: int  # 0-based last row, inclusive
    signature: str
    doc: str
    body: str
    in_test_scope: bool = False

    @property
    def key(self) -> tuple[str, str, str]:
        return (self.path, self.kind, self.name)


_PARSERS: dict[str, Any] = {}


def get_ts_parser(lang: str, path: str) -> Any:
    import tree_sitter  # pyright: ignore[reportMissingImports]
    from tree_sitter_language_pack import get_language  # pyright: ignore[reportMissingImports]

    ts_name = lang
    if lang == "typescript" and path.endswith(".tsx"):
        ts_name = "tsx"
    if ts_name not in _PARSERS:
        _PARSERS[ts_name] = tree_sitter.Parser(get_language(ts_name))
    return _PARSERS[ts_name]


def text_of(src: bytes, node) -> str:
    return src[node.start_byte:node.end_byte].decode("utf-8", errors="replace")


def first_lines(text: str, n: int) -> str:
    return "\n".join(text.splitlines()[:n])


def collapse(text: str, limit: int = 400) -> str:
    out = re.sub(r"\s+", " ", text).strip()
    return out[:limit]


def preceding_comments(node, src: bytes, accept) -> str:
    """Contiguous comment siblings directly above `node` (attributes may sit between)."""
    lines: list[str] = []
    cur = node.prev_sibling
    expect_row = node.start_point[0]
    while cur is not None:
        if cur.type in ("attribute_item", "decorator") and cur.end_point[0] >= expect_row - 1:
            expect_row = cur.start_point[0]
            cur = cur.prev_sibling
            continue
        if "comment" not in cur.type or cur.end_point[0] < expect_row - 1:
            break
        t = text_of(src, cur)
        if not accept(t):
            break
        lines.insert(0, t)
        expect_row = cur.start_point[0]
        cur = cur.prev_sibling
    return "\n".join(lines)


def split_sig_body(src: bytes, node, body_node, sig_start: int | None) -> tuple[str, str]:
    start = node.start_byte if sig_start is None else sig_start
    if body_node is None:
        lines = src[start:node.end_byte].decode("utf-8", errors="replace").strip().splitlines()
        return collapse(lines[0] if lines else ""), "\n".join(lines[1:])
    sig = src[start:body_node.start_byte].decode("utf-8", errors="replace")
    return collapse(sig.rstrip().rstrip(":{").rstrip()), text_of(src, body_node)


def make_symbol(path, kind, name, span_node, node, body_node, src, doc, test_scope=False,
                sig_start: int | None = None):
    sig, body = split_sig_body(src, node, body_node, sig_start)
    return Symbol(
        path=path, kind=kind, name=name, start=span_node.start_point[0],
        end=span_node.end_point[0], signature=sig, doc=doc.strip(),
        body=first_lines(body, BODY_LINES), in_test_scope=test_scope,
    )


# --- Go


def _go_receiver_type(src: bytes, recv) -> str:
    t = text_of(src, recv).strip("()")
    t = t.split()[-1] if t.split() else t
    t = t.lstrip("*")
    return re.sub(r"\[.*\]$", "", t)


def go_symbols(path: str, src: bytes, root) -> list[Symbol]:
    out: list[Symbol] = []

    def go_doc(n):
        return preceding_comments(n, src, lambda t: t.startswith(("//", "/*")))

    for child in root.named_children:
        if child.type == "function_declaration":
            name = text_of(src, child.child_by_field_name("name"))
            out.append(make_symbol(path, "function", name, child, child,
                                   child.child_by_field_name("body"), src, go_doc(child)))
        elif child.type == "method_declaration":
            name = text_of(src, child.child_by_field_name("name"))
            recv = _go_receiver_type(src, child.child_by_field_name("receiver"))
            out.append(make_symbol(path, "method", f"{recv}.{name}", child, child,
                                   child.child_by_field_name("body"), src, go_doc(child)))
        elif child.type == "type_declaration":
            specs = [c for c in child.named_children if c.type in ("type_spec", "type_alias")]
            for spec in specs:
                name = text_of(src, spec.child_by_field_name("name"))
                tnode = spec.child_by_field_name("type")
                ttype = tnode.type if tnode is not None else ""
                kind = {"struct_type": "struct", "interface_type": "interface"}.get(ttype, "type")
                span = child if len(specs) == 1 else spec
                doc = go_doc(child) if len(specs) == 1 else go_doc(spec)
                body_node = None
                if tnode is not None and ttype in ("struct_type", "interface_type"):
                    body_node = next((c for c in tnode.named_children
                                      if c.type in ("field_declaration_list",)), None)
                    if ttype == "interface_type":
                        body_node = None
                out.append(make_symbol(path, kind, name, span, spec, body_node, src, doc))
    return out


# --- Python


def _py_docstring(src: bytes, body) -> tuple[str, int]:
    """Return (docstring, number of leading body rows it occupies)."""
    if body is None or not body.named_children:
        return "", 0
    first = body.named_children[0]
    is_doc = first.type == "docstring" or (
        first.type == "expression_statement" and first.named_children
        and first.named_children[0].type == "string")
    if is_doc:
        rows = first.end_point[0] - body.start_point[0] + 1
        return text_of(src, first), rows
    return "", 0


def python_symbols(path: str, src: bytes, root) -> list[Symbol]:
    out: list[Symbol] = []

    def visit(container, prefix: str, in_class: bool):
        for child in container.named_children:
            span = child
            node = child
            if child.type == "decorated_definition":
                node = child.child_by_field_name("definition")
                if node is None:
                    continue
            if node.type == "function_definition":
                name = text_of(src, node.child_by_field_name("name"))
                body = node.child_by_field_name("body")
                doc, skip = _py_docstring(src, body)
                sym = make_symbol(path, "method" if in_class else "function",
                                  f"{prefix}{name}", span, node, body, src, doc)
                if skip:
                    sym.body = first_lines("\n".join(text_of(src, body).splitlines()[skip:]),
                                           BODY_LINES)
                out.append(sym)
            elif node.type == "class_definition":
                name = text_of(src, node.child_by_field_name("name"))
                body = node.child_by_field_name("body")
                doc, skip = _py_docstring(src, body)
                sym = make_symbol(path, "class", f"{prefix}{name}", span, node, body, src, doc)
                if skip:
                    sym.body = first_lines("\n".join(text_of(src, body).splitlines()[skip:]),
                                           BODY_LINES)
                out.append(sym)
                if body is not None:
                    visit(body, f"{prefix}{name}.", True)
            elif node.type in ("if_statement", "try_statement") and not in_class and not prefix:
                # Module-level conditional definitions (e.g. version or platform switches).
                for block in node.named_children:
                    if block.type == "block":
                        visit(block, prefix, in_class)
                    elif block.type in ("else_clause", "elif_clause", "except_clause",
                                        "finally_clause"):
                        for b in block.named_children:
                            if b.type == "block":
                                visit(b, prefix, in_class)

    visit(root, "", False)
    return out


# --- TypeScript


TS_FUNC_VALUES = {"arrow_function", "function_expression", "function", "generator_function"}


def typescript_symbols(path: str, src: bytes, root) -> list[Symbol]:
    out: list[Symbol] = []

    def ts_doc(n):
        return preceding_comments(n, src, lambda t: t.startswith("/**"))

    def visit(container, prefix: str):
        for child in container.named_children:
            span = child
            node = child
            if child.type == "export_statement":
                node = child.child_by_field_name("declaration")
                if node is None:
                    node = next((c for c in child.named_children if c.type not in (
                        "comment", "decorator")), None)
                if node is None:
                    continue
            if node.type == "ambient_declaration":
                inner = next((c for c in node.named_children if c.type != "comment"), None)
                if inner is None:
                    continue
                node = inner
            doc = ts_doc(span)
            t = node.type
            if t in ("function_declaration", "generator_function_declaration",
                     "function_signature"):
                name_node = node.child_by_field_name("name")
                if name_node is None:
                    continue
                out.append(make_symbol(path, "function", prefix + text_of(src, name_node), span,
                                       node, node.child_by_field_name("body"), src, doc))
            elif t in ("class_declaration", "abstract_class_declaration"):
                name_node = node.child_by_field_name("name")
                if name_node is None:
                    continue
                cname = prefix + text_of(src, name_node)
                body = node.child_by_field_name("body")
                out.append(make_symbol(path, "class", cname, span, node, body, src, doc))
                if body is not None:
                    for m in body.named_children:
                        mn = m.child_by_field_name("name")
                        if mn is None:
                            continue
                        if m.type in ("method_definition", "abstract_method_signature",
                                      "method_signature"):
                            out.append(make_symbol(
                                path, "method", f"{cname}.{text_of(src, mn)}", m, m,
                                m.child_by_field_name("body"), src, ts_doc(m)))
                        elif m.type == "public_field_definition":
                            val = m.child_by_field_name("value")
                            if val is not None and val.type in TS_FUNC_VALUES:
                                out.append(make_symbol(
                                    path, "method", f"{cname}.{text_of(src, mn)}", m, m,
                                    val.child_by_field_name("body"), src, ts_doc(m)))
            elif t == "interface_declaration":
                name_node = node.child_by_field_name("name")
                out.append(make_symbol(path, "interface", prefix + text_of(src, name_node), span,
                                       node, node.child_by_field_name("body"), src, doc))
            elif t == "type_alias_declaration":
                name_node = node.child_by_field_name("name")
                out.append(make_symbol(path, "type", prefix + text_of(src, name_node), span, node,
                                       None, src, doc))
            elif t == "enum_declaration":
                name_node = node.child_by_field_name("name")
                out.append(make_symbol(path, "enum", prefix + text_of(src, name_node), span, node,
                                       node.child_by_field_name("body"), src, doc))
            elif t in ("lexical_declaration", "variable_declaration"):
                decls = [d for d in node.named_children if d.type == "variable_declarator"]
                for d in decls:
                    name_node = d.child_by_field_name("name")
                    if name_node is None or name_node.type != "identifier":
                        continue
                    val = d.child_by_field_name("value")
                    is_fn = val is not None and val.type in TS_FUNC_VALUES
                    body = val.child_by_field_name("body") if val is not None and is_fn else None
                    s = span if len(decls) == 1 else d
                    out.append(make_symbol(path, "function" if is_fn else "variable",
                                           prefix + text_of(src, name_node), s, d, body, src, doc))
            elif t in ("internal_module", "module"):
                name_node = node.child_by_field_name("name")
                body = node.child_by_field_name("body")
                if name_node is not None and body is not None:
                    visit(body, f"{prefix}{text_of(src, name_node)}.")

    visit(root, "")
    return out


# --- Rust


CFG_TEST_RE = re.compile(r"cfg\s*\(\s*test\s*\)")


def _rust_is_cfg_test(node, src: bytes) -> bool:
    attrs = node.child_by_field_name("attributes")
    if attrs is not None and any(
            c.type == "attribute_item" and CFG_TEST_RE.search(text_of(src, c))
            for c in attrs.named_children):
        return True
    cur = node.prev_sibling
    while cur is not None and cur.type in ("attribute_item", "line_comment", "block_comment"):
        if cur.type == "attribute_item" and CFG_TEST_RE.search(text_of(src, cur)):
            return True
        cur = cur.prev_sibling
    return False


def _rust_strip_generics(t: str) -> str:
    depth = 0
    out = []
    for ch in t:
        if ch == "<":
            depth += 1
        elif ch == ">":
            depth -= 1
        elif depth == 0:
            out.append(ch)
    return re.sub(r"\s+", " ", "".join(out)).strip()


def rust_symbols(path: str, src: bytes, root) -> list[Symbol]:
    out: list[Symbol] = []

    def rs_doc(n) -> tuple[str, int | None]:
        attrs = n.child_by_field_name("attributes")
        if attrs is not None:
            docs = [text_of(src, c) for c in attrs.named_children if "doc_comment" in c.type]
            return "\n".join(docs), attrs.end_byte
        return preceding_comments(n, src, lambda t: t.startswith(("///", "/**"))), None

    def add(kind, qual, node, body, ts):
        doc, sig_start = rs_doc(node)
        out.append(make_symbol(path, kind, qual, node, node, body, src, doc, ts, sig_start))

    def visit(container, prefix: str, owner: str | None, test_scope: bool):
        for node in container.named_children:
            t = node.type
            ts = test_scope or _rust_is_cfg_test(node, src)
            if t in ("function_item", "function_signature_item"):
                name = text_of(src, node.child_by_field_name("name"))
                kind = "method" if owner else "function"
                qual = f"{owner}::{name}" if owner else f"{prefix}{name}"
                add(kind, qual, node, node.child_by_field_name("body"), ts)
            elif t in ("struct_item", "union_item", "enum_item", "type_item", "trait_item",
                       "macro_definition"):
                name_node = node.child_by_field_name("name")
                if name_node is None:
                    continue
                name = prefix + text_of(src, name_node)
                kind = {"struct_item": "struct", "union_item": "struct", "enum_item": "enum",
                        "type_item": "type", "trait_item": "interface",
                        "macro_definition": "macro"}[t]
                body = node.child_by_field_name("body")
                if t == "macro_definition":
                    body = None
                add(kind, name, node, body, ts)
                if t == "trait_item" and body is not None:
                    visit(body, prefix, name, ts)
            elif t == "impl_item":
                type_node = node.child_by_field_name("type")
                if type_node is None:
                    continue
                tname = _rust_strip_generics(text_of(src, type_node))
                trait_node = node.child_by_field_name("trait")
                if trait_node is not None:
                    iname = f"{_rust_strip_generics(text_of(src, trait_node))} for {tname}"
                else:
                    iname = tname
                body = node.child_by_field_name("body")
                add("impl", prefix + iname, node, body, ts)
                if body is not None:
                    visit(body, prefix, prefix + iname, ts)
            elif t == "mod_item":
                body = node.child_by_field_name("body")
                name = text_of(src, node.child_by_field_name("name"))
                if body is not None:
                    visit(body, f"{prefix}{name}::", None, ts or name == "tests")

    visit(root, "", None, False)
    return out


EXTRACTORS = {
    "go": go_symbols,
    "python": python_symbols,
    "typescript": typescript_symbols,
    "rust": rust_symbols,
}


def extract_symbols(lang: str, path: str, src: bytes) -> list[Symbol]:
    parser = get_ts_parser(lang, path)
    tree = parser.parse(src)
    syms = EXTRACTORS[lang](path, src, tree.root_node)
    # Deduplicate (overloads, conditional definitions): keep the widest span per key.
    best: dict[tuple[str, str, str], Symbol] = {}
    for s in syms:
        cur = best.get(s.key)
        if cur is None or (s.end - s.start) > (cur.end - cur.start):
            best[s.key] = s
    return list(best.values())


def innermost(symbols: list[Symbol], lo: int, hi: int) -> Symbol | None:
    """Innermost symbol whose span contains rows lo..hi (0-based, inclusive)."""
    best = None
    for s in symbols:
        if s.start > lo or s.end < hi:
            continue
        if best is None or s.end - s.start < best.end - best.start:
            best = s
    return best


# --------------------------------------------------------------------------- diff mapping


HUNK_RE = re.compile(r"^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@")


@dataclass
class FileDiff:
    old_path: str | None
    new_path: str | None
    # 0-based rows, inclusive; the flag marks a pure insertion between the two rows.
    old_ranges: list[tuple[int, int, bool]] = field(default_factory=list)
    new_ranges: list[tuple[int, int]] = field(default_factory=list)


def parse_diff(text: str) -> list[FileDiff]:
    files: list[FileDiff] = []
    cur: FileDiff | None = None
    for line in text.splitlines():
        if line.startswith("diff --git "):
            cur = FileDiff(None, None)
            files.append(cur)
        elif cur is None:
            continue
        elif line.startswith("--- "):
            p = line[4:].strip()
            cur.old_path = None if p == "/dev/null" else p[2:]
        elif line.startswith("+++ "):
            p = line[4:].strip()
            cur.new_path = None if p == "/dev/null" else p[2:]
        elif line.startswith("@@"):
            m = HUNK_RE.match(line)
            if not m:
                continue
            ostart, olen = int(m.group(1)), int(m.group(2) or "1")
            nstart, nlen = int(m.group(3)), int(m.group(4) or "1")
            if olen > 0:
                cur.old_ranges.append((ostart - 1, ostart + olen - 2, False))
            else:
                # Pure insertion after old line `ostart`: rows ostart-1 and ostart must be inside.
                cur.old_ranges.append((max(ostart - 1, 0), ostart, True))
            if nlen > 0:
                cur.new_ranges.append((nstart - 1, nstart + nlen - 2))
    return files


def git_ok(repo_dir: Path, *args: str) -> bool:
    res = subprocess.run(["git", "-C", str(repo_dir), *args], capture_output=True, check=False)
    return res.returncode == 0


def choose_base(repo_dir: Path, pr: dict) -> tuple[str | None, str]:
    mc = pr.get("mergeCommit")
    if not mc:
        return None, "no_merge_commit"
    oid = mc["oid"]
    if not git_ok(repo_dir, "cat-file", "-e", f"{oid}^{{commit}}"):
        return None, "merge_commit_missing"
    if not git_ok(repo_dir, "merge-base", "--is-ancestor", oid, "HEAD"):
        return None, "not_ancestor_of_pin"
    if mc["parents"]["totalCount"] >= 2:
        return mc["parents"]["nodes"][0]["oid"], "ok"
    n = pr["commits"]["totalCount"]
    want = pr["changedFiles"]
    candidates = [1] if n <= 1 else [1, n]
    for k in candidates:
        base = git(repo_dir, "rev-parse", f"{oid}~{k}", check=False).strip()
        if not base:
            continue
        names = git(repo_dir, "diff", "--name-only", "--no-renames", base, oid).splitlines()
        if len(names) == want:
            return base, "ok"
    if n <= 1:
        return git(repo_dir, "rev-parse", f"{oid}~1").strip(), "ok"
    return None, "ambiguous_base"


def pr_changed_symbols(repo_dir: Path, lang: str, base: str, merge: str,
                       blobs: BlobReader) -> tuple[set[tuple[str, str, str]], str]:
    diff = git(repo_dir, "diff", "-U0", "-M", "--no-ext-diff", "--no-color", base, merge)
    keys: set[tuple[str, str, str]] = set()
    for fd in parse_diff(diff):
        path_for_filter = fd.new_path or fd.old_path
        if path_for_filter is None or not is_lang_file(path_for_filter, lang):
            continue
        if is_test_path(path_for_filter, lang):
            continue
        old_syms: list[Symbol] = []
        if fd.old_path is not None:
            src = blobs.read(f"{base}:{fd.old_path}")
            if src is None:
                return set(), "blob_missing"
            old_syms = [s for s in extract_symbols(lang, fd.old_path, src) if not s.in_test_scope]
            for lo, hi, insertion in fd.old_ranges:
                if insertion:
                    s = innermost(old_syms, lo, hi)
                    if s is not None:
                        keys.add(s.key)
                    continue
                # Attribute every changed row to its innermost enclosing symbol.
                for row in range(lo, hi + 1):
                    s = innermost(old_syms, row, row)
                    if s is not None:
                        keys.add(s.key)
        if fd.new_path is not None:
            src = blobs.read(f"{merge}:{fd.new_path}")
            if src is None:
                return set(), "blob_missing"
            old_keys = {(fd.new_path, s.kind, s.name) for s in old_syms}
            new_syms = [s for s in extract_symbols(lang, fd.new_path, src) if not s.in_test_scope]
            for lo, hi in fd.new_ranges:
                for row in range(lo, hi + 1):
                    s = innermost(new_syms, row, row)
                    if s is not None and s.key not in old_keys:
                        keys.add(s.key)  # symbol introduced by the PR
    return keys, "ok"


# --------------------------------------------------------------------------- query text


URL_RE = re.compile(r"https?://\S+")
MD_LINK_RE = re.compile(r"!?\[([^\]]*)\]\([^)]*\)")
ISSUE_NUM_RE = re.compile(r"(?:\b[\w.-]+/[\w.-]+)?#\d+\b|\bGH-\d+\b", re.IGNORECASE)
BRACKET_TAG_RE = re.compile(r"^\s*(?:\[[^\]]{1,30}\]\s*)+")
PLAIN_WORD_RE = re.compile(r"^[a-z]+$")


def first_sentence(body: str | None) -> str:
    if not body:
        return ""
    text = re.sub(r"<!--.*?-->", " ", body, flags=re.DOTALL)
    text = re.sub(r"```.*?```", " ", text, flags=re.DOTALL)
    text = re.sub(r"<[^>]+>", " ", text)
    paras: list[str] = []
    buf: list[str] = []
    for raw in text.splitlines():
        line = raw.strip()
        skip = (
            not line or line.startswith(("#", ">", "|", "- [", "* [", "```"))
            or re.fullmatch(r"\**[^*]{0,60}\**:?", line) is not None and len(line.split()) < 5
            and (line.endswith(":") or line.startswith("**"))
        )
        if skip:
            if buf:
                paras.append(" ".join(buf))
                buf = []
            continue
        buf.append(line)
    if buf:
        paras.append(" ".join(buf))
    for p in paras:
        p = MD_LINK_RE.sub(r"\1", p)
        p = URL_RE.sub(" ", p)
        p = re.sub(r"[*_]{1,3}", "", p).strip()
        if len(p.split()) < 3:
            continue
        sent = re.split(r"(?<=[.!?])\s+", p)[0]
        return sent[:300]
    return ""


def strip_targets(text: str, names: set[str]) -> str:
    for name in sorted(names, key=len, reverse=True):
        esc = re.escape(name)
        qual = r"(?:[\w$]+(?:\.|::|#|->))*"
        if PLAIN_WORD_RE.match(name):
            # English-looking names: strip only when written as code.
            pats = [rf"`{qual}{esc}(?:\(\))?`", rf"(?<![\w$]){qual}{esc}\(\)",
                    rf"(?<![\w$])[\w$]+(?:\.|::){esc}(?![\w$])"]
        else:
            pats = [rf"`?(?<![\w$]){qual}{esc}(?:\(\))?(?![\w$])`?"]
        for p in pats:
            text = re.sub(p, " ", text)
    return text


def clean_query(text: str, names: set[str]) -> str:
    text = MD_LINK_RE.sub(r"\1", text)
    text = URL_RE.sub(" ", text)
    text = ISSUE_NUM_RE.sub(" ", text)
    text = strip_targets(text, names)
    text = re.sub(r"`\s*`", " ", text)
    text = re.sub(r"\(\s*\)", " ", text)
    text = text.replace("`", "")
    text = re.sub(r"\s+([,.:;!?])(?=\s|$)", r"\1", text)
    text = re.sub(r"\s+", " ", text).strip(" -:,;")
    return text


def target_names(keys: set[tuple[str, str, str]]) -> set[str]:
    names: set[str] = set()
    for _path, kind, qual in keys:
        if kind == "impl":
            continue
        names.add(qual)
        short = re.split(r"\.|::", qual)[-1]
        names.add(short)
    return {n for n in names if n}


def build_query(issue: dict, keys: set[tuple[str, str, str]]) -> tuple[str, str]:
    names = target_names(keys)
    title = BRACKET_TAG_RE.sub("", issue["title"] or "").strip()
    q = clean_query(title, names)
    source = "issue_title"
    if len(title.split()) < TITLE_SHORT_WORDS or len(q.split()) < TITLE_SHORT_WORDS:
        sent = clean_query(first_sentence(issue.get("body")), names)
        if sent:
            q = f"{q}. {sent}" if q else sent
            source = "issue_title+body_sentence"
    return q.strip(), source


# --------------------------------------------------------------------------- build


def corpus_symbols(repo_dir: Path, lang: str, blobs: BlobReader) -> list[Symbol]:
    out: list[Symbol] = []
    listing = git(repo_dir, "ls-tree", "-r", "-l", "HEAD")
    for line in listing.splitlines():
        meta, path = line.split("\t", 1)
        parts = meta.split()
        if parts[1] != "blob" or not is_lang_file(path, lang):
            continue
        if parts[3] != "-" and int(parts[3]) > MAX_FILE_BYTES:
            continue
        src = blobs.read(f"HEAD:{path}")
        if src is None:
            continue
        out.extend(extract_symbols(lang, path, src))
    return out


def resolve_at_pin(key, corpus_by_key, moved_index):
    """Match a changed symbol to the pinned corpus by (path, kind, name).

    Fallback for moved files: the same kind and name in a file with the same base name,
    accepted only when exactly one such symbol exists at the pinned commit.
    """
    if key in corpus_by_key:
        return key
    path, kind, name = key
    cands = moved_index.get((kind, name, path.rsplit("/", 1)[-1]), [])
    return cands[0] if len(cands) == 1 else None


def doc_id(short: str, key: tuple[str, str, str]) -> str:
    return f"{short}::{key[0]}::{key[1]}::{key[2]}"


def corpus_text(s: Symbol) -> str:
    return f"{s.path} {s.kind} {s.name}\n{s.signature}\n{s.doc}\n{s.body}"


def build_repo(split: str, entry: dict) -> tuple[list[dict], list[dict], list[dict], dict]:
    cfg = SPLITS[split]
    repo, lang = entry["repo"], entry["lang"]
    short = repo_short(repo)
    repo_dir = cfg["repos"] / short
    head = git(repo_dir, "rev-parse", "HEAD").strip()
    if head != entry["commit"]:
        raise RuntimeError(f"{repo}: HEAD {head} != pinned {entry['commit']}")
    prs = fetch_repo(repo, cfg["cache"])
    stats: Counter = Counter()
    stats["merged_prs"] = len(prs)

    with BlobReader(repo_dir) as blobs:
        corpus = corpus_symbols(repo_dir, lang, blobs)
        corpus_by_key = {s.key: s for s in corpus}
        moved_index: dict[tuple[str, str, str], list[tuple[str, str, str]]] = defaultdict(list)
        for s in corpus:
            moved_index[(s.kind, s.name, s.path.rsplit("/", 1)[-1])].append(s.key)

        issue_targets: dict[int, set[tuple[str, str, str]]] = defaultdict(set)
        issue_info: dict[int, dict] = {}
        issue_prs: dict[int, list[int]] = defaultdict(list)
        for pr in prs:
            issues = [i for i in pr["closingIssuesReferences"]["nodes"]
                      if i["repository"]["nameWithOwner"].lower() == repo.lower()]
            if not issues:
                continue
            stats["prs_linked_same_repo_issue"] += 1
            base, why = choose_base(repo_dir, pr)
            if base is None:
                stats[f"drop_pr_{why}"] += 1
                continue
            keys, why = pr_changed_symbols(repo_dir, lang, base, pr["mergeCommit"]["oid"], blobs)
            if why != "ok":
                stats[f"drop_pr_{why}"] += 1
                continue
            if not MIN_SYMBOLS <= len(keys) <= MAX_SYMBOLS:
                stats["drop_pr_symbol_count_0" if not keys else "drop_pr_symbol_count_gt3"] += 1
                continue
            stats["prs_with_1_to_3_symbols"] += 1
            for iss in issues:
                issue_targets[iss["number"]] |= keys
                issue_info[iss["number"]] = iss
                issue_prs[iss["number"]].append(pr["number"])

    queries, qrels = [], []
    seen_text: set[str] = set()
    used_keys: set[tuple[str, str, str]] = set()
    for num in sorted(issue_targets):
        keys = issue_targets[num]
        if len(keys) > MAX_SYMBOLS:
            stats["drop_issue_union_gt3"] += 1
            continue
        live = set()
        for k in keys:
            mapped = resolve_at_pin(k, corpus_by_key, moved_index)
            if mapped is not None:
                live.add(mapped)
                if mapped != k:
                    stats["targets_relocated_moved_file"] += 1
        if not live:
            stats["drop_issue_targets_gone_at_pin"] += 1
            continue
        if len(live) < len(keys):
            stats["issues_partial_targets_kept"] += 1
        text, source = build_query(issue_info[num], keys)
        if len(text.split()) < MIN_QUERY_WORDS:
            stats["drop_issue_query_too_short"] += 1
            continue
        norm = text.lower()
        if norm in seen_text:
            stats["drop_issue_duplicate_text"] += 1
            continue
        seen_text.add(norm)
        qid = f"{short}-issue{num}"
        queries.append({"_id": qid, "text": text, "repo": repo, "issue": num,
                        "prs": issue_prs[num], "source": source})
        for k in sorted(live):
            qrels.append({"query-id": qid, "corpus-id": doc_id(short, k), "score": 1})
            used_keys.add(k)
        stats[f"query_source_{source}"] += 1

    corpus_rows = [{
        "_id": doc_id(short, s.key), "title": "", "text": corpus_text(s), "repo": repo,
        "path": s.path, "kind": s.kind, "name": s.name, "has_doc": bool(s.doc),
    } for s in sorted(corpus, key=lambda s: (s.path, s.start, s.kind, s.name))]

    stats["queries"] = len(queries)
    stats["qrels"] = len(qrels)
    stats["corpus_symbols"] = len(corpus_rows)
    stats["target_symbols"] = len(used_keys)
    stats["target_symbols_without_doc"] = sum(1 for k in used_keys if not corpus_by_key[k].doc)
    return corpus_rows, queries, qrels, dict(stats)


def write_jsonl(path: Path, rows: list[dict]) -> None:
    with path.open("w") as fh:
        for r in rows:
            fh.write(json.dumps(r, ensure_ascii=False, sort_keys=True) + "\n")


def cmd_build(split: str) -> dict:
    cfg = SPLITS[split]
    out = cfg["out"]
    out.mkdir(parents=True, exist_ok=True)
    all_c, all_q, all_r = [], [], []
    per_repo = {}
    for entry in load_manifest(split):
        c, q, r, st = build_repo(split, entry)
        all_c += c
        all_q += q
        all_r += r
        per_repo[entry["repo"]] = st
        print(f"[{split}] {entry['repo']}: queries {st['queries']}, qrels {st['qrels']}, "
              f"corpus {st['corpus_symbols']}, targets without doc "
              f"{st['target_symbols_without_doc']}/{st['target_symbols']}", flush=True)
    write_jsonl(out / "corpus.jsonl", all_c)
    write_jsonl(out / "queries.jsonl", all_q)
    write_jsonl(out / "qrels.jsonl", all_r)
    summary = {"split": split, "queries": len(all_q), "qrels": len(all_r),
               "corpus": len(all_c), "per_repo": per_repo}
    (out / "stats.json").write_text(json.dumps(summary, indent=2, sort_keys=True) + "\n")
    if split == "test":
        lines = []
        for name in ("corpus.jsonl", "queries.jsonl", "qrels.jsonl"):
            digest = hashlib.sha256((out / name).read_bytes()).hexdigest()
            lines.append(f"{digest}  {out / name}")
        TEST_SHA_FILE.write_text("\n".join(lines) + "\n")
    return summary


def main() -> None:
    ap = argparse.ArgumentParser(
        description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("stage", choices=["fetch", "build"])
    ap.add_argument("--split", choices=["dev", "test", "all"], default="all")
    args = ap.parse_args()
    splits = ["dev", "test"] if args.split == "all" else [args.split]
    for split in splits:
        if args.stage == "fetch":
            cmd_fetch(split)
        else:
            cmd_build(split)


if __name__ == "__main__":
    main()
