package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/webtile-oss/focus/internal/engine"
	"github.com/webtile-oss/focus/internal/ferr"
)

func TestAllSixToolsValidArgsAndDefaults(t *testing.T) {
	t.Parallel()

	be := okBackend()
	session := connect(t, NewServerWithLogger(be, "1.0.0", discardLogger()))

	t.Run("diagnostics defaults", func(t *testing.T) {
		res := callTool(t, session, toolDiagnostics, ``)
		if res.IsError {
			t.Fatalf("unexpected error: %s", textOf(t, res))
		}
		text := textOf(t, res)
		requireMinified(t, text)
		// Verify HTML characters are not escaped (<, >, &).
		if !strings.Contains(text, "List<int> & Map<string, int>") {
			t.Errorf("expected unescaped HTML characters in %s", text)
		}
		be.mu.Lock()
		got := be.lastDiagnostics
		be.mu.Unlock()
		want := engine.DiagnosticsRequest{
			TimeoutMs:      defaultDiagnosticsTimeoutMs,
			MaxDiagnostics: defaultMaxDiagnostics,
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("diagnostics request = %+v, want %+v", got, want)
		}
	})

	t.Run("diagnostics explicit args", func(t *testing.T) {
		res := callTool(t, session, toolDiagnostics, `{"workspace":"/ws","files":["a.go","b.go"],"mode":"all","captureBaseline":true,"includeWarnings":true,"timeoutMs":15000,"maxDiagnostics":10}`)
		if res.IsError {
			t.Fatalf("unexpected error: %s", textOf(t, res))
		}
		be.mu.Lock()
		got := be.lastDiagnostics
		be.mu.Unlock()
		want := engine.DiagnosticsRequest{
			Workspace:       "/ws",
			Files:           []string{"a.go", "b.go"},
			Mode:            "all",
			CaptureBaseline: true,
			IncludeWarnings: true,
			TimeoutMs:       15000,
			MaxDiagnostics:  10,
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("diagnostics request = %+v, want %+v", got, want)
		}
	})

	t.Run("definition defaults and explicit contextLines zero", func(t *testing.T) {
		res := callTool(t, session, toolDefinition, `{"file":"main.go","line":42,"symbol":"ServeHTTP"}`)
		if res.IsError {
			t.Fatalf("unexpected error: %s", textOf(t, res))
		}
		be.mu.Lock()
		got := be.lastDefinition
		be.mu.Unlock()
		want := engine.LocationRequest{
			File:         "main.go",
			Line:         42,
			Symbol:       "ServeHTTP",
			ContextLines: 2,
			TimeoutMs:    defaultRequestTimeoutMs,
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("definition request = %+v, want %+v", got, want)
		}

		res = callTool(t, session, toolDefinition, `{"workspace":"/ws","file":"main.go","line":42,"column":8,"contextLines":0,"timeoutMs":2500}`)
		if res.IsError {
			t.Fatalf("unexpected error: %s", textOf(t, res))
		}
		be.mu.Lock()
		got = be.lastDefinition
		be.mu.Unlock()
		want = engine.LocationRequest{
			Workspace:    "/ws",
			File:         "main.go",
			Line:         42,
			Column:       8,
			ContextLines: 0,
			TimeoutMs:    2500,
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("definition explicit request = %+v, want %+v", got, want)
		}
	})

	t.Run("references defaults and explicit args", func(t *testing.T) {
		res := callTool(t, session, toolReferences, `{"file":"main.go","line":12,"symbol":"Handle"}`)
		if res.IsError {
			t.Fatalf("unexpected error: %s", textOf(t, res))
		}
		be.mu.Lock()
		got := be.lastReferences
		be.mu.Unlock()
		want := engine.ReferencesRequest{
			File:         "main.go",
			Line:         12,
			Symbol:       "Handle",
			MaxResults:   defaultMaxResults,
			ContextLines: 2,
			TimeoutMs:    defaultRequestTimeoutMs,
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("references request = %+v, want %+v", got, want)
		}

		res = callTool(t, session, toolReferences, `{"workspace":"/ws","file":"main.go","line":12,"symbol":"Handle","column":4,"includeDeclaration":true,"maxResults":25,"contextLines":4,"timeoutMs":3000}`)
		if res.IsError {
			t.Fatalf("unexpected error: %s", textOf(t, res))
		}
		be.mu.Lock()
		got = be.lastReferences
		be.mu.Unlock()
		want = engine.ReferencesRequest{
			Workspace:          "/ws",
			File:               "main.go",
			Line:               12,
			Symbol:             "Handle",
			Column:             4,
			IncludeDeclaration: true,
			MaxResults:         25,
			ContextLines:       4,
			TimeoutMs:          3000,
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("references explicit request = %+v, want %+v", got, want)
		}
	})

	t.Run("hover defaults and column override", func(t *testing.T) {
		res := callTool(t, session, toolHover, `{"file":"main.go","line":7,"symbol":"Config"}`)
		if res.IsError {
			t.Fatalf("unexpected error: %s", textOf(t, res))
		}
		be.mu.Lock()
		got := be.lastHover
		be.mu.Unlock()
		want := engine.LocationRequest{
			File:      "main.go",
			Line:      7,
			Symbol:    "Config",
			TimeoutMs: defaultRequestTimeoutMs,
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("hover request = %+v, want %+v", got, want)
		}
	})

	t.Run("symbols document and workspace modes", func(t *testing.T) {
		res := callTool(t, session, toolSymbols, `{"file":"server.go"}`)
		if res.IsError {
			t.Fatalf("unexpected error: %s", textOf(t, res))
		}
		be.mu.Lock()
		got := be.lastSymbols
		be.mu.Unlock()
		want := engine.SymbolsRequest{
			File:         "server.go",
			MaxResults:   defaultMaxResults,
			ContextLines: 0,
			TimeoutMs:    defaultRequestTimeoutMs,
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("symbols file request = %+v, want %+v", got, want)
		}

		res = callTool(t, session, toolSymbols, `{"workspace":"/ws","query":"ServeHTTP","maxResults":10,"contextLines":1,"timeoutMs":4000}`)
		if res.IsError {
			t.Fatalf("unexpected error: %s", textOf(t, res))
		}
		be.mu.Lock()
		got = be.lastSymbols
		be.mu.Unlock()
		want = engine.SymbolsRequest{
			Workspace:    "/ws",
			Query:        "ServeHTTP",
			MaxResults:   10,
			ContextLines: 1,
			TimeoutMs:    4000,
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("symbols query request = %+v, want %+v", got, want)
		}
	})

	t.Run("workspace_status omitted and explicit", func(t *testing.T) {
		res := callTool(t, session, toolWorkspaceStatus, ``)
		if res.IsError {
			t.Fatalf("unexpected error: %s", textOf(t, res))
		}
		res = callTool(t, session, toolWorkspaceStatus, `{"workspace":"/ws"}`)
		if res.IsError {
			t.Fatalf("unexpected error: %s", textOf(t, res))
		}
		be.mu.Lock()
		got := be.lastStatus
		be.mu.Unlock()
		if got.Workspace != "/ws" {
			t.Errorf("status request = %+v, want workspace=/ws", got)
		}
	})
}

