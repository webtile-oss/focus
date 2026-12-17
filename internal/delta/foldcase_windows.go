//go:build windows

package delta

import "strings"

// foldPathCase makes path keys case-insensitive: Windows volumes are case-insensitive by default, so
// the spelling a language server reports for a file may differ in case from the spelling a caller asked for.
func foldPathCase(p string) string { return strings.ToLower(p) }
