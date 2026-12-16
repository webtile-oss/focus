package setup

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// writeFakeExec creates an executable placeholder script at path.
func writeFakeExec(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o755); err != nil { //nolint:gosec // G306: executable test fixture in t.TempDir.
		t.Fatal(err)
	}
}

func TestOpencodeLabelAndVersionHelpers(t *testing.T) {
	if got := opencodeLabel("opencode v2.5.1"); got != "opencode v2.5.1" {
		t.Errorf("opencodeLabel(prefixed) = %q, want %q", got, "opencode v2.5.1")
	}
	if got := opencodeLabel("1.14.28"); got != "opencode 1.14.28" {
		t.Errorf("opencodeLabel(bare) = %q, want %q", got, "opencode 1.14.28")
	}
	if got := opencodeLabel(""); got != "opencode" {
		t.Errorf("opencodeLabel(empty) = %q, want %q", got, "opencode")
	}
	if opencodeSupportsAdd(1, 14) || opencodeSupportsAdd(2, 2) {
		t.Error("opencodeSupportsAdd accepted version < 2.3")
	}
	if !opencodeSupportsAdd(2, 3) || !opencodeSupportsAdd(2, 5) || !opencodeSupportsAdd(3, 0) {
		t.Error("opencodeSupportsAdd rejected version >= 2.3")
	}
}

