package cli

import (
	"fmt"
	"io"
	"strings"

	"github.com/webtile-oss/focus/internal/brand"
	"github.com/webtile-oss/focus/internal/ferr"
)

// jsonFailure is the stdout object that a command given --json writes when it fails after its flags were parsed.
type jsonFailure struct {
	Success bool   `json:"success"`
	Code    string `json:"code"`
	Error   string `json:"error"`
}

// reportCommandFailure writes err to stderr as before and returns exit. When asJSON is set it also writes one
// jsonFailure object to stdout, with the error's code and its message without the code prefix. An error without a
// code is INVALID_REQUEST when exit is exitUsage and INTERNAL_ERROR otherwise.
func reportCommandFailure(stdout, stderr io.Writer, asJSON bool, exit int, err error) int {
	_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
	code, ok := ferr.CodeOf(err)
	switch {
	case ok:
	case exit == exitUsage:
		code = ferr.CodeInvalidRequest
	default:
		code = ferr.CodeInternal
	}
	writeJSONFailure(stdout, asJSON, code, strings.TrimPrefix(err.Error(), string(code)+": "))
	return exit
}

// reportFailure writes msg to stderr as "webtile-focus: msg" and returns exit. When asJSON is set it also writes
// one jsonFailure object to stdout with code and msg.
func reportFailure(stdout, stderr io.Writer, asJSON bool, exit int, code ferr.Code, msg string) int {
	_, _ = fmt.Fprintf(stderr, "%s: %s\n", brand.BinaryName, msg)
	writeJSONFailure(stdout, asJSON, code, msg)
	return exit
}

// reportUsageFailure is reportFailure for an invalid flag or argument: exitUsage and the INVALID_REQUEST code.
func reportUsageFailure(stdout, stderr io.Writer, asJSON bool, msg string) int {
	return reportFailure(stdout, stderr, asJSON, exitUsage, ferr.CodeInvalidRequest, msg)
}

func writeJSONFailure(stdout io.Writer, asJSON bool, code ferr.Code, msg string) {
	if !asJSON {
		return
	}
	_ = writeJSON(stdout, jsonFailure{Success: false, Code: string(code), Error: msg})
}
