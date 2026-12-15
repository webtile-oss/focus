// Package lsp implements a curated LSP 3.17 JSON-RPC 2.0 client, language server
// registry, trust-gated binary resolution, and tiered diagnostic settling for webtile-focus.
package lsp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

// Diagnostic severity levels defined by LSP 3.17.
const (
	SeverityError   = 1
	SeverityWarning = 2
	SeverityInfo    = 3
	SeverityHint    = 4
)

// Document diagnostic report kinds defined by LSP 3.17.
const (
	DiagnosticReportKindFull      = "full"
	DiagnosticReportKindUnchanged = "unchanged"
)

// Symbol kinds defined by LSP 3.17.
const (
	SymbolKindFile          = 1
	SymbolKindModule        = 2
	SymbolKindNamespace     = 3
	SymbolKindPackage       = 4
	SymbolKindClass         = 5
	SymbolKindMethod        = 6
	SymbolKindProperty      = 7
	SymbolKindField         = 8
	SymbolKindConstructor   = 9
	SymbolKindEnum          = 10
	SymbolKindInterface     = 11
	SymbolKindFunction      = 12
	SymbolKindVariable      = 13
	SymbolKindConstant      = 14
	SymbolKindStr           = 15
	SymbolKindNumber        = 16
	SymbolKindBoolean       = 17
	SymbolKindArray         = 18
	SymbolKindObject        = 19
	SymbolKindKey           = 20
	SymbolKindNull          = 21
	SymbolKindEnumMember    = 22
	SymbolKindStruct        = 23
	SymbolKindEvent         = 24
	SymbolKindOperator      = 25
	SymbolKindTypeParameter = 26
)

// Position represents a zero-based line and UTF-16 code unit offset in a text document.
type Position struct {
	Line      int `json:"line"`
	Character int `json:"character"`
}

// Range represents a text span defined by inclusive Start and exclusive End positions.
type Range struct {
	Start Position `json:"start"`
	End   Position `json:"end"`
}

// Location represents a specific range inside a resource identified by URI.
type Location struct {
	URI   string `json:"uri"`
	Range Range  `json:"range"`
}

// LocationLink represents a link between a source origin range and a target definition range.
type LocationLink struct {
	OriginSelectionRange *Range `json:"originSelectionRange,omitempty"`
	TargetURI            string `json:"targetUri"`
	TargetRange          Range  `json:"targetRange"`
	TargetSelectionRange Range  `json:"targetSelectionRange"`
}

// Diagnostic represents a compiler or language server diagnostic message.
type Diagnostic struct {
	Range    Range  `json:"range"`
	Severity int    `json:"severity,omitempty"`
	Code     any    `json:"code,omitempty"`
	Source   string `json:"source,omitempty"`
	Message  string `json:"message"`
}

// CodeString formats Diagnostic.Code (which may be a string or number in LSP) as a string.
func (d Diagnostic) CodeString() string {
	switch v := d.Code.(type) {
	case nil:
		return ""
	case string:
		return v
	case json.Number:
		return v.String()
	case float64:
		if v == float64(int64(v)) {
			return strconv.FormatInt(int64(v), 10)
		}
		return strconv.FormatFloat(v, 'f', -1, 64)
	case int:
		return strconv.Itoa(v)
	case int64:
		return strconv.FormatInt(v, 10)
	default:
		return fmt.Sprint(v)
	}
}

// PublishDiagnosticsParams is the payload of a textDocument/publishDiagnostics notification.
type PublishDiagnosticsParams struct {
	URI         string       `json:"uri"`
	Version     *int         `json:"version,omitempty"`
	Diagnostics []Diagnostic `json:"diagnostics"`
}

// DocumentDiagnosticParams is the request payload for textDocument/diagnostic (LSP 3.17 pull).
type DocumentDiagnosticParams struct {
	TextDocument     TextDocumentIdentifier `json:"textDocument"`
	Identifier       string                 `json:"identifier,omitempty"`
	PreviousResultID string                 `json:"previousResultId,omitempty"`
}

