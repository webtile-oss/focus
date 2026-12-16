package snapshot

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/webtile-oss/focus/internal/envutil"
)

func requireGit(t *testing.T) string {
	t.Helper()
	bin, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git binary not available")
	}
	return bin
}

func runTestGit(t *testing.T, gitBin, dir string, args ...string) string {
	t.Helper()
	//nolint:gosec // G204: test executes resolved git binary inside t.TempDir().
	cmd := exec.CommandContext(t.Context(), gitBin, args...)
	cmd.Dir = dir
	cmd.Env = envutil.SanitizeGitEnv(os.Environ(),
		"GIT_OPTIONAL_LOCKS=0",
		"LC_ALL=C",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_AUTHOR_NAME=Focus Test",
		"GIT_AUTHOR_EMAIL=test@webtile.local",
		"GIT_COMMITTER_NAME=Focus Test",
		"GIT_COMMITTER_EMAIL=test@webtile.local",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
	return string(out)
}

func fileSHA256(t *testing.T, p string) string {
	t.Helper()
	//nolint:gosec // G304: test reads files created inside t.TempDir().
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read %s: %v", p, err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func initTestRepo(t *testing.T) (gitBin, dir string) {
	t.Helper()
	gitBin = requireGit(t)
	dir = t.TempDir()

	runTestGit(t, gitBin, dir, "init", "-q")
	writeFile(t, filepath.Join(dir, ".gitignore"), "*.log\nbuild/\n")
	writeFile(t, filepath.Join(dir, "main.go"), "package main\n\nfunc main() {}\n")
	writeFile(t, filepath.Join(dir, "pkg", "util.go"), "package pkg\n\nfunc Helper() int { return 1 }\n")
	runTestGit(t, gitBin, dir, "add", "-A")
	runTestGit(t, gitBin, dir, "-c", "maintenance.auto=false", "-c", "gc.auto=0", "commit", "-q", "-m", "initial commit")
	return gitBin, dir
}

func writeFile(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(p), err)
	}
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
}

func TestGitSnapshotLeavesRealIndexUntouched(t *testing.T) {
	gitBin, dir := initTestRepo(t)
	ctx := t.Context()

	// Create a staged change in the user's real .git/index AND a distinct unstaged edit
	// plus an untracked file in the working tree.
	writeFile(t, filepath.Join(dir, "staged.go"), "package main\n// staged v1\n")
	runTestGit(t, gitBin, dir, "add", "staged.go")
	writeFile(t, filepath.Join(dir, "staged.go"), "package main\n// working tree v2 (unstaged)\n")
	writeFile(t, filepath.Join(dir, "untracked.go"), "package main\n// brand new untracked\n")

	indexPath := filepath.Join(dir, ".git", "index")
	indexHashBefore := fileSHA256(t, indexPath)
	cachedBefore := runTestGit(t, gitBin, dir, "diff", "--cached", "--name-status")
	statusBefore := runTestGit(t, gitBin, dir, "status", "--porcelain")

	snap, err := CaptureWithOptions(ctx, dir, []string{"main.go", "staged.go"}, CaptureOptions{Trusted: true})
	if err != nil {
		t.Fatalf("Capture failed: %v", err)
	}
	if !snap.IsGit {
		t.Fatalf("expected IsGit=true")
	}
	if !isValidGitHash(snap.TreeHash) {
		t.Fatalf("invalid TreeHash: %q", snap.TreeHash)
	}
	if got := snap.Files["staged.go"].Content; !strings.Contains(got, "working tree v2") {
		t.Fatalf("expected working-tree content in snap.Files[staged.go], got %q", got)
	}

	indexHashAfter := fileSHA256(t, indexPath)
	cachedAfter := runTestGit(t, gitBin, dir, "diff", "--cached", "--name-status")
	statusAfter := runTestGit(t, gitBin, dir, "status", "--porcelain")

	if indexHashBefore != indexHashAfter {
		t.Fatalf(".git/index was modified! before=%s after=%s", indexHashBefore, indexHashAfter)
	}
	if cachedBefore != cachedAfter {
		t.Fatalf("git diff --cached changed!\nbefore:\n%s\nafter:\n%s", cachedBefore, cachedAfter)
	}
	if statusBefore != statusAfter {
		t.Fatalf("git status --porcelain changed!\nbefore:\n%s\nafter:\n%s", statusBefore, statusAfter)
	}
}

