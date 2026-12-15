//go:build !darwin

package delta

func foldPathCase(p string) string { return p }
