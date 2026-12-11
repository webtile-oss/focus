//go:build !unix

package setup

import (
	"io"
	"os"
)

// effectiveUID returns -1 on platforms without a POSIX effective user ID.
func effectiveUID() int {
	return -1
}

// openControllingTerminal opens the Windows console input so setup reads its answer even when
// stdin is piped.
func openControllingTerminal() (io.ReadCloser, error) {
	return os.Open("CONIN$")
}
