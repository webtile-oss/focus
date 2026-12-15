package cli

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/webtile-oss/focus/internal/engine"
)

// defaultWorkspaceBackend supplies the workspace of the MCP client's launch directory to every request that names
// none. The shared daemon resolves an empty workspace against its own working directory, which is unrelated to the
// repository of this session, so without this an MCP call that omits the optional workspace would inspect the
// daemon's directory and report nothing.
type defaultWorkspaceBackend struct {
	engine.Backend
	workspace string
}

// workspaceFor returns requested when set. Otherwise it returns the default workspace, unless a file hint is an
// absolute path outside it: such a request names its repository through the file, which the engine resolves.
func (b defaultWorkspaceBackend) workspaceFor(requested string, files ...string) string {
	if strings.TrimSpace(requested) != "" || b.workspace == "" {
		return requested
	}
	for _, f := range files {
		f = strings.TrimSpace(f)
		if f == "" || !filepath.IsAbs(f) {
			continue
		}
		if rel, err := filepath.Rel(b.workspace, filepath.Clean(f)); err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return requested
		}
	}
	return b.workspace
}

// Diagnostics fills in the default workspace and forwards the request.
func (b defaultWorkspaceBackend) Diagnostics(ctx context.Context, req engine.DiagnosticsRequest) (*engine.DiagnosticsResult, error) {
	req.Workspace = b.workspaceFor(req.Workspace, req.Files...)
	return b.Backend.Diagnostics(ctx, req)
}

// Definition fills in the default workspace and forwards the request.
func (b defaultWorkspaceBackend) Definition(ctx context.Context, req engine.LocationRequest) (*engine.LocationsResult, error) {
	req.Workspace = b.workspaceFor(req.Workspace, req.File)
	return b.Backend.Definition(ctx, req)
}

// References fills in the default workspace and forwards the request.
func (b defaultWorkspaceBackend) References(ctx context.Context, req engine.ReferencesRequest) (*engine.LocationsResult, error) {
	req.Workspace = b.workspaceFor(req.Workspace, req.File)
	return b.Backend.References(ctx, req)
}

// Hover fills in the default workspace and forwards the request.
func (b defaultWorkspaceBackend) Hover(ctx context.Context, req engine.LocationRequest) (*engine.HoverResult, error) {
	req.Workspace = b.workspaceFor(req.Workspace, req.File)
	return b.Backend.Hover(ctx, req)
}

// Symbols fills in the default workspace and forwards the request.
func (b defaultWorkspaceBackend) Symbols(ctx context.Context, req engine.SymbolsRequest) (*engine.SymbolsResult, error) {
	req.Workspace = b.workspaceFor(req.Workspace, req.File)
	return b.Backend.Symbols(ctx, req)
}

// WorkspaceStatus fills in the default workspace and forwards the request.
func (b defaultWorkspaceBackend) WorkspaceStatus(ctx context.Context, req engine.StatusRequest) (*engine.StatusResult, error) {
	req.Workspace = b.workspaceFor(req.Workspace)
	return b.Backend.WorkspaceStatus(ctx, req)
}
