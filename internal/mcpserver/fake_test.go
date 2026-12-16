package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"reflect"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/webtile-oss/focus/internal/engine"
)

type fakeBackend struct {
	mu              sync.Mutex
	lastDiagnostics engine.DiagnosticsRequest
	lastDefinition  engine.LocationRequest
	lastReferences  engine.ReferencesRequest
	lastHover       engine.LocationRequest
	lastSymbols     engine.SymbolsRequest
	lastStatus      engine.StatusRequest

	diagnosticsFn func(context.Context, engine.DiagnosticsRequest) (*engine.DiagnosticsResult, error)
	definitionFn  func(context.Context, engine.LocationRequest) (*engine.LocationsResult, error)
	referencesFn  func(context.Context, engine.ReferencesRequest) (*engine.LocationsResult, error)
	hoverFn       func(context.Context, engine.LocationRequest) (*engine.HoverResult, error)
	symbolsFn     func(context.Context, engine.SymbolsRequest) (*engine.SymbolsResult, error)
	statusFn      func(context.Context, engine.StatusRequest) (*engine.StatusResult, error)
}

func okBackend() *fakeBackend {
	return &fakeBackend{}
}

func (f *fakeBackend) Diagnostics(ctx context.Context, req engine.DiagnosticsRequest) (*engine.DiagnosticsResult, error) {
	f.mu.Lock()
	f.lastDiagnostics = req
	fn := f.diagnosticsFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return &engine.DiagnosticsResult{
		Success:   true,
		Workspace: "/repo",
		Status:    engine.StatusClean,
		Mode:      "delta",
		Diagnostics: []engine.Diagnostic{
			{
				File:     "main.go",
				Line:     10,
				Column:   5,
				Severity: "error",
				Message:  "type List<int> & Map<string, int> mismatch",
			},
		},
		TotalCount: 1,
		Servers: []engine.ServerCheckStatus{
			{Language: "go", Server: "gopls", Status: engine.StatusClean, SettleMethod: "pull", DurationMs: 12},
		},
		DurationMs: 15,
	}, nil
}

func (f *fakeBackend) Definition(ctx context.Context, req engine.LocationRequest) (*engine.LocationsResult, error) {
	f.mu.Lock()
	f.lastDefinition = req
	fn := f.definitionFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return &engine.LocationsResult{
		Success:        true,
		Workspace:      "/repo",
		ResolvedSymbol: req.Symbol,
		ResolvedLine:   req.Line,
		ResolvedColumn: max(req.Column, 7),
		Hits: []engine.LocationHit{
			{File: "def.go", Line: 4, Column: 6, EnclosingSymbol: "ServeHTTP", Snippet: "func ServeHTTP(w, r) {}"},
		},
		TotalCount: 1,
		Server:     "gopls",
		DurationMs: 8,
	}, nil
}

func (f *fakeBackend) References(ctx context.Context, req engine.ReferencesRequest) (*engine.LocationsResult, error) {
	f.mu.Lock()
	f.lastReferences = req
	fn := f.referencesFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return &engine.LocationsResult{
		Success:        true,
		Workspace:      "/repo",
		ResolvedSymbol: req.Symbol,
		ResolvedLine:   req.Line,
		ResolvedColumn: max(req.Column, 7),
		Hits: []engine.LocationHit{
			{File: "caller.go", Line: 21, Column: 10, EnclosingSymbol: "main", Snippet: "h.ServeHTTP(w, r)"},
		},
		TotalCount: 1,
		Server:     "gopls",
		DurationMs: 9,
	}, nil
}

func (f *fakeBackend) Hover(ctx context.Context, req engine.LocationRequest) (*engine.HoverResult, error) {
	f.mu.Lock()
	f.lastHover = req
	fn := f.hoverFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return &engine.HoverResult{
		Success:        true,
		Workspace:      "/repo",
		ResolvedSymbol: req.Symbol,
		ResolvedLine:   req.Line,
		ResolvedColumn: max(req.Column, 7),
		Contents:       "func ServeHTTP(w http.ResponseWriter, r *http.Request)",
		Server:         "gopls",
		DurationMs:     5,
	}, nil
}

