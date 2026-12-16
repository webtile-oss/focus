package setup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/webtile-oss/focus/internal/brand"
)

// setupTool describes how setup connects one coding agent harness. Setup runs the harness's own
// CLI commands to add or remove the server and does not edit harness config files, except for the
// Cursor fallback file when grok is not installed, the env_vars line of Codex's entry, and managed
// hook files. The current state of every harness comes from the read-only harness scan.
type setupTool struct {
	// name is the --harness value that selects this tool.
	name string
	// aliases lists additional accepted --harness values that map to this tool.
	aliases []string
	// label is the human-readable name printed in setup output.
	label string
	// bin is the executable searched on PATH.
	bin string
	// skillDir is the relative skills directory for this harness (for example .claude/skills).
	skillDir string
	// addArgs builds the arguments that register the webtile-focus MCP server.
	addArgs func(command string) []string
	// removeArgs removes the webtile-focus MCP server. Nil means manual removal only.
	removeArgs []string
	// manualRemove is the manual removal instruction when removeArgs is nil.
	manualRemove string
	// gate checks version prerequisites just before adding (never during planning). Nil means no gate.
	gate func(ctx context.Context, env Env, dir, bin string) (string, error)
	// addedText matches CLI output indicating the server is already registered in the managed scope.
	addedText string
	// missingText matches CLI output indicating the server is not registered in the managed scope.
	missingText string
	// repair marks a tool whose broken entry setup can replace (either in place or via remove+add).
	repair bool
	// removeFirst marks a tool whose add fails for an existing entry, so repair removes it first.
	removeFirst bool
	// forwardEnv marks a tool that starts MCP servers with a scrubbed environment unless env_vars lists forwarded names.
	forwardEnv bool
	// cursorFallback enables falling back to ~/.cursor/mcp.json when bin is not on PATH.
	cursorFallback bool
	// next is the post-setup user instruction printed when connected.
	next string
	// verifiedAdd snapshots global config files before add, verifies that the active copy of the tool
	// can read the result (restoring the previous files if it cannot), and reports any incompatible or
	// failing secondary copies as advisory notes.
	verifiedAdd bool
}

// scopeNote formats an advisory note when webtile-focus also exists in other scopes.
func scopeNote(scopes []string) string {
	if len(scopes) == 0 {
		return ""
	}
	return setupServerName + " is also in " + strings.Join(scopes, " and ") + " scope, which setup leaves alone"
}

// matches reports whether name matches t's canonical name or any of its aliases.
func (t setupTool) matches(name string) bool {
	return t.name == name || slices.Contains(t.aliases, name)
}

// piMCPDescription is the one-line server summary registered with Pi so codemode and deferred
// modes describe webtile-focus on Turn 1 before the server finishes connecting.
const piMCPDescription = "Local LSP code intelligence (diagnostics, definition, references, hover, symbols) with shared warm daemons."

// setupTools lists all supported harnesses in canonical order.
var setupTools = []setupTool{
	{
		name:     "claude",
		label:    "Claude Code (claude)",
		bin:      "claude",
		skillDir: claudeSkillsDir,
		addArgs: func(command string) []string {
			return []string{"mcp", "add", "--scope", "user", setupServerName, "--", command, setupMCPArg}
		},
		removeArgs:  []string{"mcp", "remove", "--scope", "user", setupServerName},
		addedText:   "already exists in user config",
		missingText: fmt.Sprintf(`No MCP server named %q in user scope`, setupServerName),
		repair:      true,
		removeFirst: true,
		next:        "restart Claude Code",
	},
	{
		name:     "agy",
		aliases:  []string{"antigravity"},
		label:    "Antigravity (agy)",
		bin:      "agy",
		skillDir: agySkillsDir,
		addArgs: func(command string) []string {
			return []string{"mcp", "add", setupServerName, "--", command, setupMCPArg}
		},
		removeArgs:  []string{"mcp", "remove", setupServerName},
		missingText: fmt.Sprintf(`MCP server %q not found`, setupServerName),
		repair:      true,
		next:        "start a new Antigravity session",
	},
	{
		name:     "codex",
		label:    "Codex CLI (codex)",
		bin:      "codex",
		skillDir: codexSkillsDir,
		addArgs: func(command string) []string {
			return []string{"mcp", "add", setupServerName, "--", command, setupMCPArg}
		},
		removeArgs:  []string{"mcp", "remove", setupServerName},
		missingText: fmt.Sprintf("No MCP server named '%s' found", setupServerName),
		repair:      true,
		forwardEnv:  true,
		next:        "start a new Codex session",
	},
	{
		name:     "grok",
		aliases:  []string{"cursor"},
		label:    "Grok Build (grok)",
		bin:      "grok",
		skillDir: agentsSkillsDir,
		addArgs: func(command string) []string {
			return []string{"mcp", "add", setupServerName, "--", command, setupMCPArg}
		},
		removeArgs:     []string{"mcp", "remove", setupServerName},
		cursorFallback: true,
		next:           "restart Grok Build",
	},
	{
		name:     "pi",
		label:    "Pi (pi)",
		bin:      "pi",
		skillDir: piSkillsDir,
		addArgs: func(command string) []string {
			return []string{"mcp", "add", setupServerName, "--description", piMCPDescription, "--", command, setupMCPArg}
		},
		removeArgs:  []string{"mcp", "remove", setupServerName},
		missingText: fmt.Sprintf(`No global MCP server named %q`, setupServerName),
		repair:      true,
		next:        "run /reload in each open Pi session",
	},
	{
		name:     "opencode",
		label:    "opencode (opencode)",
		bin:      "opencode",
		skillDir: agentsSkillsDir,
		addArgs: func(command string) []string {
			return []string{"mcp", "add", setupServerName, "--global", "--", command, setupMCPArg}
		},
		manualRemove: fmt.Sprintf(`delete the %q key from the "servers" object under "mcp" in ~/.config/opencode/opencode.json (or opencode.jsonc, whichever holds it); opencode has no remove command`, setupServerName),
		gate:         opencodeGate,
		next:         "restart opencode",
		verifiedAdd:  true,
	},
}

