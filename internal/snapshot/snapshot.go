// Package snapshot captures fast, read-only working-tree snapshots to detect
// edited files across tool calls, shell commands, formatters, and codegen.
//
// By default (untrusted workspaces), snapshots never execute git and instead
// use a bounded stat and SHA-256 directory walk confined via os.Root. When a
// workspace is explicitly marked Trusted via CaptureWithOptions and resides in
// a Git repository with at least one commit, snapshots use a temporary private
// index file (GIT_INDEX_FILE in os.TempDir) with scrubbed environment variables
// and defensive git -c flags so the user's real .git/index, working tree, and
// stash are never modified.
package snapshot

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/webtile-oss/focus/internal/envutil"
)

const (
	// DefaultMaxFileBytes is the per-file size limit (2 MiB) used by
	// ReadFileMap and bounded FileState.Content capture.
	DefaultMaxFileBytes int64 = 2 * 1024 * 1024

	maxWalkFiles     = 50_000
	maxHashFileBytes = 10 * 1024 * 1024
	oversizedSample  = 64 * 1024
)

var defaultSkipDirs = map[string]struct{}{
	".git":         {},
	"node_modules": {},
	"vendor":       {},
	".venv":        {},
	"target":       {},
	"dist":         {},
	"bin":          {},
}

// FileState holds metadata, digest, and optional bounded text content for a
// single file in a workspace snapshot.
type FileState struct {
	ModTime time.Time
	Size    int64
	SHA256  string
	Content string
}

// Snapshot records the state of a workspace at CapturedAt.
type Snapshot struct {
	Workspace  string
	CapturedAt time.Time
	IsGit      bool
	TreeHash   string
	Files      map[string]FileState

	repoRoot  string
	relPrefix string
}

// CaptureOptions configures workspace snapshot behavior.
type CaptureOptions struct {
	// Trusted authorizes invoking git subprocesses inside workspace.
	// Untrusted workspaces never invoke git and always fall back to the
	// bounded filesystem walk.
	Trusted bool
}

// Capture snapshots workspace using fail-closed defaults (Trusted: false)
// without invoking git or mutating the working tree. When files is non-empty,
// bounded metadata and content for workspace-contained paths are populated in
// Snapshot.Files.
func Capture(ctx context.Context, workspace string, files []string) (*Snapshot, error) {
	return CaptureWithOptions(ctx, workspace, files, CaptureOptions{Trusted: false})
}

// CaptureWithOptions snapshots workspace according to opts without mutating
// the working tree, .git/index, or stash. When files is non-empty, bounded
// metadata and content for workspace-contained paths are populated in
// Snapshot.Files.
func CaptureWithOptions(ctx context.Context, workspace string, files []string, opts CaptureOptions) (*Snapshot, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(workspace) == "" {
		return nil, errors.New("snapshot: workspace path is required")
	}

	absWorkspace, err := filepath.Abs(workspace)
	if err != nil {
		return nil, fmt.Errorf("snapshot: resolve workspace: %w", err)
	}
	info, err := os.Stat(absWorkspace)
	if err != nil {
		return nil, fmt.Errorf("snapshot: stat workspace: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("snapshot: workspace %q is not a directory", absWorkspace)
	}

	snap := &Snapshot{
		Workspace:  absWorkspace,
		CapturedAt: time.Now().UTC(),
		Files:      make(map[string]FileState),
	}

	if opts.Trusted {
		treeHash, repoRoot, relPrefix, usedGit, err := captureGitTree(ctx, absWorkspace)
		if err != nil {
			return nil, err
		}
		if usedGit {
			snap.IsGit = true
			snap.TreeHash = treeHash
			snap.repoRoot = repoRoot
			snap.relPrefix = relPrefix
			if err := captureExplicitFiles(ctx, absWorkspace, files, snap.Files); err != nil {
				return nil, err
			}
			return snap, nil
		}
	}

	if err := walkWorkspaceFiles(ctx, absWorkspace, snap.Files); err != nil {
		return nil, err
	}
	if err := captureExplicitFiles(ctx, absWorkspace, files, snap.Files); err != nil {
		return nil, err
	}
	return snap, nil
}

// DiffChangedFiles returns sorted workspace-relative paths (using forward
// slashes) of files added, modified, or deleted between before and after.
func DiffChangedFiles(ctx context.Context, before, after *Snapshot) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if before == nil || after == nil {
		return nil, errors.New("snapshot: before and after snapshots are required")
	}

	if before.IsGit && after.IsGit {
		return diffGitSnapshots(ctx, before, after)
	}
	if before.IsGit != after.IsGit {
		return nil, fmt.Errorf("snapshot: cannot diff mixed snapshot modes (before isGit=%t, after isGit=%t)", before.IsGit, after.IsGit)
	}
	return diffWalkSnapshots(before, after), nil
}

