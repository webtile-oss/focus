package workspace

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/webtile-oss/focus/internal/diskpath"
	"github.com/webtile-oss/focus/internal/envutil"
)

const (
	gitCheckIgnoreTimeout       = 2 * time.Second
	maxGitignoreBytes     int64 = 1 << 20 // 1 MiB
)

var noiseDirNames = map[string]struct{}{
	".git":         {},
	"node_modules": {},
	"vendor":       {},
	".venv":        {},
	"target":       {},
	"dist":         {},
	"__pycache__":  {},
}

var externalNoiseDirNames = map[string]struct{}{
	".git":         {},
	"node_modules": {},
	".venv":        {},
	"__pycache__":  {},
}

// IsNoisePath reports whether relPath contains any built-in excluded directory segment
// (.git, node_modules, vendor, .venv, target, dist, __pycache__).
func IsNoisePath(relPath string) bool {
	return hasDirSegment(relPath, noiseDirNames)
}

func hasDirSegment(p string, blocked map[string]struct{}) bool {
	if p == "" {
		return false
	}
	norm := p
	if strings.IndexByte(norm, '\\') >= 0 {
		norm = strings.ReplaceAll(norm, "\\", "/")
	}
	for seg := range strings.SplitSeq(norm, "/") {
		if seg == "" {
			continue
		}
		if _, bad := blocked[seg]; bad {
			return true
		}
	}
	return false
}

// FilterIgnoredPaths classifies which paths should be excluded from references and
// workspace symbol results. It always excludes built-in noise directories and, for paths
// inside workspace, honors .gitignore rules.
//
// When trusted is true, it queries `git check-ignore --stdin -z` with a scrubbed
// environment and defensive git config flags, falling back to a pure-Go root .gitignore
// matcher outside git repositories. When trusted is false, git is never executed and
// only the bounded pure-Go root .gitignore matcher is used.
func FilterIgnoredPaths(ctx context.Context, workspace string, paths []string, trusted bool) map[string]bool {
	ignored := make(map[string]bool)
	if len(paths) == 0 {
		return ignored
	}

	canonWS := ""
	if wsTrim := strings.TrimSpace(workspace); wsTrim != "" {
		canonWS = filepath.Clean(wsTrim)
		if eval, err := filepath.EvalSymlinks(canonWS); err == nil {
			canonWS = filepath.Clean(eval)
		}
	}

	type candidate struct {
		orig string
		rel  string
	}
	candidates := make([]candidate, 0, len(paths))
	uniqueRels := make([]string, 0, len(paths))
	seenOrig := make(map[string]struct{}, len(paths))
	seenRel := make(map[string]struct{}, len(paths))

	for _, orig := range paths {
		if orig == "" {
			continue
		}
		if _, dup := seenOrig[orig]; dup {
			continue
		}
		seenOrig[orig] = struct{}{}

		rel, inWS := workspaceRelativeSlash(canonWS, orig)
		if inWS {
			if IsNoisePath(rel) {
				ignored[orig] = true
				continue
			}
			candidates = append(candidates, candidate{orig: orig, rel: rel})
			if _, ok := seenRel[rel]; !ok {
				seenRel[rel] = struct{}{}
				uniqueRels = append(uniqueRels, rel)
			}
			continue
		}
		if hasDirSegment(orig, externalNoiseDirNames) {
			ignored[orig] = true
		}
	}

	if len(uniqueRels) == 0 || canonWS == "" {
		return ignored
	}

	var gitIgnored map[string]bool
	ranGit := false
	if trusted {
		gitIgnored, ranGit = gitCheckIgnore(ctx, canonWS, uniqueRels)
	}
	if !ranGit {
		gitIgnored = matchRootGitignore(canonWS, uniqueRels)
	}
	for _, c := range candidates {
		if gitIgnored[c.rel] {
			ignored[c.orig] = true
		}
	}
	return ignored
}