func TestInvalidArgumentsAndUnknownFields(t *testing.T) {
	t.Parallel()

	session := connect(t, NewServerWithLogger(okBackend(), "1.0.0", discardLogger()))

	cases := []struct {
		name string
		tool string
		args string
		want string
	}{
		{"unknown field diagnostics", toolDiagnostics, `{"bogus":1}`, "unknown field bogus"},
		{"unknown unsafe field name", toolDiagnostics, `{"bad field!":1}`, "unknown field"},
		{"wrong type", toolDiagnostics, `{"timeoutMs":"fast"}`, "field timeoutMs has the wrong JSON type"},
		{"non-object array", toolDiagnostics, `[]`, "arguments have the wrong JSON type"},
		{"invalid mode", toolDiagnostics, `{"mode":"incremental"}`, "mode must be one of delta, all"},
		{"blank file entry", toolDiagnostics, `{"files":["main.go","   "]}`, "files entries must not be empty"},
		{"timeout too small", toolDiagnostics, `{"timeoutMs":100}`, "timeoutMs must be between 500 and 120000"},
		{"maxDiagnostics zero", toolDiagnostics, `{"maxDiagnostics":0}`, "maxDiagnostics must be between 1 and 500"},
		{"definition missing file", toolDefinition, `{"line":1,"symbol":"X"}`, "file is required"},
		{"definition zero line", toolDefinition, `{"file":"a.go","line":0,"symbol":"X"}`, "line must be between 1 and 10000000"},
		{"definition missing symbol and column", toolDefinition, `{"file":"a.go","line":1}`, "symbol or column is required"},
		{"definition zero column", toolDefinition, `{"file":"a.go","line":1,"column":0}`, "column must be between 1 and 100000"},
		{"definition contextLines too high", toolDefinition, `{"file":"a.go","line":1,"symbol":"X","contextLines":21}`, "contextLines must be between 0 and 20"},
		{"references maxResults too high", toolReferences, `{"file":"a.go","line":1,"symbol":"X","maxResults":501}`, "maxResults must be between 1 and 500"},
		{"hover unknown field contextLines", toolHover, `{"file":"a.go","line":1,"symbol":"X","contextLines":2}`, "unknown field contextLines"},
		{"symbols neither file nor query", toolSymbols, `{}`, "file or query is required"},
		{"symbols both file and query", toolSymbols, `{"file":"a.go","query":"Foo"}`, "specify either file or query, not both"},
		{"workspace_status unknown field", toolWorkspaceStatus, `{"extra":true}`, "unknown field extra"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := callTool(t, session, tc.tool, tc.args)
			requireFailure(t, res, string(ferr.CodeInvalidRequest), tc.want)
		})
	}
}

