package lsp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/webtile-oss/focus/internal/config"
	"github.com/webtile-oss/focus/internal/ferr"
)

type pipeRWC struct {
	r      *io.PipeReader
	w      *io.PipeWriter
	onDone func()
}

func (p *pipeRWC) Read(b []byte) (int, error) {
	return p.r.Read(b)
}

func (p *pipeRWC) Write(b []byte) (int, error) {
	return p.w.Write(b)
}

func (p *pipeRWC) Close() error {
	_ = p.w.Close()
	err := p.r.Close()
	if p.onDone != nil {
		p.onDone()
	}
	return err
}

type fakeLSPServer struct {
	r       *io.PipeReader
	w       *io.PipeWriter
	writeMu sync.Mutex

	mu               sync.Mutex
	initParams       InitializeParams
	initCapsRaw      json.RawMessage
	serverCaps       ServerCapabilities
	opened           map[string]TextDocumentItem
	versions         map[string]int
	closedURIs       []string
	watchedEvents    []FileEvent
	onDidClose       func(DidCloseTextDocumentParams, *fakeLSPServer)
	shutdownSeen     bool
	shutdownRaw      []byte
	exitSeen         bool
	onPull           func(DocumentDiagnosticParams) (DocumentDiagnosticReport, *RPCError, time.Duration)
	onExecuteCommand func(ExecuteCommandParams, *fakeLSPServer) (any, *RPCError, time.Duration)
	onDidOpen        func(DidOpenTextDocumentParams, *fakeLSPServer)
	onDidChange      func(DidChangeTextDocumentParams, *fakeLSPServer)
	onDefinition     func(TextDocumentPositionParams) any
	onReferences     func(ReferenceParams) any
	onHover          func(TextDocumentPositionParams) any
	onDocSymbols     func(DocumentSymbolParams) any
	onWorkSymbols    func(WorkspaceSymbolParams) any

	done chan struct{}
}

func startFakeLSP(t *testing.T, configure func(*fakeLSPServer), opts ClientOptions) (*Client, *fakeLSPServer) {
	t.Helper()

	clientR, serverW := io.Pipe()
	serverR, clientW := io.Pipe()

	srv := &fakeLSPServer{
		r:        serverR,
		w:        serverW,
		opened:   make(map[string]TextDocumentItem),
		versions: make(map[string]int),
		done:     make(chan struct{}),
	}
	if configure != nil {
		configure(srv)
	}
	go srv.serve()

	rwc := &pipeRWC{
		r: clientR,
		w: clientW,
		onDone: func() {
			_ = serverW.Close()
			_ = serverR.Close()
		},
	}

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()

	client, err := NewClientFromStreams(ctx, rwc, opts)
	if err != nil {
		_ = rwc.Close()
		<-srv.done
		t.Fatalf("NewClientFromStreams failed: %v", err)
	}
	t.Cleanup(func() {
		shutCtx, shutCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer shutCancel()
		_ = client.Shutdown(shutCtx)
		_ = serverW.Close()
		_ = serverR.Close()
		<-srv.done
	})
	return client, srv
}

