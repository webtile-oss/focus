package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/webtile-oss/focus/internal/config"
	"github.com/webtile-oss/focus/internal/engine"
	"github.com/webtile-oss/focus/internal/ferr"
)

// Tool argument defaults and validation bounds.
const (
	defaultDiagnosticsTimeoutMs = int(config.DefaultSettleTimeout / time.Millisecond)
	defaultRequestTimeoutMs     = int(config.DefaultRequestTimeout / time.Millisecond)
	defaultMaxDiagnostics       = 50
	defaultMaxResults           = 50
	defaultContextLines         = config.DefaultContextLines

	minTimeoutMs    = 500
	maxTimeoutMs    = 120000
	maxFilesPerCall = 500
	maxDiagnostics  = 500
	maxResults      = 500
	maxContextLines = 20
	maxLineNumber   = 10000000
	maxColumnNumber = 100000

	// toolDeadlineGrace is added to timeoutMs to form the outer context deadline for a tool call.
	toolDeadlineGrace = 10 * time.Second
	// internalMessage is the sanitized message returned for unexpected failures and recovered panics.
	internalMessage = "internal error"
	// maxNameBytes bounds JSON field names echoed in INVALID_REQUEST messages.
	maxNameBytes = 64
)

// fieldNamePattern matches safe JSON field names that may be echoed in INVALID_REQUEST errors.
var fieldNamePattern = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

// diagnosticModes lists the valid values of diagnostics.mode when non-empty.
var diagnosticModes = []string{"delta", "all"}

// failureEnvelope is the minified JSON payload of an isError tool result.
type failureEnvelope struct {
	Success bool      `json:"success"`
	Code    ferr.Code `json:"code"`
	Error   string    `json:"error"`
}

// diagnosticsArgs holds decoded arguments for diagnostics with schema defaults prefilled.
type diagnosticsArgs struct {
	Workspace       string   `json:"workspace"`
	Files           []string `json:"files"`
	Mode            string   `json:"mode"`
	CaptureBaseline bool     `json:"captureBaseline"`
	IncludeWarnings bool     `json:"includeWarnings"`
	TimeoutMs       int      `json:"timeoutMs"`
	MaxDiagnostics  int      `json:"maxDiagnostics"`
}

func newDiagnosticsArgs() diagnosticsArgs {
	return diagnosticsArgs{
		TimeoutMs:      defaultDiagnosticsTimeoutMs,
		MaxDiagnostics: defaultMaxDiagnostics,
	}
}

func (a diagnosticsArgs) validate() error {
	if len(a.Files) > maxFilesPerCall {
		return invalidRequest(fmt.Sprintf("files must contain at most %d entries", maxFilesPerCall))
	}
	for _, f := range a.Files {
		if strings.TrimSpace(f) == "" {
			return invalidRequest("files entries must not be empty")
		}
	}
	if a.Mode != "" {
		if err := checkOneOf("mode", a.Mode, diagnosticModes); err != nil {
			return err
		}
	}
	if err := checkRange("timeoutMs", a.TimeoutMs, minTimeoutMs, maxTimeoutMs); err != nil {
		return err
	}
	return checkRange("maxDiagnostics", a.MaxDiagnostics, 1, maxDiagnostics)
}

// definitionArgs holds decoded arguments for definition with schema defaults prefilled.
type definitionArgs struct {
	Workspace    string `json:"workspace"`
	File         string `json:"file"`
	Line         int    `json:"line"`
	Symbol       string `json:"symbol"`
	Column       *int   `json:"column"`
	ContextLines int    `json:"contextLines"`
	TimeoutMs    int    `json:"timeoutMs"`
}

func newDefinitionArgs() definitionArgs {
	return definitionArgs{
		ContextLines: defaultContextLines,
		TimeoutMs:    defaultRequestTimeoutMs,
	}
}

func (a definitionArgs) validate() error {
	if err := checkLocationTarget(a.File, a.Line, a.Symbol, a.Column); err != nil {
		return err
	}
	if err := checkRange("contextLines", a.ContextLines, 0, maxContextLines); err != nil {
		return err
	}
	return checkRange("timeoutMs", a.TimeoutMs, minTimeoutMs, maxTimeoutMs)
}

