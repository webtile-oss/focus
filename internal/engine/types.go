// Package engine defines the Webtile Focus workspace code-intelligence backend interface and wire types.
package engine

import "context"

// DiagnosticStatus is the strict 3-state honesty verdict for diagnostics checks.
// A timed-out, indexing, or silent push-only server is reported as StatusUnknown, never StatusClean.
type DiagnosticStatus string

const (
	// StatusFound means at least one diagnostic was reported.
	StatusFound DiagnosticStatus = "found"
	// StatusClean means every applicable language server affirmatively settled with zero matching diagnostics.
	StatusClean DiagnosticStatus = "clean"
	// StatusUnknown means one or more applicable servers timed out, were still indexing, or gave no affirmative empty settle.
	StatusUnknown DiagnosticStatus = "unknown"
)

// Diagnostic is one compiler or language-server diagnostic normalized to 1-based line/column coordinates.
type Diagnostic struct {
	File        string `json:"file"`
	Line        int    `json:"line"`
	Column      int    `json:"column"`
	EndLine     int    `json:"endLine,omitempty"`
	EndColumn   int    `json:"endColumn,omitempty"`
	Severity    string `json:"severity"`
	Code        string `json:"code,omitempty"`
	Source      string `json:"source,omitempty"`
	Message     string `json:"message"`
	ContextLine string `json:"contextLine,omitempty"`
}

// ServerCheckStatus describes how one language server settled during a diagnostics check.
type ServerCheckStatus struct {
	Language     string           `json:"language"`
	Server       string           `json:"server"`
	Status       DiagnosticStatus `json:"status"`
	SettleMethod string           `json:"settleMethod,omitempty"`
	DurationMs   int64            `json:"durationMs"`
	Reason       string           `json:"reason,omitempty"`
}

// DiagnosticsRequest configures a diagnostics check or baseline capture.
type DiagnosticsRequest struct {
	Workspace       string   `json:"workspace,omitempty"`
	Files           []string `json:"files,omitempty"`
	Mode            string   `json:"mode,omitempty"` // "delta" (default when baseline exists) or "all"
	CaptureBaseline bool     `json:"captureBaseline,omitempty"`
	IncludeWarnings bool     `json:"includeWarnings,omitempty"`
	TimeoutMs       int      `json:"timeoutMs,omitempty"`
	MaxDiagnostics  int      `json:"maxDiagnostics,omitempty"`
	// SessionID scopes the stored baseline: a baseline captured under one session id is only used by delta
	// checks that carry the same id, so concurrent agent sessions in one workspace never replace each other's
	// baseline. Callers without a session share the unnamed baseline of the workspace.
	SessionID string `json:"sessionId,omitempty"`
	// TolerateMissingFiles makes a requested file that does not exist (a file about to be created or one that was
	// just deleted) a quiet no-op instead of a NOT_FOUND error. The files around it are still checked.
	TolerateMissingFiles bool `json:"tolerateMissingFiles,omitempty"`
}

// DiagnosticsResult is the response envelope for diagnostics checks.
type DiagnosticsResult struct {
	Success             bool             `json:"success"`
	Workspace           string           `json:"workspace"`
	Status              DiagnosticStatus `json:"status"`
	Mode                string           `json:"mode"`
	Diagnostics         []Diagnostic     `json:"diagnostics"`
	TotalCount          int              `json:"totalCount"`
	Truncated           bool             `json:"truncated,omitempty"`
	FilteredPreExisting int              `json:"filteredPreExisting,omitempty"`
	// CheckedFiles and SkippedFiles are set only when discovery stopped at its limit: the number of files
	// checked and the (lower bound of the) number of workspace files left unchecked.
	CheckedFiles int                 `json:"checkedFiles,omitempty"`
	SkippedFiles int                 `json:"skippedFiles,omitempty"`
	Servers      []ServerCheckStatus `json:"servers"`
	DurationMs   int64               `json:"durationMs"`
}

// Reasons a diagnostics check had no source file to run on. They describe a request that has nothing to verify,
// not a language server that failed to settle.
const (
	ReasonNoSupportedFiles = "no supported language files to check"
	ReasonNoModifiedFiles  = "no modified or supported source files found in workspace"
)