func (s *fakeLSPServer) sendNotification(method string, params any) {
	body, err := json.Marshal(rpcNotificationOut{
		JSONRPC: "2.0",
		Method:  method,
		Params:  params,
	})
	if err != nil {
		return
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_ = WriteFrame(s.w, body)
}

func (s *fakeLSPServer) sendResponse(id json.RawMessage, result any, rpcErr *RPCError) {
	out := rpcResponseOut{
		JSONRPC: "2.0",
		ID:      id,
	}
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
	_ = WriteFrame(s.w, body)
}

func (s *fakeLSPServer) serve() {
	defer close(s.done)
	br := bufio.NewReader(s.r)
	for {
		body, err := ReadFrame(br)
		if err != nil {
			return
		}
		var msg rpcInbound
		if err := json.Unmarshal(body, &msg); err != nil {
			continue
		}
		switch msg.Method {
		case "initialize":
			var p InitializeParams
			_ = json.Unmarshal(msg.Params, &p)
			s.mu.Lock()
			s.initParams = p
			s.initCapsRaw = append(json.RawMessage(nil), msg.Params...)
			caps := s.serverCaps
			s.mu.Unlock()
			s.sendResponse(msg.ID, InitializeResult{
				Capabilities: caps,
				ServerInfo:   &ServerInfo{Name: "fake-lsp", Version: "0.1"},
			}, nil)

		case "initialized":
			// No response for notifications.

		case "textDocument/didOpen":
			var p DidOpenTextDocumentParams
			_ = json.Unmarshal(msg.Params, &p)
			s.mu.Lock()
			s.opened[p.TextDocument.URI] = p.TextDocument
			s.versions[p.TextDocument.URI] = p.TextDocument.Version
			fn := s.onDidOpen
			s.mu.Unlock()
			if fn != nil {
				go fn(p, s)
			}

		case "textDocument/didChange":
			var p DidChangeTextDocumentParams
			_ = json.Unmarshal(msg.Params, &p)
			s.mu.Lock()
			if doc, ok := s.opened[p.TextDocument.URI]; ok {
				doc.Version = p.TextDocument.Version
				if len(p.ContentChanges) > 0 {
					doc.Text = p.ContentChanges[len(p.ContentChanges)-1].Text
				}
				s.opened[p.TextDocument.URI] = doc
			}
			s.versions[p.TextDocument.URI] = p.TextDocument.Version
			fn := s.onDidChange
			s.mu.Unlock()
			if fn != nil {
				go fn(p, s)
			}

		case "textDocument/didClose":
			var p DidCloseTextDocumentParams
			_ = json.Unmarshal(msg.Params, &p)
			s.mu.Lock()
			delete(s.opened, p.TextDocument.URI)
			s.closedURIs = append(s.closedURIs, p.TextDocument.URI)
			closeFn := s.onDidClose
			s.mu.Unlock()
			if closeFn != nil {
				go closeFn(p, s)
			}

		case "workspace/didChangeWatchedFiles":
			var p DidChangeWatchedFilesParams
			_ = json.Unmarshal(msg.Params, &p)
			s.mu.Lock()
			s.watchedEvents = append(s.watchedEvents, p.Changes...)
			s.mu.Unlock()

		case "textDocument/diagnostic":
			var p DocumentDiagnosticParams
			_ = json.Unmarshal(msg.Params, &p)
			s.mu.Lock()
			fn := s.onPull
			s.mu.Unlock()
			go func(id json.RawMessage, params DocumentDiagnosticParams) {
				if fn == nil {
					s.sendResponse(id, DocumentDiagnosticReport{Kind: DiagnosticReportKindFull}, nil)
					return
				}
				rep, rpcErr, delay := fn(params)
				if delay > 0 {
					timer := time.NewTimer(delay)
					select {
					case <-s.done:
						timer.Stop()
						return
					case <-timer.C:
					}
				}
				s.sendResponse(id, rep, rpcErr)
			}(append(json.RawMessage(nil), msg.ID...), p)

		case "workspace/executeCommand":
			var p ExecuteCommandParams
			_ = json.Unmarshal(msg.Params, &p)
			s.mu.Lock()
			fn := s.onExecuteCommand
			s.mu.Unlock()
			go func(id json.RawMessage, params ExecuteCommandParams) {
				if fn == nil {
					s.sendResponse(id, nil, nil)
					return
				}
				res, rpcErr, delay := fn(params, s)
				if delay > 0 {
					timer := time.NewTimer(delay)
					select {
					case <-s.done:
						timer.Stop()
						return
					case <-timer.C:
					}
				}
				s.sendResponse(id, res, rpcErr)
			}(append(json.RawMessage(nil), msg.ID...), p)

		case "textDocument/definition":
			var p TextDocumentPositionParams
			_ = json.Unmarshal(msg.Params, &p)
			s.mu.Lock()
			fn := s.onDefinition
			s.mu.Unlock()
			if fn != nil {
				s.sendResponse(msg.ID, fn(p), nil)
			} else {
				s.sendResponse(msg.ID, nil, nil)
			}

		case "textDocument/references":
			var p ReferenceParams
			_ = json.Unmarshal(msg.Params, &p)
			s.mu.Lock()
			fn := s.onReferences
			s.mu.Unlock()
			if fn != nil {
				s.sendResponse(msg.ID, fn(p), nil)
			} else {
				s.sendResponse(msg.ID, nil, nil)
			}

		case "textDocument/hover":
			var p TextDocumentPositionParams
			_ = json.Unmarshal(msg.Params, &p)
			s.mu.Lock()
			fn := s.onHover
			s.mu.Unlock()
			if fn != nil {
				s.sendResponse(msg.ID, fn(p), nil)
			} else {
				s.sendResponse(msg.ID, nil, nil)
			}

		case "textDocument/documentSymbol":
			var p DocumentSymbolParams
			_ = json.Unmarshal(msg.Params, &p)
			s.mu.Lock()
			fn := s.onDocSymbols
			s.mu.Unlock()
			if fn != nil {
				s.sendResponse(msg.ID, fn(p), nil)
			} else {
				s.sendResponse(msg.ID, nil, nil)
			}

		case "workspace/symbol":
			var p WorkspaceSymbolParams
			_ = json.Unmarshal(msg.Params, &p)
			s.mu.Lock()
			fn := s.onWorkSymbols
			s.mu.Unlock()
			if fn != nil {
				s.sendResponse(msg.ID, fn(p), nil)
			} else {
				s.sendResponse(msg.ID, nil, nil)
			}

		case "shutdown":
			s.mu.Lock()
			s.shutdownSeen = true
			s.shutdownRaw = append([]byte(nil), body...)
			s.mu.Unlock()
			s.sendResponse(msg.ID, nil, nil)

		case "exit":
			s.mu.Lock()
			s.exitSeen = true
			s.mu.Unlock()
			return
		}
	}
}

func writeTempFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
	return p
}

