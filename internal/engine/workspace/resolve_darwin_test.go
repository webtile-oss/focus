//go:build darwin

package workspace

import (
	"os"
	"path/filepath"
	"testing"
)

func TestResolveFileAcceptsEveryCaseVariantOfWorkspaceAndFile(t *testing.T) {
	base := t.TempDir()
	repo := filepath.Join(base, "myRepo")
	mainGo := filepath.Join(repo, "main.go")
	writeFileMust(t, mainGo, "package main\n")
	if _, err := os.Stat(filepath.Join(base, "MYREPO")); err != nil {
		t.Skipf("volume is case-sensitive (%v)", err)
	}
	wantAbs, err := filepath.EvalSymlinks(mainGo)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct{ name, workspace, file string }{
		{"wrongly cased relative file", repo, "Main.go"},
		{"wrongly cased workspace, absolute file", filepath.Join(base, "MYREPO"), mainGo},
		{"correct workspace, wrongly cased absolute file", repo, filepath.Join(base, "MYREPO", "MAIN.GO")},
	}
	for _, tc := range cases {
		abs, rel, err := ResolveFile(tc.workspace, tc.file)
		if err != nil {
			t.Errorf("%s: ResolveFile(%q, %q): %v", tc.name, tc.workspace, tc.file, err)
			continue
		}
		if abs != wantAbs || rel != "main.go" {
			t.Errorf("%s: ResolveFile = (%q, %q), want (%q, %q)", tc.name, abs, rel, wantAbs, "main.go")
		}
	}

	ws, err := ResolveWorkspace(filepath.Join(base, "MYREPO"))
	if err != nil || filepath.Base(ws) != "myRepo" {
		t.Errorf("ResolveWorkspace(MYREPO) = (%q, %v), want the stored spelling myRepo", ws, err)
	}
}