// referencesArgs holds decoded arguments for references with schema defaults prefilled.
type referencesArgs struct {
	Workspace          string `json:"workspace"`
	File               string `json:"file"`
	Line               int    `json:"line"`
	Symbol             string `json:"symbol"`
	Column             *int   `json:"column"`
	IncludeDeclaration bool   `json:"includeDeclaration"`
	MaxResults         int    `json:"maxResults"`
	ContextLines       int    `json:"contextLines"`
	TimeoutMs          int    `json:"timeoutMs"`
}

func newReferencesArgs() referencesArgs {
	return referencesArgs{
		MaxResults:   defaultMaxResults,
		ContextLines: defaultContextLines,
		TimeoutMs:    defaultRequestTimeoutMs,
	}
}

func (a referencesArgs) validate() error {
	if err := checkLocationTarget(a.File, a.Line, a.Symbol, a.Column); err != nil {
		return err
	}
	if err := checkRange("maxResults", a.MaxResults, 1, maxResults); err != nil {
		return err
	}
	if err := checkRange("contextLines", a.ContextLines, 0, maxContextLines); err != nil {
		return err
	}
	return checkRange("timeoutMs", a.TimeoutMs, minTimeoutMs, maxTimeoutMs)
}

// hoverArgs holds decoded arguments for hover with schema defaults prefilled.
type hoverArgs struct {
	Workspace string `json:"workspace"`
	File      string `json:"file"`
	Line      int    `json:"line"`
	Symbol    string `json:"symbol"`
	Column    *int   `json:"column"`
	TimeoutMs int    `json:"timeoutMs"`
}

func newHoverArgs() hoverArgs {
	return hoverArgs{
		TimeoutMs: defaultRequestTimeoutMs,
	}
}

func (a hoverArgs) validate() error {
	if err := checkLocationTarget(a.File, a.Line, a.Symbol, a.Column); err != nil {
		return err
	}
	return checkRange("timeoutMs", a.TimeoutMs, minTimeoutMs, maxTimeoutMs)
}

// symbolsArgs holds decoded arguments for symbols with schema defaults prefilled.
type symbolsArgs struct {
	Workspace    string `json:"workspace"`
	File         string `json:"file"`
	Query        string `json:"query"`
	MaxResults   int    `json:"maxResults"`
	ContextLines int    `json:"contextLines"`
	TimeoutMs    int    `json:"timeoutMs"`
}

func newSymbolsArgs() symbolsArgs {
	return symbolsArgs{
		MaxResults: defaultMaxResults,
		TimeoutMs:  defaultRequestTimeoutMs,
	}
}

func (a symbolsArgs) validate() error {
	hasFile := strings.TrimSpace(a.File) != ""
	hasQuery := strings.TrimSpace(a.Query) != ""
	switch {
	case !hasFile && !hasQuery:
		return invalidRequest("file or query is required")
	case hasFile && hasQuery:
		return invalidRequest("specify either file or query, not both")
	}
	if err := checkRange("maxResults", a.MaxResults, 1, maxResults); err != nil {
		return err
	}
	if err := checkRange("contextLines", a.ContextLines, 0, maxContextLines); err != nil {
		return err
	}
	return checkRange("timeoutMs", a.TimeoutMs, minTimeoutMs, maxTimeoutMs)
}

// statusArgs holds decoded arguments for workspace_status.
type statusArgs struct {
	Workspace string `json:"workspace"`
}