// ReadFileMap reads the current UTF-8/text contents of relOrAbsFiles up to
// DefaultMaxFileBytes per file, returning a map keyed by normalized path.
// Missing files, directories, and files larger than DefaultMaxFileBytes are
// skipped cleanly.
func ReadFileMap(workspace string, relOrAbsFiles []string) map[string]string {
	out := make(map[string]string, len(relOrAbsFiles))
	if len(relOrAbsFiles) == 0 {
		return out
	}

	var absWorkspace string
	var root *os.Root
	if strings.TrimSpace(workspace) != "" {
		abs, err := filepath.Abs(workspace)
		if err != nil {
			return out
		}
		absWorkspace = abs
		r, err := os.OpenRoot(absWorkspace)
		if err != nil {
			return out
		}
		root = r
		defer func() {
			_ = root.Close()
		}()
	}

	for _, raw := range relOrAbsFiles {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		key := normalizeKeyPath(trimmed)
		if key == "" {
			continue
		}
		content, ok := readBoundedFile(absWorkspace, root, trimmed, DefaultMaxFileBytes)
		if ok {
			out[key] = content
		}
	}
	return out
}

func captureGitTree(ctx context.Context, absWorkspace string) (treeHash, repoRoot, relPrefix string, ok bool, err error) {
	gitBin, lookErr := exec.LookPath("git")
	if lookErr != nil {
		return "", "", "", false, nil
	}

	topOut, runErr := runGit(ctx, gitBin, absWorkspace, nil, "rev-parse", "--show-toplevel")
	if runErr != nil {
		if ctx.Err() != nil {
			return "", "", "", false, ctx.Err()
		}
		return "", "", "", false, nil
	}
	repoRoot = strings.TrimSpace(string(topOut))
	if repoRoot == "" {
		return "", "", "", false, nil
	}

	// Ensure HEAD exists (unborn repositories fall back to stat + SHA-256 walk).
	if _, headErr := runGit(ctx, gitBin, absWorkspace, nil, "rev-parse", "--verify", "--quiet", "HEAD"); headErr != nil {
		if ctx.Err() != nil {
			return "", "", "", false, ctx.Err()
		}
		return "", "", "", false, nil
	}

	relPrefix = computeRelPrefix(repoRoot, absWorkspace)

	tmpDir, mkErr := os.MkdirTemp("", "webtile-focus-idx-*")
	if mkErr != nil {
		return "", "", "", false, fmt.Errorf("snapshot: create temp index dir: %w", mkErr)
	}
	tmpIndex := filepath.Join(tmpDir, "index")
	defer func() {
		_ = os.Remove(tmpIndex)
		_ = os.Remove(tmpIndex + ".lock")
		_ = os.Remove(tmpDir)
	}()

	extraEnv := []string{"GIT_INDEX_FILE=" + tmpIndex}

	if _, err := runGit(ctx, gitBin, absWorkspace, extraEnv, "read-tree", "HEAD"); err != nil {
		if ctx.Err() != nil {
			return "", "", "", false, ctx.Err()
		}
		return "", "", "", false, nil
	}
	if _, err := runGit(ctx, gitBin, absWorkspace, extraEnv, "add", "-A", "--", "."); err != nil {
		if ctx.Err() != nil {
			return "", "", "", false, ctx.Err()
		}
		return "", "", "", false, nil
	}
	treeOut, err := runGit(ctx, gitBin, absWorkspace, extraEnv, "write-tree")
	if err != nil {
		if ctx.Err() != nil {
			return "", "", "", false, ctx.Err()
		}
		// For example, a read-only .git/objects directory falls back to walk.
		return "", "", "", false, nil
	}

	treeHash = strings.TrimSpace(string(treeOut))
	if !isValidGitHash(treeHash) {
		return "", "", "", false, nil
	}
	return treeHash, repoRoot, relPrefix, true, nil
}