func TestClientPullDiagnostics(t *testing.T) {
	ws := t.TempDir()
	file := writeTempFile(t, ws, "app.ts", "const emoji = \"🚀\"; const bad: number = \"oops\";\n")

	var modeMu sync.Mutex
	mode := "errors"

	client, srv := startFakeLSP(t, func(s *fakeLSPServer) {
		s.serverCaps = ServerCapabilities{
			DiagnosticProvider: json.RawMessage(`{"interFileDependencies":true,"workspaceDiagnostics":false}`),
		}
		s.onPull = func(p DocumentDiagnosticParams) (DocumentDiagnosticReport, *RPCError, time.Duration) {
			modeMu.Lock()
			cur := mode
			modeMu.Unlock()
			switch cur {
			case "errors":
				return DocumentDiagnosticReport{
					Kind:     DiagnosticReportKindFull,
					ResultID: "res-1",
					Items: []Diagnostic{{
						Range: Range{
							Start: Position{Line: 0, Character: 27},
							End:   Position{Line: 0, Character: 30},
						},
						Severity: SeverityError,
						Code:     2322,
						Source:   "ts",
						Message:  "Type 'string' is not assignable to type 'number'.",
					}},
				}, nil, 0
			case "unchanged":
				if p.PreviousResultID == "" {
					t.Errorf("expected previousResultId to be sent on subsequent pull")
				}
				return DocumentDiagnosticReport{
					Kind:     DiagnosticReportKindUnchanged,
					ResultID: p.PreviousResultID,
				}, nil, 0
			case "clean":
				return DocumentDiagnosticReport{
					Kind:     DiagnosticReportKindFull,
					ResultID: "res-2",
					Items:    nil,
				}, nil, 0
			case "timeout":
				return DocumentDiagnosticReport{Kind: DiagnosticReportKindFull}, nil, 400 * time.Millisecond
			default:
				return DocumentDiagnosticReport{Kind: DiagnosticReportKindFull}, nil, 0
			}
		}
	}, ClientOptions{
		Workspace:  ws,
		Language:   "typescript",
		ServerName: "tsgo",
		Settle:     SettlePull,
		Config:     config.Default(),
	})

	if client.SettleStrategy() != SettlePull {
		t.Fatalf("SettleStrategy = %q, want pull", client.SettleStrategy())
	}
	srv.mu.Lock()
	hasPullCap := bytes.Contains(srv.initCapsRaw, []byte(`"diagnostic"`))
	srv.mu.Unlock()
	if !hasPullCap {
		t.Fatal("pull client must advertise textDocument.diagnostic capability")
	}

	ctx := t.Context()

	// 1. Full report with errors -> StatusFound
	out, err := client.CheckDiagnostics(ctx, []string{file}, time.Second)
	if err != nil {
		t.Fatalf("CheckDiagnostics(errors) err: %v", err)
	}
	if out.Status != StatusFound || len(out.Diagnostics) != 1 {
		t.Fatalf("expected StatusFound with 1 diagnostic, got %+v", out)
	}
	d := out.Diagnostics[0]
	// UTF-16 offset 27 after '🚀' (2 UTF-16 units) corresponds to 1-based rune column 27.
	if d.Line != 1 || d.Column != 27 || d.Severity != "error" || d.Code != "2322" || d.Source != "ts" {
		t.Fatalf("unexpected normalized diagnostic: %+v", d)
	}

	// 2. Unchanged report preserves cached error -> StatusFound
	modeMu.Lock()
	mode = "unchanged"
	modeMu.Unlock()
	out, err = client.CheckDiagnostics(ctx, []string{file}, time.Second)
	if err != nil {
		t.Fatalf("CheckDiagnostics(unchanged with error) err: %v", err)
	}
	if out.Status != StatusFound || len(out.Diagnostics) != 1 {
		t.Fatalf("expected StatusFound from cached unchanged report, got %+v", out)
	}

	// 3. Full empty report -> StatusClean
	modeMu.Lock()
	mode = "clean"
	modeMu.Unlock()
	out, err = client.CheckDiagnostics(ctx, []string{file}, time.Second)
	if err != nil {
		t.Fatalf("CheckDiagnostics(clean) err: %v", err)
	}
	if out.Status != StatusClean || len(out.Diagnostics) != 0 {
		t.Fatalf("expected StatusClean, got %+v", out)
	}

	// 4. Unchanged after clean -> StatusClean
	modeMu.Lock()
	mode = "unchanged"
	modeMu.Unlock()
	out, err = client.CheckDiagnostics(ctx, []string{file}, time.Second)
	if err != nil {
		t.Fatalf("CheckDiagnostics(unchanged clean) err: %v", err)
	}
	if out.Status != StatusClean || len(out.Diagnostics) != 0 {
		t.Fatalf("expected StatusClean from cached unchanged empty report, got %+v", out)
	}

	// 5. Timeout -> StatusUnknown (never StatusClean)
	modeMu.Lock()
	mode = "timeout"
	modeMu.Unlock()
	out, err = client.CheckDiagnostics(ctx, []string{file}, 60*time.Millisecond)
	if err != nil {
		t.Fatalf("CheckDiagnostics(timeout) err: %v", err)
	}
	if out.Status != StatusUnknown || out.Reason == "" {
		t.Fatalf("expected StatusUnknown with reason on pull timeout, got %+v", out)
	}
}

