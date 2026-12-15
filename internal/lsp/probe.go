package lsp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	probeTimeout     = 3 * time.Second
	probeMaxOutput   = 4096
	probeOKCacheTTL  = time.Minute
	probeBadCacheTTL = 5 * time.Second
)

var versionPattern = regexp.MustCompile(`(\d+)\.(\d+)(?:\.(\d+))?`)

type probeKey struct {
	path    string
	size    int64
	modTime time.Time
}

type probeEntry struct {
	output  string
	err     error
	expires time.Time
}

var (
	probeMu    sync.Mutex
	probeCache = map[probeKey]probeEntry{}
)

// runVersionProbe executes `binary --version` and returns its combined, size-bounded output. Results are cached
// briefly per executable identity so repeated status checks do not spawn the binary each time; a failure is
// cached for a much shorter time so installing a missing component is noticed promptly.
func runVersionProbe(ctx context.Context, binary string) (string, error) {
	info, err := os.Stat(binary)
	if err != nil {
		return "", err
	}
	key := probeKey{path: binary, size: info.Size(), modTime: info.ModTime()}
	now := time.Now()

	probeMu.Lock()
	if e, ok := probeCache[key]; ok && now.Before(e.expires) {
		probeMu.Unlock()
		return e.output, e.err
	}
	probeMu.Unlock()

	output, runErr := execVersionProbe(ctx, binary)
	if ctx.Err() != nil {
		// An abandoned request says nothing about the executable, so it must not poison the cache.
		return output, runErr
	}
	ttl := probeOKCacheTTL
	if runErr != nil {
		ttl = probeBadCacheTTL
	}
	probeMu.Lock()
	probeCache[key] = probeEntry{output: output, err: runErr, expires: time.Now().Add(ttl)}
	probeMu.Unlock()
	return output, runErr
}

type cappedBuffer struct {
	buf bytes.Buffer
	max int
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if room := b.max - b.buf.Len(); room > 0 {
		b.buf.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

func execVersionProbe(parent context.Context, binary string) (string, error) {
	ctx, cancel := context.WithTimeout(parent, probeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "--version")
	// A neutral working directory keeps toolchain shims from reading project overrides while probing.
	cmd.Dir = os.TempDir()
	cmd.Env = CleanChildEnv(os.Environ())
	cmd.WaitDelay = time.Second
	out := &cappedBuffer{max: probeMaxOutput}
	cmd.Stdout = out
	cmd.Stderr = out
	configureChildProcess(cmd)
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return out.buf.String(), fmt.Errorf("timed out after %s", probeTimeout)
		}
		return out.buf.String(), err
	}
	return out.buf.String(), nil
}

// parseMajorVersion extracts the major component of the first version number in output.
func parseMajorVersion(output string) (int, bool) {
	m := versionPattern.FindStringSubmatch(output)
	if m == nil {
		return 0, false
	}
	major, err := strconv.Atoi(m[1])
	return major, err == nil
}

// localTypeScriptMajor reads the major version of the typescript package that owns a project-local
// node_modules/.bin entry without executing anything. It reports false when the package is not found.
func localTypeScriptMajor(binPath string) (int, bool) {
	resolved := binPath
	if r, err := filepath.EvalSymlinks(binPath); err == nil {
		resolved = r
	}
	for _, start := range []string{binPath, resolved} {
		dir := filepath.Dir(start)
		for range 6 {
			pkgPath := filepath.Join(dir, "node_modules", "typescript", "package.json")
			if filepath.Base(dir) == "node_modules" {
				pkgPath = filepath.Join(dir, "typescript", "package.json")
			}
			if major, ok := readPackageMajor(pkgPath); ok {
				return major, true
			}
			parent := filepath.Dir(dir)
			if parent == dir {
				break
			}
			dir = parent
		}
	}
	return 0, false
}

func readPackageMajor(pkgPath string) (int, bool) {
	data, err := os.ReadFile(pkgPath) //nolint:gosec // G304: path is derived from a project-local binary location and only parsed, never executed.
	if err != nil {
		return 0, false
	}
	var pkg struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	}
	if err := json.Unmarshal(data, &pkg); err != nil || pkg.Name != "typescript" {
		return 0, false
	}
	return parseMajorVersion(pkg.Version)
}

// verifyCandidate reports whether the executable at path satisfies the extra requirements of cand: a minimum
// major version and/or being runnable at all (a toolchain shim whose component is not installed exists on PATH
// and has the executable bit but fails as soon as it runs). reason explains a rejection for diagnostics.
func verifyCandidate(ctx context.Context, cand CommandCandidate, path string) (ok bool, reason string) {
	if cand.MinMajorVersion == 0 && !cand.VerifyRunnable {
		return true, ""
	}
	output, err := runVersionProbe(ctx, path)
	if err != nil {
		return false, probeFailureReason(cand, path, output, err)
	}
	if cand.MinMajorVersion > 0 {
		major, parsed := parseMajorVersion(output)
		if !parsed || major < cand.MinMajorVersion {
			return false, fmt.Sprintf("%s at %s reports %q, but language server mode needs version %d or newer", candidateLabel(cand), path, firstLine(output), cand.MinMajorVersion)
		}
	}
	return true, ""
}

func probeFailureReason(cand CommandCandidate, path, output string, err error) string {
	detail := firstLine(output)
	if detail == "" {
		if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
			detail = fmt.Sprintf("exited with status %d", exitErr.ExitCode())
		} else {
			detail = err.Error()
		}
	}
	reason := fmt.Sprintf("%s at %s is not usable: %s", candidateLabel(cand), path, detail)
	if cand.UnavailableHint != "" {
		reason += " (" + cand.UnavailableHint + ")"
	}
	return reason
}

func candidateLabel(cand CommandCandidate) string {
	if cand.Name != "" {
		return cand.Name
	}
	return cand.Binary
}

func firstLine(s string) string {
	for line := range strings.SplitSeq(s, "\n") {
		if t := strings.TrimSpace(line); t != "" {
			const maxLine = 200
			if len(t) > maxLine {
				t = t[:maxLine] + "..."
			}
			return strings.Map(func(r rune) rune {
				if r < ' ' || r == 0x7f {
					return ' '
				}
				return r
			}, t)
		}
	}
	return ""
}
