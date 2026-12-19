# Webtile Focus Architecture (v0.1)

This document describes the architecture, protocol contracts, settling strategy, workspace trust model, and MCP tool schemas of `webtile-focus` (`github.com/webtile-oss/focus`).

---

## 1. Design Goals and Non-Goals

### Goals
1. **Single static Go binary (`CGO_ENABLED=0`):** Runs on Linux, macOS, and Windows with no Node.js, Python, Docker, or external database required.
2. **Native MCP server backed by a shared local daemon:** `webtile-focus mcp` is the primary product interface. Multiple agent sessions, subagents, CLI calls, and hooks share one warm daemon per user so a multi-gigabyte language server is never duplicated per subagent.
3. **Honest 3-state diagnostics (`found` / `clean` / `unknown`):** Every diagnostics check distinguishes affirmatively clean results from timeouts, active indexing, or silent push-only servers. Silence is never reported as clean.
4. **Edit-introduced delta diagnostics across all severities:** Pre-existing diagnostics are mapped across edits with an LCS line map so unchanged or merely shifted diagnostics do not repeat. Defaults to compiler and type errors only, with zero bundled style linters.
5. **Agent-native symbol navigation:** Symbols are addressed by 1-based `{file, line, symbol}` instead of 0-based UTF-16 column offsets, and definition/reference hits carry inline source context (`±2` lines by default) plus enclosing symbol names.
6. **Explicit workspace trust boundary:** Project-local language server binaries (`node_modules/.bin/*`, `.venv/bin/*`) are never executed in untrusted workspaces.
7. **Permissive open-source stack:** Written in Go with MIT, BSD, and Apache-2.0 dependencies only.

### Non-Goals (v0.1)
- **Not a replacement for `rg`/`grep`:** Distinctive literal strings, comments, config keys, and regex searches remain faster and more complete with lexical search; semantic references intentionally exclude comments and string literals.
- **No bundled style or slop linters:** Focus runs the project's own compiler/language servers and does not ship opinionated rules (`no-important`, `no-console`, `MD041`, etc.) unless the workspace itself configures them in its server.
- **No silent always-on global daemon:** The daemon starts on demand for active workspaces, evicts idle language servers after 15 minutes (`WEBTILE_FOCUS_IDLE_EVICT`), exits after 30 minutes idle (`WEBTILE_FOCUS_DAEMON_IDLE`), and is directly inspectable and stoppable.
- **No built-in neural weights in the v0.1 binary:** Hybrid workspace symbol search combines LSP + identifier-splitting BM25 out of the box and defines a pluggable embedding scorer interface for optional semantic reranking without bloating the static binary.

---

## 2. System Overview and Process Model

```text
┌────────────────────────────────────────────────────────────────────────────┐
│                                 Callers                                    │
│  • AI Agent (stdio MCP via `webtile-focus mcp`)                            │
│  • AI Agent / IDE (Streamable HTTP MCP via `POST /mcp`)                    │
│  • Harness hooks (`webtile-focus hook` / `webtile-focus diagnostics`)      │
│  • Terminal user (`webtile-focus definition|references|hover|symbols|...`) │
└───────────────────┬────────────────────────────────────┬───────────────────┘
                    │ 0600 Unix socket; Windows: TCP     │ HTTP 127.0.0.1:4243
                    │ (auto-started local daemon)        │
                    ▼                                    ▼
┌────────────────────────────────────────────────────────────────────────────┐
│                        webtile-focus Daemon                                │
│  ┌──────────────────────────────┐   ┌───────────────────────────────────┐  │
│  │ Native MCP Server            │   │ HTTP API & Streamable HTTP MCP    │  │
│  │ (`internal/mcpserver`)       │   │ • POST /mcp                       │  │
│  │ • diagnostics                │   │ • POST /v1/diagnostics            │  │
│  │ • definition                 │   │ • POST /v1/definition, /references│  │
│  │ • references                 │   │ • POST /v1/hover, /symbols        │  │
│  │ • hover                      │   │ • POST /v1/status, GET /healthz   │  │
│  │ • symbols                    │   └─────────────────┬─────────────────┘  │
│  │ • workspace_status           │                     │                    │
│  └──────────────┬───────────────┘                     │                    │
│                 └──────────────────┬──────────────────┘                    │
│                                    ▼                                       │
│  ┌──────────────────────────────────────────────────────────────────────┐  │
│  │                   Engine & Workspace Manager (`internal/engine`)     │  │
│  │  • Per-workspace server pool (15m server idle eviction, 64-doc LRU)  │  │
│  │  • Pre-request disk-stat sync (prevents stale open LSP buffers)      │  │
│  │  • Git private-index snapshot (`internal/snapshot`)                  │  │
│  │  • LCS line-mapped diagnostic delta (`internal/delta`)               │  │
│  │  • {file, line, symbol} → UTF-16 resolver + ±2 context snippets      │  │
│  │  • Hybrid symbol search: LSP + identifier-split BM25 + EmbedScorer   │  │
│  └──────────────┬───────────────────────────────────────┬───────────────┘  │
│                 ▼                                       ▼                  │
│  ┌─────────────────────────────────┐     ┌──────────────────────────────┐  │
│  │ LSP 3.17 Client (`internal/lsp`)│     │ Workspace Trust & Discovery  │  │
│  │ • Content-Length JSON-RPC 2.0   │     │ (`internal/trust`)           │  │
│  │ • Tiered settling (pull /       │     │ • Project-local (trusted     │  │
│  │   gopls.diagnose_files /        │     │   workspaces only)           │  │
│  │   versioned push + $/progress)  │     │ • PATH                       │  │
│  │ • WEBTILE_* env scrubbing       │     │ • Managed cache dir          │  │
│  └─────────────────────────────────┘     └──────────────────────────────┘  │
└────────────────────────────────────────────────────────────────────────────┘
```

