//go:build !unix

package daemon

// usableSocketPath returns "" on non-Unix targets where the daemon serves TCP only.
func usableSocketPath(string) string {
	return ""
}
