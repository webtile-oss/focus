package mcpserver

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/webtile-oss/focus/internal/engine"
)

func TestDefaultInstructionsFrontLoadTriggersWithin220Chars(t *testing.T) {
	t.Parallel()
	prefix := DefaultInstructions
	if utf8.RuneCountInString(prefix) > 220 {
		prefix = string([]rune(prefix)[:220])
	}
	for _, want := range []string{
		"Webtile Focus",
		"LSP",
		"diagnostics",
		"definition",
		"references",
		"hover",
		"symbols",
		"workspace_status",
		"after edits",
		"rg/grep",
	} {
		if !strings.Contains(prefix, want) {
			t.Errorf("first 220 chars of DefaultInstructions missing %q:\n%s", want, prefix)
		}
	}
}

func TestInvokePopulatesStructuredContentForAllTools(t *testing.T) {
	t.Parallel()
	fb := &fakeBackend{
		diagnosticsFn: func(_ context.Context, _ engine.DiagnosticsRequest) (*engine.DiagnosticsResult, error) {
			return &engine.DiagnosticsResult{Success: true, Workspace: "/ws", Status: engine.StatusClean}, nil
		},
		definitionFn: func(_ context.Context, _ engine.LocationRequest) (*engine.LocationsResult, error) {
			return &engine.LocationsResult{Success: true, Workspace: "/ws"}, nil
		},
		referencesFn: func(_ context.Context, _ engine.ReferencesRequest) (*engine.LocationsResult, error) {
			return &engine.LocationsResult{Success: true, Workspace: "/ws"}, nil
		},
		hoverFn: func(_ context.Context, _ engine.LocationRequest) (*engine.HoverResult, error) {
			return &engine.HoverResult{Success: true, Workspace: "/ws", Contents: "int"}, nil
		},
		symbolsFn: func(_ context.Context, _ engine.SymbolsRequest) (*engine.SymbolsResult, error) {
			return &engine.SymbolsResult{Success: true, Workspace: "/ws", Mode: "workspace"}, nil
		},
		statusFn: func(_ context.Context, _ engine.StatusRequest) (*engine.StatusResult, error) {
			return &engine.StatusResult{Success: true, Workspace: "/ws", Trusted: true}, nil
		},
	}

	calls := []struct {
		name string
		fn   ToolFunc
		args string
	}{
		{"diagnostics", diagnosticsCall(fb), `{"workspace":"/ws"}`},
		{"definition", definitionCall(fb), `{"workspace":"/ws","file":"a.go","line":1,"symbol":"X"}`},
		{"references", referencesCall(fb), `{"workspace":"/ws","file":"a.go","line":1,"symbol":"X"}`},
		{"hover", hoverCall(fb), `{"workspace":"/ws","file":"a.go","line":1,"symbol":"X"}`},
		{"symbols", symbolsCall(fb), `{"workspace":"/ws","query":"X"}`},
		{"workspace_status", workspaceStatusCall(fb), `{"workspace":"/ws"}`},
	}

	for _, tc := range calls {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res := invoke(t.Context(), nil, tc.name, tc.fn, json.RawMessage(tc.args))
			if res.IsError {
				t.Fatalf("invoke(%s) returned IsError: %+v", tc.name, res)
			}
			if res.StructuredContent == nil {
				t.Fatalf("invoke(%s) StructuredContent is nil", tc.name)
			}
			gotStruct, err := marshalText(res.StructuredContent)
			if err != nil {
				t.Fatalf("marshal StructuredContent: %v", err)
			}
			if len(res.Content) == 0 {
				t.Fatalf("invoke(%s) Content is empty", tc.name)
			}
			rawText, err := json.Marshal(res.Content[0])
			if err != nil {
				t.Fatalf("marshal Content: %v", err)
			}
			if !strings.Contains(string(rawText), `\"workspace\":\"/ws\"`) || !strings.Contains(string(gotStruct), `"workspace":"/ws"`) {
				t.Fatalf("StructuredContent %s does not match Content %s", gotStruct, rawText)
			}
		})
	}
}
