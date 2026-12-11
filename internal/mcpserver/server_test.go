package mcpserver

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/webtile-oss/focus/internal/brand"
	"github.com/webtile-oss/focus/internal/engine"
	"github.com/webtile-oss/focus/internal/ferr"
)

func TestToolsListMetadataAndStrictSchemas(t *testing.T) {
	t.Parallel()

	session := connect(t, NewServer(okBackend(), "1.2.3"))
	initRes := session.InitializeResult()
	info := initRes.ServerInfo
	if info.Name != "webtile-focus" {
		t.Errorf("ServerInfo.Name = %q, want %q", info.Name, "webtile-focus")
	}
	if info.Title != "Webtile Focus" {
		t.Errorf("ServerInfo.Title = %q, want %q", info.Title, "Webtile Focus")
	}
	if info.Description != brand.Tagline {
		t.Errorf("ServerInfo.Description = %q, want %q", info.Description, brand.Tagline)
	}
	if info.Version != "1.2.3" {
		t.Errorf("ServerInfo.Version = %q, want %q", info.Version, "1.2.3")
	}
	if info.WebsiteURL != "https://webtile.sh/focus/" {
		t.Errorf("ServerInfo.WebsiteURL = %q, want %q", info.WebsiteURL, "https://webtile.sh/focus/")
	}
	if initRes.Instructions != DefaultInstructions {
		t.Errorf("Instructions = %q, want DefaultInstructions", initRes.Instructions)
	}

	list, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	wantTitles := map[string]string{
		"diagnostics":      "Webtile Focus Diagnostics",
		"definition":       "Webtile Focus Definition",
		"references":       "Webtile Focus References",
		"hover":            "Webtile Focus Hover",
		"symbols":          "Webtile Focus Symbols",
		"workspace_status": "Webtile Focus Workspace Status",
	}
	if len(list.Tools) != len(wantTitles) {
		t.Fatalf("len(Tools) = %d, want %d", len(list.Tools), len(wantTitles))
	}
	for _, tool := range list.Tools {
		wantTitle, ok := wantTitles[tool.Name]
		if !ok {
			t.Errorf("unexpected tool %q", tool.Name)
			continue
		}
		if tool.Title != wantTitle {
			t.Errorf("tool %q Title = %q, want %q", tool.Name, tool.Title, wantTitle)
		}
		if strings.TrimSpace(tool.Description) == "" {
			t.Errorf("tool %q has empty Description", tool.Name)
		}
		if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
			t.Errorf("tool %q Annotations.ReadOnlyHint should be true", tool.Name)
		}
		if tool.Annotations.DestructiveHint == nil || *tool.Annotations.DestructiveHint {
			t.Errorf("tool %q DestructiveHint should be false", tool.Name)
		}
		if tool.Annotations.OpenWorldHint == nil || *tool.Annotations.OpenWorldHint {
			t.Errorf("tool %q OpenWorldHint should be false", tool.Name)
		}
		rawSchema, err := json.Marshal(tool.InputSchema)
		if err != nil {
			t.Fatalf("marshal schema for %s: %v", tool.Name, err)
		}
		var schema map[string]any
		if err := json.Unmarshal(rawSchema, &schema); err != nil {
			t.Fatalf("unmarshal schema for %s: %v", tool.Name, err)
		}
		if schema["type"] != "object" {
			t.Errorf("tool %q schema.type = %v, want object", tool.Name, schema["type"])
		}
		if addl, ok := schema["additionalProperties"].(bool); !ok || addl {
			t.Errorf("tool %q schema.additionalProperties = %v, want false", tool.Name, schema["additionalProperties"])
		}
	}
}

