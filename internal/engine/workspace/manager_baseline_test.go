package workspace

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/webtile-oss/focus/internal/config"
	"github.com/webtile-oss/focus/internal/engine"
	"github.com/webtile-oss/focus/internal/ferr"
	"github.com/webtile-oss/focus/internal/lsp"
	"github.com/webtile-oss/focus/internal/trust"
)

// errorWhenTextContains reports one error on line 2 of every document whose text contains marker.
func errorWhenTextContains(marker string) func(uri, text string) (lsp.DocumentDiagnosticReport, *lsp.RPCError, time.Duration) {
	return func(_, text string) (lsp.DocumentDiagnosticReport, *lsp.RPCError, time.Duration) {
		if strings.Contains(text, marker) {
			return pullReport(errorAt(1, "bad: "+marker)), nil, 0
		}
		return pullReport(), nil, 0
	}
}

func diagnosticFiles(res *engine.DiagnosticsResult) []string {
	var files []string
	for _, d := range res.Diagnostics {
		files = append(files, d.File)
	}
	return files
}

// Two agent sessions edit one workspace. The second session captures its baseline after the first one broke a
// file; that must not make the first session's new error look pre-existing.
func TestDiagnosticsBaselinesBelongToTheSessionThatCapturedThem(t *testing.T) {
	ws := t.TempDir()
	writeFileMust(t, filepath.Join(ws, "go.mod"), "module example.com/sessions\n\ngo 1.24\n")
	writeFileMust(t, filepath.Join(ws, "a.go"), "package s\nfunc A() int { return 1 }\n")
	writeFileMust(t, filepath.Join(ws, "b.go"), "package s\nfunc B() int { return 2 }\n")
	mgr := newTestManager(t, nil, func(srv *fakeLSP, _ string) { srv.onPull = errorWhenTextContains("BROKEN") })
	ctx := t.Context()

	if _, err := mgr.Diagnostics(ctx, engine.DiagnosticsRequest{Workspace: ws, Files: []string{"b.go"}, CaptureBaseline: true, SessionID: "one"}); err != nil {
		t.Fatalf("session one baseline: %v", err)
	}
	// Session one breaks b.go; session two then starts working and captures its own baseline.
	writeFileMust(t, filepath.Join(ws, "b.go"), "package s\nfunc B() int { return BROKEN }\n")
	if _, err := mgr.Diagnostics(ctx, engine.DiagnosticsRequest{Workspace: ws, CaptureBaseline: true, SessionID: "two"}); err != nil {
		t.Fatalf("session two baseline: %v", err)
	}

	one, err := mgr.Diagnostics(ctx, engine.DiagnosticsRequest{Workspace: ws, Files: []string{"b.go"}, Mode: "delta", SessionID: "one"})
	if err != nil {
		t.Fatalf("session one delta: %v", err)
	}
	if one.Status != engine.StatusFound || !slices.Equal(diagnosticFiles(one), []string{"b.go"}) {
		t.Fatalf("session one delta = %s %v, want its own new error in b.go", one.Status, diagnosticFiles(one))
	}
	two, err := mgr.Diagnostics(ctx, engine.DiagnosticsRequest{Workspace: ws, Files: []string{"b.go"}, Mode: "delta", SessionID: "two"})
	if err != nil {
		t.Fatalf("session two delta: %v", err)
	}
	if two.Status != engine.StatusClean || two.FilteredPreExisting != 1 {
		t.Fatalf("session two delta = %s (filtered %d), want clean with the error it started from filtered", two.Status, two.FilteredPreExisting)
	}
}

