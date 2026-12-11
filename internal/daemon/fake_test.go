package daemon

import (
	"context"
	"io"
	"log/slog"
	"sync"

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

func newFakeBackend() *fakeBackend {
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
		Workspace: req.Workspace,
		Status:    engine.StatusFound,
		Mode:      "delta",
		Diagnostics: []engine.Diagnostic{
			{File: "main.go", Line: 12, Column: 3, Severity: "error", Message: "undefined: foo"},
		},
		TotalCount: 1,
		Servers: []engine.ServerCheckStatus{
			{Language: "go", Server: "gopls", Status: engine.StatusFound, SettleMethod: "pull", DurationMs: 25},
		},
		DurationMs: 28,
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
		Workspace:      req.Workspace,
		ResolvedSymbol: req.Symbol,
		ResolvedLine:   req.Line,
		ResolvedColumn: max(req.Column, 5),
		Hits: []engine.LocationHit{
			{File: "def.go", Line: 10, Column: 6, EnclosingSymbol: "DoWork", Snippet: "func DoWork() {}"},
		},
		TotalCount: 1,
		Server:     "gopls",
		DurationMs: 7,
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
		Workspace:      req.Workspace,
		ResolvedSymbol: req.Symbol,
		ResolvedLine:   req.Line,
		ResolvedColumn: max(req.Column, 5),
		Hits: []engine.LocationHit{
			{File: "caller.go", Line: 30, Column: 2, EnclosingSymbol: "main", Snippet: "DoWork()"},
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
		Workspace:      req.Workspace,
		ResolvedSymbol: req.Symbol,
		ResolvedLine:   req.Line,
		ResolvedColumn: max(req.Column, 5),
		Contents:       "func DoWork() error",
		Server:         "gopls",
		DurationMs:     4,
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
	return &engine.SymbolsResult{
		Success:   true,
		Workspace: req.Workspace,
		Mode:      "workspace",
		Symbols: []engine.SymbolHit{
			{Name: "DoWork", Kind: "Function", File: "def.go", Line: 10, EndLine: 20, Score: 1.0},
		},
		TotalCount: 1,
		Source:     "hybrid",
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
		Workspace:        req.Workspace,
		Trusted:          true,
		Daemon:           false,
		Version:          "0.1.0-test",
		IdleEvictSeconds: 900,
		Servers: []engine.ServerInfo{
			{Language: "go", Name: "gopls", State: "running", Trusted: true},
		},
		AvailableLanguages: []string{"go"},
	}, nil
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}
