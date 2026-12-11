package daemon

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
)

// ensurePrivateDir creates dir with mode 0700 when missing, or verifies that an existing path is a
// real directory private to the current user (never a symlink or group/world-accessible directory).
func ensurePrivateDir(dir string) error {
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
