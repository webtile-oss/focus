//go:build darwin

package lsp

import (
	"os"
	"path/filepath"
	"testing"
)

func TestResolveFilePathOpensDocumentsUnderTheirStoredSpelling(t *testing.T) {
	ws := filepath.Join(t.TempDir(), "myRepo")
	if err := os.MkdirAll(ws, 0o750); err != nil {
		t.Fatal(err)
	}
	writeTempFile(t, ws, "main.go", "package main\n")
	if _, err := os.Stat(filepath.Join(ws, "MAIN.GO")); err != nil {
		t.Skipf("volume is case-sensitive (%v)", err)
	}
	c := &Client{workspace: ws}
	want, err := filepath.EvalSymlinks(filepath.Join(ws, "main.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, in := range []string{"Main.go", filepath.Join(ws, "MAIN.GO")} {
		got, err := c.resolveFilePath(in)
		if err != nil || got != want {
			t.Errorf("resolveFilePath(%q) = (%q, %v), want %q", in, got, err, want)
		}
	}
}
