package setup

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// These tests pin the F-38 safety rule: setup may skip the backup of a configuration file, or delete it on undo, only
// when the file holds exactly what setup itself writes. A file with any content the user wrote, including an edit inside
// setup's own entry, is backed up byte for byte before setup changes or deletes it.

// requireBackupOf fails unless a backup beside path holds want byte for byte.
func requireBackupOf(t *testing.T, path string, want []byte) {
	t.Helper()
	backups := backupsBeside(t, path)
	for _, b := range backups {
		raw, err := os.ReadFile(b) //nolint:gosec // G304: backup in t.TempDir.
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Equal(raw, want) {
			return
		}
	}
	t.Fatalf("no backup beside %s holds the user's file; backups %v; want:\n%s", path, backups, want)
}

// editJSONFile decodes path, lets edit change the document, and writes it back as indented JSON.
func editJSONFile(t *testing.T, path string, edit func(doc map[string]any)) []byte {
	t.Helper()
	raw, err := os.ReadFile(path) //nolint:gosec // G304: test fixture in t.TempDir.
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode %s: %v\n%s", path, err, raw)
	}
	edit(doc)
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, out, 0o600); err != nil {
		t.Fatal(err)
	}
	return out
}

// agyOwnedHandler returns the first webtile-focus handler of the agy hooks document.
func agyOwnedHandler(t *testing.T, doc map[string]any) map[string]any {
	t.Helper()
	entry, _ := doc["webtile-focus"].(map[string]any)
	groups, _ := entry["PreToolUse"].([]any)
	if len(groups) == 0 {
		t.Fatalf("no webtile-focus PreToolUse hook in %v", doc)
	}
	group, _ := groups[0].(map[string]any)
	handlers, _ := group["hooks"].([]any)
	if len(handlers) == 0 {
		t.Fatalf("no handler in %v", group)
	}
	handler, _ := handlers[0].(map[string]any)
	return handler
}

func TestUndoBacksUpHooksFileWhoseOwnedEntryTheUserEdited(t *testing.T) {
	h := newFakeHarnessHost(t, "agy")
	hooksPath := filepath.Join(h.home, ".gemini", "config", "hooks.json")
	if code, stdout, stderr := h.run(Options{Yes: true, Harness: "agy", Hooks: "on", Skill: SkillScopeOff}); code != ExitOK {
		t.Fatalf("setup exit = %d (stderr=%q)\n%s", code, stderr, stdout)
	}
	edited := editJSONFile(t, hooksPath, func(doc map[string]any) {
		agyOwnedHandler(t, doc)["statusMessage"] = "my note"
	})

	h.now = h.now.Add(time.Minute)
	if code, stdout, stderr := h.run(Options{Yes: true, Undo: true, Harness: "agy", Skill: SkillScopeOff}); code != ExitOK {
		t.Fatalf("undo exit = %d (stderr=%q)\n%s", code, stderr, stdout)
	}
	requireBackupOf(t, hooksPath, edited)
	if _, err := os.Stat(hooksPath); !errors.Is(err, fs.ErrNotExist) {
		raw, _ := os.ReadFile(hooksPath) //nolint:gosec // G304: test fixture in t.TempDir.
		t.Fatalf("undo left hooks.json with nothing of setup's in it (stat err %v):\n%s", err, raw)
	}
}

func TestSetupBacksUpHooksFileBeforeRebuildingAnEditedOwnedEntry(t *testing.T) {
	h := newFakeHarnessHost(t, "agy")
	hooksPath := filepath.Join(h.home, ".gemini", "config", "hooks.json")
	if code, stdout, stderr := h.run(Options{Yes: true, Harness: "agy", Hooks: "on", Skill: SkillScopeOff}); code != ExitOK {
		t.Fatalf("setup exit = %d (stderr=%q)\n%s", code, stderr, stdout)
	}
	edited := editJSONFile(t, hooksPath, func(doc map[string]any) {
		agyOwnedHandler(t, doc)["timeout"] = 60
	})

	h.now = h.now.Add(time.Minute)
	if code, stdout, stderr := h.run(Options{Yes: true, Harness: "agy", Hooks: "on", Skill: SkillScopeOff}); code != ExitOK {
		t.Fatalf("second setup exit = %d (stderr=%q)\n%s", code, stderr, stdout)
	}
	requireBackupOf(t, hooksPath, edited)
}

