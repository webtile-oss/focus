# FocusBench

FocusBench measures natural-language search over repository symbols, the workload of guardd's
symbol search: an agent describes a problem in words, and the search must return the function,
method or type that has to change. Every query is human-written issue text; every relevant
symbol is one that the fixing pull request actually changed.

Built on 2026-12-09 by `bench/build_focusbench.py` (rerunnable). No ML model is used to build it.

## Splits and files

The benchmark is split by repository (PLAN.md Revision 6). Dev repositories may be used for
tuning; test repositories are locked.

| Split | Repositories (pinned commit in the manifest) | Output |
| --- | --- | --- |
| dev | spf13/cobra (Go), pallets/click (Python), colinhacks/zod (TypeScript), BurntSushi/ripgrep (Rust) | `embed/bench/focusbench-dev/` |
| test | charmbracelet/bubbletea (Go), encode/httpx (Python), honojs/hono (TypeScript), clap-rs/clap (Rust) | `~/.local/share/webtile-focusbench/focusbench-test/` |

Manifests: `embed/bench/repos-dev.json` and `~/.local/share/webtile-focusbench/repos-test.json`
(its SHA-256 is in `embed/bench/test-manifest.sha256`). The SHA-256 sums of the three test files
are in `embed/bench/focusbench-test.sha256`. Test queries are never printed, summarised or
inspected; only counts are reported. Do not look at test errors while iterating.

Each split directory holds:

- `corpus.jsonl`: `{"_id", "title": "", "text", "repo", "path", "kind", "name", "has_doc"}`.
  `text` is the symbol as guardd will index it:
  `"<path> <kind> <name>\n<signature>\n<doc comment>\n<first 40 lines of body>"`.
- `queries.jsonl`: `{"_id", "text", "repo", "issue", "prs", "source"}`.
- `qrels.jsonl`: `{"query-id", "corpus-id", "score": 1}` (binary relevance, 1 to 3 per query).
- `stats.json`: per-repository counts, including every drop reason.

The layout follows the BEIR/MTEB retrieval convention. Search should be scored per repository
(a query only searches the corpus of its own repository), since guardd searches one workspace.

## Method

1. **Pull requests.** `gh api graphql` lists every merged pull request of each repository with
   its `closingIssuesReferences` (the issues the PR closes). Raw response pages are cached under
   `embed/data/focusbench/cache/` (dev) and `~/.local/share/webtile-focusbench/cache/` (test), so
   a rerun reads the cache and gives the same output. Only issues in the same repository count.
2. **Diff base.** The PR's changes are the diff from its parent to its merge commit, taken from
   the local clone (pinned commit, full history, blob-less partial clone, blobs backfilled with
   `git backfill`). A merge commit with two parents uses its first parent. A single-parent commit
   (squash or rebase merge) uses `merge~1`, or `merge~N` for a rebase of N commits, choosing the
   candidate whose changed-file count equals GitHub's `changedFiles`; ambiguous cases are dropped.
   PRs whose merge commit is not an ancestor of the pinned commit are dropped.
3. **Changed symbols (qrels).** Only source files of the repository's language that are not tests,
   examples, benchmarks or docs are considered. Every changed line of the old side is mapped, at
   the parent commit, to its innermost enclosing symbol (function, method, class, struct, enum,
   interface or trait, type alias, Rust impl block, Rust `macro_rules!`, and top-level TypeScript
   `const` declarations, which is how zod and hono define most functions). A pure insertion counts
   for the symbol that contains it. Rust items inside `#[cfg(test)]` or `mod tests` are excluded.
   Symbols that the PR introduced (present at the merge commit, absent at the parent) are added
   from the new side. PRs that change 1 to 3 symbols are kept. When several PRs close one issue,
   their symbol sets are united and the issue is kept only if the union still has 1 to 3 symbols.
4. **Pinned-commit match.** Targets are matched to the pinned-commit corpus by
   `(path, kind, name)`. If a file moved, the same kind and name in a file with the same base name
   is accepted when exactly one such symbol exists (counted as `targets_relocated_moved_file`).
   Targets that no longer exist are dropped; a query is dropped when none of its targets exist,
   and keeps the surviving ones otherwise (`issues_partial_targets_kept`).
5. **Query text.** The issue title, with leading bracket tags such as `[Bug]` removed. If the title
   has fewer than 5 words (before or after cleaning), the first prose sentence of the issue body
   is appended (HTML comments, code blocks, headings, quotes, tables, checklists and short template
   labels are skipped). Cleaning removes URLs, issue and PR numbers (`#123`, `owner/repo#123`,
   `GH-123`) and every identifier that exactly names a target symbol, including qualified forms
   such as `z.string()`, `cmd.Execute` or `Foo::new`. Names that are plain lowercase English words
   (for example `echo`, `style`, `launch`) are removed only when written as code (backticks, a
   trailing `()` or a qualifier), so ordinary words in the sentence survive. Queries with fewer
   than 3 words, or with the same text as an earlier query of the repository, are dropped.
6. **Corpus.** Every symbol of the pinned commit in every file of the repository's language,
   test files included (they are realistic distractors in a real workspace). Excluded:
   `node_modules`, `vendor`, `third_party`, `dist`, `build`, `target`, `.github`, `.d.ts` files
   and files over 1 MB. Duplicate `(path, kind, name)` keys (overloads, conditional definitions)
   keep the widest span. Names are qualified: Go methods `Receiver.Method`, Python and TypeScript
   methods `Class.method`, Rust methods `Type::method` or `Trait for Type::method`.