func TestGitSnapshotDetectsFileWriteShellMutationAndIgnoresGitignore(t *testing.T) {
	_, dir := initTestRepo(t)
	ctx := t.Context()
	trusted := CaptureOptions{Trusted: true}

	before, err := CaptureWithOptions(ctx, dir, nil, trusted)
	if err != nil {
		t.Fatalf("Capture before: %v", err)
	}

	// Unchanged working tree -> empty diff.
	same, err := CaptureWithOptions(ctx, dir, nil, trusted)
	if err != nil {
		t.Fatalf("Capture same: %v", err)
	}
	changedSame, err := DiffChangedFiles(ctx, before, same)
	if err != nil {
		t.Fatalf("DiffChangedFiles same: %v", err)
	}
	if len(changedSame) != 0 {
		t.Fatalf("expected 0 changed files, got %v", changedSame)
	}

	// Creating/editing .gitignored files must NOT show up as changed.
	writeFile(t, filepath.Join(dir, "debug.log"), "ignored log line\n")
	writeFile(t, filepath.Join(dir, "build", "output.txt"), "ignored build output\n")
	afterIgnored, err := CaptureWithOptions(ctx, dir, nil, trusted)
	if err != nil {
		t.Fatalf("Capture afterIgnored: %v", err)
	}
	changedIgnored, err := DiffChangedFiles(ctx, before, afterIgnored)
	if err != nil {
		t.Fatalf("DiffChangedFiles ignored: %v", err)
	}
	if len(changedIgnored) != 0 {
		t.Fatalf("expected .gitignore files to be ignored, got %v", changedIgnored)
	}

	// 1. Edit via direct file write.
	writeFile(t, filepath.Join(dir, "main.go"), "package main\n\nfunc main() { println(1) }\n")
	// 2. Add a new untracked file.
	writeFile(t, filepath.Join(dir, "added.go"), "package main\n")
	// 3. Mutate a file via an external shell command.
	utilPath := filepath.Join(dir, "pkg", "util.go")
	if runtime.GOOS == "windows" {
		//nolint:gosec // G204: test verifies snapshot detects shell mutation inside t.TempDir().
		cmd := exec.CommandContext(ctx, "cmd", "/C", "echo // shell edit>>"+utilPath)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("shell mutation failed: %v (%s)", err, string(out))
		}
	} else {
		//nolint:gosec // G204: test verifies snapshot detects shell mutation inside t.TempDir().
		cmd := exec.CommandContext(ctx, "sh", "-c", `printf '\n// shell mutation\n' >> "$1"`, "--", utilPath)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("shell mutation failed: %v (%s)", err, string(out))
		}
	}

	afterEdit, err := CaptureWithOptions(ctx, dir, nil, trusted)
	if err != nil {
		t.Fatalf("Capture afterEdit: %v", err)
	}
	changed, err := DiffChangedFiles(ctx, before, afterEdit)
	if err != nil {
		t.Fatalf("DiffChangedFiles afterEdit: %v", err)
	}

	want := []string{"added.go", "main.go", "pkg/util.go"}
	if !reflect.DeepEqual(changed, want) {
		t.Fatalf("changed = %v, want %v", changed, want)
	}

	// 4. Delete a file and verify deletion is detected relative to afterEdit.
	if err := os.Remove(filepath.Join(dir, "added.go")); err != nil {
		t.Fatalf("remove added.go: %v", err)
	}
	afterDelete, err := CaptureWithOptions(ctx, dir, nil, trusted)
	if err != nil {
		t.Fatalf("Capture afterDelete: %v", err)
	}
	changedDel, err := DiffChangedFiles(ctx, afterEdit, afterDelete)
	if err != nil {
		t.Fatalf("DiffChangedFiles afterDelete: %v", err)
	}
	if !reflect.DeepEqual(changedDel, []string{"added.go"}) {
		t.Fatalf("changedDel = %v, want [added.go]", changedDel)
	}

	// 5. Filenames containing spaces are handled accurately via -z NUL output.
	writeFile(t, filepath.Join(dir, "my dir", "hello world.go"), "package mydir\n")
	afterSpaces, err := CaptureWithOptions(ctx, dir, nil, trusted)
	if err != nil {
		t.Fatalf("Capture afterSpaces: %v", err)
	}
	changedSpaces, err := DiffChangedFiles(ctx, afterDelete, afterSpaces)
	if err != nil {
		t.Fatalf("DiffChangedFiles afterSpaces: %v", err)
	}
	if !reflect.DeepEqual(changedSpaces, []string{"my dir/hello world.go"}) {
		t.Fatalf("changedSpaces = %v, want [my dir/hello world.go]", changedSpaces)
	}
}