// One session edits a.go and then b.go. Capturing the baseline for b.go must not discard what was recorded for
// a.go: its error is not new, and it is not forgotten either.
func TestDiagnosticsBaselineCapturesOfOneSessionMergeFilePerFile(t *testing.T) {
	ws := t.TempDir()
	writeFileMust(t, filepath.Join(ws, "go.mod"), "module example.com/merge\n\ngo 1.24\n")
	writeFileMust(t, filepath.Join(ws, "x", "a.go"), "package x\nfunc A() int { var x int = PRE; return x }\n")
	writeFileMust(t, filepath.Join(ws, "y", "b.go"), "package y\nfunc B() int { return 2 }\n")
	mgr := newTestManager(t, nil, func(srv *fakeLSP, _ string) {
		srv.onPull = func(uri, text string) (lsp.DocumentDiagnosticReport, *lsp.RPCError, time.Duration) {
			var items []lsp.Diagnostic
			if strings.Contains(text, "PRE") {
				items = append(items, errorAt(1, "pre-existing"))
			}
			if strings.Contains(text, "NEWBUG") {
				items = append(items, errorAt(1, "new"))
			}
			return pullReport(items...), nil, 0
		}
	})
	ctx := t.Context()
	// The two files live in unrelated packages, so only the explicit capture of each file covers it.
	for _, f := range []string{"x/a.go", "y/b.go"} {
		if _, err := mgr.Diagnostics(ctx, engine.DiagnosticsRequest{Workspace: ws, Files: []string{f}, CaptureBaseline: true, SessionID: "s"}); err != nil {
			t.Fatalf("capture %s: %v", f, err)
		}
	}

	writeFileMust(t, filepath.Join(ws, "x", "a.go"), "package x\nfunc A() int { var x int = PRE; return x }\nfunc A2() int { return 1 }\n")
	res, err := mgr.Diagnostics(ctx, engine.DiagnosticsRequest{Workspace: ws, Files: []string{"x/a.go"}, Mode: "delta", SessionID: "s"})
	if err != nil {
		t.Fatalf("delta x/a.go: %v", err)
	}
	if res.Status != engine.StatusClean || res.FilteredPreExisting != 1 {
		t.Fatalf("delta x/a.go = %s (filtered %d), want clean with the pre-existing error still recognised after the later capture of y/b.go", res.Status, res.FilteredPreExisting)
	}
}

// A workspace-wide capture (no files named) by a session that already recorded b.go must not overwrite b.go with
// the broken state another edit left behind.
func TestDiagnosticsWorkspaceWideCaptureDoesNotAbsorbErrorsIntoRecordedFiles(t *testing.T) {
	ws := t.TempDir()
	writeFileMust(t, filepath.Join(ws, "go.mod"), "module example.com/wide\n\ngo 1.24\n")
	writeFileMust(t, filepath.Join(ws, "b.go"), "package w\nfunc B() int { return 2 }\n")
	mgr := newTestManager(t, nil, func(srv *fakeLSP, _ string) { srv.onPull = errorWhenTextContains("BROKEN") })
	ctx := t.Context()

	if _, err := mgr.Diagnostics(ctx, engine.DiagnosticsRequest{Workspace: ws, Files: []string{"b.go"}, CaptureBaseline: true, SessionID: "s"}); err != nil {
		t.Fatalf("baseline: %v", err)
	}
	writeFileMust(t, filepath.Join(ws, "b.go"), "package w\nfunc B() int { return BROKEN }\n")
	if _, err := mgr.Diagnostics(ctx, engine.DiagnosticsRequest{Workspace: ws, CaptureBaseline: true, SessionID: "s"}); err != nil {
		t.Fatalf("workspace-wide capture: %v", err)
	}
	res, err := mgr.Diagnostics(ctx, engine.DiagnosticsRequest{Workspace: ws, Files: []string{"b.go"}, Mode: "delta", SessionID: "s"})
	if err != nil {
		t.Fatalf("delta: %v", err)
	}
	if res.Status != engine.StatusFound {
		t.Fatalf("delta = %s, want found: the workspace-wide capture swallowed the new error in b.go", res.Status)
	}
}

func TestDiagnosticsKeepsAtMostAFixedNumberOfBaselines(t *testing.T) {
	ws := t.TempDir()
	writeFileMust(t, filepath.Join(ws, "go.mod"), "module example.com/lru\n\ngo 1.24\n")
	writeFileMust(t, filepath.Join(ws, "a.go"), "package l\n")
	mgr := newTestManager(t, nil, func(*fakeLSP, string) {})
	for i := range maxStoredBaselines + 10 {
		req := engine.DiagnosticsRequest{Workspace: ws, Files: []string{"a.go"}, CaptureBaseline: true, SessionID: "session-" + string(rune('A'+i%26)) + strings.Repeat("x", i)}
		if _, err := mgr.Diagnostics(t.Context(), req); err != nil {
			t.Fatalf("capture %d: %v", i, err)
		}
	}
	mgr.mu.Lock()
	defer mgr.mu.Unlock()
	if len(mgr.baselines) != maxStoredBaselines {
		t.Fatalf("stored baselines = %d, want %d", len(mgr.baselines), maxStoredBaselines)
	}
}

