//go:build windows

package diskpath

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestProcessDirShortensOrRejectsPathLongerThanMaxPath(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	for utf16Units(dir) < 300 {
		dir = filepath.Join(dir, "a-folder-name-of-thirty-four-chars")
	}
	// The extended-length prefix lets os.MkdirAll create a directory longer than MAX_PATH.
	if err := os.MkdirAll(extendedPrefix+dir, 0o755); err != nil {
		t.Fatalf("create %d-character directory: %v", utf16Units(dir), err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(extendedPrefix + dir) })

	got, err := ProcessDir(dir)
	if err != nil {
		if !strings.Contains(err.Error(), "cannot start a program in a folder longer than 247 characters") {
			t.Fatalf("ProcessDir error = %v, want the path-length cause", err)
		}
		return
	}
	if units := utf16Units(got); units > maxProcessDirUnits {
		t.Fatalf("ProcessDir returned a %d-character path, want at most %d", units, maxProcessDirUnits)
	}
}