// DocumentDiagnosticReport represents either a "full" or "unchanged" pull diagnostic report.
type DocumentDiagnosticReport struct {
	Kind             string                              `json:"kind"`
	ResultID         string                              `json:"resultId,omitempty"`
	Items            []Diagnostic                        `json:"items,omitempty"`
	RelatedDocuments map[string]DocumentDiagnosticReport `json:"relatedDocuments,omitempty"`
}

// WorkDoneProgressValue describes the value object inside a $/progress notification.
type WorkDoneProgressValue struct {
	Kind        string `json:"kind"` // "begin", "report", or "end"
	Title       string `json:"title,omitempty"`
	Message     string `json:"message,omitempty"`
	Percentage  *int   `json:"percentage,omitempty"`
	Cancellable *bool  `json:"cancellable,omitempty"`
}

// ProgressParams is the payload of a $/progress notification.
type ProgressParams struct {
	Token json.RawMessage       `json:"token"`
	Value WorkDoneProgressValue `json:"value"`
}

// TokenKey returns a canonical map key for Token (which may be a JSON string or number).
func (p ProgressParams) TokenKey() string {
	trimmed := bytes.TrimSpace(p.Token)
	if len(trimmed) == 0 {
		return ""
	}
	return string(trimmed)
}

// TextDocumentIdentifier identifies a text document by URI.
type TextDocumentIdentifier struct {
	URI string `json:"uri"`
}

// VersionedTextDocumentIdentifier identifies a specific version of a text document.
type VersionedTextDocumentIdentifier struct {
	URI     string `json:"uri"`
	Version int    `json:"version"`
}

// TextDocumentItem transfers an open text document from client to server.
type TextDocumentItem struct {
	URI        string `json:"uri"`
	LanguageID string `json:"languageId"`
	Version    int    `json:"version"`
	Text       string `json:"text"`
}

// DidOpenTextDocumentParams is the payload for textDocument/didOpen.
type DidOpenTextDocumentParams struct {
	TextDocument TextDocumentItem `json:"textDocument"`
}

// TextDocumentContentChangeEvent carries a full-document text replacement for didChange.
type TextDocumentContentChangeEvent struct {
	Text string `json:"text"`
}

// DidChangeTextDocumentParams is the payload for textDocument/didChange.
type DidChangeTextDocumentParams struct {
	TextDocument   VersionedTextDocumentIdentifier  `json:"textDocument"`
	ContentChanges []TextDocumentContentChangeEvent `json:"contentChanges"`
}

// DidCloseTextDocumentParams is the payload for textDocument/didClose.
type DidCloseTextDocumentParams struct {
	TextDocument TextDocumentIdentifier `json:"textDocument"`
}

// FileChangeTypeDeleted is the FileEvent type reporting that a watched file no longer exists.
const FileChangeTypeDeleted = 3

// FileEvent describes one watched-file change for workspace/didChangeWatchedFiles.
type FileEvent struct {
	URI  string `json:"uri"`
	Type int    `json:"type"`
}

// DidChangeWatchedFilesParams is the payload for workspace/didChangeWatchedFiles.
type DidChangeWatchedFilesParams struct {
	Changes []FileEvent `json:"changes"`
}

// TextDocumentPositionParams identifies a position within a text document.
type TextDocumentPositionParams struct {
	TextDocument TextDocumentIdentifier `json:"textDocument"`
	Position     Position               `json:"position"`
}

// ReferenceContext configures whether reference queries include the symbol declaration.
type ReferenceContext struct {
	IncludeDeclaration bool `json:"includeDeclaration"`
}

// ReferenceParams is the request payload for textDocument/references.
type ReferenceParams struct {
	TextDocument TextDocumentIdentifier `json:"textDocument"`
	Position     Position               `json:"position"`
	Context      ReferenceContext       `json:"context"`
}

// DocumentSymbolParams is the request payload for textDocument/documentSymbol.
type DocumentSymbolParams struct {
	TextDocument TextDocumentIdentifier `json:"textDocument"`
}

