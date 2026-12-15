// Package diskpath recovers the spelling a file system stores for a path.
//
// macOS volumes are case-insensitive by default, so Main.go and main.go name the same file while the language
// servers, the trust store, and diagnostics all compare paths as exact strings. On darwin, TrueCase asks the
// kernel for the path as it is stored on disk (fcntl F_GETPATH), which also resolves aliases such as /var to
// /private/var. On every other platform it returns the path unchanged.
package diskpath

import "path/filepath"

// TrueCase returns p with every existing path component spelled as stored on disk. Components that do not
// exist keep the spelling they were given, so a file that is about to be created still gets the true casing of
// its directory. Where the platform does not need this, p is returned (cleaned) unchanged.
func TrueCase(p string) string {
	if p == "" {
		return p
	}
	if !enabled {
		return p
	}
	return trueCaseWith(p, storedPath)
}

// trueCaseWith resolves p through lookup, which returns the stored spelling of an existing path. The walk goes up
// to the nearest existing ancestor and appends the remaining components verbatim.
func trueCaseWith(p string, lookup func(string) (string, bool)) string {
	p = filepath.Clean(p)
	existing := p
	var rest []string
	for {
		if stored, ok := lookup(existing); ok {
			return filepath.Join(append([]string{stored}, rest...)...)
		}
		parent := filepath.Dir(existing)
		if parent == existing {
			return p
		}
		rest = append([]string{filepath.Base(existing)}, rest...)
		existing = parent
	}
}
