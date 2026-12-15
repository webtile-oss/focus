package lsp

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/webtile-oss/focus/internal/ferr"
)

func resetProbeCache(t *testing.T) {
	t.Helper()
	probeMu.Lock()
	clear(probeCache)
	probeMu.Unlock()
}

// writeScript creates an executable shell script named name inside dir.
func writeScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell script fixtures need a POSIX shell")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil { //nolint:gosec // test fixture must be executable
		t.Fatal(err)
	}
	return p
}

func pathOnly(dir string) func(string) (string, error) {
	return func(name string) (string, error) {
		p := filepath.Join(dir, name)
		if isExecutableFile(p) {
			return p, nil
		}
		return "", errors.New("not found")
	}
}

func typescriptSpec(t *testing.T) ServerSpec {
	t.Helper()
	spec, ok := SpecForLanguage("typescript")
	if !ok {
		t.Fatal("typescript spec missing")
	}
	return spec
}

func TestResolveBinaryUsesTypeScriptSevenCompilerAsNativeServer(t *testing.T) {
	resetProbeCache(t)
	bin := t.TempDir()
	writeScript(t, bin, "tsc", `echo "Version 7.0.2"`)

	resolved, err := ResolveBinary(t.Context(), typescriptSpec(t), "", false, "", pathOnly(bin))
	if err != nil {
		t.Fatalf("ResolveBinary: %v", err)
	}
	if resolved.Name != "tsc" || resolved.Settle != SettlePull || !slices.Equal(resolved.Args, []string{"--lsp", "--stdio"}) {
		t.Fatalf("resolved = %+v, want tsc --lsp --stdio with pull diagnostics", resolved)
	}
}

func TestResolveBinaryRejectsTypeScriptCompilerOlderThanSeven(t *testing.T) {
	resetProbeCache(t)
	bin := t.TempDir()
	writeScript(t, bin, "tsc", `echo "Version 6.0.3"`)

	_, err := ResolveBinary(t.Context(), typescriptSpec(t), "", false, "", pathOnly(bin))
	if err == nil || !strings.Contains(err.Error(), "Version 6.0.3") {
		t.Fatalf("ResolveBinary error = %v, want a rejection naming the reported version", err)
	}
}

func TestResolveBinaryPrefersTsgoThenTscThenTypeScriptLanguageServer(t *testing.T) {
	resetProbeCache(t)
	bin := t.TempDir()
	writeScript(t, bin, "typescript-language-server", `exit 0`)
	writeScript(t, bin, "tsc", `echo "Version 7.1.0"`)
	spec := typescriptSpec(t)

	resolved, err := ResolveBinary(t.Context(), spec, "", false, "", pathOnly(bin))
	if err != nil || resolved.Name != "tsc" {
		t.Fatalf("resolved = (%+v, %v), want tsc ahead of typescript-language-server", resolved, err)
	}
	writeScript(t, bin, "tsgo", `exit 0`)
	resolved, err = ResolveBinary(t.Context(), spec, "", false, "", pathOnly(bin))
	if err != nil || resolved.Name != "tsgo" {
		t.Fatalf("resolved = (%+v, %v), want tsgo first", resolved, err)
	}
}

func TestResolveBinaryProjectLocalTypeScriptSevenRequiresTrustButVersionSixDoesNot(t *testing.T) {
	resetProbeCache(t)
	spec := typescriptSpec(t)

	makeWorkspace := func(typescriptVersion string) string {
		ws := t.TempDir()
		writeScript(t, filepath.Join(ws, "node_modules", ".bin"), "tsc", `echo "Version `+typescriptVersion+`"`)
		pkgDir := filepath.Join(ws, "node_modules", "typescript")
		if err := os.MkdirAll(pkgDir, 0o700); err != nil {
			t.Fatal(err)
		}
		pkg := `{"name":"typescript","version":"` + typescriptVersion + `"}`
		if err := os.WriteFile(filepath.Join(pkgDir, "package.json"), []byte(pkg), 0o600); err != nil {
			t.Fatal(err)
		}
		return ws
	}
	none := pathOnly(t.TempDir())

	// A TypeScript 6 compiler in node_modules is not a language server: an untrusted workspace is not asked to
	// trust something that could never be used.
	_, err := ResolveBinary(t.Context(), spec, makeWorkspace("6.0.3"), false, "", none)
	if code, _ := ferr.CodeOf(err); code != ferr.CodeServerUnavailable {
		t.Fatalf("untrusted TS6 project: error code = %q (%v), want %q", code, err, ferr.CodeServerUnavailable)
	}

	ws7 := makeWorkspace("7.0.2")
	_, err = ResolveBinary(t.Context(), spec, ws7, false, "", none)
	if code, _ := ferr.CodeOf(err); code != ferr.CodeWorkspaceUntrusted {
		t.Fatalf("untrusted TS7 project: error code = %q (%v), want %q", code, err, ferr.CodeWorkspaceUntrusted)
	}
	resolved, err := ResolveBinary(t.Context(), spec, ws7, true, "", none)
	if err != nil || resolved.Name != "tsc" || resolved.Source != SourceProjectLocal {
		t.Fatalf("trusted TS7 project: resolved = (%+v, %v), want project-local tsc", resolved, err)
	}
}