// WorkspaceSymbolParams is the request payload for workspace/symbol.
type WorkspaceSymbolParams struct {
	Query string `json:"query"`
}

// DocumentSymbol represents a hierarchical symbol inside a document.
type DocumentSymbol struct {
	Name           string           `json:"name"`
	Detail         string           `json:"detail,omitempty"`
	Kind           int              `json:"kind"`
	Range          Range            `json:"range"`
	SelectionRange Range            `json:"selectionRange"`
	Children       []DocumentSymbol `json:"children,omitempty"`
}

// SymbolInformation represents a flat symbol with a Location and optional ContainerName.
type SymbolInformation struct {
	Name          string   `json:"name"`
	Kind          int      `json:"kind"`
	Location      Location `json:"location"`
	ContainerName string   `json:"containerName,omitempty"`
}

// Symbol is the unified normalized symbol representation produced from either
// hierarchical DocumentSymbol trees or flat SymbolInformation responses.
type Symbol struct {
	Name           string
	Detail         string
	Kind           int
	ContainerName  string
	URI            string
	Range          Range
	SelectionRange Range
}

// MarkupContent represents hover or documentation content with a kind ("plaintext" or "markdown").
type MarkupContent struct {
	Kind  string `json:"kind"`
	Value string `json:"value"`
}

// MarkedString represents legacy LSP hover content as a language-tagged code block.
type MarkedString struct {
	Language string `json:"language,omitempty"`
	Value    string `json:"value"`
}

// Hover represents the result of a textDocument/hover request.
// Contents supports MarkupContent, MarkedString (string or object), and []MarkedString.
type Hover struct {
	Contents json.RawMessage `json:"contents"`
	Range    *Range          `json:"range,omitempty"`
}

// Text extracts normalized markdown/plain text from Hover.Contents.
func (h *Hover) Text() string {
	if h == nil {
		return ""
	}
	return FormatHoverContents(h.Contents)
}

// FormatHoverContents converts raw LSP Hover.contents JSON (MarkupContent, MarkedString,
// or []MarkedString) into a single clean text string.
func FormatHoverContents(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	switch trimmed[0] {
	case '"':
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return ""
		}
		return strings.TrimSpace(s)
	case '{':
		return formatHoverObject(trimmed)
	case '[':
		var items []json.RawMessage
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return ""
		}
		parts := make([]string, 0, len(items))
		for _, item := range items {
			if part := FormatHoverContents(item); part != "" {
				parts = append(parts, part)
			}
		}
		return strings.Join(parts, "\n\n")
	default:
		return ""
	}
}

func formatHoverObject(raw []byte) string {
	var obj struct {
		Kind     string `json:"kind"`
		Language string `json:"language"`
		Value    string `json:"value"`
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		return ""
	}
	val := strings.TrimSpace(obj.Value)
	if val == "" {
		return ""
	}
	if obj.Language != "" {
		return "```" + obj.Language + "\n" + val + "\n```"
	}
	return val
}

// ExecuteCommandParams is the request payload for workspace/executeCommand.
type ExecuteCommandParams struct {
	Command   string `json:"command"`
	Arguments []any  `json:"arguments,omitempty"`
}

// WorkspaceFolder describes one root folder in a workspace.
type WorkspaceFolder struct {
	URI  string `json:"uri"`
	Name string `json:"name"`
}

// ClientInfo identifies the LSP client during initialization.
type ClientInfo struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
}

// ServerInfo identifies the LSP server returned in InitializeResult.
type ServerInfo struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
}

// WindowClientCapabilities advertises window-level LSP client capabilities.
type WindowClientCapabilities struct {
	WorkDoneProgress bool `json:"workDoneProgress,omitempty"`
}

// WorkspaceSymbolClientCapabilities advertises workspace/symbol support.
type WorkspaceSymbolClientCapabilities struct {
	DynamicRegistration bool `json:"dynamicRegistration,omitempty"`
}