func TestUndoBacksUpCursorConfigWhoseOwnedEntryTheUserEdited(t *testing.T) {
	h := newFakeHarnessHost(t)
	mcpPath := filepath.Join(h.home, ".cursor", "mcp.json")
	if err := os.MkdirAll(filepath.Dir(mcpPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if code, stdout, stderr := h.run(Options{Yes: true, Harness: "grok", UpdateCheck: "off"}); code != ExitOK {
		t.Fatalf("setup exit = %d (stderr=%q)\n%s", code, stderr, stdout)
	}
	edited := editJSONFile(t, mcpPath, func(doc map[string]any) {
		servers, _ := doc["mcpServers"].(map[string]any)
		entry, _ := servers["webtile-focus"].(map[string]any)
		if entry == nil {
			t.Fatalf("no webtile-focus entry in %v", doc)
		}
		entry["env"] = map[string]any{"XDG_RUNTIME_DIR": "/run/user/4242"}
	})

	h.now = h.now.Add(time.Minute)
	if code, stdout, stderr := h.run(Options{Yes: true, Undo: true, Harness: "grok"}); code != ExitOK {
		t.Fatalf("undo exit = %d (stderr=%q)\n%s", code, stderr, stdout)
	}
	requireBackupOf(t, mcpPath, edited)
}

func TestUndoBacksUpCursorConfigWithDuplicateKeys(t *testing.T) {
	h := newFakeHarnessHost(t)
	mcpPath := filepath.Join(h.home, ".cursor", "mcp.json")
	if err := os.MkdirAll(filepath.Dir(mcpPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if code, stdout, stderr := h.run(Options{Yes: true, Harness: "grok", UpdateCheck: "off"}); code != ExitOK {
		t.Fatalf("setup exit = %d (stderr=%q)\n%s", code, stderr, stdout)
	}
	written, err := os.ReadFile(mcpPath) //nolint:gosec // G304: test fixture in t.TempDir.
	if err != nil {
		t.Fatal(err)
	}
	// A JSON decoder keeps only the last of two equal keys, so the user's server in the first block is invisible to
	// setup's parsed view of the file.
	body := strings.TrimSpace(string(written))
	user := []byte(`{"mcpServers": {"mine": {"command": "my-server"}}, ` + strings.TrimPrefix(body, "{"))
	if err := os.WriteFile(mcpPath, user, 0o600); err != nil { //nolint:gosec // G703: test fixture in t.TempDir.
		t.Fatal(err)
	}

	h.now = h.now.Add(time.Minute)
	if code, stdout, stderr := h.run(Options{Yes: true, Undo: true, Harness: "grok"}); code != ExitOK {
		t.Fatalf("undo exit = %d (stderr=%q)\n%s", code, stderr, stdout)
	}
	requireBackupOf(t, mcpPath, user)
}

func TestHasDuplicateKeys(t *testing.T) {
	t.Parallel()

	tests := []struct {
		raw  string
		want bool
	}{
		{`{}`, false},
		{"\xef\xbb\xbf{\"a\":1}", false},
		{`{"a":1,"b":{"a":2},"c":[{"a":3},{"a":4}]}`, false},
		{`{"a":1,"a":2}`, true},
		{`{"a":{"x":1,"x":2}}`, true},
		{`{"a":[{"x":1},{"y":1,"y":2}]}`, true},
		{`{"a":[],"b":{},"c":"a"}`, false},
	}
	for _, tt := range tests {
		if got := hasDuplicateKeys([]byte(tt.raw)); got != tt.want {
			t.Errorf("hasDuplicateKeys(%s) = %v, want %v", tt.raw, got, tt.want)
		}
	}
}

// TestHoldsOnlyOwnedAcceptsOnlySetupsOwnDocument checks the owned-only rule for every JSON hook harness: the document
// setup writes is owned-only, and the same document with a user's edit inside setup's own entry is not.
func TestHoldsOnlyOwnedAcceptsOnlySetupsOwnDocument(t *testing.T) {
	t.Parallel()

	for _, h := range jsonHookHarnesses {
		doc, _, err := h.applyOwned(map[string]any{}, h.entriesForProgram("/opt/bin/webtile-focus"))
		if err != nil {
			t.Fatal(err)
		}
		raw, err := encodeCursorMCP(doc)
		if err != nil {
			t.Fatal(err)
		}
		load := func(data []byte) cursorMCPFile {
			parsed, err := decodeCursorMCP(data)
			if err != nil {
				t.Fatal(err)
			}
			return cursorMCPFile{raw: data, exists: true, doc: parsed}
		}
		if owned, err := h.holdsOnlyOwned(load(raw)); err != nil || !owned {
			t.Errorf("%s: setup's own document owned-only = %v (err %v), want true", h.name, owned, err)
		}
		if owned, err := h.holdsOnlyOwned(load([]byte("{}"))); err != nil || !owned {
			t.Errorf("%s: {} owned-only = %v (err %v), want true", h.name, owned, err)
		}
		edited := strings.Replace(string(raw), `"timeout": 10`, `"timeout": 11`, 1)
		if edited == string(raw) {
			edited = strings.Replace(string(raw), `"type": "command"`, `"type": "command", "note": "mine"`, 1)
		}
		if owned, err := h.holdsOnlyOwned(load([]byte(edited))); err != nil || owned {
			t.Errorf("%s: edited document owned-only = %v (err %v), want false:\n%s", h.name, owned, err, edited)
		}
	}
}
