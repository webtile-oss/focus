// Package cli implements the webtile-focus command-line interface and subcommand dispatch.
//
// Command output goes to stdout and logs/errors go to stderr. In stdio MCP mode, stdout carries
// strictly JSON-RPC frames.
package cli

import (
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/webtile-oss/focus/internal/brand"
	"github.com/webtile-oss/focus/internal/version"
)

const (
	exitOK      = 0
	exitFailure = 1
	exitUsage   = 2
)

const (
	groupPlatform = "platform"
	groupCode     = "code"
)

// command describes one registered CLI subcommand and its execution handler.
type command struct {
	name    string
	group   string
	summary string
	run     func(args []string, stdin io.Reader, stdout, stderr io.Writer) int
}

// commands is the single registry of webtile-focus CLI subcommands.
var commands = []command{
	{
		name:    "mcp",
		group:   groupPlatform,
		summary: "Run stdio MCP server (joins or starts the shared local daemon).",
		run:     runMCP,
	},
	{
		name:    "serve",
		group:   groupPlatform,
		summary: "Run the shared local HTTP + Streamable HTTP MCP + Unix socket daemon.",
		run:     func(args []string, _ io.Reader, _, stderr io.Writer) int { return runServe(args, stderr) },
	},
	{
		name:    "setup",
		group:   groupPlatform,
		summary: "Connect webtile-focus MCP server and SKILL.md to agent harnesses (Claude Code, Codex, Grok Build, Pi, opencode).",
		run:     func(args []string, _ io.Reader, stdout, stderr io.Writer) int { return runSetup(args, stdout, stderr) },
	},
	{
		name:    "diagnostics",
		group:   groupCode,
		summary: "Check edit-introduced or all compiler/language-server diagnostics.",
		run: func(args []string, _ io.Reader, stdout, stderr io.Writer) int {
			return runDiagnostics(args, stdout, stderr)
		},
	},
	{
		name:    "definition",
		group:   groupCode,
		summary: "Resolve semantic go-to-definition for a symbol with inline source context.",
		run: func(args []string, _ io.Reader, stdout, stderr io.Writer) int {
			return runDefinition(args, stdout, stderr)
		},
	},
	{
		name:    "references",
		group:   groupCode,
		summary: "Find workspace-wide semantic references to a symbol with inline source context.",
		run: func(args []string, _ io.Reader, stdout, stderr io.Writer) int {
			return runReferences(args, stdout, stderr)
		},
	},
	{
		name:    "hover",
		group:   groupCode,
		summary: "Show resolved type signature and documentation for a symbol.",
		run:     func(args []string, _ io.Reader, stdout, stderr io.Writer) int { return runHover(args, stdout, stderr) },
	},
	{
		name:    "symbols",
		group:   groupCode,
		summary: "Inspect a file symbol outline (--file) or search workspace symbols (--query).",
		run: func(args []string, _ io.Reader, stdout, stderr io.Writer) int {
			return runSymbols(args, stdout, stderr)
		},
	},
	{
		name:    "status",
		group:   groupPlatform,
		summary: "Show daemon health and workspace language server status.",
		run:     func(args []string, _ io.Reader, stdout, stderr io.Writer) int { return runStatus(args, stdout, stderr) },
	},
	{
		name:    "stop",
		group:   groupPlatform,
		summary: "Gracefully stop the running local daemon.",
		run:     func(args []string, _ io.Reader, stdout, stderr io.Writer) int { return runStop(args, stdout, stderr) },
	},
	{
		name:    "daemon",
		group:   groupPlatform,
		summary: "Manage the shared local daemon (run, status, stop).",
		run:     func(args []string, _ io.Reader, stdout, stderr io.Writer) int { return runDaemon(args, stdout, stderr) },
	},
	{
		name:    "trust",
		group:   groupPlatform,
		summary: "Trust, list, or revoke workspaces for project-local language server binaries.",
		run:     func(args []string, _ io.Reader, stdout, stderr io.Writer) int { return runTrust(args, stdout, stderr) },
	},
	{
		name:    "doctor",
		group:   groupPlatform,
		summary: "Check runtime info, workspace trust, language servers, daemon health, and agent harnesses.",
		run:     func(args []string, _ io.Reader, stdout, stderr io.Writer) int { return runDoctor(args, stdout, stderr) },
	},
	{
		name:    "hook",
		group:   groupPlatform,
		summary: "Harness PreToolUse/PostToolUse diagnostics hook entrypoint.",
		run:     runHook,
	},
	{
		name:    "update",
		group:   groupPlatform,
		summary: "Update the standalone binary from GitHub Releases.",
		run:     func(args []string, _ io.Reader, stdout, stderr io.Writer) int { return runUpdate(args, stdout, stderr) },
	},
	{
		name:    "version",
		group:   groupPlatform,
		summary: "Print build version, commit SHA, Go version, and platform.",
		run: func(args []string, _ io.Reader, stdout, stderr io.Writer) int {
			return runVersion(args, stdout, stderr)
		},
	},
}