// WorkspaceClientCapabilities advertises workspace-level LSP client capabilities.
type WorkspaceClientCapabilities struct {
	WorkspaceFolders bool                               `json:"workspaceFolders,omitempty"`
	Configuration    bool                               `json:"configuration,omitempty"`
	Symbol           *WorkspaceSymbolClientCapabilities `json:"symbol,omitempty"`
}

// TextDocumentSyncClientCapabilities advertises document synchronization capabilities.
type TextDocumentSyncClientCapabilities struct {
	DidSave bool `json:"didSave,omitempty"`
}

// PublishDiagnosticsClientCapabilities advertises publishDiagnostics support.
type PublishDiagnosticsClientCapabilities struct {
	VersionSupport bool `json:"versionSupport,omitempty"`
}

// DiagnosticClientCapabilities advertises LSP 3.17 pull diagnostics support.
type DiagnosticClientCapabilities struct {
	DynamicRegistration bool `json:"dynamicRegistration,omitempty"`
}

// HoverClientCapabilities advertises supported hover content formats.
type HoverClientCapabilities struct {
	ContentFormat []string `json:"contentFormat,omitempty"`
}

// DefinitionClientCapabilities advertises definition response capabilities.
type DefinitionClientCapabilities struct {
	LinkSupport bool `json:"linkSupport,omitempty"`
}

// DocumentSymbolClientCapabilities advertises document symbol capabilities.
type DocumentSymbolClientCapabilities struct {
	HierarchicalDocumentSymbolSupport bool `json:"hierarchicalDocumentSymbolSupport,omitempty"`
}

// TextDocumentClientCapabilities advertises textDocument-level LSP client capabilities.
type TextDocumentClientCapabilities struct {
	Synchronization    *TextDocumentSyncClientCapabilities   `json:"synchronization,omitempty"`
	PublishDiagnostics *PublishDiagnosticsClientCapabilities `json:"publishDiagnostics,omitempty"`
	Diagnostic         *DiagnosticClientCapabilities         `json:"diagnostic,omitempty"`
	Hover              *HoverClientCapabilities              `json:"hover,omitempty"`
	Definition         *DefinitionClientCapabilities         `json:"definition,omitempty"`
	DocumentSymbol     *DocumentSymbolClientCapabilities     `json:"documentSymbol,omitempty"`
}

// ClientCapabilities is the client capability tree sent in initialize.
type ClientCapabilities struct {
	Window       *WindowClientCapabilities       `json:"window,omitempty"`
	Workspace    *WorkspaceClientCapabilities    `json:"workspace,omitempty"`
	TextDocument *TextDocumentClientCapabilities `json:"textDocument,omitempty"`
}

// NewClientCapabilities constructs LSP 3.17 client capabilities.
// It always advertises publishDiagnostics.versionSupport and window.workDoneProgress,
// and only advertises textDocument.diagnostic when enablePullDiagnostics is true
// (because push servers such as pyright stop pushing diagnostics if pull is advertised).
func NewClientCapabilities(enablePullDiagnostics bool) ClientCapabilities {
	td := &TextDocumentClientCapabilities{
		Synchronization: &TextDocumentSyncClientCapabilities{
			DidSave: true,
		},
		PublishDiagnostics: &PublishDiagnosticsClientCapabilities{
			VersionSupport: true,
		},
		Hover: &HoverClientCapabilities{
			ContentFormat: []string{"markdown", "plaintext"},
		},
		Definition: &DefinitionClientCapabilities{
			LinkSupport: true,
		},
		DocumentSymbol: &DocumentSymbolClientCapabilities{
			HierarchicalDocumentSymbolSupport: true,
		},
	}
	if enablePullDiagnostics {
		td.Diagnostic = &DiagnosticClientCapabilities{}
	}
	return ClientCapabilities{
		Window: &WindowClientCapabilities{
			WorkDoneProgress: true,
		},
		Workspace: &WorkspaceClientCapabilities{
			WorkspaceFolders: true,
			Configuration:    true,
			Symbol:           &WorkspaceSymbolClientCapabilities{},
		},
		TextDocument: td,
	}
}

