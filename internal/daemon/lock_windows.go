//go:build windows

package daemon

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

// AcquireLock takes an exclusive, non-blocking OS file lock on path via LockFileEx so a crashed
// process never leaves a permanent stale lockfile behind. It creates the file (0600) and its
// parent directory when needed and returns ErrLocked when another process or handle holds the lock.
func AcquireLock(path string) (release func() error, err error) {
	if err := ensurePrivateDir(filepath.Dir(path)); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // G304: lock path is configured by the daemon caller.
	if err != nil {
		return nil, fmt.Errorf("daemon: open lock %s: %w", path, err)
	}
	handle := windows.Handle(f.Fd())
	var ol windows.Overlapped
	const flags = windows.LOCKFILE_EXCLUSIVE_LOCK | windows.LOCKFILE_FAIL_IMMEDIATELY
	if err := windows.LockFileEx(handle, flags, 0, 1, 0, &ol); err != nil {
		_ = f.Close()
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return nil, ErrLocked
		}
		return nil, fmt.Errorf("daemon: lock %s: %w", path, err)
	}
	return func() error {
		var unlockOL windows.Overlapped
		unlockErr := windows.UnlockFileEx(handle, 0, 1, 0, &unlockOL)
		return errors.Join(unlockErr, f.Close())
	}, nil
}
