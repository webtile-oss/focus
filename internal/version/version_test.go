package version

import (
	"strings"
	"testing"
)

func TestInfoFormat(t *testing.T) {
	info := Info()
	if !strings.HasPrefix(info, "webtile-focus ") {
		t.Fatalf("Info() = %q, want webtile-focus prefix", info)
	}
	if got := resolveCommit("dev", "unknown", "abc1234"); got != "abc1234" {
		t.Fatalf("resolveCommit = %q, want abc1234", got)
	}
	if got := resolveCommit("0.1.0", "deadbeef", "abc1234"); got != "deadbeef" {
		t.Fatalf("resolveCommit = %q, want deadbeef", got)
	}
}