func TestGitUnavailableFallsBackToWalk(t *testing.T) {
	_, dir := initTestRepo(t)
	t.Setenv("PATH", "")
	ctx := t.Context()
	trusted := CaptureOptions{Trusted: true}

	before, err := CaptureWithOptions(ctx, dir, nil, trusted)
	if err != nil {
		t.Fatalf("Capture without git in PATH: %v", err)
	}
	if before.IsGit {
		t.Fatalf("expected IsGit=false when git is unavailable")
	}

	writeFile(t, filepath.Join(dir, "main.go"), "package main\n// fallback edit\n")
	after, err := CaptureWithOptions(ctx, dir, nil, trusted)
	if err != nil {
		t.Fatalf("Capture after without git in PATH: %v", err)
	}
	changed, err := DiffChangedFiles(ctx, before, after)
	if err != nil {
		t.Fatalf("DiffChangedFiles without git: %v", err)
	}
	if !reflect.DeepEqual(changed, []string{"main.go"}) {
		t.Fatalf("changed without git = %v, want [main.go]", changed)
	}
}

func TestGitSnapshotCleansUpTempIndexDir(t *testing.T) {
	_, dir := initTestRepo(t)
	customTmp := t.TempDir()
	t.Setenv("TMPDIR", customTmp)
	t.Setenv("TEMP", customTmp)
	t.Setenv("TMP", customTmp)

	if _, err := CaptureWithOptions(t.Context(), dir, nil, CaptureOptions{Trusted: true}); err != nil {
		t.Fatalf("Capture failed: %v", err)
	}

	entries, err := os.ReadDir(customTmp)
	if err != nil {
		t.Fatalf("ReadDir customTmp: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected temp index dir to be cleaned up, found %d leftover entries", len(entries))
	}
}

func TestGitSnapshotSubdirectoryWorkspace(t *testing.T) {
	_, dir := initTestRepo(t)
	subDir := filepath.Join(dir, "pkg")
	ctx := t.Context()
	trusted := CaptureOptions{Trusted: true}

	before, err := CaptureWithOptions(ctx, subDir, nil, trusted)
	if err != nil {
		t.Fatalf("Capture subDir before: %v", err)
	}

	// Edit a file outside subDir AND a file inside subDir.
	writeFile(t, filepath.Join(dir, "main.go"), "package main\n// root changed\n")
	writeFile(t, filepath.Join(subDir, "util.go"), "package pkg\n\nfunc Helper() int { return 2 }\n")

	after, err := CaptureWithOptions(ctx, subDir, nil, trusted)
	if err != nil {
		t.Fatalf("Capture subDir after: %v", err)
	}

	changed, err := DiffChangedFiles(ctx, before, after)
	if err != nil {
		t.Fatalf("DiffChangedFiles subDir: %v", err)
	}
	if !reflect.DeepEqual(changed, []string{"util.go"}) {
		t.Fatalf("subDir changed = %v, want [util.go]", changed)
	}
}

