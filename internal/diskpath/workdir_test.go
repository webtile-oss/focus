package diskpath

import (
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestProcessDirPassesLongPathThroughOffWindows(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("Windows path limits are covered by workdir_windows_test.go")
	}
	long := filepath.Join(t.TempDir(), strings.Repeat("a", 300))
	got, err := ProcessDir(long)
	if err != nil {
		t.Fatalf("ProcessDir(%d-character path) error = %v, want nil", len(long), err)
	}
	if got != long {
		t.Fatalf("ProcessDir(%q) = %q, want the path unchanged", long, got)
	}
}