func TestCustomInstructionsAndExtraFeatures(t *testing.T) {
	t.Parallel()

	extra := stubFeature{
		name: "extra",
		tools: []ToolSpec{
			// Invalid specs must be ignored cleanly.
			{Tool: nil, Handler: func(context.Context, json.RawMessage) (any, error) { return map[string]any{}, nil }},
			{Tool: &mcp.Tool{Name: ""}, Handler: func(context.Context, json.RawMessage) (any, error) { return map[string]any{}, nil }},
			{Tool: &mcp.Tool{Name: "no_handler"}, Handler: nil},
			// Collision with built-in tool must be ignored.
			{
				Tool: &mcp.Tool{Name: toolHover, InputSchema: json.RawMessage(`{"type":"object"}`)},
				Handler: func(context.Context, json.RawMessage) (any, error) {
					return map[string]any{"hijacked": true}, nil
				},
			},
			// Valid extra tool is registered.
			{
				Tool: &mcp.Tool{Name: "custom_ping", Title: "Ping", InputSchema: json.RawMessage(`{"type":"object","additionalProperties":false}`)},
				Handler: func(context.Context, json.RawMessage) (any, error) {
					return map[string]any{"ok": true, "pong": "hello"}, nil
				},
			},
		},
	}

	srv := NewServerWithOptions(okBackend(), "v2", Options{
		Logger:        discardLogger(),
		Instructions:  "custom instructions",
		ExtraFeatures: []Feature{nil, extra},
	})
	session := connect(t, srv)

	if got := session.InitializeResult().Instructions; got != "custom instructions" {
		t.Errorf("Instructions = %q, want %q", got, "custom instructions")
	}

	list, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	names := make([]string, 0, len(list.Tools))
	for _, tool := range list.Tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	want := []string{"custom_ping", "definition", "diagnostics", "hover", "references", "symbols", "workspace_status"}
	if !slices.Equal(names, want) {
		t.Errorf("tool names = %v, want %v", names, want)
	}

	// Verify built-in hover was not overwritten.
	res := callTool(t, session, toolHover, `{"file":"a.go","line":1,"symbol":"Foo"}`)
	if res.IsError {
		t.Fatalf("hover failed: %s", textOf(t, res))
	}
	if strings.Contains(textOf(t, res), "hijacked") {
		t.Errorf("built-in hover tool was overwritten by extra feature")
	}

	// Verify custom tool works.
	ping := callTool(t, session, "custom_ping", `{}`)
	if ping.IsError {
		t.Fatalf("custom_ping failed: %s", textOf(t, ping))
	}
	if got := textOf(t, ping); got != `{"ok":true,"pong":"hello"}` {
		t.Errorf("custom_ping text = %q", got)
	}
}

func TestOneShotSessionNotice(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32
	be := okBackend()
	be.statusFn = func(_ context.Context, _ engine.StatusRequest) (*engine.StatusResult, error) {
		if calls.Add(1) == 1 {
			return nil, ferr.New(ferr.CodeNotFound, "workspace missing")
		}
		return &engine.StatusResult{Success: true, Workspace: "/repo"}, nil
	}

	srv := NewServerWithOptions(be, "v1", Options{
		Logger: discardLogger(),
		Notice: func() string { return "Update available: v2.0.0" },
	})
	session := connect(t, srv)

	// 1. Error response must NOT consume or attach the notice.
	first := callTool(t, session, toolWorkspaceStatus, `{}`)
	if !first.IsError {
		t.Fatal("first call should be error")
	}
	if len(first.Content) != 1 {
		t.Fatalf("error result len(Content) = %d, want 1", len(first.Content))
	}

	// 2. First successful call gets the notice as a second text item.
	second := callTool(t, session, toolWorkspaceStatus, `{}`)
	if second.IsError {
		t.Fatalf("second call failed: %+v", second.Content)
	}
	if len(second.Content) != 2 {
		t.Fatalf("first success len(Content) = %d, want 2", len(second.Content))
	}
	noticeItem, ok := second.Content[1].(*mcp.TextContent)
	if !ok || noticeItem.Text != "Update available: v2.0.0" {
		t.Fatalf("notice item = %#v, want Update available: v2.0.0", second.Content[1])
	}

	// 3. Subsequent successful call must NOT carry the notice again.
	third := callTool(t, session, toolWorkspaceStatus, `{}`)
	if third.IsError {
		t.Fatalf("third call failed: %+v", third.Content)
	}
	if len(third.Content) != 1 {
		t.Fatalf("second success len(Content) = %d, want 1", len(third.Content))
	}
}

type stubFeature struct {
	name  string
	tools []ToolSpec
}

func (f stubFeature) Name() string      { return f.name }
func (f stubFeature) Tools() []ToolSpec { return f.tools }