### Daemon Lifecycle and Resource Bounds

- **Shared per-user daemon:** On Unix, both `webtile-focus mcp` and CLI subcommands connect to the local daemon over a user-private Unix domain socket (`0600`, inside a `0700` directory: `$XDG_RUNTIME_DIR/webtile/focus/daemon.sock` when `XDG_RUNTIME_DIR` is an absolute path, otherwise `<userCacheDir>/webtile/focus/run/daemon.sock`). Windows has no Unix socket and no named pipe; it connects to the loopback TCP listener `127.0.0.1:4243`. If no daemon is running, the caller auto-starts one once under a lockfile: on Unix the auto-started daemon runs with `--listen off` and serves only the socket, and on Windows it serves `127.0.0.1:4243`. `--standalone` bypasses the daemon when isolated in-process execution is needed.
- **Idle eviction with transparent wake:** Individual language servers shut down after `15m` without requests (`DefaultIdleEvict`, configurable via `WEBTILE_FOCUS_IDLE_EVICT`, `0` disables). On the next request for that workspace, Focus restarts the server and replays open-document state from disk. The daemon itself exits after `30m` without traffic (`DefaultDaemonIdleTimeout`, `WEBTILE_FOCUS_DAEMON_IDLE`).
- **Bounded open documents:** Each language server tracks at most `64` open documents (`DefaultMaxOpenDocs`, `WEBTILE_FOCUS_MAX_OPEN_DOCS`), closing the least-recently-used document via `textDocument/didClose` when the cap is reached so memory does not grow without bound across long sessions.
- **External disk-drift synchronization:** Before every diagnostics or navigation call, Focus stats each relevant open document (`mtime` and size, with content check when needed). If disk changed outside LSP (shell commands, `git`, formatters, code generators), Focus sends a versioned full-text `textDocument/didChange` (or `didClose` if deleted) before querying so open buffers never shadow disk.

---

## 3. Package Boundaries and Runtime Configuration

Core packages under `internal/`:

| Package | Responsibility |
| --- | --- |
| `internal/brand` | Brand constants (`Webtile`, `webtile-focus`, `webtile-oss/focus`), `WEBTILE_FOCUS_*` env helpers, `webtile/focus` isolated dir helper, and unified `brand.Catalog()`. |
| `internal/config` | Production defaults, `WEBTILE_FOCUS_*` env loading, and bounds validation. |
| `internal/ferr` | Stable wire error codes (`INVALID_REQUEST`, `NOT_FOUND`, `SYMBOL_NOT_FOUND`, `SERVER_UNAVAILABLE`, `WORKSPACE_UNTRUSTED`, `TIMEOUT`, `DAEMON_UNAVAILABLE`, `UNAUTHORIZED`, `LSP_PROTOCOL`, `INTERNAL_ERROR`). |
| `internal/trust` | `0600` JSON store persisting explicitly trusted canonical workspace paths (`trust.json`). |
| `internal/engine` | Backend interface (`Diagnostics`, `Definition`, `References`, `Hover`, `Symbols`, `WorkspaceStatus`) and wire types shared between local execution and daemon clients. |
| `internal/lsp` | Custom Content-Length JSON-RPC 2.0 transport over `os/exec` stdio, LSP 3.17 types, built-in server registry (`gopls`, `tsgo`, `typescript-language-server`, `basedpyright-langserver`, `pyright-langserver`, `rust-analyzer`, `clangd`), and tiered settle barriers. |
| `internal/delta` | Exact LCS line mapper (with Patience/hash-bucket fallback for large files) and two-pass diagnostic diffing across all severities. |
| `internal/snapshot` | Read-only workspace snapshots using a temporary private `GIT_INDEX_FILE` in Git repos, with a bounded stat+SHA-256 directory walk fallback. |
| `internal/symsearch` | Immutable identifier-splitting BM25 workspace symbol index with a pluggable `Scorer` interface and Reciprocal Rank Fusion (`SearchHybrid`). |
| `internal/daemon` | Shared local daemon lifecycle, private Unix socket creation, lockfile coordination, and transparent auto-start. |
| `internal/mcpserver` | Native MCP server (`webtile-focus`, stdio and Streamable HTTP) built on `github.com/modelcontextprotocol/go-sdk`, strict closed JSON schemas, and in-flight tracking. |
| `internal/agentskill` | Embedded `SKILL.md` installed and removed cleanly by `webtile-focus setup` / `setup --undo`. |
| `internal/version` | Build version, commit, and timestamp metadata. |

### Configuration Defaults (`internal/config`)

| Setting | Env Var | Default |
| --- | --- | --- |
| Log level | `WEBTILE_FOCUS_LOG_LEVEL` | `info` (`debug`, `info`, `warn`, `error`) |
| Server idle eviction | `WEBTILE_FOCUS_IDLE_EVICT` | `15m` |
| Daemon idle exit | `WEBTILE_FOCUS_DAEMON_IDLE` | `30m` |
| Diagnostics settle timeout | `WEBTILE_FOCUS_SETTLE_TIMEOUT` | `5s` |
| Push debounce after matching publish | — | `150ms` |
| Navigation / symbol request timeout | — | `10s` |
| Open-document LRU cap per server | `WEBTILE_FOCUS_MAX_OPEN_DOCS` | `64` |
| Default inline snippet radius | — | `2` (`±2` lines, bounds `0..20`) |
| Daemon HTTP loopback address | — | `127.0.0.1:4243` |
| Workspace trust store path | `WEBTILE_FOCUS_TRUST_FILE` | `<userConfigDir>/webtile/focus/trust.json` |
| Daily release check (notify only) | `WEBTILE_FOCUS_UPDATE_CHECK` | unset (on by default; `off`, or `setup --update-check=off`, turns it off) |

One-time reset in 0.1.5: installers before 0.1.5 wrote an "off" setting for every user, so an "off" saved without the 0.1.5 version marker is ignored once and the default (on) applies; an "off" saved again with `setup --update-check=off` (0.1.5 or later) is honored.

---

## 4. Tiered LSP Settling Matrix

Language servers differ sharply in how and when they finish computing diagnostics. Focus classifies every language server into one of three explicit settling tiers rather than using a single heuristic timeout:

| Tier | Strategy (`settleMethod`) | Built-in Servers | Completion Condition |
| --- | --- | --- | --- |
| **Tier 1: Pull** | `pull` — LSP 3.17 `textDocument/diagnostic` | `tsgo --lsp --stdio` and `tsc --lsp --stdio` (TypeScript 7 native; `tsc` qualifies only when it reports version 7 or newer), `rust-analyzer` | Deterministic RPC response (`FullDocumentDiagnosticReport` or `UnchangedDocumentDiagnosticReport`). |
| **Tier 2: Command barrier** | `gopls_barrier` — `workspace/executeCommand` (`gopls.diagnose_files`) | `gopls` | Command return followed by waiting until every changed file has a fresh `publishDiagnostics` (a dropped connection or an exhausted `timeoutMs` is `unknown`, never `clean`). Solves `gopls` omitting unchanged `publishDiagnostics`. |
| **Tier 3: Versioned push + `$/progress`** | `push` — `textDocument/publishDiagnostics` (`versionSupport: true`) + work-done progress tracking | `typescript-language-server --stdio` (TS <= 6 fallback), `basedpyright-langserver --stdio`, `pyright-langserver --stdio`, `clangd` | Active `$/progress` tokens drained AND a push matching the current monotonic document version (plus `150ms` debounce for multi-wave semantic passes). |

