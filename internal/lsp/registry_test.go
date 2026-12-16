package lsp

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/webtile-oss/focus/internal/ferr"
)

func createExecutable(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o700); err != nil { //nolint:gosec // test stub executable
		t.Fatalf("write stub executable %s: %v", path, err)
	}
}

func TestDefaultRegistryAndLanguageMapping(t *testing.T) {
	reg := DefaultRegistry()
	if len(reg) != 5 {
		t.Fatalf("len(DefaultRegistry()) = %d, want 5", len(reg))
	}

	cases := map[string]string{
		"main.go":    "go",
		"app.ts":     "typescript",
		"App.TSX":    "typescript",
		"mod.mts":    "typescript",
		"script.cjs": "typescript",
		"index.jsx":  "typescript",
		"worker.py":  "python",
		"stubs.pyi":  "python",
		"lib.rs":     "rust",
		"main.c":     "c",
		"util.hpp":   "c",
		"algo.cpp":   "c",
		"sample.m":   "c",
		"bridge.mm":  "c",
	}
	for file, want := range cases {
		got, ok := LanguageForFile(file)
		if !ok || got != want {
			t.Errorf("LanguageForFile(%q) = (%q, %v), want (%q, true)", file, got, ok, want)
		}
	}
	if _, ok := LanguageForFile("README.md"); ok {
		t.Fatal("expected README.md to have no registered language")
	}

	if got := LanguageIDForFile("Comp.tsx"); got != "typescriptreact" {
		t.Errorf("LanguageIDForFile(Comp.tsx) = %q, want typescriptreact", got)
	}
	if got := LanguageIDForFile("foo.cpp"); got != "cpp" {
		t.Errorf("LanguageIDForFile(foo.cpp) = %q, want cpp", got)
	}
	if got := LanguageIDForFile("sample.m"); got != "objective-c" {
		t.Errorf("LanguageIDForFile(sample.m) = %q, want objective-c", got)
	}
	if got := LanguageIDForFile("bridge.mm"); got != "objective-cpp" {
		t.Errorf("LanguageIDForFile(bridge.mm) = %q, want objective-cpp", got)
	}
}

func TestResolveBinaryTrustGatingAndFallback(t *testing.T) {
	tsSpec, ok := SpecForLanguage("typescript")
	if !ok {
		t.Fatal("missing typescript spec")
	}

	ws := t.TempDir()
	managedDir := t.TempDir()
	localTSLS := filepath.Join(ws, "node_modules", ".bin", "typescript-language-server")
	createExecutable(t, localTSLS)

	noPath := func(string) (string, error) {
		return "", errors.New("not found")
	}

	// Untrusted workspace with ONLY project-local binary -> WORKSPACE_UNTRUSTED.
	res, err := ResolveBinary(t.Context(), tsSpec, ws, false, managedDir, noPath)
	if code, ok := ferr.CodeOf(err); !ok || code != ferr.CodeWorkspaceUntrusted {
		t.Fatalf("untrusted local-only err = %v (code %q), want WORKSPACE_UNTRUSTED", err, code)
	}
	if !res.UntrustedLocalFound {
		t.Fatal("expected UntrustedLocalFound=true when local binary was skipped")
	}

	// Untrusted workspace with project-local binary AND PATH binary -> skips local, uses PATH, records UntrustedLocalFound.
	pathTSLS := filepath.Join(t.TempDir(), "typescript-language-server")
	createExecutable(t, pathTSLS)
	withPathTSLS := func(bin string) (string, error) {
		if bin == "typescript-language-server" {
			return pathTSLS, nil
		}
		return "", errors.New("not found")
	}
	res, err = ResolveBinary(t.Context(), tsSpec, ws, false, managedDir, withPathTSLS)
	if err != nil {
		t.Fatalf("untrusted fallback to PATH error: %v", err)
	}
	if res.Source != SourcePath || res.Binary != pathTSLS || !res.UntrustedLocalFound {
		t.Fatalf("unexpected untrusted fallback result: %+v", res)
	}
	if res.Settle != SettlePush {
		t.Fatalf("typescript-language-server settle = %q, want push", res.Settle)
	}
	tsserverOpts, ok := res.InitOptions["tsserver"].(map[string]any)
	if !ok || tsserverOpts["useSyntaxServer"] != "never" {
		t.Fatalf("expected tsserver.useSyntaxServer=never in InitOptions, got %#v", res.InitOptions)
	}

	// Trusted workspace prefers project-local binary over managed and PATH.
	managedTsgo := filepath.Join(managedDir, "tsgo")
	createExecutable(t, managedTsgo)
	res, err = ResolveBinary(t.Context(), tsSpec, ws, true, managedDir, withPathTSLS)
	if err != nil {
		t.Fatalf("trusted local resolution error: %v", err)
	}
	if res.Source != SourceProjectLocal || res.Binary != localTSLS || res.UntrustedLocalFound {
		t.Fatalf("expected project-local binary when trusted, got %+v", res)
	}

	// Trusted workspace with project-local tsgo prefers tsgo (SettlePull) over typescript-language-server.
	localTsgo := filepath.Join(ws, "node_modules", ".bin", "tsgo")
	createExecutable(t, localTsgo)
	res, err = ResolveBinary(t.Context(), tsSpec, ws, true, managedDir, withPathTSLS)
	if err != nil {
		t.Fatalf("trusted local tsgo error: %v", err)
	}
	if res.Name != "tsgo" || res.Settle != SettlePull || res.Source != SourceProjectLocal {
		t.Fatalf("expected local tsgo with SettlePull, got %+v", res)
	}

	// Managed bin dir preferred over PATH when untrusted.
	res, err = ResolveBinary(t.Context(), tsSpec, ws, false, managedDir, withPathTSLS)
	if err != nil {
		t.Fatalf("managed resolution error: %v", err)
	}
	if res.Source != SourceManaged || res.Name != "tsgo" || res.Settle != SettlePull || !res.UntrustedLocalFound {
		t.Fatalf("expected managed tsgo with UntrustedLocalFound=true, got %+v", res)
	}

	// Empty workspace & no binaries -> SERVER_UNAVAILABLE.
	goSpec, _ := SpecForLanguage("go")
	_, err = ResolveBinary(t.Context(), goSpec, t.TempDir(), false, t.TempDir(), noPath)
	if code, ok := ferr.CodeOf(err); !ok || code != ferr.CodeServerUnavailable {
		t.Fatalf("missing binary err = %v (code %q), want SERVER_UNAVAILABLE", err, code)
	}
}