// ExecuteCommandOptions lists custom commands advertised by the server.
type ExecuteCommandOptions struct {
	Commands []string `json:"commands,omitempty"`
}

// ServerCapabilities captures the subset of LSP 3.17 server capabilities used by webtile-focus.
type ServerCapabilities struct {
	TextDocumentSync        json.RawMessage        `json:"textDocumentSync,omitempty"`
	DiagnosticProvider      json.RawMessage        `json:"diagnosticProvider,omitempty"`
	ExecuteCommandProvider  *ExecuteCommandOptions `json:"executeCommandProvider,omitempty"`
	DefinitionProvider      json.RawMessage        `json:"definitionProvider,omitempty"`
	ReferencesProvider      json.RawMessage        `json:"referencesProvider,omitempty"`
	HoverProvider           json.RawMessage        `json:"hoverProvider,omitempty"`
	DocumentSymbolProvider  json.RawMessage        `json:"documentSymbolProvider,omitempty"`
	WorkspaceSymbolProvider json.RawMessage        `json:"workspaceSymbolProvider,omitempty"`
}

// SupportsPullDiagnostics reports whether the server advertised textDocument/diagnostic support.
func (c ServerCapabilities) SupportsPullDiagnostics() bool {
	trimmed := bytes.TrimSpace(c.DiagnosticProvider)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || bytes.Equal(trimmed, []byte("false")) {
		return false
	}
	return true
}

// SupportsCommand reports whether command appears in executeCommandProvider.commands.
func (c ServerCapabilities) SupportsCommand(command string) bool {
	if c.ExecuteCommandProvider == nil {
		return false
	}
	return slices.Contains(c.ExecuteCommandProvider.Commands, command)
}

// InitializeParams is the request payload for initialize.
type InitializeParams struct {
	ProcessID             int                `json:"processId"`
	ClientInfo            *ClientInfo        `json:"clientInfo,omitempty"`
	RootURI               string             `json:"rootUri"`
	WorkspaceFolders      []WorkspaceFolder  `json:"workspaceFolders,omitempty"`
	Capabilities          ClientCapabilities `json:"capabilities"`
	InitializationOptions any                `json:"initializationOptions,omitempty"`
}

// InitializeResult is the response payload for initialize.
type InitializeResult struct {
	Capabilities ServerCapabilities `json:"capabilities"`
	ServerInfo   *ServerInfo        `json:"serverInfo,omitempty"`
}

// SeverityString converts an LSP 3.17 diagnostic severity integer (1..4) to a lowercase label.
func SeverityString(severity int) string {
	switch severity {
	case SeverityError:
		return "error"
	case SeverityWarning:
		return "warning"
	case SeverityInfo:
		return "info"
	case SeverityHint:
		return "hint"
	default:
		return "unknown"
	}
}

// SymbolKindString converts an LSP 3.17 SymbolKind integer (1..26) to a string label.
func SymbolKindString(kind int) string {
	switch kind {
	case SymbolKindFile:
		return "file"
	case SymbolKindModule:
		return "module"
	case SymbolKindNamespace:
		return "namespace"
	case SymbolKindPackage:
		return "package"
	case SymbolKindClass:
		return "class"
	case SymbolKindMethod:
		return "method"
	case SymbolKindProperty:
		return "property"
	case SymbolKindField:
		return "field"
	case SymbolKindConstructor:
		return "constructor"
	case SymbolKindEnum:
		return "enum"
	case SymbolKindInterface:
		return "interface"
	case SymbolKindFunction:
		return "function"
	case SymbolKindVariable:
		return "variable"
	case SymbolKindConstant:
		return "constant"
	case SymbolKindStr:
		return "string"
	case SymbolKindNumber:
		return "number"
	case SymbolKindBoolean:
		return "boolean"
	case SymbolKindArray:
		return "array"
	case SymbolKindObject:
		return "object"
	case SymbolKindKey:
		return "key"
	case SymbolKindNull:
		return "null"
	case SymbolKindEnumMember:
		return "enumMember"
	case SymbolKindStruct:
		return "struct"
	case SymbolKindEvent:
		return "event"
	case SymbolKindOperator:
		return "operator"
	case SymbolKindTypeParameter:
		return "typeParameter"
	default:
		return "unknown"
	}
}

