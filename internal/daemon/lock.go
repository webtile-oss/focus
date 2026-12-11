package daemon

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
)

// ErrLocked reports that another process holds the daemon start lock file.
var ErrLocked = errors.New("daemon: lock is held by another process")

// createLockFile takes the lock by creating path exclusively on platforms without flock.
func createLockFile(path string) (release func() error, err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) //nolint:gosec // G304: lock path is configured by the daemon caller.
	if errors.Is(err, fs.ErrExist) {
		return nil, ErrLocked
	}
	if err != nil {
		return nil, fmt.Errorf("daemon: create lock %s: %w", path, err)
	}
	return func() error {
		closeErr := f.Close()
		removeErr := os.Remove(path)
		return errors.Join(closeErr, removeErr)
	}, nil
}