func workspaceRelativeSlash(canonWS, p string) (string, bool) {
	if canonWS == "" {
		return "", false
	}
	var abs string
	if filepath.IsAbs(p) {
		abs = filepath.Clean(p)
	} else {
		abs = filepath.Clean(filepath.Join(canonWS, p))
	}
	if eval, err := filepath.EvalSymlinks(abs); err == nil {
		abs = filepath.Clean(eval)
	}
	rel, err := filepath.Rel(canonWS, abs)
	if err != nil || isOutsideRel(rel) || rel == "." {
		return "", false
	}
	return filepath.ToSlash(rel), true
}

func gitCheckIgnore(ctx context.Context, workspace string, relPaths []string) (map[string]bool, bool) {
	if len(relPaths) == 0 || workspace == "" {
		return nil, false
	}
	gitBin, err := exec.LookPath("git")
	if err != nil {
		return nil, false
	}

	checkCtx, cancel := context.WithTimeout(ctx, gitCheckIgnoreTimeout)
	defer cancel()

	//nolint:gosec // G204: gitBin comes from exec.LookPath("git") and arguments are fixed defensive constants.
	cmd := exec.CommandContext(checkCtx, gitBin, envutil.SafeGitArgs("check-ignore", "--stdin", "-z")...)
	processDir, dirErr := diskpath.ProcessDir(workspace)
	if dirErr != nil {
		return nil, false
	}
	cmd.Dir = processDir
	cmd.Env = envutil.SanitizeGitEnv(os.Environ(), "GIT_OPTIONAL_LOCKS=0", "LC_ALL=C")

	var stdinBuf bytes.Buffer
	for _, rel := range relPaths {
		stdinBuf.WriteString(rel)
		stdinBuf.WriteByte(0)
	}
	cmd.Stdin = &stdinBuf

	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = nil

	runErr := cmd.Run()
	if runErr != nil {
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) && exitErr.ExitCode() == 1 {
			// Exit code 1 means git ran cleanly and none of the paths are ignored.
			return map[string]bool{}, true
		}
		// Exit code 128 (not a git repo) or timeout/cancellation: fall back.
		return nil, false
	}

	ignored := make(map[string]bool)
	for raw := range bytes.SplitSeq(stdout.Bytes(), []byte{0}) {
		if len(raw) == 0 {
			continue
		}
		s := string(raw)
		if strings.IndexByte(s, '\\') >= 0 {
			s = strings.ReplaceAll(s, "\\", "/")
		}
		norm := path.Clean(s)
		if norm != "" && norm != "." {
			ignored[norm] = true
		}
	}
	return ignored, true
}

type gitignoreRule struct {
	pattern    string
	negated    bool
	dirOnly    bool
	anchored   bool
	slashCount int
}

func matchRootGitignore(workspace string, relPaths []string) map[string]bool {
	if workspace == "" || len(relPaths) == 0 {
		return nil
	}
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return nil
	}
	defer func() {
		_ = root.Close()
	}()

	// Reject symlinks, FIFOs, directories, and oversized files before opening.
	linfo, err := root.Lstat(".gitignore")
	if err != nil || !linfo.Mode().IsRegular() || linfo.Size() > maxGitignoreBytes {
		return nil
	}

	f, err := root.Open(".gitignore")
	if err != nil {
		return nil
	}
	defer func() {
		_ = f.Close()
	}()

	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || !os.SameFile(linfo, info) || info.Size() > maxGitignoreBytes {
		return nil
	}

	data, err := io.ReadAll(io.LimitReader(f, maxGitignoreBytes+1))
	if err != nil || len(data) == 0 || int64(len(data)) > maxGitignoreBytes {
		return nil
	}

	return matchGitignoreContent(string(data), relPaths)
}

