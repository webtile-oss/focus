//go:build !darwin && !windows

package delta

func foldPathCase(p string) string { return p }
