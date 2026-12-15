package setup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/webtile-oss/focus/internal/brand"
	"github.com/webtile-oss/focus/internal/envutil"
)

// setupTool describes how setup connects one coding agent harness.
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
	// checkArgs reads the harness's current MCP registrations.
	checkArgs []string
	// present interprets checkArgs output.
	present func(res CommandResult) (setupPresence, error)
	// listName labels the parsed structure in error messages.
	listName string
	// removeArgs removes the webtile-focus MCP server. Nil means manual removal only.
	removeArgs []string
	// manualRemove is the manual removal instruction when removeArgs is nil.
	manualRemove string
	// gate checks version prerequisites before adding. Nil means no gate.
	gate func(ctx context.Context, env Env, dir, bin string) (string, error)
	// addedText matches CLI output indicating the server is already registered in the managed scope.
	addedText string
	// missingText matches CLI output indicating the server is not registered in the managed scope.
	missingText string
	// folderScope names the scope of an entry visible only in Cwd for tools whose list omits scope.
	folderScope string
	// cursorFallback enables falling back to ~/.cursor/mcp.json when bin is not on PATH.
	cursorFallback bool
	// next is the post-setup user instruction printed when connected.
	next string
}

// setupPresence is what a harness's list/get output reports for webtile-focus.
type setupPresence struct {
	// registered reports whether webtile-focus is registered in the managed scope.
	registered bool
	// otherScope names another scope holding webtile-focus, or "".
	otherScope string
}

// scopeNote formats an advisory note when webtile-focus also exists in another scope.
func scopeNote(scope string) string {
	if scope == "" {
		return ""
	}
	return setupServerName + " is also in " + scope + " scope, which setup leaves alone"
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
		checkArgs:   []string{"mcp", "get", setupServerName},
		present:     claudePresent,
		listName:    setupServerName + " entry",
		removeArgs:  []string{"mcp", "remove", "--scope", "user", setupServerName},
		addedText:   "already exists in user config",
		missingText: fmt.Sprintf(`No MCP server named %q in user scope`, setupServerName),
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
		checkArgs:   []string{"mcp", "list"},
		present:     agyPresent,
		listName:    "server list",
		removeArgs:  []string{"mcp", "remove", setupServerName},
		missingText: fmt.Sprintf(`MCP server %q not found`, setupServerName),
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
		checkArgs:   []string{"mcp", "list", "--json"},
		present:     jsonPresent,
		listName:    "server list",
		removeArgs:  []string{"mcp", "remove", setupServerName},
		missingText: fmt.Sprintf("No MCP server named '%s' found", setupServerName),
		folderScope: "project",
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
		checkArgs:      []string{"mcp", "list", "--json"},
		present:        jsonPresent,
		listName:       "server list",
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
		checkArgs:   []string{"mcp", "list", "--json"},
		present:     piPresent,
		listName:    "server list",
		removeArgs:  []string{"mcp", "remove", setupServerName},
		missingText: fmt.Sprintf(`No global MCP server named %q`, setupServerName),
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
		checkArgs:    []string{"mcp", "list"},
		present:      textPresent,
		listName:     "server list",
		manualRemove: fmt.Sprintf(`delete the %q key from the "servers" object under "mcp" in ~/.config/opencode/opencode.json (or opencode.jsonc, whichever holds it); opencode has no remove command`, setupServerName),
		gate:         opencodeGate,
		next:         "restart opencode",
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

// agyPresent parses "agy mcp list" table output ("NAME TYPE STATUS COMMAND/URL" or "No MCP servers configured.").
func agyPresent(res CommandResult) (setupPresence, error) {
	if res.ExitCode != 0 {
		return setupPresence{}, res.describe("the server list failed")
	}
	for line := range strings.SplitSeq(res.Stdout, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "No MCP servers") || strings.HasPrefix(trimmed, "NAME") {
			continue
		}
		fields := strings.Fields(trimmed)
		if len(fields) > 0 && fields[0] == setupServerName {
			return setupPresence{registered: true}, nil
		}
	}
	return setupPresence{}, nil
}