func diffGitSnapshots(ctx context.Context, before, after *Snapshot) ([]string, error) {
	if !isValidGitHash(before.TreeHash) || !isValidGitHash(after.TreeHash) {
		return nil, fmt.Errorf("snapshot: invalid git tree hash (%q, %q)", before.TreeHash, after.TreeHash)
	}
	if before.TreeHash == after.TreeHash {
		return []string{}, nil
	}

	gitBin, err := exec.LookPath("git")
	if err != nil {
		return nil, fmt.Errorf("snapshot: git binary unavailable: %w", err)
	}

	dir := after.repoRoot
	if dir == "" {
		dir = before.repoRoot
	}
	if dir == "" {
		dir = after.Workspace
	}
	if dir == "" {
		dir = before.Workspace
	}

	args := []string{"diff-tree", "-r", "--name-only", "--no-commit-id", "-z", before.TreeHash, after.TreeHash}
	prefix := after.relPrefix
	if prefix == "" {
		prefix = before.relPrefix
	}
	if prefix != "" && prefix != "." {
		args = append(args, "--", prefix)
	}

	out, err := runGit(ctx, gitBin, dir, nil, args...)
	if err != nil {
		return nil, fmt.Errorf("snapshot: git diff-tree failed: %w", err)
	}

	entries := bytes.Split(out, []byte{0})
	changed := make([]string, 0, len(entries))
	seen := make(map[string]struct{}, len(entries))
	stripPrefix := ""
	if prefix != "" && prefix != "." {
		stripPrefix = prefix + "/"
	}

	for _, raw := range entries {
		if len(raw) == 0 {
			continue
		}
		p := filepath.ToSlash(string(raw))
		if stripPrefix != "" {
			if !strings.HasPrefix(p, stripPrefix) {
				continue
			}
			p = strings.TrimPrefix(p, stripPrefix)
		}
		p = path.Clean(p)
		if p == "" || p == "." {
			continue
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		changed = append(changed, p)
	}
	slices.Sort(changed)
	return changed, nil
}

func diffWalkSnapshots(before, after *Snapshot) []string {
	changed := make([]string, 0)
	for p, bState := range before.Files {
		aState, ok := after.Files[p]
		if !ok || fileStateChanged(bState, aState) {
			changed = append(changed, p)
		}
	}
	for p := range after.Files {
		if _, ok := before.Files[p]; !ok {
			changed = append(changed, p)
		}
	}
	slices.Sort(changed)
	return changed
}

func fileStateChanged(b, a FileState) bool {
	if b.Size != a.Size {
		return true
	}
	if b.SHA256 != "" || a.SHA256 != "" {
		return b.SHA256 != a.SHA256
	}
	return !b.ModTime.Equal(a.ModTime)
}

func walkWorkspaceFiles(ctx context.Context, absWorkspace string, out map[string]FileState) error {
	root, err := os.OpenRoot(absWorkspace)
	if err != nil {
		return fmt.Errorf("snapshot: open workspace root: %w", err)
	}
	defer func() {
		_ = root.Close()
	}()

	h := sha256.New()
	copyBuf := make([]byte, 32*1024)

	count := 0
	walkErr := filepath.WalkDir(absWorkspace, func(fullPath string, d fs.DirEntry, err error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if err != nil {
			// Skip unreadable entries rather than aborting the whole snapshot.
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		if fullPath == absWorkspace {
			return nil
		}
		if d.IsDir() {
			if _, skip := defaultSkipDirs[d.Name()]; skip {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}

		count++
		if count > maxWalkFiles {
			return fs.SkipAll
		}

		rel, relErr := filepath.Rel(absWorkspace, fullPath)
		if relErr != nil {
			return nil //nolint:nilerr // best-effort walk skips entries that cannot be relativized
		}
		relSlash := filepath.ToSlash(rel)

		state, ok := statAndHashInRoot(root, rel, false, h, copyBuf)
		if ok {
			out[relSlash] = state
		}
		return nil
	})
	if walkErr != nil && !errors.Is(walkErr, fs.SkipAll) {
		return walkErr
	}
	return nil
}

func captureExplicitFiles(ctx context.Context, absWorkspace string, files []string, out map[string]FileState) error {
	if len(files) == 0 {
		return ctx.Err()
	}
	root, err := os.OpenRoot(absWorkspace)
	if err != nil {
		return fmt.Errorf("snapshot: open workspace root: %w", err)
	}
	defer func() {
		_ = root.Close()
	}()

	h := sha256.New()
	copyBuf := make([]byte, 32*1024)

	for _, raw := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}

		rel, inWorkspace := resolveWorkspaceRel(absWorkspace, trimmed)
		if !inWorkspace {
			continue
		}
		state, ok := statAndHashInRoot(root, rel, true, h, copyBuf)
		if ok {
			out[filepath.ToSlash(rel)] = state
		}
	}
	return nil
}

func statAndHashInRoot(root *os.Root, rel string, readContent bool, h hash.Hash, copyBuf []byte) (FileState, bool) {
	linfo, err := root.Lstat(rel)
	if err != nil || !linfo.Mode().IsRegular() {
		return FileState{}, false
	}
	f, err := root.Open(rel)
	if err != nil {
		return FileState{}, false
	}
	defer func() {
		_ = f.Close()
	}()
	return readFileState(f, readContent, h, copyBuf)
}

func readFileState(f *os.File, readContent bool, h hash.Hash, copyBuf []byte) (FileState, bool) {
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return FileState{}, false
	}

	state := FileState{
		ModTime: info.ModTime().UTC(),
		Size:    info.Size(),
	}

	if h == nil {
		h = sha256.New()
	} else {
		h.Reset()
	}
	var sum [sha256.Size]byte

	if info.Size() <= maxHashFileBytes {
		if readContent && info.Size() <= DefaultMaxFileBytes {
			data, readErr := readBoundedBytes(f, info.Size(), DefaultMaxFileBytes)
			if readErr != nil {
				return FileState{}, false
			}
			_, _ = h.Write(data)
			state.SHA256 = hex.EncodeToString(h.Sum(sum[:0]))
			if int64(len(data)) <= DefaultMaxFileBytes {
				state.Content = string(data)
			}
			return state, true
		}
		if _, copyErr := io.CopyBuffer(h, io.LimitReader(f, maxHashFileBytes), copyBuf); copyErr != nil {
			return FileState{}, false
		}
		state.SHA256 = hex.EncodeToString(h.Sum(sum[:0]))
		return state, true
	}

	// Oversized file: hash head + tail sample + size to avoid unbounded I/O.
	if _, copyErr := io.CopyBuffer(h, io.LimitReader(f, oversizedSample), copyBuf); copyErr != nil {
		return FileState{}, false
	}
	if _, seekErr := f.Seek(-oversizedSample, io.SeekEnd); seekErr != nil {
		return FileState{}, false
	}
	if _, copyErr := io.CopyBuffer(h, io.LimitReader(f, oversizedSample), copyBuf); copyErr != nil {
		return FileState{}, false
	}
	var sizeBuf [24]byte
	_, _ = h.Write(strconv.AppendInt(sizeBuf[:0], info.Size(), 10))
	state.SHA256 = "sampled:" + hex.EncodeToString(h.Sum(sum[:0]))
	return state, true
}

