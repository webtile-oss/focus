//go:build darwin

package trust

import (
	"os"
	"path/filepath"
	"testing"
)

func caseInsensitiveRepo(t *testing.T) (repo, wrongCase string) {
	t.Helper()
	base := t.TempDir()
	repo = filepath.Join(base, "myRepo")
	if err := os.MkdirAll(repo, 0o750); err != nil {
		t.Fatal(err)
	}
	wrongCase = filepath.Join(base, "MYREPO")
	if _, err := os.Stat(wrongCase); err != nil {
		t.Skipf("volume is case-sensitive (%v)", err)
	}
	return repo, wrongCase
}

func TestCanonicalPathUsesStoredCasingOnCaseInsensitiveVolumes(t *testing.T) {
	repo, wrong := caseInsensitiveRepo(t)
	want, err := CanonicalPath(repo)
	if err != nil {
		t.Fatal(err)
	}
	got, err := CanonicalPath(wrong)
	if err != nil {
		t.Fatal(err)
	}
	if got != want || filepath.Base(got) != "myRepo" {
		t.Fatalf("CanonicalPath(%q) = %q, want the stored spelling %q", wrong, got, want)
	}
}

func TestTrustDoesNotSplitBetweenCaseVariantsOfOneWorkspace(t *testing.T) {
	repo, wrong := caseInsensitiveRepo(t)
	store := NewStore(filepath.Join(t.TempDir(), "trust.json"))
	if err := store.Trust(repo); err != nil {
		t.Fatal(err)
	}
	for _, ws := range []string{repo, wrong} {
		ok, err := store.IsTrusted(ws)
		if err != nil || !ok {
			t.Fatalf("IsTrusted(%q) = (%v, %v), want trusted for every spelling of the workspace", ws, ok, err)
		}
	}
	entries, err := store.List()
	if err != nil || len(entries) != 1 {
		t.Fatalf("List() = (%v, %v), want exactly one entry", entries, err)
	}
}
