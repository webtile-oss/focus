package setup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/webtile-oss/focus/internal/agentskill"
	"github.com/webtile-oss/focus/internal/selfupdate"
)

type recordedCmd struct {
	dir     string
	bin     string
	binPath string
	args    []string
	environ []string
}

type fakeHarnessHost struct {
	t         *testing.T
	home      string
	configDir string
	cacheDir  string
	cwd       string
	binDir    string
	exePath   string
	onPath    map[string]string
	envVars   map[string]string
	goos      string
	now       time.Time
	euid      int

	installed map[string]bool
	// state tracks whether each harness currently has webtile-focus in its managed scope.
	registered        map[string]bool
	opencodeVersion   string
	opencodeVersionOf func(bin string) string
	opencodeRejects   func(bin string) string
	opencodeDebugOf   func(bin string, args []string, path string) (CommandResult, bool)
	opencodeAddPath   string
	terminalInput     *string

	cmds []recordedCmd
}

func newFakeHarnessHost(t *testing.T, tools ...string) *fakeHarnessHost {
	t.Helper()
	root := t.TempDir()
	home := filepath.Join(root, "home")
	configDir := filepath.Join(root, "config")
	cacheDir := filepath.Join(root, "cache")
	cwd := filepath.Join(root, "work")
	binDir := filepath.Join(root, "bin")
	for _, d := range []string{home, configDir, cacheDir, cwd, binDir} {
		if err := os.MkdirAll(d, 0o755); err != nil { //nolint:gosec // G301: test directories in t.TempDir.
			t.Fatal(err)
		}
	}
	exePath := filepath.Join(binDir, "webtile-focus")
	if err := os.WriteFile(exePath, []byte("fake-binary"), 0o755); err != nil { //nolint:gosec // G306: test binary in t.TempDir.
		t.Fatal(err)
	}

	h := &fakeHarnessHost{
		t:               t,
		home:            home,
		configDir:       configDir,
		cacheDir:        cacheDir,
		cwd:             cwd,
		binDir:          binDir,
		exePath:         exePath,
		onPath:          map[string]string{"webtile-focus": exePath},
		envVars:         map[string]string{"PATH": binDir},
		goos:            "linux",
		now:             time.Date(2026, 12, 10, 5, 0, 0, 0, time.UTC),
		euid:            1000,
		installed:       map[string]bool{},
		registered:      map[string]bool{},
		opencodeVersion: "2.3.1",
	}
	for _, tool := range tools {
		h.installed[tool] = true
		toolPath := filepath.Join(binDir, tool)
		if err := os.WriteFile(toolPath, []byte("#!/bin/sh\n"), 0o755); err != nil { //nolint:gosec // G306: test binary in t.TempDir.
			t.Fatal(err)
		}
		h.onPath[tool] = toolPath
	}
	return h
}

func (h *fakeHarnessHost) env() Env {
	return Env{
		Home:          h.home,
		UserConfigDir: func() (string, error) { return h.configDir, nil },
		UserCacheDir:  func() (string, error) { return h.cacheDir, nil },
		Cwd:           h.cwd,
		Getenv: func(k string) string {
			return h.envVars[k]
		},
		Environ: func() []string {
			out := make([]string, 0, len(h.envVars))
			for k, v := range h.envVars {
				out = append(out, k+"="+v)
			}
			return out
		},
		GOOS: h.goos,
		LookPath: func(file string) (string, error) {
			if p, ok := h.onPath[file]; ok {
				return p, nil
			}
			return "", exec.ErrNotFound
		},
		Executable: func() (string, error) { return h.exePath, nil },
		Argv0:      h.exePath,
		Euid:       h.euid,
		OpenTerminal: func() (io.ReadCloser, error) {
			if h.terminalInput == nil {
				return nil, errors.New("no tty")
			}
			return io.NopCloser(strings.NewReader(*h.terminalInput)), nil
		},
		Now:        func() time.Time { return h.now },
		RunCommand: h.runCommand,
	}
}

func (h *fakeHarnessHost) entryFile(tool string) string {
	return h.entryFileFor(tool, func(k string) string { return h.envVars[k] })
}

func (h *fakeHarnessHost) entryFileFor(tool string, getenv func(string) string) string {
	dirOr := func(name, fallback string) string {
		if v := getenv(name); v != "" {
			return v
		}
		return fallback
	}
	switch tool {
	case "claude":
		if v := getenv("CLAUDE_CONFIG_DIR"); v != "" {
			return filepath.Join(v, ".claude.json")
		}
		return filepath.Join(h.home, ".claude.json")
	case "agy":
		return filepath.Join(h.home, ".gemini", "config", "mcp_config.json")
	case "codex":
		return filepath.Join(dirOr("CODEX_HOME", filepath.Join(h.home, ".codex")), "config.toml")
	case "grok":
		return filepath.Join(h.home, ".grok", "config.toml")
	case "pi":
		return filepath.Join(dirOr("PI_CODING_AGENT_DIR", filepath.Join(h.home, ".pi", "agent")), "mcp.json")
	case "opencode":
		if v := strings.TrimSpace(getenv("XDG_CONFIG_HOME")); v != "" && filepath.IsAbs(v) {
			return filepath.Join(v, "opencode", "opencode.json")
		}
		return filepath.Join(h.home, ".config", "opencode", "opencode.json")
	default:
		h.t.Fatalf("no entry file for %q", tool)
		return ""
	}
}

func (h *fakeHarnessHost) writeEntry(tool, command string) {
	h.t.Helper()
	h.writeEntryWithExposure(h.entryFile(tool), tool, command, "")
	h.registered[tool] = true
}

func (h *fakeHarnessHost) writeEntryWithExposure(path, tool, command, exposure string) {
	h.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		h.t.Fatal(err)
	}
	var content string
	switch tool {
	case "claude", "agy":
		content = fmt.Sprintf(`{"mcpServers":{"webtile-focus":{"command":%q,"args":["mcp"]}}}`, command)
	case "pi":
		if exposure != "" {
			content = fmt.Sprintf(`{"mcpServers":{"webtile-focus":{"command":%q,"args":["mcp"],"exposure":%q}}}`, command, exposure)
		} else {
			content = fmt.Sprintf(`{"mcpServers":{"webtile-focus":{"command":%q,"args":["mcp"]}}}`, command)
		}
	case "codex", "grok":
		content = fmt.Sprintf("[mcp_servers.webtile-focus]\ncommand = %q\nargs = [\"mcp\"]\n", command)
	case "opencode":
		content = fmt.Sprintf(`{"mcp":{"servers":{"webtile-focus":{"type":"local","command":[%q,"mcp"]}}}}`, command)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		h.t.Fatal(err)
	}
}

func (h *fakeHarnessHost) removeEntryAt(path, tool string) {
	h.t.Helper()
	_ = os.Remove(path)
	h.registered[tool] = false
}

func envLookup(environ []string) func(string) string {
	m := make(map[string]string, len(environ))
	for _, kv := range environ {
		if k, v, ok := strings.Cut(kv, "="); ok {
			m[k] = v
		}
	}
	return func(k string) string { return m[k] }
}