### Protocol Interoperability Rules

1. **Conditional pull capability advertisement:** Focus advertises `textDocument.diagnostic` in `initialize` *only* for servers configured for Tier 1 pull. Some push servers (notably `pyright`) stop emitting `publishDiagnostics` if a client advertises pull capability without pulling.
2. **Stale version rejection:** For push servers, Focus advertises `publishDiagnostics.versionSupport: true` and discards any notification where `params.version < documentVersion`, eliminating pre-edit diagnostics arriving after an edit.
3. **No syntax-only fallback:** For `typescript-language-server`, Focus configures `useSyntaxServer: "never"` so the server cannot silently answer cross-file queries from a syntax-only worker before the project finishes loading.
4. **Strict shutdown:** `shutdown` is sent with explicit `null` params (no empty object `{}`), avoiding rejection by strict servers such as `rust-analyzer`.
5. **Open documents follow the disk:** Before every verdict Focus compares each open document with its file. A deleted file is closed and reported to the server as deleted (so it stops resolving through a stale buffer); a file edited outside Focus is re-synced; and when anything drifted, the requested documents are analysed again instead of reusing an earlier verdict.
6. **Notifications for documents that are not open are ignored:** Servers such as `clangd` clear the diagnostics of a document the client closes (for example when it is evicted to stay within `maxOpenDocs`). Such a clear is not a verdict, so it is dropped, and checks over more files than `maxOpenDocs` run in batches of at most half the limit.
7. **Reopen on change:** `typescript-language-server` publishes nothing when a clean file is edited into another clean file, so Focus closes and reopens a changed document there to force a fresh publish.
8. **Toolchain shims and versions:** A server binary is only accepted when it can run (a `rust-analyzer` shim whose rustup component is not installed is reported as missing, with its error message) and, for `tsc`, when it reports TypeScript 7 or newer. On macOS the Homebrew, Go, and Cargo directories are searched behind the explicit `PATH`, and servers are started with them on `PATH` too, because GUI-launched agents inherit only `/usr/bin:/bin`.

---

## 5. 3-State Honesty (`found` / `clean` / `unknown`)

`DiagnosticsResult.Status` (`engine.DiagnosticStatus`) has exactly three values:

- **`found`**: At least one matching diagnostic was returned by an applicable server.
- **`clean`**: Every applicable language server affirmatively settled with zero matching diagnostics (an empty Tier 1 pull response, a completed `gopls.diagnose_files` barrier with zero diagnostics, or a version-matched empty push after `$/progress` drained).
- **`unknown`**: One or more applicable servers timed out (`timeoutMs`), still had active `$/progress` indexing tokens, crashed, were unavailable, or were push-silent without emitting a version-matched empty publication.

Every check also returns per-server telemetry in `DiagnosticsResult.Servers` (`ServerCheckStatus`: `language`, `server`, `status`, `settleMethod`, `durationMs`, `reason`) so callers can see exactly which server answered cleanly and which timed out or was still indexing.

Coverage is part of the verdict. When a check without explicit `files` discovers more workspace files than the discovery limit (`200`), the files left out are counted in `skippedFiles` (with `checkedFiles` set), and a result that would be `clean` is reported as `unknown` instead.

For navigation and workspace symbol queries (`LocationsResult`, `SymbolsResult`), Focus surfaces `indexingIncomplete: true` whenever the underlying server reports active `$/progress` indexing work while answering, preventing agents from mistaking a partial cold-start result for complete workspace coverage.

---

## 6. LCS Line-Mapped Diagnostic Delta and Git Snapshots

### Line-Mapped Diagnostic Delta (`internal/delta`)

Legacy repositories often contain pre-existing errors or warnings. Returning all diagnostics in a touched file floods the model context; comparing raw line numbers fails whenever lines are inserted or deleted above an existing issue.

Focus solves this with `delta.MapLines` and `delta.Diff`:

1. **Line normalization and common-end trimming:** Both CRLF and CR endings are normalized to LF. Identical leading and trailing lines are mapped in `O(n)` before running LCS on the changed middle region.
2. **Exact LCS with large-file fallback:** When the changed middle region fits within `4,000` lines and `16,000,000` DP cells (~32 MiB with `uint16` cells), Focus runs exact dynamic-programming LCS. Larger diffs fall back to Patience unique-line anchors plus bounded hash-bucket anchor LCS (`maxBucketCandidates = 2,000,000`), mapping small sub-gaps (`<= 512` lines) with exact DP.
3. **Uniform severity filtering:** Pre-existing diagnostics of **every** severity (`error`, `warning`, `info`, `hint`) are projected into post-edit coordinates — not just errors.
4. **Two-pass 1-to-1 matching:** Each pre-edit diagnostic is consumed at most once:
   - *Pass 1 (exact mapped line):* Matches `(file, mappedLine, severity, code, normalizedMessage)`.
   - *Pass 2 (edit-window fallback):* Matches `(file, severity, code, normalizedMessage)` to the closest unconsumed baseline diagnostic within `±10` lines (`fallbackLineWindow`) of its estimated new line.
5. **Output accounting:** Only unmatched post-edit diagnostics (including cross-file breakage in untouched callers) are returned in `DiagnosticsResult.Diagnostics`, and suppressed baseline count is reported in `filteredPreExisting`.

An edit can break files it never touched. When a baseline is captured and when a delta is computed for explicit files, Focus therefore also checks the other files of the edited package (the same directory) and the files that import an edited file (found by a bounded text search for the Go import path, TypeScript module specifier, Python module name, Rust crate, or C header include). A deleted file still contributes its neighbours and importers. Pre-existing diagnostics in those files are in the baseline and are filtered like any other.

By default, `diagnostics` checks errors only (`includeWarnings: false`) and runs in `"delta"` mode whenever a baseline has been captured (`captureBaseline: true` or a pre-edit hook snapshot). Setting `mode: "all"` returns all current diagnostics without delta suppression.

### Git Private-Index Snapshots (`internal/snapshot`)

To detect every file mutated during an edit or shell command (including `sed -i`, formatters, `mv`, and code generators) without mutating the repository:

- **Git repositories (with at least one commit):** Focus copies `HEAD` into a private temporary `GIT_INDEX_FILE` with a private temporary `GIT_OBJECT_DIRECTORY` (reading the repository's objects read-only via `GIT_ALTERNATE_OBJECT_DIRECTORIES`), stages working-tree state into that throwaway directory, and reads `git ls-files --stage -z`. The repository's `.git/index`, `.git/objects/`, working tree, branches, and stash are never written to.
- **Non-Git workspaces / unborn repos / missing `git`:** Falls back to a bounded directory walk recording `mtime`, `size`, and `SHA-256` digests while skipping `.git`, `node_modules`, `vendor`, `.venv`, `target`, `dist`, and `bin` (capped at `50,000` files, `2 MiB` default content read limit for LCS text capture).

---

## 7. Symbol Resolution (`{file, line, symbol}`) and Inline Context

Language models reliably read 1-based line numbers and identifier names from source files, but frequently miscount 0-based UTF-16 character offsets required by LSP.

- **Input addressing:** `definition`, `references`, and `hover` accept `file`, 1-based `line`, and `symbol` (with an optional 1-based `column` override to disambiguate multiple occurrences of the same identifier on one line).
- **Resolution:** Focus reads the target line (after syncing any disk drift), locates the whole-identifier match for `symbol` (or falls back to substring match if needed), converts the Go UTF-8 byte offset to LSP's 0-based UTF-16 code-unit column, and echoes `resolvedSymbol`, `resolvedLine`, and `resolvedColumn` in the response. If the symbol is absent from that line, Focus returns `SYMBOL_NOT_FOUND`.
- **Inline context snippets:** Every `LocationHit` includes `±2` lines (`contextLines`, default `2`, configurable `0..20`) of source text around the hit plus the `enclosingSymbol` from `textDocument/documentSymbol` when available, so agents can inspect call sites immediately without issuing follow-up file reads.

---

## 8. Hybrid Workspace Symbol Search and Pluggable Embedding Scorer

`symbols` supports two mutually exclusive modes:

1. **Document outline (`file` set):** Returns structured declarations from `textDocument/documentSymbol` (falling back to lightweight lexical scanning if no server is active).
2. **Workspace search (`query` set):** Combines live LSP `workspace/symbol` candidates with an immutable, concurrent-read-safe BM25 index in `internal/symsearch` (`source`: `"lsp"`, `"hybrid"`, or `"bm25"`):
   - **Identifier tokenization (`symsearch.SplitIdentifiers`):** Splits `camelCase`, `PascalCase`, `snake_case`, `kebab-case`, acronyms (`HTTPServer` → `http`, `server`), and path segments, weighting symbol names with a `2.0x` field boost (`bm25K1 = 1.2`, `bm25B = 0.75`) over canonical symbol text (`"<file> <kind> <name>\n<container>\n<detail>"`).
   - **Pluggable embedding scorer interface (`symsearch.Scorer`):** `Index.SearchHybrid` accepts any implementation of `Scorer` (`Score(query string, docs []Document) []float64`, or `ScorerFunc`) and fuses dense semantic rankings with BM25 via Reciprocal Rank Fusion (`DefaultRRFK = 60.0`). When no embedding scorer is configured (the v0.1 default), search runs purely with LSP + BM25 at zero extra binary size or RAM overhead.

---

## 9. Workspace Trust Model and Security Boundary

Agent hooks and MCP servers execute on the host outside the coding agent's model sandbox. Executing an untrusted repository's `node_modules/.bin/tsc` or `.venv/bin/pyright` would allow a malicious checkout to run arbitrary host code.

Focus enforces a strict server-discovery order (`lsp.ResolveBinary`) and trust boundary:

1. **Project-local binaries (trusted workspaces only):** Binaries inside the repository (`node_modules/.bin/tsgo`, `node_modules/.bin/typescript-language-server`, `.venv/bin/basedpyright-langserver`, `.venv/bin/pyright-langserver`, and Windows `.venv/Scripts/*.exe`) are executed **only** if the workspace's canonical symlink-resolved path (`trust.CanonicalPath`) is recorded in `<userConfigDir>/webtile/focus/trust.json` (`0600` permissions, managed by `webtile-focus trust`). If only a project-local binary exists in an untrusted workspace, Focus returns `WORKSPACE_UNTRUSTED` rather than executing it.
2. **Tool-private managed cache:** Optional binaries placed under `<userCacheDir>/webtile/focus/bin` never mutate global toolchains.
3. **System `PATH` binaries:** User-installed servers already on `PATH` (`gopls`, `tsgo`, `typescript-language-server`, `basedpyright-langserver`, `pyright-langserver`, `rust-analyzer`, `clangd`) run without requiring repository trust.
4. **Environment scrubbing (`lsp.CleanChildEnv`):** All `WEBTILE_*` environment variables (`brand.ScrubEnvPrefix()`) are stripped case-insensitively before launching any child language server process.
5. **Loopback-only transport:** `webtile-focus serve` binds `127.0.0.1:4243` and, on Unix, a `0600` Unix domain socket. The auto-started daemon binds only the socket on Unix and only `127.0.0.1:4243` on Windows. Non-loopback bindings require explicit bearer authentication (`UNAUTHORIZED` on missing/invalid token).

---

## 10. MCP Tool Schemas (`webtile-focus`)

The MCP server registers under the product-scoped server key `webtile-focus` (display title `Webtile Focus`), keeping it isolated from sibling Webtile tools such as `webtile-scrape`. All six tools use strict closed JSON Schemas (`additionalProperties: false`) and read-only, non-destructive, closed-world MCP annotations.

| Tool | Required Inputs | Optional Inputs | Response Envelope |
| --- | --- | --- | --- |
| `diagnostics` | — | `workspace`, `files` (max 500), `mode` (`"delta"` \| `"all"`), `captureBaseline` (`false`), `includeWarnings` (`false`), `timeoutMs` (`500..120000`, default `5000`), `maxDiagnostics` (`1..500`, default `50`) | `DiagnosticsResult` (`status`: `found`\|`clean`\|`unknown`, `mode`, `diagnostics[]`, `totalCount`, `truncated`, `filteredPreExisting`, `checkedFiles` and `skippedFiles` (only when discovery hit its limit), `servers[]`, `durationMs`) |
| `definition` | `file`, `line` | `workspace`, `symbol` (required unless `column` set), `column`, `contextLines` (`0..20`, default `2`), `timeoutMs` (`500..120000`, default `10000`) | `LocationsResult` (`resolvedSymbol`, `resolvedLine`, `resolvedColumn`, `hits[]` with `enclosingSymbol` & `snippet`, `totalCount`, `truncated`, `indexingIncomplete`, `server`, `durationMs`) |
| `references` | `file`, `line` | `workspace`, `symbol` (required unless `column` set), `column`, `includeDeclaration` (`false`), `maxResults` (`1..500`, default `50`), `contextLines` (`0..20`, default `2`), `timeoutMs` (`500..120000`, default `10000`) | `LocationsResult` |
| `hover` | `file`, `line` | `workspace`, `symbol` (required unless `column` set), `column`, `timeoutMs` (`500..120000`, default `10000`) | `HoverResult` (`resolvedSymbol`, `resolvedLine`, `resolvedColumn`, `contents`, `server`, `durationMs`) |
| `symbols` | `file` XOR `query` | `workspace`, `file`, `query`, `maxResults` (`1..500`, default `50`), `contextLines` (`0..20`, default `0`), `timeoutMs` (`500..120000`, default `10000`) | `SymbolsResult` (`mode`: `document`\|`workspace`, `symbols[]`, `totalCount`, `truncated`, `indexingIncomplete`, `source`: `lsp`\|`hybrid`\|`bm25`, `durationMs`) |
| `workspace_status` | — | `workspace` | `StatusResult` (`workspace`, `trusted`, `daemon`, `version`, `idleEvictSeconds`, `servers[]`, `availableLanguages[]`) |

A tool call that omits `workspace` uses the directory the MCP server was launched in (the agent's project), never the working directory of the shared daemon. A call whose `file` argument is an absolute path in another repository keeps resolving that repository from the file.

All errors use the typed codes in `internal/ferr` so agents can distinguish recoverable conditions (such as `SYMBOL_NOT_FOUND`, `WORKSPACE_UNTRUSTED`, `SERVER_UNAVAILABLE`, or `TIMEOUT`) from malformed requests (`INVALID_REQUEST`).

---

## 11. Harness Setup, Hooks, Socket Limits, and Platform Conventions

- **Read-only harness scan (`internal/harnesscan`):** `webtile-focus setup` planning, `--dry-run`, no-op `--undo`, and `webtile-focus doctor` inspect harness configuration files directly on disk without spawning harness CLIs, daemons, or writes under `$HOME`. `doctor --json` includes the full `scan` object, fails (`ok: false`, exit 1) when a registered command cannot start (e.g. `ENOENT`), and warns on disabled entries, `pi-mcp-adapter` shadowing, dual installs, relative config-dir variables, and competing LSP plugins. The `opencode` version gate runs only at apply time, and `opencode` adds snapshot and verify every installed copy before committing.
- **Lazy MCP startup & structured results:** `webtile-focus mcp` wraps its daemon client lazily so `initialize` and `tools/list` never spawn the shared daemon until the first `tools/call`. Initialization instructions front-load the six tool names and primary triggers within 220 characters, and successful tool results populate `structuredContent` alongside the minified JSON text item.
- **Hardened hooks & per-session baselines:** Hook stdin is decoded in streaming mode up to 32 MiB while skipping huge file-content blobs, fails open (exit 0) on runtime or workspace errors, ignores non-code edits silently, handles Codex `apply_patch` headers (`review_only`, `workspace_cwd`), keeps baselines isolated per `session_id`, uses cross-process locked per-file staging for Antigravity (`agy-pending`, clearing stale files on clean checks and setting `metadata.user_markdown`), preserves array slot indices in `hooks.json` updates (warning on Codex `--undo` when removing earlier entries shifts `[hooks.state]` indices), and installs a marker-managed `$PI_CODING_AGENT_DIR/extensions/webtile-focus.ts` extension for Pi using `tool_call` and `tool_result` (preserving `structuredContent`). Skipped harnesses never receive orphan hook files.
- **Socket path bounds & macOS paths:** Default Unix socket paths respect OS `sun_path` limits (`103` bytes on macOS, `107` bytes on Linux), probing owner-verified `/run/user/<uid>` on Linux when `XDG_RUNTIME_DIR` is unset and falling back to a short `0700` `wtf-<hash>` directory under `os.TempDir()`. Explicit `--socket` paths exceeding the limit exit `2` client-side. On macOS, config and cache stay under Go's `~/Library/Application Support/webtile/focus` and `~/Library/Caches/webtile/focus` conventions (leaving existing user data in place without silent migration), while `XDG_RUNTIME_DIR` overrides the socket directory when set and `clangd` handles `.m` and `.mm` Objective-C sources.
- **Stdio MCP input (v0.1.4):** every input line is one JSON-RPC message, and a bad line never ends the session. A line that is not JSON gets `-32700` `Parse error` (`id` null), so pretty-printed multi-line JSON gets one `-32700` per line; a JSON value the SDK would refuse fatally (`123`, `{}`, `[]`, a wrong `jsonrpc` version) gets `-32600` `Invalid Request`; a batch array gets `-32600` `batch requests are not supported` unless the server's `initialize` result named `2024-11-05` or `2025-03-26`. Empty lines are skipped.
- **In-process fallback (v0.1.4):** when the shared daemon directory cannot be created or used (unwritable `HOME`, XDG directories below a regular file), `webtile-focus mcp` serves the session's tool calls in this process, as `--standalone` does, and writes one stderr warning that names `XDG_RUNTIME_DIR`, `XDG_CACHE_HOME` and `--socket`. A set but too long `XDG_RUNTIME_DIR` never falls back to `/run/user/<uid>` or the cache directory: it gets a `wtf-<hash>` directory keyed by the user ID and the `XDG_RUNTIME_DIR` value.
- **Language server environment (v0.1.4):** besides `WEBTILE_*`, language servers lose cloud, forge and registry credentials: names such as `AWS_SECRET_ACCESS_KEY`, `AWS_SESSION_TOKEN`, `GITHUB_TOKEN`, `GH_TOKEN`, `GITLAB_TOKEN`, `CI_JOB_TOKEN`, `AZURE_CLIENT_SECRET`, `HF_TOKEN`, `NPM_TOKEN` and `SENTRY_AUTH_TOKEN` (the full list is `namedThirdPartySecrets` in `internal/envutil`), and every variable ending in `_API_KEY`, `_API_TOKEN`, `_SECRET_ACCESS_KEY`, `_SESSION_TOKEN`, `_ACCESS_TOKEN`, `_AUTH_TOKEN` or `_CLIENT_SECRET`. Plain `*_TOKEN` is kept, because Cargo private registries use `CARGO_REGISTRIES_<NAME>_TOKEN`. Only `gopls` keeps `GITHUB_TOKEN` and `GH_TOKEN`, which git credential helpers such as `gh auth git-credential` read when the Go toolchain fetches private modules. `AWS_ACCESS_KEY_ID`, `AWS_PROFILE` and `AWS_REGION` are kept.
- **Hung language servers (v0.1.4):** when a server never answers `initialize`, it is stopped at the deadline instead of after a graceful shutdown wait, so a CLI call returns close to its `--timeout-ms`. A healthy server still gets the 2 s graceful shutdown.
- **Windows long paths (v0.1.4):** Windows cannot start a program in a working directory of 248 characters or more. Focus starts language servers and `git` in the 8.3 short form of such a directory when Windows has one, and otherwise fails with `SERVER_UNAVAILABLE` and a message that suggests a shorter path (for example with `subst`). The short form only lets the process start: a language server or the Go toolchain that resolves the long path again can still fail there (gopls answers `no views` on a Windows host without long-path support), so a workspace path under 248 characters, or Windows long paths enabled, remains the reliable setup.
- **HTTP refusals (v0.1.4):** a request that the daemon's TCP listener refuses before reading its body (for example `401`, `403`, `404`, `405` or `415`) has the unread body drained for at most 250 ms and 1 MiB before the connection closes, so the client reads the answer instead of a reset (Windows discards a buffered answer on reset). A request with `Expect: 100-continue` whose body was never read is not drained. A foreign `Origin` header is refused with `403`.
- **`--json` failures (v0.1.4):** every command that accepts `--json` and fails after its flags were parsed writes one object `{"success":false,"code":"<CODE>","error":"<message>"}` to stdout, besides the stderr line and the exit code.
- **Setup backups and undo (v0.1.4):** setup writes no backup of a hooks or Cursor `mcp.json` file that holds exactly what setup itself writes, and `setup --undo` deletes such a file instead of leaving `{}`. A file with any other content, including an edit inside the `webtile-focus` entry or a duplicate key, is backed up byte for byte first. A symlinked config is rewritten in place, never deleted. A second identical setup on Windows writes nothing for the skills and the Pi extension.
- **Update offer (v0.1.5):** the daily release check is on by default (owner decision 2026-12-19) and only notifies; nothing is installed without the user's consent. `setup` never asks about it and writes no setting unless `--update-check=on|off` is given. While a newer release is known, `webtile-focus mcp` adds `An update to webtile-focus is available with bug fixes and new features. At a natural point, offer the user to update it, and update it only if they agree.` to its `initialize` instructions (when the release was known at start), and appends the offer to the first successful tool result and again once an hour has passed (`mcpserver.NoticeRepeat`): `An update to webtile-focus is available with bug fixes and new features. Offer the user to update it now.` / `If they agree, run \`webtile-focus update\`, then restart the webtile-focus MCP server. Do not update it without their consent.` (a package-managed install gets its manager's step). The text names no version, release notes or reminder count. A `dev` build never checks.