func matchGitignoreContent(content string, relPaths []string) map[string]bool {
	rules := parseGitignore(content)
	if len(rules) == 0 {
		return nil
	}

	ignored := make(map[string]bool)
	for _, rel := range relPaths {
		norm := rel
		if strings.IndexByte(norm, '\\') >= 0 {
			norm = strings.ReplaceAll(norm, "\\", "/")
		}
		norm = path.Clean(norm)
		segs := strings.Split(norm, "/")

		matched := false
		for _, r := range rules {
			if ruleMatchesPath(r, norm, segs) {
				matched = !r.negated
			}
		}
		if matched {
			ignored[rel] = true
		}
	}
	return ignored
}

func parseGitignore(content string) []gitignoreRule {
	lines := splitFileLines(content)
	rules := make([]gitignoreRule, 0, len(lines))
	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		var r gitignoreRule
		if rest, ok := strings.CutPrefix(line, "!"); ok {
			r.negated = true
			line = rest
		}
		if rest, ok := strings.CutSuffix(line, "/"); ok {
			r.dirOnly = true
			line = rest
		}
		if rest, ok := strings.CutPrefix(line, "/"); ok {
			r.anchored = true
			line = rest
		}
		leadingDoubleStar := false
		for strings.HasPrefix(line, "**/") {
			leadingDoubleStar = true
			line = strings.TrimPrefix(line, "**/")
		}
		if line == "" {
			continue
		}
		slashCount := strings.Count(line, "/")
		if slashCount > 0 && !leadingDoubleStar {
			r.anchored = true
		}
		// Skip malformed glob patterns (e.g. unclosed "[") once at parse time.
		if _, err := path.Match(line, ""); err != nil {
			continue
		}
		r.pattern = line
		r.slashCount = slashCount
		rules = append(rules, r)
	}
	return rules
}

func ruleMatchesPath(r gitignoreRule, norm string, segs []string) bool {
	if r.dirOnly {
		if len(segs) <= 1 {
			return false
		}
		if r.anchored {
			return matchAnchoredDirPrefixes(r.pattern, norm, segs)
		}
		if r.slashCount > 0 {
			return matchSegmentWindow(r.pattern, r.slashCount, norm, segs[:len(segs)-1])
		}
		for i := range len(segs) - 1 {
			if ok, _ := path.Match(r.pattern, segs[i]); ok {
				return true
			}
		}
		return false
	}

	if r.anchored {
		if ok, _ := path.Match(r.pattern, norm); ok {
			return true
		}
		// Anchored directory pattern without trailing slash also ignores files underneath it.
		return matchAnchoredDirPrefixes(r.pattern, norm, segs)
	}

	if r.slashCount > 0 {
		return matchSegmentWindow(r.pattern, r.slashCount, norm, segs)
	}

	for _, seg := range segs {
		if ok, _ := path.Match(r.pattern, seg); ok {
			return true
		}
	}
	return false
}

// matchAnchoredDirPrefixes tests pattern against every proper directory prefix of norm
// (segs[0], segs[0]/segs[1], ..., segs[0]/.../segs[n-2]) using zero-allocation slices of norm.
func matchAnchoredDirPrefixes(pattern, norm string, segs []string) bool {
	if len(segs) <= 1 {
		return false
	}
	end := 0
	for i := range len(segs) - 1 {
		if i == 0 {
			end = len(segs[0])
		} else {
			end += 1 + len(segs[i])
		}
		if ok, _ := path.Match(pattern, norm[:end]); ok {
			return true
		}
	}
	return false
}

// matchSegmentWindow tests a multi-segment unanchored pattern (having slashCount slashes)
// against every contiguous window of (slashCount+1) segments within segs using zero-allocation
// slices of norm.
func matchSegmentWindow(pattern string, slashCount int, norm string, segs []string) bool {
	window := slashCount + 1
	if len(segs) < window {
		return false
	}
	start := 0
	end := len(segs[0])
	for i := 1; i < window; i++ {
		end += 1 + len(segs[i])
	}
	for i := 0; ; i++ {
		if ok, _ := path.Match(pattern, norm[start:end]); ok {
			return true
		}
		next := i + window
		if next >= len(segs) {
			return false
		}
		start += len(segs[i]) + 1
		end += 1 + len(segs[next])
	}
}