func (h *fakeHarnessHost) runCommand(_ context.Context, dir, bin string, args, environ []string) (CommandResult, error) {
	name := filepath.Base(bin)
	h.cmds = append(h.cmds, recordedCmd{dir: dir, bin: name, binPath: bin, args: slices.Clone(args), environ: slices.Clone(environ)})
	getenv := envLookup(environ)

	switch name {
	case "claude":
		return h.handleClaude(args, getenv), nil
	case "agy":
		return h.handleAgy(args, getenv), nil
	case "codex":
		return h.handleCodex(args, getenv), nil
	case "grok":
		return h.handleGrok(args, getenv), nil
	case "pi":
		return h.handlePi(args, getenv), nil
	case "opencode":
		return h.handleOpencode(bin, args, getenv), nil
	default:
		return CommandResult{Stderr: "unknown binary " + name, ExitCode: 127}, nil
	}
}

func commandFromArgs(args []string) string {
	for i, a := range args {
		if a == "--" && i+1 < len(args) {
			return args[i+1]
		}
	}
	return "webtile-focus"
}

func flagValue(args []string, flag string) string {
	for i := range len(args) - 1 {
		if args[i] == flag {
			return args[i+1]
		}
	}
	return ""
}

func (h *fakeHarnessHost) handleClaude(args []string, getenv func(string) string) CommandResult {
	path := h.entryFileFor("claude", getenv)
	if len(args) >= 2 && args[0] == "mcp" && args[1] == "add" {
		if h.registered["claude"] {
			return CommandResult{Stderr: "webtile-focus already exists in user config", ExitCode: 1}
		}
		h.writeEntryWithExposure(path, "claude", commandFromArgs(args), "")
		h.registered["claude"] = true
		return CommandResult{}
	}
	if len(args) >= 2 && args[0] == "mcp" && args[1] == "remove" {
		if !h.registered["claude"] {
			return CommandResult{Stderr: `No MCP server named "webtile-focus" in user scope`, ExitCode: 1}
		}
		h.removeEntryAt(path, "claude")
		return CommandResult{}
	}
	return CommandResult{Stderr: "unexpected claude args", ExitCode: 2}
}

func (h *fakeHarnessHost) handleCodex(args []string, getenv func(string) string) CommandResult {
	path := h.entryFileFor("codex", getenv)
	if len(args) >= 2 && args[0] == "mcp" && args[1] == "add" {
		h.writeEntryWithExposure(path, "codex", commandFromArgs(args), "")
		h.registered["codex"] = true
		return CommandResult{}
	}
	if len(args) >= 2 && args[0] == "mcp" && args[1] == "remove" {
		if !h.registered["codex"] {
			return CommandResult{Stderr: "No MCP server named 'webtile-focus' found", ExitCode: 1}
		}
		h.removeEntryAt(path, "codex")
		return CommandResult{}
	}
	return CommandResult{Stderr: "unexpected codex args", ExitCode: 2}
}

func (h *fakeHarnessHost) handleGrok(args []string, getenv func(string) string) CommandResult {
	path := h.entryFileFor("grok", getenv)
	if len(args) >= 2 && args[0] == "mcp" && args[1] == "add" {
		h.writeEntryWithExposure(path, "grok", commandFromArgs(args), "")
		h.registered["grok"] = true
		return CommandResult{}
	}
	if len(args) >= 2 && args[0] == "mcp" && args[1] == "remove" {
		h.removeEntryAt(path, "grok")
		return CommandResult{}
	}
	return CommandResult{Stderr: "unexpected grok args", ExitCode: 2}
}

func (h *fakeHarnessHost) handlePi(args []string, getenv func(string) string) CommandResult {
	path := h.entryFileFor("pi", getenv)
	if len(args) >= 2 && args[0] == "mcp" && args[1] == "add" {
		h.writeEntryWithExposure(path, "pi", commandFromArgs(args), flagValue(args, "--exposure"))
		h.registered["pi"] = true
		return CommandResult{}
	}
	if len(args) >= 2 && args[0] == "mcp" && args[1] == "remove" {
		if !h.registered["pi"] {
			return CommandResult{Stderr: `No global MCP server named "webtile-focus"`, ExitCode: 1}
		}
		h.removeEntryAt(path, "pi")
		return CommandResult{}
	}
	return CommandResult{Stderr: "unexpected pi args", ExitCode: 2}
}

func (h *fakeHarnessHost) handleOpencode(bin string, args []string, getenv func(string) string) CommandResult {
	path := h.entryFileFor("opencode", getenv)
	if h.opencodeAddPath != "" {
		path = h.opencodeAddPath
	}
	if len(args) == 1 && args[0] == "--version" {
		ver := h.opencodeVersion
		if h.opencodeVersionOf != nil {
			ver = h.opencodeVersionOf(bin)
		}
		return CommandResult{Stdout: ver + "\n"}
	}
	if len(args) >= 2 && args[0] == "debug" && args[1] == "config" {
		if h.opencodeRejects != nil {
			if msg := h.opencodeRejects(bin); msg != "" {
				return CommandResult{Stderr: msg, ExitCode: 1}
			}
		}
		if h.opencodeDebugOf != nil {
			if res, ok := h.opencodeDebugOf(bin, args, path); ok {
				return res
			}
		}
		data, err := os.ReadFile(path) //nolint:gosec // G304: test fixture config.
		if err != nil {
			return CommandResult{Stdout: `{"mcp":{}}`}
		}
		return CommandResult{Stdout: string(data)}
	}
	if len(args) >= 2 && args[0] == "mcp" && args[1] == "add" {
		h.writeEntryWithExposure(path, "opencode", commandFromArgs(args), "")
		h.registered["opencode"] = true
		return CommandResult{}
	}
	return CommandResult{Stderr: "unexpected opencode args", ExitCode: 2}
}

func (h *fakeHarnessHost) run(opts Options) (code int, stdout, stderr string) {
	var outBuf, errBuf bytes.Buffer
	code = Run(h.t.Context(), opts, h.env(), &outBuf, &errBuf)
	return code, outBuf.String(), errBuf.String()
}

func (h *fakeHarnessHost) handleAgy(args []string, getenv func(string) string) CommandResult {
	path := h.entryFileFor("agy", getenv)
	if len(args) >= 2 && args[0] == "mcp" && args[1] == "add" {
		h.writeEntryWithExposure(path, "agy", commandFromArgs(args), "")
		h.registered["agy"] = true
		return CommandResult{Stdout: `Added MCP server "webtile-focus" (stdio)` + "\n"}
	}
	if len(args) >= 2 && args[0] == "mcp" && args[1] == "remove" {
		if !h.registered["agy"] {
			return CommandResult{Stderr: `Error: MCP server "webtile-focus" not found` + "\n", ExitCode: 1}
		}
		h.removeEntryAt(path, "agy")
		return CommandResult{Stdout: `Removed MCP server "webtile-focus"` + "\n"}
	}
	return CommandResult{Stderr: "unexpected agy args", ExitCode: 2}
}

func TestValidHarnesses(t *testing.T) {
	got := ValidHarnesses()
	want := []string{"claude", "agy", "codex", "grok", "pi", "opencode"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ValidHarnesses() = %v, want %v", got, want)
	}
	got[0] = "mutated"
	if ValidHarnesses()[0] != "claude" {
		t.Fatal("ValidHarnesses() returned a shared backing slice")
	}
}

