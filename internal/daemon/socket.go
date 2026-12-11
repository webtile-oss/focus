package daemon

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"time"

	"github.com/webtile-oss/focus/internal/brand"
)

// socketProbeTimeout bounds the dial used to distinguish a live daemon from a stale socket file.
const socketProbeTimeout = 500 * time.Millisecond

// DefaultSocketPath returns the Unix domain socket path used when none is configured:
// $XDG_RUNTIME_DIR/webtile/focus/daemon.sock, or <user cache dir>/webtile/focus/run/daemon.sock
// when XDG_RUNTIME_DIR is unset or relative. It returns "" on Windows or when no cache directory is available.
func DefaultSocketPath() string {
	if runtime.GOOS == "windows" {
		return ""
	}
	if dir := os.Getenv("XDG_RUNTIME_DIR"); dir != "" && filepath.IsAbs(dir) {
		return brand.DirPath(dir, "daemon.sock")
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	return brand.DirPath(cache, "run", "daemon.sock")
}

// claimSocketPath ensures path is free for a new Unix listener. A missing path is ready. A socket
// with a live listener returns *AlreadyRunningError. A stale socket (ECONNREFUSED) is removed. Any
// non-socket file is refused and left untouched.
func claimSocketPath(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("daemon: inspect socket path %s: %w", path, err)
	}
	if info.Mode().Type() != fs.ModeSocket {
		return fmt.Errorf("daemon: %s exists and is not a socket; remove it or choose another socket path", path)
	}
	//nolint:noctx // New probes the local Unix socket synchronously with a 500ms timeout before Serve(ctx).
	conn, err := net.DialTimeout("unix", path, socketProbeTimeout)
	if err == nil {
		_ = conn.Close()
		return &AlreadyRunningError{Path: path}
	}
	if !errors.Is(err, syscall.ECONNREFUSED) {
		return fmt.Errorf("daemon: probe socket %s: %w", path, err)
	}
	if err := os.Remove(path); err != nil {
		return fmt.Errorf("daemon: remove stale socket %s: %w", path, err)
	}
	return nil
}

// listenUnix binds a Unix domain socket at path and restricts it to owner-only permissions (0600).
// Its parent directory is already validated to mode 0700 by ensurePrivateDir.
func listenUnix(path string) (net.Listener, error) {
	//nolint:noctx // New binds the Unix socket synchronously before Serve(ctx) runs.
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("daemon: listen on unix socket %s: %w", path, err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("daemon: restrict unix socket %s: %w", path, err)
	}
	return ln, nil
}
