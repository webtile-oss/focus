# Webtile Focus

Webtile Focus gives AI agents local LSP code intelligence and edit-introduced compiler diagnostics through a native MCP server (`webtile-focus mcp`) backed by a shared local daemon. It is one static Go binary (`CGO_ENABLED=0`) with no Node.js, Python, or Docker runtime required.

Multiple agent sessions, hooks, and subagents share one warm daemon on your machine so language servers stay loaded without duplicating memory per subagent. Idle language servers shut down after 15 minutes and restart transparently on the next request. Diagnostics default to compiler and type errors from your project's own language server, with zero bundled style linters, and report `found`, `clean`, or `unknown` — never reporting a timeout or silent server as clean.

Pre-release: version 0.1.0 is not published yet. Until it is, build from source with Go (below).

## Install

All Webtile products share one unified installer. Its interactive menu offers `scrape`, `focus`, `search`, and `track`.

macOS and Linux:

```sh
curl -fsSL https://webtile.sh/install | sh
```

Windows, in PowerShell 5.1 or 7:

```powershell
irm https://webtile.sh/install.ps1 | iex
```

Scripts and coding agents have no terminal to answer the menu. Without a terminal the bare commands install nothing and print the catalog, so name the product instead:

```sh
curl -fsSL https://webtile.sh/install | sh -s -- --products focus --yes
```

```powershell
& ([scriptblock]::Create((irm https://webtile.sh/install.ps1))) -Products focus -Yes
```

The full flag reference is in [`docs/UNIFIED_INSTALL.md`](docs/UNIFIED_INSTALL.md).

Standalone installer for `webtile-focus` only:

```sh
curl -fsSL https://raw.githubusercontent.com/webtile-oss/focus/main/scripts/install.sh | sh
```

```powershell
irm https://raw.githubusercontent.com/webtile-oss/focus/main/scripts/install.ps1 | iex
```

Every installer verifies the release archive against `checksums.txt`, installs into your user folder (`~/.local/bin`, or `%LOCALAPPDATA%\Programs\webtile` / `webtile-focus`), updates `PATH` once when needed, and runs `webtile-focus setup`.

Until 0.1.0 ships, build from source:

```sh
go install github.com/webtile-oss/focus/cmd/webtile-focus@latest
webtile-focus setup
```

<details>
<summary>Other ways to install, and installer options</summary>

