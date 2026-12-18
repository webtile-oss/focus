package setup

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestSecondSetupRunLeavesPiExtensionAndSkillUntouched runs the same setup twice. The second run must report both
// files as up to date and must not rewrite them.
func TestSecondSetupRunLeavesPiExtensionAndSkillUntouched(t *testing.T) {
	h := newFakeHarnessHost(t, "pi")
	h.envVars["PI_CODING_AGENT_DIR"] = filepath.Join(h.home, "custom-pi")

	code, stdout, stderr := h.run(Options{Yes: true, Harness: "pi", Hooks: "on", Skill: SkillScopeUser})
	if code != ExitOK {
		t.Fatalf("first run exit = %d (stderr=%q)\nstdout:\n%s", code, stderr, stdout)
	}
	h.now = h.now.Add(time.Minute)
	code, stdout, stderr = h.run(Options{Yes: true, Harness: "pi", Hooks: "on", Skill: SkillScopeUser})
	if code != ExitOK {
		t.Fatalf("second run exit = %d (stderr=%q)\nstdout:\n%s", code, stderr, stdout)
	}
	if !strings.Contains(stdout, "already wired in") || !strings.Contains(stdout, "up to date in") {
		t.Fatalf("second run did not report the Pi extension and skill as untouched:\n%s", stdout)
	}
	if strings.Contains(stdout, "rewrite") {
		t.Fatalf("second run rewrote a file:\n%s", stdout)
	}
}

// TestOwnedOnlyHooksFileIsNotBackedUpAndUndoDeletesIt covers the agy hooks file, which holds only setup's entry, as an
// earlier install at another path wrote it. An update must not leave a backup, and undo must delete the file instead
// of leaving {}.
func TestOwnedOnlyHooksFileIsNotBackedUpAndUndoDeletesIt(t *testing.T) {
	h := newFakeHarnessHost(t, "agy")
	hooksPath := filepath.Join(h.home, ".gemini", "config", "hooks.json")
	if err := os.MkdirAll(filepath.Dir(hooksPath), 0o700); err != nil {
		t.Fatal(err)
	}
	var agy jsonHookHarness
	for _, hh := range jsonHookHarnesses {
		if hh.name == "agy" {
			agy = hh
		}
	}
	seedDoc, _, err := agy.applyOwned(map[string]any{}, agy.entriesForProgram("/old/bin/webtile-focus"))
	if err != nil {
		t.Fatal(err)
	}
	seed, err := encodeCursorMCP(seedDoc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hooksPath, seed, 0o600); err != nil {
		t.Fatal(err)
	}

	code, stdout, stderr := h.run(Options{Yes: true, Harness: "agy", Hooks: "on", Skill: SkillScopeOff})
	if code != ExitOK {
		t.Fatalf("agy update exit = %d (stderr=%q)\nstdout:\n%s", code, stderr, stdout)
	}
	if backups := backupsBeside(t, hooksPath); len(backups) != 0 {
		t.Fatalf("update of an owned-only hooks file left backups %v", backups)
	}

	h.now = h.now.Add(time.Minute)
	code, stdout, stderr = h.run(Options{Yes: true, Undo: true, Harness: "agy", Skill: SkillScopeOff})
	if code != ExitOK {
		t.Fatalf("agy undo exit = %d (stderr=%q)\nstdout:\n%s", code, stderr, stdout)
	}
	if _, err := os.Stat(hooksPath); !errors.Is(err, fs.ErrNotExist) {
		raw, _ := os.ReadFile(hooksPath) //nolint:gosec // G304: test fixture in t.TempDir.
		t.Fatalf("undo left hooks.json after removing its only entry (stat err %v):\n%s", err, raw)
	}
	if backups := backupsBeside(t, hooksPath); len(backups) != 0 {
		t.Fatalf("undo of an owned-only hooks file left backups %v", backups)
	}
}

// TestHooksFileWithUserContentIsStillBackedUp checks that a hooks file with the user's own hook is backed up byte for
// byte before setup changes it, so the backup rule does not weaken the protection of user content.
func TestHooksFileWithUserContentIsStillBackedUp(t *testing.T) {
	h := newFakeHarnessHost(t, "agy")
	hooksPath := filepath.Join(h.home, ".gemini", "config", "hooks.json")
	if err := os.MkdirAll(filepath.Dir(hooksPath), 0o700); err != nil {
		t.Fatal(err)
	}
	seed := `{"my-linter":{"PreToolUse":[{"matcher":"Bash","hooks":[{"type":"command","command":"my-linter"}]}]}}`
	if err := os.WriteFile(hooksPath, []byte(seed), 0o600); err != nil {
		t.Fatal(err)
	}

	code, stdout, stderr := h.run(Options{Yes: true, Harness: "agy", Hooks: "on", Skill: SkillScopeOff})
	if code != ExitOK {
		t.Fatalf("agy add exit = %d (stderr=%q)\nstdout:\n%s", code, stderr, stdout)
	}
	backups := backupsBeside(t, hooksPath)
	found := false
	for _, b := range backups {
		raw, err := os.ReadFile(b) //nolint:gosec // G304: backup in t.TempDir.
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Equal(raw, []byte(seed)) {
			found = true
		}
	}
	if !found {
		t.Fatalf("no backup holds the original user hooks file; backups %v", backups)
	}
}