func TestNonGitFallbackWalkAndSkipDirs(t *testing.T) {
	dir := t.TempDir()
	ctx := t.Context()

	writeFile(t, filepath.Join(dir, "app.go"), "package app\nconst v = 1\n")
	writeFile(t, filepath.Join(dir, "keep.go"), "package app\n")
	// Files inside skipped directories must not be tracked.
	for _, skip := range []string{"node_modules", "vendor", ".venv", "target", "dist", "bin"} {
		writeFile(t, filepath.Join(dir, skip, "ignored.txt"), "before")
	}

	before, err := Capture(ctx, dir, []string{"app.go"})
	if err != nil {
		t.Fatalf("Capture before: %v", err)
	}
	if before.IsGit {
		t.Fatalf("expected non-git workspace to have IsGit=false")
	}
	if before.Files["app.go"].Content != "package app\nconst v = 1\n" {
		t.Fatalf("unexpected explicit file content: %q", before.Files["app.go"].Content)
	}
	for k := range before.Files {
		for _, skip := range []string{"node_modules/", "vendor/", ".venv/", "target/", "dist/", "bin/"} {
			if strings.HasPrefix(k, skip) {
				t.Fatalf("skipped dir file unexpectedly captured: %q", k)
			}
		}
	}

	// Same-size modification (verifies SHA-256 detection, not just size),
	// new file addition, deletion, and skipped dir modification.
	writeFile(t, filepath.Join(dir, "app.go"), "package app\nconst v = 2\n")
	writeFile(t, filepath.Join(dir, "new.go"), "package app\n")
	if err := os.Remove(filepath.Join(dir, "keep.go")); err != nil {
		t.Fatalf("remove keep.go: %v", err)
	}
	writeFile(t, filepath.Join(dir, "node_modules", "ignored.txt"), "after-modified")

	after, err := Capture(ctx, dir, nil)
	if err != nil {
		t.Fatalf("Capture after: %v", err)
	}
	changed, err := DiffChangedFiles(ctx, before, after)
	if err != nil {
		t.Fatalf("DiffChangedFiles non-git: %v", err)
	}

	want := []string{"app.go", "keep.go", "new.go"}
	if !reflect.DeepEqual(changed, want) {
		t.Fatalf("non-git changed = %v, want %v", changed, want)
	}
}

func TestUnbornGitRepoFallsBackToWalk(t *testing.T) {
	gitBin := requireGit(t)
	dir := t.TempDir()
	ctx := t.Context()
	trusted := CaptureOptions{Trusted: true}

	runTestGit(t, gitBin, dir, "init", "-q")
	writeFile(t, filepath.Join(dir, "first.go"), "package first\n")

	before, err := CaptureWithOptions(ctx, dir, nil, trusted)
	if err != nil {
		t.Fatalf("Capture unborn before: %v", err)
	}
	if before.IsGit {
		t.Fatalf("expected unborn repo without HEAD to fall back (IsGit=false)")
	}

	writeFile(t, filepath.Join(dir, "first.go"), "package first\n// edited\n")
	after, err := CaptureWithOptions(ctx, dir, nil, trusted)
	if err != nil {
		t.Fatalf("Capture unborn after: %v", err)
	}
	changed, err := DiffChangedFiles(ctx, before, after)
	if err != nil {
		t.Fatalf("DiffChangedFiles unborn: %v", err)
	}
	if !reflect.DeepEqual(changed, []string{"first.go"}) {
		t.Fatalf("unborn changed = %v, want [first.go]", changed)
	}
}

func TestReadFileMapBoundedAndFlexible(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "a.go"), "package a\n")
	writeFile(t, filepath.Join(dir, "sub", "b.go"), "package sub\n")

	// Oversized file (> DefaultMaxFileBytes) must be skipped cleanly.
	bigPath := filepath.Join(dir, "huge.bin")
	bigData := make([]byte, DefaultMaxFileBytes+1024)
	if err := os.WriteFile(bigPath, bigData, 0o600); err != nil {
		t.Fatalf("write huge.bin: %v", err)
	}

	absB := filepath.Join(dir, "sub", "b.go")
	got := ReadFileMap(dir, []string{
		"./a.go",
		absB,
		"missing.go",
		"sub", // directory, skipped
		"huge.bin",
	})

	if got["a.go"] != "package a\n" {
		t.Fatalf("got[a.go] = %q, want %q", got["a.go"], "package a\n")
	}
	absKey := normalizeKeyPath(absB)
	if got[absKey] != "package sub\n" {
		t.Fatalf("got[%q] = %q, want %q", absKey, got[absKey], "package sub\n")
	}
	if _, ok := got["missing.go"]; ok {
		t.Fatalf("expected missing.go to be omitted")
	}
	if _, ok := got["sub"]; ok {
		t.Fatalf("expected directory sub to be omitted")
	}
	if _, ok := got["huge.bin"]; ok {
		t.Fatalf("expected oversized huge.bin to be omitted")
	}
}