// NothingToCheck reports whether the result is the unknown verdict of a check that found no source file of a
// supported language to run on (for example an edit of a Markdown file), as opposed to a server that did not settle.
func (r *DiagnosticsResult) NothingToCheck() bool {
	if r == nil || r.Status != StatusUnknown || len(r.Servers) != 1 {
		return false
	}
	srv := r.Servers[0]
	return srv.Language == "" && srv.Server == "" && (srv.Reason == ReasonNoSupportedFiles || srv.Reason == ReasonNoModifiedFiles)
}

// Normalize replaces nil wire slices with empty non-nil slices so JSON marshaling emits [] rather than null.
func (r *DiagnosticsResult) Normalize() {
	if r == nil {
		return
	}
	if r.Diagnostics == nil {
		r.Diagnostics = []Diagnostic{}
	}
	if r.Servers == nil {
		r.Servers = []ServerCheckStatus{}
	}
}

// LocationRequest addresses a symbol by {file, line, symbol} (1-based line) with optional 1-based column override.
type LocationRequest struct {
	Workspace    string `json:"workspace,omitempty"`
	File         string `json:"file"`
	Line         int    `json:"line"`
	Symbol       string `json:"symbol,omitempty"`
	Column       int    `json:"column,omitempty"`
	ContextLines int    `json:"contextLines,omitempty"`
	TimeoutMs    int    `json:"timeoutMs,omitempty"`
}

// ReferencesRequest extends LocationRequest with reference-search controls.
type ReferencesRequest struct {
	Workspace          string `json:"workspace,omitempty"`
	File               string `json:"file"`
	Line               int    `json:"line"`
	Symbol             string `json:"symbol,omitempty"`
	Column             int    `json:"column,omitempty"`
	IncludeDeclaration bool   `json:"includeDeclaration,omitempty"`
	MaxResults         int    `json:"maxResults,omitempty"`
	ContextLines       int    `json:"contextLines,omitempty"`
	TimeoutMs          int    `json:"timeoutMs,omitempty"`
}

// LocationHit is a single definition or reference hit enriched with inline source context.
type LocationHit struct {
	File            string `json:"file"`
	Line            int    `json:"line"`
	Column          int    `json:"column"`
	EndLine         int    `json:"endLine,omitempty"`
	EnclosingSymbol string `json:"enclosingSymbol,omitempty"`
	Snippet         string `json:"snippet,omitempty"`
}

// LocationsResult is the response envelope for definition and references lookups.
type LocationsResult struct {
	Success            bool          `json:"success"`
	Workspace          string        `json:"workspace"`
	ResolvedSymbol     string        `json:"resolvedSymbol,omitempty"`
	ResolvedLine       int           `json:"resolvedLine"`
	ResolvedColumn     int           `json:"resolvedColumn"`
	Hits               []LocationHit `json:"hits"`
	TotalCount         int           `json:"totalCount"`
	Truncated          bool          `json:"truncated,omitempty"`
	IndexingIncomplete bool          `json:"indexingIncomplete,omitempty"`
	Server             string        `json:"server,omitempty"`
	DurationMs         int64         `json:"durationMs"`
}

// Normalize replaces nil wire slices with empty non-nil slices so JSON marshaling emits [] rather than null.
func (r *LocationsResult) Normalize() {
	if r == nil {
		return
	}
	if r.Hits == nil {
		r.Hits = []LocationHit{}
	}
}

// HoverResult is the response envelope for hover lookups.
type HoverResult struct {
	Success        bool   `json:"success"`
	Workspace      string `json:"workspace"`
	ResolvedSymbol string `json:"resolvedSymbol,omitempty"`
	ResolvedLine   int    `json:"resolvedLine"`
	ResolvedColumn int    `json:"resolvedColumn"`
	Contents       string `json:"contents"`
	Server         string `json:"server,omitempty"`
	DurationMs     int64  `json:"durationMs"`
}

// SymbolsRequest queries either one file's outline (File != "") or workspace symbols (Query != "").
type SymbolsRequest struct {
	Workspace    string `json:"workspace,omitempty"`
	File         string `json:"file,omitempty"`
	Query        string `json:"query,omitempty"`
	MaxResults   int    `json:"maxResults,omitempty"`
	ContextLines int    `json:"contextLines,omitempty"`
	TimeoutMs    int    `json:"timeoutMs,omitempty"`
}