func (f *fakeBackend) Symbols(ctx context.Context, req engine.SymbolsRequest) (*engine.SymbolsResult, error) {
	f.mu.Lock()
	f.lastSymbols = req
	fn := f.symbolsFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	mode := "workspace"
	source := "hybrid"
	if req.File != "" {
		mode = "document"
		source = "lsp"
	}
	return &engine.SymbolsResult{
		Success:   true,
		Workspace: "/repo",
		Mode:      mode,
		Symbols: []engine.SymbolHit{
			{Name: "ServeHTTP", Kind: "Method", File: "server.go", Line: 42, EndLine: 60},
		},
		TotalCount: 1,
		Source:     source,
		DurationMs: 6,
	}, nil
}

func (f *fakeBackend) WorkspaceStatus(ctx context.Context, req engine.StatusRequest) (*engine.StatusResult, error) {
	f.mu.Lock()
	f.lastStatus = req
	fn := f.statusFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return &engine.StatusResult{
		Success:          true,
		Workspace:        "/repo",
		Trusted:          true,
		Daemon:           false,
		Version:          "test",
		IdleEvictSeconds: 900,
		Servers: []engine.ServerInfo{
			{Language: "go", Name: "gopls", State: "running", Binary: "/usr/bin/gopls", Source: "path", Trusted: true},
		},
		AvailableLanguages: []string{"go", "typescript"},
	}, nil
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func connect(t *testing.T, server *mcp.Server) *mcp.ClientSession {
	t.Helper()
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := server.Connect(t.Context(), serverTransport, nil)
	if err != nil {
		t.Fatalf("server.Connect: %v", err)
	}
	t.Cleanup(func() { _ = serverSession.Close() })
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "v0.0.1"}, nil)
	clientSession, err := client.Connect(t.Context(), clientTransport, nil)
	if err != nil {
		t.Fatalf("client.Connect: %v", err)
	}
	t.Cleanup(func() { _ = clientSession.Close() })
	return clientSession
}

func callTool(t *testing.T, session *mcp.ClientSession, name, arguments string) *mcp.CallToolResult {
	t.Helper()
	params := &mcp.CallToolParams{Name: name}
	if arguments != "" {
		params.Arguments = json.RawMessage(arguments)
	}
	result, err := session.CallTool(t.Context(), params)
	if err != nil {
		t.Fatalf("CallTool(%s): protocol error %v, want isError result", name, err)
	}
	return result
}

func textOf(t *testing.T, result *mcp.CallToolResult) string {
	t.Helper()
	if result.IsError {
		if result.StructuredContent != nil {
			t.Errorf("StructuredContent = %v, want nil on error", result.StructuredContent)
		}
	} else if result.StructuredContent == nil {
		t.Errorf("StructuredContent = nil, want non-nil on success")
	}
	if len(result.Content) != 1 {
		t.Fatalf("len(Content) = %d, want 1", len(result.Content))
	}
	text, ok := result.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("Content[0] is %T, want *mcp.TextContent", result.Content[0])
	}
	return text.Text
}

func requireMinified(t *testing.T, text string) {
	t.Helper()
	var compacted bytes.Buffer
	if err := json.Compact(&compacted, []byte(text)); err != nil {
		t.Fatalf("text is not JSON: %v\n%s", err, text)
	}
	if compacted.String() != text {
		t.Errorf("text is not minified:\n%s", text)
	}
}

func requireFailure(t *testing.T, result *mcp.CallToolResult, wantCode, wantMessage string) {
	t.Helper()
	if !result.IsError {
		t.Fatalf("IsError = false, want true; content=%+v", result.Content)
	}
	text := textOf(t, result)
	requireMinified(t, text)
	var body map[string]any
	if err := json.Unmarshal([]byte(text), &body); err != nil {
		t.Fatalf("failure text is not JSON: %v\n%s", err, text)
	}
	want := map[string]any{"success": false, "code": wantCode, "error": wantMessage}
	if !reflect.DeepEqual(body, want) {
		t.Errorf("failure body = %v, want %v", body, want)
	}
}

// syncBuffer is a concurrency-safe bytes.Buffer for stdio tests.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