func TestClientGoplsBarrierSettle(t *testing.T) {
	ws := t.TempDir()
	file := writeTempFile(t, ws, "main.go", "package main\nfunc main() { var x int = \"bad\" }\n")

	var modeMu sync.Mutex
	mode := "found"

	client, _ := startFakeLSP(t, func(s *fakeLSPServer) {
		s.serverCaps = ServerCapabilities{
			ExecuteCommandProvider: &ExecuteCommandOptions{
				Commands: []string{"gopls.diagnose_files"},
			},
		}
		s.onExecuteCommand = func(p ExecuteCommandParams, srv *fakeLSPServer) (any, *RPCError, time.Duration) {
			if p.Command != "gopls.diagnose_files" {
				return nil, &RPCError{Code: -32601, Message: "unknown command"}, 0
			}
			modeMu.Lock()
			cur := mode
			modeMu.Unlock()

			uri := PathToURI(file)
			srv.mu.Lock()
			ver := srv.versions[uri]
			srv.mu.Unlock()

			switch cur {
			case "found":
				srv.sendNotification("textDocument/publishDiagnostics", PublishDiagnosticsParams{
					URI:     uri,
					Version: &ver,
					Diagnostics: []Diagnostic{{
						Range:    Range{Start: Position{Line: 1, Character: 26}, End: Position{Line: 1, Character: 31}},
						Severity: SeverityError,
						Source:   "compiler",
						Message:  "cannot use \"bad\" as int value",
					}},
				})
				return nil, nil, 0
			case "clean":
				srv.sendNotification("textDocument/publishDiagnostics", PublishDiagnosticsParams{
					URI:         uri,
					Version:     &ver,
					Diagnostics: []Diagnostic{},
				})
				return nil, nil, 0
			case "timeout":
				return nil, nil, 300 * time.Millisecond
			default:
				return nil, nil, 0
			}
		}
	}, ClientOptions{
		Workspace:  ws,
		Language:   "go",
		ServerName: "gopls",
		Settle:     SettleGoplsBarrier,
		Config:     config.Default(),
	})

	if client.SettleStrategy() != SettleGoplsBarrier {
		t.Fatalf("SettleStrategy = %q, want gopls_barrier", client.SettleStrategy())
	}

	ctx := t.Context()
	out, err := client.CheckDiagnostics(ctx, []string{file}, time.Second)
	if err != nil {
		t.Fatalf("CheckDiagnostics(gopls found) err: %v", err)
	}
	if out.Status != StatusFound || len(out.Diagnostics) != 1 || out.SettleMethod != string(SettleGoplsBarrier) {
		t.Fatalf("expected StatusFound via gopls_barrier, got %+v", out)
	}

	// Fix file on disk and settle to clean.
	writeTempFile(t, ws, "main.go", "package main\nfunc main() { var x int = 42; _ = x }\n")
	modeMu.Lock()
	mode = "clean"
	modeMu.Unlock()

	out, err = client.CheckDiagnostics(ctx, []string{file}, time.Second)
	if err != nil {
		t.Fatalf("CheckDiagnostics(gopls clean) err: %v", err)
	}
	if out.Status != StatusClean || len(out.Diagnostics) != 0 {
		t.Fatalf("expected StatusClean after fix, got %+v", out)
	}

	// Timeout on executeCommand -> StatusUnknown.
	modeMu.Lock()
	mode = "timeout"
	modeMu.Unlock()
	out, err = client.CheckDiagnostics(ctx, []string{file}, 60*time.Millisecond)
	if err != nil {
		t.Fatalf("CheckDiagnostics(gopls timeout) err: %v", err)
	}
	if out.Status != StatusUnknown {
		t.Fatalf("expected StatusUnknown on gopls barrier timeout, got %+v", out)
	}
}