func TestOpencodeDualInstallRegistrationContract(t *testing.T) {
	t.Run("active 2.x plus stale secondary 1.x adds cleanly with advisory note and never probes stale debug config", func(t *testing.T) {
		h := newFakeHarnessHost(t)
		activeBin := filepath.Join(h.home, ".opencode", "bin", "opencode")
		staleBin := filepath.Join(h.home, ".bun", "bin", "opencode")
		writeFakeExec(t, activeBin)
		writeFakeExec(t, staleBin)
		h.envVars["PATH"] = filepath.Dir(activeBin) + string(os.PathListSeparator) + h.binDir
		h.onPath["opencode"] = activeBin

		h.opencodeVersionOf = func(bin string) string {
			if bin == staleBin {
				return "1.14.28"
			}
			return "opencode v2.5.1"
		}
		h.opencodeRejects = func(bin string) string {
			if bin == staleBin {
				t.Errorf("stale 1.x binary %s must never receive debug config", staleBin)
				return "\x1b[91m\x1b[1mError: \x1b[0mConfiguration is invalid"
			}
			return ""
		}

		code, stdout, stderr := h.run(Options{Yes: true, Harness: "opencode", Skill: SkillScopeOff, UpdateCheck: "off"})
		if code != ExitOK {
			t.Fatalf("exit code = %d, want %d (stderr=%q)\nstdout:\n%s", code, ExitOK, stderr, stdout)
		}
		if strings.Contains(stdout, "\x1b") || strings.Contains(stderr, "\x1b") {
			t.Fatalf("ANSI escape leaked into output (stdout=%q stderr=%q)", stdout, stderr)
		}
		if !strings.Contains(stdout, "opencode (opencode): added\n    note: ") {
			t.Fatalf("expected added followed by 4-space indented note:\n%s", stdout)
		}
		if !strings.Contains(stdout, "older opencode 1.14.28 at "+staleBin) {
			t.Fatalf("stdout missing stale secondary version & path:\n%s", stdout)
		}
		if strings.Contains(stdout, "opencode opencode") {
			t.Fatalf("stdout duplicated opencode prefix:\n%s", stdout)
		}
		if !strings.Contains(stdout, "opencode v2.5.1 at "+activeBin+" is verified") {
			t.Fatalf("stdout missing verified active binary details:\n%s", stdout)
		}

		// Verify stale 1.x received ONLY --version (never debug config or mcp add).
		var staleArgs [][]string
		activeSawDebug := false
		for _, c := range h.cmds {
			if c.binPath == staleBin {
				staleArgs = append(staleArgs, c.args)
			}
			if c.binPath == activeBin && slices.Equal(c.args, []string{"debug", "config", "--standalone"}) {
				activeSawDebug = true
			}
		}
		if len(staleArgs) != 1 || !slices.Equal(staleArgs[0], []string{"--version"}) {
			t.Fatalf("stale 1.x invocations = %v, want only [[--version]]", staleArgs)
		}
		if !activeSawDebug {
			t.Fatalf("active 2.x did not run debug config --standalone; cmds=%+v", h.cmds)
		}

		// Config file must be preserved (no rollback).
		gotCfg, err := os.ReadFile(h.entryFile("opencode"))
		if err != nil {
			t.Fatalf("opencode config missing after add: %v", err)
		}
		if !strings.Contains(string(gotCfg), `"webtile-focus"`) {
			t.Fatalf("opencode config missing registered server:\n%s", gotCfg)
		}
	})

	t.Run("active 1.x plus secondary 2.x skips cleanly without modifying config", func(t *testing.T) {
		h := newFakeHarnessHost(t)
		activeBin := filepath.Join(h.home, ".bun", "bin", "opencode")
		secBin := filepath.Join(h.home, ".opencode", "bin", "opencode")
		writeFakeExec(t, activeBin)
		writeFakeExec(t, secBin)
		h.envVars["PATH"] = filepath.Dir(activeBin) + string(os.PathListSeparator) + h.binDir
		h.onPath["opencode"] = activeBin

		cfgPath := h.entryFile("opencode")
		if err := os.MkdirAll(filepath.Dir(cfgPath), 0o700); err != nil {
			t.Fatal(err)
		}
		orig := `{"mcp":{"existing":{"type":"local","command":["echo"]}}}`
		if err := os.WriteFile(cfgPath, []byte(orig), 0o600); err != nil {
			t.Fatal(err)
		}

		h.opencodeVersionOf = func(bin string) string {
			if bin == activeBin {
				return "1.14.28"
			}
			return "opencode v2.5.1"
		}

		code, stdout, stderr := h.run(Options{Yes: true, Harness: "opencode", Skill: SkillScopeOff, UpdateCheck: "off"})
		if code != ExitOK {
			t.Fatalf("exit code = %d, want %d (stderr=%q)\nstdout:\n%s", code, ExitOK, stderr, stdout)
		}
		if !strings.Contains(stdout, "opencode (opencode): skipped, opencode 1.14.28 is older than 2.3") {
			t.Fatalf("stdout missing skip line:\n%s", stdout)
		}
		if strings.Contains(stdout, "opencode (opencode): added") {
			t.Fatalf("stdout unexpectedly reported added:\n%s", stdout)
		}
		for _, c := range h.cmds {
			if len(c.args) > 0 && c.args[0] == "mcp" {
				t.Fatalf("mcp add must not run when active opencode is 1.x: %+v", h.cmds)
			}
		}
		got, err := os.ReadFile(cfgPath) //nolint:gosec // G304: test fixture in t.TempDir.
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != orig {
			t.Fatalf("config was modified despite skip:\ngot:  %s\nwant: %s", got, orig)
		}
	})

	t.Run("active 2.x fails debug config with ANSI stderr restores config and exits 1", func(t *testing.T) {
		h := newFakeHarnessHost(t, "opencode")
		h.opencodeVersion = "opencode v2.5.1"
		cfgPath := h.entryFile("opencode")
		if err := os.MkdirAll(filepath.Dir(cfgPath), 0o700); err != nil {
			t.Fatal(err)
		}
		orig := `{"mcp":{"existing":{"type":"local","command":["echo"]}}}`
		if err := os.WriteFile(cfgPath, []byte(orig), 0o600); err != nil {
			t.Fatal(err)
		}
		h.opencodeRejects = func(string) string {
			return "\x1b[91m\x1b[1mError: \x1b[0mConfiguration invalid\n\x1b[33mdetail line\x1b[0m"
		}

		code, stdout, stderr := h.run(Options{Yes: true, Harness: "opencode", Skill: SkillScopeOff, UpdateCheck: "off"})
		if code != ExitFailure {
			t.Fatalf("exit code = %d, want %d", code, ExitFailure)
		}
		if strings.Contains(stdout, "opencode (opencode): added") {
			t.Fatalf("stdout reported added on failure:\n%s", stdout)
		}
		if strings.Contains(stdout, "\x1b") || strings.Contains(stderr, "\x1b") {
			t.Fatalf("ANSI escape leaked into output (stdout=%q stderr=%q)", stdout, stderr)
		}
		if !strings.Contains(stderr, "Error: Configuration invalid; detail line") {
			t.Fatalf("stderr missing cleaned multi-line error: %q", stderr)
		}
		if !strings.Contains(stderr, "restored the previous opencode config") {
			t.Fatalf("stderr missing rollback message: %q", stderr)
		}
		got, err := os.ReadFile(cfgPath) //nolint:gosec // G304: test fixture in t.TempDir.
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != orig {
			t.Fatalf("config not restored:\ngot:  %s\nwant: %s", got, orig)
		}
	})

	t.Run("active 2.x omits server in debug config restores newly created file and exits 1", func(t *testing.T) {
		h := newFakeHarnessHost(t, "opencode")
		h.opencodeVersion = "opencode v2.5.1"
		h.opencodeDebugOf = func(_ string, _ []string, _ string) (CommandResult, bool) {
			return CommandResult{Stdout: `[{"info":{"mcp":{"servers":{}}}}]`}, true
		}

		code, stdout, stderr := h.run(Options{Yes: true, Harness: "opencode", Skill: SkillScopeOff, UpdateCheck: "off"})
		if code != ExitFailure {
			t.Fatalf("exit code = %d, want %d", code, ExitFailure)
		}
		if strings.Contains(stdout, "opencode (opencode): added") {
			t.Fatalf("stdout reported added when server omitted:\n%s", stdout)
		}
		if !strings.Contains(stderr, "does not see webtile-focus") || !strings.Contains(stderr, "restored the previous opencode config") {
			t.Fatalf("stderr missing omitted-server rollback error: %q", stderr)
		}
		if _, err := os.Stat(h.entryFile("opencode")); !os.IsNotExist(err) {
			t.Fatalf("newly created opencode.json was not removed on rollback: err=%v", err)
		}
	})

	t.Run("dual 2.x both pass emits zero post-apply warnings", func(t *testing.T) {
		h := newFakeHarnessHost(t)
		activeBin := filepath.Join(h.home, ".opencode", "bin", "opencode")
		customDir := filepath.Join(h.home, "custom-tools")
		secBin := filepath.Join(customDir, "opencode")
		writeFakeExec(t, activeBin)
		writeFakeExec(t, secBin)
		// Put secondary copy in a non-standard PATH dir to verify h.Binaries discovery.
		h.envVars["PATH"] = filepath.Dir(activeBin) + string(os.PathListSeparator) + customDir + string(os.PathListSeparator) + h.binDir
		h.onPath["opencode"] = activeBin

		h.opencodeVersionOf = func(bin string) string {
			if bin == secBin {
				return "opencode v2.4.0"
			}
			return "opencode v2.5.1"
		}

		code, stdout, stderr := h.run(Options{Yes: true, Harness: "opencode", Skill: SkillScopeOff, UpdateCheck: "off"})
		if code != ExitOK {
			t.Fatalf("exit code = %d, want %d (stderr=%q)\nstdout:\n%s", code, ExitOK, stderr, stdout)
		}
		_, afterAdded, found := strings.Cut(stdout, "opencode (opencode): added\n")
		if !found {
			t.Fatalf("stdout missing added line:\n%s", stdout)
		}
		if strings.Contains(afterAdded, "    note: ") {
			t.Fatalf("unexpected post-apply warning when both 2.x binaries passed:\n%s", afterAdded)
		}
		secChecked := false
		for _, c := range h.cmds {
			if c.binPath == secBin && slices.Equal(c.args, []string{"debug", "config", "--standalone"}) {
				secChecked = true
			}
		}
		if !secChecked {
			t.Fatalf("secondary 2.x copy on custom PATH was not checked via debug config --standalone; cmds=%+v", h.cmds)
		}
	})

	t.Run("dual 2.x secondary failure keeps active config and emits ANSI-free advisory note", func(t *testing.T) {
		h := newFakeHarnessHost(t)
		activeBin := filepath.Join(h.home, ".opencode", "bin", "opencode")
		secBin := filepath.Join(h.home, ".local", "bin", "opencode")
		writeFakeExec(t, activeBin)
		writeFakeExec(t, secBin)
		h.envVars["PATH"] = filepath.Dir(activeBin) + string(os.PathListSeparator) + h.binDir
		h.onPath["opencode"] = activeBin

		h.opencodeVersionOf = func(bin string) string {
			if bin == secBin {
				return "opencode v2.4.0"
			}
			return "opencode v2.5.1"
		}
		h.opencodeRejects = func(bin string) string {
			if bin == secBin {
				return "\x1b[91m\x1b[1mError: \x1b[0msecondary config parse failure"
			}
			return ""
		}

		code, stdout, stderr := h.run(Options{Yes: true, Harness: "opencode", Skill: SkillScopeOff, UpdateCheck: "off"})
		if code != ExitOK {
			t.Fatalf("exit code = %d, want %d (stderr=%q)\nstdout:\n%s", code, ExitOK, stderr, stdout)
		}
		if strings.Contains(stdout, "\x1b") || strings.Contains(stderr, "\x1b") {
			t.Fatalf("ANSI escape leaked (stdout=%q stderr=%q)", stdout, stderr)
		}
		if !strings.Contains(stdout, "opencode (opencode): added\n    note: secondary opencode v2.4.0 at "+secBin) {
			t.Fatalf("stdout missing post-apply secondary 2.x warning:\n%s", stdout)
		}
		if !strings.Contains(stdout, "Error: secondary config parse failure") {
			t.Fatalf("stdout missing stripped secondary error text:\n%s", stdout)
		}
		gotCfg, err := os.ReadFile(h.entryFile("opencode"))
		if err != nil || !strings.Contains(string(gotCfg), `"webtile-focus"`) {
			t.Fatalf("active config was rolled back despite secondary-only failure (err=%v, cfg=%q)", err, string(gotCfg))
		}
	})

	t.Run("secondary unreadable version skips debug config and emits advisory note", func(t *testing.T) {
		h := newFakeHarnessHost(t)
		activeBin := filepath.Join(h.home, ".opencode", "bin", "opencode")
		secBin := filepath.Join(h.home, ".bun", "bin", "opencode")
		writeFakeExec(t, activeBin)
		writeFakeExec(t, secBin)
		h.envVars["PATH"] = filepath.Dir(activeBin) + string(os.PathListSeparator) + h.binDir
		h.onPath["opencode"] = activeBin

		h.opencodeVersionOf = func(bin string) string {
			if bin == secBin {
				return "\x1b[33mdev-snapshot\x1b[0m"
			}
			return "opencode v2.5.1"
		}
		h.opencodeRejects = func(bin string) string {
			if bin == secBin {
				t.Errorf("secondary with unreadable version %s must not receive debug config", secBin)
			}
			return ""
		}

		code, stdout, stderr := h.run(Options{Yes: true, Harness: "opencode", Skill: SkillScopeOff, UpdateCheck: "off"})
		if code != ExitOK {
			t.Fatalf("exit code = %d, want %d (stderr=%q)\nstdout:\n%s", code, ExitOK, stderr, stdout)
		}
		if strings.Contains(stdout, "\x1b") || strings.Contains(stderr, "\x1b") {
			t.Fatalf("ANSI escape leaked (stdout=%q stderr=%q)", stdout, stderr)
		}
		if !strings.Contains(stdout, "opencode (opencode): added\n    note: ") || !strings.Contains(stdout, secBin) {
			t.Fatalf("stdout missing advisory note for unreadable secondary:\n%s", stdout)
		}
	})
}

