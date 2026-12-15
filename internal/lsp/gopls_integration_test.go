package lsp

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/webtile-oss/focus/internal/config"
)

func TestGoplsIntegration(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping live gopls integration test in -short mode")
	}
	goplsPath, err := exec.LookPath("gopls")
	if err != nil {
		t.Skip("gopls not installed on PATH; skipping real gopls integration test")
	}

	ws := t.TempDir()
	goMod := "module example.com/focustest\n\ngo 1.22\n"
	if err := os.WriteFile(filepath.Join(ws, "go.mod"), []byte(goMod), 0o600); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}

	brokenMain := `package main

// Compute doubles n.
func Compute(n int) int {
	return n * 2
}

func main() {
	var result int = "wrong-type"
	_ = Compute(result)
}
`
	mainPath := filepath.Join(ws, "main.go")
	if err := os.WriteFile(mainPath, []byte(brokenMain), 0o600); err != nil {
		t.Fatalf("write broken main.go: %v", err)
	}

	goSpec, ok := SpecForLanguage("go")
	if !ok {
		t.Fatal("missing go spec in registry")
	}
	resolved, err := ResolveBinary(t.Context(), goSpec, ws, false, "", func(bin string) (string, error) {
		if bin == "gopls" {
			return goplsPath, nil
		}
		return "", exec.ErrNotFound
	})
	if err != nil {
		t.Fatalf("ResolveBinary(t.Context(), go) failed: %v", err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	cfg := config.Default()
	cfg.SettleTimeout = 15 * time.Second
	cfg.RequestTimeout = 15 * time.Second

	client, err := StartClient(ctx, resolved, ws, cfg)
	if err != nil {
		t.Fatalf("StartClient(gopls) failed: %v", err)
	}
	defer func() {
		shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shutCancel()
		if shutErr := client.Shutdown(shutCtx); shutErr != nil {
			t.Errorf("Shutdown(gopls) error: %v", shutErr)
		}
	}()

	if client.SettleStrategy() != SettleGoplsBarrier {
		t.Fatalf("expected gopls settle strategy %q, got %q", SettleGoplsBarrier, client.SettleStrategy())
	}

	// 1. Verify CheckDiagnostics detects the real type error.
	outcome, err := client.CheckDiagnostics(ctx, []string{mainPath}, 15*time.Second)
	if err != nil {
		t.Fatalf("CheckDiagnostics(broken) error: %v", err)
	}
	if outcome.Status != StatusFound || len(outcome.Diagnostics) == 0 {
		t.Fatalf("expected StatusFound with type error, got status=%q count=%d reason=%q", outcome.Status, len(outcome.Diagnostics), outcome.Reason)
	}
	foundTypeErr := false
	for _, d := range outcome.Diagnostics {
		if d.Severity == "error" && strings.Contains(strings.ToLower(d.Message), "cannot use") {
			foundTypeErr = true
			break
		}
	}
	if !foundTypeErr {
		t.Fatalf("expected type mismatch error in diagnostics, got %+v", outcome.Diagnostics)
	}

	// 2. Fix the file on disk and verify SyncDocument + CheckDiagnostics settles to StatusClean.
	fixedMain := `package main

// Compute doubles n.
func Compute(n int) int {
	return n * 2
}

func main() {
	var result int = 21
	_ = Compute(result)
}
`
	if err := os.WriteFile(mainPath, []byte(fixedMain), 0o600); err != nil {
		t.Fatalf("write fixed main.go: %v", err)
	}

	_, ver, _, changed, err := client.SyncDocument(ctx, mainPath)
	if err != nil {
		t.Fatalf("SyncDocument(fixed) error: %v", err)
	}
	if !changed || ver != 2 {
		t.Fatalf("expected changed=true ver=2 after disk edit, got changed=%v ver=%d", changed, ver)
	}

	cleanOutcome, err := client.CheckDiagnostics(ctx, []string{mainPath}, 15*time.Second)
	if err != nil {
		t.Fatalf("CheckDiagnostics(fixed) error: %v", err)
	}
	if cleanOutcome.Status != StatusClean || len(cleanOutcome.Diagnostics) != 0 {
		t.Fatalf("expected StatusClean after fix, got status=%q diags=%+v reason=%q", cleanOutcome.Status, cleanOutcome.Diagnostics, cleanOutcome.Reason)
	}

	// Locate "Compute" on the call site line (`\t_ = Compute(result)`, 0-based line 9).
	lines := strings.Split(fixedMain, "\n")
	callLineIdx := 9
	u16Col, _, ok := FindSymbolUTF16Column(lines[callLineIdx], "Compute")
	if !ok {
		t.Fatalf("could not find Compute in line %q", lines[callLineIdx])
	}
	callPos := Position{Line: callLineIdx, Character: u16Col}

	// 3. Definition jumps from call site (line 9) to declaration (line 3).
	defs, err := client.Definition(ctx, mainPath, callPos)
	if err != nil {
		t.Fatalf("Definition error: %v", err)
	}
	if len(defs) == 0 || defs[0].Range.Start.Line != 3 {
		t.Fatalf("expected Definition at 0-based line 3, got %+v", defs)
	}

	// 4. References includes both declaration and call site.
	refs, err := client.References(ctx, mainPath, callPos, true)
	if err != nil {
		t.Fatalf("References error: %v", err)
	}
	if len(refs) < 2 {
		t.Fatalf("expected at least 2 references (decl + call), got %+v", refs)
	}

	// 5. Hover returns signature and doc comment for Compute.
	hover, err := client.Hover(ctx, mainPath, callPos)
	if err != nil {
		t.Fatalf("Hover error: %v", err)
	}
	if hover == nil || !strings.Contains(hover.Text(), "func Compute(n int) int") {
		t.Fatalf("expected Hover containing 'func Compute(n int) int', got %q", hover.Text())
	}

	// 6. DocumentSymbols lists Compute and main.
	syms, err := client.DocumentSymbols(ctx, mainPath)
	if err != nil {
		t.Fatalf("DocumentSymbols error: %v", err)
	}
	foundCompute, foundMain := false, false
	for _, s := range syms {
		if s.Name == "Compute" && s.Kind == SymbolKindFunction {
			foundCompute = true
		}
		if s.Name == "main" && s.Kind == SymbolKindFunction {
			foundMain = true
		}
	}
	if !foundCompute || !foundMain {
		t.Fatalf("expected Compute and main in DocumentSymbols, got %+v", syms)
	}
}