func TestClientPushDiagnosticsStaleTimeoutAndProgress(t *testing.T) {
	ws := t.TempDir()
	file := writeTempFile(t, ws, "app.py", "x: int = 'bad'\n")
	fileURI := PathToURI(file)

	cfg := config.Default()
	cfg.PushDebounce = 30 * time.Millisecond

	client, srv := startFakeLSP(t, func(_ *fakeLSPServer) {
		// Deliberately silent on didOpen/didChange so the test controls every push notification.
	}, ClientOptions{
		Workspace:  ws,
		Language:   "python",
		ServerName: "basedpyright-langserver",
		Settle:     SettlePush,
		Config:     cfg,
	})

	// Push server must NOT receive textDocument.diagnostic capability (pyright stops pushing if present).
	srv.mu.Lock()
	hasPullCap := bytes.Contains(srv.initCapsRaw, []byte(`"diagnostic"`))
	srv.mu.Unlock()
	if hasPullCap {
		t.Fatal("push client must not advertise textDocument.diagnostic capability")
	}

	ctx := t.Context()

	// 1. Silent push server timing out MUST return StatusUnknown, NEVER StatusClean!
	out, err := client.CheckDiagnostics(ctx, []string{file}, 90*time.Millisecond)
	if err != nil {
		t.Fatalf("CheckDiagnostics(silent) err: %v", err)
	}
	if out.Status != StatusUnknown {
		t.Fatalf("silent push timeout returned %q, MUST be StatusUnknown", out.Status)
	}

	// 2. Edit file (bumps to version 2). Push stale version=1 diagnostics -> MUST be rejected!
	writeTempFile(t, ws, "app.py", "x: int = 123\n")
	srv.mu.Lock()
	srv.onDidChange = func(_ DidChangeTextDocumentParams, s *fakeLSPServer) {
		staleVer := 1
		s.sendNotification("textDocument/publishDiagnostics", PublishDiagnosticsParams{
			URI:     fileURI,
			Version: &staleVer,
			Diagnostics: []Diagnostic{{
				Range:    Range{Start: Position{Line: 0, Character: 0}, End: Position{Line: 0, Character: 5}},
				Severity: SeverityError,
				Message:  "stale v1 error",
			}},
		})
	}
	srv.mu.Unlock()
	out, err = client.CheckDiagnostics(ctx, []string{file}, 110*time.Millisecond)
	srv.mu.Lock()
	srv.onDidChange = nil
	srv.mu.Unlock()
	if err != nil {
		t.Fatalf("CheckDiagnostics(stale) err: %v", err)
	}
	if out.Status != StatusUnknown || len(out.Diagnostics) != 0 {
		t.Fatalf("stale version push must be rejected and yield StatusUnknown, got %+v", out)
	}

	// 3. $/progress active blocks settle until "end" arrives!
	srv.sendNotification("$/progress", ProgressParams{
		Token: json.RawMessage(`"idx-1"`),
		Value: WorkDoneProgressValue{Kind: "begin", Title: "Indexing"},
	})
	// Wait briefly so the progress notification is processed.
	deadline := time.Now().Add(time.Second)
	for !client.IsIndexing() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !client.IsIndexing() {
		t.Fatal("expected IsIndexing()=true while $/progress token is active")
	}

	// Send matching version=2 clean diagnostics while $/progress is STILL active.
	ver2 := 2
	srv.sendNotification("textDocument/publishDiagnostics", PublishDiagnosticsParams{
		URI:         fileURI,
		Version:     &ver2,
		Diagnostics: []Diagnostic{},
	})

	// While $/progress has not ended, CheckDiagnostics must time out as StatusUnknown.
	out, err = client.CheckDiagnostics(ctx, []string{file}, 90*time.Millisecond)
	if err != nil {
		t.Fatalf("CheckDiagnostics(while indexing) err: %v", err)
	}
	if out.Status != StatusUnknown {
		t.Fatalf("expected StatusUnknown while $/progress is active, got %+v", out)
	}

	// Now send $/progress end asynchronously during CheckDiagnostics and verify clean settle!
	go func() {
		timer := time.NewTimer(35 * time.Millisecond)
		defer timer.Stop()
		select {
		case <-srv.done:
			return
		case <-timer.C:
		}
		srv.sendNotification("$/progress", ProgressParams{
			Token: json.RawMessage(`"idx-1"`),
			Value: WorkDoneProgressValue{Kind: "end"},
		})
	}()
	out, err = client.CheckDiagnostics(ctx, []string{file}, time.Second)
	if err != nil {
		t.Fatalf("CheckDiagnostics(after progress end) err: %v", err)
	}
	if out.Status != StatusClean || len(out.Diagnostics) != 0 {
		t.Fatalf("expected StatusClean after matching push and $/progress end, got %+v", out)
	}
	if client.IsIndexing() {
		t.Fatal("expected IsIndexing()=false after $/progress end")
	}
}

