//go:build unix

package setup

import (
	"io"
	"os"
)

// effectiveUID returns the effective user ID of the process.
func effectiveUID() int {
	return os.Geteuid()
}

// openControllingTerminal opens /dev/tty so setup reads its confirmation answer even when stdin is
// piped from an install script.
func openControllingTerminal() (io.ReadCloser, error) {
	return os.Open("/dev/tty")
}
