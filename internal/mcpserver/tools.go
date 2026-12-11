package mcpserver

import (
	"encoding/json"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/webtile-oss/focus/internal/brand"
)

// Tool names are part of the stable MCP wire contract.
const (
	toolDiagnostics     = "diagnostics"
	toolDefinition      = "definition"
	toolReferences      = "references"
	toolHover           = "hover"
	toolSymbols         = "symbols"
	toolWorkspaceStatus = "workspace_status"
)

// diagnosticsTool returns the MCP definition for the diagnostics tool.
func diagnosticsTool() *mcp.Tool {
	title := brand.ToolTitle("Diagnostics")
	return &mcp.Tool{
		Name:  toolDiagnostics,
		Title: title,
		Description: "Webtile Focus: returns compiler and language-server diagnostics with an honest 3-state verdict " +
			"(found, clean, or unknown) and optional line-mapped delta filtering against a captured baseline. " +
			"Use after code edits to catch newly introduced type or compile errors; do not use to run tests or external linters.",
		InputSchema: json.RawMessage(diagnosticsInputSchema),
		Annotations: focusAnnotations(title, false),
	}
}

// definitionTool returns the MCP definition for the definition tool.
func definitionTool() *mcp.Tool {
	title := brand.ToolTitle("Definition")
	return &mcp.Tool{
		Name:  toolDefinition,
		Title: title,
		Description: "Webtile Focus: resolves semantic go-to-definition for a symbol addressed by {file, line, symbol} " +
			"(1-based line, optional column) and returns ±2 lines of inline source context. " +
			"Use for types, methods, imports, and overloaded names; do not use for literal text or comments (use rg/grep).",
		InputSchema: json.RawMessage(definitionInputSchema),
		Annotations: focusAnnotations(title, true),
	}
}

// referencesTool returns the MCP definition for the references tool.
func referencesTool() *mcp.Tool {
	title := brand.ToolTitle("References")
	return &mcp.Tool{
		Name:  toolReferences,
		Title: title,
		Description: "Webtile Focus: finds workspace-wide semantic references to a symbol addressed by {file, line, symbol} " +
			"(1-based line, optional column) with enclosing symbols and ±2 lines of inline source context. " +
			"Use before refactors or when symbol names collide across files; do not use for strings, comments, or config keys (use rg/grep).",
		InputSchema: json.RawMessage(referencesInputSchema),
		Annotations: focusAnnotations(title, true),
	}
}

// hoverTool returns the MCP definition for the hover tool.
func hoverTool() *mcp.Tool {
	title := brand.ToolTitle("Hover")
	return &mcp.Tool{
		Name:  toolHover,
		Title: title,
		Description: "Webtile Focus: returns the resolved type signature and documentation for a symbol addressed by " +
			"{file, line, symbol} (1-based line, optional column). " +
			"Use to inspect inferred types, method signatures, and docstrings; do not use to read whole files.",
		InputSchema: json.RawMessage(hoverInputSchema),
		Annotations: focusAnnotations(title, true),
	}
}

// symbolsTool returns the MCP definition for the symbols tool.
func symbolsTool() *mcp.Tool {
	title := brand.ToolTitle("Symbols")
	return &mcp.Tool{
		Name:  toolSymbols,
		Title: title,
		Description: "Webtile Focus: returns a file's structured symbol outline (when file is set) or searches workspace " +
			"symbols via hybrid LSP and identifier-split BM25 ranking (when query is set). " +
			"Use to locate declarations or map file structure; do not use for arbitrary substring or regex searches (use rg/grep).",
		InputSchema: json.RawMessage(symbolsInputSchema),
		Annotations: focusAnnotations(title, true),
	}
}

// workspaceStatusTool returns the MCP definition for the workspace_status tool.
func workspaceStatusTool() *mcp.Tool {
	title := brand.ToolTitle("Workspace Status")
	return &mcp.Tool{
		Name:  toolWorkspaceStatus,
		Title: title,
		Description: "Webtile Focus: reports active and warm language servers, indexing progress, available binaries, " +
			"and workspace trust status. Use to diagnose why a language server is unavailable or still indexing; " +
			"do not call before every navigation request when servers are already healthy.",
		InputSchema: json.RawMessage(workspaceStatusInputSchema),
		Annotations: focusAnnotations(title, true),
	}
}

// focusAnnotations returns read-only, non-destructive, closed-world annotations for a Focus tool.
func focusAnnotations(title string, idempotent bool) *mcp.ToolAnnotations {
	return &mcp.ToolAnnotations{
		Title:           title,
		ReadOnlyHint:    true,
		DestructiveHint: new(false),
		IdempotentHint:  idempotent,
		OpenWorldHint:   new(false),
	}
}