func TestClientSyncDocumentDiskDriftAndLRUEviction(t *testing.T) {
	ws := t.TempDir()
	fileA := writeTempFile(t, ws, "a.go", "package p\nvar a = 1\n")
	fileB := writeTempFile(t, ws, "b.go", "package p\nvar b = 2\n")
	fileC := writeTempFile(t, ws, "c.go", "package p\nvar c = 3\n")

	cfg := config.Default()
	cfg.MaxOpenDocs = 2

	client, srv := startFakeLSP(t, nil, ClientOptions{
		Workspace:  ws,
		Language:   "go",
		ServerName: "fake-gopls",
		Settle:     SettlePush,
		Config:     cfg,
	})

	ctx := t.Context()

	// Open A -> v1, changed=true
	uriA, ver, txt, changed, err := client.SyncDocument(ctx, fileA)
	if err != nil || ver != 1 || !changed || txt != "package p\nvar a = 1\n" {
		t.Fatalf("initial SyncDocument(A) = (%q, %d, %q, %v, %v)", uriA, ver, txt, changed, err)
	}

	// Re-sync unmodified A -> v1, changed=false
	_, ver, _, changed, err = client.SyncDocument(ctx, fileA)
	if err != nil || ver != 1 || changed {
		t.Fatalf("unmodified SyncDocument(A) = (ver=%d, changed=%v, err=%v), want (1, false, nil)", ver, changed, err)
	}

	// Disk drift with SAME byte length and preserved mtime -> hash change still triggers didChange v2!
	infoBefore, err := os.Stat(fileA)
	if err != nil {
		t.Fatal(err)
	}
	writeTempFile(t, ws, "a.go", "package p\nvar a = 9\n")
	_ = os.Chtimes(fileA, infoBefore.ModTime(), infoBefore.ModTime())

	_, ver, txt, changed, err = client.SyncDocument(ctx, fileA)
	if err != nil || ver != 2 || !changed || txt != "package p\nvar a = 9\n" {
		t.Fatalf("disk-drift SyncDocument(A) = (ver=%d, txt=%q, changed=%v, err=%v), want v2 changed", ver, txt, changed, err)
	}

	// Open B (open: A, B; count=2), then touch A so B becomes least recently used, then open C -> B evicted!
	uriB, _, _, _, err := client.SyncDocument(ctx, fileB)
	if err != nil {
		t.Fatalf("SyncDocument(B): %v", err)
	}
	if _, _, _, _, err := client.SyncDocument(ctx, fileA); err != nil {
		t.Fatalf("touch SyncDocument(A): %v", err)
	}
	if _, _, _, _, err := client.SyncDocument(ctx, fileC); err != nil {
		t.Fatalf("SyncDocument(C): %v", err)
	}
	if client.OpenDocCount() != 2 {
		t.Fatalf("OpenDocCount() = %d, want 2", client.OpenDocCount())
	}

	// Wait briefly for server to receive didClose notification for B.
	deadline := time.Now().Add(time.Second)
	var closed []string
	for time.Now().Before(deadline) {
		srv.mu.Lock()
		closed = append([]string(nil), srv.closedURIs...)
		srv.mu.Unlock()
		if len(closed) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(closed) != 1 || closed[0] != uriB {
		t.Fatalf("expected LRU eviction didClose for B (%q), got %v", uriB, closed)
	}
}

func TestClientNavigationSymbolsAndCleanShutdown(t *testing.T) {
	ws := t.TempDir()
	file := writeTempFile(t, ws, "lib.go", "package lib\nfunc Greet(name string) string { return name }\n")
	fileURI := PathToURI(file)

	var seenIncludeDecl bool
	client, srv := startFakeLSP(t, func(s *fakeLSPServer) {
		s.onDefinition = func(_ TextDocumentPositionParams) any {
			return []LocationLink{{
				TargetURI:            fileURI,
				TargetRange:          Range{Start: Position{Line: 1, Character: 0}, End: Position{Line: 1, Character: 46}},
				TargetSelectionRange: Range{Start: Position{Line: 1, Character: 5}, End: Position{Line: 1, Character: 10}},
			}}
		}
		s.onReferences = func(p ReferenceParams) any {
			seenIncludeDecl = p.Context.IncludeDeclaration
			return []Location{{
				URI:   fileURI,
				Range: Range{Start: Position{Line: 1, Character: 5}, End: Position{Line: 1, Character: 10}},
			}}
		}
		s.onHover = func(_ TextDocumentPositionParams) any {
			return Hover{
				Contents: json.RawMessage(`{"kind":"markdown","value":"func Greet(name string) string"}`),
			}
		}
		s.onDocSymbols = func(_ DocumentSymbolParams) any {
			return []DocumentSymbol{{
				Name:           "Greet",
				Detail:         "func(string) string",
				Kind:           SymbolKindFunction,
				Range:          Range{Start: Position{Line: 1, Character: 0}, End: Position{Line: 1, Character: 46}},
				SelectionRange: Range{Start: Position{Line: 1, Character: 5}, End: Position{Line: 1, Character: 10}},
			}}
		}
		s.onWorkSymbols = func(_ WorkspaceSymbolParams) any {
			return []SymbolInformation{{
				Name:          "Greet",
				Kind:          SymbolKindFunction,
				ContainerName: "lib",
				Location: Location{
					URI:   fileURI,
					Range: Range{Start: Position{Line: 1, Character: 5}, End: Position{Line: 1, Character: 10}},
				},
			}}
		}
	}, ClientOptions{
		Workspace:  ws,
		Language:   "go",
		ServerName: "fake-lsp",
		Settle:     SettlePush,
		Config:     config.Default(),
	})

	ctx := t.Context()
	pos := Position{Line: 1, Character: 5}

	defs, err := client.Definition(ctx, file, pos)
	if err != nil || len(defs) != 1 || defs[0].URI != fileURI || defs[0].Range.Start.Character != 5 {
		t.Fatalf("Definition = (%+v, %v)", defs, err)
	}

	refs, err := client.References(ctx, file, pos, true)
	if err != nil || len(refs) != 1 || !seenIncludeDecl {
		t.Fatalf("References = (%+v, %v), includeDecl=%v", refs, err, seenIncludeDecl)
	}

	hover, err := client.Hover(ctx, file, pos)
	if err != nil || hover == nil || hover.Text() != "func Greet(name string) string" {
		t.Fatalf("Hover = (%+v, %v)", hover, err)
	}

	docSyms, err := client.DocumentSymbols(ctx, file)
	if err != nil || len(docSyms) != 1 || docSyms[0].Name != "Greet" || docSyms[0].Kind != SymbolKindFunction {
		t.Fatalf("DocumentSymbols = (%+v, %v)", docSyms, err)
	}

	wsSyms, err := client.WorkspaceSymbols(ctx, "Greet")
	if err != nil || len(wsSyms) != 1 || wsSyms[0].ContainerName != "lib" {
		t.Fatalf("WorkspaceSymbols = (%+v, %v)", wsSyms, err)
	}

	if client.LastActivity().IsZero() || client.ServerName() != "fake-lsp" {
		t.Fatalf("unexpected client metadata: lastActivity=%v serverName=%q", client.LastActivity(), client.ServerName())
	}

	// Verify Shutdown sends shutdown with NO "params" key followed by exit.
	if err := client.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown error: %v", err)
	}
	<-srv.done
	srv.mu.Lock()
	shutSeen := srv.shutdownSeen
	shutRaw := srv.shutdownRaw
	exitSeen := srv.exitSeen
	srv.mu.Unlock()
	if !shutSeen || !exitSeen {
		t.Fatalf("expected shutdownSeen=%v exitSeen=%v both true", shutSeen, exitSeen)
	}
	if bytes.Contains(shutRaw, []byte(`"params"`)) {
		t.Fatalf("shutdown request must omit params field (rust-analyzer compatibility): %s", shutRaw)
	}
}