// harnessLabel returns the printed label of the harness named name, or name itself when unknown.
func harnessLabel(name string) string {
	for _, tool := range setupTools {
		if tool.name == name {
			return tool.label
		}
	}
	return name
}

// piAddArgsWithExposure returns the "pi mcp add" arguments with --description and an optional --exposure mode.
func piAddArgsWithExposure(command, exposure string) []string {
	args := []string{"mcp", "add", setupServerName, "--description", piMCPDescription}
	if exposure != "" {
		args = append(args, "--exposure", exposure)
	}
	return append(args, "--", command, setupMCPArg)
}

// defaultRunCommand executes bin with args in dir with environ without a shell, with stdin closed
// so a CLI cannot prompt interactively.
func defaultRunCommand(ctx context.Context, dir, bin string, args, environ []string) (CommandResult, error) {
	if dir == "" {
		return CommandResult{}, errors.New("no folder to run " + bin + " in")
	}
	runCtx, cancel := context.WithTimeout(ctx, setupToolTimeout)
	defer cancel()
	cmd := exec.CommandContext(runCtx, bin, args...) //nolint:gosec // G204: bin is resolved by harness scan and args are built from fixed harness templates and the validated command path.
	cmd.Dir = dir
	cmd.Env = environ
	cmd.WaitDelay = setupWaitDelay
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	res := CommandResult{Stdout: stdout.String(), Stderr: stderr.String()}
	if ctx.Err() != nil {
		return res, fmt.Errorf("%s was interrupted: %w", bin, ctx.Err())
	}
	if runCtx.Err() != nil {
		return res, fmt.Errorf("%s did not answer within %s: %w", bin, setupToolTimeout, runCtx.Err())
	}
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		res.ExitCode = exitErr.ExitCode()
		return res, nil
	}
	if err != nil {
		return res, err
	}
	return res, nil
}

// opencodeMinMajor and opencodeMinMinor are the minimum opencode version supporting
// `opencode mcp add <name> --global -- <cmd> <args>`.
const (
	opencodeMinMajor = 2
	opencodeMinMinor = 3
)

// versionPattern extracts the first MAJOR.MINOR pair from a version string.
var versionPattern = regexp.MustCompile(`(\d+)\.(\d+)`)

// opencodeGate checks whether opencode at bin meets the minimum version required for non-interactive add.
func opencodeGate(ctx context.Context, env Env, dir, bin string) (string, error) {
	res, err := env.runCommand(ctx, dir, bin, []string{"--version"})
	if err != nil {
		return "", err
	}
	if res.ExitCode != 0 {
		return "", res.describe("opencode --version failed")
	}
	ver := strings.TrimSpace(stripANSI(res.Stdout))
	match := versionPattern.FindStringSubmatch(ver)
	if match == nil {
		return fmt.Sprintf("could not read the opencode version from %q", ver), nil
	}
	major, errMajor := strconv.Atoi(match[1])
	minor, errMinor := strconv.Atoi(match[2])
	if errMajor != nil || errMinor != nil {
		return fmt.Sprintf("could not read the opencode version from %q", ver), nil //nolint:nilerr // unparseable version is reported as a human-readable skip reason rather than an error.
	}
	if !opencodeSupportsAdd(major, minor) {
		return fmt.Sprintf("%s is older than %d.%d; upgrade it with opencode upgrade and run %s setup again", opencodeLabel(ver), opencodeMinMajor, opencodeMinMinor, brand.BinaryName), nil
	}
	return "", nil
}