// NormalizeDocumentSymbols flattens hierarchical DocumentSymbol trees into unified Symbols,
// setting each child's ContainerName to its immediate parent symbol name.
func NormalizeDocumentSymbols(uri string, syms []DocumentSymbol) []Symbol {
	out := make([]Symbol, 0, len(syms))
	var walk func(items []DocumentSymbol, container string)
	walk = func(items []DocumentSymbol, container string) {
		for _, s := range items {
			sel := s.SelectionRange
			if isZeroRange(sel) {
				sel = s.Range
			}
			out = append(out, Symbol{
				Name:           s.Name,
				Detail:         s.Detail,
				Kind:           s.Kind,
				ContainerName:  container,
				URI:            uri,
				Range:          s.Range,
				SelectionRange: sel,
			})
			if len(s.Children) > 0 {
				walk(s.Children, s.Name)
			}
		}
	}
	walk(syms, "")
	return out
}

// NormalizeSymbolInformation converts flat SymbolInformation records into unified Symbols.
func NormalizeSymbolInformation(syms []SymbolInformation) []Symbol {
	out := make([]Symbol, 0, len(syms))
	for _, s := range syms {
		out = append(out, Symbol{
			Name:           s.Name,
			Kind:           s.Kind,
			ContainerName:  s.ContainerName,
			URI:            s.Location.URI,
			Range:          s.Location.Range,
			SelectionRange: s.Location.Range,
		})
	}
	return out
}

// ParseDocumentSymbols parses raw JSON returned by textDocument/documentSymbol,
// handling null, hierarchical []DocumentSymbol, and flat []SymbolInformation.
func ParseDocumentSymbols(uri string, raw json.RawMessage) ([]Symbol, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	var elems []json.RawMessage
	if err := json.Unmarshal(trimmed, &elems); err != nil {
		return nil, fmt.Errorf("parse document symbols: %w", err)
	}
	if len(elems) == 0 {
		return nil, nil
	}
	var probe struct {
		Location *Location `json:"location"`
	}
	if err := json.Unmarshal(elems[0], &probe); err != nil {
		return nil, fmt.Errorf("probe document symbol: %w", err)
	}
	if probe.Location != nil {
		var flat []SymbolInformation
		if err := json.Unmarshal(trimmed, &flat); err != nil {
			return nil, fmt.Errorf("parse flat symbol information: %w", err)
		}
		return NormalizeSymbolInformation(flat), nil
	}
	var hier []DocumentSymbol
	if err := json.Unmarshal(trimmed, &hier); err != nil {
		return nil, fmt.Errorf("parse hierarchical document symbols: %w", err)
	}
	return NormalizeDocumentSymbols(uri, hier), nil
}

// ParseWorkspaceSymbols parses raw JSON returned by workspace/symbol into unified Symbols.
func ParseWorkspaceSymbols(raw json.RawMessage) ([]Symbol, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	var flat []SymbolInformation
	if err := json.Unmarshal(trimmed, &flat); err != nil {
		return nil, fmt.Errorf("parse workspace symbols: %w", err)
	}
	return NormalizeSymbolInformation(flat), nil
}

// ParseLocations parses raw JSON returned by definition or references requests,
// handling null, single Location, []Location, and []LocationLink.
func ParseLocations(raw json.RawMessage) ([]Location, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	if trimmed[0] == '{' {
		loc, ok, err := parseOneLocation(trimmed)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, nil
		}
		return []Location{loc}, nil
	}
	var elems []json.RawMessage
	if err := json.Unmarshal(trimmed, &elems); err != nil {
		return nil, fmt.Errorf("parse locations: %w", err)
	}
	out := make([]Location, 0, len(elems))
	for _, elem := range elems {
		loc, ok, err := parseOneLocation(elem)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, loc)
		}
	}
	return out, nil
}