**Tree-sitter stands in for LSP.** guardd will index `textDocument/documentSymbol` from the
language servers (gopls, pyright or basedpyright, typescript-language-server, rust-analyzer).
FocusBench uses tree-sitter grammars instead, so it can be built without running four language
servers over hundreds of historical commits. Symbol boundaries, kinds and names approximate what
documentSymbol returns; they are not identical (for example gopls names methods `(*T).M`, and
documentSymbol also lists constants, variables and fields that FocusBench does not, except
TypeScript top-level declarations).

Tools: `gh` 2.97.0; tree-sitter 0.27.0 with tree-sitter-language-pack 2.1.0 (which downloads its
grammar bundle for this version into `~/.cache/tree-sitter-language-pack/v2.1.0/` and verifies it
by checksum); git 2.56.1.

## Counts (build of 2026-12-09)

| Split | Repository | Language | Merged PRs | PRs closing a same-repo issue | PRs with 1-3 symbols | Queries | Qrels | Target symbols | Targets without doc comment | Corpus symbols |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| dev | spf13/cobra | Go | 631 | 83 | 40 | 41 | 61 | 33 | 12 | 614 |
| dev | pallets/click | Python | 1,106 | 319 | 174 | 158 | 227 | 121 | 47 | 1,388 |
| dev | colinhacks/zod | TypeScript | 1,307 | 259 | 111 | 105 | 152 | 112 | 106 | 4,392 |
| dev | BurntSushi/ripgrep | Rust | 655 | 82 | 36 | 30 | 45 | 37 | 12 | 3,874 |
| dev | **total** | | 3,699 | 743 | 361 | **334** | 485 | 303 | 177 (58%) | 10,268 |
| test | charmbracelet/bubbletea | Go | 749 | 94 | 49 | 29 | 39 | 18 | 5 | 1,187 |
| test | encode/httpx | Python | 1,301 | 273 | 119 | 60 | 88 | 71 | 39 | 1,139 |
| test | honojs/hono | TypeScript | 2,228 | 555 | 297 | 239 | 333 | 209 | 139 | 1,797 |
| test | clap-rs/clap | Rust | 2,422 | 474 | 219 | 157 | 212 | 136 | 95 | 4,332 |
| test | **total** | | 6,700 | 1,396 | 684 | **485** | 672 | 434 | 278 (64%) | 8,455 |

**819 queries in total, fewer than the 1,200 that PLAN.md asks for. Under the PLAN rule, the
decision margin on FocusBench is therefore 3 points** (NDCG@10 / MRR@10, with paired bootstrap
confidence intervals). Drop reasons per repository are in each `stats.json`; the largest are PRs
that change more than 3 symbols, PRs that change no symbol (docs, tests or top-level code only),
and targets that no longer exist at the pinned commit.

"Targets without doc comment" counts target symbols whose pinned-commit corpus entry has no doc
comment (Go `//` comments directly above, Python docstrings, TypeScript `/** */`, Rust `///`).
Both splits clear the audit's 40% docstring-free floor.

## Known limitations

- Tree-sitter approximates documentSymbol (see above); a later version should rebuild the corpus
  from guardd's own documentSymbol output and check that the qrel keys still resolve.
- Qrels are the symbols the fix changed. Other symbols that would also answer the query are not
  judged, so a correct hit outside the diff counts as a miss. This lowers absolute scores for all
  systems alike, but can favour systems that rank the edited code first.
- The edited symbol is not always the one a human would search for (for example a PR that fixes
  a bug in a caller rather than in the function the issue names). No human review of the qrels
  was done.
- Removing target identifiers can leave awkward text ("Empty output from for a program without
  arguments"). Identifiers of non-target symbols stay in the query, which keeps some lexical
  overlap that favours BM25.
- Queries come from one source only (issue titles). The audit's other sources (commit messages on
  undocumented symbols, hand-written lexical-gap questions) are not included.
- Repositories contribute unequally (hono 239 queries, bubbletea 29); report per-language and
  macro-averaged scores alongside the pooled score.
- Issue text predates the pinned commit; later refactors can make a query describe code that
  has since been reorganised. Moved files are matched by base name only when unique; renamed
  symbols are lost.
- Issue templates vary; the first-sentence extraction is heuristic.
- The GitHub data is a snapshot of 2026-12-09. A rerun with an empty cache can return different
  pull requests (edits to issue titles, newly linked issues).

## Rebuilding

```sh
cd embed
export TMPDIR=~/.local/state/pi/tmp/sessions/<session> PYTHONUNBUFFERED=1
.venv-ml/bin/python bench/build_focusbench.py fetch --split all   # gh GraphQL, cached
.venv-ml/bin/python bench/build_focusbench.py build --split all   # writes both splits and the test sha256
sha256sum -c bench/focusbench-test.sha256
```

The build needs `tree-sitter==0.27.0` and `tree-sitter-language-pack==2.1.0` in the venv. It
refuses to run if a clone's HEAD differs from the pinned commit.

Build environment of record: the 2026-12-09 files were built with a throwaway Python 3.13 venv
under the session TMPDIR that held only those two packages, because the base install of
`embed/.venv-ml` was still running in another session and no other package may be added to it
until that finishes. A second full rebuild from the cache reproduced all six files byte for byte
(dev sha256 and `focusbench-test.sha256` unchanged). `tree-sitter` and
`tree-sitter-language-pack` are not yet installed in `.venv-ml`; add them with
`uv pip install --python .venv-ml/bin/python tree-sitter==0.27.0 tree-sitter-language-pack==2.1.0`
once that install is done.
