package setup

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestManagedPiExtensionInstallUpdateUndoAndForeignProtection(t *testing.T) {
	h := newFakeHarnessHost(t, "pi")
	h.envVars["PI_CODING_AGENT_DIR"] = filepath.Join(h.home, "custom-pi")

	code, stdout, stderr := h.run(Options{Yes: true, Harness: "pi", Hooks: "on", Skill: SkillScopeOff})
	if code != ExitOK {
		t.Fatalf("pi hooks add exit = %d (stderr=%q)\nstdout:\n%s", code, stderr, stdout)
	}
	extPath := filepath.Join(h.home, "custom-pi", "extensions", piExtensionFileName)
	data, err := os.ReadFile(extPath) //nolint:gosec // G304: test fixture in t.TempDir.
	if err != nil {
		t.Fatalf("missing managed Pi extension at %s: %v", extPath, err)
	}
	text := string(data)
	for _, want := range []string{
		piExtensionMarker,
		`pi.on("tool_call"`,
		`pi.on("tool_result"`,
		`structuredContent`,
		`--harness", "pi"`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("Pi extension missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(stdout, "setup does not write pi's hook settings") {
		t.Fatalf("stale manual hook note printed for Pi:\n%s", stdout)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(extPath)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != piExtensionMode {
			t.Errorf("Pi extension mode = %o, want %o", info.Mode().Perm(), piExtensionMode)
		}
	}

	// Second run is idempotent.
	code, stdout, stderr = h.run(Options{Yes: true, Harness: "pi", Hooks: "on", Skill: SkillScopeOff})
	if code != ExitOK {
		t.Fatalf("rerun exit = %d (stderr=%q)", code, stderr)
	}
	if !strings.Contains(stdout, "already wired") {
		t.Fatalf("expected already wired on rerun:\n%s", stdout)
	}

	// --undo removes managed Pi extension cleanly.
	code, _, stderr = h.run(Options{Yes: true, Undo: true, Harness: "pi", Skill: SkillScopeOff})
	if code != ExitOK {
		t.Fatalf("undo exit = %d (stderr=%q)", code, stderr)
	}
	if _, err := os.Stat(extPath); !os.IsNotExist(err) {
		t.Fatalf("Pi extension %s still exists after undo", extPath)
	}

	// Foreign user-authored extension without managed marker must not be touched on add or undo.
	if err := os.MkdirAll(filepath.Dir(extPath), 0o755); err != nil { //nolint:gosec // G301: test dir.
		t.Fatal(err)
	}
	foreign := "// user custom extension\nexport default function() {}\n"
	if err := os.WriteFile(extPath, []byte(foreign), 0o600); err != nil {
		t.Fatal(err)
	}
	code, stdout, _ = h.run(Options{Yes: true, Harness: "pi", Hooks: "on", Skill: SkillScopeOff})
	if code != ExitOK || !strings.Contains(stdout, "was not written by setup, not touched") {
		t.Fatalf("expected foreign extension skip, code=%d stdout:\n%s", code, stdout)
	}
	got, _ := os.ReadFile(extPath) //nolint:gosec // G304: test fixture.
	if string(got) != foreign {
		t.Fatalf("foreign Pi extension was modified")
	}
}

func TestNoOrphanHooksWrittenForSkippedHarnesses(t *testing.T) {
	// No harness binaries installed, yet config directories exist under HOME.
	h := newFakeHarnessHost(t)
	h.envVars["PATH"] = "/usr/bin:/bin"
	for _, rel := range []string{".claude", ".codex", filepath.Join(".gemini", "config"), filepath.Join(".pi", "agent")} {
		if err := os.MkdirAll(filepath.Join(h.home, rel), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	code, stdout, stderr := h.run(Options{Yes: true, Hooks: "on"})
	if code != ExitOK {
		t.Fatalf("exit = %d (stderr=%q)\nstdout:\n%s", code, stderr, stdout)
	}
	forbidden := []string{
		filepath.Join(h.home, ".claude", "settings.json"),
		filepath.Join(h.home, ".codex", "hooks.json"),
		filepath.Join(h.home, ".gemini", "config", "hooks.json"),
		filepath.Join(h.home, ".pi", "agent", "extensions", piExtensionFileName),
	}
	for _, p := range forbidden {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("orphan hook file written for skipped harness: %s", p)
		}
	}
}

func TestCodexHooksUseCodexHomePreserveSlotsAndWarnOnIndexShift(t *testing.T) {
	h := newFakeHarnessHost(t, "codex")
	h.envVars["CODEX_HOME"] = "./custom-codex"

	// Pre-seed a hooks.json with focus at slot 0 (old command) and webtile-track at slot 1.
	codexDir := filepath.Join(h.cwd, "custom-codex")
	if err := os.MkdirAll(codexDir, 0o700); err != nil {
		t.Fatal(err)
	}
	hooksPath := filepath.Join(codexDir, "hooks.json")
	seed := `{
  "hooks": {
    "PreToolUse": [
      {
        "matcher": "Edit|Write",
        "hooks": [{"type": "command", "command": "/old/webtile-focus hook --harness codex --phase pre"}]
      },
      {
        "matcher": "apply_patch",
        "hooks": [{"type": "command", "command": "webtile-track hook --harness codex --phase pre"}]
      }
    ],
    "PostToolUse": [
      {
        "matcher": "Edit|Write",
        "hooks": [{"type": "command", "command": "/old/webtile-focus hook --harness codex --phase post"}]
      },
      {
        "matcher": "Bash",
        "hooks": [{"type": "command", "command": "webtile-track hook --harness codex --phase post"}]
      }
    ]
  }
}`
	if err := os.WriteFile(hooksPath, []byte(seed), 0o600); err != nil {
		t.Fatal(err)
	}

	// Running setup --hooks on updates focus IN PLACE at slot 0, keeping track at slot 1!
	code, stdout, stderr := h.run(Options{Yes: true, Harness: "codex", Hooks: "on", Skill: SkillScopeOff})
	if code != ExitOK {
		t.Fatalf("update exit = %d (stderr=%q)\nstdout:\n%s", code, stderr, stdout)
	}
	raw, err := os.ReadFile(hooksPath) //nolint:gosec // G304: test fixture.
	if err != nil {
		t.Fatal(err)
	}
	var parsed struct {
		Hooks map[string][]struct {
			Matcher string `json:"matcher"`
			Hooks   []struct {
				Command string `json:"command"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("unmarshal hooks.json: %v", err)
	}
	for _, ev := range []string{"PreToolUse", "PostToolUse"} {
		groups := parsed.Hooks[ev]
		if len(groups) != 2 {
			t.Fatalf("%s groups = %d, want 2: %+v", ev, len(groups), groups)
		}
		if !strings.Contains(groups[0].Hooks[0].Command, "webtile-focus") {
			t.Fatalf("%s slot 0 shifted away from webtile-focus: %+v", ev, groups)
		}
		if !strings.Contains(groups[1].Hooks[0].Command, "webtile-track") {
			t.Fatalf("%s slot 1 shifted away from webtile-track: %+v", ev, groups)
		}
	}

	// Second run is 100% idempotent (zero rewrites, zero extra backups).
	h.now = h.now.Add(10 * 1e9)
	code, stdout, _ = h.run(Options{Yes: true, Harness: "codex", Hooks: "on", Skill: SkillScopeOff})
	if code != ExitOK || !strings.Contains(stdout, "already wired") {
		t.Fatalf("second run not idempotent, code=%d stdout:\n%s", code, stdout)
	}

	// --undo removes focus at slot 0, shifting track from 1 -> 0, and MUST emit the [hooks.state] warning!
	h.now = h.now.Add(10 * 1e9)
	code, stdout, stderr = h.run(Options{Yes: true, Undo: true, Harness: "codex", Skill: SkillScopeOff})
	if code != ExitOK {
		t.Fatalf("undo exit = %d (stderr=%q)", code, stderr)
	}
	if !strings.Contains(stdout, "[hooks.state]") || !strings.Contains(stdout, "/hooks") {
		t.Fatalf("undo stdout missing Codex [hooks.state] index-shift warning:\n%s", stdout)
	}
	// And track's entry must remain intact in hooks.json.
	afterUndo, err := os.ReadFile(hooksPath) //nolint:gosec // G304: test fixture.
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(afterUndo), "webtile-track") || strings.Contains(string(afterUndo), "webtile-focus") {
		t.Fatalf("unexpected hooks.json after undo:\n%s", afterUndo)
	}
}

func TestClaudeNullHooksTimeoutAndAgyUndoOrphanCleanup(t *testing.T) {
	t.Run("claude handles hooks:null and emits explicit timeout", func(t *testing.T) {
		h := newFakeHarnessHost(t, "claude")
		settingsPath := filepath.Join(h.home, ".claude", "settings.json")
		if err := os.MkdirAll(filepath.Dir(settingsPath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(settingsPath, []byte(`{"model":"claude-opus-5-5","hooks":null}`), 0o600); err != nil {
			t.Fatal(err)
		}

		code, stdout, stderr := h.run(Options{Yes: true, Harness: "claude", Hooks: "on", Skill: SkillScopeOff})
		if code != ExitOK {
			t.Fatalf("claude hooks:null exit = %d (stderr=%q)\nstdout:\n%s", code, stderr, stdout)
		}
		raw, err := os.ReadFile(settingsPath) //nolint:gosec // G304: test fixture.
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		if doc["model"] != "claude-opus-5-5" {
			t.Fatalf("unrelated key dropped: %+v", doc)
		}
		if !strings.Contains(string(raw), `"timeout": 10`) {
			t.Fatalf("claude hook handler missing explicit timeout 10:\n%s", raw)
		}
	})

	t.Run("agy undo deletes namedKey when only enabled metadata remains", func(t *testing.T) {
		h := newFakeHarnessHost(t, "agy")
		hooksPath := filepath.Join(h.home, ".gemini", "config", "hooks.json")
		if err := os.MkdirAll(filepath.Dir(hooksPath), 0o700); err != nil {
			t.Fatal(err)
		}
		seed := `{"webtile-focus":{"enabled":false,"PreToolUse":[{"matcher":"edit_file|write_file","hooks":[{"type":"command","command":"webtile-focus hook --harness agy --phase pre","timeout":10}]}]}}`
		if err := os.WriteFile(hooksPath, []byte(seed), 0o600); err != nil {
			t.Fatal(err)
		}

		code, stdout, stderr := h.run(Options{Yes: true, Undo: true, Harness: "agy", Skill: SkillScopeOff})
		if code != ExitOK {
			t.Fatalf("agy undo exit = %d (stderr=%q)\nstdout:\n%s", code, stderr, stdout)
		}
		// The file held only webtile-focus's entry, so undo deletes the file rather than leaving {}.
		raw, err := os.ReadFile(hooksPath) //nolint:gosec // G304: test fixture.
		if errors.Is(err, fs.ErrNotExist) {
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		t.Fatalf("agy undo left hooks.json after removing its only entry:\n%s", raw)
	})
}
