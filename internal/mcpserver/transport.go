package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// StreamableHTTPHandler returns the stateless Streamable HTTP endpoint for server, mounted at POST /mcp.
// Each request is served independently without cross-request session state.
//
// Host header validation and Bearer authentication are enforced by the caller (such as the daemon HTTP
// middleware), so the SDK's localhost DNS-rebinding check is disabled here to avoid rejecting hosts
// explicitly permitted by the caller.
func StreamableHTTPHandler(server *mcp.Server) http.Handler {
	return mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{Stateless: true, DisableLocalhostProtection: true},
	)
}

// Error frames written for input lines that never reach the SDK. The SDK ends the session on its first
// decode error, so these lines are answered here and the session continues.
var parseErrorFrame = []byte(`{"jsonrpc":"2.0","id":null,"error":{"code":-32700,"message":"Parse error"}}` + "\n")

// batchRefusedFrame answers a JSON-RPC batch on a session whose protocol version does not allow batches,
// or before the server has written its initialize result.
var batchRefusedFrame = []byte(`{"jsonrpc":"2.0","id":null,"error":{"code":-32600,"message":"batch requests are not supported"}}` + "\n")

// batchesAllowed reports whether a JSON-RPC batch may be passed to the SDK on a session that negotiated
// version. go-sdk v1.9.0 ends the session on a batch for 2025-06-18 and later, and it learns the
// negotiated version on another goroutine when initialize completes, so whether a batch ends the session
// depends on timing. A batch is therefore passed on only when the server has written an initialize result
// for a version that allows batches; an empty version means that no such result has been written yet.
func batchesAllowed(version string) bool {
	return version == "2024-11-05" || version == "2025-03-26"
}

// initializeResultVersion returns result.protocolVersion of frame when frame is a response that carries
// one, as the result of initialize does, and "" otherwise.
func initializeResultVersion(frame []byte) string {
	if !bytes.Contains(frame, []byte(`"protocolVersion"`)) {
		return ""
	}
	var resp struct {
		Method string `json:"method"`
		Result *struct {
			ProtocolVersion string `json:"protocolVersion"`
		} `json:"result"`
	}
	if err := json.Unmarshal(frame, &resp); err != nil || resp.Method != "" || resp.Result == nil {
		return ""
	}
	return resp.Result.ProtocolVersion
}

// RunStdio serves server over newline-delimited JSON-RPC read from in and written to out. It returns
// when in reaches EOF or ctx is canceled. out receives only JSON-RPC frames; closing in and out is
// left to the caller.
//
// Each input line is checked before the SDK sees it. Blank lines are skipped. A line that is not valid
// JSON gets a -32700 Parse error with id null, and a line the SDK would reject as fatal for the session
// (see sessionFatal) gets a -32600 Invalid Request. A JSON-RPC batch gets a -32600 "batch requests are
// not supported" with id null unless the server has written an initialize result for a protocol version
// that allows batches (see batchesAllowed). The session continues after each of these errors.
//
// When in ends, RunStdio waits up to stdinDrainTimeout for in-flight requests to be answered and
// written so closing stdin does not abort active tool calls. Canceled requests are not waited for.
func RunStdio(ctx context.Context, server *mcp.Server, in io.Reader, out io.Writer) error {
	pending := newPendingRequests()
	frames := &responseWriter{out: out, pending: pending}
	transport := &mcp.IOTransport{
		Reader: io.NopCloser(&requestReader{
			ctx:             ctx,
			in:              in,
			pending:         pending,
			reject:          frames.writeRejection,
			protocolVersion: frames.protocolVersion,
		}),
		Writer: nopWriteCloser{Writer: frames},
	}
	if err := server.Run(ctx, transport); err != nil {
		return fmt.Errorf("serve mcp over stdio: %w", err)
	}
	return nil
}

// sessionFatal reports whether the SDK's stdio reader would end the session on line. line must already be
// valid JSON. The SDK fails on a message it cannot decode, on an empty batch, and on a batch that repeats
// a request ID. A batch is otherwise passed on unchanged.
func sessionFatal(line []byte) bool {
	var batch []json.RawMessage
	if json.Unmarshal(line, &batch) != nil {
		_, err := jsonrpc.DecodeMessage(line)
		return err != nil
	}
	if len(batch) == 0 {
		return true
	}
	calls := make(map[jsonrpc.ID]bool, len(batch))
	for _, raw := range batch {
		msg, err := jsonrpc.DecodeMessage(raw)
		if err != nil {
			return true
		}
		if req, ok := msg.(*jsonrpc.Request); ok && req.IsCall() {
			if calls[req.ID] {
				return true
			}
			calls[req.ID] = true
		}
	}
	return false
}

// rejectionID returns the ID to echo in an error frame for line: the message's own ID when that is a
// string or a number, and null otherwise, including for batches and for lines without an ID.
func rejectionID(line []byte) json.RawMessage {
	null := json.RawMessage("null")
	var head struct {
		ID json.RawMessage `json:"id"`
	}
	if json.Unmarshal(line, &head) != nil || len(head.ID) == 0 {
		return null
	}
	var value any
	dec := json.NewDecoder(bytes.NewReader(head.ID))
	dec.UseNumber()
	if dec.Decode(&value) != nil {
		return null
	}
	if id, err := jsonrpc.MakeID(value); err != nil || !id.IsValid() {
		return null
	}
	return head.ID
}

// invalidRequestFrame returns the -32600 Invalid Request error frame that answers a line with ID id.
func invalidRequestFrame(id json.RawMessage) []byte {
	return fmt.Appendf(nil, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32600,"message":"Invalid Request"}}`+"\n", id)
}

// nopWriteCloser wraps an io.Writer with a no-op Close so the caller retains ownership of the stream.
type nopWriteCloser struct {
	io.Writer
}

// Close is a no-op.
func (nopWriteCloser) Close() error {
	return nil
}
