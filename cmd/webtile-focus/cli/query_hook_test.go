package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/webtile-oss/focus/internal/config"
	"github.com/webtile-oss/focus/internal/engine"
)

func TestQueryCommandsWithFakeBackend(t *testing.T) {
	ws := t.TempDir()
	fb := &fakeBackend{
		diagRes: &engine.DiagnosticsResult{
			Success:             true,
			Workspace:           ws,
			Status:              engine.StatusFound,
			Mode:                "delta",
			TotalCount:          1,
			FilteredPreExisting: 3,
			Diagnostics: []engine.Diagnostic{
				{
					File:        "main.go",
					Line:        12,
					Column:      5,
					Severity:    "error",
					Code:        "UndeclaredName",
					Message:     "undeclared name: foo",
					ContextLine: "    return foo()",
				},
			},
			Servers: []engine.ServerCheckStatus{{Language: "go", Server: "gopls", Status: engine.StatusFound}},
		},
		defRes: &engine.LocationsResult{
			Success:        true,
			Workspace:      ws,
			ResolvedSymbol: "ServeHTTP",
			ResolvedLine:   42,
			ResolvedColumn: 10,
			Hits: []engine.LocationHit{
				{
					File:            "server.go",
					Line:            18,
					Column:          6,
					EnclosingSymbol: "Server.ServeHTTP",
					Snippet:         "18 | func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {",
				},
			},
			TotalCount: 1,
		},
		refRes: &engine.LocationsResult{
			Success:            true,
			Workspace:          ws,
			ResolvedSymbol:     "ServeHTTP",
			Hits:               []engine.LocationHit{{File: "main.go", Line: 9, Column: 3, EnclosingSymbol: "main"}},
			TotalCount:         5,
			Truncated:          true,
			IndexingIncomplete: true,
		},
		hoverRes: &engine.HoverResult{
			Success:        true,
			Workspace:      ws,
			ResolvedSymbol: "ServeHTTP",
			Contents:       "func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request)",
		},
		symRes: &engine.SymbolsResult{
			Success:    true,
			Workspace:  ws,
			Mode:       "workspace",
			Source:     "hybrid",
			TotalCount: 1,
			Symbols: []engine.SymbolHit{
				{Name: "ServeHTTP", Kind: "method", Container: "Server", File: "server.go", Line: 18},
			},
		},
	}
	withFakeBackend(t, fb)

	// diagnostics (text + repeatable --file + positional file)
	var out, errBuf bytes.Buffer
	code := Execute([]string{
		"diagnostics", "--standalone", "--workspace", ws,
		"--file", "a.go", "--file", "b.go", "c.go",
		"--mode", "delta", "--include-warnings", "--max", "25", "--timeout-ms", "3000",
	}, nil, &out, &errBuf)
	if code != exitOK {
		t.Fatalf("diagnostics = %d (%s)", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "main.go:12:5: error: undeclared name: foo [UndeclaredName]") {
		t.Errorf("diagnostics text missing line: %q", out.String())
	}
	if !strings.Contains(out.String(), "status: found") || !strings.Contains(out.String(), "3 pre-existing filtered") {
		t.Errorf("diagnostics summary missing: %q", out.String())
	}
	if gotFiles := strings.Join(fb.diagReq.Files, ","); gotFiles != "a.go,b.go,c.go" {
		t.Errorf("diagReq.Files = %q, want a.go,b.go,c.go", gotFiles)
	}
	if !fb.diagReq.IncludeWarnings || fb.diagReq.MaxDiagnostics != 25 || fb.diagReq.TimeoutMs != 3000 {
		t.Errorf("unexpected diagReq: %+v", fb.diagReq)
	}

	// diagnostics --json
	out.Reset()
	errBuf.Reset()
	if code := Execute([]string{"diagnostics", "--standalone", "--workspace", ws, "--json"}, nil, &out, &errBuf); code != exitOK {
		t.Fatalf("diagnostics --json = %d (%s)", code, errBuf.String())
	}
	var dr engine.DiagnosticsResult
	if err := json.Unmarshal(out.Bytes(), &dr); err != nil {
		t.Fatalf("decode diagnostics json: %v", err)
	}
	if dr.Status != engine.StatusFound || len(dr.Diagnostics) != 1 {
		t.Errorf("unexpected diagnostics json: %+v", dr)
	}

	// definition
	out.Reset()
	errBuf.Reset()
	if code := Execute([]string{"definition", "--standalone", "--workspace", ws, "--file", "main.go", "--line", "42", "--symbol", "ServeHTTP"}, nil, &out, &errBuf); code != exitOK {
		t.Fatalf("definition = %d (%s)", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "server.go:18:6 (Server.ServeHTTP)") {
		t.Errorf("unexpected definition output: %q", out.String())
	}

	// references
	out.Reset()
	errBuf.Reset()
	if code := Execute([]string{"references", "--standalone", "--workspace", ws, "--file", "main.go", "--line", "42", "--symbol", "ServeHTTP", "--include-declaration", "--max", "10"}, nil, &out, &errBuf); code != exitOK {
		t.Fatalf("references = %d (%s)", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "main.go:9:3 (main)") || !strings.Contains(out.String(), "still indexing") {
		t.Errorf("unexpected references output: %q", out.String())
	}
	if !fb.refReq.IncludeDeclaration || fb.refReq.MaxResults != 10 {
		t.Errorf("unexpected refReq: %+v", fb.refReq)
	}

	// hover
	out.Reset()
	errBuf.Reset()
	if code := Execute([]string{"hover", "--standalone", "--workspace", ws, "--file", "main.go", "--line", "42", "--symbol", "ServeHTTP"}, nil, &out, &errBuf); code != exitOK {
		t.Fatalf("hover = %d (%s)", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "func (s *Server) ServeHTTP") {
		t.Errorf("unexpected hover output: %q", out.String())
	}

	// symbols (--query)
	out.Reset()
	errBuf.Reset()
	if code := Execute([]string{"symbols", "--standalone", "--workspace", ws, "--query", "ServeHTTP"}, nil, &out, &errBuf); code != exitOK {
		t.Fatalf("symbols = %d (%s)", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "server.go:18: method ServeHTTP (in Server)") {
		t.Errorf("unexpected symbols output: %q", out.String())
	}

	// Validation errors -> exitUsage (2)
	invalidCases := [][]string{
		{"diagnostics", "--mode", "bogus"},
		{"definition", "--file", "main.go", "--line", "0", "--symbol", "X"},
		{"definition", "--file", "main.go", "--line", "1"},
		{"references", "--line", "1", "--symbol", "X"},
		{"hover", "--file", "main.go", "--line", "1"},
		{"symbols"},
		{"symbols", "--file", "a.go", "--query", "Foo"},
	}
	for _, args := range invalidCases {
		out.Reset()
		errBuf.Reset()
		if code := Execute(args, nil, &out, &errBuf); code != exitUsage {
			t.Errorf("Execute(%v) = %d, want %d (stderr=%q)", args, code, exitUsage, errBuf.String())
		}
	}
}

func TestHookPrePostFoundCleanUnknownAndNeverBlocks(t *testing.T) {
	ws := t.TempDir()
	fb := &fakeBackend{}
	withFakeBackend(t, fb)

	// 1. PreToolUse inferred from Claude Code stdin JSON (no --phase flag needed) -> CaptureBaseline=true, outputs {}.
	prePayload := fmt.Sprintf(`{"hook_event_name":"PreToolUse","cwd":%q,"tool_name":"Edit","tool_input":{"file_path":%q}}`, ws, filepath.Join(ws, "main.go"))
	var out, errBuf bytes.Buffer
	code := Execute([]string{"hook", "--standalone"}, strings.NewReader(prePayload), &out, &errBuf)
	if code != exitOK {
		t.Fatalf("hook pre (inferred) = %d (%s)", code, errBuf.String())
	}
	if strings.TrimSpace(out.String()) != "{}" {
		t.Errorf("hook pre stdout = %q, want {}", out.String())
	}
	if !fb.diagReq.CaptureBaseline || fb.diagReq.Workspace != ws {
		t.Errorf("hook pre diagReq = %+v, want CaptureBaseline=true Workspace=%q", fb.diagReq, ws)
	}
	if len(fb.diagReq.Files) != 1 || fb.diagReq.Files[0] != filepath.Join(ws, "main.go") {
		t.Errorf("hook pre files = %v", fb.diagReq.Files)
	}

	// Explicit --phase pre with malformed stdin JSON degrades gracefully without failing.
	out.Reset()
	errBuf.Reset()
	if code := Execute([]string{"hook", "--standalone", "--phase", "pre", "--workspace", ws}, strings.NewReader("{not-json"), &out, &errBuf); code != exitOK {
		t.Fatalf("hook pre with malformed stdin = %d (%s)", code, errBuf.String())
	}

	// 2. PostToolUse StatusFound -> additionalContext JSON, NEVER decision: "block", capped at <= 20 lines.
	manyDiags := make([]engine.Diagnostic, 0, 25)
	for i := 1; i <= 25; i++ {
		manyDiags = append(manyDiags, engine.Diagnostic{
			File:        "main.go",
			Line:        i,
			Column:      3,
			Severity:    "error",
			Code:        "TypeMismatch",
			Message:     fmt.Sprintf("cannot use %d as string", i),
			ContextLine: fmt.Sprintf("var s string = %d", i),
		})
	}
	fb.diagRes = &engine.DiagnosticsResult{
		Success:     true,
		Workspace:   ws,
		Status:      engine.StatusFound,
		Mode:        "delta",
		Diagnostics: manyDiags,
		TotalCount:  len(manyDiags),
	}

	postPayload := fmt.Sprintf(`{"hook_event_name":"PostToolUse","cwd":%q,"tool_name":"Edit","tool_input":{"file_path":"main.go"}}`, ws)
	out.Reset()
	errBuf.Reset()
	code = Execute([]string{"hook", "--standalone", "--harness", "claude", "--phase", "post"}, strings.NewReader(postPayload), &out, &errBuf)
	if code != exitOK {
		t.Fatalf("hook post found = %d (%s)", code, errBuf.String())
	}
	rawOut := out.String()
	if strings.Contains(rawOut, `"decision"`) || strings.Contains(rawOut, `"block"`) {
		t.Fatalf("hook output MUST NEVER contain decision/block: %s", rawOut)
	}
	var claudeEnv hookSpecificOutputEnvelope
	if err := json.Unmarshal(out.Bytes(), &claudeEnv); err != nil {
		t.Fatalf("decode claude hook output: %v (%s)", err, rawOut)
	}
	ctxText := claudeEnv.HookSpecificOutput.AdditionalContext
	if claudeEnv.HookSpecificOutput.HookEventName != "PostToolUse" {
		t.Errorf("hookEventName = %q, want PostToolUse", claudeEnv.HookSpecificOutput.HookEventName)
	}
	if !strings.Contains(ctxText, "main.go:1:3: error: cannot use 1 as string [TypeMismatch]") {
		t.Errorf("additionalContext missing diagnostic line: %q", ctxText)
	}
	if !strings.Contains(ctxText, "> var s string = 1") {
		t.Errorf("additionalContext missing offending context line: %q", ctxText)
	}
	lines := strings.Split(ctxText, "\n")
	if len(lines) > hookMaxOutputLines {
		t.Errorf("additionalContext has %d lines, want <= %d:\n%s", len(lines), hookMaxOutputLines, ctxText)
	}
	if !strings.Contains(ctxText, "more diagnostics") {
		t.Errorf("expected truncation summary in additionalContext: %q", ctxText)
	}

	// Check pi and generic harness formats as well.
	out.Reset()
	errBuf.Reset()
	if code := Execute([]string{"hook", "--standalone", "--harness", "pi", "--phase", "post"}, strings.NewReader(""), &out, &errBuf); code != exitOK {
		t.Fatalf("hook pi = %d (%s)", code, errBuf.String())
	}
	var piEnv hookAdditionalContextEnvelope
	if err := json.Unmarshal(out.Bytes(), &piEnv); err != nil {
		t.Fatalf("decode pi hook output: %v (%s)", err, out.String())
	}
	if piEnv.AdditionalContext == "" {
		t.Errorf("pi additionalContext empty")
	}

	out.Reset()
	errBuf.Reset()
	if code := Execute([]string{"hook", "--standalone", "--harness", "generic", "--phase", "post"}, strings.NewReader(""), &out, &errBuf); code != exitOK {
		t.Fatalf("hook generic = %d (%s)", code, errBuf.String())
	}
	if strings.HasPrefix(strings.TrimSpace(out.String()), "{") || !strings.Contains(out.String(), "main.go:1:3:") {
		t.Errorf("generic harness should print plain text, got %q", out.String())
	}

	// 3. StatusClean -> silent exit 0!
	fb.diagRes = &engine.DiagnosticsResult{
		Success:     true,
		Workspace:   ws,
		Status:      engine.StatusClean,
		Mode:        "delta",
		Diagnostics: []engine.Diagnostic{},
		Servers:     []engine.ServerCheckStatus{{Language: "go", Server: "gopls", Status: engine.StatusClean}},
	}
	out.Reset()
	errBuf.Reset()
	if code := Execute([]string{"hook", "--standalone", "--phase", "post"}, strings.NewReader(""), &out, &errBuf); code != exitOK {
		t.Fatalf("hook clean = %d (%s)", code, errBuf.String())
	}
	if out.Len() != 0 {
		t.Errorf("hook clean must be silent, got %q", out.String())
	}

	// 4. StatusUnknown -> concise unknown/timeout notice (never silent/clean!).
	fb.diagRes = &engine.DiagnosticsResult{
		Success:     true,
		Workspace:   ws,
		Status:      engine.StatusUnknown,
		Mode:        "delta",
		Diagnostics: []engine.Diagnostic{},
		Servers: []engine.ServerCheckStatus{
			{Language: "go", Server: "gopls", Status: engine.StatusUnknown, Reason: "settle timed out"},
		},
	}
	out.Reset()
	errBuf.Reset()
	if code := Execute([]string{"hook", "--standalone", "--phase", "post"}, strings.NewReader(""), &out, &errBuf); code != exitOK {
		t.Fatalf("hook unknown = %d (%s)", code, errBuf.String())
	}
	var unkEnv hookSpecificOutputEnvelope
	if err := json.Unmarshal(out.Bytes(), &unkEnv); err != nil {
		t.Fatalf("decode unknown hook output: %v (%s)", err, out.String())
	}
	if !strings.Contains(unkEnv.HookSpecificOutput.AdditionalContext, "unknown") ||
		!strings.Contains(unkEnv.HookSpecificOutput.AdditionalContext, "settle timed out") {
		t.Errorf("unexpected unknown notice: %q", unkEnv.HookSpecificOutput.AdditionalContext)
	}
}

func TestLiveGoplsCLISmoke(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping live gopls integration test in -short mode")
	}
	if _, err := exec.LookPath("gopls"); err != nil {
		t.Skip("gopls not on PATH; skipping live CLI smoke test")
	}
	isolatePaths(t)

	ws := t.TempDir()
	trustFile := filepath.Join(t.TempDir(), "trust.json")
	if err := os.WriteFile(filepath.Join(ws, "go.mod"), []byte("module example.com/clismoke\n\ngo 1.24\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	calcSrc := `package main

// Add returns the sum of two integers.
func Add(a, b int) int {
	return a + b
}
`
	mainSrc := `package main

import "fmt"

func main() {
	fmt.Println(Add(2, 3))
}
`
	if err := os.WriteFile(filepath.Join(ws, "calc.go"), []byte(calcSrc), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "main.go"), []byte(mainSrc), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. diagnostics clean
	var out, errBuf bytes.Buffer
	code := Execute([]string{
		"diagnostics", "--standalone",
		"--workspace", ws,
		"--trust-file", trustFile,
		"--timeout-ms", "15000",
		"--json",
	}, nil, &out, &errBuf)
	if code != exitOK {
		t.Fatalf("live diagnostics = %d (stderr=%s)", code, errBuf.String())
	}
	var diagRes engine.DiagnosticsResult
	if err := json.Unmarshal(out.Bytes(), &diagRes); err != nil {
		t.Fatalf("decode live diagnostics: %v (%s)", err, out.String())
	}
	if diagRes.Status != engine.StatusClean {
		t.Fatalf("expected clean diagnostics, got %+v", diagRes)
	}

	// 2. definition on Add in main.go line 6 -> calc.go line 4
	out.Reset()
	errBuf.Reset()
	code = Execute([]string{
		"definition", "--standalone",
		"--workspace", ws,
		"--trust-file", trustFile,
		"--file", "main.go",
		"--line", "6",
		"--symbol", "Add",
		"--timeout-ms", "15000",
		"--json",
	}, nil, &out, &errBuf)
	if code != exitOK {
		t.Fatalf("live definition = %d (stderr=%s)", code, errBuf.String())
	}
	var defRes engine.LocationsResult
	if err := json.Unmarshal(out.Bytes(), &defRes); err != nil {
		t.Fatalf("decode live definition: %v (%s)", err, out.String())
	}
	if len(defRes.Hits) == 0 || !strings.HasSuffix(defRes.Hits[0].File, "calc.go") || defRes.Hits[0].Line != 4 {
		t.Fatalf("unexpected definition hits: %+v", defRes)
	}

	// 3. hover on Add
	out.Reset()
	errBuf.Reset()
	code = Execute([]string{
		"hover", "--standalone",
		"--workspace", ws,
		"--trust-file", trustFile,
		"--file", "main.go",
		"--line", "6",
		"--symbol", "Add",
		"--timeout-ms", "15000",
		"--json",
	}, nil, &out, &errBuf)
	if code != exitOK {
		t.Fatalf("live hover = %d (stderr=%s)", code, errBuf.String())
	}
	var hoverRes engine.HoverResult
	if err := json.Unmarshal(out.Bytes(), &hoverRes); err != nil {
		t.Fatalf("decode live hover: %v (%s)", err, out.String())
	}
	if !strings.Contains(hoverRes.Contents, "func Add(a int, b int) int") && !strings.Contains(hoverRes.Contents, "func Add(a, b int) int") {
		t.Errorf("unexpected hover contents: %q", hoverRes.Contents)
	}

	// 3b. references on Add in calc.go line 4 -> finds main.go line 6
	out.Reset()
	errBuf.Reset()
	code = Execute([]string{
		"references", "--standalone",
		"--workspace", ws,
		"--trust-file", trustFile,
		"--file", "calc.go",
		"--line", "4",
		"--symbol", "Add",
		"--timeout-ms", "15000",
		"--json",
	}, nil, &out, &errBuf)
	if code != exitOK {
		t.Fatalf("live references = %d (stderr=%s)", code, errBuf.String())
	}
	var refRes engine.LocationsResult
	if err := json.Unmarshal(out.Bytes(), &refRes); err != nil {
		t.Fatalf("decode live references: %v (%s)", err, out.String())
	}
	foundMainRef := false
	for _, h := range refRes.Hits {
		if strings.HasSuffix(h.File, "main.go") && h.Line == 6 {
			foundMainRef = true
			break
		}
	}
	if !foundMainRef {
		t.Errorf("expected reference to Add at main.go:6, got %+v", refRes.Hits)
	}

	// 4. symbols --file calc.go
	out.Reset()
	errBuf.Reset()
	code = Execute([]string{
		"symbols", "--standalone",
		"--workspace", ws,
		"--trust-file", trustFile,
		"--file", "calc.go",
		"--timeout-ms", "15000",
		"--json",
	}, nil, &out, &errBuf)
	if code != exitOK {
		t.Fatalf("live symbols = %d (stderr=%s)", code, errBuf.String())
	}
	var symRes engine.SymbolsResult
	if err := json.Unmarshal(out.Bytes(), &symRes); err != nil {
		t.Fatalf("decode live symbols: %v (%s)", err, out.String())
	}
	foundAdd := false
	for _, s := range symRes.Symbols {
		if s.Name == "Add" {
			foundAdd = true
			break
		}
	}
	if !foundAdd {
		t.Errorf("expected Add in calc.go symbols: %+v", symRes.Symbols)
	}
}

func TestHookPayloadStringEncodedToolInputFilesAndEdits(t *testing.T) {
	raw := `{
		"event": "tool.execute.after",
		"workingDirectory": "/repo/app",
		"toolName": "apply_patch",
		"files": ["top.go", "  dup.go  "],
		"tool_input": "{\"file_path\":\"from-json-str.go\",\"files\":\"single-file.go\",\"edits\":[{\"path\":\"edit1.go\"},{\"targetFile\":\"edit2.go\"},{\"file\":\"dup.go\"}]}"
	}`
	p, err := readHookPayload(strings.NewReader(raw))
	if err != nil {
		t.Fatalf("readHookPayload: %v", err)
	}
	if p.Phase != "post" {
		t.Errorf("Phase = %q, want post", p.Phase)
	}
	if p.Workspace != "/repo/app" {
		t.Errorf("Workspace = %q, want /repo/app", p.Workspace)
	}
	if p.ToolName != "apply_patch" {
		t.Errorf("ToolName = %q, want apply_patch", p.ToolName)
	}
	wantFiles := []string{"top.go", "dup.go", "from-json-str.go", "single-file.go", "edit1.go", "edit2.go"}
	if strings.Join(p.Files, ",") != strings.Join(wantFiles, ",") {
		t.Fatalf("Files = %v, want %v", p.Files, wantFiles)
	}

	// Non-JSON string tool_input must be ignored gracefully while still collecting top-level fields.
	nonJSONInput := `{"hook_event_name":"PreToolUse","cwd":"/repo/app","files":"only.go","tool_input":"not-json"}`
	p2, err := readHookPayload(strings.NewReader(nonJSONInput))
	if err != nil {
		t.Fatalf("readHookPayload non-json tool_input: %v", err)
	}
	if p2.Phase != "pre" || len(p2.Files) != 1 || p2.Files[0] != "only.go" {
		t.Fatalf("unexpected payload: %+v", p2)
	}
}

func TestQueryJSONNormalizesNilSlicesAndHoverNilResult(t *testing.T) {
	ws := t.TempDir()
	fb := &fakeBackend{
		diagRes:   &engine.DiagnosticsResult{Success: true, Workspace: ws, Status: engine.StatusClean},
		defRes:    &engine.LocationsResult{Success: true, Workspace: ws},
		refRes:    &engine.LocationsResult{Success: true, Workspace: ws},
		symRes:    &engine.SymbolsResult{Success: true, Workspace: ws, Mode: "workspace"},
		statusRes: &engine.StatusResult{Success: true, Workspace: ws},
	}
	withFakeBackend(t, fb)

	checks := []struct {
		name string
		args []string
		want []string
	}{
		{
			name: "diagnostics --json normalizes nil slices",
			args: []string{"diagnostics", "--standalone", "--workspace", ws, "--json"},
			want: []string{`"diagnostics": []`, `"servers": []`},
		},
		{
			name: "definition --json normalizes nil hits",
			args: []string{"definition", "--standalone", "--workspace", ws, "--file", "a.go", "--line", "1", "--symbol", "Foo", "--json"},
			want: []string{`"hits": []`},
		},
		{
			name: "references --json normalizes nil hits",
			args: []string{"references", "--standalone", "--workspace", ws, "--file", "a.go", "--line", "1", "--symbol", "Foo", "--json"},
			want: []string{`"hits": []`},
		},
		{
			name: "symbols --json normalizes nil symbols",
			args: []string{"symbols", "--standalone", "--workspace", ws, "--query", "Foo", "--json"},
			want: []string{`"symbols": []`},
		},
		{
			name: "status --json normalizes nil slices",
			args: []string{"status", "--standalone", "--workspace", ws, "--json"},
			want: []string{`"servers": []`, `"availableLanguages": []`},
		},
	}
	for _, tc := range checks {
		t.Run(tc.name, func(t *testing.T) {
			var out, errBuf bytes.Buffer
			if code := Execute(tc.args, nil, &out, &errBuf); code != exitOK {
				t.Fatalf("Execute(%v) = %d (stderr=%s)", tc.args, code, errBuf.String())
			}
			for _, w := range tc.want {
				if !strings.Contains(out.String(), w) {
					t.Errorf("JSON output missing %q:\n%s", w, out.String())
				}
			}
		})
	}

	t.Run("hover handles nil HoverResult without panic", func(t *testing.T) {
		origLocal := newLocalBackend
		newLocalBackend = func(_ config.Config, _ *slog.Logger, _ bool) (engine.Backend, func() error, error) {
			return nilHoverBackend{fb}, func() error { return nil }, nil
		}
		t.Cleanup(func() { newLocalBackend = origLocal })

		var out, errBuf bytes.Buffer
		code := executeHover(t.Context(), []string{"--standalone", "--workspace", ws, "--file", "a.go", "--line", "1", "--symbol", "Foo"}, func(string) string { return "" }, &out, &errBuf)
		if code != exitOK {
			t.Fatalf("executeHover nil res = %d (stderr=%s)", code, errBuf.String())
		}
		if !strings.Contains(out.String(), "no hover information") {
			t.Errorf("stdout = %q, want no hover information", out.String())
		}
	})
}

type nilHoverBackend struct {
	*fakeBackend
}

func (nilHoverBackend) Hover(_ context.Context, _ engine.LocationRequest) (*engine.HoverResult, error) {
	return nil, nil
}

// TestHookAgyTwoStagePostToPreInvocation verifies the full Antigravity hook lifecycle (FLT-018):
// PostToolUse stages delta diagnostics and emits {} without clobbering tool output; PreInvocation
// drains and injects them via injectSteps without connecting to the daemon or LSPs.
func TestHookAgyTwoStagePostToPreInvocation(t *testing.T) {
	ws := t.TempDir()
	rtDir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", rtDir)

	fb := &fakeBackend{
		diagRes: &engine.DiagnosticsResult{
			Success:   true,
			Workspace: ws,
			Status:    engine.StatusFound,
			Mode:      "delta",
			Diagnostics: []engine.Diagnostic{{
				File:        "main.go",
				Line:        9,
				Column:      4,
				Severity:    "error",
				Code:        "UndeclaredName",
				Message:     "undeclared name: broken",
				ContextLine: "    return broken",
			}},
			TotalCount: 1,
		},
	}
	withFakeBackend(t, fb)

	convID := "conv-agy-focus-123"
	// 1. PostToolUse without conversationId skips backend and returns {}.
	var out, errBuf bytes.Buffer
	code := Execute(
		[]string{"hook", "--standalone", "--harness", "agy", "--phase", "post"},
		strings.NewReader(fmt.Sprintf(`{"hookEventName":"PostToolUse","cwd":%q,"toolCall":{"name":"edit_file","args":{"Path":"main.go"}}}`, ws)),
		&out, &errBuf,
	)
	if code != exitOK || strings.TrimSpace(out.String()) != "{}" {
		t.Fatalf("post without convID = (%d, %q, %q), want (0, {}, '')", code, out.String(), errBuf.String())
	}
	if fb.diagReq.Workspace != "" {
		t.Fatalf("expected 0 backend calls without conversationId, got %+v", fb.diagReq)
	}

	// 2. PostToolUse with conversationId computes delta diagnostics, stages them, and returns {}.
	out.Reset()
	errBuf.Reset()
	postIn := fmt.Sprintf(`{"conversationId":%q,"hookEventName":"PostToolUse","cwd":%q,"toolCall":{"name":"edit_file","args":{"Path":"main.go"}}}`, convID, ws)
	code = Execute([]string{"hook", "--standalone", "--harness", "agy", "--phase", "post"}, strings.NewReader(postIn), &out, &errBuf)
	if code != exitOK || strings.TrimSpace(out.String()) != "{}" {
		t.Fatalf("post with convID = (%d, %q, %q), want (0, {}, '')", code, out.String(), errBuf.String())
	}

	// 3. PreInvocation drains staged diagnostics WITHOUT calling the backend (even with a failing backend factory).
	origLocal := newLocalBackend
	newLocalBackend = func(_ config.Config, _ *slog.Logger, _ bool) (engine.Backend, func() error, error) {
		t.Fatal("PreInvocation must not connect to backend/LSP")
		return nil, nil, nil
	}
	t.Cleanup(func() { newLocalBackend = origLocal })

	out.Reset()
	errBuf.Reset()
	preInvokeIn := fmt.Sprintf(`{"conversationId":%q,"hookEventName":"PreInvocation","invocationNum":2}`, convID)
	code = Execute([]string{"hook", "--standalone", "--harness", "agy", "--phase", "pre-invoke"}, strings.NewReader(preInvokeIn), &out, &errBuf)
	if code != exitOK {
		t.Fatalf("pre-invoke = %d (%s)", code, errBuf.String())
	}
	var env agyPreInvocationEnvelope
	if err := json.Unmarshal(out.Bytes(), &env); err != nil {
		t.Fatalf("decode PreInvocation output: %v (%q)", err, out.String())
	}
	if len(env.InjectSteps) != 1 || !strings.Contains(env.InjectSteps[0].SystemMessage.SystemMessage, "undeclared name: broken") {
		t.Fatalf("unexpected PreInvocation injectSteps: %+v", env)
	}

	// 4. Subsequent PreInvocation is drained and returns {} immediately.
	out.Reset()
	errBuf.Reset()
	code = Execute([]string{"hook", "--standalone", "--harness", "agy", "--phase", "pre-invoke"}, strings.NewReader(preInvokeIn), &out, &errBuf)
	if code != exitOK || strings.TrimSpace(out.String()) != "{}" {
		t.Fatalf("second pre-invoke = (%d, %q), want (0, {})", code, out.String())
	}
}
