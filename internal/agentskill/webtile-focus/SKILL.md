---
name: webtile-focus
description: Local LSP code intelligence and edit-introduced compiler diagnostics on this machine. Use Webtile Focus (webtile-focus) via MCP tools diagnostics, definition, references, hover, symbols, and workspace_status when finding cross-file references with high name collision, resolving types/interfaces, checking compiler or type errors introduced by an edit, or searching workspace symbols. Keep using grep/rg for simple distinctive string lookups and comments/strings.
---
<!-- webtile-focus:managed v1, written by webtile-focus setup; removed by webtile-focus setup --undo -->

# Webtile Focus

Webtile Focus is a single-binary LSP daemon and native MCP server shared across agent sessions so language servers stay warm without duplicating memory per subagent.

Use the MCP tools from the `webtile-focus` server when connected: `diagnostics`, `definition`, `references`, `hover`, `symbols`, and `workspace_status`. Otherwise run the matching `webtile-focus` CLI command in a shell.

## When to use Webtile Focus vs grep

- **Use `references` / `definition` / `hover`** when symbol names collide across files (common method names like `Get`, `Init`, `Parse`, `Handle`, interface implementations, re-exports, or typed signatures).
- **Use `diagnostics`** after multi-file or typed edits to catch newly introduced compiler/type errors immediately. It reports `"found"`, `"clean"`, or `"unknown"` — never treating a timeout as clean.
- **Keep using `rg` / `grep`** for unique literal strings, config keys, comments, or log messages (semantic references intentionally skip comments and strings).

## Addressing symbols (no column counting)

Pass `{"file": "path/to/file.go", "line": 42, "symbol": "ServeHTTP"}` — Webtile Focus resolves the exact UTF-16 column automatically and returns `±2` lines of inline source context on every hit.

## Installing other Webtile products

Webtile products share one unified installer:

```sh
curl -fsSL https://webtile.sh/install | sh -s -- --list
curl -fsSL https://webtile.sh/install | sh -s -- --products scrape,focus --yes
```

## Updates

When a tool result says that an update to `webtile-focus` is available, offer it to the user: it brings bug fixes and new features. Update only if they agree, the way the result says.