func TestDecodeArgsMalformedAndTrailing(t *testing.T) {
	t.Parallel()

	var args statusArgs
	err := decodeArgs([]byte(`{}{}`), &args)
	if code, ok := ferr.CodeOf(err); !ok || code != ferr.CodeInvalidRequest {
		t.Fatalf("decodeArgs trailing JSON = %v, want INVALID_REQUEST", err)
	}
	err = decodeArgs([]byte(`{broken`), &args)
	if code, ok := ferr.CodeOf(err); !ok || code != ferr.CodeInvalidRequest {
		t.Fatalf("decodeArgs invalid JSON = %v, want INVALID_REQUEST", err)
	}
}

func TestTypedErrorsSanitizationAndPanicRecovery(t *testing.T) {
	t.Parallel()

	t.Run("typed ferr error preserves code and message", func(t *testing.T) {
		be := okBackend()
		be.definitionFn = func(context.Context, engine.LocationRequest) (*engine.LocationsResult, error) {
			return nil, ferr.New(ferr.CodeSymbolNotFound, `symbol "Nope" not found on line 12`)
		}
		session := connect(t, NewServerWithLogger(be, "1.0.0", discardLogger()))
		res := callTool(t, session, toolDefinition, `{"file":"a.go","line":12,"symbol":"Nope"}`)
		requireFailure(t, res, string(ferr.CodeSymbolNotFound), `symbol "Nope" not found on line 12`)
	})

	t.Run("workspace untrusted preserves code", func(t *testing.T) {
		be := okBackend()
		be.diagnosticsFn = func(context.Context, engine.DiagnosticsRequest) (*engine.DiagnosticsResult, error) {
			return nil, ferr.New(ferr.CodeWorkspaceUntrusted, "project-local server requires trust")
		}
		session := connect(t, NewServerWithLogger(be, "1.0.0", discardLogger()))
		res := callTool(t, session, toolDiagnostics, `{}`)
		requireFailure(t, res, string(ferr.CodeWorkspaceUntrusted), "project-local server requires trust")
	})

	t.Run("unexpected error sanitized to INTERNAL_ERROR", func(t *testing.T) {
		be := okBackend()
		be.hoverFn = func(context.Context, engine.LocationRequest) (*engine.HoverResult, error) {
			return nil, errors.New("secret filesystem path /home/alice/token")
		}
		session := connect(t, NewServerWithLogger(be, "1.0.0", discardLogger()))
		res := callTool(t, session, toolHover, `{"file":"a.go","line":1,"symbol":"Foo"}`)
		requireFailure(t, res, string(ferr.CodeInternal), internalMessage)
	})

	t.Run("internal ferr error message sanitized", func(t *testing.T) {
		be := okBackend()
		be.symbolsFn = func(context.Context, engine.SymbolsRequest) (*engine.SymbolsResult, error) {
			return nil, ferr.New(ferr.CodeInternal, "raw internal stack detail")
		}
		session := connect(t, NewServerWithLogger(be, "1.0.0", discardLogger()))
		res := callTool(t, session, toolSymbols, `{"query":"Foo"}`)
		requireFailure(t, res, string(ferr.CodeInternal), internalMessage)
	})

	t.Run("panic recovered as INTERNAL_ERROR", func(t *testing.T) {
		be := okBackend()
		be.referencesFn = func(context.Context, engine.ReferencesRequest) (*engine.LocationsResult, error) {
			panic("boom sensitive detail")
		}
		session := connect(t, NewServerWithLogger(be, "1.0.0", discardLogger()))
		res := callTool(t, session, toolReferences, `{"file":"a.go","line":1,"symbol":"Foo"}`)
		requireFailure(t, res, string(ferr.CodeInternal), internalMessage)
	})

	t.Run("nil backend result sanitized to INTERNAL_ERROR", func(t *testing.T) {
		be := okBackend()
		be.statusFn = func(context.Context, engine.StatusRequest) (*engine.StatusResult, error) {
			return nil, nil
		}
		session := connect(t, NewServerWithLogger(be, "1.0.0", discardLogger()))
		res := callTool(t, session, toolWorkspaceStatus, `{}`)
		requireFailure(t, res, string(ferr.CodeInternal), internalMessage)
	})

	t.Run("nil slices normalize to empty JSON arrays", func(t *testing.T) {
		be := okBackend()
		be.diagnosticsFn = func(context.Context, engine.DiagnosticsRequest) (*engine.DiagnosticsResult, error) {
			return &engine.DiagnosticsResult{Success: true, Workspace: "/repo", Status: engine.StatusClean, Mode: "all"}, nil
		}
		session := connect(t, NewServerWithLogger(be, "1.0.0", discardLogger()))
		res := callTool(t, session, toolDiagnostics, `{}`)
		if res.IsError {
			t.Fatalf("unexpected error: %s", textOf(t, res))
		}
		var body map[string]any
		if err := json.Unmarshal([]byte(textOf(t, res)), &body); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if diags, ok := body["diagnostics"].([]any); !ok || len(diags) != 0 {
			t.Errorf("diagnostics = %#v, want empty []", body["diagnostics"])
		}
		if servers, ok := body["servers"].([]any); !ok || len(servers) != 0 {
			t.Errorf("servers = %#v, want empty []", body["servers"])
		}
	})
}