// TestOwnedOnlyCursorConfigUndoDeletesFile covers the Cursor MCP file. An empty file gets the entry without a backup,
// and undo deletes the file once only the entry is left.
func TestOwnedOnlyCursorConfigUndoDeletesFile(t *testing.T) {
	h := newFakeHarnessHost(t) // grok is not on PATH, so the Cursor fallback writes ~/.cursor/mcp.json
	mcpPath := filepath.Join(h.home, ".cursor", "mcp.json")
	if err := os.MkdirAll(filepath.Dir(mcpPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mcpPath, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	code, stdout, stderr := h.run(Options{Yes: true, Harness: "grok", UpdateCheck: "off"})
	if code != ExitOK {
		t.Fatalf("cursor add exit = %d (stderr=%q)\nstdout:\n%s", code, stderr, stdout)
	}
	if backups := backupsBeside(t, mcpPath); len(backups) != 0 {
		t.Fatalf("adding to an empty mcp.json left backups %v", backups)
	}

	h.now = h.now.Add(time.Minute)
	code, stdout, stderr = h.run(Options{Yes: true, Undo: true, Harness: "grok"})
	if code != ExitOK {
		t.Fatalf("cursor undo exit = %d (stderr=%q)\nstdout:\n%s", code, stderr, stdout)
	}
	if _, err := os.Stat(mcpPath); !errors.Is(err, fs.ErrNotExist) {
		raw, _ := os.ReadFile(mcpPath) //nolint:gosec // G304: test fixture in t.TempDir.
		t.Fatalf("undo left mcp.json holding only an empty mcpServers object (stat err %v):\n%s", err, raw)
	}
	if backups := backupsBeside(t, mcpPath); len(backups) != 0 {
		t.Fatalf("undo of an owned-only mcp.json left backups %v", backups)
	}
}

// backupsBeside lists the webtile-focus backup files written beside path.
func backupsBeside(t *testing.T, path string) []string {
	t.Helper()
	matches, err := filepath.Glob(path + ".webtile-focus-backup-*")
	if err != nil {
		t.Fatal(err)
	}
	return matches
}

// TestOwnedOnlyCursorSymlinkIsRewrittenNotDeleted checks that undo keeps a symlinked mcp.json: deleting its target
// would leave the link dangling, so setup rewrites the target without the entry.
func TestOwnedOnlyCursorSymlinkIsRewrittenNotDeleted(t *testing.T) {
	h := newFakeHarnessHost(t)
	cursorDir := filepath.Join(h.home, ".cursor")
	targetDir := filepath.Join(h.home, "dotfiles")
	for _, d := range []string{cursorDir, targetDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	mcpPath := filepath.Join(cursorDir, "mcp.json")
	target := filepath.Join(targetDir, "mcp.json")
	if err := os.WriteFile(target, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, mcpPath); err != nil {
		t.Skipf("symlinks are not available here: %v", err)
	}

	code, stdout, stderr := h.run(Options{Yes: true, Harness: "grok", UpdateCheck: "off"})
	if code != ExitOK {
		t.Fatalf("cursor add exit = %d (stderr=%q)\nstdout:\n%s", code, stderr, stdout)
	}
	h.now = h.now.Add(time.Minute)
	code, stdout, stderr = h.run(Options{Yes: true, Undo: true, Harness: "grok"})
	if code != ExitOK {
		t.Fatalf("cursor undo exit = %d (stderr=%q)\nstdout:\n%s", code, stderr, stdout)
	}
	info, err := os.Lstat(mcpPath)
	if err != nil || info.Mode()&fs.ModeSymlink == 0 {
		t.Fatalf("undo removed or replaced the symlink %s (lstat %v, err %v)", mcpPath, info, err)
	}
	raw, err := os.ReadFile(target) //nolint:gosec // G304: test fixture in t.TempDir.
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "webtile-focus") {
		t.Fatalf("undo left the entry in the symlink target:\n%s", raw)
	}
}
