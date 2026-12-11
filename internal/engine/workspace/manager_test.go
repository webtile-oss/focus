package workspace

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/webtile-oss/focus/internal/config"
	"github.com/webtile-oss/focus/internal/engine"
	"github.com/webtile-oss/focus/internal/ferr"
	"github.com/webtile-oss/focus/internal/lsp"
	"github.com/webtile-oss/focus/internal/symsearch"
	"github.com/webtile-oss/focus/internal/trust"
)

type testPipeRWC struct {
	r      *io.PipeReader
	w      *io.PipeWriter
	onDone func()
}

func (p *testPipeRWC) Read(b []byte) (int, error)  { return p.r.Read(b) }
func (p *testPipeRWC) Write(b []byte) (int, error) { return p.w.Write(b) }
func (p *testPipeRWC) Close() error {
	_ = p.w.Close()
	err := p.r.Close()
	if p.onDone != nil {
		p.onDone()
	}
	return err
}

type rpcEnvelope struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcReply struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *lsp.RPCError   `json:"error,omitempty"`
}

type rpcNotify struct {
	JSONRPC string `json:"jsonrpc"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type fakeLSP struct {
	r       *io.PipeReader
	w       *io.PipeWriter
	writeMu sync.Mutex

	mu            sync.Mutex
	serverName    string
	caps          lsp.ServerCapabilities
	docs          map[string]string
	shutdownCount atomic.Int32

	onPull        func(uri, text string) (lsp.DocumentDiagnosticReport, *lsp.RPCError, time.Duration)
	onDefinition  func(lsp.TextDocumentPositionParams) any
	onReferences  func(lsp.ReferenceParams) any
	onHover       func(lsp.TextDocumentPositionParams) any
	onDocSymbols  func(lsp.DocumentSymbolParams) any
	onWorkSymbols func(lsp.WorkspaceSymbolParams) any

	done chan struct{}
}

func newFakeLSPClient(
	ctx context.Context,
	t *testing.T,
	ws string,
	spec lsp.ServerSpec,
	resolved lsp.ResolvedServer,
	cfg config.Config,
	configure func(*fakeLSP),
) (*lsp.Client, *fakeLSP, error) {
	t.Helper()

	clientR, serverW := io.Pipe()
	serverR, clientW := io.Pipe()

	srv := &fakeLSP{
		r:          serverR,
		w:          serverW,
		serverName: resolved.Name,
		caps: lsp.ServerCapabilities{
			DiagnosticProvider: json.RawMessage("true"),
			DefinitionProvider: json.RawMessage("true"),
			ReferencesProvider: json.RawMessage("true"),
			HoverProvider:      json.RawMessage("true"),
		},
		docs: make(map[string]string),
		done: make(chan struct{}),
	}
	if configure != nil {
		configure(srv)
	}
	go srv.serve()

	rwc := &testPipeRWC{
		r: clientR,
		w: clientW,
		onDone: func() {
			_ = serverW.Close()
			_ = serverR.Close()
		},
	}

	client, err := lsp.NewClientFromStreams(ctx, rwc, lsp.ClientOptions{
		Workspace:  ws,
		Language:   spec.Language,
		ServerName: srv.serverName,
		Settle:     lsp.SettlePull,
		Config:     cfg,
	})
	if err != nil {
		_ = rwc.Close()
		<-srv.done
		return nil, nil, err
	}
	t.Cleanup(func() {
		shutCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		_ = client.Shutdown(shutCtx)
		_ = serverW.Close()
		_ = serverR.Close()
		<-srv.done
	})
	return client, srv, nil
}

func (s *fakeLSP) sendNotify(method string, params any) {
	body, err := json.Marshal(rpcNotify{JSONRPC: "2.0", Method: method, Params: params})
	if err != nil {
		return
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_ = lsp.WriteFrame(s.w, body)
}

func (s *fakeLSP) sendReply(id json.RawMessage, result any, rpcErr *lsp.RPCError) {
	out := rpcReply{JSONRPC: "2.0", ID: id}
	switch {
	case rpcErr != nil:
		out.Error = rpcErr
	case result == nil:
		out.Result = json.RawMessage("null")
	default:
		raw, _ := json.Marshal(result)
		out.Result = raw
	}
	body, _ := json.Marshal(out)
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_ = lsp.WriteFrame(s.w, body)
}

func (s *fakeLSP) serve() {
	defer close(s.done)
	br := bufio.NewReader(s.r)
	for {
		body, err := lsp.ReadFrame(br)
		if err != nil {
			return
		}
		var msg rpcEnvelope
		if err := json.Unmarshal(body, &msg); err != nil {
			continue
		}
		switch msg.Method {
		case "initialize":
			s.mu.Lock()
			caps := s.caps
			name := s.serverName
			s.mu.Unlock()
			s.sendReply(msg.ID, lsp.InitializeResult{
				Capabilities: caps,
				ServerInfo:   &lsp.ServerInfo{Name: name, Version: "0.1-test"},
			}, nil)

		case "initialized":

		case "textDocument/didOpen":
			var p lsp.DidOpenTextDocumentParams
			_ = json.Unmarshal(msg.Params, &p)
			s.mu.Lock()
			s.docs[p.TextDocument.URI] = p.TextDocument.Text
			s.mu.Unlock()

		case "textDocument/didChange":
			var p lsp.DidChangeTextDocumentParams
			_ = json.Unmarshal(msg.Params, &p)
			if len(p.ContentChanges) > 0 {
				s.mu.Lock()
				s.docs[p.TextDocument.URI] = p.ContentChanges[len(p.ContentChanges)-1].Text
				s.mu.Unlock()
			}

		case "textDocument/didClose":
			var p lsp.DidCloseTextDocumentParams
			_ = json.Unmarshal(msg.Params, &p)
			s.mu.Lock()
			delete(s.docs, p.TextDocument.URI)
			s.mu.Unlock()

		case "textDocument/diagnostic":
			var p lsp.DocumentDiagnosticParams
			_ = json.Unmarshal(msg.Params, &p)
			s.mu.Lock()
			fn := s.onPull
			txt := s.docs[p.TextDocument.URI]
			s.mu.Unlock()
			go func(id json.RawMessage, uri, text string) {
				if fn == nil {
					s.sendReply(id, lsp.DocumentDiagnosticReport{Kind: lsp.DiagnosticReportKindFull}, nil)
					return
				}
				rep, rpcErr, delay := fn(uri, text)
				if delay > 0 {
					timer := time.NewTimer(delay)
					select {
					case <-timer.C:
					case <-s.done:
						timer.Stop()
						return
					}
				}
				s.sendReply(id, rep, rpcErr)
			}(append(json.RawMessage(nil), msg.ID...), p.TextDocument.URI, txt)

		case "textDocument/definition":
			var p lsp.TextDocumentPositionParams
			_ = json.Unmarshal(msg.Params, &p)
			s.mu.Lock()
			fn := s.onDefinition
			s.mu.Unlock()
			if fn == nil {
				s.sendReply(msg.ID, nil, nil)
			} else {
				s.sendReply(msg.ID, fn(p), nil)
			}

		case "textDocument/references":
			var p lsp.ReferenceParams
			_ = json.Unmarshal(msg.Params, &p)
			s.mu.Lock()
			fn := s.onReferences
			s.mu.Unlock()
			if fn == nil {
				s.sendReply(msg.ID, nil, nil)
			} else {
				s.sendReply(msg.ID, fn(p), nil)
			}

		case "textDocument/hover":
			var p lsp.TextDocumentPositionParams
			_ = json.Unmarshal(msg.Params, &p)
			s.mu.Lock()
			fn := s.onHover
			s.mu.Unlock()
			if fn == nil {
				s.sendReply(msg.ID, nil, nil)
			} else {
				s.sendReply(msg.ID, fn(p), nil)
			}

		case "textDocument/documentSymbol":
			var p lsp.DocumentSymbolParams
			_ = json.Unmarshal(msg.Params, &p)
			s.mu.Lock()
			fn := s.onDocSymbols
			s.mu.Unlock()
			if fn == nil {
				s.sendReply(msg.ID, nil, nil)
			} else {
				s.sendReply(msg.ID, fn(p), nil)
			}

		case "workspace/symbol":
			var p lsp.WorkspaceSymbolParams
			_ = json.Unmarshal(msg.Params, &p)
			s.mu.Lock()
			fn := s.onWorkSymbols
			s.mu.Unlock()
			if fn == nil {
				s.sendReply(msg.ID, nil, nil)
			} else {
				s.sendReply(msg.ID, fn(p), nil)
			}

		case "shutdown":
			s.shutdownCount.Add(1)
			s.sendReply(msg.ID, nil, nil)

		case "exit":
			return
		}
	}
}

func testLookPathMap(allowed map[string]string) func(string) (string, error) {
	return func(bin string) (string, error) {
		if p, ok := allowed[bin]; ok {
			return p, nil
		}
		return "", exec.ErrNotFound
	}
}

func writeFileMust(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestResolveWorkspaceFilePositionAndSnippet(t *testing.T) {
	ws := t.TempDir()
	writeFileMust(t, filepath.Join(ws, "go.mod"), "module example.com/test\n\ngo 1.24\n")
	src := "package main\n\n// 😀 greeting\nfunc Compute(n int) int {\n\treturn Compute(n) + Compute(n)\n}\n"
	nested := filepath.Join(ws, "pkg", "calc.go")
	writeFileMust(t, nested, src)

	// Auto-detect workspace root from nested file.
	gotWS, err := ResolveWorkspace("", nested)
	if err != nil {
		t.Fatalf("ResolveWorkspace from nested file: %v", err)
	}
	wantWS, _ := trust.CanonicalPath(ws)
	if gotWS != wantWS {
		t.Fatalf("ResolveWorkspace = %q, want %q", gotWS, wantWS)
	}

	// Missing workspace -> CodeNotFound.
	if _, err := ResolveWorkspace(filepath.Join(ws, "does-not-exist")); err == nil {
		t.Fatal("expected error for missing workspace")
	} else if code, _ := ferr.CodeOf(err); code != ferr.CodeNotFound {
		t.Fatalf("expected CodeNotFound, got %q (%v)", code, err)
	}

	// Relative file resolution succeeds.
	absPath, relPath, err := ResolveFile(gotWS, "pkg/calc.go")
	if err != nil {
		t.Fatalf("ResolveFile relative: %v", err)
	}
	if relPath != "pkg/calc.go" {
		t.Fatalf("relPath = %q, want pkg/calc.go", relPath)
	}

	// Missing file -> CodeNotFound.
	if _, _, err := ResolveFile(gotWS, "pkg/missing.go"); err == nil {
		t.Fatal("expected error for missing file")
	} else if code, _ := ferr.CodeOf(err); code != ferr.CodeNotFound {
		t.Fatalf("expected CodeNotFound, got %q", code)
	}

	// Relative path traversal -> CodeInvalidRequest.
	outside := filepath.Join(filepath.Dir(ws), "outside.go")
	writeFileMust(t, outside, "package outside\n")
	if _, _, err := ResolveFile(gotWS, "../outside.go"); err == nil {
		t.Fatal("expected path traversal rejection")
	} else if code, _ := ferr.CodeOf(err); code != ferr.CodeInvalidRequest {
		t.Fatalf("expected CodeInvalidRequest on traversal, got %q", code)
	}

	// {file, line, symbol} resolution.
	pos, err := ResolvePosition(absPath, 4, "Compute", 0)
	if err != nil {
		t.Fatalf("ResolvePosition(Compute): %v", err)
	}
	if pos.LSP.Line != 3 || pos.LSP.Character != 5 || pos.Line != 4 || pos.Column != 6 || pos.Symbol != "Compute" {
		t.Fatalf("unexpected resolved position: %+v", pos)
	}

	// Missing symbol on line -> CodeSymbolNotFound.
	if _, err := ResolvePosition(absPath, 4, "MissingSym", 0); err == nil {
		t.Fatal("expected CodeSymbolNotFound")
	} else if code, _ := ferr.CodeOf(err); code != ferr.CodeSymbolNotFound {
		t.Fatalf("expected CodeSymbolNotFound, got %q (%v)", code, err)
	}

	// Explicit column override selecting 2nd occurrence on line 5 (`\treturn Compute(n) + Compute(n)`).
	pos2, err := ResolvePosition(absPath, 5, "Compute", 22)
	if err != nil {
		t.Fatalf("ResolvePosition column override: %v", err)
	}
	if pos2.Column != 22 || pos2.LSP.Character != 21 {
		t.Fatalf("expected 2nd occurrence at col 22 (u16=21), got %+v", pos2)
	}

	// Fallback to first identifier when both Symbol and Column are empty.
	posFallback, err := ResolvePosition(absPath, 4, "", 0)
	if err != nil {
		t.Fatalf("ResolvePosition fallback: %v", err)
	}
	if posFallback.Symbol != "func" || posFallback.Column != 1 {
		t.Fatalf("expected fallback to first identifier 'func' at col 1, got %+v", posFallback)
	}

	// UTF-16 offset on emoji line (`// 😀 greeting`, emoji is 2 UTF-16 units).
	posEmoji, err := ResolvePosition(absPath, 3, "greeting", 0)
	if err != nil {
		t.Fatalf("ResolvePosition emoji line: %v", err)
	}
	// "// " (3) + "😀" (2 UTF-16) + " " (1) = 6 UTF-16 units, 1-based rune col = 6.
	if posEmoji.LSP.Character != 6 || posEmoji.Column != 6 {
		t.Fatalf("unexpected emoji UTF-16 position: %+v", posEmoji)
	}

	// ExtractSnippet bounded ±2 lines.
	snippet := ExtractSnippet(absPath, 4, 2)
	if !strings.Contains(snippet, "2: ") || !strings.Contains(snippet, "4: func Compute(n int) int {") || !strings.Contains(snippet, "6: }") {
		t.Fatalf("unexpected snippet:\n%s", snippet)
	}
	// Bounded at line 1.
	topSnippet := ExtractSnippet(absPath, 1, 2)
	if !strings.HasPrefix(topSnippet, "1: package main\n") {
		t.Fatalf("expected snippet starting at line 1, got:\n%s", topSnippet)
	}
}