func parseOneLocation(raw []byte) (Location, bool, error) {
	var item struct {
		URI                  string `json:"uri"`
		Range                Range  `json:"range"`
		TargetURI            string `json:"targetUri"`
		TargetRange          Range  `json:"targetRange"`
		TargetSelectionRange Range  `json:"targetSelectionRange"`
	}
	if err := json.Unmarshal(raw, &item); err != nil {
		return Location{}, false, fmt.Errorf("parse location item: %w", err)
	}
	if item.TargetURI != "" {
		rng := item.TargetSelectionRange
		if isZeroRange(rng) {
			rng = item.TargetRange
		}
		return Location{URI: item.TargetURI, Range: rng}, true, nil
	}
	if item.URI != "" {
		return Location{URI: item.URI, Range: item.Range}, true, nil
	}
	return Location{}, false, nil
}

func isZeroRange(r Range) bool {
	return r.Start.Line == 0 && r.Start.Character == 0 && r.End.Line == 0 && r.End.Character == 0
}

// PathToURI converts a filesystem path into a file:// URI across Linux, macOS, and Windows.
func PathToURI(p string) string {
	if p == "" {
		return ""
	}
	if strings.HasPrefix(strings.ToLower(p), "file://") {
		return p
	}
	// Handle Windows UNC paths (\\host\share\path).
	if rest, ok := strings.CutPrefix(p, `\\`); ok {
		rest = strings.ReplaceAll(rest, `\`, "/")
		host, sharePath, hasPath := strings.Cut(rest, "/")
		cleaned := "/"
		if hasPath {
			cleaned = path.Clean("/" + sharePath)
		}
		u := url.URL{Scheme: "file", Host: host, Path: cleaned}
		return "file://" + u.Host + u.EscapedPath()
	}
	// Handle Windows drive paths (C:\... or C:/...), even when invoked on non-Windows hosts.
	if isWindowsDrivePath(p) {
		slash := strings.ReplaceAll(p, `\`, "/")
		cleaned := path.Clean("/" + slash)
		u := url.URL{Scheme: "file", Path: cleaned}
		return "file://" + u.EscapedPath()
	}
	if !strings.HasPrefix(p, "/") {
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
	}
	if isWindowsDrivePath(p) {
		slash := strings.ReplaceAll(p, `\`, "/")
		cleaned := path.Clean("/" + slash)
		u := url.URL{Scheme: "file", Path: cleaned}
		return "file://" + u.EscapedPath()
	}
	slash := filepath.ToSlash(filepath.Clean(p))
	if !strings.HasPrefix(slash, "/") {
		slash = "/" + slash
	}
	u := url.URL{Scheme: "file", Path: slash}
	return "file://" + u.EscapedPath()
}

// URIToPath converts a file:// URI into a filesystem path across Linux, macOS, and Windows.
func URIToPath(uri string) (string, error) {
	u, err := url.Parse(uri)
	if err != nil {
		return "", fmt.Errorf("parse file URI %q: %w", uri, err)
	}
	if !strings.EqualFold(u.Scheme, "file") {
		return "", fmt.Errorf("unsupported URI scheme %q in %q", u.Scheme, uri)
	}
	p := u.Path
	// UNC path: file://host/share/file
	if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
		unc := "//" + u.Host + p
		if runtime.GOOS == "windows" {
			return filepath.FromSlash(unc), nil
		}
		return unc, nil
	}
	// Windows drive path encoded as /C:/... or /c:/...
	if len(p) >= 3 && p[0] == '/' && isASCIIAlpha(p[1]) && p[2] == ':' && (len(p) == 3 || p[3] == '/') {
		winPath := p[1:]
		if runtime.GOOS == "windows" {
			return filepath.Clean(filepath.FromSlash(winPath)), nil
		}
		return path.Clean(winPath), nil
	}
	if p == "" {
		return "", fmt.Errorf("empty path in file URI %q", uri)
	}
	return filepath.Clean(filepath.FromSlash(p)), nil
}

func isWindowsDrivePath(p string) bool {
	return len(p) >= 2 && isASCIIAlpha(p[0]) && p[1] == ':' && (len(p) == 2 || p[2] == '\\' || p[2] == '/')
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// ByteOffsetToUTF16 converts a UTF-8 byte offset within line into a 0-based UTF-16 code unit offset.
func ByteOffsetToUTF16(line string, byteOffset int) int {
	if byteOffset <= 0 {
		return 0
	}
	if byteOffset > len(line) {
		byteOffset = len(line)
	}
	u16 := 0
	for i := 0; i < byteOffset; {
		r, size := utf8.DecodeRuneInString(line[i:])
		if i+size > byteOffset {
			break
		}
		n := utf16.RuneLen(r)
		if n < 0 {
			n = 1
		}
		u16 += n
		i += size
	}
	return u16
}

// UTF16ToByteOffset converts a 0-based UTF-16 code unit offset into a UTF-8 byte offset in line.
func UTF16ToByteOffset(line string, utf16Col int) int {
	if utf16Col <= 0 {
		return 0
	}
	u16 := 0
	for i, r := range line {
		if u16 >= utf16Col {
			return i
		}
		n := utf16.RuneLen(r)
		if n < 0 {
			n = 1
		}
		if u16+n > utf16Col {
			// Offset points at the trailing surrogate of a supplementary rune.
			return i
		}
		u16 += n
	}
	return len(line)
}

// UTF16ToColumn1Based converts a 0-based UTF-16 code unit offset in line into a 1-based rune column.
func UTF16ToColumn1Based(line string, utf16Col int) int {
	if utf16Col <= 0 {
		return 1
	}
	u16 := 0
	col := 1
	for _, r := range line {
		if u16 >= utf16Col {
			return col
		}
		n := utf16.RuneLen(r)
		if n < 0 {
			n = 1
		}
		if u16+n > utf16Col {
			return col
		}
		u16 += n
		col++
	}
	return col
}

// Column1BasedToUTF16 converts a 1-based rune column in line into a 0-based UTF-16 code unit offset.
func Column1BasedToUTF16(line string, col1Based int) int {
	if col1Based <= 1 {
		return 0
	}
	target := col1Based - 1
	runeIdx := 0
	u16 := 0
	for _, r := range line {
		if runeIdx >= target {
			break
		}
		n := utf16.RuneLen(r)
		if n < 0 {
			n = 1
		}
		u16 += n
		runeIdx++
	}
	return u16
}

// FindSymbolUTF16Column locates symbol in lineText respecting identifier word boundaries
// and returns its 0-based UTF-16 column, 1-based rune column, and whether a match was found.
func FindSymbolUTF16Column(lineText, symbol string) (utf16Col int, col1Based int, ok bool) {
	if symbol == "" || lineText == "" {
		return 0, 0, false
	}
	firstRune, _ := utf8.DecodeRuneInString(symbol)
	lastRune, _ := utf8.DecodeLastRuneInString(symbol)
	checkLeft := isIdentRune(firstRune)
	checkRight := isIdentRune(lastRune)

	searchFrom := 0
	for searchFrom <= len(lineText)-len(symbol) {
		rel := strings.Index(lineText[searchFrom:], symbol)
		if rel < 0 {
			return 0, 0, false
		}
		idx := searchFrom + rel
		end := idx + len(symbol)

		leftOK := true
		if checkLeft && idx > 0 {
			prev, _ := utf8.DecodeLastRuneInString(lineText[:idx])
			leftOK = !isIdentRune(prev)
		}
		rightOK := true
		if checkRight && end < len(lineText) {
			next, _ := utf8.DecodeRuneInString(lineText[end:])
			rightOK = !isIdentRune(next)
		}
		if leftOK && rightOK {
			u16 := ByteOffsetToUTF16(lineText, idx)
			return u16, UTF16ToColumn1Based(lineText, u16), true
		}
		_, size := utf8.DecodeRuneInString(lineText[idx:])
		if size <= 0 {
			size = 1
		}
		searchFrom = idx + size
	}
	return 0, 0, false
}

func isIdentRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '$'
}
