//go:build !unix

package harnesscan

import "testing"

func makeFIFO(t *testing.T, _ string) {
	t.Helper()
	t.Skip("named pipes are a Unix file type")
}
