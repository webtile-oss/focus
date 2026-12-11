//go:build !unix

package cli

import (
	"os"
	"syscall"
)

// serveSignals returns the signals that trigger graceful daemon draining and shutdown.
func serveSignals() []os.Signal {
	return []os.Signal{os.Interrupt, syscall.SIGTERM}
}

// interruptSignals returns the signals that cancel interactive CLI and stdio MCP commands.
func interruptSignals() []os.Signal {
	return []os.Signal{os.Interrupt, syscall.SIGTERM}
}
