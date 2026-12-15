//go:build darwin

package diskpath

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// TestTrueCaseAsksTheKernelForTheStoredSpelling runs against the real volume: on a case-insensitive APFS volume
// a path spelled in the wrong case must come back with the casing stored on disk.
func TestTrueCaseAsksTheKernelForTheStoredSpelling(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(base, "myRepo", "pkg", "Sub", "calc.go")
	if err := os.MkdirAll(filepath.Dir(file), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("package sub\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	wrong := filepath.Join(base, "MYREPO", "PKG", "sub", "CALC.GO")
	if _, err := os.Stat(wrong); err != nil {
		t.Skipf("volume is case-sensitive (%v)", err)
	}
	if got := TrueCase(wrong); got != file {
		t.Fatalf("TrueCase(%q) = %q, want %q", wrong, got, file)
	}
	if got := TrueCase(filepath.Join(base, "MYREPO", "pkg", "NewFile.go")); got != filepath.Join(base, "myRepo", "pkg", "NewFile.go") {
		t.Fatalf("TrueCase of a missing file = %q, want the stored casing of its directory", got)
	}
}

func TestTrueCaseResolvesVarToPrivateVar(t *testing.T) {
	// $TMPDIR on macOS lives under /var/folders, which is a symlink to /private/var/folders.
	tmp := t.TempDir()
	if !strings.HasPrefix(tmp, "/var/") {
		t.Skipf("TMPDIR %q is not under /var", tmp)
	}
	got := TrueCase(tmp)
	if !strings.HasPrefix(got, "/private/var/") {
		t.Fatalf("TrueCase(%q) = %q, want the /private/var spelling", tmp, got)
	}
}

// TestTrueCaseDoesNotBlockOnNamedPipes: a path handed to a tool can name a FIFO, and opening one without
// O_NONBLOCK waits forever for a writer.
func TestTrueCaseDoesNotBlockOnNamedPipes(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), "Pipe")
	if err := unix.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan string, 1)
	go func() { done <- TrueCase(fifo) }()
	select {
	case got := <-done:
		if filepath.Base(got) != "Pipe" {
			t.Fatalf("TrueCase(%q) = %q", fifo, got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("TrueCase blocked on a named pipe")
	}
}
