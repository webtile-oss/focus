//go:build unix

package daemon

import (
	"context"
	"errors"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"testing"
)

func TestUnixSocketStaleRecoveryLiveCollisionAndPermissions(t *testing.T) {
	t.Parallel()

	t.Run("stale socket removed and replaced with 0600 socket in 0700 dir", func(t *testing.T) {
		dir := shortSocketDir(t)
		sock := filepath.Join(dir, "d.sock")

		var lc net.ListenConfig
		ln, err := lc.Listen(t.Context(), "unix", sock)
		if err != nil {
			t.Fatalf("listen stale: %v", err)
		}
		uln, ok := ln.(*net.UnixListener)
		if !ok {
			t.Fatalf("listener is %T, want *net.UnixListener", ln)
		}
		uln.SetUnlinkOnClose(false)
		_ = ln.Close()

		srv, err := New(Options{
			Backend:    newFakeBackend(),
			SocketPath: sock,
			Listen:     "off",
			Logger:     discardLogger(),
		})
		if err != nil {
			t.Fatalf("New should recover stale socket, got: %v", err)
		}
		t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })

		info, err := os.Lstat(sock)
		if err != nil {
			t.Fatalf("lstat socket: %v", err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Errorf("socket perm = %04o, want 0600", perm)
		}
		dirInfo, err := os.Lstat(dir)
		if err != nil {
			t.Fatalf("lstat dir: %v", err)
		}
		if perm := dirInfo.Mode().Perm(); perm != 0o700 {
			t.Errorf("dir perm = %04o, want 0700", perm)
		}

		_, err = New(Options{
			Backend:    newFakeBackend(),
			SocketPath: sock,
			Listen:     "off",
			Logger:     discardLogger(),
		})
		already, ok := errors.AsType[*AlreadyRunningError](err)
		if !ok || already.Path != sock {
			t.Fatalf("second New err = %v, want *AlreadyRunningError(%s)", err, sock)
		}
	})

	t.Run("refuses symlink at socket path without modifying symlink or target", func(t *testing.T) {
		dir := shortSocketDir(t)
		target := filepath.Join(dir, "t.sock")
		link := filepath.Join(dir, "d.sock")

		var lc net.ListenConfig
		ln, err := lc.Listen(t.Context(), "unix", target)
		if err != nil {
			t.Fatalf("listen target: %v", err)
		}
		uln, ok := ln.(*net.UnixListener)
		if !ok {
			t.Fatalf("listener is %T, want *net.UnixListener", ln)
		}
		uln.SetUnlinkOnClose(false)
		_ = ln.Close()

		if err := os.Symlink(target, link); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		err = claimSocketPath(link)
		if err == nil {
			t.Fatal("claimSocketPath(symlink) = nil, want error")
		}
		if _, ok := errors.AsType[*AlreadyRunningError](err); ok {
			t.Fatalf("symlink should be refused, not AlreadyRunningError: %v", err)
		}
		if info, statErr := os.Lstat(link); statErr != nil || info.Mode().Type() != fs.ModeSymlink {
			t.Fatalf("symlink modified: info=%v err=%v", info, statErr)
		}
		if info, statErr := os.Lstat(target); statErr != nil || info.Mode().Type() != fs.ModeSocket {
			t.Fatalf("target modified: info=%v err=%v", info, statErr)
		}
	})

	t.Run("refuses non-socket regular file", func(t *testing.T) {
		dir := shortSocketDir(t)
		notSock := filepath.Join(dir, "d.sock")
		if err := os.WriteFile(notSock, []byte("keep me"), 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}

		_, err := New(Options{
			Backend:    newFakeBackend(),
			SocketPath: notSock,
			Listen:     "off",
			Logger:     discardLogger(),
		})
		if err == nil {
			t.Fatal("expected error when socket path is a regular file")
		}
		if _, statErr := os.Stat(notSock); statErr != nil {
			t.Errorf("regular file should be left untouched, stat err = %v", statErr)
		}
	})

	t.Run("refuses group or world accessible directory", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "wide")
		if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // G301: test intentionally creates a 0755 dir to verify refusal.
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.Chmod(dir, 0o755); err != nil { //nolint:gosec // G302: test intentionally sets 0755 to verify refusal.
			t.Fatalf("chmod: %v", err)
		}
		_, err := New(Options{
			Backend:    newFakeBackend(),
			SocketPath: filepath.Join(dir, "d.sock"),
			Listen:     "off",
			Logger:     discardLogger(),
		})
		if err == nil {
			t.Fatal("expected error for 0755 socket directory")
		}
	})

	t.Run("refuses symlink as private directory", func(t *testing.T) {
		root := t.TempDir()
		realDir := filepath.Join(root, "real")
		if err := os.Mkdir(realDir, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		linkDir := filepath.Join(root, "link")
		if err := os.Symlink(realDir, linkDir); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		if err := ensurePrivateDir(linkDir); err == nil {
			t.Fatal("ensurePrivateDir(symlink) = nil, want error")
		}
	})
}