func readBoundedFile(absWorkspace string, root *os.Root, rawPath string, maxBytes int64) (string, bool) {
	if absWorkspace != "" {
		if root == nil {
			return "", false
		}
		rel, inWorkspace := resolveWorkspaceRel(absWorkspace, rawPath)
		if !inWorkspace {
			return "", false
		}
		info, err := root.Lstat(rel)
		if err != nil || !info.Mode().IsRegular() || info.Size() > maxBytes {
			return "", false
		}
		f, err := root.Open(rel)
		if err != nil {
			return "", false
		}
		defer func() {
			_ = f.Close()
		}()
		return readBoundedFromFile(f, maxBytes)
	}

	target := filepath.Clean(rawPath)
	info, err := os.Lstat(target)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxBytes {
		return "", false
	}
	f, err := os.Open(target)
	if err != nil {
		return "", false
	}
	defer func() {
		_ = f.Close()
	}()
	return readBoundedFromFile(f, maxBytes)
}

func readBoundedFromFile(f *os.File, maxBytes int64) (string, bool) {
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxBytes {
		return "", false
	}
	data, err := readBoundedBytes(f, info.Size(), maxBytes)
	if err != nil || int64(len(data)) > maxBytes {
		return "", false
	}
	return string(data), true
}

func readBoundedBytes(r io.Reader, sizeHint, maxBytes int64) ([]byte, error) {
	limit := maxBytes + 1
	initCap := min(max(sizeHint+1, 64), limit)
	data := make([]byte, 0, int(initCap))
	lr := io.LimitReader(r, limit)
	for {
		if len(data) == cap(data) {
			if int64(len(data)) >= limit {
				break
			}
			nextCap := min(int64(cap(data))*2, limit)
			grown := make([]byte, len(data), int(nextCap))
			copy(grown, data)
			data = grown
		}
		n, err := lr.Read(data[len(data):cap(data)])
		data = data[:len(data)+n]
		if err != nil {
			if errors.Is(err, io.EOF) {
				return data, nil
			}
			return nil, err
		}
	}
	return data, nil
}

