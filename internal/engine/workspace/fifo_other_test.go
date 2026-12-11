//go:build !unix

package workspace

import "testing"

func createTestFIFO(t *testing.T, _ string) bool {
	t.Helper()
	return false
}
