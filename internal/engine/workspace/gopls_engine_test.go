package workspace

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/webtile-oss/focus/internal/config"
	"github.com/webtile-oss/focus/internal/engine"
	"github.com/webtile-oss/focus/internal/trust"
)

func TestGoplsEngineEndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping live gopls integration test in -short mode")
	}
	goplsPath, err := exec.LookPath("gopls")
	if err != nil {
		t.Skip("gopls not installed on PATH; skipping live gopls engine integration test")
	}

	ws := t.TempDir()
	writeFileMust(t, filepath.Join(ws, "go.mod"), "module example.com/focusengine\n\ngo 1.22\n")

	initialMain := `package main

// Compute doubles n.
func Compute(n int) int {
	return n * 2
}

func preExistingBroken() int {
	var oldBad int = "pre-existing-error"
	return oldBad
}

func main() {
	_ = Compute(21)
}
`
	mainPath := filepath.Join(ws, "main.go")
	writeFileMust(t, mainPath, initialMain)

	cfg := config.Default()
	cfg.IdleEvict = 0
	cfg.SettleTimeout = 15 * time.Second
	cfg.RequestTimeout = 15 * time.Second

	mgr, err := NewManager(Options{
		Config:        cfg,
		Trust:         trust.NewStore(filepath.Join(t.TempDir(), "trust.json")),
		ManagedBinDir: t.TempDir(),
		LookPath:      testLookPathMap(map[string]string{"gopls": goplsPath}),
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() {
		if closeErr := mgr.Close(); closeErr != nil {
			t.Errorf("Manager.Close: %v", closeErr)
		}
	}()

	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()

	// 1. Capture baseline containing the pre-existing compile error on line 9.
	baseRes, err := mgr.Diagnostics(ctx, engine.DiagnosticsRequest{
		Workspace:       ws,
		Files:           []string{"main.go"},
		CaptureBaseline: true,
		TimeoutMs:       15000,
	})
	if err != nil {
		t.Fatalf("Diagnostics(CaptureBaseline): %v", err)
	}
	if baseRes.Status != engine.StatusFound || len(baseRes.Diagnostics) == 0 {
		t.Fatalf("expected StatusFound with pre-existing error, got status=%q diags=%+v servers=%+v", baseRes.Status, baseRes.Diagnostics, baseRes.Servers)
	}
	if baseRes.Diagnostics[0].Line != 9 {
		t.Fatalf("expected pre-existing error at line 9, got %+v", baseRes.Diagnostics)
	}

	// 2. Insert 4 lines above preExistingBroken() (shifting line 9 -> line 13) AND
	// introduce a brand-new compile error in main() on line 18.
	editedMain := `package main

// Compute doubles n.
func Compute(n int) int {
	return n * 2
}

// shift line 1
// shift line 2
// shift line 3
// shift line 4
func preExistingBroken() int {
	var oldBad int = "pre-existing-error"
	return oldBad
}

func main() {
	var brandNew string = 42
	_ = brandNew
	_ = Compute(21)
}
`
	writeFileMust(t, mainPath, editedMain)

	// 3. Delta check with empty Files (auto-discovered via snapshot diff) filters the shifted
	// pre-existing error on line 13 and returns ONLY the brand-new error on line 18!
	deltaRes, err := mgr.Diagnostics(ctx, engine.DiagnosticsRequest{
		Workspace: ws,
		TimeoutMs: 15000,
	})
	if err != nil {
		t.Fatalf("Diagnostics(delta): %v", err)
	}
	if deltaRes.Mode != "delta" || deltaRes.Status != engine.StatusFound {
		t.Fatalf("expected mode=delta status=found, got mode=%q status=%q servers=%+v", deltaRes.Mode, deltaRes.Status, deltaRes.Servers)
	}
	if deltaRes.FilteredPreExisting < 1 {
		t.Fatalf("expected FilteredPreExisting >= 1, got %d (diags=%+v)", deltaRes.FilteredPreExisting, deltaRes.Diagnostics)
	}
	if len(deltaRes.Diagnostics) != 1 {
		t.Fatalf("expected ONLY 1 new error after delta filtering, got %+v", deltaRes.Diagnostics)
	}
	newDiag := deltaRes.Diagnostics[0]
	if newDiag.Line != 18 || strings.Contains(newDiag.Message, "pre-existing-error") {
		t.Fatalf("expected brand-new error at line 18, got %+v", newDiag)
	}
	if !strings.Contains(newDiag.ContextLine, "var brandNew string = 42") {
		t.Fatalf("expected trimmed ContextLine on new diagnostic, got %q", newDiag.ContextLine)
	}

	// 4. Fix both compile errors and verify Mode="all" settles to StatusClean.
	cleanMain := `package main

// Compute doubles n.
func Compute(n int) int {
	return n * 2
}

func main() {
	_ = Compute(21)
}
`
	writeFileMust(t, mainPath, cleanMain)

	cleanRes, err := mgr.Diagnostics(ctx, engine.DiagnosticsRequest{
		Workspace: ws,
		Files:     []string{"main.go"},
		Mode:      "all",
		TimeoutMs: 15000,
	})
	if err != nil {
		t.Fatalf("Diagnostics(clean): %v", err)
	}
	if cleanRes.Status != engine.StatusClean || len(cleanRes.Diagnostics) != 0 {
		t.Fatalf("expected StatusClean with 0 diagnostics, got status=%q diags=%+v servers=%+v", cleanRes.Status, cleanRes.Diagnostics, cleanRes.Servers)
	}

	// 5. Definition: resolve {file: "main.go", line: 9, symbol: "Compute"} -> line 4.
	defRes, err := mgr.Definition(ctx, engine.LocationRequest{
		Workspace: ws,
		File:      "main.go",
		Line:      9,
		Symbol:    "Compute",
	})
	if err != nil {
		t.Fatalf("Definition: %v", err)
	}
	if len(defRes.Hits) == 0 || defRes.Hits[0].File != "main.go" || defRes.Hits[0].Line != 4 {
		t.Fatalf("expected Definition at main.go:4, got %+v", defRes)
	}
	if !strings.Contains(defRes.Hits[0].Snippet, "4: func Compute(n int) int {") {
		t.Fatalf("expected snippet containing Compute declaration, got:\n%s", defRes.Hits[0].Snippet)
	}

	// 6. References: includes declaration + call site inside main().
	refRes, err := mgr.References(ctx, engine.ReferencesRequest{
		Workspace:          ws,
		File:               "main.go",
		Line:               9,
		Symbol:             "Compute",
		IncludeDeclaration: true,
	})
	if err != nil {
		t.Fatalf("References: %v", err)
	}
	if len(refRes.Hits) < 2 {
		t.Fatalf("expected at least 2 references, got %+v", refRes)
	}
	foundMainCall := false
	for _, h := range refRes.Hits {
		if h.Line == 9 && h.EnclosingSymbol == "main" && strings.Contains(h.Snippet, "Compute(21)") {
			foundMainCall = true
		}
	}
	if !foundMainCall {
		t.Fatalf("expected call-site reference at line 9 with EnclosingSymbol='main', got %+v", refRes.Hits)
	}

	// 7. Hover: returns signature & doc comment for Compute.
	hoverRes, err := mgr.Hover(ctx, engine.LocationRequest{
		Workspace: ws,
		File:      "main.go",
		Line:      9,
		Symbol:    "Compute",
	})
	if err != nil {
		t.Fatalf("Hover: %v", err)
	}
	if !strings.Contains(hoverRes.Contents, "func Compute(n int) int") {
		t.Fatalf("expected Hover signature for Compute, got %q", hoverRes.Contents)
	}

	// 8. Symbols: document mode and workspace mode.
	docSyms, err := mgr.Symbols(ctx, engine.SymbolsRequest{
		Workspace:    ws,
		File:         "main.go",
		ContextLines: 1,
	})
	if err != nil {
		t.Fatalf("Symbols(document): %v", err)
	}
	if docSyms.Mode != "document" || docSyms.Source != "lsp" {
		t.Fatalf("unexpected document symbols envelope: %+v", docSyms)
	}
	foundDocCompute := false
	for _, s := range docSyms.Symbols {
		if s.Name == "Compute" && s.Kind == "function" && strings.Contains(s.Snippet, "func Compute") {
			foundDocCompute = true
		}
	}
	if !foundDocCompute {
		t.Fatalf("expected Compute function with snippet in document symbols, got %+v", docSyms.Symbols)
	}

	wsSyms, err := mgr.Symbols(ctx, engine.SymbolsRequest{
		Workspace: ws,
		Query:     "Compute",
	})
	if err != nil {
		t.Fatalf("Symbols(workspace): %v", err)
	}
	if wsSyms.Mode != "workspace" || len(wsSyms.Symbols) == 0 {
		t.Fatalf("expected workspace symbols match for Compute, got %+v", wsSyms)
	}
	foundWSCompute := false
	for _, s := range wsSyms.Symbols {
		if s.Name == "Compute" && s.File == "main.go" && s.Line == 4 && strings.Contains(s.Snippet, "func Compute") {
			foundWSCompute = true
		}
	}
	if !foundWSCompute {
		t.Fatalf("expected Compute in workspace symbols at main.go:4 with snippet, got %+v", wsSyms.Symbols)
	}

	// 9. WorkspaceStatus reports running gopls with gopls_barrier strategy.
	stRes, err := mgr.WorkspaceStatus(ctx, engine.StatusRequest{Workspace: ws})
	if err != nil {
		t.Fatalf("WorkspaceStatus: %v", err)
	}
	foundRunningGopls := false
	for _, s := range stRes.Servers {
		if s.Language == "go" && s.State == "running" && s.SettleStrategy == "gopls_barrier" && s.OpenDocuments >= 1 {
			foundRunningGopls = true
		}
	}
	if !foundRunningGopls {
		t.Fatalf("expected running gopls with gopls_barrier settle strategy, got %+v", stRes.Servers)
	}
}
