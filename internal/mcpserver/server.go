// Package mcpserver exposes Webtile Focus capabilities as native Model Context Protocol tools.
// By default it registers the Webtile Focus feature (diagnostics, definition, references, hover,
// symbols, and workspace_status) backed by an engine.Backend, and accepts additional pluggable
// Feature modules through Options.ExtraFeatures.
//
// Every tool returns one text content item holding a minified unescaped JSON envelope and, on
// success for object envelopes, a matching structuredContent payload. Failures set isError and
// carry {"success":false,"code":...,"error":...}. Stdout carries only JSON-RPC frames; logs go
// to slog.
package mcpserver

import (
	"log/slog"
	"sync/atomic"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/webtile-oss/focus/internal/brand"
	"github.com/webtile-oss/focus/internal/engine"
)

// DefaultInstructions are sent to MCP clients during initialization when Options.Instructions is empty.
// Tool names and primary triggers are front-loaded within the first 220 characters so harnesses that
// truncate deferred MCP instructions still surface them.
const DefaultInstructions = "Webtile Focus LSP tools: diagnostics, definition, references, hover, symbols, workspace_status. " +
	"Run diagnostics after edits; use definition/references/hover/symbols for code structure (keep rg/grep for literal text). " +
	"Address symbols by {file, line, symbol} (1-based line; column is optional). " +
	"For diagnostics, treat status='unknown' as unverified rather than clean."

// Options configures an MCP server created by NewServerWithOptions. The zero value matches NewServer.
type Options struct {
	// Logger receives structured tool records. Nil means slog.Default().
	Logger *slog.Logger
	// Instructions is sent to the client at initialization. Empty uses DefaultInstructions.
	Instructions string
	// Notice returns text attached to the first successful tool result of the session, or "" while
	// none is available. The text is appended as one additional text content item after the JSON
	// envelope. The server delivers it at most once per session. Nil disables notices.
	Notice func() string
	// ExtraFeatures registers additional MCP features alongside the default FocusFeature(backend).
	// Tools whose names collide with an already-registered tool are ignored so built-in tools
	// cannot be overwritten.
	ExtraFeatures []Feature
}

// NewServer returns an MCP server named webtile-focus with the given version. It registers the six
// Webtile Focus tools backed by backend, sends DefaultInstructions, and logs to slog.Default().
func NewServer(backend engine.Backend, version string) *mcp.Server {
	return NewServerWithLogger(backend, version, nil)
}

// NewServerWithLogger is NewServer with tool logs written to logger. A nil logger uses slog.Default().
func NewServerWithLogger(backend engine.Backend, version string, logger *slog.Logger) *mcp.Server {
	return NewServerWithOptions(backend, version, Options{Logger: logger})
}

// NewServerWithOptions returns an MCP server configured with opts.
func NewServerWithOptions(backend engine.Backend, version string, opts Options) *mcp.Server {
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	instructions := opts.Instructions
	if instructions == "" {
		instructions = DefaultInstructions
	}
	notice := &sessionNotice{text: opts.Notice}
	server := mcp.NewServer(&mcp.Implementation{
		Name:        brand.MCPServerName(),
		Title:       brand.MCPServerTitle(),
		Description: brand.Tagline,
		Version:     version,
		WebsiteURL:  brand.SiteURL,
	}, &mcp.ServerOptions{Instructions: instructions})

	features := make([]Feature, 0, 1+len(opts.ExtraFeatures))
	features = append(features, FocusFeature(backend))
	features = append(features, opts.ExtraFeatures...)

	seen := make(map[string]bool)
	for _, feat := range features {
		if feat == nil {
			continue
		}
		for _, spec := range feat.Tools() {
			if spec.Tool == nil || spec.Tool.Name == "" || spec.Handler == nil {
				logger.Warn("ignoring invalid mcp tool specification", "feature", feat.Name())
				continue
			}
			if seen[spec.Tool.Name] {
				logger.Warn("ignoring duplicate mcp tool", "feature", feat.Name(), "tool", spec.Tool.Name)
				continue
			}
			seen[spec.Tool.Name] = true
			server.AddTool(spec.Tool, toolHandler(spec.Tool.Name, spec.Handler, logger, notice))
		}
	}
	return server
}

// sessionNotice hands out a one-shot session notice on the first successful tool call.
type sessionNotice struct {
	text  func() string
	given atomic.Bool
}

// take returns the notice text once, or "" when unavailable or already delivered.
func (n *sessionNotice) take() string {
	if n.text == nil || n.given.Load() {
		return ""
	}
	text := n.text()
	if text == "" || !n.given.CompareAndSwap(false, true) {
		return ""
	}
	return text
}