func TestClientSyncDocumentRejectsOversizedFile(t *testing.T) {
	ws := t.TempDir()
	bigPath := filepath.Join(ws, "huge.go")
	bigData := make([]byte, maxSyncFileBytes+1)
	if err := os.WriteFile(bigPath, bigData, 0o600); err != nil {
		t.Fatalf("write huge.go: %v", err)
	}

	client, _ := startFakeLSP(t, nil, ClientOptions{
		Workspace:  ws,
		Language:   "go",
		ServerName: "fake-gopls",
		Settle:     SettlePush,
		Config:     config.Default(),
	})

	_, _, _, _, err := client.SyncDocument(t.Context(), bigPath)
	if err == nil {
		t.Fatal("expected SyncDocument to reject file > 2 MiB")
	}
	if code, ok := ferr.CodeOf(err); !ok || code != ferr.CodeInvalidRequest {
		t.Fatalf("SyncDocument(>2MiB) err = %v (code %q), want INVALID_REQUEST", err, code)
	}
}

func TestClientCapabilitiesDeepClone(t *testing.T) {
	ws := t.TempDir()
	client, _ := startFakeLSP(t, func(s *fakeLSPServer) {
		s.serverCaps = ServerCapabilities{
			DiagnosticProvider: json.RawMessage(`{"interFileDependencies":true}`),
			ExecuteCommandProvider: &ExecuteCommandOptions{
				Commands: []string{"gopls.diagnose_files"},
			},
		}
	}, ClientOptions{
		Workspace:  ws,
		Language:   "go",
		ServerName: "fake-gopls",
		Settle:     SettleGoplsBarrier,
		Config:     config.Default(),
	})

	caps1 := client.Capabilities()
	caps1.ExecuteCommandProvider.Commands[0] = "mutated.cmd"
	caps1.DiagnosticProvider[0] = 'X'

	caps2 := client.Capabilities()
	if !caps2.SupportsCommand("gopls.diagnose_files") {
		t.Fatalf("mutating returned Capabilities altered client commands: %+v", caps2.ExecuteCommandProvider)
	}
	if string(caps2.DiagnosticProvider) != `{"interFileDependencies":true}` {
		t.Fatalf("mutating returned Capabilities altered DiagnosticProvider: %q", string(caps2.DiagnosticProvider))
	}
}