// diagnosticsCall returns the ToolFunc for diagnostics.
func diagnosticsCall(backend engine.Backend) ToolFunc {
	return func(ctx context.Context, arguments json.RawMessage) (any, error) {
		args := newDiagnosticsArgs()
		if err := decodeArgs(arguments, &args); err != nil {
			return nil, err
		}
		if err := args.validate(); err != nil {
			return nil, err
		}
		if backend == nil {
			return nil, errors.New("mcpserver: nil backend")
		}
		ctx, cancel := context.WithTimeout(ctx, toolDeadline(args.TimeoutMs))
		defer cancel()
		res, err := backend.Diagnostics(ctx, engine.DiagnosticsRequest{
			Workspace:       args.Workspace,
			Files:           args.Files,
			Mode:            args.Mode,
			CaptureBaseline: args.CaptureBaseline,
			IncludeWarnings: args.IncludeWarnings,
			TimeoutMs:       args.TimeoutMs,
			MaxDiagnostics:  args.MaxDiagnostics,
		})
		if err != nil {
			return nil, err
		}
		if res == nil {
			return nil, errors.New("mcpserver: backend returned nil diagnostics result")
		}
		out := *res
		out.Normalize()
		return &out, nil
	}
}

// definitionCall returns the ToolFunc for definition.
func definitionCall(backend engine.Backend) ToolFunc {
	return func(ctx context.Context, arguments json.RawMessage) (any, error) {
		args := newDefinitionArgs()
		if err := decodeArgs(arguments, &args); err != nil {
			return nil, err
		}
		if err := args.validate(); err != nil {
			return nil, err
		}
		if backend == nil {
			return nil, errors.New("mcpserver: nil backend")
		}
		ctx, cancel := context.WithTimeout(ctx, toolDeadline(args.TimeoutMs))
		defer cancel()
		res, err := backend.Definition(ctx, engine.LocationRequest{
			Workspace:    args.Workspace,
			File:         args.File,
			Line:         args.Line,
			Symbol:       args.Symbol,
			Column:       derefInt(args.Column),
			ContextLines: args.ContextLines,
			TimeoutMs:    args.TimeoutMs,
		})
		if err != nil {
			return nil, err
		}
		if res == nil {
			return nil, errors.New("mcpserver: backend returned nil definition result")
		}
		out := *res
		out.Normalize()
		return &out, nil
	}
}

// referencesCall returns the ToolFunc for references.
func referencesCall(backend engine.Backend) ToolFunc {
	return func(ctx context.Context, arguments json.RawMessage) (any, error) {
		args := newReferencesArgs()
		if err := decodeArgs(arguments, &args); err != nil {
			return nil, err
		}
		if err := args.validate(); err != nil {
			return nil, err
		}
		if backend == nil {
			return nil, errors.New("mcpserver: nil backend")
		}
		ctx, cancel := context.WithTimeout(ctx, toolDeadline(args.TimeoutMs))
		defer cancel()
		res, err := backend.References(ctx, engine.ReferencesRequest{
			Workspace:          args.Workspace,
			File:               args.File,
			Line:               args.Line,
			Symbol:             args.Symbol,
			Column:             derefInt(args.Column),
			IncludeDeclaration: args.IncludeDeclaration,
			MaxResults:         args.MaxResults,
			ContextLines:       args.ContextLines,
			TimeoutMs:          args.TimeoutMs,
		})
		if err != nil {
			return nil, err
		}
		if res == nil {
			return nil, errors.New("mcpserver: backend returned nil references result")
		}
		out := *res
		out.Normalize()
		return &out, nil
	}
}

// hoverCall returns the ToolFunc for hover.
func hoverCall(backend engine.Backend) ToolFunc {
	return func(ctx context.Context, arguments json.RawMessage) (any, error) {
		args := newHoverArgs()
		if err := decodeArgs(arguments, &args); err != nil {
			return nil, err
		}
		if err := args.validate(); err != nil {
			return nil, err
		}
		if backend == nil {
			return nil, errors.New("mcpserver: nil backend")
		}
		ctx, cancel := context.WithTimeout(ctx, toolDeadline(args.TimeoutMs))
		defer cancel()
		res, err := backend.Hover(ctx, engine.LocationRequest{
			Workspace: args.Workspace,
			File:      args.File,
			Line:      args.Line,
			Symbol:    args.Symbol,
			Column:    derefInt(args.Column),
			TimeoutMs: args.TimeoutMs,
		})
		if err != nil {
			return nil, err
		}
		if res == nil {
			return nil, errors.New("mcpserver: backend returned nil hover result")
		}
		return res, nil
	}
}

