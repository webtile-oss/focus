// Package harnesscan reads what the agent tools on a machine (Claude Code, Antigravity, Codex CLI, Grok Build, Cursor,
// Pi and opencode) have configured for one Webtile product, and reports problems that keep the product from working
// there: a second install that shadows the first, a server entry that is disabled or points at a missing file, a
// configuration file that another tool or extension overrides, a bare command that a desktop launcher cannot find, and
// servers and plugins that compete with the product.
//
// # Contract
//
// The scan is read-only and cheap enough for doctor, for the plan that setup prints, and for setup --undo:
//
//   - No subprocess. Nothing in this package imports os/exec. A harness binary is found by looking at the file system and
//     is never run, so no version is read, no MCP server is started and no daemon is launched.
//   - No network and no socket. The package imports neither net nor syscall.
//   - No write. The package only opens, stats, lists and reads. A scan leaves the home directory byte for byte as it was.
//   - No secrets. The scan opens only the configuration files that name MCP servers, plugins, packages and skills (the
//     list is in probes.go). It never opens an authentication or credential file (auth.json, .credentials.json, the
//     Antigravity OAuth token, mcp_credentials.json, keychains). The results have no field for environment values, headers,
//     arguments, tokens or the user information of a URL, so such a value cannot be printed. A file that also holds an
//     account profile, such as Claude Code's .claude.json, is decoded for its MCP server entries only.
//   - Bounded. A file larger than MaxFileBytes is not read and is reported instead; only regular files are read.
//   - Standard library only, and no import of any other package of the module. The product-specific facts arrive in a
//     Product value, so the same source builds in every Webtile product.
//
// # Reading the result
//
// Scan returns one Harness per tool, installed or not. Harness.Servers lists the product's own entries in every scope
// (user, local, project, plus the scopes of a shadowing configuration), so a caller can tell whether the entry that setup
// manages exists, without asking the tool. Harness.Findings lists the problems, each with a stable code, a severity and a
// message that names the file or binary. The codes are part of the contract: callers and tests match on them.
//
// # Shared source
//
// This package is the reference copy. The other Webtile products (focus, track, search) carry it unchanged, so a change
// here is a change in all of them: keep the package free of product names, and keep the tests with it.
package harnesscan