func resolveWorkspaceRel(absWorkspace, rawPath string) (string, bool) {
	if absWorkspace == "" {
		return "", false
	}
	var candidate string
	if filepath.IsAbs(rawPath) {
		candidate = filepath.Clean(rawPath)
	} else {
		candidate = filepath.Join(absWorkspace, rawPath)
	}
	rel, err := filepath.Rel(absWorkspace, candidate)
	if err != nil || rel == "" || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return rel, true
}

func computeRelPrefix(repoRoot, absWorkspace string) string {
	cleanRoot := filepath.Clean(repoRoot)
	cleanWS := filepath.Clean(absWorkspace)
	if evalRoot, err := filepath.EvalSymlinks(cleanRoot); err == nil {
		cleanRoot = evalRoot
	}
	if evalWS, err := filepath.EvalSymlinks(cleanWS); err == nil {
		cleanWS = evalWS
	}
	rel, err := filepath.Rel(cleanRoot, cleanWS)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return "."
	}
	return filepath.ToSlash(rel)
}

func normalizeKeyPath(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	clean := path.Clean(p)
	if clean == "." {
		return ""
	}
	return clean
}

func runGit(ctx context.Context, gitBin, dir string, extraEnv []string, args ...string) ([]byte, error) {
	safeArgs := envutil.SafeGitArgs(args...)
	//nolint:gosec // G204: gitBin is resolved via exec.LookPath("git") and args are prefixed with defensive -c flags.
	cmd := exec.CommandContext(ctx, gitBin, safeArgs...)
	cmd.Dir = dir
	envExtra := make([]string, 0, len(extraEnv)+2)
	envExtra = append(envExtra, "GIT_OPTIONAL_LOCKS=0", "LC_ALL=C")
	envExtra = append(envExtra, extraEnv...)
	cmd.Env = envutil.SanitizeGitEnv(os.Environ(), envExtra...)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return nil, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, msg)
		}
		return nil, fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return stdout.Bytes(), nil
}

func isValidGitHash(h string) bool {
	if len(h) != 40 && len(h) != 64 {
		return false
	}
	for i := 0; i < len(h); i++ {
		c := h[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}
