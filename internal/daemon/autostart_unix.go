//go:build unix

package daemon

// usableSocketPath returns socketPath on Unix targets that support Unix domain sockets.
func usableSocketPath(socketPath string) string {
	return socketPath
}
