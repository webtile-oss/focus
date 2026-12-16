package daemon

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"syscall"
	"time"

	"github.com/webtile-oss/focus/internal/brand"
)

// socketProbeTimeout bounds the dial used to distinguish a live daemon from a stale socket file.
const socketProbeTimeout = 500 * time.Millisecond

// Longest Unix socket paths, in bytes without the terminating NUL. sun_path holds 108 bytes on Linux
// and 104 bytes on Darwin and the BSDs.
const (
	maxSocketPathLinux = 107
	maxSocketPathBSD   = 103
	socketFileName     = "daemon.sock"
)

// MaxSocketPath returns the longest Unix socket path, in bytes, that the kernel of goos accepts:
// 107 on Linux and 103 on Darwin and the BSDs. It returns 0 on Windows, which serves TCP only.
func MaxSocketPath(goos string) int {
	switch goos {
	case "windows", "plan9", "js", "wasip1":
		return 0
	case "darwin", "ios", "freebsd", "netbsd", "openbsd", "dragonfly":
		return maxSocketPathBSD
	default:
		return maxSocketPathLinux
	}
}

// CheckSocketPath returns an error naming the OS limit when path exceeds the longest Unix socket
// path allowed on this system. An empty path or a platform without Unix sockets passes.
func CheckSocketPath(path string) error {
	return checkSocketPathFor(path, runtime.GOOS)
}

func checkSocketPathFor(path, goos string) error {
	limit := MaxSocketPath(goos)
	if limit == 0 || path == "" || len(path) <= limit {
		return nil
	}
	return fmt.Errorf("socket path is %d bytes, longer than the %d bytes that %s allows for a Unix socket; use a shorter --socket path (or leave it unset)", len(path), limit, goos)
}

type socketEnv struct {
	goos         string
	getenv       func(string) string
	userCacheDir func() (string, error)
	tempDir      func() string
	uid          int
	privateDir   func(dir string) bool
}

func realSocketEnv(getenv func(string) string) socketEnv {
	if getenv == nil {
		getenv = os.Getenv
	}
	return socketEnv{
		goos:         runtime.GOOS,
		getenv:       getenv,
		userCacheDir: os.UserCacheDir,
		tempDir:      os.TempDir,
		uid:          os.Getuid(),
		privateDir:   isPrivateDir,
	}
}

// isPrivateDir reports whether dir is a real directory (not a symlink) owned by the current user
// with no group or other permission bits set.
func isPrivateDir(dir string) bool {
	info, err := os.Lstat(dir)
	if err != nil || info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
		return false
	}
	return checkPrivateDir(dir, info) == nil
}

// DefaultSocketPath returns the Unix domain socket path used when none is configured. It selects the
// first candidate that fits MaxSocketPath(runtime.GOOS):
//
//  1. $XDG_RUNTIME_DIR/webtile/focus/daemon.sock (when XDG_RUNTIME_DIR is absolute);
//  2. on Linux, /run/user/<uid>/webtile/focus/daemon.sock when /run/user/<uid> is private to the user;
//  3. <user cache dir>/webtile/focus/run/daemon.sock;
//  4. <temp dir>/wtf-<hash>/daemon.sock, a short 0700 directory keyed by user ID and cache path.
//
// It returns "" on Windows or when no candidate fits.
func DefaultSocketPath() string {
	return defaultSocketPath(realSocketEnv(os.Getenv))
}

// DefaultSocketPathWith returns DefaultSocketPath resolved using getenv.
func DefaultSocketPathWith(getenv func(string) string) string {
	return defaultSocketPath(realSocketEnv(getenv))
}

func defaultSocketPath(env socketEnv) string {
	limit := MaxSocketPath(env.goos)
	if limit == 0 {
		return ""
	}
	fits := func(path string) bool { return len(path) <= limit }
	if dir := env.getenv("XDG_RUNTIME_DIR"); dir != "" && filepath.IsAbs(dir) {
		if path := brand.DirPath(dir, socketFileName); fits(path) {
			return path
		}
	}
	if env.goos == "linux" {
		run := "/run/user/" + strconv.Itoa(env.uid)
		if path := brand.DirPath(run, socketFileName); fits(path) && env.privateDir(run) {
			return path
		}
	}
	cache, err := env.userCacheDir()
	if err == nil && filepath.IsAbs(cache) {
		if path := brand.DirPath(cache, "run", socketFileName); fits(path) {
			return path
		}
	}
	sum := sha256.Sum256([]byte(strconv.Itoa(env.uid) + "\x00" + cache))
	short := filepath.Join(env.tempDir(), "wtf-"+hex.EncodeToString(sum[:4]), socketFileName)
	if fits(short) {
		return short
	}
	return ""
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
