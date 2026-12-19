package setup

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/webtile-oss/focus/internal/agentskill"
	"github.com/webtile-oss/focus/internal/harnesscan"
	"github.com/webtile-oss/focus/internal/selfupdate"
)

func TestZeroSubprocessAndZeroWritesOnInspectDryRunAndNoopUndo(t *testing.T) {
	h := newFakeHarnessHost(t, "claude", "codex", "pi", "opencode")
	// Remove pre-created cache dir so we verify nothing creates cache/webtile/focus.
	if err := os.RemoveAll(h.cacheDir); err != nil {
		t.Fatal(err)
	}

	_, statuses := InspectHarnesses(h.env())
	if len(statuses) != len(setupTools) {
		t.Fatalf("len(statuses) = %d, want %d", len(statuses), len(setupTools))
	}
	if len(h.cmds) != 0 {
		t.Fatalf("InspectHarnesses ran commands: %+v", h.cmds)
	}
	if _, err := os.Stat(h.cacheDir); !os.IsNotExist(err) {
		t.Fatalf("InspectHarnesses created cache dir %s", h.cacheDir)
	}

	// Dry-run runs no commands (not even opencode --version) and creates nothing.
	code, _, stderr := h.run(Options{DryRun: true})
	if code != ExitOK {
		t.Fatalf("dry-run exit = %d (stderr=%q)", code, stderr)
	}
	if len(h.cmds) != 0 {
		t.Fatalf("dry-run ran commands: %+v", h.cmds)
	}
	if _, err := os.Stat(h.cacheDir); !os.IsNotExist(err) {
		t.Fatalf("dry-run created cache dir %s", h.cacheDir)
	}

	// No-op --undo against clean HOME runs 0 commands and creates 0 files or cache dirs.
	code, stdout, stderr := h.run(Options{Yes: true, Undo: true})
	if code != ExitOK {
		t.Fatalf("noop undo exit = %d (stderr=%q)", code, stderr)
	}
	if !strings.Contains(stdout, "nothing to change") {
		t.Fatalf("noop undo stdout missing nothing to change:\n%s", stdout)
	}
	if len(h.cmds) != 0 {
		t.Fatalf("noop undo ran commands: %+v", h.cmds)
	}
	if _, err := os.Stat(h.cacheDir); !os.IsNotExist(err) {
		t.Fatalf("noop undo created cache dir %s", h.cacheDir)
	}
}

func TestBrokenEntriesReplacedAndDisabledEntriesPreserved(t *testing.T) {
	t.Run("ENOENT command is marked broken and replaced via remove+add for claude", func(t *testing.T) {
		h := newFakeHarnessHost(t, "claude")
		h.writeEntry("claude", "/nonexistent/webtile-focus")

		_, statuses := InspectHarnesses(h.env())
		var claudeSt HarnessStatus
		for _, st := range statuses {
			if st.Name == "claude" {
				claudeSt = st
			}
		}
		if !claudeSt.Broken || claudeSt.Connected {
			t.Fatalf("claude status = %+v, want Broken=true Connected=false", claudeSt)
		}

		code, stdout, stderr := h.run(Options{Yes: true, Harness: "claude", Skill: SkillScopeOff})
		if code != ExitOK {
			t.Fatalf("repair exit = %d (stderr=%q)\nstdout:\n%s", code, stderr, stdout)
		}
		if !strings.Contains(stdout, "updated") || !strings.Contains(stdout, "does not exist") {
			t.Fatalf("expected repair update in stdout:\n%s", stdout)
		}
		if len(h.cmds) != 2 || h.cmds[0].args[1] != "remove" || h.cmds[1].args[1] != "add" {
			t.Fatalf("expected remove then add, got %+v", h.cmds)
		}
	})

	t.Run("disabled entry is reported and never re-enabled by setup", func(t *testing.T) {
		h := newFakeHarnessHost(t, "pi")
		path := h.entryFile("pi")
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(`{"mcpServers":{"webtile-focus":{"command":"webtile-focus","args":["mcp"],"disabled":true}}}`), 0o600); err != nil {
			t.Fatal(err)
		}

		_, statuses := InspectHarnesses(h.env())
		var piSt HarnessStatus
		for _, st := range statuses {
			if st.Name == "pi" {
				piSt = st
			}
		}
		if piSt.Connected || piSt.Broken || !strings.Contains(piSt.Detail, "switched off") {
			t.Fatalf("pi disabled status = %+v", piSt)
		}

		code, stdout, stderr := h.run(Options{Yes: true, Harness: "pi", PiExposure: "direct", Skill: SkillScopeOff})
		if code != ExitOK {
			t.Fatalf("exit = %d (stderr=%q)", code, stderr)
		}
		if len(h.cmds) != 0 {
			t.Fatalf("disabled entry must not be re-enabled, got cmds: %+v", h.cmds)
		}
		if !strings.Contains(stdout, "switched off") {
			t.Fatalf("stdout missing switched-off note:\n%s", stdout)
		}
	})
}