func TestDiagnosticsOfAFileThatDoesNotExistYet(t *testing.T) {
	ws := t.TempDir()
	writeFileMust(t, filepath.Join(ws, "go.mod"), "module example.com/fresh\n\ngo 1.24\n")
	writeFileMust(t, filepath.Join(ws, "pkg", "old.go"), "package pkg\nfunc Old() int { return 1 }\n")
	mgr := newTestManager(t, nil, func(srv *fakeLSP, _ string) { srv.onPull = errorWhenTextContains("BROKEN") })
	ctx := t.Context()
	newFile := filepath.Join(ws, "pkg", "fresh.go")

	// Without the opt-in a missing file stays an error, so a mistyped --file is still reported.
	_, err := mgr.Diagnostics(ctx, engine.DiagnosticsRequest{Workspace: ws, Files: []string{newFile}, CaptureBaseline: true})
	if code, _ := ferr.CodeOf(err); code != ferr.CodeNotFound {
		t.Fatalf("missing file without TolerateMissingFiles: err = %v, want NOT_FOUND", err)
	}

	req := engine.DiagnosticsRequest{Workspace: ws, Files: []string{newFile}, CaptureBaseline: true, TolerateMissingFiles: true, SessionID: "s"}
	if _, err := mgr.Diagnostics(ctx, req); err != nil {
		t.Fatalf("baseline for a file about to be created: %v", err)
	}
	// An escape from the workspace is never tolerated.
	outside := filepath.Join(filepath.Dir(ws), "elsewhere.go")
	if _, err := mgr.Diagnostics(ctx, engine.DiagnosticsRequest{Workspace: ws, Files: []string{outside}, TolerateMissingFiles: true}); err == nil {
		t.Fatal("a missing file outside the workspace must stay an error")
	}

	writeFileMust(t, newFile, "package pkg\nfunc Fresh() int { return BROKEN }\n")
	res, err := mgr.Diagnostics(ctx, engine.DiagnosticsRequest{Workspace: ws, Files: []string{newFile}, Mode: "delta", TolerateMissingFiles: true, SessionID: "s"})
	if err != nil {
		t.Fatalf("delta after creating the file: %v", err)
	}
	if res.Status != engine.StatusFound || !slices.Equal(diagnosticFiles(res), []string{"pkg/fresh.go"}) {
		t.Fatalf("delta = %s %v, want the new file's error", res.Status, diagnosticFiles(res))
	}
}

func TestDiagnosticsOfADeletedFileStillChecksItsNeighbours(t *testing.T) {
	ws := t.TempDir()
	writeFileMust(t, filepath.Join(ws, "go.mod"), "module example.com/gone\n\ngo 1.24\n")
	gone := filepath.Join(ws, "pkg", "helper.go")
	writeFileMust(t, gone, "package pkg\nfunc Helper() int { return 1 }\n")
	writeFileMust(t, filepath.Join(ws, "pkg", "use.go"), "package pkg\nfunc Use() int { return Helper() }\n")
	mgr := newTestManager(t, nil, func(srv *fakeLSP, _ string) {
		srv.onPull = func(uri, text string) (lsp.DocumentDiagnosticReport, *lsp.RPCError, time.Duration) {
			if _, err := os.Stat(gone); err != nil && strings.Contains(text, "Helper()") {
				return pullReport(errorAt(1, "undefined: Helper")), nil, 0
			}
			return pullReport(), nil, 0
		}
	})
	ctx := t.Context()
	base := engine.DiagnosticsRequest{Workspace: ws, Files: []string{gone}, TolerateMissingFiles: true, SessionID: "s"}
	capture := base
	capture.CaptureBaseline = true
	if _, err := mgr.Diagnostics(ctx, capture); err != nil {
		t.Fatalf("baseline: %v", err)
	}
	if err := os.Remove(gone); err != nil {
		t.Fatalf("remove helper.go: %v", err)
	}
	delta := base
	delta.Mode = "delta"
	res, err := mgr.Diagnostics(ctx, delta)
	if err != nil {
		t.Fatalf("delta after delete: %v", err)
	}
	if res.Status != engine.StatusFound || !slices.Equal(diagnosticFiles(res), []string{"pkg/use.go"}) {
		t.Fatalf("delta = %s %v, want the broken neighbour pkg/use.go", res.Status, diagnosticFiles(res))
	}
}

