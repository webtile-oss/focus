package workspace

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

func TestIsNoisePath(t *testing.T) {
	noise := []string{
		".git/config",
		"node_modules/pkg/index.js",
		"sub/node_modules/a.ts",
		"vendor/github.com/x/y.go",
		".venv/lib/python/mod.py",
		"target/debug/main.rs",
		"web/dist/app.js",
		"pkg/__pycache__/mod.pyc",
		`nested\vendor\dep.go`,
	}
	for _, p := range noise {
		if !IsNoisePath(p) {
			t.Errorf("IsNoisePath(%q) = false, want true", p)
		}
	}

	clean := []string{
		"",
		"main.go",
		"internal/engine/manager.go",
		"src/target_utils.go",
		"src/distributed/node.go",
		"my_vendor_lib/foo.go",
	}
	for _, p := range clean {
		if IsNoisePath(p) {
			t.Errorf("IsNoisePath(%q) = true, want false", p)
		}
	}
}

func TestMatchGitignoreRules(t *testing.T) {
	content := `
# Comment line
/root_only.go
sub/exact.go
build_out/
/top_dir/
**/deep/gen/
**/multi/match.go
*.tmp.go
!keep.tmp.go
[malformed_glob
`
	paths := []string{
		"root_only.go",
		"nested/root_only.go",
		"sub/exact.go",
		"other/sub/exact.go",
		"build_out/a.go",
		"pkg/build_out/b.go",
		"build_out",
		"top_dir/a.go",
		"nested/top_dir/a.go",
		"deep/gen/x.go",
		"a/b/deep/gen/x.go",
		"multi/match.go",
		"x/y/multi/match.go",
		"drop.tmp.go",
		"pkg/drop.tmp.go",
		"keep.tmp.go",
		"pkg/keep.tmp.go",
		"normal.go",
	}

	got := matchGitignoreContent(content, paths)

	wantIgnored := map[string]bool{
		"root_only.go":        true,
		"nested/root_only.go": false,
		"sub/exact.go":        true,
		"other/sub/exact.go":  false,
		"build_out/a.go":      true,
		"pkg/build_out/b.go":  true,
		"build_out":           false, // dirOnly rule must not ignore a root file of the same name
		"top_dir/a.go":        true,
		"nested/top_dir/a.go": false, // anchored dirOnly rule
		"deep/gen/x.go":       true,
		"a/b/deep/gen/x.go":   true,
		"multi/match.go":      true,
		"x/y/multi/match.go":  true,
		"drop.tmp.go":         true,
		"pkg/drop.tmp.go":     true,
		"keep.tmp.go":         false, // negated
		"pkg/keep.tmp.go":     false, // negated
		"normal.go":           false,
	}

	for p, want := range wantIgnored {
		if got[p] != want {
			t.Errorf("matchGitignoreContent[%q] = %v, want %v", p, got[p], want)
		}
	}
}