// symbolsCall returns the ToolFunc for symbols.
func symbolsCall(backend engine.Backend) ToolFunc {
	return func(ctx context.Context, arguments json.RawMessage) (any, error) {
		args := newSymbolsArgs()
		if err := decodeArgs(arguments, &args); err != nil {
			return nil, err
		}
		if err := args.validate(); err != nil {
			return nil, err
		}
		if backend == nil {
			return nil, errors.New("mcpserver: nil backend")
		}
		ctx, cancel := context.WithTimeout(ctx, toolDeadline(args.TimeoutMs))
		defer cancel()
		res, err := backend.Symbols(ctx, engine.SymbolsRequest{
			Workspace:    args.Workspace,
			File:         args.File,
			Query:        args.Query,
			MaxResults:   args.MaxResults,
			ContextLines: args.ContextLines,
			TimeoutMs:    args.TimeoutMs,
		})
		if err != nil {
			return nil, err
		}
		if res == nil {
			return nil, errors.New("mcpserver: backend returned nil symbols result")
		}
		out := *res
		out.Normalize()
		return &out, nil
	}
}

// workspaceStatusCall returns the ToolFunc for workspace_status.
func workspaceStatusCall(backend engine.Backend) ToolFunc {
	return func(ctx context.Context, arguments json.RawMessage) (any, error) {
		var args statusArgs
		if err := decodeArgs(arguments, &args); err != nil {
			return nil, err
		}
		if backend == nil {
			return nil, errors.New("mcpserver: nil backend")
		}
		ctx, cancel := context.WithTimeout(ctx, toolDeadline(defaultRequestTimeoutMs))
		defer cancel()
		res, err := backend.WorkspaceStatus(ctx, engine.StatusRequest{
			Workspace: args.Workspace,
		})
		if err != nil {
			return nil, err
		}
		if res == nil {
			return nil, errors.New("mcpserver: backend returned nil workspace status result")
		}
		out := *res
		out.Normalize()
		return &out, nil
	}
}

// toolHandler adapts run to an mcp.ToolHandler. Every failure, including a recovered panic, becomes
// an isError result rather than a JSON-RPC protocol error. The first successful result also carries
// the session notice when notice produces one.
func toolHandler(tool string, run ToolFunc, logger *slog.Logger, notice *sessionNotice) mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		result := invoke(ctx, logger, tool, run, req.Params.Arguments)
		if !result.IsError {
			if text := notice.take(); text != "" {
				result.Content = append(result.Content, &mcp.TextContent{Text: text})
			}
		}
		return result, nil
	}
}

// invoke runs one ToolFunc with panic recovery, error mapping, and unescaped minified JSON encoding.
func invoke(ctx context.Context, logger *slog.Logger, tool string, run ToolFunc, arguments json.RawMessage) (result *mcp.CallToolResult) {
	defer func() {
		if r := recover(); r != nil {
			logger.ErrorContext(ctx, "mcp tool panicked", "tool", tool, "panic", r, "stack", string(debug.Stack()))
			result = failure(ferr.New(ferr.CodeInternal, internalMessage))
		}
	}()
	envelope, err := run(ctx, arguments)
	if err != nil {
		return failure(toolError(ctx, logger, tool, err))
	}
	body, err := marshalText(envelope)
	if err != nil {
		logger.ErrorContext(ctx, "mcp tool failed to marshal result", "tool", tool, "err", err)
		return failure(ferr.New(ferr.CodeInternal, internalMessage))
	}
	res := &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: string(body)}},
	}
	if len(body) > 0 && body[0] == '{' {
		res.StructuredContent = envelope
	}
	return res
}