func TestDetectWorkspaceLanguages(t *testing.T) {
	ws := t.TempDir()
	// Create go.mod marker and nested Python file, plus ignored node_modules .ts file.
	if err := os.WriteFile(filepath.Join(ws, "go.mod"), []byte("module example.com/test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws, "scripts"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "scripts", "check.py"), []byte("x = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws, "node_modules", "pkg"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "node_modules", "pkg", "index.ts"), []byte("export const a = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	langs := DetectWorkspaceLanguages(ws)
	want := []string{"go", "python"}
	if !slices.Equal(langs, want) {
		t.Fatalf("DetectWorkspaceLanguages() = %v, want %v", langs, want)
	}

	empty := DetectWorkspaceLanguages(t.TempDir())
	if empty == nil || len(empty) != 0 {
		t.Fatalf("DetectWorkspaceLanguages(empty) = %#v, want empty non-nil slice", empty)
	}
	if emptyArg := DetectWorkspaceLanguages(""); emptyArg == nil || len(emptyArg) != 0 {
		t.Fatalf("DetectWorkspaceLanguages(\"\") = %#v, want empty non-nil slice", emptyArg)
	}
}

func TestCleanChildEnvStripsThirdPartyAPIKeys(t *testing.T) {
	in := []string{
		"PATH=/usr/bin:/bin",
		"ACME_API_KEY=secret",
		"jina_api_key=lower",
		"SEARCH_SERVICE_API_TOKEN=secret",
		"HF_TOKEN=secret",
		"hugging_face_hub_token=secret",
		"API_KEYBOARD_LAYOUT=us",
		"GITHUB_TOKEN=needed-for-private-modules",
		"HOME=/home/example",
	}
	got := CleanChildEnv(in)
	want := []string{
		"PATH=/usr/bin:/bin",
		"API_KEYBOARD_LAYOUT=us",
		"GITHUB_TOKEN=needed-for-private-modules",
		"HOME=/home/example",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("CleanChildEnv() = %v, want %v", got, want)
	}
}

func TestCleanChildEnv(t *testing.T) {
	in := []string{
		"PATH=/usr/bin:/bin",
		"WEBTILE_FOCUS_TOKEN=secret",
		"webtile_api_key=lower",
		"Webtile_Scrape_Mode=fast",
		"HOME=/home/example",
		"GOPATH=/home/example/go",
	}
	got := CleanChildEnv(in)
	want := []string{
		"PATH=/usr/bin:/bin",
		"HOME=/home/example",
		"GOPATH=/home/example/go",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("CleanChildEnv() = %v, want %v", got, want)
	}
}