func TestClientShutdownUnblocksWedgedPipe(t *testing.T) {
	ws := t.TempDir()
	clientR, serverW := io.Pipe()
	serverR, clientW := io.Pipe()

	rwc := &pipeRWC{
		r: clientR,
		w: clientW,
		onDone: func() {
			_ = serverW.Close()
			_ = serverR.Close()
		},
	}

	// Server handles initialize + initialized, then stops reading serverR (simulating a wedged server).
	initDone := make(chan struct{})
	go func() {
		defer close(initDone)
		br := bufio.NewReader(serverR)
		body, err := ReadFrame(br)
		if err != nil {
			return
		}
		var req rpcInbound
		if err := json.Unmarshal(body, &req); err != nil {
			return
		}
		resBytes, _ := json.Marshal(InitializeResult{ServerInfo: &ServerInfo{Name: "wedged-lsp"}})
		respBytes, _ := json.Marshal(rpcResponseOut{JSONRPC: "2.0", ID: req.ID, Result: resBytes})
		_ = WriteFrame(serverW, respBytes)
		// Consume "initialized" notification, then wedge completely (stop reading serverR).
		_, _ = ReadFrame(br)
	}()

	initCtx, initCancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer initCancel()
	client, err := NewClientFromStreams(initCtx, rwc, ClientOptions{
		Workspace:  ws,
		Language:   "go",
		ServerName: "wedged-lsp",
		Settle:     SettlePush,
		Config:     config.Default(),
	})
	if err != nil {
		t.Fatalf("NewClientFromStreams: %v", err)
	}
	<-initDone

	shutCtx, shutCancel := context.WithTimeout(t.Context(), 80*time.Millisecond)
	defer shutCancel()
	done := make(chan error, 1)
	go func() {
		done <- client.Shutdown(shutCtx)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Client.Shutdown deadlocked on wedged LSP pipe")
	}
}