func TestPiExposureRerunUpdatesAndPiAdapterShadowingReported(t *testing.T) {
	h := newFakeHarnessHost(t, "pi")
	code, _, stderr := h.run(Options{Yes: true, Harness: "pi", Skill: SkillScopeOff})
	if code != ExitOK {
		t.Fatalf("initial pi add exit = %d (stderr=%q)", code, stderr)
	}

	// Re-run with explicit --pi-exposure direct must plan update and rewrite exposure.
	h.cmds = nil
	code, stdout, stderr := h.run(Options{Yes: true, Harness: "pi", PiExposure: "direct", Skill: SkillScopeOff})
	if code != ExitOK {
		t.Fatalf("exposure update exit = %d (stderr=%q)\nstdout:\n%s", code, stderr, stdout)
	}
	if !strings.Contains(stdout, "Pi (pi): updated") {
		t.Fatalf("expected Pi updated line:\n%s", stdout)
	}
	if len(h.cmds) != 1 || !slices.Contains(h.cmds[0].args, "--exposure") || !slices.Contains(h.cmds[0].args, "direct") {
		t.Fatalf("expected pi mcp add --exposure direct, got %+v", h.cmds)
	}

	// Third run with same --pi-exposure direct is idempotent (0 commands).
	h.cmds = nil
	code, stdout, stderr = h.run(Options{Yes: true, Harness: "pi", PiExposure: "direct", Skill: SkillScopeOff})
	if code != ExitOK {
		t.Fatalf("idempotent rerun exit = %d (stderr=%q)", code, stderr)
	}
	if len(h.cmds) != 0 || !strings.Contains(stdout, "already added, not touched") {
		t.Fatalf("expected idempotent no-op, cmds=%+v stdout:\n%s", h.cmds, stdout)
	}

	// Seed pi-mcp-adapter@7.0.1 + competing LSP plugin: direct exposure on >= 5.0 suppresses the
	// false "invisible" warning while PiMCPAdapterInstalled and competing plugins are still reported.
	settingsPath := filepath.Join(h.home, ".pi", "agent", "settings.json")
	if err := os.WriteFile(settingsPath, []byte(`{"packages":["npm:pi-mcp-adapter@7.0.1","npm:pi-lens@1.0.0"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	scan, statuses := InspectHarnesses(h.env())
	var piSt HarnessStatus
	for _, st := range statuses {
		if st.Name == "pi" {
			piSt = st
		}
	}
	for _, f := range piSt.Findings {
		if f.Code == harnesscan.CodeShadowedByPiMCPAdapter {
			t.Fatalf("unexpected %s warning for direct exposure on pi-mcp-adapter@7.0.1: %+v", harnesscan.CodeShadowedByPiMCPAdapter, piSt.Findings)
		}
	}
	piScan := scan.Harness("pi")
	if piScan == nil || !piScan.PiMCPAdapterInstalled {
		t.Fatalf("expected PiMCPAdapterInstalled=true on pi scan: %+v", piScan)
	}
	hasCompeting := false
	for _, f := range piScan.Findings {
		if f.Code == harnesscan.CodeCompetingPlugin {
			hasCompeting = true
		}
	}
	if !hasCompeting {
		t.Fatalf("expected competing plugin finding in %+v", piScan.Findings)
	}

	// Re-running setup without --pi-exposure must preserve the user's explicit direct exposure.
	h.cmds = nil
	code, stdout, stderr = h.run(Options{Yes: true, Harness: "pi", Skill: SkillScopeOff})
	if code != ExitOK {
		t.Fatalf("rerun with direct exposure exit = %d (stderr=%q)", code, stderr)
	}
	if len(h.cmds) != 0 || !strings.Contains(stdout, "already added, not touched") {
		t.Fatalf("setup clobbered explicit direct exposure: cmds=%+v stdout:\n%s", h.cmds, stdout)
	}

	// Under PI_MCP_CONFIG_MODE=exclusive or legacy < 5.0 pin, adapter shadowing warning IS surfaced.
	h.envVars["PI_MCP_CONFIG_MODE"] = "exclusive"
	_, statuses = InspectHarnesses(h.env())
	hasAdapter := false
	for _, st := range statuses {
		if st.Name == "pi" {
			for _, f := range st.Findings {
				if f.Code == harnesscan.CodeShadowedByPiMCPAdapter {
					hasAdapter = true
				}
			}
		}
	}
	if !hasAdapter {
		t.Fatalf("expected %s warning under PI_MCP_CONFIG_MODE=exclusive", harnesscan.CodeShadowedByPiMCPAdapter)
	}
	_, stdout, _ = h.run(Options{Yes: true, Harness: "pi", Skill: SkillScopeOff})
	if !strings.Contains(stdout, "pi-mcp-adapter") {
		t.Fatalf("setup output missing pi-mcp-adapter note:\n%s", stdout)
	}
}

func TestPiOptionB1aAdapterAwareExposure(t *testing.T) {
	seedAdapter := func(t *testing.T, h *fakeHarnessHost, spec string) {
		t.Helper()
		settingsPath := filepath.Join(h.home, ".pi", "agent", "settings.json")
		if err := os.MkdirAll(filepath.Dir(settingsPath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(settingsPath, []byte(`{"packages":["`+spec+`"]}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("adapter present defaults Focus to --exposure deferred without touching mcp-adapter.json", func(t *testing.T) {
		h := newFakeHarnessHost(t, "pi")
		seedAdapter(t, h, "npm:pi-mcp-adapter@7.0.1")

		code, stdout, stderr := h.run(Options{Yes: true, Harness: "pi", Skill: SkillScopeOff, UpdateCheck: "off"})
		if code != ExitOK {
			t.Fatalf("exit = %d (stderr=%q)\nstdout:\n%s", code, stderr, stdout)
		}
		if len(h.cmds) != 1 || flagValue(h.cmds[0].args, "--exposure") != "deferred" {
			t.Fatalf("expected pi mcp add --exposure deferred, got %+v", h.cmds)
		}
		adapterPath := filepath.Join(h.home, ".pi", "agent", "mcp-adapter.json")
		if _, err := os.Stat(adapterPath); !os.IsNotExist(err) {
			t.Fatalf("setup must never create mcp-adapter.json (err=%v)", err)
		}

		// After B1a add, scan reports zero shadowed warnings and second run is idempotent.
		_, statuses := InspectHarnesses(h.env())
		for _, st := range statuses {
			if st.Name == "pi" {
				for _, f := range st.Findings {
					if f.Code == harnesscan.CodeShadowedByPiMCPAdapter {
						t.Fatalf("unexpected adapter warning after B1a deferred setup: %+v", st.Findings)
					}
				}
			}
		}
		h.cmds = nil
		code, stdout, stderr = h.run(Options{Yes: true, Harness: "pi", Skill: SkillScopeOff, UpdateCheck: "off"})
		if code != ExitOK || len(h.cmds) != 0 || !strings.Contains(stdout, "already added, not touched") {
			t.Fatalf("expected idempotent rerun, code=%d stderr=%q cmds=%+v stdout:\n%s", code, stderr, h.cmds, stdout)
		}
	})

	t.Run("adapter absent keeps --exposure omitted (codemode default)", func(t *testing.T) {
		h := newFakeHarnessHost(t, "pi")
		code, stdout, stderr := h.run(Options{Yes: true, Harness: "pi", Skill: SkillScopeOff, UpdateCheck: "off"})
		if code != ExitOK {
			t.Fatalf("exit = %d (stderr=%q)\nstdout:\n%s", code, stderr, stdout)
		}
		if len(h.cmds) != 1 || slices.Contains(h.cmds[0].args, "--exposure") {
			t.Fatalf("expected --exposure omitted when adapter absent, got %+v", h.cmds)
		}
	})

	t.Run("explicit --pi-exposure overrides adapter default and survives later bare reruns", func(t *testing.T) {
		for _, mode := range []string{"direct", "codemode"} {
			t.Run(mode, func(t *testing.T) {
				h := newFakeHarnessHost(t, "pi")
				seedAdapter(t, h, "npm:pi-mcp-adapter@7.0.1")

				code, _, stderr := h.run(Options{Yes: true, Harness: "pi", PiExposure: mode, Skill: SkillScopeOff, UpdateCheck: "off"})
				if code != ExitOK {
					t.Fatalf("exit = %d (stderr=%q)", code, stderr)
				}
				if len(h.cmds) != 1 || flagValue(h.cmds[0].args, "--exposure") != mode {
					t.Fatalf("expected --exposure %s, got %+v", mode, h.cmds)
				}

				// Bare rerun without --pi-exposure must leave the user's explicit mode intact.
				h.cmds = nil
				code, stdout, stderr := h.run(Options{Yes: true, Harness: "pi", Skill: SkillScopeOff, UpdateCheck: "off"})
				if code != ExitOK || len(h.cmds) != 0 || !strings.Contains(stdout, "already added, not touched") {
					t.Fatalf("bare rerun clobbered explicit %s: code=%d stderr=%q cmds=%+v stdout:\n%s", mode, code, stderr, h.cmds, stdout)
				}
			})
		}
	})

	t.Run("existing omitted-exposure entry upgrades to deferred once under adapter and undo stays clean", func(t *testing.T) {
		h := newFakeHarnessHost(t, "pi")
		h.writeEntry("pi", h.exePath)
		seedAdapter(t, h, "npm:pi-mcp-adapter@7.0.1")
		// Seed a user mcp-adapter.json to confirm setup and --undo never touch it.
		adapterPath := filepath.Join(h.home, ".pi", "agent", "mcp-adapter.json")
		adapterOrig := "{\"mcpServers\":{\"other\":{\"command\":\"npx\"}}}\n"
		if err := os.WriteFile(adapterPath, []byte(adapterOrig), 0o600); err != nil {
			t.Fatal(err)
		}

		// Bare setup updates omitted-exposure entry to deferred for pi-mcp-adapter.
		code, stdout, stderr := h.run(Options{Yes: true, Harness: "pi", Skill: SkillScopeOff, UpdateCheck: "off"})
		if code != ExitOK {
			t.Fatalf("upgrade exit = %d (stderr=%q)\nstdout:\n%s", code, stderr, stdout)
		}
		if len(h.cmds) != 1 || flagValue(h.cmds[0].args, "--exposure") != "deferred" {
			t.Fatalf("expected upgrade to --exposure deferred, got %+v", h.cmds)
		}

		// Explicit --pi-exposure direct updates deferred -> direct.
		h.cmds = nil
		code, stdout, stderr = h.run(Options{Yes: true, Harness: "pi", PiExposure: "direct", Skill: SkillScopeOff, UpdateCheck: "off"})
		if code != ExitOK || len(h.cmds) != 1 || flagValue(h.cmds[0].args, "--exposure") != "direct" {
			t.Fatalf("expected deferred->direct update, code=%d stderr=%q cmds=%+v stdout:\n%s", code, stderr, h.cmds, stdout)
		}

		// --undo removes via pi mcp remove and never touches user mcp-adapter.json.
		h.cmds = nil
		code, _, stderr = h.run(Options{Yes: true, Undo: true, Harness: "pi", Skill: SkillScopeOff})
		if code != ExitOK {
			t.Fatalf("undo exit = %d (stderr=%q)", code, stderr)
		}
		if h.registered["pi"] {
			t.Fatal("pi still registered after undo")
		}
		gotAdapter, err := os.ReadFile(adapterPath) //nolint:gosec // G304: test fixture in t.TempDir.
		if err != nil {
			t.Fatal(err)
		}
		if string(gotAdapter) != adapterOrig {
			t.Fatalf("mcp-adapter.json was modified:\ngot:  %q\nwant: %q", string(gotAdapter), adapterOrig)
		}
	})
}

func TestDarwinAbsolutePathPreservesSymlinksAndSkillUsesBareName(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink test requires Unix")
	}
	h := newFakeHarnessHost(t, "claude")
	h.goos = "darwin"
	cellar := filepath.Join(filepath.Dir(h.binDir), "Cellar", "webtile-focus", "0.1.2", "bin")
	if err := os.MkdirAll(cellar, 0o755); err != nil { //nolint:gosec // G301: test dir.
		t.Fatal(err)
	}
	realBin := filepath.Join(cellar, "webtile-focus")
	if err := os.WriteFile(realBin, []byte("bin"), 0o755); err != nil { //nolint:gosec // G306: test bin.
		t.Fatal(err)
	}
	if err := os.Remove(h.exePath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realBin, h.exePath); err != nil {
		t.Fatal(err)
	}
	// Simulate os.Executable returning the resolved Cellar target while Argv0/PATH hold the stable symlink.
	linkPath := h.exePath
	h.exePath = realBin
	h.onPath["webtile-focus"] = linkPath

	env := h.env()
	env.Argv0 = linkPath
	registered, skillCmd, err := setupCommands(env)
	if err != nil {
		t.Fatalf("setupCommands: %v", err)
	}
	if registered != linkPath {
		t.Fatalf("darwin registered = %q, want stable symlink %q", registered, linkPath)
	}
	if skillCmd != setupBareCommand {
		t.Fatalf("darwin skillCmd = %q, want bare %q", skillCmd, setupBareCommand)
	}

	// Verify darwin setupChildEnv appends /opt/homebrew/bin and resolves relative config dirs.
	child := setupChildEnv([]string{"PATH=/usr/bin:/bin", "CLAUDE_CONFIG_DIR=./cfg", "WEBTILE_FOCUS_SECRET=x"}, h.cwd, h.home, "darwin")
	envMap := envLookup(child)
	if envMap("WEBTILE_FOCUS_SECRET") != "" {
		t.Fatalf("WEBTILE_* not scrubbed from childEnv")
	}
	if envMap("CLAUDE_CONFIG_DIR") != filepath.Join(h.cwd, "cfg") {
		t.Fatalf("CLAUDE_CONFIG_DIR = %q, want %q", envMap("CLAUDE_CONFIG_DIR"), filepath.Join(h.cwd, "cfg"))
	}
	if !strings.Contains(envMap("PATH"), "/opt/homebrew/bin") {
		t.Fatalf("darwin child PATH missing /opt/homebrew/bin: %q", envMap("PATH"))
	}
}

func TestCodexEnvVarsAndSymlinkPreservation(t *testing.T) {
	t.Run("fresh setup adds env_vars and second run is idempotent", func(t *testing.T) {
		h := newFakeHarnessHost(t, "codex")
		code, stdout, stderr := h.run(Options{Yes: true, Harness: "codex", Skill: SkillScopeOff})
		if code != ExitOK {
			t.Fatalf("codex add exit = %d (stderr=%q)\nstdout:\n%s", code, stderr, stdout)
		}
		raw, err := os.ReadFile(h.entryFile("codex"))
		if err != nil {
			t.Fatal(err)
		}
		want := `env_vars = ["XDG_RUNTIME_DIR", "XDG_DATA_HOME", "XDG_CACHE_HOME", "XDG_CONFIG_HOME"]`
		if !strings.Contains(string(raw), want) {
			t.Fatalf("codex config missing env_vars:\n%s", raw)
		}

		h.cmds = nil
		code, stdout, stderr = h.run(Options{Yes: true, Harness: "codex", Skill: SkillScopeOff})
		if code != ExitOK {
			t.Fatalf("rerun exit = %d (stderr=%q)", code, stderr)
		}
		if len(h.cmds) != 0 || !strings.Contains(stdout, "already added, not touched") {
			t.Fatalf("expected idempotent rerun, cmds=%+v stdout:\n%s", h.cmds, stdout)
		}
	})

	t.Run("editCodexEnvVars preserves symlink target and mode and refuses dangling links", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlink test requires Unix")
		}
		h := newFakeHarnessHost(t, "codex")
		dotDir := filepath.Join(t.TempDir(), "dotfiles")
		if err := os.MkdirAll(dotDir, 0o700); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(dotDir, "codex.toml")
		initial := "model = \"x\"\n[mcp_servers.webtile-focus]\ncommand = \"" + h.exePath + "\"\nargs = [\"mcp\"]\n"
		if err := os.WriteFile(target, []byte(initial), 0o640); err != nil { //nolint:gosec // G306: testing mode preservation.
			t.Fatal(err)
		}
		// WriteFile applies the umask; set the mode explicitly so the test does not depend on it.
		if err := os.Chmod(target, 0o640); err != nil { //nolint:gosec // G302: testing mode preservation.
			t.Fatal(err)
		}
		link := h.entryFile("codex")
		if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}

		if err := editCodexEnvVars(link, codexForwardedEnv, h.env().scanEnv()); err != nil {
			t.Fatalf("editCodexEnvVars(symlink): %v", err)
		}
		linfo, err := os.Lstat(link)
		if err != nil || linfo.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("link %s is no longer a symlink (err=%v)", link, err)
		}
		tinfo, err := os.Stat(target)
		if err != nil || tinfo.Mode().Perm() != 0o640 {
			t.Fatalf("target mode = %o (err=%v), want 0640", tinfo.Mode().Perm(), err)
		}
		got, err := os.ReadFile(target) //nolint:gosec // G304: test fixture in t.TempDir.
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(got), `env_vars = ["XDG_RUNTIME_DIR"`) {
			t.Fatalf("target missing env_vars:\n%s", got)
		}

		// Dangling symlink must fail cleanly without creating target.
		danglingTarget := filepath.Join(dotDir, "missing", "codex.toml")
		danglingLink := filepath.Join(t.TempDir(), "config.toml")
		if err := os.Symlink(danglingTarget, danglingLink); err != nil {
			t.Fatal(err)
		}
		if err := editCodexEnvVars(danglingLink, codexForwardedEnv, h.env().scanEnv()); err == nil {
			t.Fatal("editCodexEnvVars succeeded on dangling symlink")
		}
		if _, err := os.Lstat(filepath.Dir(danglingTarget)); !os.IsNotExist(err) {
			t.Fatalf("dangling symlink parent was unexpectedly created")
		}
	})
}