func TestUntrustedCaptureNeverRunsGit(t *testing.T) {
	_, dir := initTestRepo(t)
	ctx := t.Context()

	// Default Capture is fail-closed (Trusted: false) and must not invoke git even inside a valid repo.
	before, err := Capture(ctx, dir, []string{"main.go"})
	if err != nil {
		t.Fatalf("untrusted Capture failed: %v", err)
	}
	if before.IsGit {
		t.Fatalf("expected IsGit=false for untrusted Capture in a git repo")
	}
	if before.Files["main.go"].Content == "" {
		t.Fatalf("expected explicit workspace file content to be captured")
	}

	writeFile(t, filepath.Join(dir, "main.go"), "package main\n\nfunc main() { println(42) }\n")
	after, err := CaptureWithOptions(ctx, dir, nil, CaptureOptions{Trusted: false})
	if err != nil {
		t.Fatalf("untrusted CaptureWithOptions failed: %v", err)
	}
	if after.IsGit {
		t.Fatalf("expected IsGit=false when Trusted=false")
	}
	changed, err := DiffChangedFiles(ctx, before, after)
	if err != nil {
		t.Fatalf("DiffChangedFiles untrusted: %v", err)
	}
	if !reflect.DeepEqual(changed, []string{"main.go"}) {
		t.Fatalf("untrusted changed = %v, want [main.go]", changed)
	}
}

func TestWorkspaceRootContainmentRejectsTraversalAndExternalPaths(t *testing.T) {
	parent := t.TempDir()
	ws := filepath.Join(parent, "ws")
	outsideDir := filepath.Join(parent, "outside")
	writeFile(t, filepath.Join(ws, "inside.go"), "package ws\n")
	secretPath := filepath.Join(outsideDir, "secret.txt")
	writeFile(t, secretPath, "top-secret-outside-workspace\n")

	traversalRel := filepath.Join("..", "outside", "secret.txt")
	traversalDeep := "../../etc/passwd"

	// ReadFileMap must confine reads strictly to workspace via os.Root.
	got := ReadFileMap(ws, []string{
		"inside.go",
		traversalRel,
		traversalDeep,
		secretPath,
	})
	if len(got) != 1 || got["inside.go"] != "package ws\n" {
		t.Fatalf("ReadFileMap escaped workspace containment: got=%+v", got)
	}

	// Capture must also reject traversal and external absolute paths in explicit files list.
	snap, err := Capture(t.Context(), ws, []string{
		"inside.go",
		traversalRel,
		traversalDeep,
		secretPath,
	})
	if err != nil {
		t.Fatalf("Capture failed: %v", err)
	}
	if len(snap.Files) != 1 {
		t.Fatalf("expected only inside.go in snap.Files, got %+v", snap.Files)
	}
	if _, ok := snap.Files["inside.go"]; !ok {
		t.Fatalf("expected inside.go in snap.Files, got %+v", snap.Files)
	}
}

func TestCaptureCancelledContextReturnsErr(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "a.go"), "package a\n")

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if _, err := Capture(ctx, dir, []string{"a.go"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Capture(canceled) err = %v, want context.Canceled", err)
	}
	if err := captureExplicitFiles(ctx, dir, []string{"a.go"}, map[string]FileState{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("captureExplicitFiles(canceled) err = %v, want context.Canceled", err)
	}
}

func BenchmarkCapture(b *testing.B) {
	dir := b.TempDir()
	for i := range 50 {
		p := filepath.Join(dir, fmt.Sprintf("pkg%02d", i%5), fmt.Sprintf("file_%03d.go", i))
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			b.Fatal(err)
		}
		content := fmt.Sprintf("package pkg\n\n// file %d\nfunc Fn%d() int { return %d }\n", i, i, i)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			b.Fatal(err)
		}
	}

	ctx := b.Context()
	for b.Loop() {
		if _, err := Capture(ctx, dir, nil); err != nil {
			b.Fatalf("Capture: %v", err)
		}
	}
}

