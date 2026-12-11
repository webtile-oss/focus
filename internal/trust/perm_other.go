//go:build !unix

package trust

import (
	"fmt"
	"io/fs"
)

func checkPrivateFile(path string, info fs.FileInfo) error {
	if !info.Mode().IsRegular() {
		return fmt.Errorf("trust file %q is not a regular file", path)
	}
	return nil
}

func checkPrivateDir(dir string, info fs.FileInfo) error {
	if !info.IsDir() {
		return fmt.Errorf("trust directory %q is not a directory", dir)
	}
	return nil
}
