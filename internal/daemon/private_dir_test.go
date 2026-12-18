package daemon

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestEnsurePrivateDirFailureMatchesRuntimeDirUnusable checks that a directory the daemon cannot use is reported
// with ErrRuntimeDirUnusable, and that the message keeps naming the directory.
func TestEnsurePrivateDirFailureMatchesRuntimeDirUnusable(t *testing.T) {
	t.Parallel()

	blocker := filepath.Join(t.TempDir(), "blocker")
	if err := os.WriteFile(blocker, []byte("file"), 0o600); err != nil {
		t.Fatalf("write blocker: %v", err)
	}
	dir := filepath.Join(blocker, "run")
	err := ensurePrivateDir(dir)
	if !errors.Is(err, ErrRuntimeDirUnusable) {
		t.Fatalf("ensurePrivateDir(%q) error = %v, want ErrRuntimeDirUnusable", dir, err)
	}
	if !strings.Contains(err.Error(), dir) {
		t.Fatalf("ensurePrivateDir error %q does not name %q", err, dir)
	}
	if err := ensurePrivateDir(filepath.Join(t.TempDir(), "fresh")); err != nil {
		t.Fatalf("ensurePrivateDir(new directory) = %v, want nil", err)
	}
}
