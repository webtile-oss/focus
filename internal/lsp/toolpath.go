package lsp

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

// toolchainFallbackDirs lists the directories language servers and their toolchains usually live in on macOS.
// GUI-launched agents inherit a minimal PATH (/usr/bin:/bin) that contains none of them, so Homebrew, Go, and
// Cargo installs would otherwise be invisible. Other platforms rely on the PATH they are given.
func toolchainFallbackDirs(goos, home string) []string {
	if goos != "darwin" {
		return nil
	}
	dirs := []string{"/opt/homebrew/bin", "/usr/local/bin"}
	if home != "" {
		dirs = append(dirs,
			filepath.Join(home, ".local", "bin"),
			filepath.Join(home, "go", "bin"),
			filepath.Join(home, ".cargo", "bin"),
		)
	}
	return dirs
}

func platformFallbackDirs() []string {
	home, _ := os.UserHomeDir()
	return toolchainFallbackDirs(runtime.GOOS, home)
}

// LookPath is exec.LookPath that, on macOS, also searches the usual toolchain directories behind the explicit
// PATH, so a language server installed with Homebrew, `go install`, or Cargo is found even from a minimal PATH.
func LookPath(name string) (string, error) {
	found, err := exec.LookPath(name)
	if err == nil {
		return found, nil
	}
	return lookPathIn(name, platformFallbackDirs(), err)
}

func lookPathIn(name string, dirs []string, notFound error) (string, error) {
	for _, dir := range dirs {
		candidate := filepath.Join(dir, name)
		if isExecutableFile(candidate) {
			return candidate, nil
		}
	}
	return "", notFound
}

// WithToolchainPath returns environ with the existing toolchain fallback directories appended behind the
// explicit PATH. A language server such as gopls needs its toolchain (`go`) on PATH, which a minimal GUI PATH
// does not provide.
func WithToolchainPath(environ []string) []string {
	return appendFallbackPath(environ, platformFallbackDirs())
}

func appendFallbackPath(environ []string, dirs []string) []string {
	if len(dirs) == 0 {
		return environ
	}
	out := slices.Clone(environ)
	idx := -1
	current := ""
	for i, kv := range out {
		if key, value, ok := strings.Cut(kv, "="); ok && key == "PATH" {
			idx, current = i, value
		}
	}
	have := map[string]struct{}{}
	for _, d := range filepath.SplitList(current) {
		have[filepath.Clean(d)] = struct{}{}
	}
	extra := make([]string, 0, len(dirs))
	for _, d := range dirs {
		if _, dup := have[filepath.Clean(d)]; dup {
			continue
		}
		if info, err := os.Stat(d); err != nil || !info.IsDir() {
			continue
		}
		extra = append(extra, d)
	}
	if len(extra) == 0 {
		return out
	}
	list := append(filepath.SplitList(current), extra...)
	joined := "PATH=" + strings.Join(list, string(os.PathListSeparator))
	if idx >= 0 {
		out[idx] = joined
		return out
	}
	return append(out, joined)
}
