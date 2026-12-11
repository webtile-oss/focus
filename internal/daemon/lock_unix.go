//go:build unix

package daemon

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// AcquireLock takes an exclusive, non-blocking advisory lock on path. It creates the file (0600)
// and its parent directory (0700) when needed. It returns ErrLocked when another process holds the
// lock. The returned release function unlocks and closes the file.
func AcquireLock(path string) (release func() error, err error) {
	if err := ensurePrivateDir(filepath.Dir(path)); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // G304: lock path is configured by the daemon caller.
	if err != nil {
		return nil, fmt.Errorf("daemon: open lock %s: %w", path, err)
	}
	fd := int(f.Fd())
	if err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrLocked
		}
		return nil, fmt.Errorf("daemon: lock %s: %w", path, err)
	}
	return func() error {
		unlockErr := syscall.Flock(fd, syscall.LOCK_UN)
		return errors.Join(unlockErr, f.Close())
	}, nil
}
