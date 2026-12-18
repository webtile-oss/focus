package daemon

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
)

// ErrRuntimeDirUnusable reports that a directory the daemon needs for its lock, log, or socket cannot be created
// or does not pass the owner-only check. The daemon cannot start there, so a caller may serve in-process instead.
var ErrRuntimeDirUnusable = errors.New("daemon: runtime directory unusable")

// unusableDirError keeps the message of a failed ensurePrivateDir and marks it with ErrRuntimeDirUnusable.
type unusableDirError struct {
	err error
}

func (e unusableDirError) Error() string { return e.err.Error() }

func (e unusableDirError) Unwrap() error { return e.err }

func (e unusableDirError) Is(target error) bool { return target == ErrRuntimeDirUnusable }

// ensurePrivateDir creates dir with mode 0700 when missing, or verifies that an existing path is a
// real directory private to the current user (never a symlink or group/world-accessible directory).
// Its failures match ErrRuntimeDirUnusable.
func ensurePrivateDir(dir string) error {
	if err := checkOrCreatePrivateDir(dir); err != nil {
		return unusableDirError{err: err}
	}
	return nil
}

func checkOrCreatePrivateDir(dir string) error {
	info, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("daemon: create directory %s: %w", dir, err)
		}
		info, err = os.Lstat(dir)
		if err != nil {
			return fmt.Errorf("daemon: inspect directory %s: %w", dir, err)
		}
		if info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("daemon: %s is not a directory", dir)
		}
		if err := checkPrivateDir(dir, info); err != nil {
			return err
		}
		if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // G302: directories require execute bit; 0700 is owner-only.
			return fmt.Errorf("daemon: restrict directory %s: %w", dir, err)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("daemon: inspect directory %s: %w", dir, err)
	}
	if info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("daemon: %s is not a directory", dir)
	}
	return checkPrivateDir(dir, info)
}