// marshalText encodes v as minified JSON without HTML escaping (<, >, & remain literal for models).
func marshalText(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// toolError maps err to a typed *ferr.Error. Client cancellations log at debug level and return
// INTERNAL_ERROR; untyped errors log at error level and are sanitized to INTERNAL_ERROR.
func toolError(ctx context.Context, logger *slog.Logger, tool string, err error) *ferr.Error {
	if errors.Is(ctx.Err(), context.Canceled) {
		logger.DebugContext(ctx, "mcp tool call canceled", "tool", tool, "cause", context.Cause(ctx), "error", err)
		return ferr.New(ferr.CodeInternal, internalMessage)
	}
	if fe, ok := errors.AsType[*ferr.Error](err); ok {
		if fe.Code == ferr.CodeInternal {
			logger.ErrorContext(ctx, "mcp tool internal error", "tool", tool, "err", err)
			return ferr.New(ferr.CodeInternal, internalMessage)
		}
		return fe
	}
	logger.ErrorContext(ctx, "mcp tool failed", "tool", tool, "err", err)
	return ferr.New(ferr.CodeInternal, internalMessage)
}

// failure formats fe as an isError CallToolResult.
func failure(fe *ferr.Error) *mcp.CallToolResult {
	body, _ := marshalText(failureEnvelope{Success: false, Code: fe.Code, Error: fe.Message})
	return &mcp.CallToolResult{
		IsError: true,
		Content: []mcp.Content{&mcp.TextContent{Text: string(body)}},
	}
}

// decodeArgs strictly decodes raw JSON tool arguments into dst. Empty or null arguments leave dst
// unchanged. Unknown fields, wrong types, non-object JSON, and trailing data fail with INVALID_REQUEST.
func decodeArgs(arguments json.RawMessage, dst any) error {
	trimmed := bytes.TrimSpace(arguments)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return invalidRequest(argumentsMessage(err))
	}
	var extra json.RawMessage
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return invalidRequest("arguments must contain a single JSON object")
	}
	return nil
}

// argumentsMessage formats a sanitized field-only message for JSON argument decode failures.
func argumentsMessage(err error) string {
	if typeErr, ok := errors.AsType[*json.UnmarshalTypeError](err); ok {
		if typeErr.Field == "" {
			return "arguments have the wrong JSON type"
		}
		if !echoableName(typeErr.Field) {
			return "a field has the wrong JSON type"
		}
		return "field " + typeErr.Field + " has the wrong JSON type"
	}
	if name, ok := unknownFieldName(err); ok {
		if !echoableName(name) {
			return "unknown field"
		}
		return "unknown field " + name
	}
	return "arguments are not valid JSON"
}

// unknownFieldName extracts the field name from encoding/json's unknown-field error.
func unknownFieldName(err error) (string, bool) {
	rest, ok := strings.CutPrefix(err.Error(), "json: unknown field ")
	if !ok {
		return "", false
	}
	name, err := strconv.Unquote(rest)
	if err != nil {
		return "", false
	}
	return name, true
}

// echoableName reports whether name is safe to include in an INVALID_REQUEST error message.
func echoableName(name string) bool {
	return len(name) <= maxNameBytes && fieldNamePattern.MatchString(name)
}

// checkLocationTarget validates the shared {file, line, symbol, column} addressing fields.
func checkLocationTarget(file string, line int, symbol string, column *int) error {
	if strings.TrimSpace(file) == "" {
		return invalidRequest("file is required")
	}
	if err := checkRange("line", line, 1, maxLineNumber); err != nil {
		return err
	}
	if column != nil {
		if err := checkRange("column", *column, 1, maxColumnNumber); err != nil {
			return err
		}
	}
	if strings.TrimSpace(symbol) == "" && column == nil {
		return invalidRequest("symbol or column is required")
	}
	return nil
}

func checkRange(name string, value, lo, hi int) error {
	if value < lo || value > hi {
		return invalidRequest(fmt.Sprintf("%s must be between %d and %d", name, lo, hi))
	}
	return nil
}

func checkOneOf(name, value string, allowed []string) error {
	if !slices.Contains(allowed, value) {
		return invalidRequest(fmt.Sprintf("%s must be one of %s", name, strings.Join(allowed, ", ")))
	}
	return nil
}

func invalidRequest(msg string) error {
	return ferr.New(ferr.CodeInvalidRequest, msg)
}

func toolDeadline(timeoutMs int) time.Duration {
	return time.Duration(timeoutMs)*time.Millisecond + toolDeadlineGrace
}

func derefInt(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}