func TestOpencodeSnapshotNestedPathsAndRelativeXDG(t *testing.T) {
	t.Run("snapshot and restore cover nested .opencode/opencode.json and .jsonc", func(t *testing.T) {
		for _, name := range []string{"opencode.json", "opencode.jsonc"} {
			t.Run(name, func(t *testing.T) {
				h := newFakeHarnessHost(t, "opencode")
				h.opencodeVersion = "opencode v2.5.1"
				nestedPath := filepath.Join(h.home, ".config", "opencode", ".opencode", name)
				if err := os.MkdirAll(filepath.Dir(nestedPath), 0o700); err != nil {
					t.Fatal(err)
				}
				orig := "// keep comment\n{\"mcp\":{\"existing\":{\"type\":\"local\",\"command\":[\"echo\"]}}}\n"
				if err := os.WriteFile(nestedPath, []byte(orig), 0o600); err != nil {
					t.Fatal(err)
				}
				h.opencodeAddPath = nestedPath
				h.opencodeRejects = func(string) string { return "bad nested config" }

				code, _, stderr := h.run(Options{Yes: true, Harness: "opencode", Skill: SkillScopeOff, UpdateCheck: "off"})
				if code != ExitFailure {
					t.Fatalf("exit code = %d, want %d (stderr=%q)", code, ExitFailure, stderr)
				}
				got, err := os.ReadFile(nestedPath) //nolint:gosec // G304: test fixture in t.TempDir.
				if err != nil {
					t.Fatal(err)
				}
				if string(got) != orig {
					t.Fatalf("nested %s not restored:\ngot:  %q\nwant: %q", name, string(got), orig)
				}
			})
		}
	})

	t.Run("relative XDG_CONFIG_HOME falls back to HOME/.config/opencode", func(t *testing.T) {
		h := newFakeHarnessHost(t, "opencode")
		h.opencodeVersion = "opencode v2.5.1"
		h.envVars["XDG_CONFIG_HOME"] = "./rel-xdg"

		files := opencodeConfigFiles(h.env())
		wantDir := filepath.Join(h.home, ".config", "opencode")
		want := []string{
			filepath.Join(wantDir, "opencode.json"),
			filepath.Join(wantDir, "opencode.jsonc"),
			filepath.Join(wantDir, ".opencode", "opencode.json"),
			filepath.Join(wantDir, ".opencode", "opencode.jsonc"),
			filepath.Join(wantDir, "config.json"),
		}
		if !slices.Equal(files, want) {
			t.Fatalf("opencodeConfigFiles(relative XDG) = %v, want %v", files, want)
		}

		// Verify rollback restores HOME/.config/opencode/opencode.json when XDG_CONFIG_HOME is relative.
		cfgPath := filepath.Join(wantDir, "opencode.json")
		if err := os.MkdirAll(wantDir, 0o700); err != nil {
			t.Fatal(err)
		}
		orig := `{"mcp":{}}`
		if err := os.WriteFile(cfgPath, []byte(orig), 0o600); err != nil {
			t.Fatal(err)
		}
		h.opencodeRejects = func(string) string { return "forced failure" }

		code, _, _ := h.run(Options{Yes: true, Harness: "opencode", Skill: SkillScopeOff, UpdateCheck: "off"})
		if code != ExitFailure {
			t.Fatalf("exit code = %d, want %d", code, ExitFailure)
		}
		got, err := os.ReadFile(cfgPath) //nolint:gosec // G304: test fixture in t.TempDir.
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != orig {
			t.Fatalf("HOME/.config/opencode/opencode.json not restored:\ngot:  %s\nwant: %s", got, orig)
		}
	})

	t.Run("absolute XDG_CONFIG_HOME snapshots all five paths under XDG_CONFIG_HOME/opencode", func(t *testing.T) {
		h := newFakeHarnessHost(t, "opencode")
		absXDG := filepath.Join(t.TempDir(), "xdg-cfg")
		h.envVars["XDG_CONFIG_HOME"] = absXDG

		files := opencodeConfigFiles(h.env())
		wantDir := filepath.Join(absXDG, "opencode")
		want := []string{
			filepath.Join(wantDir, "opencode.json"),
			filepath.Join(wantDir, "opencode.jsonc"),
			filepath.Join(wantDir, ".opencode", "opencode.json"),
			filepath.Join(wantDir, ".opencode", "opencode.jsonc"),
			filepath.Join(wantDir, "config.json"),
		}
		if !slices.Equal(files, want) {
			t.Fatalf("opencodeConfigFiles(abs XDG) = %v, want %v", files, want)
		}
	})
}