func TestFilterIgnoredPathsUntrustedNeverInvokesGit(t *testing.T) {
	ws := t.TempDir()
	writeFileMust(t, filepath.Join(ws, ".gitignore"), "*.gen.go\n")
	genFile := filepath.Join(ws, "foo.gen.go")
	excludeOnlyFile := filepath.Join(ws, "exclude_only.go")
	normalFile := filepath.Join(ws, "main.go")
	writeFileMust(t, genFile, "package main\n")
	writeFileMust(t, excludeOnlyFile, "package main\n")
	writeFileMust(t, normalFile, "package main\n")

	// Initialize a real git repo and add a rule ONLY in .git/info/exclude.
	hasGit := false
	if gitBin, err := exec.LookPath("git"); err == nil {
		//nolint:gosec // G204: gitBin from LookPath in isolated test temp dir.
		cmd := exec.CommandContext(t.Context(), gitBin, "init", "-q")
		cmd.Dir = ws
		if out, initErr := cmd.CombinedOutput(); initErr != nil {
			t.Fatalf("git init: %v (%s)", initErr, string(out))
		}
		writeFileMust(t, filepath.Join(ws, ".git", "info", "exclude"), "exclude_only.go\n")
		hasGit = true
	}

	// Verify trusted=true invokes git check-ignore (honoring .git/info/exclude).
	if hasGit {
		trustedIgnored := FilterIgnoredPaths(t.Context(), ws, []string{genFile, excludeOnlyFile, normalFile, genFile}, true)
		if !trustedIgnored[genFile] {
			t.Fatalf("trusted: expected %s ignored", genFile)
		}
		if !trustedIgnored[excludeOnlyFile] {
			t.Fatalf("trusted: expected %s ignored via .git/info/exclude", excludeOnlyFile)
		}
		if trustedIgnored[normalFile] {
			t.Fatalf("trusted: expected %s NOT ignored", normalFile)
		}
	}

	// Place a canary git shim first in PATH to prove untrusted mode NEVER invokes git.
	if runtime.GOOS != "windows" {
		shimDir := t.TempDir()
		markerFile := filepath.Join(t.TempDir(), "git_was_invoked")
		shimScript := "#!/bin/sh\necho invoked > \"" + markerFile + "\"\nexit 0\n"
		shimPath := filepath.Join(shimDir, "git")
		//nolint:gosec // G306: executable bit required for PATH canary script in isolated test dir.
		if err := os.WriteFile(shimPath, []byte(shimScript), 0o700); err != nil {
			t.Fatalf("write git shim: %v", err)
		}
		t.Setenv("PATH", shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		untrustedIgnored := FilterIgnoredPaths(t.Context(), ws, []string{genFile, excludeOnlyFile, normalFile, genFile}, false)
		if _, err := os.Stat(markerFile); err == nil {
			t.Fatal("SECURITY FAILURE: untrusted FilterIgnoredPaths invoked git subprocess!")
		}
		if !untrustedIgnored[genFile] {
			t.Fatalf("untrusted: expected %s ignored via pure-Go .gitignore", genFile)
		}
		if untrustedIgnored[excludeOnlyFile] {
			t.Fatalf("untrusted: expected %s NOT ignored (git info/exclude must not run)", excludeOnlyFile)
		}
		if untrustedIgnored[normalFile] {
			t.Fatalf("untrusted: expected %s NOT ignored", normalFile)
		}
	}
}

func TestMatchRootGitignoreRejectsSymlinkFIFOAndOversized(t *testing.T) {
	// 1. Symlink .gitignore (pointing either inside or outside workspace) must be rejected.
	t.Run("symlink gitignore rejected", func(t *testing.T) {
		ws := t.TempDir()
		outside := t.TempDir()
		target := filepath.Join(outside, "real_ignore")
		writeFileMust(t, target, "*.go\n")
		writeFileMust(t, filepath.Join(ws, "main.go"), "package main\n")

		if err := os.Symlink(target, filepath.Join(ws, ".gitignore")); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}

		ignored := FilterIgnoredPaths(t.Context(), ws, []string{filepath.Join(ws, "main.go")}, false)
		if ignored[filepath.Join(ws, "main.go")] {
			t.Fatal("expected symlink .gitignore to be ignored/rejected, not followed")
		}
	})

	t.Run("in-workspace symlink gitignore rejected", func(t *testing.T) {
		ws := t.TempDir()
		writeFileMust(t, filepath.Join(ws, "rules.txt"), "*.go\n")
		writeFileMust(t, filepath.Join(ws, "main.go"), "package main\n")

		if err := os.Symlink(filepath.Join(ws, "rules.txt"), filepath.Join(ws, ".gitignore")); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}

		ignored := FilterIgnoredPaths(t.Context(), ws, []string{filepath.Join(ws, "main.go")}, false)
		if ignored[filepath.Join(ws, "main.go")] {
			t.Fatal("expected symlink .gitignore (even in-workspace) to be rejected by Lstat IsRegular check")
		}
	})

	// 2. Oversized .gitignore (> 1 MiB) must be rejected safely.
	t.Run("oversized gitignore rejected", func(t *testing.T) {
		ws := t.TempDir()
		writeFileMust(t, filepath.Join(ws, "main.go"), "package main\n")
		huge := append([]byte("*.go\n"), bytes.Repeat([]byte("#\n"), int(maxGitignoreBytes/2)+10)...)
		if err := os.WriteFile(filepath.Join(ws, ".gitignore"), huge, 0o600); err != nil {
			t.Fatalf("write huge .gitignore: %v", err)
		}

		ignored := FilterIgnoredPaths(t.Context(), ws, []string{filepath.Join(ws, "main.go")}, false)
		if ignored[filepath.Join(ws, "main.go")] {
			t.Fatal("expected >1 MiB .gitignore to be rejected")
		}
	})

	// 3. FIFO .gitignore must be rejected without blocking.
	t.Run("fifo gitignore rejected without hang", func(t *testing.T) {
		ws := t.TempDir()
		writeFileMust(t, filepath.Join(ws, "main.go"), "package main\n")
		if !createTestFIFO(t, filepath.Join(ws, ".gitignore")) {
			return
		}

		ignored := FilterIgnoredPaths(t.Context(), ws, []string{filepath.Join(ws, "main.go")}, false)
		if ignored[filepath.Join(ws, "main.go")] {
			t.Fatal("expected FIFO .gitignore to be rejected")
		}
	})
}

func FuzzMatchRootGitignore(f *testing.F) {
	f.Add("*.gen.go\n!keep.gen.go\nbuild/\n/root.txt\n**/deep/out/\n", "deep/out/a.go")
	f.Add("[\n[a-\n[\\]\n***\n/**/**/\n", "a/b/c.go")
	f.Add("", "main.go")
	f.Add("# comment\r\n!*\r\n/a/b/c\r\n", "a/b/c/d.go")
	f.Add("**/sub/file.go\n", "x/y/sub/file.go")

	ws := f.TempDir()
	f.Fuzz(func(t *testing.T, content, relPath string) {
		if len(content) > 64*1024 {
			content = content[:64*1024]
		}
		if len(relPath) > 4096 {
			relPath = relPath[:4096]
		}

		_ = matchGitignoreContent(content, []string{relPath, "a/b/c.go", "root.go"})

		if err := os.WriteFile(filepath.Join(ws, ".gitignore"), []byte(content), 0o600); err != nil {
			t.Fatalf("write .gitignore: %v", err)
		}
		_ = matchRootGitignore(ws, []string{relPath, "a/b/c.go"})
	})
}