func TestUsageErrorsAndRootRefusal(t *testing.T) {
	h := newFakeHarnessHost(t, "claude")

	tests := []struct {
		name    string
		euid    int
		opts    Options
		wantErr string
	}{
		{
			name:    "unknown harness",
			euid:    1000,
			opts:    Options{Harness: "claude,emacs"},
			wantErr: `unknown harness "emacs"`,
		},
		{
			name:    "invalid update-check",
			euid:    1000,
			opts:    Options{UpdateCheck: "daily"},
			wantErr: `--update-check must be on or off`,
		},
		{
			name:    "update-check with undo",
			euid:    1000,
			opts:    Options{UpdateCheck: "on", Undo: true},
			wantErr: `--update-check cannot be used with --undo`,
		},
		{
			name:    "invalid skill scope",
			euid:    1000,
			opts:    Options{Skill: "global"},
			wantErr: `--skill must be user, project or off`,
		},
		{
			name:    "root refused without allow-root",
			euid:    0,
			opts:    Options{Yes: true},
			wantErr: `refuses to run as root`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h.euid = tt.euid
			h.cmds = nil
			code, _, stderr := h.run(tt.opts)
			if code != ExitUsage {
				t.Fatalf("exit code = %d, want %d (stderr=%q)", code, ExitUsage, stderr)
			}
			if !strings.Contains(stderr, tt.wantErr) {
				t.Fatalf("stderr = %q, want substring %q", stderr, tt.wantErr)
			}
			if len(h.cmds) != 0 {
				t.Fatalf("expected zero commands on usage/root refusal, got %v", h.cmds)
			}
		})
	}

	// Root with AllowRoot: true succeeds.
	h.euid = 0
	code, _, stderr := h.run(Options{Yes: true, AllowRoot: true, Harness: "claude", Skill: SkillScopeOff})
	if code != ExitOK {
		t.Fatalf("AllowRoot exit code = %d (stderr=%q)", code, stderr)
	}
	if !h.registered["claude"] {
		t.Fatal("expected claude to be registered with AllowRoot")
	}
}

func TestDryRunAllFiveHarnesses(t *testing.T) {
	h := newFakeHarnessHost(t, "claude", "codex", "grok", "pi", "opencode")

	code, stdout, stderr := h.run(Options{DryRun: true})
	if code != ExitOK {
		t.Fatalf("dry-run exit code = %d (stderr=%q)", code, stderr)
	}
	if len(h.cmds) != 0 {
		t.Fatalf("dry-run executed %d commands, want 0: %v", len(h.cmds), h.cmds)
	}

	wantLines := []string{
		"claude mcp add --scope user webtile-focus -- webtile-focus mcp",
		"codex mcp add webtile-focus -- webtile-focus mcp",
		"grok mcp add webtile-focus -- webtile-focus mcp",
		`pi mcp add webtile-focus --description "` + piMCPDescription + `" -- webtile-focus mcp`,
		"opencode mcp add webtile-focus --global -- webtile-focus mcp",
		filepath.Join(h.home, ".claude", "skills", "webtile-focus", "SKILL.md"),
		filepath.Join(h.home, ".codex", "skills", "webtile-focus", "SKILL.md"),
		filepath.Join(h.home, ".agents", "skills", "webtile-focus", "SKILL.md"),
		filepath.Join(h.home, ".pi", "agent", "skills", "webtile-focus", "SKILL.md"),
		"dry run: no tool command was run and no file was changed",
	}
	for _, want := range wantLines {
		if !strings.Contains(stdout, want) {
			t.Errorf("dry-run stdout missing %q:\n%s", want, stdout)
		}
	}

	// No skill or update-check files were created.
	for _, rel := range []string{".claude", ".codex", ".agents", ".pi"} {
		if _, err := os.Stat(filepath.Join(h.home, rel)); !os.IsNotExist(err) {
			t.Errorf("dry-run created %s", rel)
		}
	}
	if _, found, _ := selfupdate.ReadSetting(selfupdate.SettingPathIn(h.configDir)); found {
		t.Fatal("dry-run wrote update-check setting")
	}
}

func TestAddAlreadyAddedAndUndoAllFiveHarnesses(t *testing.T) {
	h := newFakeHarnessHost(t, "claude", "agy", "codex", "grok", "pi", "opencode")

	// 1. Add with --yes across all 6 harnesses.
	code, stdout, stderr := h.run(Options{Yes: true})
	if code != ExitOK {
		t.Fatalf("add exit code = %d (stderr=%q)\nstdout:\n%s", code, stderr, stdout)
	}
	for _, name := range ValidHarnesses() {
		if !h.registered[name] {
			t.Errorf("harness %s was not registered", name)
		}
	}

	// Verify exact add command args for all 6 harnesses.
	wantAddArgs := map[string][]string{
		"claude":   {"mcp", "add", "--scope", "user", "webtile-focus", "--", "webtile-focus", "mcp"},
		"agy":      {"mcp", "add", "webtile-focus", "--", "webtile-focus", "mcp"},
		"codex":    {"mcp", "add", "webtile-focus", "--", "webtile-focus", "mcp"},
		"grok":     {"mcp", "add", "webtile-focus", "--", "webtile-focus", "mcp"},
		"pi":       {"mcp", "add", "webtile-focus", "--description", piMCPDescription, "--", "webtile-focus", "mcp"},
		"opencode": {"mcp", "add", "webtile-focus", "--global", "--", "webtile-focus", "mcp"},
	}
	for bin, wantArgs := range wantAddArgs {
		matched := false
		for _, c := range h.cmds {
			if c.bin == bin && reflect.DeepEqual(c.args, wantArgs) {
				matched = true
				break
			}
		}
		if !matched {
			t.Errorf("missing expected add invocation for %s: want %v; recorded=%v", bin, wantArgs, h.cmds)
		}
	}

	// Verify all 4 managed SKILL.md files exist with exact rendered bytes.
	wantSkill := agentskill.Render("webtile-focus")
	skillPaths := []string{
		filepath.Join(h.home, ".claude", "skills", "webtile-focus", "SKILL.md"),
		filepath.Join(h.home, ".codex", "skills", "webtile-focus", "SKILL.md"),
		filepath.Join(h.home, ".agents", "skills", "webtile-focus", "SKILL.md"),
		filepath.Join(h.home, ".pi", "agent", "skills", "webtile-focus", "SKILL.md"),
	}
	for _, p := range skillPaths {
		got, err := os.ReadFile(p) //nolint:gosec // G304: test path in t.TempDir.
		if err != nil {
			t.Fatalf("missing skill file %s: %v", p, err)
		}
		if !bytes.Equal(got, wantSkill) {
			t.Errorf("skill file %s content mismatch", p)
		}
	}

	// Verify --yes leaves the update-check setting off and unwritten.
	settingPath := selfupdate.SettingPathIn(h.configDir)
	if on, found, err := selfupdate.ReadSetting(settingPath); err != nil || found || on {
		t.Fatalf("update-check setting after --yes = (on=%t, found=%t, err=%v), want off/unwritten", on, found, err)
	}
	// Verify all written SKILL.md files have mode 0644 on Unix.
	if runtime.GOOS != "windows" {
		for _, p := range skillPaths {
			info, err := os.Stat(p)
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm() != skillFileMode {
				t.Errorf("skill file %s mode = %o, want %o", p, info.Mode().Perm(), skillFileMode)
			}
		}
	}

	// 2. Second --yes run is idempotent: already added, skills up to date, zero commands run.
	h.cmds = nil
	code, stdout, stderr = h.run(Options{Yes: true})
	if code != ExitOK {
		t.Fatalf("rerun exit code = %d (stderr=%q)", code, stderr)
	}
	if len(h.cmds) != 0 {
		t.Fatalf("rerun unexpectedly executed commands: %+v", h.cmds)
	}
	if !strings.Contains(stdout, "already added, not touched") || !strings.Contains(stdout, "up to date") {
		t.Fatalf("rerun stdout missing idempotency lines:\n%s", stdout)
	}

	// Enable update-check explicitly so --undo exercises its removal.
	if err := selfupdate.Write(settingPath, true); err != nil {
		t.Fatal(err)
	}

	// 3. --yes --undo removes 4 CLIs, prints manual removal for opencode, deletes all 4 skills and update-check.json.
	h.cmds = nil
	code, stdout, stderr = h.run(Options{Yes: true, Undo: true})
	if code != ExitOK {
		t.Fatalf("undo exit code = %d (stderr=%q)", code, stderr)
	}
	for _, name := range []string{"claude", "codex", "grok", "pi"} {
		if h.registered[name] {
			t.Errorf("harness %s still registered after undo", name)
		}
	}
	if !strings.Contains(stdout, "opencode (opencode): by hand") {
		t.Fatalf("undo stdout missing manual opencode removal note:\n%s", stdout)
	}
	for _, p := range skillPaths {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("skill file %s still exists after undo", p)
		}
		if _, err := os.Stat(filepath.Dir(p)); !os.IsNotExist(err) {
			t.Errorf("empty skill dir %s still exists after undo", filepath.Dir(p))
		}
	}
	if _, found, _ := selfupdate.ReadSetting(settingPath); found {
		t.Fatal("update-check.json still exists after undo")
	}
}