func TestDiagnosticsDeltaOfATrustedWorkspaceDiffsAgainstAWalkBaseline(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not available")
	}
	ws := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		//nolint:gosec // G204: fixed git arguments inside t.TempDir().
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = ws
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com", "GIT_CONFIG_GLOBAL="+os.DevNull)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, out)
		}
	}
	writeFileMust(t, filepath.Join(ws, "go.mod"), "module example.com/flip\n\ngo 1.24\n")
	writeFileMust(t, filepath.Join(ws, "a.go"), "package tf\nfunc A() int { return 1 }\n")
	runGit("init", "-q")
	runGit("add", ".")
	runGit("commit", "-q", "-m", "init")
	mgr := newTestManager(t, nil, func(srv *fakeLSP, _ string) { srv.onPull = errorWhenTextContains("BROKEN") })
	ctx := t.Context()

	// The baseline is captured while the workspace is untrusted (filesystem-walk snapshot).
	if _, err := mgr.Diagnostics(ctx, engine.DiagnosticsRequest{Workspace: ws, Files: []string{"a.go"}, CaptureBaseline: true}); err != nil {
		t.Fatalf("baseline: %v", err)
	}
	if err := mgr.TrustStore().Trust(ws); err != nil {
		t.Fatalf("trust: %v", err)
	}
	// The new file is in another directory, so only the snapshot diff can find it.
	writeFileMust(t, filepath.Join(ws, "other", "b.go"), "package other\nfunc B() int { return BROKEN }\n")
	res, err := mgr.Diagnostics(ctx, engine.DiagnosticsRequest{Workspace: ws, Mode: "delta"})
	if err != nil {
		t.Fatalf("delta: %v", err)
	}
	if res.Status != engine.StatusFound || !slices.Equal(diagnosticFiles(res), []string{"other/b.go"}) {
		t.Fatalf("delta after trusting = %s %v, want the new file's error (a walk baseline must not be compared with a git snapshot)", res.Status, diagnosticFiles(res))
	}
}

func TestWorkspaceSymbolsSkipLanguagesWhoseServerIsUntrusted(t *testing.T) {
	ws := t.TempDir()
	writeFileMust(t, filepath.Join(ws, "go.mod"), "module example.com/poly\n\ngo 1.24\n")
	writeFileMust(t, filepath.Join(ws, "main.go"), "package main\nfunc Main() {}\n")
	writeFileMust(t, filepath.Join(ws, "tsconfig.json"), "{}\n")
	writeFileMust(t, filepath.Join(ws, "index.ts"), "export const x = 1;\n")
	localName := "typescript-language-server"
	if runtime.GOOS == "windows" {
		localName += ".exe"
	}
	localBin := filepath.Join(ws, "node_modules", ".bin", localName)
	if err := os.MkdirAll(filepath.Dir(localBin), 0o750); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	//nolint:gosec // G306: the fixture must be executable to be recognised as a project-local server.
	if err := os.WriteFile(localBin, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatalf("write local server: %v", err)
	}

	cfg := config.Default()
	cfg.IdleEvict = 0
	mainURI := lsp.PathToURI(filepath.Join(ws, "main.go"))
	mgr, err := NewManager(Options{
		Config:        cfg,
		Trust:         trust.NewStore(filepath.Join(t.TempDir(), "trust.json")),
		ManagedBinDir: t.TempDir(),
		LookPath:      testLookPathMap(map[string]string{"gopls": "/fake/gopls"}),
		ClientFactory: func(ctx context.Context, spec lsp.ServerSpec, resolved lsp.ResolvedServer, workspace string) (*lsp.Client, error) {
			client, _, err := newFakeLSPClient(ctx, t, workspace, spec, resolved, cfg, func(srv *fakeLSP) {
				srv.onWorkSymbols = func(lsp.WorkspaceSymbolParams) any {
					return []lsp.SymbolInformation{{
						Name:     "Main",
						Kind:     lsp.SymbolKindFunction,
						Location: lsp.Location{URI: mainURI, Range: lsp.Range{Start: lsp.Position{Line: 1, Character: 5}, End: lsp.Position{Line: 1, Character: 9}}},
					}}
				}
			})
			return client, err
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })

	res, err := mgr.Symbols(t.Context(), engine.SymbolsRequest{Workspace: ws, Query: "Main"})
	if err != nil {
		t.Fatalf("Symbols aborted instead of serving the trusted language: %v", err)
	}
	if res.TotalCount != 1 || res.Symbols[0].Name != "Main" {
		t.Fatalf("symbols = %+v, want the Go symbol", res.Symbols)
	}
	if !slices.Equal(res.UntrustedLanguages, []string{"typescript"}) || !res.IndexingIncomplete {
		t.Fatalf("untrustedLanguages = %v, indexingIncomplete = %v, want [typescript] and an incomplete result", res.UntrustedLanguages, res.IndexingIncomplete)
	}
}