// SymbolHit is one symbol returned by document outline or workspace search.
type SymbolHit struct {
	Name      string  `json:"name"`
	Kind      string  `json:"kind"`
	Container string  `json:"container,omitempty"`
	File      string  `json:"file"`
	Line      int     `json:"line"`
	EndLine   int     `json:"endLine,omitempty"`
	Detail    string  `json:"detail,omitempty"`
	Score     float64 `json:"score,omitempty"`
	Snippet   string  `json:"snippet,omitempty"`
}

// SymbolsResult is the response envelope for symbols queries.
type SymbolsResult struct {
	Success            bool        `json:"success"`
	Workspace          string      `json:"workspace"`
	Mode               string      `json:"mode"` // "document" or "workspace"
	Symbols            []SymbolHit `json:"symbols"`
	TotalCount         int         `json:"totalCount"`
	Truncated          bool        `json:"truncated,omitempty"`
	IndexingIncomplete bool        `json:"indexingIncomplete,omitempty"`
	// UntrustedLanguages lists the languages of the workspace that were left out because their language server
	// is a project-local binary and the workspace is not trusted. The symbols of the other languages are returned.
	UntrustedLanguages []string `json:"untrustedLanguages,omitempty"`
	Source             string   `json:"source,omitempty"` // "lsp", "hybrid", or "bm25"
	DurationMs         int64    `json:"durationMs"`
}

// Normalize replaces nil wire slices with empty non-nil slices so JSON marshaling emits [] rather than null.
func (r *SymbolsResult) Normalize() {
	if r == nil {
		return
	}
	if r.Symbols == nil {
		r.Symbols = []SymbolHit{}
	}
}

// StatusRequest queries workspace and language server runtime health.
type StatusRequest struct {
	Workspace string `json:"workspace,omitempty"`
}

// ServerInfo describes one language server's live or available state for a workspace.
type ServerInfo struct {
	Language       string `json:"language"`
	Name           string `json:"name"`
	Workspace      string `json:"workspace,omitempty"`
	State          string `json:"state"` // "running", "evicted", "stopped", "available", "unavailable"
	Binary         string `json:"binary,omitempty"`
	Source         string `json:"source,omitempty"` // "project-local", "path", "managed"
	Trusted        bool   `json:"trusted"`
	Indexing       bool   `json:"indexing,omitempty"`
	OpenDocuments  int    `json:"openDocuments,omitempty"`
	SettleStrategy string `json:"settleStrategy,omitempty"`
	IdleSeconds    int64  `json:"idleSeconds,omitempty"`
	LastError      string `json:"lastError,omitempty"`
}

// StatusResult is the response envelope for workspace_status.
type StatusResult struct {
	Success            bool         `json:"success"`
	Workspace          string       `json:"workspace"`
	Trusted            bool         `json:"trusted"`
	Daemon             bool         `json:"daemon"`
	Version            string       `json:"version"`
	IdleEvictSeconds   int64        `json:"idleEvictSeconds"`
	Servers            []ServerInfo `json:"servers"`
	AvailableLanguages []string     `json:"availableLanguages"`
}

// Normalize replaces nil wire slices with empty non-nil slices so JSON marshaling emits [] rather than null.
func (r *StatusResult) Normalize() {
	if r == nil {
		return
	}
	if r.Servers == nil {
		r.Servers = []ServerInfo{}
	}
	if r.AvailableLanguages == nil {
		r.AvailableLanguages = []string{}
	}
}

// Backend is the core code-intelligence contract satisfied by both the local WorkspaceManager
// and the remote shared-daemon HTTP/Unix-socket client.
type Backend interface {
	Diagnostics(ctx context.Context, req DiagnosticsRequest) (*DiagnosticsResult, error)
	Definition(ctx context.Context, req LocationRequest) (*LocationsResult, error)
	References(ctx context.Context, req ReferencesRequest) (*LocationsResult, error)
	Hover(ctx context.Context, req LocationRequest) (*HoverResult, error)
	Symbols(ctx context.Context, req SymbolsRequest) (*SymbolsResult, error)
	WorkspaceStatus(ctx context.Context, req StatusRequest) (*StatusResult, error)
}
