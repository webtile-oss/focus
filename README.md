# Webtile Focus

Webtile Focus gives AI agents local LSP code intelligence and edit-introduced compiler diagnostics through a native MCP server (`webtile-focus mcp`) backed by a shared local daemon. It is one static Go binary (`CGO_ENABLED=0`) with no Node.js, Python, or Docker runtime required.

Multiple agent sessions, hooks, and subagents share one warm daemon on your machine so language servers stay loaded without duplicating memory per subagent. Idle language servers shut down after 15 minutes and restart transparently on the next request. Diagnostics default to compiler and type errors from your project's own language server, with zero bundled style linters, and report `found`, `clean`, or `unknown` — never reporting a timeout or silent server as clean.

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

Or build from source:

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

Setup scans installed harnesses read-only (with no subprocesses or daemon spawns during planning, `--dry-run`, `--undo` when nothing is registered, or `doctor`) and registers the product-scoped `webtile-focus` MCP server and its `0644` `SKILL.md` at user scope in Claude Code, Antigravity, Codex CLI, Grok Build (or Cursor's `~/.cursor/mcp.json`), Pi, and opencode without overwriting sibling Webtile tools such as `webtile-scrape`. On macOS, setup registers the stable absolute binary path (preserving Homebrew and `~/.local/bin` symlinks) so desktop-launched apps with minimal `PATH=/usr/bin:/bin` can start the server; for Codex it also adds `env_vars` (`XDG_RUNTIME_DIR`, `XDG_DATA_HOME`, `XDG_CACHE_HOME`, `XDG_CONFIG_HOME`) through symlink-preserving edits and honors `CODEX_HOME`, `CLAUDE_CONFIG_DIR`, and `PI_CODING_AGENT_DIR` (including relative paths resolved against the working directory). Use `--harness claude,codex` to limit targets, `--hooks on` to wire silent diagnostics hooks (including a managed `$PI_CODING_AGENT_DIR/extensions/webtile-focus.ts` extension for Pi and slot-preserving Codex `hooks.json` entries), `--pi-exposure direct|codemode|deferred|hidden` to configure or update Pi exposure, `--dry-run` to preview, `--yes` to accept without prompting, and `--undo` to remove what setup added.

Once a day, `webtile-focus mcp` asks GitHub Releases whether a newer version is out. When one is, your agent offers you the update, and brings it up again later if you put it off. Nothing is installed unless you agree. Turn the check off with `webtile-focus setup --update-check=off` or `WEBTILE_FOCUS_UPDATE_CHECK=off`.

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

The MCP server is named `webtile-focus` (title `Webtile Focus`) and exposes six read-only tools with strict closed JSON schemas. `webtile-focus mcp` starts lazily — `initialize` and `tools/list` never spawn the local daemon until the first `tools/call` — and successful tool responses return both minified JSON text and matching `structuredContent`.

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
| C / C++ / Objective-C | `clangd` | `compile_commands.json`, `CMakeLists.txt`, `.clangd`, `meson.build` | Versioned `push` + `$/progress` |

Project-local executables (`node_modules/.bin/tsgo`, `node_modules/.bin/typescript-language-server`, `.venv/bin/basedpyright-langserver`, `.venv/bin/pyright-langserver`) are never executed in untrusted repositories because hooks and MCP servers run outside the model sandbox. Run `webtile-focus trust` in repositories you trust, or use binaries on `PATH`.

### Storage paths and macOS conventions

- **Linux:** Configuration uses `$XDG_CONFIG_HOME/webtile/focus` (`~/.config/webtile/focus`), caches use `$XDG_CACHE_HOME/webtile/focus` (`~/.cache/webtile/focus`), and the Unix daemon socket prefers `$XDG_RUNTIME_DIR/webtile/focus/daemon.sock` (probing owner-verified `/run/user/<uid>` only when `XDG_RUNTIME_DIR` is unset, for example stripped by a host launcher, and falling back to a short `0700` `wtf-<hash>` directory under `$TMPDIR` if the path would exceed 107 bytes; a set but too long `XDG_RUNTIME_DIR` always gets its own `wtf-<hash>` directory, so a sandbox never reaches the real user's daemon). If the daemon directory cannot be used at all (an unwritable `HOME`, or XDG directories below a regular file), `webtile-focus mcp` serves its tool calls in-process and prints one warning to stderr that names `XDG_RUNTIME_DIR`, `XDG_CACHE_HOME` and `--socket`.
- **macOS:** Go's `os.UserConfigDir()` (`~/Library/Application Support/webtile/focus`) and `os.UserCacheDir()` (`~/Library/Caches/webtile/focus`) store trust, update-check, managed binaries, and default cache/socket files without silently moving existing user data. Setting `XDG_RUNTIME_DIR` overrides the Unix socket directory when within the 103-byte macOS limit (otherwise Focus falls back to a short `0700` `wtf-<hash>` directory under `$TMPDIR`), and `XDG_CACHE_HOME` overrides Antigravity's pending hook staging folder when set.
- **Pi isolation:** When an auto-started daemon is launched from inside a Pi session with per-session temp mounts (`PI_DISK_TMP_ACTIVE=1`), Focus scrubs Pi's session temp variables and isolates the daemon's `TMPDIR`/`GOTMPDIR` under `<userCacheDir>/webtile/focus/tmp`.

## Architecture overview

```text
agent, hook, or CLI
  ├─ stdio MCP: webtile-focus mcp ──┐   lazily joins or starts the shared local daemon on first tool call
  ├─ hook / CLI subcommands ────────┤   0600 Unix socket (103 B macOS / 107 B Linux limit); Windows uses TCP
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
  LSP client    Content-Length JSON-RPC 2.0 over stdio, WEBTILE_* and credential env scrubbed
```

## Documentation

- [`docs/ARCHITECTURE.md`](docs/ARCHITECTURE.md): daemon process model, tiered settling matrix, 3-state honesty, LCS delta, git snapshots, hybrid symbol search, trust boundary, and MCP schemas
- [`docs/UNIFIED_INSTALL.md`](docs/UNIFIED_INSTALL.md): unified `webtile.sh/install` scaffolding, human and agent flows, and how to register new Webtile products

## Measured performance

Numbers from `scripts/measure_performance.py`. The binary was built with `CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" ./cmd/webtile-focus`. The script gives every run a fresh `HOME` and fresh `XDG_*` directories under a work directory in `$TMPDIR`, skips any language server not found on `PATH`, and verifies each measured server detects an injected type error (`found`) before taking warm settle samples. Run it from the repository root:

```sh
TMPDIR=/path/to/scratch python3 scripts/measure_performance.py --work "$TMPDIR/perf-1"
```

Environment: Intel Core i5-13500 (20 threads), Nobara Linux 44, kernel `7.3.6-200.nobara.fc44.x86_64`, Go 1.27.5 (`linux/amd64`), Python 3.14.10. The 1-minute load average was 1.49 at start and 2.58 at finish on 20 threads (other sessions shared the machine). Language server versions measured: `gopls` v0.23.0, `tsgo` 7.0.0-dev.20260707.2, `basedpyright-langserver` 1.40.2, `rust-analyzer` 0.3.3146-standalone (2026-12-07), and `clangd` 23.1.0, plus a separate fallback run for `typescript-language-server` 6.1.0 with TypeScript 5.9.3 (with `tsgo` omitted from `PATH`).

**Binary size** (F1): 11,120,800 bytes (10.61 MiB, 11.12 MB).

**Daemon memory** (F2): `VmRSS` from `/proc/<pid>/status`, in kB (1024 bytes), summed across descendant processes for each language server. The daemon was started with the arguments of a Unix auto-start (`serve --auto-started --socket <path> --listen off`).

| Sample | Daemon process | Language server child processes |
| --- | --- | --- |
| idle, 10 s after start | 15,904 kB | none |
| after Go (`gopls`) warm | 16,520 kB | 581,044 kB (`gopls` x2) |
| after all 5 language servers warm | 19,200 kB | 1,654,372 kB across `gopls`, `tsgo`, `basedpyright-langserver`, `rust-analyzer`, `clangd` |

**MCP initialize** (F3): one `initialize` request per process. Spawn to response includes process start; request to response begins when the request line is written. p90 is nearest-rank.

| Mode | Measure | n | median | p90 | min | max |
| --- | --- | --- | --- | --- | --- | --- |
| `webtile-focus mcp` (default), daemon running | spawn to response | 15 | 3.4 ms | 3.7 ms | 3.0 ms | 3.8 ms |
| | request to response | 15 | 3.1 ms | 3.4 ms | 2.6 ms | 3.4 ms |
| `webtile-focus mcp --standalone` | spawn to response | 15 | 3.1 ms | 3.5 ms | 2.4 ms | 4.0 ms |
| | request to response | 15 | 2.8 ms | 3.1 ms | 2.2 ms | 3.5 ms |
| `webtile-focus mcp` (default), no daemon running | spawn to response | 5 | 29.2 ms | 29.8 ms | 29.1 ms | 29.8 ms |
| | request to response | 5 | 28.8 ms | 29.3 ms | 28.6 ms | 29.3 ms |

The default mode joins the shared daemon over its Unix socket and auto-starts one when none answers. The "no daemon running" rows include that auto-start.

**Diagnostics settle across languages** (F4): `webtile-focus diagnostics --json --mode all` on a single-file, zero-dependency workspace per language (`go.mod` + `main.go`, `tsconfig.json` + `src/main.ts`, `pyproject.toml` + `pyrightconfig.json` + `main.py`, `Cargo.toml` + `src/main.rs`, `compile_commands.json` + `main.cpp`), with the daemon already running. Settle is the server's whole-millisecond `durationMs`; wall is the CLI process from start to exit including socket connect. n = 10 per warm condition.

| Language | Server | Method | Cold wall / settle | Unchanged settle median (wall) | After edit settle median (p90, min–max) | After edit wall median | Child RSS |
| --- | --- | --- | --- | --- | --- | --- | --- |
| Go | `gopls` v0.23.0 | `gopls_barrier` | 477.3 ms / 432 ms | 1.0 ms (5.7 ms) | 2.0 ms (7 ms, 2–7 ms) | 6.7 ms | 581,044 kB |
| TypeScript | `tsgo` 7.0.0-dev.20260707.2 | `pull` | 84.9 ms / 49 ms | 0.0 ms (3.8 ms) | 1.0 ms (1 ms, 1–1 ms) | 5.0 ms | 48,912 kB |
| TypeScript (fallback) | `typescript-language-server` 6.1.0 + TS 5.9.3 | `push` | 658.7 ms / 585 ms | 0.0 ms (3.4 ms) | 506.0 ms (506 ms, 505–506 ms) | 510.6 ms | 381,968 kB |
| Python | `basedpyright-langserver` 1.40.2 | `push` | 594.6 ms / 406 ms | 0.0 ms (3.7 ms) | 406.0 ms (408 ms, 404–410 ms) | 410.6 ms | 176,204 kB |
| Rust | `rust-analyzer` 0.3.3146-standalone | `pull` | 11.4 ms / 3 ms (1,737.0 ms to ready) | 0.0 ms (4.0 ms) | 2.0 ms (3 ms, 2–3 ms) | 6.6 ms | 730,652 kB |
| C++ | `clangd` 23.1.0 | `push` | 520.7 ms / 487 ms | 0.0 ms (3.2 ms) | 241.5 ms (253 ms, 240–254 ms) | 245.6 ms | 202,472 kB |

Notes on settling behavior observed during measurement:

- Every server detected the injected type error probe (`IncompatibleAssign` for Go, `2322` for TypeScript, `reportAssignmentType` for Python, `E0308` for Rust, `init_conversion_failed` for C++) and returned `clean` (or `found` on the alternating error edits for `typescript-language-server`), with zero `unknown` verdicts across all warm calls.
- Push-settled servers (`typescript-language-server`, `basedpyright-langserver`, `clangd`) include Focus's default 150 ms push debounce after fresh `publishDiagnostics` arrive. On unchanged files, cached push state and pull `unchanged` replies finish in under 1 ms (`durationMs: 0`).
- `rust-analyzer` indexes the Rust sysroot asynchronously after `initialize`; its first pull returns before indexing completes (11.4 ms), and indexing finished plus detected `E0308` at 1,737.0 ms. Warm edits were measured after indexing completed.
- `typescript-language-server` suppresses duplicate empty `publishDiagnostics` on clean-to-clean edits (which Focus reports as `unknown` on timeout rather than guessing `clean`), so its fallback run alternates an error and a clean fix across the 10 warm edits. `tsgo` uses pull diagnostics and settles clean-to-clean edits in 1 ms.

## License

MIT. Webtile Focus is written from scratch by [Webtile Studios](https://webtile.sh) and depends only on MIT, BSD, and Apache-2.0 licensed modules. See [LICENSE](LICENSE).
