package setup

import (
	"io/fs"
	"testing"
)

// TestFileModeMatchesComparesWritabilityOnWindows checks the mode seam that skills and the Pi extension use to decide
// whether an identical file needs a rewrite. Windows reports 0666 for a writable file, so only writability counts there.
func TestFileModeMatchesComparesWritabilityOnWindows(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		got, want fs.FileMode
		goos      string
		matches   bool
	}{
		{name: "windows writable file matches 0644", got: 0o666, want: 0o644, goos: "windows", matches: true},
		{name: "windows read-only file needs a rewrite", got: 0o444, want: 0o644, goos: "windows", matches: false},
		{name: "linux 0666 does not match 0644", got: 0o666, want: 0o644, goos: "linux", matches: false},
		{name: "linux exact mode matches", got: 0o644, want: 0o644, goos: "linux", matches: true},
		{name: "darwin 0600 does not match 0644", got: 0o600, want: 0o644, goos: "darwin", matches: false},
	}
	for _, tt := range tests {
		if got := fileModeMatches(tt.got, tt.want, tt.goos); got != tt.matches {
			t.Errorf("%s: fileModeMatches(%o, %o, %q) = %v, want %v", tt.name, tt.got, tt.want, tt.goos, got, tt.matches)
		}
	}
}
