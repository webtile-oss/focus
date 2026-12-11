package mcpserver

import (
	"context"
	"encoding/json"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/webtile-oss/focus/internal/brand"
	"github.com/webtile-oss/focus/internal/engine"
)

// ToolFunc runs one MCP tool with its raw JSON arguments. It returns a JSON-serializable envelope
// sent as the tool's text content, or an error (ferr.Error values preserve their code and message;
// other errors become generic INTERNAL_ERROR).
type ToolFunc func(ctx context.Context, arguments json.RawMessage) (any, error)

// ToolSpec pairs an MCP tool definition with the ToolFunc that executes it. The server wraps every
// ToolSpec automatically with panic recovery, minified unescaped JSON encoding, error mapping, and
// one-shot session notice attachment.
type ToolSpec struct {
	// Tool is the MCP tool metadata and input schema advertised by tools/list.
	Tool *mcp.Tool
	// Handler executes the tool call and returns the response envelope or an error.
	Handler ToolFunc
}

// Feature is a pluggable set of MCP tools contributed by a Webtile product or extension.
type Feature interface {
	// Name returns the stable lowercase identifier of the feature (for example "focus").
	Name() string
	// Tools returns the tools exposed by this feature in deterministic registration order.
	Tools() []ToolSpec
}

// focusFeature provides the six Webtile Focus MCP tools.
type focusFeature struct {
	backend engine.Backend
}

// FocusFeature returns the default Webtile Focus MCP feature backed by backend.
func FocusFeature(backend engine.Backend) Feature {
	return focusFeature{backend: backend}
}

// Name returns the product identifier of Webtile Focus ("focus").
func (focusFeature) Name() string {
	return brand.ProductFocus.ID
}

// Tools returns the six Webtile Focus tools in deterministic registration order.
func (f focusFeature) Tools() []ToolSpec {
	return []ToolSpec{
		{Tool: diagnosticsTool(), Handler: diagnosticsCall(f.backend)},
		{Tool: definitionTool(), Handler: definitionCall(f.backend)},
		{Tool: referencesTool(), Handler: referencesCall(f.backend)},
		{Tool: hoverTool(), Handler: hoverCall(f.backend)},
		{Tool: symbolsTool(), Handler: symbolsCall(f.backend)},
		{Tool: workspaceStatusTool(), Handler: workspaceStatusCall(f.backend)},
	}
}