// defaultRunCommand executes bin with args in dir without a shell, with stdin closed so a CLI
// cannot prompt interactively.
func defaultRunCommand(ctx context.Context, dir, bin string, args []string) (CommandResult, error) {
	if dir == "" {
		return CommandResult{}, errors.New("no folder to run " + bin + " in")
	}
	runCtx, cancel := context.WithTimeout(ctx, setupToolTimeout)
	defer cancel()
	cmd := exec.CommandContext(runCtx, bin, args...) //nolint:gosec // G204: bin is resolved from LookPath and args are built from fixed harness templates and the validated command path.
	cmd.Dir = dir
	cmd.Env = envutil.CleanChildEnv(os.Environ())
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

// jsonServer is one entry parsed from a JSON MCP server list.
type jsonServer struct {
	name  string
	scope string
}

// jsonServers parses an array of server objects, an object with a "servers" key, or an object
// keyed by server name. Any other shape is an error.
func jsonServers(data []byte) ([]jsonServer, error) {
	var doc any
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("output is not JSON: %w", err)
	}
	if obj, ok := doc.(map[string]any); ok {
		doc = obj["servers"]
	}
	switch servers := doc.(type) {
	case []any:
		entries := make([]jsonServer, 0, len(servers))
		for _, item := range servers {
			obj, ok := item.(map[string]any)
			if !ok {
				return nil, errors.New("a server entry is not a JSON object")
			}
			name, _ := obj["name"].(string)
			scope, _ := obj["scope"].(string)
			entries = append(entries, jsonServer{name: name, scope: scope})
		}
		return entries, nil
	case map[string]any:
		entries := make([]jsonServer, 0, len(servers))
		for name := range servers {
			entries = append(entries, jsonServer{name: name})
		}
		return entries, nil
	default:
		return nil, errors.New("no server list in the output")
	}
}

// jsonPresent reports whether a JSON server list contains setupServerName.
func jsonPresent(res CommandResult) (setupPresence, error) {
	servers, err := jsonServers([]byte(res.Stdout))
	if err != nil {
		return setupPresence{}, res.describe(err.Error())
	}
	return setupPresence{registered: slices.ContainsFunc(servers, func(s jsonServer) bool {
		return s.name == setupServerName
	})}, nil
}

// piGlobalScope is the Pi MCP scope managed by "pi mcp add" and "pi mcp remove".
const piGlobalScope = "global"

// piPresent reads "pi mcp list --json". Only entries in the global scope count as registered.
func piPresent(res CommandResult) (setupPresence, error) {
	servers, err := jsonServers([]byte(res.Stdout))
	if err != nil {
		return setupPresence{}, res.describe(err.Error())
	}
	var presence setupPresence
	for _, s := range servers {
		if s.name != setupServerName {
			continue
		}
		switch s.scope {
		case "":
			return setupPresence{}, fmt.Errorf("the %s entry has no scope", setupServerName)
		case piGlobalScope:
			presence.registered = true
		default:
			presence.otherScope = s.scope
		}
	}
	return presence, nil
}

// claudeScopeLine matches the scope line of "claude mcp get".
var claudeScopeLine = regexp.MustCompile(`(?m)^\s*Scope:\s*(\S+) config\b`)

// claudePresent parses "claude mcp get webtile-focus". Only User scope counts as registered.
func claudePresent(res CommandResult) (setupPresence, error) {
	if res.ExitCode != 0 {
		if strings.Contains(res.Stdout+res.Stderr, "No MCP server named") {
			return setupPresence{}, nil
		}
		return setupPresence{}, res.describe("claude mcp get failed")
	}
	match := claudeScopeLine.FindStringSubmatch(res.Stdout)
	if match == nil {
		return setupPresence{}, res.describe("no scope in the output")
	}
	if match[1] == "User" {
		return setupPresence{registered: true}, nil
	}
	return setupPresence{otherScope: strings.ToLower(match[1])}, nil
}

// textPresent reports whether a text server list contains setupServerName.
func textPresent(res CommandResult) (setupPresence, error) {
	listed, err := textServerListed(res)
	return setupPresence{registered: listed}, err
}

// textServerListed scans lines of stdout for a line whose first identifier matches setupServerName.
func textServerListed(res CommandResult) (bool, error) {
	if res.ExitCode != 0 {
		return false, res.describe("the server list failed")
	}
	for line := range strings.SplitSeq(res.Stdout, "\n") {
		trimmed := strings.TrimLeftFunc(line, func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsDigit(r)
		})
		fields := strings.Fields(trimmed)
		if len(fields) > 0 && strings.TrimSuffix(fields[0], ":") == setupServerName {
			return true, nil
		}
	}
	return false, nil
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
	ver := strings.TrimSpace(res.Stdout)
	match := versionPattern.FindStringSubmatch(ver)
	if match == nil {
		return fmt.Sprintf("could not read the opencode version from %q", ver), nil
	}
	major, errMajor := strconv.Atoi(match[1])
	minor, errMinor := strconv.Atoi(match[2])
	if errMajor != nil || errMinor != nil {
		return fmt.Sprintf("could not read the opencode version from %q", ver), nil //nolint:nilerr // unparseable version is reported as a human-readable skip reason rather than an error.
	}
	if major < opencodeMinMajor || (major == opencodeMinMajor && minor < opencodeMinMinor) {
		return fmt.Sprintf("opencode %s is older than %d.%d; upgrade it with opencode upgrade and run %s setup again", ver, opencodeMinMajor, opencodeMinMinor, brand.BinaryName), nil
	}
	return "", nil
}
