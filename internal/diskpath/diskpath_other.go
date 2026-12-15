//go:build !darwin

package diskpath

const enabled = false

func storedPath(string) (string, bool) { return "", false }
