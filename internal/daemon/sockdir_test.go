package daemon

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

var socketDirFiles = []string{"d.sock", "t.sock", "daemon.lock", "daemon.log"}

// shortSocketDir returns a 0700 directory where socket paths stay well below the 104/108-byte
// Unix sockaddr_un sun_path limit even when TMPDIR/GOTMPDIR is long.
func shortSocketDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if len(dir)+len("/d.sock")+24 < 100 {
		privateSocketDir(t, dir)
		return dir
	}
	root := os.Getenv("GOTMPDIR")
	if root == "" {
		root = os.TempDir()
	}
	//nolint:usetesting // shortSocketDir avoids the 104-byte Unix sun_path limit exceeded by long t.TempDir() paths.
	short, err := os.MkdirTemp(root, "f")
	if err != nil {
		t.Fatalf("MkdirTemp(%q): %v", root, err)
	}
	privateSocketDir(t, short)
	cleanupSocketDir(t, short)
	return short
}

func privateSocketDir(t *testing.T, dir string) {
	t.Helper()
	if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // G302: 0700 is the owner-only private mode for socket directories.
		t.Fatalf("Chmod(%s): %v", dir, err)
	}
}

func cleanupSocketDir(t *testing.T, dir string) {
	t.Helper()
	t.Cleanup(func() {
		for _, name := range socketDirFiles {
			removeIfPresent(t, filepath.Join(dir, name))
		}
		removeIfPresent(t, dir)
	})
}

func removeIfPresent(t *testing.T, path string) {
	t.Helper()
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) { //nolint:gosec // G703: test removes exact file inside its own temp dir.
		t.Errorf("remove %s: %v", path, err)
	}
}