| Method | Install | Update |
| --- | --- | --- |
| Homebrew (macOS, Linux) | `brew install webtile-oss/tap/webtile-focus` | `brew upgrade webtile-focus` |
| Scoop (Windows) | `scoop bucket add webtile-oss https://github.com/webtile-oss/scoop-bucket`<br>`scoop install webtile-oss/webtile-focus` | `scoop update webtile-focus` |
| Go 1.27 or later | `go install github.com/webtile-oss/focus/cmd/webtile-focus@latest` | the same command |
| Standalone binary | an archive from [Releases](https://github.com/webtile-oss/focus/releases) | replace the binary |

After a package manager install, run `webtile-focus setup` to connect your agents.

Installer options: `PRODUCTS`, `VERSION`, `VERSION_FOCUS`, `INSTALL_DIR`, `BASE_URL`, and `NO_SETUP=1` override defaults; `--no-setup`, `--add-to-path`, and `--no-modify-path` control setup and shell profile edits. Installers refuse to run as root or Administrator unless `ALLOW_ROOT=1`, and refuse to overwrite package-manager paths, symlinks, files owned by another user, or files that are not a `webtile-focus` binary unless `FORCE=1`. Windows ARM64 installs the amd64 build, which runs under emulation.

</details>

## Connect your agents

```sh
webtile-focus setup
```

Setup registers the product-scoped `webtile-focus` MCP server and its `SKILL.md` at user scope in Claude Code, Codex CLI, Grok Build (or Cursor's `~/.cursor/mcp.json`), Pi, and opencode without overwriting sibling Webtile tools such as `webtile-scrape`. Use `--harness claude,codex` to limit targets, `--dry-run` to preview, `--yes` to accept without prompting, and `--undo` to remove what setup added.

<details>
<summary>Register by hand</summary>

```sh
claude mcp add --scope user webtile-focus -- webtile-focus mcp
codex mcp add webtile-focus -- webtile-focus mcp
grok mcp add webtile-focus -- webtile-focus mcp
pi mcp add webtile-focus -- webtile-focus mcp
opencode mcp add webtile-focus --global -- webtile-focus mcp
```

Any other MCP client takes the same command in its JSON configuration:

```json
{
  "mcpServers": {
    "webtile-focus": { "command": "webtile-focus", "args": ["mcp"] }
  }
}
```

</details>

## MCP tools

The MCP server is named `webtile-focus` (title `Webtile Focus`) and exposes six read-only tools with strict closed JSON schemas:

| Tool | Key Inputs | Returns |
| --- | --- | --- |
| `diagnostics` | `workspace`, `files`, `mode` (`delta` \| `all`), `captureBaseline`, `includeWarnings`, `timeoutMs`, `maxDiagnostics` | 3-state verdict (`found`, `clean`, or `unknown`), new or all diagnostics, `filteredPreExisting` count, and per-server settling status. |
| `definition` | `file`, `line` (1-based), `symbol` (or `column`), `contextLines` (default `2`) | Semantic definition locations with `enclosingSymbol` and `±2` lines of inline source context. |
| `references` | `file`, `line` (1-based), `symbol` (or `column`), `includeDeclaration`, `maxResults`, `contextLines` | Workspace-wide semantic references with `enclosingSymbol`, inline context, and `indexingIncomplete` notice if a server is still indexing. |
| `hover` | `file`, `line` (1-based), `symbol` (or `column`) | Resolved type signature and documentation for the symbol. |
| `symbols` | `file` (document outline) or `query` (workspace search), `maxResults`, `contextLines` | File outline or hybrid workspace symbol search (LSP + identifier-splitting BM25). |
| `workspace_status` | `workspace` | Running/available language servers, indexing state, settle strategies, and workspace trust status. |

Symbols are addressed by `{file, line, symbol}` (1-based line) so models never compute 0-based UTF-16 column offsets. Keep using `rg` or `grep` for distinctive literal strings, comments, log lines, and config keys — semantic `references` intentionally ignores comments and string literals.

## CLI and hooks

Every MCP capability is also available from the terminal and agent hooks:

```sh
webtile-focus mcp                                            # stdio MCP server (joins or starts local daemon)
webtile-focus serve                                          # run shared daemon on 127.0.0.1:4243 (+ Unix socket on Unix)
webtile-focus diagnostics                                    # check edit-introduced compiler/type errors
webtile-focus definition --file main.go --line 42 --symbol ServeHTTP
webtile-focus references --file main.go --line 42 --symbol ServeHTTP
webtile-focus hover --file main.go --line 42 --symbol ServeHTTP
webtile-focus symbols --query ServeHTTP                      # hybrid LSP + BM25 workspace symbol search
webtile-focus status                                         # daemon and language server health
webtile-focus stop                                           # stop the local daemon cleanly
webtile-focus trust                                          # trust the current workspace for project-local LSP binaries
webtile-focus doctor                                         # check installed language servers, trust, and daemon state
webtile-focus hook                                           # harness PreToolUse/PostToolUse diagnostics hook entrypoint
webtile-focus setup                                          # connect agent harnesses
webtile-focus version                                        # build and version info
```

## Supported language servers and settling

Webtile Focus inspects your workspace root markers and resolves servers in order: project-local binaries (trusted workspaces only via `webtile-focus trust`), managed cache (`<userCacheDir>/webtile/focus/bin`), then `PATH`.

| Language | Server (preference order) | Root Markers | Settle Strategy |
| --- | --- | --- | --- |
| Go | `gopls` | `go.work`, `go.mod` | `gopls_barrier` (`workspace/executeCommand` `gopls.diagnose_files`) |
| TypeScript / JavaScript | `tsgo --lsp --stdio`, then `typescript-language-server --stdio` (`useSyntaxServer: "never"`) | `tsconfig.json`, `jsconfig.json`, `package.json` | `pull` (`textDocument/diagnostic`) for `tsgo`; versioned `push` + `$/progress` for `typescript-language-server` |
| Python | `basedpyright-langserver --stdio`, then `pyright-langserver --stdio` | `pyproject.toml`, `pyrightconfig.json`, `setup.py`, `requirements.txt` | Versioned `push` (`versionSupport: true`) + `$/progress` |
| Rust | `rust-analyzer` | `Cargo.toml` | `pull` (`textDocument/diagnostic`) |
| C / C++ | `clangd` | `compile_commands.json`, `CMakeLists.txt`, `.clangd`, `meson.build` | Versioned `push` + `$/progress` |

Project-local executables (`node_modules/.bin/tsgo`, `node_modules/.bin/typescript-language-server`, `.venv/bin/basedpyright-langserver`, `.venv/bin/pyright-langserver`) are never executed in untrusted repositories because hooks and MCP servers run outside the model sandbox. Run `webtile-focus trust` in repositories you trust, or use binaries on `PATH`.

## Architecture overview

```text
agent, hook, or CLI
  ├─ stdio MCP: webtile-focus mcp ──┐   starts or joins the shared local daemon
  ├─ hook / CLI subcommands ────────┤   0600 Unix socket; Windows uses TCP
  └─ HTTP 127.0.0.1:4243 (/mcp,/v1) ┘
                                    ▼
  engine        per-workspace server pool (15 m idle eviction, 64 open-doc LRU),
                pre-request disk-stat sync so external edits never go stale
  snapshot      private GIT_INDEX_FILE snapshots (never touches .git/index or stash),
                bounded stat + SHA-256 fallback outside git
  delta         LCS line-mapped diff across all severities (errors + warnings),
                suppresses unchanged or line-shifted baseline diagnostics
  settling      Tier 1 pull | Tier 2 gopls.diagnose_files | Tier 3 versioned push + $/progress
                strict 3-state verdict: found | clean | unknown
  symsearch     hybrid LSP + identifier-splitting BM25 with pluggable Scorer for RRF
  LSP client    Content-Length JSON-RPC 2.0 over stdio, WEBTILE_* env scrubbed
```

## Documentation

- [`docs/ARCHITECTURE.md`](docs/ARCHITECTURE.md): daemon process model, tiered settling matrix, 3-state honesty, LCS delta, git snapshots, hybrid symbol search, trust boundary, and MCP schemas
- [`docs/UNIFIED_INSTALL.md`](docs/UNIFIED_INSTALL.md): unified `webtile.sh/install` scaffolding, human and agent flows, and how to register new Webtile products

## Measured performance

Numbers from `scripts/measure_performance.py` at commit 95d5245, the commit that contains the script. The binary was built with `CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" ./cmd/webtile-focus`. The script gives every run a fresh HOME and fresh XDG_* directories under a work directory in `$TMPDIR`, so each language server starts with an empty Go build cache. Run it from the repository root:

```sh
TMPDIR=/path/to/scratch python3 scripts/measure_performance.py --work "$TMPDIR/perf-1"
```

Environment: Intel Core i5-13500 (20 threads), Nobara Linux 44, kernel 7.3.6, Go 1.27.4, gopls v0.23.0. Other sessions shared the machine during the run; the 1-minute load average was 7.2 on 20 threads when it finished, so these figures do not come from an idle machine. Two earlier runs of the script, at commits 5bbef74 and 416d5e2, gave warm gopls settle medians of 1.0 and 3.5 ms for an unchanged file, and 3.0 and 8.5 ms after an edit. Treat the warm figures as approximate.

**Binary size** (F1): 11,108,512 bytes (10.59 MiB, 11.11 MB).

**Daemon memory** (F2): `VmRSS` from `/proc/<pid>/status`, in kB (1024 bytes). The daemon was started with the arguments of a Unix auto-start (`serve --auto-started --socket <path> --listen off`).

| Sample | Daemon process | gopls child process |
| --- | --- | --- |
| idle, 10 s after start | 15,888 kB | none |
| after one Go diagnostics request (n = 1) | 16,116 kB | 635,716 kB |

The first Go request took 440 ms wall-clock, with gopls settling in 402 ms. That call also starts gopls and builds its workspace state.

**MCP initialize** (F3): one `initialize` request per process. Spawn to response includes process start. Request to response begins when the request line is written. p90 is nearest-rank.

| Mode | Measure | n | median | p90 | min | max |
| --- | --- | --- | --- | --- | --- | --- |
| `webtile-focus mcp` (default), daemon running | spawn to response | 15 | 4.2 ms | 7.7 ms | 3.3 ms | 10.3 ms |
| | request to response | 15 | 3.8 ms | 6.4 ms | 2.7 ms | 9.3 ms |
| `webtile-focus mcp --standalone` | spawn to response | 15 | 3.8 ms | 5.1 ms | 3.3 ms | 7.8 ms |
| | request to response | 15 | 3.4 ms | 4.3 ms | 2.9 ms | 7.0 ms |
| `webtile-focus mcp` (default), no daemon running | spawn to response | 5 | 29.7 ms | 30.0 ms | 29.4 ms | 30.0 ms |
| | request to response | 5 | 29.4 ms | 29.7 ms | 29.1 ms | 29.7 ms |

The default mode joins the shared daemon over its Unix socket and auto-starts one when none answers. The "no daemon running" rows include that auto-start.

**Warm diagnostics settle, Go** (F4): `webtile-focus diagnostics --json --mode all` on a Go module with one `main` package and no dependencies, with the daemon already running. Settle is the gopls `durationMs` the server reports, in whole milliseconds. Wall is the CLI process from start to exit, including the socket connect. n = 10 per row.

| Condition | settle median | settle p90 | settle min | settle max | wall median |
| --- | --- | --- | --- | --- | --- |
| file unchanged between calls | 1.0 ms | 2 ms | 1 ms | 10 ms | 6.5 ms |
| one line written before each call | 3.0 ms | 3 ms | 2 ms | 8 ms | 7.9 ms |

Not measured:

- TypeScript, Python and C/C++: the servers `tsgo`, `typescript-language-server`, `basedpyright-langserver`, `pyright-langserver` and `clangd` are not installed on this machine.
- Rust: `rust-analyzer` is not installed. The `~/.cargo/bin/rust-analyzer` file is a rustup proxy, and the stable toolchain has no rust-analyzer component, so there are no Rust figures.

## License

MIT. Webtile Focus is written from scratch by [Webtile Studios](https://webtile.sh) and depends only on MIT, BSD, and Apache-2.0 licensed modules. See [LICENSE](LICENSE).
