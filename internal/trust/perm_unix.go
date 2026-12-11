//go:build unix

package trust

import (
	"fmt"
	"io/fs"
	"os"
	"syscall"
)

func checkPrivateFile(path string, info fs.FileInfo) error {
	if !info.Mode().IsRegular() {
		return fmt.Errorf("trust file %q is not a regular file", path)
	}
	if err := checkOwner(path, info); err != nil {
		return err
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		return fmt.Errorf("trust file %q has insecure permissions %04o (expected 0600)", path, perm)
	}
	return nil
}

func checkPrivateDir(dir string, info fs.FileInfo) error {
	if !info.IsDir() {
		return fmt.Errorf("trust directory %q is not a directory", dir)
	}
	if err := checkOwner(dir, info); err != nil {
		return err
	}
	if perm := info.Mode().Perm(); perm&0o022 != 0 {
		return fmt.Errorf("trust directory %q is group/world-writable (%04o)", dir, perm)
	}
	return nil
}

func checkOwner(path string, info fs.FileInfo) error {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
	}
	uid := os.Getuid()
	if uid >= 0 && uint64(st.Uid) != uint64(uid) {
		return fmt.Errorf("trust path %q is owned by uid %d, expected %d", path, st.Uid, uid)
	}
	return nil
}