func TestDiagnosticsBaselineDeltaWarningsAndTruncation(t *testing.T) {
	ws := t.TempDir()
	writeFileMust(t, filepath.Join(ws, "go.mod"), "module example.com/diagtest\n\ngo 1.24\n")
	mainPath := filepath.Join(ws, "main.go")
	initialSrc := strings.Join([]string{
		"package main",
		"",
		"func main() {",
		"\toldErr := badOld()",
		"\toldWarn := deprecatedCall()",
		"\t_, _ = oldErr, oldWarn",
		"}",
	}, "\n") + "\n"
	writeFileMust(t, mainPath, initialSrc)

	cfg := config.Default()
	cfg.IdleEvict = 0

	mgr, err := NewManager(Options{
		Config:        cfg,
		Trust:         trust.NewStore(filepath.Join(t.TempDir(), "trust.json")),
		ManagedBinDir: t.TempDir(),
		LookPath:      testLookPathMap(map[string]string{"gopls": "/fake/gopls"}),
		ClientFactory: func(ctx context.Context, spec lsp.ServerSpec, resolved lsp.ResolvedServer, workspace string) (*lsp.Client, error) {
			client, _, err := newFakeLSPClient(ctx, t, workspace, spec, resolved, cfg, func(srv *fakeLSP) {
				srv.onPull = func(_ string, text string) (lsp.DocumentDiagnosticReport, *lsp.RPCError, time.Duration) {
					var items []lsp.Diagnostic
					for i, line := range strings.Split(text, "\n") {
						if strings.Contains(line, "badOld()") {
							items = append(items, lsp.Diagnostic{
								Range:    lsp.Range{Start: lsp.Position{Line: i, Character: 1}, End: lsp.Position{Line: i, Character: 15}},
								Severity: lsp.SeverityError,
								Code:     "UndeclaredName",
								Source:   "compiler",
								Message:  "undefined: badOld",
							})
						}
						if strings.Contains(line, "deprecatedCall()") {
							items = append(items, lsp.Diagnostic{
								Range:    lsp.Range{Start: lsp.Position{Line: i, Character: 1}, End: lsp.Position{Line: i, Character: 20}},
								Severity: lsp.SeverityWarning,
								Code:     "SA1019",
								Source:   "staticcheck",
								Message:  "deprecatedCall is deprecated",
							})
						}
						if strings.Contains(line, "brandNewErr()") {
							items = append(items, lsp.Diagnostic{
								Range:    lsp.Range{Start: lsp.Position{Line: i, Character: 1}, End: lsp.Position{Line: i, Character: 18}},
								Severity: lsp.SeverityError,
								Code:     "UndeclaredName",
								Source:   "compiler",
								Message:  "undefined: brandNewErr",
							})
						}
						if strings.Contains(line, "brandNewWarn()") {
							items = append(items, lsp.Diagnostic{
								Range:    lsp.Range{Start: lsp.Position{Line: i, Character: 1}, End: lsp.Position{Line: i, Character: 18}},
								Severity: lsp.SeverityWarning,
								Code:     "W999",
								Source:   "linter",
								Message:  "brandNewWarn is discouraged",
							})
						}
					}
					return lsp.DocumentDiagnosticReport{
						Kind:  lsp.DiagnosticReportKindFull,
						Items: items,
					}, nil, 0
				}
			})
			return client, err
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() { _ = mgr.Close() }()

	ctx := t.Context()

	// 1. Capture baseline (errors only in returned slice, but baseline records ALL severities).
	baseRes, err := mgr.Diagnostics(ctx, engine.DiagnosticsRequest{
		Workspace:       ws,
		Files:           []string{"main.go"},
		CaptureBaseline: true,
	})
	if err != nil {
		t.Fatalf("Diagnostics(CaptureBaseline): %v", err)
	}
	if baseRes.Status != engine.StatusFound || len(baseRes.Diagnostics) != 1 {
		t.Fatalf("expected 1 error (warning filtered by default), got status=%q diags=%+v", baseRes.Status, baseRes.Diagnostics)
	}
	if baseRes.Diagnostics[0].Severity != "error" || baseRes.Diagnostics[0].ContextLine != "oldErr := badOld()" {
		t.Fatalf("unexpected baseline diag: %+v", baseRes.Diagnostics[0])
	}

	// 2. Edit disk: insert 3 lines above existing diagnostics AND add a new error + new warning.
	editedSrc := strings.Join([]string{
		"package main",
		"",
		"// shift line 1",
		"// shift line 2",
		"// shift line 3",
		"func main() {",
		"\toldErr := badOld()",
		"\toldWarn := deprecatedCall()",
		"\tnewErr := brandNewErr()",
		"\tnewWarn := brandNewWarn()",
		"\t_, _, _, _ = oldErr, oldWarn, newErr, newWarn",
		"}",
	}, "\n") + "\n"
	writeFileMust(t, mainPath, editedSrc)

	// 3. Delta check with EMPTY Files (discovered via snapshot.DiffChangedFiles) and default IncludeWarnings=false.
	deltaRes, err := mgr.Diagnostics(ctx, engine.DiagnosticsRequest{Workspace: ws})
	if err != nil {
		t.Fatalf("Diagnostics(delta): %v", err)
	}
	if deltaRes.Mode != "delta" || deltaRes.Status != engine.StatusFound {
		t.Fatalf("expected mode=delta status=found, got mode=%q status=%q", deltaRes.Mode, deltaRes.Status)
	}
	if deltaRes.FilteredPreExisting != 2 {
		t.Fatalf("expected FilteredPreExisting=2 (shifted error + shifted warning), got %d", deltaRes.FilteredPreExisting)
	}
	if len(deltaRes.Diagnostics) != 1 || deltaRes.Diagnostics[0].Message != "undefined: brandNewErr" {
		t.Fatalf("expected ONLY new error, got %+v", deltaRes.Diagnostics)
	}
	if deltaRes.Diagnostics[0].Line != 9 || deltaRes.Diagnostics[0].ContextLine != "newErr := brandNewErr()" {
		t.Fatalf("unexpected new diagnostic metadata: %+v", deltaRes.Diagnostics[0])
	}

	// 4. Delta check with IncludeWarnings=true returns BOTH new error and new warning (pre-existing still filtered!).
	deltaWarnRes, err := mgr.Diagnostics(ctx, engine.DiagnosticsRequest{
		Workspace:       ws,
		IncludeWarnings: true,
	})
	if err != nil {
		t.Fatalf("Diagnostics(delta+warnings): %v", err)
	}
	if len(deltaWarnRes.Diagnostics) != 2 || deltaWarnRes.FilteredPreExisting != 2 {
		t.Fatalf("expected 2 new diags (error+warning) and 2 filtered, got diags=%+v filtered=%d", deltaWarnRes.Diagnostics, deltaWarnRes.FilteredPreExisting)
	}

	// 5. MaxDiagnostics truncation check.
	truncRes, err := mgr.Diagnostics(ctx, engine.DiagnosticsRequest{
		Workspace:       ws,
		Mode:            "all",
		IncludeWarnings: true,
		MaxDiagnostics:  2,
	})
	if err != nil {
		t.Fatalf("Diagnostics(truncated): %v", err)
	}
	if !truncRes.Truncated || truncRes.TotalCount != 4 || len(truncRes.Diagnostics) != 2 {
		t.Fatalf("expected Truncated=true TotalCount=4 len=2, got truncated=%v total=%d len=%d", truncRes.Truncated, truncRes.TotalCount, len(truncRes.Diagnostics))
	}

	// 6. Remove new errors while keeping shifted pre-existing ones -> delta status is StatusClean!
	onlyShiftedSrc := strings.Join([]string{
		"package main",
		"",
		"// shift line 1",
		"// shift line 2",
		"// shift line 3",
		"func main() {",
		"\toldErr := badOld()",
		"\toldWarn := deprecatedCall()",
		"\t_, _ = oldErr, oldWarn",
		"}",
	}, "\n") + "\n"
	writeFileMust(t, mainPath, onlyShiftedSrc)

	cleanDelta, err := mgr.Diagnostics(ctx, engine.DiagnosticsRequest{
		Workspace:       ws,
		IncludeWarnings: true,
	})
	if err != nil {
		t.Fatalf("Diagnostics(clean delta): %v", err)
	}
	if cleanDelta.Status != engine.StatusClean || len(cleanDelta.Diagnostics) != 0 || cleanDelta.FilteredPreExisting != 2 {
		t.Fatalf("expected StatusClean with 0 new & 2 filtered, got status=%q diags=%+v filtered=%d", cleanDelta.Status, cleanDelta.Diagnostics, cleanDelta.FilteredPreExisting)
	}
}

func TestDiagnosticsTimeoutAndEmptyWorkspaceReturnStatusUnknown(t *testing.T) {
	ws := t.TempDir()
	writeFileMust(t, filepath.Join(ws, "go.mod"), "module example.com/timeout\n\ngo 1.24\n")
	writeFileMust(t, filepath.Join(ws, "main.go"), "package main\nfunc main() {}\n")

	cfg := config.Default()
	cfg.IdleEvict = 0

	mgr, err := NewManager(Options{
		Config:        cfg,
		Trust:         trust.NewStore(filepath.Join(t.TempDir(), "trust.json")),
		ManagedBinDir: t.TempDir(),
		LookPath:      testLookPathMap(map[string]string{"gopls": "/fake/gopls"}),
		ClientFactory: func(ctx context.Context, spec lsp.ServerSpec, resolved lsp.ResolvedServer, workspace string) (*lsp.Client, error) {
			client, _, err := newFakeLSPClient(ctx, t, workspace, spec, resolved, cfg, func(srv *fakeLSP) {
				srv.onPull = func(_, _ string) (lsp.DocumentDiagnosticReport, *lsp.RPCError, time.Duration) {
					return lsp.DocumentDiagnosticReport{Kind: lsp.DiagnosticReportKindFull}, nil, 600 * time.Millisecond
				}
			})
			return client, err
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() { _ = mgr.Close() }()

	res, err := mgr.Diagnostics(t.Context(), engine.DiagnosticsRequest{
		Workspace: ws,
		Files:     []string{"main.go"},
		TimeoutMs: 120,
	})
	if err != nil {
		t.Fatalf("Diagnostics(timeout) unexpected error: %v", err)
	}
	if res.Status != engine.StatusUnknown {
		t.Fatalf("expected StatusUnknown on timeout (never StatusClean), got %q", res.Status)
	}
	if len(res.Servers) != 1 || res.Servers[0].Status != engine.StatusUnknown || res.Servers[0].Reason == "" {
		t.Fatalf("expected server unknown status with reason, got %+v", res.Servers)
	}

	// Empty workspace with no supported source files -> StatusUnknown with reason.
	emptyWS := t.TempDir()
	writeFileMust(t, filepath.Join(emptyWS, "README.md"), "# docs only\n")
	emptyRes, err := mgr.Diagnostics(t.Context(), engine.DiagnosticsRequest{Workspace: emptyWS})
	if err != nil {
		t.Fatalf("Diagnostics(empty workspace): %v", err)
	}
	if emptyRes.Status != engine.StatusUnknown || len(emptyRes.Servers) == 0 || emptyRes.Servers[0].Reason == "" {
		t.Fatalf("expected StatusUnknown with clear reason for empty workspace, got %+v", emptyRes)
	}
}

func TestDefinitionReferencesHoverAndGitignore(t *testing.T) {
	ws := t.TempDir()
	// Initialize a real git repository in t.TempDir() to test `git check-ignore --stdin -z`.
	if gitBin, lookErr := exec.LookPath("git"); lookErr == nil {
		//nolint:gosec // G204: gitBin from LookPath in isolated test temp dir.
		cmd := exec.CommandContext(t.Context(), gitBin, "init", "-q")
		cmd.Dir = ws
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git init: %v (%s)", err, string(out))
		}
	}

	writeFileMust(t, filepath.Join(ws, ".gitignore"), "generated/\n*.gen.go\n")
	writeFileMust(t, filepath.Join(ws, "go.mod"), "module example.com/navtest\n\ngo 1.24\n")

	svcSrc := strings.Join([]string{
		"package main",
		"",
		"type Service struct{}",
		"",
		"// Compute doubles n.",
		"func (s *Service) Compute(n int) int {",
		"\treturn n * 2",
		"}",
		"",
		"func (s *Service) Handle(v int) int {",
		"\treturn s.Compute(v)",
		"}",
	}, "\n") + "\n"
	svcPath := filepath.Join(ws, "service.go")
	writeFileMust(t, svcPath, svcSrc)

	genPath := filepath.Join(ws, "ignored.gen.go")
	writeFileMust(t, genPath, "package main\nfunc gen(s *Service) { _ = s.Compute(1) }\n")
	vendorPath := filepath.Join(ws, "vendor", "dep", "dep.go")
	writeFileMust(t, vendorPath, "package dep\nfunc depCall() {}\n")
	nmPath := filepath.Join(ws, "node_modules", "pkg", "mod.go")
	writeFileMust(t, nmPath, "package pkg\nfunc nmCall() {}\n")

	svcURI := lsp.PathToURI(svcPath)
	genURI := lsp.PathToURI(genPath)
	vendorURI := lsp.PathToURI(vendorPath)
	nmURI := lsp.PathToURI(nmPath)

	cfg := config.Default()
	cfg.IdleEvict = 0

	var srvRef *fakeLSP
	mgr, err := NewManager(Options{
		Config:        cfg,
		Trust:         trust.NewStore(filepath.Join(t.TempDir(), "trust.json")),
		ManagedBinDir: t.TempDir(),
		LookPath:      testLookPathMap(map[string]string{"gopls": "/fake/gopls"}),
		ClientFactory: func(ctx context.Context, spec lsp.ServerSpec, resolved lsp.ResolvedServer, workspace string) (*lsp.Client, error) {
			client, srv, err := newFakeLSPClient(ctx, t, workspace, spec, resolved, cfg, func(s *fakeLSP) {
				s.onDefinition = func(_ lsp.TextDocumentPositionParams) any {
					return []lsp.Location{
						{URI: svcURI, Range: lsp.Range{Start: lsp.Position{Line: 5, Character: 18}, End: lsp.Position{Line: 5, Character: 25}}},
						{URI: vendorURI, Range: lsp.Range{Start: lsp.Position{Line: 1, Character: 5}, End: lsp.Position{Line: 1, Character: 12}}},
					}
				}
				s.onReferences = func(_ lsp.ReferenceParams) any {
					return []lsp.Location{
						{URI: svcURI, Range: lsp.Range{Start: lsp.Position{Line: 5, Character: 18}, End: lsp.Position{Line: 5, Character: 25}}},
						{URI: svcURI, Range: lsp.Range{Start: lsp.Position{Line: 10, Character: 10}, End: lsp.Position{Line: 10, Character: 17}}},
						{URI: genURI, Range: lsp.Range{Start: lsp.Position{Line: 1, Character: 30}, End: lsp.Position{Line: 1, Character: 37}}},
						{URI: vendorURI, Range: lsp.Range{Start: lsp.Position{Line: 1, Character: 5}, End: lsp.Position{Line: 1, Character: 12}}},
						{URI: nmURI, Range: lsp.Range{Start: lsp.Position{Line: 1, Character: 5}, End: lsp.Position{Line: 1, Character: 11}}},
					}
				}
				s.onHover = func(_ lsp.TextDocumentPositionParams) any {
					return lsp.Hover{
						Contents: json.RawMessage(`{"kind":"markdown","value":"func (s *Service) Compute(n int) int\n\nCompute doubles n."}`),
					}
				}
				s.onDocSymbols = func(_ lsp.DocumentSymbolParams) any {
					return []lsp.DocumentSymbol{
						{
							Name:           "Service",
							Kind:           lsp.SymbolKindStruct,
							Range:          lsp.Range{Start: lsp.Position{Line: 2, Character: 0}, End: lsp.Position{Line: 11, Character: 1}},
							SelectionRange: lsp.Range{Start: lsp.Position{Line: 2, Character: 5}, End: lsp.Position{Line: 2, Character: 12}},
							Children: []lsp.DocumentSymbol{
								{
									Name:           "Compute",
									Kind:           lsp.SymbolKindMethod,
									Range:          lsp.Range{Start: lsp.Position{Line: 5, Character: 0}, End: lsp.Position{Line: 7, Character: 1}},
									SelectionRange: lsp.Range{Start: lsp.Position{Line: 5, Character: 18}, End: lsp.Position{Line: 5, Character: 25}},
								},
								{
									Name:           "Handle",
									Kind:           lsp.SymbolKindMethod,
									Range:          lsp.Range{Start: lsp.Position{Line: 9, Character: 0}, End: lsp.Position{Line: 11, Character: 1}},
									SelectionRange: lsp.Range{Start: lsp.Position{Line: 9, Character: 18}, End: lsp.Position{Line: 9, Character: 24}},
								},
							},
						},
					}
				}
			})
			srvRef = srv
			return client, err
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() { _ = mgr.Close() }()

	ctx := t.Context()

	// 1. Definition by {file, line, symbol}: filters vendor/, enriches ±2 snippet + EnclosingSymbol.
	defRes, err := mgr.Definition(ctx, engine.LocationRequest{
		Workspace: ws,
		File:      "service.go",
		Line:      11,
		Symbol:    "Compute",
	})
	if err != nil {
		t.Fatalf("Definition: %v", err)
	}
	if defRes.ResolvedSymbol != "Compute" || defRes.ResolvedLine != 11 {
		t.Fatalf("unexpected resolved coordinates: %+v", defRes)
	}
	if len(defRes.Hits) != 1 {
		t.Fatalf("expected 1 non-ignored definition hit, got %+v", defRes.Hits)
	}
	hit := defRes.Hits[0]
	if hit.File != "service.go" || hit.Line != 6 || hit.EnclosingSymbol != "Service.Compute" {
		t.Fatalf("unexpected definition hit: %+v", hit)
	}
	if !strings.Contains(hit.Snippet, "4: ") || !strings.Contains(hit.Snippet, "6: func (s *Service) Compute") || !strings.Contains(hit.Snippet, "8: }") {
		t.Fatalf("expected ±2 snippet around line 6, got:\n%s", hit.Snippet)
	}

	// 2. Activate $/progress indexing token on fake server so References reports IndexingIncomplete=true.
	srvRef.sendNotify("$/progress", lsp.ProgressParams{
		Token: json.RawMessage(`"idx-1"`),
		Value: lsp.WorkDoneProgressValue{Kind: "begin", Title: "Indexing"},
	})
	waitForIndexing(t, mgr, ws, "go", true)

	refRes, err := mgr.References(ctx, engine.ReferencesRequest{
		Workspace:          ws,
		File:               "service.go",
		Line:               6,
		Symbol:             "Compute",
		IncludeDeclaration: true,
	})
	if err != nil {
		t.Fatalf("References: %v", err)
	}
	if !refRes.IndexingIncomplete {
		t.Fatal("expected IndexingIncomplete=true while $/progress token is active")
	}
	if len(refRes.Hits) != 2 || refRes.TotalCount != 2 {
		t.Fatalf("expected 2 kept hits (excluding gitignored, vendor, node_modules), got %+v", refRes.Hits)
	}
	if refRes.Hits[1].Line != 11 || refRes.Hits[1].EnclosingSymbol != "Service.Handle" {
		t.Fatalf("expected 2nd reference in Service.Handle at line 11, got %+v", refRes.Hits[1])
	}
	if !strings.Contains(refRes.Hits[1].Snippet, "11: \treturn s.Compute(v)") {
		t.Fatalf("unexpected reference snippet:\n%s", refRes.Hits[1].Snippet)
	}

	// Verify MaxResults cap sets Truncated=true.
	cappedRef, err := mgr.References(ctx, engine.ReferencesRequest{
		Workspace:          ws,
		File:               "service.go",
		Line:               6,
		Symbol:             "Compute",
		IncludeDeclaration: true,
		MaxResults:         1,
	})
	if err != nil {
		t.Fatalf("References(capped): %v", err)
	}
	if !cappedRef.Truncated || cappedRef.TotalCount != 2 || len(cappedRef.Hits) != 1 {
		t.Fatalf("expected Truncated=true TotalCount=2 len=1, got %+v", cappedRef)
	}

	// End $/progress token.
	srvRef.sendNotify("$/progress", lsp.ProgressParams{
		Token: json.RawMessage(`"idx-1"`),
		Value: lsp.WorkDoneProgressValue{Kind: "end"},
	})

	// 3. Hover returns formatted signature & doc text.
	hoverRes, err := mgr.Hover(ctx, engine.LocationRequest{
		Workspace: ws,
		File:      "service.go",
		Line:      11,
		Symbol:    "Compute",
	})
	if err != nil {
		t.Fatalf("Hover: %v", err)
	}
	if !strings.Contains(hoverRes.Contents, "func (s *Service) Compute(n int) int") || hoverRes.Server != "gopls" {
		t.Fatalf("unexpected Hover result: %+v", hoverRes)
	}
}

func TestSymbolsDocumentWorkspaceBM25HybridAndFallback(t *testing.T) {
	ws := t.TempDir()
	writeFileMust(t, filepath.Join(ws, "go.mod"), "module example.com/symtest\n\ngo 1.24\n")
	writeFileMust(t, filepath.Join(ws, ".gitignore"), "ignored_dir/\n")

	httpPath := filepath.Join(ws, "http.go")
	writeFileMust(t, httpPath, "package main\n\nfunc HandleHTTPRequest() {}\nfunc ParseUserToken() {}\nfunc LoadUserConfig() {}\n")
	ignoredPath := filepath.Join(ws, "ignored_dir", "gen.go")
	writeFileMust(t, ignoredPath, "package main\nfunc HandleHTTPRequestGenerated() {}\n")

	httpURI := lsp.PathToURI(httpPath)
	ignoredURI := lsp.PathToURI(ignoredPath)

	cfg := config.Default()
	cfg.IdleEvict = 0

	var returnEmptyWorkspace atomic.Bool

	makeManager := func(scorer symsearch.Scorer) *Manager {
		t.Helper()
		m, err := NewManager(Options{
			Config:        cfg,
			Trust:         trust.NewStore(filepath.Join(t.TempDir(), "trust.json")),
			ManagedBinDir: t.TempDir(),
			LookPath:      testLookPathMap(map[string]string{"gopls": "/fake/gopls"}),
			Scorer:        scorer,
			ClientFactory: func(ctx context.Context, spec lsp.ServerSpec, resolved lsp.ResolvedServer, workspace string) (*lsp.Client, error) {
				client, _, err := newFakeLSPClient(ctx, t, workspace, spec, resolved, cfg, func(s *fakeLSP) {
					s.onDocSymbols = func(_ lsp.DocumentSymbolParams) any {
						return []lsp.DocumentSymbol{
							{
								Name:           "HandleHTTPRequest",
								Detail:         "func()",
								Kind:           lsp.SymbolKindFunction,
								Range:          lsp.Range{Start: lsp.Position{Line: 2, Character: 0}, End: lsp.Position{Line: 2, Character: 27}},
								SelectionRange: lsp.Range{Start: lsp.Position{Line: 2, Character: 5}, End: lsp.Position{Line: 2, Character: 22}},
							},
							{
								Name:           "ParseUserToken",
								Detail:         "func()",
								Kind:           lsp.SymbolKindFunction,
								Range:          lsp.Range{Start: lsp.Position{Line: 3, Character: 0}, End: lsp.Position{Line: 3, Character: 24}},
								SelectionRange: lsp.Range{Start: lsp.Position{Line: 3, Character: 5}, End: lsp.Position{Line: 3, Character: 19}},
							},
							{
								Name:           "LoadUserConfig",
								Detail:         "func()",
								Kind:           lsp.SymbolKindFunction,
								Range:          lsp.Range{Start: lsp.Position{Line: 4, Character: 0}, End: lsp.Position{Line: 4, Character: 24}},
								SelectionRange: lsp.Range{Start: lsp.Position{Line: 4, Character: 5}, End: lsp.Position{Line: 4, Character: 19}},
							},
						}
					}
					s.onWorkSymbols = func(_ lsp.WorkspaceSymbolParams) any {
						if returnEmptyWorkspace.Load() {
							return []lsp.SymbolInformation{}
						}
						return []lsp.SymbolInformation{
							{
								Name:     "ParseUserToken",
								Kind:     lsp.SymbolKindFunction,
								Location: lsp.Location{URI: httpURI, Range: lsp.Range{Start: lsp.Position{Line: 3, Character: 5}, End: lsp.Position{Line: 3, Character: 19}}},
							},
							{
								Name:     "HandleHTTPRequest",
								Kind:     lsp.SymbolKindFunction,
								Location: lsp.Location{URI: httpURI, Range: lsp.Range{Start: lsp.Position{Line: 2, Character: 5}, End: lsp.Position{Line: 2, Character: 22}}},
							},
							{
								Name:     "LoadUserConfig",
								Kind:     lsp.SymbolKindFunction,
								Location: lsp.Location{URI: httpURI, Range: lsp.Range{Start: lsp.Position{Line: 4, Character: 5}, End: lsp.Position{Line: 4, Character: 19}}},
							},
							{
								Name:     "HandleHTTPRequestGenerated",
								Kind:     lsp.SymbolKindFunction,
								Location: lsp.Location{URI: ignoredURI, Range: lsp.Range{Start: lsp.Position{Line: 1, Character: 5}, End: lsp.Position{Line: 1, Character: 31}}},
							},
						}
					}
				})
				return client, err
			},
		})
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}
		return m
	}

	ctx := t.Context()

	// 1. Document mode without ContextLines (no snippets) & with ContextLines=1 (snippets attached).
	mgr := makeManager(nil)
	defer func() { _ = mgr.Close() }()

	docRes, err := mgr.Symbols(ctx, engine.SymbolsRequest{Workspace: ws, File: "http.go"})
	if err != nil {
		t.Fatalf("Symbols(document): %v", err)
	}
	if docRes.Mode != "document" || docRes.Source != "lsp" || len(docRes.Symbols) != 3 {
		t.Fatalf("unexpected document symbols: %+v", docRes)
	}
	if docRes.Symbols[0].Snippet != "" {
		t.Fatalf("expected empty snippet when ContextLines=0 in document mode, got %q", docRes.Symbols[0].Snippet)
	}

	docSnipRes, err := mgr.Symbols(ctx, engine.SymbolsRequest{Workspace: ws, File: "http.go", ContextLines: 1})
	if err != nil {
		t.Fatalf("Symbols(document+snippet): %v", err)
	}
	if !strings.Contains(docSnipRes.Symbols[0].Snippet, "3: func HandleHTTPRequest()") {
		t.Fatalf("expected snippet in document mode when ContextLines=1, got %q", docSnipRes.Symbols[0].Snippet)
	}

	// 2. Workspace mode with BM25 (no custom Scorer): filters gitignored & ranks HandleHTTPRequest #1.
	wsRes, err := mgr.Symbols(ctx, engine.SymbolsRequest{Workspace: ws, Query: "http request"})
	if err != nil {
		t.Fatalf("Symbols(workspace bm25): %v", err)
	}
	if wsRes.Mode != "workspace" || wsRes.Source != "bm25" || len(wsRes.Symbols) == 0 {
		t.Fatalf("unexpected workspace BM25 result: %+v", wsRes)
	}
	if wsRes.Symbols[0].Name != "HandleHTTPRequest" {
		t.Fatalf("expected HandleHTTPRequest ranked #1, got %+v", wsRes.Symbols)
	}
	for _, s := range wsRes.Symbols {
		if strings.Contains(s.File, "ignored_dir") {
			t.Fatalf("expected gitignored symbol to be excluded, got %+v", s)
		}
	}
	if !strings.Contains(wsRes.Symbols[0].Snippet, "3: func HandleHTTPRequest()") {
		t.Fatalf("expected snippet attached in workspace mode, got %q", wsRes.Symbols[0].Snippet)
	}

	// 3. Workspace mode fallback to DocumentSymbols when workspace/symbol returns empty.
	returnEmptyWorkspace.Store(true)
	fbRes, err := mgr.Symbols(ctx, engine.SymbolsRequest{Workspace: ws, Query: "user token"})
	if err != nil {
		t.Fatalf("Symbols(workspace fallback): %v", err)
	}
	if len(fbRes.Symbols) == 0 || fbRes.Symbols[0].Name != "ParseUserToken" {
		t.Fatalf("expected ParseUserToken from document-symbol fallback, got %+v", fbRes.Symbols)
	}
	returnEmptyWorkspace.Store(false)

	// 4. Workspace mode WITH custom Scorer -> Source="hybrid" and RRF fusion.
	scorer := symsearch.ScorerFunc(func(_ string, docs []symsearch.Document) []float64 {
		scores := make([]float64, len(docs))
		for i, d := range docs {
			if d.Symbol.Name == "LoadUserConfig" {
				scores[i] = 1.0
			}
		}
		return scores
	})
	hybridMgr := makeManager(scorer)
	defer func() { _ = hybridMgr.Close() }()

	hybRes, err := hybridMgr.Symbols(ctx, engine.SymbolsRequest{Workspace: ws, Query: "user"})
	if err != nil {
		t.Fatalf("Symbols(workspace hybrid): %v", err)
	}
	if hybRes.Mode != "workspace" || hybRes.Source != "hybrid" || len(hybRes.Symbols) < 2 {
		t.Fatalf("expected hybrid workspace result, got %+v", hybRes)
	}
	if hybRes.Symbols[0].Name != "LoadUserConfig" {
		t.Fatalf("expected RRF hybrid scorer to boost LoadUserConfig to #1, got %+v", hybRes.Symbols)
	}
}

func TestIdleEvictionAndTransparentRespawn(t *testing.T) {
	ws := t.TempDir()
	writeFileMust(t, filepath.Join(ws, "go.mod"), "module example.com/evict\n\ngo 1.24\n")
	writeFileMust(t, filepath.Join(ws, "Cargo.toml"), "[package]\nname = \"demo\"\n")
	writeFileMust(t, filepath.Join(ws, "main.go"), "package main\nfunc Ping() {}\n")

	cfg := config.Default()
	cfg.IdleEvict = 80 * time.Millisecond

	var spawns atomic.Int32
	var mu sync.Mutex
	var servers []*fakeLSP

	mgr, err := NewManager(Options{
		Config:        cfg,
		Trust:         trust.NewStore(filepath.Join(t.TempDir(), "trust.json")),
		ManagedBinDir: t.TempDir(),
		LookPath:      testLookPathMap(map[string]string{"gopls": "/fake/gopls"}),
		DaemonMode:    true,
		ClientFactory: func(ctx context.Context, spec lsp.ServerSpec, resolved lsp.ResolvedServer, workspace string) (*lsp.Client, error) {
			n := spawns.Add(1)
			client, srv, err := newFakeLSPClient(ctx, t, workspace, spec, resolved, cfg, func(s *fakeLSP) {
				s.onHover = func(_ lsp.TextDocumentPositionParams) any {
					return lsp.Hover{Contents: json.RawMessage(`"func Ping() spawn ` + string('0'+n) + `"`)}
				}
			})
			if err != nil {
				return nil, err
			}
			mu.Lock()
			servers = append(servers, srv)
			mu.Unlock()
			return client, nil
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() { _ = mgr.Close() }()

	ctx := t.Context()

	// 1. Initial WorkspaceStatus: go=available, rust=unavailable.
	st0, err := mgr.WorkspaceStatus(ctx, engine.StatusRequest{Workspace: ws})
	if err != nil {
		t.Fatalf("WorkspaceStatus(cold): %v", err)
	}
	if !st0.Daemon {
		t.Fatal("expected Daemon=true")
	}
	states0 := map[string]string{}
	for _, s := range st0.Servers {
		states0[s.Language] = s.State
	}
	if states0["go"] != "available" || states0["rust"] != "unavailable" {
		t.Fatalf("expected go=available rust=unavailable, got %+v", st0.Servers)
	}

	// 2. First Hover starts server #1.
	h1, err := mgr.Hover(ctx, engine.LocationRequest{Workspace: ws, File: "main.go", Line: 2, Symbol: "Ping"})
	if err != nil {
		t.Fatalf("Hover #1: %v", err)
	}
	if !strings.Contains(h1.Contents, "spawn 1") || spawns.Load() != 1 {
		t.Fatalf("expected spawn 1, got contents=%q spawns=%d", h1.Contents, spawns.Load())
	}

	st1, err := mgr.WorkspaceStatus(ctx, engine.StatusRequest{Workspace: ws})
	if err != nil {
		t.Fatalf("WorkspaceStatus(warm): %v", err)
	}
	foundRunning := false
	for _, s := range st1.Servers {
		if s.Language == "go" && s.State == "running" && s.OpenDocuments >= 1 && s.Source == "path" {
			foundRunning = true
		}
	}
	if !foundRunning {
		t.Fatalf("expected go server running with OpenDocuments>=1, got %+v", st1.Servers)
	}

	// 3. Wait for idle evictor to evict server #1.
	evicted := false
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		st, err := mgr.WorkspaceStatus(ctx, engine.StatusRequest{Workspace: ws})
		if err != nil {
			t.Fatalf("WorkspaceStatus(wait evict): %v", err)
		}
		for _, s := range st.Servers {
			if s.Language == "go" && s.State == "evicted" {
				evicted = true
				break
			}
		}
		if evicted {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !evicted {
		t.Fatal("expected idle server to transition to state='evicted'")
	}

	mu.Lock()
	firstSrv := servers[0]
	mu.Unlock()
	if firstSrv.shutdownCount.Load() == 0 {
		t.Fatal("expected Shutdown to be called on evicted server")
	}

	// 4. Next Hover transparently respawns server #2.
	h2, err := mgr.Hover(ctx, engine.LocationRequest{Workspace: ws, File: "main.go", Line: 2, Symbol: "Ping"})
	if err != nil {
		t.Fatalf("Hover #2 after eviction: %v", err)
	}
	if !strings.Contains(h2.Contents, "spawn 2") || spawns.Load() != 2 {
		t.Fatalf("expected transparent respawn (spawn 2), got contents=%q spawns=%d", h2.Contents, spawns.Load())
	}
}

func TestWorkspaceTrustGatingForProjectLocalBinary(t *testing.T) {
	ws := t.TempDir()
	writeFileMust(t, filepath.Join(ws, "tsconfig.json"), "{}\n")
	writeFileMust(t, filepath.Join(ws, "index.ts"), "export function greet(): string { return 'hi'; }\n")

	localBinName := "tsgo"
	if runtime.GOOS == "windows" {
		localBinName = "tsgo.exe"
	}
	localBin := filepath.Join(ws, "node_modules", ".bin", localBinName)
	if err := os.MkdirAll(filepath.Dir(localBin), 0o750); err != nil {
		t.Fatalf("mkdir local bin dir: %v", err)
	}
	//nolint:gosec // G306: test fixture requires executable bit so ResolveBinary recognizes project-local server.
	if err := os.WriteFile(localBin, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatalf("write local bin: %v", err)
	}

	trustPath := filepath.Join(t.TempDir(), "trust.json")
	cfg := config.Default()
	cfg.IdleEvict = 0

	var resolvedSource lsp.BinarySource
	mgr, err := NewManager(Options{
		Config:        cfg,
		Trust:         trust.NewStore(trustPath),
		ManagedBinDir: t.TempDir(),
		LookPath:      testLookPathMap(map[string]string{}),
		ClientFactory: func(ctx context.Context, spec lsp.ServerSpec, resolved lsp.ResolvedServer, workspace string) (*lsp.Client, error) {
			resolvedSource = resolved.Source
			client, _, err := newFakeLSPClient(ctx, t, workspace, spec, resolved, cfg, func(s *fakeLSP) {
				s.onHover = func(_ lsp.TextDocumentPositionParams) any {
					return lsp.Hover{Contents: json.RawMessage(`"function greet(): string"`)}
				}
			})
			return client, err
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() { _ = mgr.Close() }()

	ctx := t.Context()

	// 1. Untrusted workspace rejects project-local binary with CodeWorkspaceUntrusted.
	_, err = mgr.Hover(ctx, engine.LocationRequest{Workspace: ws, File: "index.ts", Line: 1, Symbol: "greet"})
	if err == nil {
		t.Fatal("expected CodeWorkspaceUntrusted before trusting workspace")
	}
	if code, ok := ferr.CodeOf(err); !ok || code != ferr.CodeWorkspaceUntrusted {
		t.Fatalf("expected CodeWorkspaceUntrusted, got code=%q err=%v", code, err)
	}

	// Diagnostics also surfaces CodeWorkspaceUntrusted instead of swallowing it.
	_, err = mgr.Diagnostics(ctx, engine.DiagnosticsRequest{Workspace: ws, Files: []string{"index.ts"}})
	if err == nil {
		t.Fatal("expected CodeWorkspaceUntrusted on Diagnostics before trusting workspace")
	}
	if code, ok := ferr.CodeOf(err); !ok || code != ferr.CodeWorkspaceUntrusted {
		t.Fatalf("expected CodeWorkspaceUntrusted on Diagnostics, got code=%q err=%v", code, err)
	}

	// 2. Trust workspace via mgr.TrustStore().Trust(ws).
	if err := mgr.TrustStore().Trust(ws); err != nil {
		t.Fatalf("TrustStore().Trust: %v", err)
	}

	// Status now reports Trusted=true and typescript available from project-local.
	st, err := mgr.WorkspaceStatus(ctx, engine.StatusRequest{Workspace: ws})
	if err != nil {
		t.Fatalf("WorkspaceStatus(trusted): %v", err)
	}
	if !st.Trusted {
		t.Fatal("expected Trusted=true after Trust()")
	}
	foundLocal := false
	for _, s := range st.Servers {
		if s.Language == "typescript" && s.State == "available" && s.Source == string(lsp.SourceProjectLocal) && s.LastError == "" {
			foundLocal = true
		}
	}
	if !foundLocal {
		t.Fatalf("expected typescript available from project-local, got %+v", st.Servers)
	}

	// 3. Hover now unlocks and spawns via project-local binary!
	hoverRes, err := mgr.Hover(ctx, engine.LocationRequest{Workspace: ws, File: "index.ts", Line: 1, Symbol: "greet"})
	if err != nil {
		t.Fatalf("Hover after trust: %v", err)
	}
	if resolvedSource != lsp.SourceProjectLocal {
		t.Fatalf("expected SourceProjectLocal, got %q", resolvedSource)
	}
	if !strings.Contains(hoverRes.Contents, "function greet(): string") {
		t.Fatalf("unexpected hover contents: %q", hoverRes.Contents)
	}
}

func TestClosePreventsNewRequests(t *testing.T) {
	ws := t.TempDir()
	writeFileMust(t, filepath.Join(ws, "go.mod"), "module example.com/close\n\ngo 1.24\n")
	writeFileMust(t, filepath.Join(ws, "main.go"), "package main\nfunc main() {}\n")

	cfg := config.Default()
	cfg.IdleEvict = 0
	mgr, err := NewManager(Options{
		Config:        cfg,
		Trust:         trust.NewStore(filepath.Join(t.TempDir(), "trust.json")),
		ManagedBinDir: t.TempDir(),
		LookPath:      testLookPathMap(map[string]string{"gopls": "/fake/gopls"}),
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	if err := mgr.Close(); err != nil {
		t.Fatalf("Close #1: %v", err)
	}
	if err := mgr.Close(); err != nil {
		t.Fatalf("Close #2 (idempotent): %v", err)
	}
	if _, err := mgr.Hover(t.Context(), engine.LocationRequest{Workspace: ws, File: "main.go", Line: 2, Symbol: "main"}); err == nil {
		t.Fatal("expected error after Close")
	}
}

func TestValidationErrors(t *testing.T) {
	ws := t.TempDir()
	writeFileMust(t, filepath.Join(ws, "main.go"), "package main\nfunc main() {}\n")

	mgr, err := NewManager(Options{
		Config:        config.Default(),
		Trust:         trust.NewStore(filepath.Join(t.TempDir(), "trust.json")),
		ManagedBinDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() { _ = mgr.Close() }()

	ctx := t.Context()

	// Invalid diagnostics mode.
	if _, err := mgr.Diagnostics(ctx, engine.DiagnosticsRequest{Workspace: ws, Mode: "bogus"}); err == nil {
		t.Fatal("expected error for invalid mode")
	} else if code, _ := ferr.CodeOf(err); code != ferr.CodeInvalidRequest {
		t.Fatalf("expected CodeInvalidRequest, got %q", code)
	}

	// Symbols missing both File and Query.
	if _, err := mgr.Symbols(ctx, engine.SymbolsRequest{Workspace: ws}); err == nil {
		t.Fatal("expected error when both file and query are empty")
	} else if code, _ := ferr.CodeOf(err); code != ferr.CodeInvalidRequest {
		t.Fatalf("expected CodeInvalidRequest, got %q", code)
	}

	// Symbols with both File and Query.
	if _, err := mgr.Symbols(ctx, engine.SymbolsRequest{Workspace: ws, File: "main.go", Query: "main"}); err == nil {
		t.Fatal("expected error when both file and query are set")
	} else if code, _ := ferr.CodeOf(err); code != ferr.CodeInvalidRequest {
		t.Fatalf("expected CodeInvalidRequest, got %q", code)
	}

	// Invalid config.
	badCfg := config.Default()
	badCfg.LogLevel = "invalid"
	if _, err := NewManager(Options{Config: badCfg, Trust: trust.NewStore(filepath.Join(t.TempDir(), "trust.json"))}); err == nil {
		t.Fatal("expected error for invalid config")
	} else if code, _ := ferr.CodeOf(err); code != ferr.CodeInvalidRequest {
		t.Fatalf("expected CodeInvalidRequest for invalid config, got %q (%v)", code, err)
	}
}

func TestDiagnosticsMultiServerThreeStateAggregation(t *testing.T) {
	ws := t.TempDir()
	writeFileMust(t, filepath.Join(ws, "go.mod"), "module example.com/poly\n\ngo 1.24\n")
	writeFileMust(t, filepath.Join(ws, "tsconfig.json"), "{}\n")
	goFile := filepath.Join(ws, "main.go")
	tsFile := filepath.Join(ws, "app.ts")
	writeFileMust(t, goFile, "package main\nfunc main() {}\n")
	writeFileMust(t, tsFile, "export const x: number = 1;\n")

	cfg := config.Default()
	cfg.IdleEvict = 0

	var goHasError atomic.Bool

	mgr, err := NewManager(Options{
		Config:        cfg,
		Trust:         trust.NewStore(filepath.Join(t.TempDir(), "trust.json")),
		ManagedBinDir: t.TempDir(),
		LookPath: testLookPathMap(map[string]string{
			"gopls": "/fake/gopls",
			"tsgo":  "/fake/tsgo",
		}),
		ClientFactory: func(ctx context.Context, spec lsp.ServerSpec, resolved lsp.ResolvedServer, workspace string) (*lsp.Client, error) {
			client, _, err := newFakeLSPClient(ctx, t, workspace, spec, resolved, cfg, func(srv *fakeLSP) {
				srv.onPull = func(_, _ string) (lsp.DocumentDiagnosticReport, *lsp.RPCError, time.Duration) {
					if spec.Language == "typescript" {
						return lsp.DocumentDiagnosticReport{Kind: lsp.DiagnosticReportKindFull}, nil, 600 * time.Millisecond
					}
					if goHasError.Load() {
						return lsp.DocumentDiagnosticReport{
							Kind: lsp.DiagnosticReportKindFull,
							Items: []lsp.Diagnostic{{
								Range:    lsp.Range{Start: lsp.Position{Line: 1, Character: 0}, End: lsp.Position{Line: 1, Character: 4}},
								Severity: lsp.SeverityError,
								Message:  "go compile error",
							}},
						}, nil, 0
					}
					return lsp.DocumentDiagnosticReport{Kind: lsp.DiagnosticReportKindFull}, nil, 0
				}
			})
			return client, err
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() { _ = mgr.Close() }()

	ctx := t.Context()

	// 1. Go=clean + TS=unknown => overall StatusUnknown.
	res1, err := mgr.Diagnostics(ctx, engine.DiagnosticsRequest{
		Workspace: ws,
		Files:     []string{"main.go", "app.ts"},
		TimeoutMs: 120,
	})
	if err != nil {
		t.Fatalf("Diagnostics(clean+unknown): %v", err)
	}
	if res1.Status != engine.StatusUnknown {
		t.Fatalf("expected StatusUnknown when one server times out and another is clean, got %q (servers=%+v)", res1.Status, res1.Servers)
	}

	// 2. Go=found + TS=unknown => overall StatusFound.
	goHasError.Store(true)
	res2, err := mgr.Diagnostics(ctx, engine.DiagnosticsRequest{
		Workspace: ws,
		Files:     []string{"main.go", "app.ts"},
		TimeoutMs: 120,
	})
	if err != nil {
		t.Fatalf("Diagnostics(found+unknown): %v", err)
	}
	if res2.Status != engine.StatusFound || len(res2.Diagnostics) != 1 {
		t.Fatalf("expected StatusFound with 1 diagnostic, got status=%q diags=%+v servers=%+v", res2.Status, res2.Diagnostics, res2.Servers)
	}
}

func TestFilterIgnoredPathsNonGitAndNoiseDirs(t *testing.T) {
	ws := t.TempDir()
	writeFileMust(t, filepath.Join(ws, ".gitignore"), "build_out/\n*.tmp.go\n!keep.tmp.go\n")

	paths := []string{
		filepath.Join(ws, "main.go"),
		filepath.Join(ws, "keep.tmp.go"),
		filepath.Join(ws, "drop.tmp.go"),
		filepath.Join(ws, "build_out", "gen.go"),
		filepath.Join(ws, ".git", "config"),
		filepath.Join(ws, "node_modules", "pkg", "index.js"),
		filepath.Join(ws, "vendor", "lib", "a.go"),
		filepath.Join(ws, ".venv", "lib", "site.py"),
		filepath.Join(ws, "target", "debug", "app.rs"),
		filepath.Join(ws, "dist", "bundle.js"),
		filepath.Join(ws, "__pycache__", "mod.pyc"),
	}

	ignored := FilterIgnoredPaths(t.Context(), ws, paths, false)

	if ignored[paths[0]] {
		t.Fatalf("expected main.go NOT ignored")
	}
	if ignored[paths[1]] {
		t.Fatalf("expected negated keep.tmp.go NOT ignored")
	}
	for _, p := range paths[2:] {
		if !ignored[p] {
			t.Fatalf("expected %s to be ignored", p)
		}
	}
}

func waitForIndexing(t *testing.T, mgr *Manager, ws, lang string, want bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		st, err := mgr.WorkspaceStatus(t.Context(), engine.StatusRequest{Workspace: ws})
		if err != nil {
			t.Fatalf("WorkspaceStatus while waiting for indexing=%v: %v", want, err)
		}
		for _, s := range st.Servers {
			if s.Language == lang && s.State == "running" && s.Indexing == want {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s server indexing=%v (servers=%+v)", lang, want, st.Servers)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestTrustRevocationShutsDownCachedProjectLocalServer(t *testing.T) {
	ws := t.TempDir()
	writeFileMust(t, filepath.Join(ws, "tsconfig.json"), "{}\n")
	writeFileMust(t, filepath.Join(ws, "index.ts"), "export function greet(): string { return 'hi'; }\n")

	localBinName := "tsgo"
	if runtime.GOOS == "windows" {
		localBinName = "tsgo.exe"
	}
	localBin := filepath.Join(ws, "node_modules", ".bin", localBinName)
	if err := os.MkdirAll(filepath.Dir(localBin), 0o750); err != nil {
		t.Fatalf("mkdir local bin dir: %v", err)
	}
	//nolint:gosec // G306: test fixture requires executable bit so ResolveBinary recognizes project-local server.
	if err := os.WriteFile(localBin, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatalf("write local bin: %v", err)
	}

	var allowPathBin atomic.Bool
	var mu sync.Mutex
	var servers []*fakeLSP
	var sources []lsp.BinarySource

	cfg := config.Default()
	cfg.IdleEvict = 0

	mgr, err := NewManager(Options{
		Config:        cfg,
		Trust:         trust.NewStore(filepath.Join(t.TempDir(), "trust.json")),
		ManagedBinDir: t.TempDir(),
		LookPath: func(bin string) (string, error) {
			if bin == "tsgo" && allowPathBin.Load() {
				return "/safe/path/tsgo", nil
			}
			return "", exec.ErrNotFound
		},
		ClientFactory: func(ctx context.Context, spec lsp.ServerSpec, resolved lsp.ResolvedServer, workspace string) (*lsp.Client, error) {
			client, srv, err := newFakeLSPClient(ctx, t, workspace, spec, resolved, cfg, func(s *fakeLSP) {
				s.onHover = func(_ lsp.TextDocumentPositionParams) any {
					return lsp.Hover{Contents: json.RawMessage(`"source:` + string(resolved.Source) + `"`)}
				}
			})
			if err != nil {
				return nil, err
			}
			mu.Lock()
			servers = append(servers, srv)
			sources = append(sources, resolved.Source)
			mu.Unlock()
			return client, nil
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() { _ = mgr.Close() }()

	ctx := t.Context()

	// 1. Trust workspace and start cached project-local server.
	if err := mgr.TrustStore().Trust(ws); err != nil {
		t.Fatalf("Trust: %v", err)
	}
	res1, err := mgr.Hover(ctx, engine.LocationRequest{Workspace: ws, File: "index.ts", Line: 1, Symbol: "greet"})
	if err != nil {
		t.Fatalf("Hover (trusted): %v", err)
	}
	if !strings.Contains(res1.Contents, "source:project-local") {
		t.Fatalf("expected project-local hover, got %q", res1.Contents)
	}

	// 2. Revoke trust: next call shuts down cached project-local server and returns CodeWorkspaceUntrusted.
	if err := mgr.TrustStore().Revoke(ws); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	_, err = mgr.Hover(ctx, engine.LocationRequest{Workspace: ws, File: "index.ts", Line: 1, Symbol: "greet"})
	if err == nil {
		t.Fatal("expected CodeWorkspaceUntrusted after trust revocation")
	}
	if code, ok := ferr.CodeOf(err); !ok || code != ferr.CodeWorkspaceUntrusted {
		t.Fatalf("expected CodeWorkspaceUntrusted, got code=%q err=%v", code, err)
	}

	mu.Lock()
	firstSrv := servers[0]
	mu.Unlock()
	if firstSrv.shutdownCount.Load() == 0 {
		t.Fatal("expected cached project-local server to be shut down on trust revocation")
	}

	// 3. When a safe PATH binary becomes available while untrusted, revocation falls through to PATH binary.
	allowPathBin.Store(true)
	res2, err := mgr.Hover(ctx, engine.LocationRequest{Workspace: ws, File: "index.ts", Line: 1, Symbol: "greet"})
	if err != nil {
		t.Fatalf("Hover (PATH fallback after revocation): %v", err)
	}
	if !strings.Contains(res2.Contents, "source:path") {
		t.Fatalf("expected PATH server after revocation fallback, got %q", res2.Contents)
	}
	mu.Lock()
	gotSources := append([]lsp.BinarySource(nil), sources...)
	mu.Unlock()
	if len(gotSources) != 2 || gotSources[0] != lsp.SourceProjectLocal || gotSources[1] != lsp.SourcePath {
		t.Fatalf("unexpected resolved server sources: %v", gotSources)
	}
}

func TestUnsupportedSecretFilesRejectedBeforeReading(t *testing.T) {
	ws := t.TempDir()
	canaryLine := "PRIVATE_ENV_MARKER=canary-value-do-not-expose-99999"
	writeFileMust(t, filepath.Join(ws, ".env"), canaryLine+"\n")

	cfg := config.Default()
	cfg.IdleEvict = 0
	var clientStarted atomic.Int32

	mgr, err := NewManager(Options{
		Config:        cfg,
		Trust:         trust.NewStore(filepath.Join(t.TempDir(), "trust.json")),
		ManagedBinDir: t.TempDir(),
		LookPath:      testLookPathMap(map[string]string{}),
		ClientFactory: func(_ context.Context, _ lsp.ServerSpec, _ lsp.ResolvedServer, _ string) (*lsp.Client, error) {
			clientStarted.Add(1)
			return nil, errors.New("should not start any client")
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() { _ = mgr.Close() }()

	ctx := t.Context()

	checkErr := func(op string, err error) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s on .env: expected error", op)
		}
		if code, ok := ferr.CodeOf(err); !ok || code != ferr.CodeServerUnavailable {
			t.Fatalf("%s on .env: expected CodeServerUnavailable, got code=%q err=%v", op, code, err)
		}
		msg := err.Error()
		if strings.Contains(msg, "PRIVATE_ENV_MARKER") || strings.Contains(msg, "canary-value-do-not-expose") {
			t.Fatalf("%s leaked file content in error message: %q", op, msg)
		}
	}

	// Pass an intentionally missing symbol AND out-of-range line to prove ResolvePosition is NEVER called.
	_, err = mgr.Definition(ctx, engine.LocationRequest{Workspace: ws, File: ".env", Line: 1, Symbol: "NonExistent"})
	checkErr("Definition", err)

	_, err = mgr.Hover(ctx, engine.LocationRequest{Workspace: ws, File: ".env", Line: 999, Symbol: "NonExistent"})
	checkErr("Hover", err)

	_, err = mgr.References(ctx, engine.ReferencesRequest{Workspace: ws, File: ".env", Line: 1, Symbol: "NonExistent"})
	checkErr("References", err)

	if clientStarted.Load() != 0 {
		t.Fatalf("expected 0 LSP client starts for unsupported .env file, got %d", clientStarted.Load())
	}
}

func TestManagerBoundsAndTimeoutClamping(t *testing.T) {
	ws := t.TempDir()
	writeFileMust(t, filepath.Join(ws, "go.mod"), "module example.com/bounds\n\ngo 1.24\n")
	writeFileMust(t, filepath.Join(ws, "main.go"), "package main\nfunc main() {}\n")

	cfg := config.Default()
	cfg.IdleEvict = 0
	mgr, err := NewManager(Options{
		Config:        cfg,
		Trust:         trust.NewStore(filepath.Join(t.TempDir(), "trust.json")),
		ManagedBinDir: t.TempDir(),
		LookPath:      testLookPathMap(map[string]string{}),
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() { _ = mgr.Close() }()

	// More than 500 files in DiagnosticsRequest must fail with CodeInvalidRequest.
	tooMany := make([]string, maxFilesPerCall+1)
	for i := range tooMany {
		tooMany[i] = "main.go"
	}
	_, err = mgr.Diagnostics(t.Context(), engine.DiagnosticsRequest{
		Workspace: ws,
		Files:     tooMany,
	})
	if err == nil {
		t.Fatal("expected error when len(req.Files) > 500")
	}
	if code, ok := ferr.CodeOf(err); !ok || code != ferr.CodeInvalidRequest {
		t.Fatalf("expected CodeInvalidRequest for >500 files, got code=%q err=%v", code, err)
	}

	// Verify clamping helpers and int64 overflow protection on timeoutMs.
	if got := clampLimit(9999, defaultMaxDiagnostics, maxDiagnosticsCap); got != maxDiagnosticsCap {
		t.Fatalf("clampLimit(9999) = %d, want %d", got, maxDiagnosticsCap)
	}
	if got := clampLimit(0, defaultMaxDiagnostics, maxDiagnosticsCap); got != defaultMaxDiagnostics {
		t.Fatalf("clampLimit(0) = %d, want %d", got, defaultMaxDiagnostics)
	}
	if got := clampLimit(-5, defaultMaxReferences, maxResultsCap); got != defaultMaxReferences {
		t.Fatalf("clampLimit(-5) = %d, want %d", got, defaultMaxReferences)
	}
	if got := mgr.resolveContextLines(999); got != maxContextRadius {
		t.Fatalf("resolveContextLines(999) = %d, want %d", got, maxContextRadius)
	}
	if got := mgr.resolveContextLines(-3); got != 0 {
		t.Fatalf("resolveContextLines(-3) = %d, want 0", got)
	}
	if got := mgr.requestTimeout(math.MaxInt); got != time.Duration(maxTimeoutMs)*time.Millisecond || got <= 0 {
		t.Fatalf("requestTimeout(MaxInt) = %v, want %v", got, time.Duration(maxTimeoutMs)*time.Millisecond)
	}
	if got := mgr.diagnosticsTimeout(math.MaxInt); got != time.Duration(maxTimeoutMs)*time.Millisecond || got <= 0 {
		t.Fatalf("diagnosticsTimeout(MaxInt) = %v, want %v", got, time.Duration(maxTimeoutMs)*time.Millisecond)
	}
}

func TestGetOrStartClientSingleflightRespectsWaitingContext(t *testing.T) {
	ws := t.TempDir()
	writeFileMust(t, filepath.Join(ws, "go.mod"), "module example.com/sf\n\ngo 1.24\n")
	writeFileMust(t, filepath.Join(ws, "main.go"), "package main\nfunc main() {}\n")

	cfg := config.Default()
	cfg.IdleEvict = 0

	factoryEntered := make(chan struct{})
	releaseFactory := make(chan struct{})
	var spawns atomic.Int32

	mgr, err := NewManager(Options{
		Config:        cfg,
		Trust:         trust.NewStore(filepath.Join(t.TempDir(), "trust.json")),
		ManagedBinDir: t.TempDir(),
		LookPath:      testLookPathMap(map[string]string{"gopls": "/fake/gopls"}),
		ClientFactory: func(ctx context.Context, spec lsp.ServerSpec, resolved lsp.ResolvedServer, workspace string) (*lsp.Client, error) {
			if spawns.Add(1) == 1 {
				close(factoryEntered)
				select {
				case <-releaseFactory:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			client, _, err := newFakeLSPClient(ctx, t, workspace, spec, resolved, cfg, func(s *fakeLSP) {
				s.onHover = func(_ lsp.TextDocumentPositionParams) any {
					return lsp.Hover{Contents: json.RawMessage(`"func main()"`)}
				}
			})
			return client, err
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() { _ = mgr.Close() }()

	// Caller 1 starts the client and blocks inside ClientFactory.
	caller1Done := make(chan error, 1)
	go func() {
		_, err := mgr.Hover(t.Context(), engine.LocationRequest{
			Workspace: ws,
			File:      "main.go",
			Line:      2,
			Symbol:    "main",
		})
		caller1Done <- err
	}()

	<-factoryEntered

	// Caller 2 joins the same startup singleflight with a short deadline and must cancel promptly.
	waitCtx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err = mgr.Hover(waitCtx, engine.LocationRequest{
		Workspace: ws,
		File:      "main.go",
		Line:      2,
		Symbol:    "main",
	})
	elapsed := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected waiting caller to return context.DeadlineExceeded, got %v", err)
	}
	if elapsed > time.Second {
		t.Fatalf("waiting caller took too long to respect ctx.Done(): %v", elapsed)
	}

	// Unblock Caller 1; it must finish cleanly and spawn only 1 client total.
	close(releaseFactory)
	if err := <-caller1Done; err != nil {
		t.Fatalf("Caller 1 failed: %v", err)
	}

	// Caller 3 reuses the warm client without spawning another.
	res3, err := mgr.Hover(t.Context(), engine.LocationRequest{
		Workspace: ws,
		File:      "main.go",
		Line:      2,
		Symbol:    "main",
	})
	if err != nil {
		t.Fatalf("Caller 3 failed: %v", err)
	}
	if !strings.Contains(res3.Contents, "func main()") {
		t.Fatalf("unexpected Caller 3 hover: %+v", res3)
	}
	if spawns.Load() != 1 {
		t.Fatalf("expected exactly 1 singleflight spawn, got %d", spawns.Load())
	}
}

func TestDiagnosticsPanicRecoveryAndErrorSanitization(t *testing.T) {
	ws := t.TempDir()
	writeFileMust(t, filepath.Join(ws, "go.mod"), "module example.com/panic\n\ngo 1.24\n")
	writeFileMust(t, filepath.Join(ws, "tsconfig.json"), "{}\n")
	writeFileMust(t, filepath.Join(ws, "main.go"), "package main\nfunc main() {}\n")
	writeFileMust(t, filepath.Join(ws, "app.ts"), "export const x = 1;\n")

	cfg := config.Default()
	cfg.IdleEvict = 0

	mgr, err := NewManager(Options{
		Config:        cfg,
		Trust:         trust.NewStore(filepath.Join(t.TempDir(), "trust.json")),
		ManagedBinDir: t.TempDir(),
		LookPath: testLookPathMap(map[string]string{
			"gopls": "/fake/gopls",
			"tsgo":  "/fake/tsgo",
		}),
		ClientFactory: func(_ context.Context, spec lsp.ServerSpec, _ lsp.ResolvedServer, _ string) (*lsp.Client, error) {
			if spec.Language == "go" {
				panic("boom: internal secret /home/alice/token")
			}
			return nil, errors.New("child stderr leaked: /home/alice/.secret_token=xyz")
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() { _ = mgr.Close() }()

	res, err := mgr.Diagnostics(t.Context(), engine.DiagnosticsRequest{
		Workspace: ws,
		Files:     []string{"main.go", "app.ts"},
	})
	if err != nil {
		t.Fatalf("Diagnostics should recover panic and sanitize errors, got err: %v", err)
	}
	if res.Status != engine.StatusUnknown {
		t.Fatalf("expected StatusUnknown, got %q", res.Status)
	}
	if res.Diagnostics == nil || res.Servers == nil {
		t.Fatal("expected normalized non-nil slices")
	}
	for _, s := range res.Servers {
		if strings.Contains(s.Reason, "/home/alice") || strings.Contains(s.Reason, "secret") || strings.Contains(s.Reason, "boom") {
			t.Fatalf("server reason leaked raw internal details: %+v", s)
		}
		if s.Language == "go" && s.Reason != "internal error" {
			t.Fatalf("expected recovered panic reason 'internal error', got %+v", s)
		}
		if s.Language == "typescript" && s.Reason != "language server unavailable" {
			t.Fatalf("expected sanitized start error reason, got %+v", s)
		}
	}

	st, err := mgr.WorkspaceStatus(t.Context(), engine.StatusRequest{Workspace: ws})
	if err != nil {
		t.Fatalf("WorkspaceStatus: %v", err)
	}
	for _, s := range st.Servers {
		if strings.Contains(s.LastError, "/home/alice") || strings.Contains(s.LastError, "secret") {
			t.Fatalf("WorkspaceStatus LastError leaked raw details: %+v", s)
		}
	}
}