func TestResolveBinaryRejectsToolchainShimWithoutTheComponent(t *testing.T) {
	resetProbeCache(t)
	bin := t.TempDir()
	writeScript(t, bin, "rust-analyzer", `echo "error: Unknown binary 'rust-analyzer' in official toolchain 'stable-x86_64-unknown-linux-gnu'." >&2; exit 1`)
	spec, _ := SpecForLanguage("rust")

	_, err := ResolveBinary(t.Context(), spec, "", false, "", pathOnly(bin))
	if err == nil {
		t.Fatal("a rustup shim without the component must not resolve as an available server")
	}
	if code, _ := ferr.CodeOf(err); code != ferr.CodeServerUnavailable {
		t.Fatalf("error code = %q, want %q", code, ferr.CodeServerUnavailable)
	}
	for _, want := range []string{"Unknown binary 'rust-analyzer'", "rustup component add rust-analyzer", bin} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q does not mention %q", err, want)
		}
	}

	writeScript(t, bin, "rust-analyzer", `echo "rust-analyzer 1.97.0"`)
	// The failed probe is cached for a few seconds; a different executable identity is probed again.
	resolved, err := ResolveBinary(t.Context(), spec, "", false, "", pathOnly(bin))
	if err != nil || resolved.Name != "rust-analyzer" {
		t.Fatalf("working rust-analyzer: resolved = (%+v, %v)", resolved, err)
	}
}

func TestProbeCacheExpiresFailuresQuickly(t *testing.T) {
	resetProbeCache(t)
	bin := t.TempDir()
	p := writeScript(t, bin, "rust-analyzer", `exit 1`)
	if _, err := runVersionProbe(t.Context(), p); err == nil {
		t.Fatal("expected the failing probe to report an error")
	}
	probeMu.Lock()
	var ttl time.Duration
	for _, e := range probeCache {
		ttl = time.Until(e.expires)
	}
	probeMu.Unlock()
	if ttl <= 0 || ttl > probeBadCacheTTL {
		t.Fatalf("failure cache ttl = %s, want within (0, %s]", ttl, probeBadCacheTTL)
	}
}

func TestToolchainFallbackDirsOnlyApplyOnMacOS(t *testing.T) {
	if got := toolchainFallbackDirs("linux", "/home/u"); got != nil {
		t.Fatalf("linux fallback dirs = %v, want none", got)
	}
	want := []string{"/opt/homebrew/bin", "/usr/local/bin", "/Users/u/.local/bin", "/Users/u/go/bin", "/Users/u/.cargo/bin"}
	if got := toolchainFallbackDirs("darwin", "/Users/u"); !slices.Equal(got, want) {
		t.Fatalf("darwin fallback dirs = %v, want %v", got, want)
	}
}

func TestLookPathInFindsExecutablesBehindTheExplicitPath(t *testing.T) {
	dir := t.TempDir()
	want := writeScript(t, dir, "gopls", `exit 0`)
	notFound := errors.New("not found on PATH")

	got, err := lookPathIn("gopls", []string{filepath.Join(dir, "missing"), dir}, notFound)
	if err != nil || got != want {
		t.Fatalf("lookPathIn = (%q, %v), want %q", got, err, want)
	}
	if _, err := lookPathIn("rust-analyzer", []string{dir}, notFound); !errors.Is(err, notFound) {
		t.Fatalf("lookPathIn for a missing binary = %v, want the original not-found error", err)
	}
}

func TestAppendFallbackPathKeepsExplicitEntriesFirstAndSkipsMissingDirs(t *testing.T) {
	present := t.TempDir()
	missing := filepath.Join(present, "does-not-exist")
	env := []string{"HOME=/h", "PATH=/usr/bin:/bin", "FOO=bar"}

	got := appendFallbackPath(env, []string{present, missing, "/usr/bin"})
	want := []string{"HOME=/h", "PATH=/usr/bin:/bin:" + present, "FOO=bar"}
	if !slices.Equal(got, want) {
		t.Fatalf("appendFallbackPath = %v, want %v", got, want)
	}
	if env[1] != "PATH=/usr/bin:/bin" {
		t.Fatalf("input environment was modified: %v", env)
	}

	withoutPath := appendFallbackPath([]string{"HOME=/h"}, []string{present})
	if !slices.Equal(withoutPath, []string{"HOME=/h", "PATH=" + present}) {
		t.Fatalf("appendFallbackPath without PATH = %v", withoutPath)
	}
	if got := appendFallbackPath(env, nil); !slices.Equal(got, env) {
		t.Fatalf("no fallback dirs must leave the environment alone, got %v", got)
	}
}

func TestDetectWorkspaceLanguagesFindsServicesNestedFourAndSixLevelsDeep(t *testing.T) {
	ws := t.TempDir()
	deepGo := filepath.Join(ws, "services", "backend", "billing", "api")
	deepRust := filepath.Join(ws, "a", "b", "c", "d", "e", "crate")
	tooDeep := filepath.Join(ws, "1", "2", "3", "4", "5", "6", "7")
	for _, f := range []string{
		filepath.Join(deepGo, "invoice.go"),
		filepath.Join(deepRust, "lib.rs"),
		filepath.Join(tooDeep, "script.py"),
	} {
		if err := os.MkdirAll(filepath.Dir(f), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte("x\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	got := DetectWorkspaceLanguages(ws)
	if !slices.Equal(got, []string{"go", "rust"}) {
		t.Fatalf("DetectWorkspaceLanguages() = %v, want go (depth 4) and rust (depth 6) but not the 7-deep python file", got)
	}
}
