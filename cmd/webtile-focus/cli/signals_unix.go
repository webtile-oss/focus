//go:build unix

package cli

import (
	"os"
	"syscall"
)

// serveSignals returns the signals that trigger graceful daemon draining and shutdown.
// SIGHUP is included so a closed terminal drains in-flight requests cleanly.
func serveSignals() []os.Signal {
	return []os.Signal{os.Interrupt, syscall.SIGTERM, syscall.SIGHUP}
}

// interruptSignals returns the signals that cancel interactive CLI and stdio MCP commands.
func interruptSignals() []os.Signal {
	return []os.Signal{os.Interrupt, syscall.SIGTERM}
}