func TestRelativeConfigDirVarsResolveAgainstCwd(t *testing.T) {
	h := newFakeHarnessHost(t, "claude", "codex", "pi")
	h.envVars["CLAUDE_CONFIG_DIR"] = "./rel-claude"
	h.envVars["CODEX_HOME"] = "./rel-codex"
	h.envVars["PI_CODING_AGENT_DIR"] = "./rel-pi"

	code, stdout, stderr := h.run(Options{Yes: true})
	if code != ExitOK {
		t.Fatalf("exit = %d (stderr=%q)\nstdout:\n%s", code, stderr, stdout)
	}

	// Verify skills went under Cwd/rel-*, NOT Home/.claude/.codex/.pi!
	wantSkills := []string{
		filepath.Join(h.cwd, "rel-claude", "skills", agentskill.Name, agentskill.FileName),
		filepath.Join(h.cwd, "rel-codex", "skills", agentskill.Name, agentskill.FileName),
		filepath.Join(h.cwd, "rel-pi", "skills", agentskill.Name, agentskill.FileName),
	}
	for _, p := range wantSkills {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("expected skill at %s: %v", p, err)
		}
	}
	// Verify child CLI commands received absolute resolved paths in environ.
	for _, c := range h.cmds {
		ev := envLookup(c.environ)
		if ev("CLAUDE_CONFIG_DIR") != filepath.Join(h.cwd, "rel-claude") {
			t.Errorf("%s saw CLAUDE_CONFIG_DIR=%q", c.bin, ev("CLAUDE_CONFIG_DIR"))
		}
		if ev("CODEX_HOME") != filepath.Join(h.cwd, "rel-codex") {
			t.Errorf("%s saw CODEX_HOME=%q", c.bin, ev("CODEX_HOME"))
		}
		if ev("PI_CODING_AGENT_DIR") != filepath.Join(h.cwd, "rel-pi") {
			t.Errorf("%s saw PI_CODING_AGENT_DIR=%q", c.bin, ev("PI_CODING_AGENT_DIR"))
		}
	}
}

