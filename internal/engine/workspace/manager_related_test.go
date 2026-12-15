package workspace

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/webtile-oss/focus/internal/config"
	"github.com/webtile-oss/focus/internal/engine"
	"github.com/webtile-oss/focus/internal/lsp"
	"github.com/webtile-oss/focus/internal/symsearch"
	"github.com/webtile-oss/focus/internal/trust"
)

func newTestManager(t *testing.T, scorer symsearch.Scorer, configure func(srv *fakeLSP, ws string)) *Manager {
	t.Helper()
	cfg := config.Default()
	cfg.IdleEvict = 0
	mgr, err := NewManager(Options{
		Config:        cfg,
		Trust:         trust.NewStore(filepath.Join(t.TempDir(), "trust.json")),
		ManagedBinDir: t.TempDir(),
		LookPath:      testLookPathMap(map[string]string{"gopls": "/fake/gopls"}),
		Scorer:        scorer,
		ClientFactory: func(ctx context.Context, spec lsp.ServerSpec, resolved lsp.ResolvedServer, workspace string) (*lsp.Client, error) {
			client, _, err := newFakeLSPClient(ctx, t, workspace, spec, resolved, cfg, func(srv *fakeLSP) {
				configure(srv, workspace)
			})
			return client, err
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	return mgr
}

func errorAt(line int, message string) lsp.Diagnostic {
	return lsp.Diagnostic{
		Range:    lsp.Range{Start: lsp.Position{Line: line, Character: 0}, End: lsp.Position{Line: line, Character: 5}},
		Severity: lsp.SeverityError,
		Source:   "compiler",
		Message:  message,
	}
}

func pullReport(items ...lsp.Diagnostic) lsp.DocumentDiagnosticReport {
	return lsp.DocumentDiagnosticReport{Kind: lsp.DiagnosticReportKindFull, Items: items}
}

// TestDiagnosticsDeltaReportsErrorsInSamePackageAndImporterFiles covers an edit that changes a function signature:
// the files that call it break although the agent never touched them.
func TestDiagnosticsDeltaReportsErrorsInSamePackageAndImporterFiles(t *testing.T) {
	ws := t.TempDir()
	writeFileMust(t, filepath.Join(ws, "go.mod"), "module example.com/xfile\n\ngo 1.24\n")
	apiPath := filepath.Join(ws, "pkg", "api", "api.go")
	writeFileMust(t, apiPath, "package api\nfunc Compute(a, b int) int { return a + b }\n")
	writeFileMust(t, filepath.Join(ws, "pkg", "api", "same_pkg.go"), "package api\nfunc Double(x int) int { return Compute(x, x) }\n")
	writeFileMust(t, filepath.Join(ws, "pkg", "api", "legacy.go"), "package api\nfunc old() { undefinedThing() }\n")
	writeFileMust(t, filepath.Join(ws, "pkg", "caller", "caller.go"), "package caller\nimport \"example.com/xfile/pkg/api\"\nfunc Use() int { return api.Compute(1, 2) }\n")
	writeFileMust(t, filepath.Join(ws, "pkg", "unrelated", "other.go"), "package unrelated\nfunc Other() int { return 1 }\n")

	var checked sync.Map
	mgr := newTestManager(t, nil, func(srv *fakeLSP, _ string) {
		srv.onPull = func(uri, text string) (lsp.DocumentDiagnosticReport, *lsp.RPCError, time.Duration) {
			checked.Store(filepath.Base(uriPath(uri)), true)
			apiNow, _ := os.ReadFile(apiPath) //nolint:gosec // test fixture path
			threeArgs := strings.Contains(string(apiNow), "b, c int")
			var items []lsp.Diagnostic
			switch {
			case strings.Contains(text, "Compute(x, x)") && threeArgs:
				items = append(items, errorAt(1, "not enough arguments in call to Compute"))
			case strings.Contains(text, "api.Compute(1, 2)") && threeArgs:
				items = append(items, errorAt(2, "not enough arguments in call to api.Compute"))
			case strings.Contains(text, "undefinedThing()"):
				items = append(items, errorAt(1, "undefined: undefinedThing"))
			}
			return pullReport(items...), nil, 0
		}
	})
	ctx := t.Context()

	base, err := mgr.Diagnostics(ctx, engine.DiagnosticsRequest{Workspace: ws, Files: []string{"pkg/api/api.go"}, CaptureBaseline: true})
	if err != nil {
		t.Fatalf("Diagnostics(CaptureBaseline): %v", err)
	}
	if base.Status != engine.StatusFound || base.TotalCount != 1 || base.Diagnostics[0].File != "pkg/api/legacy.go" {
		t.Fatalf("baseline = %+v, want only the pre-existing legacy.go error", base)
	}
	if _, ok := checked.Load("same_pkg.go"); !ok {
		t.Fatal("the baseline did not cover the other files of the edited package")
	}
	if _, ok := checked.Load("caller.go"); !ok {
		t.Fatal("the baseline did not cover the file importing the edited package")
	}
	if _, ok := checked.Load("other.go"); ok {
		t.Fatal("an unrelated file must not be checked")
	}

	writeFileMust(t, apiPath, "package api\nfunc Compute(a, b, c int) int { return a + b + c }\n")

	for _, req := range []engine.DiagnosticsRequest{
		{Workspace: ws, Files: []string{"pkg/api/api.go"}, Mode: "delta"},
		{Workspace: ws, Mode: "delta"},
	} {
		res, err := mgr.Diagnostics(ctx, req)
		if err != nil {
			t.Fatalf("Diagnostics(%+v): %v", req, err)
		}
		var files []string
		for _, d := range res.Diagnostics {
			files = append(files, d.File)
		}
		if res.Status != engine.StatusFound || len(files) != 2 || files[0] != "pkg/api/same_pkg.go" || files[1] != "pkg/caller/caller.go" {
			t.Fatalf("Diagnostics(%+v) = status %q files %v, want errors in same_pkg.go and caller.go only", req, res.Status, files)
		}
		if res.FilteredPreExisting != 1 {
			t.Fatalf("FilteredPreExisting = %d, want the legacy.go error filtered", res.FilteredPreExisting)
		}
	}
}

func uriPath(uri string) string {
	p, err := lsp.URIToPath(uri)
	if err != nil {
		return uri
	}
	return p
}

func TestRelatedFilesFindsImportersPerLanguage(t *testing.T) {
	ws := t.TempDir()
	w := func(rel, body string) string {
		p := filepath.Join(ws, filepath.FromSlash(rel))
		writeFileMust(t, p, body)
		return p
	}
	mgr := newTestManager(t, nil, func(*fakeLSP, string) {})
	ctx := t.Context()

	cases := []struct {
		name  string
		lang  string
		seed  string
		files map[string]string
		want  []string
	}{
		{
			name: "go importers and siblings",
			lang: "go",
			seed: "svc/api/api.go",
			files: map[string]string{
				"go.mod":              "module example.com/m\n\ngo 1.24\n",
				"svc/api/api.go":      "package api\n",
				"svc/api/helper.go":   "package api\n",
				"svc/api/doc.txt":     "not source",
				"cmd/app/main.go":     "package main\nimport (\n\t\"fmt\"\n\t\"example.com/m/svc/api\"\n)\n",
				"cmd/other/other.go":  "package main\nimport \"example.com/m/svc/apix\"\n",
				"cmd/plain/plain.go":  "package main\nfunc main() {}\n",
				"vendor/x/ignored.go": "package x\nimport \"example.com/m/svc/api\"\n",
			},
			want: []string{"cmd/app/main.go", "svc/api/helper.go"},
		},
		{
			name: "typescript importers by module name",
			lang: "typescript",
			seed: "src/store.ts",
			files: map[string]string{
				"src/store.ts":     "export const s = 1;\n",
				"src/view.ts":      "import { s } from './store';\n",
				"src/other.ts":     "import { x } from './storefront';\n",
				"src/reexport.ts":  "export * from \"./store.js\";\n",
				"app/consumer.tsx": "const s = require('../src/store');\n",
			},
			want: []string{"app/consumer.tsx", "src/other.ts", "src/reexport.ts", "src/view.ts"},
		},
		{
			name: "python importers by module name",
			lang: "python",
			seed: "pkg/models.py",
			files: map[string]string{
				"pkg/models.py":  "X = 1\n",
				"pkg/service.py": "from pkg.models import X\n",
				"pkg/cli.py":     "from . import models\n",
				"pkg/none.py":    "import os\n",
			},
			want: []string{"pkg/cli.py", "pkg/none.py", "pkg/service.py"},
		},
		{
			name: "c includers of an edited header",
			lang: "c",
			seed: "lib/util.h",
			files: map[string]string{
				"lib/util.h":  "int f(void);\n",
				"src/main.c":  "#include \"../lib/util.h\"\nint main(void) { return f(); }\n",
				"src/other.c": "#include <stdio.h>\n",
			},
			want: []string{"lib/util.c", "src/main.c"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sub := filepath.Join(ws, strings.ReplaceAll(tc.name, " ", "_"))
			for rel, body := range tc.files {
				writeFileMust(t, filepath.Join(sub, filepath.FromSlash(rel)), body)
			}
			if tc.lang == "c" {
				writeFileMust(t, filepath.Join(sub, "lib", "util.c"), "int f(void) { return 1; }\n")
			}
			_ = w
			seed := filepath.Join(sub, filepath.FromSlash(tc.seed))
			got := mgr.relatedFiles(ctx, sub, tc.lang, []string{seed}, false)
			rels := make([]string, 0, len(got))
			for _, p := range got {
				rel, _ := filepath.Rel(sub, p)
				rels = append(rels, filepath.ToSlash(rel))
			}
			if strings.Join(rels, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("relatedFiles = %v, want %v", rels, tc.want)
			}
		})
	}
}

func TestRelatedFilesOfADeletedFileStillFindsItsPackage(t *testing.T) {
	ws := t.TempDir()
	writeFileMust(t, filepath.Join(ws, "go.mod"), "module example.com/m\n\ngo 1.24\n")
	writeFileMust(t, filepath.Join(ws, "util", "keep.go"), "package util\n")
	writeFileMust(t, filepath.Join(ws, "app", "main.go"), "package main\nimport \"example.com/m/util\"\n")
	mgr := newTestManager(t, nil, func(*fakeLSP, string) {})

	got := mgr.relatedFiles(t.Context(), ws, "go", []string{filepath.Join(ws, "util", "deleted.go")}, false)
	var rels []string
	for _, p := range got {
		rel, _ := filepath.Rel(ws, p)
		rels = append(rels, filepath.ToSlash(rel))
	}
	if strings.Join(rels, ",") != "app/main.go,util/keep.go" {
		t.Fatalf("relatedFiles(deleted file) = %v, want the package neighbours and importers", rels)
	}
}

func TestDiagnosticsWithoutFilesNeverReportsCleanWhenDiscoveryIsCapped(t *testing.T) {
	check := func(t *testing.T, fileCount int, brokenIndex int) *engine.DiagnosticsResult {
		t.Helper()
		ws := t.TempDir()
		writeFileMust(t, filepath.Join(ws, "go.mod"), "module example.com/big\n\ngo 1.24\n")
		for i := 1; i <= fileCount; i++ {
			body := fmt.Sprintf("package big\nfunc F%03d() int { return %d }\n", i, i)
			if i == brokenIndex {
				body = fmt.Sprintf("package big\nfunc F%03d() int { return \"broken\" }\n", i)
			}
			writeFileMust(t, filepath.Join(ws, fmt.Sprintf("f%03d.go", i)), body)
		}
		mgr := newTestManager(t, nil, func(srv *fakeLSP, _ string) {
			srv.onPull = func(_, text string) (lsp.DocumentDiagnosticReport, *lsp.RPCError, time.Duration) {
				if strings.Contains(text, `"broken"`) {
					return pullReport(errorAt(1, "cannot use \"broken\" as int value")), nil, 0
				}
				return pullReport(), nil, 0
			}
		})
		res, err := mgr.Diagnostics(t.Context(), engine.DiagnosticsRequest{Workspace: ws, Mode: "all"})
		if err != nil {
			t.Fatalf("Diagnostics: %v", err)
		}
		return res
	}

	t.Run("70 files with an error in the last one", func(t *testing.T) {
		res := check(t, 70, 70)
		if res.Status != engine.StatusFound || res.TotalCount != 1 || res.SkippedFiles != 0 {
			t.Fatalf("result = %+v, want the error of the 70th file and no skipped files", res)
		}
	})
	t.Run("more files than the discovery limit", func(t *testing.T) {
		res := check(t, maxDiscoverFiles+5, 0)
		if res.Status != engine.StatusUnknown {
			t.Fatalf("status = %q, want unknown because part of the workspace was not checked", res.Status)
		}
		if res.SkippedFiles < 1 || res.CheckedFiles != maxDiscoverFiles {
			t.Fatalf("checked/skipped = %d/%d, want %d checked and at least 1 skipped", res.CheckedFiles, res.SkippedFiles, maxDiscoverFiles)
		}
		if len(res.Servers) != 1 || !strings.Contains(res.Servers[0].Reason, "discovery limit") {
			t.Fatalf("servers = %+v, want a reason naming the discovery limit", res.Servers)
		}
	})
}

var funcNamePattern = regexp.MustCompile(`(?m)^func (\w+)`)

// outlineFromDisk answers documentSymbol requests from the file's text, like a server that has loaded it.
func outlineFromDisk(count *atomic.Int32, delay time.Duration) func(lsp.DocumentSymbolParams) any {
	return func(p lsp.DocumentSymbolParams) any {
		count.Add(1)
		if delay > 0 {
			time.Sleep(delay)
		}
		data, err := os.ReadFile(uriPath(p.TextDocument.URI)) //nolint:gosec // test fixture path
		if err != nil {
			return nil
		}
		var out []lsp.DocumentSymbol
		for _, m := range funcNamePattern.FindAllStringSubmatchIndex(string(data), -1) {
			line := strings.Count(string(data[:m[0]]), "\n")
			name := string(data[m[2]:m[3]])
			out = append(out, lsp.DocumentSymbol{
				Name:           name,
				Kind:           lsp.SymbolKindFunction,
				Range:          lsp.Range{Start: lsp.Position{Line: line, Character: 0}, End: lsp.Position{Line: line, Character: 20}},
				SelectionRange: lsp.Range{Start: lsp.Position{Line: line, Character: 5}, End: lsp.Position{Line: line, Character: 5 + len(name)}},
			})
		}
		return out
	}
}

func writeSymbolWorkspace(t *testing.T, files int) string {
	t.Helper()
	ws := t.TempDir()
	writeFileMust(t, filepath.Join(ws, "go.mod"), "module example.com/sym\n\ngo 1.24\n")
	for i := range files {
		body := fmt.Sprintf("package sym\nfunc Helper%02d() {}\n", i)
		if i == files-1 {
			body = "package sym\nfunc ValidateJWT() {}\n"
		}
		writeFileMust(t, filepath.Join(ws, fmt.Sprintf("file_%02d.go", i)), body)
	}
	return ws
}

// TestWorkspaceSymbolsCoverWholeWorkspaceWhenOnlyOneFileWasUsedRecently is the cold-start case: the server has
// not loaded the project, only one file was touched, and the symbol sits in the thirtieth file.
func TestWorkspaceSymbolsCoverWholeWorkspaceWhenOnlyOneFileWasUsedRecently(t *testing.T) {
	ws := writeSymbolWorkspace(t, 30)
	var docCalls atomic.Int32
	var scored atomic.Int32
	scorer := symsearch.ScorerFunc(func(_ string, docs []symsearch.Document) []float64 {
		scored.Store(int32(len(docs)))
		return make([]float64, len(docs))
	})

	for name, withScorer := range map[string]bool{"lexical": false, "with a ranking step": true} {
		t.Run(name, func(t *testing.T) {
			docCalls.Store(0)
			var sc symsearch.Scorer
			if withScorer {
				sc = scorer
			}
			mgr := newTestManager(t, sc, func(srv *fakeLSP, _ string) {
				srv.onDocSymbols = outlineFromDisk(&docCalls, 0)
				srv.onWorkSymbols = func(lsp.WorkspaceSymbolParams) any {
					if withScorer {
						// One incidental hit that does not contain the answer.
						return []lsp.SymbolInformation{{
							Name: "Helper00", Kind: lsp.SymbolKindFunction,
							Location: lsp.Location{URI: lsp.PathToURI(filepath.Join(ws, "file_00.go")), Range: lsp.Range{Start: lsp.Position{Line: 1}, End: lsp.Position{Line: 1, Character: 8}}},
						}}
					}
					return []lsp.SymbolInformation{}
				}
			})
			ctx := t.Context()
			if _, err := mgr.Diagnostics(ctx, engine.DiagnosticsRequest{Workspace: ws, Files: []string{"file_00.go"}, Mode: "all"}); err != nil {
				t.Fatalf("Diagnostics: %v", err)
			}
			res, err := mgr.Symbols(ctx, engine.SymbolsRequest{Workspace: ws, Query: "ValidateJWT"})
			if err != nil {
				t.Fatalf("Symbols: %v", err)
			}
			if len(res.Symbols) == 0 || res.Symbols[0].Name != "ValidateJWT" || res.Symbols[0].File != "file_29.go" {
				t.Fatalf("symbols = %+v, want ValidateJWT in file_29.go", res.Symbols)
			}
			if withScorer && scored.Load() < 30 {
				t.Fatalf("the ranking step saw %d symbols, want all 30 files covered", scored.Load())
			}
		})
	}
}

func TestWorkspaceSymbolsReuseCachedOutlinesAndShareConcurrentRequests(t *testing.T) {
	ws := writeSymbolWorkspace(t, 30)
	var docCalls atomic.Int32
	mgr := newTestManager(t, nil, func(srv *fakeLSP, _ string) {
		srv.onDocSymbols = outlineFromDisk(&docCalls, 120*time.Millisecond)
		srv.onWorkSymbols = func(lsp.WorkspaceSymbolParams) any { return []lsp.SymbolInformation{} }
	})
	ctx := t.Context()

	// Six concurrent queries ask for the same 30 outlines: each outline is requested from the server once.
	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() {
			if _, err := mgr.Symbols(ctx, engine.SymbolsRequest{Workspace: ws, Query: "ValidateJWT", TimeoutMs: 60_000}); err != nil {
				t.Errorf("Symbols: %v", err)
			}
		})
	}
	wg.Wait()
	if got := docCalls.Load(); got != 30 {
		t.Fatalf("documentSymbol requests after 6 concurrent queries = %d, want 30 (one per file)", got)
	}

	// A repeated query is answered from the cache.
	if _, err := mgr.Symbols(ctx, engine.SymbolsRequest{Workspace: ws, Query: "Helper"}); err != nil {
		t.Fatalf("Symbols(repeat): %v", err)
	}
	if got := docCalls.Load(); got != 30 {
		t.Fatalf("documentSymbol requests after a repeated query = %d, want still 30", got)
	}

	// Editing a file invalidates only its own entry.
	target := filepath.Join(ws, "file_03.go")
	writeFileMust(t, target, "package sym\nfunc Renamed03() {}\n")
	res, err := mgr.Symbols(ctx, engine.SymbolsRequest{Workspace: ws, Query: "Renamed03"})
	if err != nil {
		t.Fatalf("Symbols(after edit): %v", err)
	}
	if got := docCalls.Load(); got != 31 {
		t.Fatalf("documentSymbol requests after one edit = %d, want 31", got)
	}
	if len(res.Symbols) == 0 || res.Symbols[0].Name != "Renamed03" {
		t.Fatalf("symbols after edit = %+v, want Renamed03", res.Symbols)
	}
}

func TestDocSymCacheEvictsLeastRecentlyUsedInsteadOfDroppingEverything(t *testing.T) {
	mgr := newTestManager(t, nil, func(*fakeLSP, string) {})
	dir := t.TempDir()
	paths := make([]string, maxDocSymCacheEntries+1)
	for i := range paths {
		paths[i] = filepath.Join(dir, fmt.Sprintf("f%04d.go", i))
		writeFileMust(t, paths[i], "package p\n")
	}
	for _, p := range paths[:maxDocSymCacheEntries] {
		mgr.putDocSymCache(p, []lsp.Symbol{{Name: "S"}})
	}
	if _, ok := mgr.getDocSymCache(paths[0]); !ok { // refresh the oldest entry
		t.Fatal("expected the first entry to be cached")
	}
	mgr.putDocSymCache(paths[maxDocSymCacheEntries], []lsp.Symbol{{Name: "S"}})

	mgr.mu.Lock()
	size := len(mgr.docSymCache)
	mgr.mu.Unlock()
	if size != maxDocSymCacheEntries {
		t.Fatalf("cache size = %d, want %d (one entry evicted, not all)", size, maxDocSymCacheEntries)
	}
	if _, ok := mgr.getDocSymCache(paths[0]); !ok {
		t.Fatal("the recently used entry was evicted")
	}
	if _, ok := mgr.getDocSymCache(paths[1]); ok {
		t.Fatal("the least recently used entry should have been evicted")
	}
}