func TestOpencodeVersionGateAndOtherScopeNotes(t *testing.T) {
	h := newFakeHarnessHost(t, "claude", "codex", "pi", "opencode")
	h.opencodeVersion = "2.2.9"
	// Seed other-scope entries on disk so the read-only harness scan detects them.
	claudeJSON, err := json.Marshal(map[string]any{
		"projects": map[string]any{
			h.cwd: map[string]any{
				"mcpServers": map[string]any{
					"webtile-focus": map[string]any{"command": "webtile-focus", "args": []string{"mcp"}},
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.home, ".claude.json"), claudeJSON, 0o600); err != nil {
		t.Fatal(err)
	}
	h.writeEntryWithExposure(filepath.Join(h.cwd, ".codex", "config.toml"), "codex", "webtile-focus", "")
	h.writeEntryWithExposure(filepath.Join(h.cwd, ".pi", "mcp.json"), "pi", "webtile-focus", "")

	code, stdout, stderr := h.run(Options{Yes: true, Skill: SkillScopeOff, UpdateCheck: "off"})
	if code != ExitOK {
		t.Fatalf("exit code = %d (stderr=%q)", code, stderr)
	}
	if h.registered["opencode"] {
		t.Fatal("opencode 2.2.9 should have been gated and skipped")
	}
	if !strings.Contains(stdout, "opencode 2.2.9 is older than 2.3") {
		t.Fatalf("stdout missing opencode version gate message:\n%s", stdout)
	}
	if !strings.Contains(stdout, "webtile-focus is also in local scope") {
		t.Fatalf("stdout missing Claude local scope note:\n%s", stdout)
	}
	if !strings.Contains(stdout, "webtile-focus is also in project scope") {
		t.Fatalf("stdout missing project scope note:\n%s", stdout)
	}
}

func TestCursorFallbackPreservesKeysCreatesBackupAndUndoes(t *testing.T) {
	h := newFakeHarnessHost(t) // grok is NOT on PATH
	cursorDir := filepath.Join(h.home, ".cursor")
	if err := os.MkdirAll(cursorDir, 0o755); err != nil { //nolint:gosec // G301: test dir in t.TempDir.
		t.Fatal(err)
	}
	mcpPath := filepath.Join(cursorDir, "mcp.json")
	original := "{\n  \"theme\": \"dark\",\n  \"bigInt\": 9007199254740993,\n  \"url\": \"https://example.com/?a=1&b=2\",\n  \"mcpServers\": {\n    \"existing\": {\"command\": \"npx\", \"args\": [\"server\"]}\n  }\n}\n"
	if err := os.WriteFile(mcpPath, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}

	// Add via Cursor fallback.
	code, stdout, stderr := h.run(Options{Yes: true, Harness: "grok", UpdateCheck: "off"})
	if code != ExitOK {
		t.Fatalf("cursor add exit code = %d (stderr=%q)\nstdout:\n%s", code, stderr, stdout)
	}

	// Backup file must match original byte-for-byte.
	backupPath := mcpPath + ".webtile-focus-backup-20261210T050000Z"
	backupBytes, err := os.ReadFile(backupPath) //nolint:gosec // G304: test path in t.TempDir.
	if err != nil {
		t.Fatalf("backup missing at %s: %v", backupPath, err)
	}
	if string(backupBytes) != original {
		t.Fatalf("backup content mismatch:\ngot:  %q\nwant: %q", string(backupBytes), original)
	}

	// Updated file preserves all existing keys, exact numbers, unescaped &, and adds webtile-focus.
	updatedBytes, err := os.ReadFile(mcpPath) //nolint:gosec // G304: test path in t.TempDir.
	if err != nil {
		t.Fatal(err)
	}
	updatedText := string(updatedBytes)
	for _, want := range []string{
		`"theme": "dark"`,
		`"bigInt": 9007199254740993`,
		`"url": "https://example.com/?a=1&b=2"`,
		`"existing"`,
		`"webtile-focus"`,
		`"command": "webtile-focus"`,
	} {
		if !strings.Contains(updatedText, want) {
			t.Errorf("updated mcp.json missing %q:\n%s", want, updatedText)
		}
	}

	// Cursor fallback also installs .agents/skills/webtile-focus/SKILL.md.
	agentSkillPath := filepath.Join(h.home, ".agents", "skills", "webtile-focus", "SKILL.md")
	if _, err := os.Stat(agentSkillPath); err != nil {
		t.Fatalf("expected agent skill at %s: %v", agentSkillPath, err)
	}

	// Advance clock so undo backup name is distinct, then run --undo.
	h.now = h.now.Add(time.Minute)
	code, stdout, stderr = h.run(Options{Yes: true, Undo: true, Harness: "grok"})
	if code != ExitOK {
		t.Fatalf("cursor undo exit code = %d (stderr=%q)\nstdout:\n%s", code, stderr, stdout)
	}
	afterUndo, err := os.ReadFile(mcpPath) //nolint:gosec // G304: test path in t.TempDir.
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(afterUndo), `"webtile-focus"`) {
		t.Fatalf("webtile-focus still in mcp.json after undo:\n%s", afterUndo)
	}
	if !strings.Contains(string(afterUndo), `"existing"`) || !strings.Contains(string(afterUndo), `"theme": "dark"`) {
		t.Fatalf("undo dropped unrelated keys:\n%s", afterUndo)
	}

	// Malformed JSON fails without touching the file.
	if err := os.WriteFile(mcpPath, []byte("{bad-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, stdout, _ = h.run(Options{Yes: true, Harness: "grok", Skill: SkillScopeOff, UpdateCheck: "off"})
	if code != ExitFailure {
		t.Fatalf("malformed mcp.json exit code = %d, want %d", code, ExitFailure)
	}
	if !strings.Contains(stdout, "is not a JSON object") {
		t.Fatalf("stdout missing malformed JSON error:\n%s", stdout)
	}
	stillBad, _ := os.ReadFile(mcpPath) //nolint:gosec // G304: test path in t.TempDir.
	if string(stillBad) != "{bad-json" {
		t.Fatal("malformed mcp.json was modified")
	}

	// Dangling symlink fails cleanly without creating target or modifying link.
	if runtime.GOOS != "windows" {
		if err := os.Remove(mcpPath); err != nil {
			t.Fatal(err)
		}
		danglingTarget := filepath.Join(cursorDir, "does-not-exist.json")
		if err := os.Symlink(danglingTarget, mcpPath); err != nil {
			t.Fatal(err)
		}
		code, stdout, _ = h.run(Options{Yes: true, Harness: "grok", Skill: SkillScopeOff, UpdateCheck: "off"})
		if code != ExitFailure {
			t.Fatalf("dangling symlink exit code = %d, want %d", code, ExitFailure)
		}
		if !strings.Contains(stdout, "symlink that cannot be followed") {
			t.Fatalf("stdout missing symlink refusal:\n%s", stdout)
		}
		if _, err := os.Stat(danglingTarget); !os.IsNotExist(err) {
			t.Fatal("dangling symlink target was unexpectedly created")
		}
	}
}

func TestSkillUpdateForeignSkipSymlinkSkipAndProjectScope(t *testing.T) {
	t.Run("update stale managed skill and preserve sibling on undo", func(t *testing.T) {
		h := newFakeHarnessHost(t, "claude")
		// Simulate binary not on PATH so skill embeds full exe path first.
		delete(h.onPath, "webtile-focus")

		code, _, stderr := h.run(Options{Yes: true, Harness: "claude", UpdateCheck: "off"})
		if code != ExitOK {
			t.Fatalf("first add exit code = %d (stderr=%q)", code, stderr)
		}
		skillPath := filepath.Join(h.home, ".claude", "skills", "webtile-focus", "SKILL.md")
		firstBytes, err := os.ReadFile(skillPath) //nolint:gosec // G304: test path in t.TempDir.
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(firstBytes), h.exePath) {
			t.Fatalf("expected non-PATH exe path in skill:\n%s", firstBytes)
		}

		// Now put webtile-focus on PATH -> rerun should update (rewrite) the managed skill.
		h.onPath["webtile-focus"] = h.exePath
		code, stdout, stderr := h.run(Options{Yes: true, Harness: "claude", UpdateCheck: "off"})
		if code != ExitOK {
			t.Fatalf("update exit code = %d (stderr=%q)", code, stderr)
		}
		if !strings.Contains(stdout, "updated") {
			t.Fatalf("expected skill update message in stdout:\n%s", stdout)
		}
		secondBytes, err := os.ReadFile(skillPath) //nolint:gosec // G304: test path in t.TempDir.
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(secondBytes, agentskill.Render("webtile-focus")) {
			t.Fatal("updated skill did not match bare-command render")
		}

		// Add a sibling user file in the skill folder, then undo: SKILL.md removed, dir preserved.
		sibling := filepath.Join(filepath.Dir(skillPath), "notes.txt")
		if err := os.WriteFile(sibling, []byte("keep me"), 0o600); err != nil {
			t.Fatal(err)
		}
		code, _, stderr = h.run(Options{Yes: true, Undo: true, Harness: "claude"})
		if code != ExitOK {
			t.Fatalf("undo exit code = %d (stderr=%q)", code, stderr)
		}
		if _, err := os.Stat(skillPath); !os.IsNotExist(err) {
			t.Fatal("SKILL.md should be deleted on undo")
		}
		if _, err := os.Stat(sibling); err != nil {
			t.Fatalf("sibling file should remain intact: %v", err)
		}
	})

	t.Run("foreign SKILL.md is preserved on add and undo", func(t *testing.T) {
		h := newFakeHarnessHost(t, "codex")
		skillPath := filepath.Join(h.home, ".codex", "skills", "webtile-focus", "SKILL.md")
		if err := os.MkdirAll(filepath.Dir(skillPath), 0o755); err != nil { //nolint:gosec // G301: test dir in t.TempDir.
			t.Fatal(err)
		}
		foreignContent := "# Custom user skill without marker\n"
		if err := os.WriteFile(skillPath, []byte(foreignContent), 0o600); err != nil {
			t.Fatal(err)
		}

		code, stdout, stderr := h.run(Options{Yes: true, Harness: "codex", UpdateCheck: "off"})
		if code != ExitOK {
			t.Fatalf("add exit code = %d (stderr=%q)", code, stderr)
		}
		if !strings.Contains(stdout, "was not written by setup, not touched") {
			t.Fatalf("stdout missing foreign skip note:\n%s", stdout)
		}
		got, _ := os.ReadFile(skillPath) //nolint:gosec // G304: test path in t.TempDir.
		if string(got) != foreignContent {
			t.Fatal("foreign SKILL.md was modified on add")
		}

		code, stdout, stderr = h.run(Options{Yes: true, Undo: true, Harness: "codex"})
		if code != ExitOK {
			t.Fatalf("undo exit code = %d (stderr=%q)", code, stderr)
		}
		if !strings.Contains(stdout, "was not written by setup, not touched") {
			t.Fatalf("undo stdout missing foreign skip note:\n%s", stdout)
		}
		got, _ = os.ReadFile(skillPath) //nolint:gosec // G304: test path in t.TempDir.
		if string(got) != foreignContent {
			t.Fatal("foreign SKILL.md was modified or deleted on undo")
		}
	})

	t.Run("symlink file and symlink dir are skipped", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlink creation requires elevated privileges on Windows")
		}
		h := newFakeHarnessHost(t, "claude", "pi")

		// 1. Symlink at SKILL.md for claude.
		claudeDir := filepath.Join(h.home, ".claude", "skills", "webtile-focus")
		if err := os.MkdirAll(claudeDir, 0o755); err != nil { //nolint:gosec // G301: test dir.
			t.Fatal(err)
		}
		outsideFile := filepath.Join(h.home, "outside.md")
		if err := os.WriteFile(outsideFile, []byte("do not touch"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideFile, filepath.Join(claudeDir, "SKILL.md")); err != nil {
			t.Fatal(err)
		}

		// 2. Symlink at webtile-focus directory for pi.
		piSkillsParent := filepath.Join(h.home, ".pi", "agent", "skills")
		if err := os.MkdirAll(piSkillsParent, 0o755); err != nil { //nolint:gosec // G301: test dir.
			t.Fatal(err)
		}
		outsideDir := filepath.Join(h.home, "outside-dir")
		if err := os.MkdirAll(outsideDir, 0o755); err != nil { //nolint:gosec // G301: test dir.
			t.Fatal(err)
		}
		if err := os.Symlink(outsideDir, filepath.Join(piSkillsParent, "webtile-focus")); err != nil {
			t.Fatal(err)
		}

		code, stdout, stderr := h.run(Options{Yes: true, Harness: "claude,pi", UpdateCheck: "off"})
		if code != ExitOK {
			t.Fatalf("exit code = %d (stderr=%q)", code, stderr)
		}
		if strings.Count(stdout, "is a link, not touched") != 2 {
			t.Fatalf("expected 2 symlink skips in stdout:\n%s", stdout)
		}
		gotOutside, _ := os.ReadFile(outsideFile) //nolint:gosec // G304: test path.
		if string(gotOutside) != "do not touch" {
			t.Fatal("symlink target file was modified")
		}
		if _, err := os.Stat(filepath.Join(outsideDir, "SKILL.md")); !os.IsNotExist(err) {
			t.Fatal("symlink target directory was written into")
		}
	})

	t.Run("project scope writes bare command into cwd", func(t *testing.T) {
		h := newFakeHarnessHost(t, "claude")
		delete(h.onPath, "webtile-focus") // non-PATH binary, yet project skill must use bare command
		code, _, stderr := h.run(Options{Yes: true, Harness: "claude", Skill: SkillScopeProject, UpdateCheck: "off"})
		if code != ExitOK {
			t.Fatalf("project skill exit code = %d (stderr=%q)", code, stderr)
		}
		projSkill := filepath.Join(h.cwd, ".claude", "skills", "webtile-focus", "SKILL.md")
		got, err := os.ReadFile(projSkill) //nolint:gosec // G304: test path.
		if err != nil {
			t.Fatalf("project skill missing: %v", err)
		}
		if !bytes.Equal(got, agentskill.Render("webtile-focus")) {
			t.Fatal("project skill should use bare command name")
		}
	})
}

func TestInteractivePromptAndUpdateCheckFlags(t *testing.T) {
	t.Run("no terminal without yes leaves everything unchanged with rerun hint", func(t *testing.T) {
		h := newFakeHarnessHost(t, "claude")
		code, stdout, _ := h.run(Options{Harness: "claude"})
		if code != ExitOK {
			t.Fatalf("exit code = %d", code)
		}
		if h.registered["claude"] {
			t.Fatal("claude should not be registered without terminal or --yes")
		}
		if !strings.Contains(stdout, "No terminal to answer on") || !strings.Contains(stdout, "--yes") {
			t.Fatalf("missing no-terminal hint:\n%s", stdout)
		}
	})

	t.Run("interactive yes adds tool and answers update-check question", func(t *testing.T) {
		h := newFakeHarnessHost(t, "claude")
		ans := "y\nn\n"
		h.terminalInput = &ans
		code, _, stderr := h.run(Options{Harness: "claude", Skill: SkillScopeOff})
		if code != ExitOK {
			t.Fatalf("exit code = %d (stderr=%q)", code, stderr)
		}
		if !h.registered["claude"] {
			t.Fatal("expected claude registered after answering y")
		}
		on, found, err := selfupdate.ReadSetting(selfupdate.SettingPathIn(h.configDir))
		if err != nil || !found || on {
			t.Fatalf("update-check after n = (on=%t, found=%t, err=%v), want on=false", on, found, err)
		}
	})

	t.Run("explicit update-check=on and off plus env var notice", func(t *testing.T) {
		h := newFakeHarnessHost(t)
		settingPath := selfupdate.SettingPathIn(h.configDir)

		code, stdout, _ := h.run(Options{UpdateCheck: "on", Skill: SkillScopeOff})
		if code != ExitOK {
			t.Fatalf("update-check=on exit = %d", code)
		}
		on, found, _ := selfupdate.ReadSetting(settingPath)
		if !found || !on || !strings.Contains(stdout, "update check: on, saved in") {
			t.Fatalf("after --update-check=on: on=%t found=%t stdout=%q", on, found, stdout)
		}

		h.envVars[selfupdate.EnvVar] = "off"
		code, stdout, _ = h.run(Options{UpdateCheck: "off", Skill: SkillScopeOff})
		if code != ExitOK {
			t.Fatalf("update-check=off exit = %d", code)
		}
		on, found, _ = selfupdate.ReadSetting(settingPath)
		if !found || on || !strings.Contains(stdout, selfupdate.EnvVar+"=off still decides") {
			t.Fatalf("after --update-check=off with env: on=%t found=%t stdout=%q", on, found, stdout)
		}
	})
}

func TestCheckHarnesses(t *testing.T) {
	h := newFakeHarnessHost(t, "claude", "codex", "pi")
	h.writeEntry("claude", h.exePath)
	h.writeEntryWithExposure(filepath.Join(h.cwd, ".codex", "config.toml"), "codex", h.exePath, "")

	// Set up Cursor fallback for grok (grok CLI is not installed).
	cursorDir := filepath.Join(h.home, ".cursor")
	if err := os.MkdirAll(cursorDir, 0o755); err != nil { //nolint:gosec // G301: test dir.
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cursorDir, "mcp.json"), []byte(`{"mcpServers":{"webtile-focus":{"command":"webtile-focus","args":["mcp"]}}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// Write a managed skill for claude only.
	if err := writeSkillFile(h.home, claudeSkillsDir, agentskill.Render("webtile-focus")); err != nil {
		t.Fatal(err)
	}

	statuses := CheckHarnesses(t.Context(), h.env())
	if len(h.cmds) != 0 {
		t.Fatalf("CheckHarnesses unexpectedly ran commands: %+v", h.cmds)
	}
	if len(statuses) != 6 {
		t.Fatalf("len(statuses) = %d, want 6", len(statuses))
	}
	byName := make(map[string]HarnessStatus, len(statuses))
	for _, s := range statuses {
		byName[s.Name] = s
	}

	// claude: installed via cli, connected, skill installed
	if s := byName["claude"]; !s.Installed || !s.Connected || s.Via != "cli" || !s.SkillInstalled || s.Err != nil {
		t.Errorf("claude status = %+v", s)
	}
	// codex: installed via cli, not connected globally, found in project scope
	if s := byName["codex"]; !s.Installed || s.Connected || s.OtherScope != "project" || s.SkillInstalled || s.Err != nil {
		t.Errorf("codex status = %+v", s)
	}
	// grok: installed via cursor-json, connected
	if s := byName["grok"]; !s.Installed || !s.Connected || s.Via != "cursor-json" || s.Err != nil {
		t.Errorf("grok status = %+v", s)
	}
	// pi: installed via cli, not connected
	if s := byName["pi"]; !s.Installed || s.Connected || s.Via != "cli" || s.Err != nil {
		t.Errorf("pi status = %+v", s)
	}
	// opencode: not installed
	if s := byName["opencode"]; s.Installed || s.Connected || s.Via != "" || s.Err != nil {
		t.Errorf("opencode status = %+v", s)
	}
}

func TestProjectSkillRejectsIntermediateAncestorSymlinksInstallAndUndo(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires elevated privileges on Windows")
	}

	t.Run("symlink at .claude/skills blocks install and undo outside project root", func(t *testing.T) {
		h := newFakeHarnessHost(t, "claude")
		outsideDir := filepath.Join(t.TempDir(), "outside-skills")
		if err := os.MkdirAll(outsideDir, 0o755); err != nil { //nolint:gosec // G301: test dir in t.TempDir.
			t.Fatal(err)
		}
		claudeParent := filepath.Join(h.cwd, ".claude")
		if err := os.MkdirAll(claudeParent, 0o755); err != nil { //nolint:gosec // G301: test dir in t.TempDir.
			t.Fatal(err)
		}
		if err := os.Symlink(outsideDir, filepath.Join(claudeParent, "skills")); err != nil {
			t.Fatal(err)
		}

		// Install must refuse the symlinked ancestor and create nothing outside the project root.
		code, stdout, stderr := h.run(Options{Yes: true, Harness: "claude", Skill: SkillScopeProject, UpdateCheck: "off"})
		if code != ExitOK {
			t.Fatalf("install exit code = %d (stderr=%q)\nstdout:\n%s", code, stderr, stdout)
		}
		if !strings.Contains(stdout, "is a link, not touched") {
			t.Fatalf("expected symlink refusal in stdout:\n%s", stdout)
		}
		outsideSkillDir := filepath.Join(outsideDir, agentskill.Name)
		if _, err := os.Stat(outsideSkillDir); !os.IsNotExist(err) {
			t.Fatalf("install created directory outside project root: %s", outsideSkillDir)
		}

		// Direct writeSkillFile must also reject the intermediate symlink.
		if err := writeSkillFile(h.cwd, claudeSkillsDir, agentskill.Render("webtile-focus")); err == nil || !strings.Contains(err.Error(), "is a link") {
			t.Fatalf("writeSkillFile error = %v, want link rejection", err)
		}

		// Pre-seed a real managed SKILL.md inside outsideDir and verify --undo never deletes it.
		if err := os.MkdirAll(outsideSkillDir, 0o755); err != nil { //nolint:gosec // G301: test dir in t.TempDir.
			t.Fatal(err)
		}
		outsideSkill := filepath.Join(outsideSkillDir, agentskill.FileName)
		managedBytes := agentskill.Render("webtile-focus")
		if err := os.WriteFile(outsideSkill, managedBytes, 0o600); err != nil {
			t.Fatal(err)
		}

		code, stdout, stderr = h.run(Options{Yes: true, Undo: true, Harness: "claude", Skill: SkillScopeProject})
		if code != ExitOK {
			t.Fatalf("undo exit code = %d (stderr=%q)\nstdout:\n%s", code, stderr, stdout)
		}
		if !strings.Contains(stdout, "is a link, not touched") {
			t.Fatalf("expected symlink refusal on undo in stdout:\n%s", stdout)
		}
		got, err := os.ReadFile(outsideSkill) //nolint:gosec // G304: test path in t.TempDir.
		if err != nil {
			t.Fatalf("undo deleted managed skill outside project root: %v", err)
		}
		if !bytes.Equal(got, managedBytes) {
			t.Fatal("undo modified managed skill outside project root")
		}
	})

	t.Run("symlink at top-level .claude blocks install and undo", func(t *testing.T) {
		h := newFakeHarnessHost(t, "claude")
		outsideClaude := filepath.Join(t.TempDir(), "outside-claude")
		if err := os.MkdirAll(outsideClaude, 0o755); err != nil { //nolint:gosec // G301: test dir in t.TempDir.
			t.Fatal(err)
		}
		if err := os.Symlink(outsideClaude, filepath.Join(h.cwd, ".claude")); err != nil {
			t.Fatal(err)
		}

		code, stdout, stderr := h.run(Options{Yes: true, Harness: "claude", Skill: SkillScopeProject, UpdateCheck: "off"})
		if code != ExitOK {
			t.Fatalf("install exit code = %d (stderr=%q)", code, stderr)
		}
		if !strings.Contains(stdout, "is a link, not touched") {
			t.Fatalf("expected top-level .claude symlink skip:\n%s", stdout)
		}
		if _, err := os.Stat(filepath.Join(outsideClaude, "skills")); !os.IsNotExist(err) {
			t.Fatal("install created skills directory through top-level .claude symlink")
		}
	})
}

func TestSetupHelperProcess(_ *testing.T) {
	if os.Getenv("FOCUS_SETUP_TEST_HELPER") != "1" {
		return
	}
	mode := ""
	for i, arg := range os.Args {
		if arg == "--" && i+1 < len(os.Args) {
			mode = os.Args[i+1]
			break
		}
	}
	switch mode {
	case "print-env":
		_, _ = fmt.Fprintf(os.Stdout, "TOKEN=%s\nKEEP=%s\n", os.Getenv("WEBTILE_FOCUS_AUTH_TOKEN"), os.Getenv("FOCUS_TEST_KEEP_VAR"))
		os.Exit(0)
	case "exit-code":
		_, _ = io.WriteString(os.Stderr, "expected failure")
		os.Exit(7)
	case "sleep":
		time.Sleep(5 * time.Second)
		os.Exit(0)
	default:
		os.Exit(2)
	}
}

func TestDefaultRunCommandSecurityAndContext(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	t.Setenv("FOCUS_SETUP_TEST_HELPER", "1")
	t.Setenv("WEBTILE_FOCUS_AUTH_TOKEN", "super-secret-token")
	t.Setenv("FOCUS_TEST_KEEP_VAR", "kept-value")

	t.Run("scrubs WEBTILE_* secrets from child environment", func(t *testing.T) {
		res, err := defaultRunCommand(t.Context(), t.TempDir(), exe, []string{"-test.run=^TestSetupHelperProcess$", "--", "print-env"}, setupChildEnv(os.Environ(), "", "", runtime.GOOS))
		if err != nil {
			t.Fatalf("defaultRunCommand: %v", err)
		}
		if res.ExitCode != 0 {
			t.Fatalf("ExitCode = %d, want 0 (stderr=%q)", res.ExitCode, res.Stderr)
		}
		if strings.Contains(res.Stdout, "super-secret-token") {
			t.Fatalf("child inherited WEBTILE_FOCUS_AUTH_TOKEN: %q", res.Stdout)
		}
		if !strings.Contains(res.Stdout, "TOKEN=\n") || !strings.Contains(res.Stdout, "KEEP=kept-value\n") {
			t.Fatalf("unexpected child env output: %q", res.Stdout)
		}
	})

	t.Run("returns non-zero exit code without error", func(t *testing.T) {
		res, err := defaultRunCommand(t.Context(), t.TempDir(), exe, []string{"-test.run=^TestSetupHelperProcess$", "--", "exit-code"}, os.Environ())
		if err != nil {
			t.Fatalf("defaultRunCommand returned error for exit status: %v", err)
		}
		if res.ExitCode != 7 {
			t.Fatalf("ExitCode = %d, want 7", res.ExitCode)
		}
		if !strings.Contains(res.Stderr, "expected failure") {
			t.Fatalf("Stderr = %q, want expected failure", res.Stderr)
		}
	})

	t.Run("preserves context.Canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		time.AfterFunc(100*time.Millisecond, cancel)
		_, err := defaultRunCommand(ctx, t.TempDir(), exe, []string{"-test.run=^TestSetupHelperProcess$", "--", "sleep"}, os.Environ())
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want errors.Is(context.Canceled)", err)
		}
	})

	t.Run("preserves context.DeadlineExceeded", func(t *testing.T) {
		origTimeout := setupToolTimeout
		setupToolTimeout = 120 * time.Millisecond
		t.Cleanup(func() { setupToolTimeout = origTimeout })

		_, err := defaultRunCommand(t.Context(), t.TempDir(), exe, []string{"-test.run=^TestSetupHelperProcess$", "--", "sleep"}, os.Environ())
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want errors.Is(context.DeadlineExceeded)", err)
		}
	})
}

func TestDecodeCursorMCPAndBackupSecurity(t *testing.T) {
	t.Run("UTF-8 BOM decodes cleanly", func(t *testing.T) {
		raw := append([]byte("\xef\xbb\xbf"), []byte(`{"mcpServers":{"existing":{"command":"npx"}}}`)...)
		doc, err := decodeCursorMCP(raw)
		if err != nil {
			t.Fatalf("decodeCursorMCP with BOM: %v", err)
		}
		f := cursorMCPFile{path: "mcp.json", doc: doc}
		servers, err := f.servers()
		if err != nil {
			t.Fatalf("servers: %v", err)
		}
		if _, ok := servers["existing"]; !ok {
			t.Fatalf("missing existing server in %+v", servers)
		}
	})

	t.Run("trailing JSON tokens rejected", func(t *testing.T) {
		if _, err := decodeCursorMCP([]byte(`{"a":1}{"b":2}`)); err == nil || !strings.Contains(err.Error(), "data follows") {
			t.Fatalf("trailing tokens err = %v, want data follows", err)
		}
	})

	t.Run("null and non-object top-level values rejected", func(t *testing.T) {
		for _, raw := range []string{"null", `["array"]`, `"string"`, `42`} {
			if _, err := decodeCursorMCP([]byte(raw)); err == nil {
				t.Errorf("decodeCursorMCP(%s) succeeded, want error", raw)
			}
		}
	})

	t.Run("null or non-object mcpServers rejected", func(t *testing.T) {
		for _, raw := range []string{`{"mcpServers":null}`, `{"mcpServers":["a"]}`, `{"mcpServers":"bad"}`} {
			doc, err := decodeCursorMCP([]byte(raw))
			if err != nil {
				t.Fatalf("decodeCursorMCP(%s): %v", raw, err)
			}
			f := cursorMCPFile{path: "mcp.json", doc: doc}
			if _, err := f.servers(); err == nil || !strings.Contains(err.Error(), "mcpServers is not a JSON object") {
				t.Errorf("servers(%s) err = %v, want mcpServers is not a JSON object", raw, err)
			}
		}
	})

	t.Run("backup file forces 0600 permissions even when source is 0644", func(t *testing.T) {
		dir := t.TempDir()
		mcpPath := filepath.Join(dir, "mcp.json")
		if err := os.WriteFile(mcpPath, []byte(`{"mcpServers":{"secret":{"env":{"API_KEY":"xyz"}}}}`), 0o644); err != nil { //nolint:gosec // G306: intentionally loose fixture to test backup tightening.
			t.Fatal(err)
		}
		file, err := loadCursorMCP(mcpPath)
		if err != nil {
			t.Fatalf("loadCursorMCP: %v", err)
		}
		updated, err := file.withServer(cursorEntry("webtile-focus"))
		if err != nil {
			t.Fatalf("withServer: %v", err)
		}
		backup, err := updated.save(time.Date(2026, 12, 10, 6, 0, 0, 0, time.UTC), true)
		if err != nil {
			t.Fatalf("save: %v", err)
		}
		if runtime.GOOS != "windows" {
			info, err := os.Stat(backup)
			if err != nil {
				t.Fatalf("stat backup: %v", err)
			}
			if info.Mode().Perm() != 0o600 {
				t.Fatalf("backup mode = %o, want 0600", info.Mode().Perm())
			}
		}
	})

	t.Run("loadCursorMCP rejects files exceeding maxCursorMCPBytes", func(t *testing.T) {
		dir := t.TempDir()
		mcpPath := filepath.Join(dir, "mcp.json")
		oversized := bytes.Repeat([]byte(" "), maxCursorMCPBytes+16)
		oversized[0] = '{'
		oversized[len(oversized)-1] = '}'
		if err := os.WriteFile(mcpPath, oversized, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := loadCursorMCP(mcpPath); err == nil || !strings.Contains(err.Error(), "exceeds") {
			t.Fatalf("loadCursorMCP oversized err = %v, want exceeds error", err)
		}
	})
}

func TestStripANSIAndRelayedCLIOutput(t *testing.T) {
	t.Run("stripANSI removes CSI, OSC, and ESC sequences while keeping plain brackets", func(t *testing.T) {
		tests := []struct {
			name string
			in   string
			want string
		}{
			{
				name: "plain text unchanged",
				in:   "plain [91m [mcp_servers.webtile-focus] text",
				want: "plain [91m [mcp_servers.webtile-focus] text",
			},
			{
				name: "opencode colored error banner",
				in:   "\x1b[91m\x1b[1mError: \x1b[0mConfiguration file is invalid",
				want: "Error: Configuration file is invalid",
			},
			{
				name: "256-color and private mode CSI",
				in:   "\x1b[?25l\x1b[38;5;196mfailed\x1b[0m\x1b[?25h",
				want: "failed",
			},
			{
				name: "OSC hyperlink with BEL and ST terminators",
				in:   "\x1b]8;;https://example.com\x07docs\x1b]8;;\x07 and \x1b]0;title\x1b\\ok",
				want: "docs and ok",
			},
			{
				name: "charset and 2-byte ESC",
				in:   "\x1b(Bhello\x1bM world",
				want: "hello world",
			},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				if got := stripANSI(tc.in); got != tc.want {
					t.Errorf("stripANSI(%q) = %q, want %q", tc.in, got, tc.want)
				}
			})
		}
	})

	t.Run("CommandResult.describe strips ANSI and falls back to stdout when stderr is ANSI-only", func(t *testing.T) {
		res := CommandResult{
			Stderr: "\x1b[91m\x1b[1mError: \x1b[0mInvalid input\n",
		}
		got := res.describe("opencode exited with status 1").Error()
		want := "opencode exited with status 1: Error: Invalid input"
		if got != want {
			t.Fatalf("describe = %q, want %q", got, want)
		}

		resFallback := CommandResult{
			Stderr: "\x1b[0m  \n",
			Stdout: "\x1b[31mbad config\x1b[0m",
		}
		gotFallback := resFallback.describe("opencode exited with status 1").Error()
		wantFallback := "opencode exited with status 1: bad config"
		if gotFallback != wantFallback {
			t.Fatalf("describe fallback = %q, want %q", gotFallback, wantFallback)
		}
	})

	t.Run("firstLines strips ANSI and skips ANSI-only blank lines", func(t *testing.T) {
		raw := "\x1b[0m\n\x1b[91m\x1b[1mError: \x1b[0mConfig invalid\n\x1b[33mInvalid input mcp.servers.type\x1b[0m\nthird line\n"
		got := firstLines(raw, 2)
		want := "Error: Config invalid; Invalid input mcp.servers.type"
		if got != want {
			t.Fatalf("firstLines = %q, want %q", got, want)
		}
	})

	t.Run("relayed CLI failure in setup Run strips ANSI from stderr", func(t *testing.T) {
		h := newFakeHarnessHost(t, "opencode")
		h.opencodeRejects = func(string) string {
			return "\x1b[91m\x1b[1mError: \x1b[0mInvalid input mcp.servers.type"
		}
		code, _, stderr := h.run(Options{Yes: true, Harness: "opencode", Skill: SkillScopeOff})
		if code != ExitFailure {
			t.Fatalf("exit code = %d, want %d", code, ExitFailure)
		}
		if strings.Contains(stderr, "\x1b") || strings.Contains(stderr, "[91m") {
			t.Fatalf("stderr leaked ANSI escapes: %q", stderr)
		}
		if !strings.Contains(stderr, "Error: Invalid input mcp.servers.type") {
			t.Fatalf("stderr missing stripped error text: %q", stderr)
		}
	})

	t.Run("opencodeGate strips ANSI from version output", func(t *testing.T) {
		h := newFakeHarnessHost(t, "opencode")
		h.opencodeVersion = "\x1b[32m2.2.9\x1b[0m"
		code, stdout, stderr := h.run(Options{Yes: true, Harness: "opencode", Skill: SkillScopeOff, UpdateCheck: "off"})
		if code != ExitOK {
			t.Fatalf("exit code = %d (stderr=%q)", code, stderr)
		}
		if strings.Contains(stdout, "\x1b") || strings.Contains(stdout, "[32m") {
			t.Fatalf("stdout leaked ANSI escapes: %q", stdout)
		}
		if !strings.Contains(stdout, "opencode 2.2.9 is older than 2.3") {
			t.Fatalf("stdout missing stripped version message:\n%s", stdout)
		}
	})
}