func TestOpencodeDualInstallRollbackAndInteractiveDefaultNo(t *testing.T) {
	t.Run("opencode verification failure rolls back config", func(t *testing.T) {
		h := newFakeHarnessHost(t, "opencode")
		cfgPath := h.entryFile("opencode")
		if err := os.MkdirAll(filepath.Dir(cfgPath), 0o700); err != nil {
			t.Fatal(err)
		}
		orig := `{"mcp":{"existing":{"type":"local","command":["echo"]}}}`
		if err := os.WriteFile(cfgPath, []byte(orig), 0o600); err != nil {
			t.Fatal(err)
		}
		h.opencodeRejects = func(string) string { return "Invalid input mcp.servers.type" }

		code, _, stderr := h.run(Options{Yes: true, Harness: "opencode", Skill: SkillScopeOff})
		if code != ExitFailure {
			t.Fatalf("expected ExitFailure on opencode verify failure, got %d", code)
		}
		if !strings.Contains(stderr, "restored the previous opencode config") {
			t.Fatalf("stderr missing restore note: %q", stderr)
		}
		got, err := os.ReadFile(cfgPath) //nolint:gosec // G304: test fixture in t.TempDir.
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != orig {
			t.Fatalf("opencode config not restored:\ngot:  %s\nwant: %s", got, orig)
		}
	})

	t.Run("interactive run asks nothing about the update check and writes no setting", func(t *testing.T) {
		h := newFakeHarnessHost(t, "claude")
		ans := "y\n\n"
		h.terminalInput = &ans
		code, stdout, stderr := h.run(Options{Harness: "claude", Skill: SkillScopeOff})
		if code != ExitOK {
			t.Fatalf("exit = %d (stderr=%q)", code, stderr)
		}
		if strings.Contains(stderr, "Check GitHub once a day") {
			t.Fatalf("setup asked about the update check: %q", stderr)
		}
		if !strings.Contains(stdout, updateCheckDefaultLine) {
			t.Fatalf("stdout does not report the default:\n%s", stdout)
		}
		_, found, err := selfupdate.ReadSetting(selfupdate.SettingPathIn(h.configDir))
		if err != nil || found {
			t.Fatalf("update-check setting = (found=%t, err=%v), want no file", found, err)
		}
	})
}