func countFilesUnder(t *testing.T, root string) int {
	t.Helper()
	n := 0
	err := filepath.WalkDir(root, func(_ string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			n++
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	return n
}

func TestGitSnapshotWritesNoObjectsIntoTheRepository(t *testing.T) {
	gitBin, dir := initTestRepo(t)
	ctx := t.Context()
	objects := filepath.Join(dir, ".git", "objects")
	before := countFilesUnder(t, objects)

	for i := range 3 {
		writeFile(t, filepath.Join(dir, "main.go"), fmt.Sprintf("package main\n\nfunc main() { println(%d) }\n", i))
		writeFile(t, filepath.Join(dir, "fresh.go"), fmt.Sprintf("package main\n// untracked %d\n", i))
		snap, err := CaptureWithOptions(ctx, dir, []string{"main.go"}, CaptureOptions{Trusted: true})
		if err != nil {
			t.Fatalf("Capture %d: %v", i, err)
		}
		if !snap.IsGit {
			t.Fatalf("Capture %d: expected a git-mode snapshot", i)
		}
	}

	if after := countFilesUnder(t, objects); after != before {
		t.Fatalf(".git/objects holds %d files after three captures, want the original %d (a capture must not write objects into the repository)", after, before)
	}
	if out := runTestGit(t, gitBin, dir, "fsck", "--lost-found", "--no-reflogs"); strings.Contains(out, "dangling") {
		t.Fatalf("git fsck reports unreachable objects created by the captures:\n%s", out)
	}
}

func TestGitSnapshotDiffSeesEditsMadeAfterTheCaptureObjectsWereDeleted(t *testing.T) {
	_, dir := initTestRepo(t)
	ctx := t.Context()
	trusted := CaptureOptions{Trusted: true}

	writeFile(t, filepath.Join(dir, "main.go"), "package main\n\nfunc main() { println(1) }\n")
	before, err := CaptureWithOptions(ctx, dir, nil, trusted)
	if err != nil {
		t.Fatalf("Capture before: %v", err)
	}
	writeFile(t, filepath.Join(dir, "main.go"), "package main\n\nfunc main() { println(2) }\n")
	writeFile(t, filepath.Join(dir, "pkg", "extra.go"), "package pkg\n")
	if err := os.Remove(filepath.Join(dir, "pkg", "util.go")); err != nil {
		t.Fatalf("remove util.go: %v", err)
	}
	after, err := CaptureWithOptions(ctx, dir, nil, trusted)
	if err != nil {
		t.Fatalf("Capture after: %v", err)
	}
	changed, err := DiffChangedFiles(ctx, before, after)
	if err != nil {
		t.Fatalf("DiffChangedFiles: %v", err)
	}
	want := []string{"main.go", "pkg/extra.go", "pkg/util.go"}
	if !reflect.DeepEqual(changed, want) {
		t.Fatalf("changed = %v, want %v", changed, want)
	}
}

func TestDiffChangedFilesReportsMixedModesWithASentinel(t *testing.T) {
	_, dir := initTestRepo(t)
	ctx := t.Context()

	walked, err := CaptureWithOptions(ctx, dir, nil, CaptureOptions{Trusted: false})
	if err != nil {
		t.Fatalf("walk capture: %v", err)
	}
	viaGit, err := CaptureWithOptions(ctx, dir, nil, CaptureOptions{Trusted: true})
	if err != nil {
		t.Fatalf("git capture: %v", err)
	}
	if _, err := DiffChangedFiles(ctx, walked, viaGit); !errors.Is(err, ErrMixedModes) {
		t.Fatalf("DiffChangedFiles(walk, git) error = %v, want ErrMixedModes", err)
	}
	if _, err := DiffChangedFiles(ctx, viaGit, walked); !errors.Is(err, ErrMixedModes) {
		t.Fatalf("DiffChangedFiles(git, walk) error = %v, want ErrMixedModes", err)
	}
}
