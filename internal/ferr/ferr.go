// Package ferr defines typed machine-readable error codes shared across the webtile-focus
// LSP, engine, daemon, HTTP, MCP, and CLI layers.
package ferr

import "errors"

// Code is a stable upper-snake-case wire error identifier.
type Code string

const (
	// CodeInvalidRequest indicates malformed or out-of-range user/tool arguments.
	CodeInvalidRequest Code = "INVALID_REQUEST"
	// CodeNotFound indicates a requested file, workspace, or symbol could not be located.
	CodeNotFound Code = "NOT_FOUND"
	// CodeSymbolNotFound indicates the requested symbol name did not appear on the specified line.
	CodeSymbolNotFound Code = "SYMBOL_NOT_FOUND"
	// CodeServerUnavailable indicates no matching language server binary was found or started.
	CodeServerUnavailable Code = "SERVER_UNAVAILABLE"
	// CodeWorkspaceUntrusted indicates a project-local server binary requires explicit workspace trust.
	CodeWorkspaceUntrusted Code = "WORKSPACE_UNTRUSTED"
	// CodeTimeout indicates an LSP request or settle wait exceeded its deadline.
	CodeTimeout Code = "TIMEOUT"
	// CodeDaemonUnavailable indicates the shared local daemon could not be reached or started.
	CodeDaemonUnavailable Code = "DAEMON_UNAVAILABLE"
	// CodeUnauthorized indicates a missing or invalid bearer token on a remote daemon.
	CodeUnauthorized Code = "UNAUTHORIZED"
	// CodeLSPProtocol indicates a malformed or error JSON-RPC response from a language server.
	CodeLSPProtocol Code = "LSP_PROTOCOL"
	// CodeInternal indicates an unexpected internal failure.
	CodeInternal Code = "INTERNAL_ERROR"
)

// Error is a typed webtile-focus error carrying a Code, human-readable Message, and optional cause.
type Error struct {
	Code    Code
	Message string
	Err     error
}

// New returns an Error with code and message and no wrapped cause.
func New(code Code, msg string) *Error {
	return &Error{Code: code, Message: msg}
}

// Wrap returns an Error with code and message wrapping err.
func Wrap(code Code, msg string, err error) *Error {
	return &Error{Code: code, Message: msg, Err: err}
}

// Error formats the error as "CODE: Message" (plus ": cause" when wrapped).
func (e *Error) Error() string {
	if e.Err != nil {
		return string(e.Code) + ": " + e.Message + ": " + e.Err.Error()
	}
	return string(e.Code) + ": " + e.Message
}

// Unwrap returns the underlying error cause, if any.
func (e *Error) Unwrap() error {
	return e.Err
}

// CodeOf extracts the Code of the first *Error in err's chain.
func CodeOf(err error) (Code, bool) {
	if fe, ok := errors.AsType[*Error](err); ok {
		return fe.Code, true
	}
	return "", false
}
