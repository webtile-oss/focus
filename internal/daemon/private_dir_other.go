//go:build !unix

package daemon

import "io/fs"

// checkPrivateDir accepts existing directories on platforms without POSIX owner-only mode bits.
func checkPrivateDir(_ string, _ fs.FileInfo) error {
	return nil
}