// Execute runs the webtile-focus subcommand named in args using stdin, stdout, and stderr,
// returning the process exit code (0 ok, 1 failure, 2 usage).
func Execute(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if stdin == nil {
		stdin = os.Stdin
	}
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}

	global := flag.NewFlagSet(brand.BinaryName, flag.ContinueOnError)
	global.SetOutput(io.Discard)
	helpShort := global.Bool("h", false, "show usage")
	helpLong := global.Bool("help", false, "show usage")
	versionShort := global.Bool("v", false, "print version")
	versionLong := global.Bool("version", false, "print version")

	if err := global.Parse(args); err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		return exitUsage
	}
	if *helpShort || *helpLong {
		printUsage(stdout)
		return exitOK
	}
	if *versionShort || *versionLong {
		return runVersion(global.Args(), stdout, stderr)
	}

	rest := global.Args()
	if len(rest) == 0 {
		printUsage(stdout)
		return exitUsage
	}
	return dispatch(rest[0], rest[1:], stdin, stdout, stderr)
}

// dispatch looks up name in commands and executes its handler.
func dispatch(name string, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	for _, c := range commands {
		if c.name == name {
			return c.run(args, stdin, stdout, stderr)
		}
	}
	_, _ = fmt.Fprintf(stderr, "%s: unknown command %s\n", brand.BinaryName, name)
	return exitUsage
}

// runVersion implements "webtile-focus version", "--version", and "-v".
func runVersion(args []string, stdout, stderr io.Writer) int {
	if len(args) == 1 && (args[0] == "-h" || args[0] == "--help") {
		_, _ = fmt.Fprintf(stderr, "Usage:\n  %s version\n", brand.BinaryName)
		return exitOK
	}
	if len(args) > 0 {
		_, _ = fmt.Fprintf(stderr, "%s: version takes no arguments\n", brand.BinaryName)
		return exitUsage
	}
	_, _ = fmt.Fprintln(stdout, version.Info())
	return exitOK
}

// printUsage writes the top-level CLI usage overview to w.
func printUsage(w io.Writer) {
	_, _ = fmt.Fprintf(w, "%s (%s) — %s\n", brand.ProductFocus.Title, brand.BinaryName, brand.Tagline)
	_, _ = fmt.Fprintln(w)
	_, _ = fmt.Fprintln(w, "Usage:")
	_, _ = fmt.Fprintf(w, "  %s <command> [flags]\n", brand.BinaryName)
	_, _ = fmt.Fprintln(w)
	_, _ = fmt.Fprintln(w, "Code intelligence commands:")
	for _, c := range commands {
		if c.group == groupCode {
			_, _ = fmt.Fprintf(w, "  %-12s %s\n", c.name, c.summary)
		}
	}
	_, _ = fmt.Fprintln(w)
	_, _ = fmt.Fprintln(w, "Platform commands:")
	for _, c := range commands {
		if c.group == groupPlatform {
			_, _ = fmt.Fprintf(w, "  %-12s %s\n", c.name, c.summary)
		}
	}
}
