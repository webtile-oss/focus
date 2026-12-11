package mcpserver

import (
	"context"
	"fmt"
	"io"
	"net/http"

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

// RunStdio serves server over newline-delimited JSON-RPC read from in and written to out. It returns
// when in reaches EOF or ctx is canceled. out receives only JSON-RPC frames; closing in and out is
// left to the caller.
//
// When in ends, RunStdio waits up to stdinDrainTimeout for in-flight requests to be answered and
// written so closing stdin does not abort active tool calls. Canceled requests are not waited for.
func RunStdio(ctx context.Context, server *mcp.Server, in io.Reader, out io.Writer) error {
	pending := newPendingRequests()
	transport := &mcp.IOTransport{
		Reader: io.NopCloser(&requestReader{ctx: ctx, in: in, pending: pending}),
		Writer: nopWriteCloser{Writer: &responseWriter{out: out, pending: pending}},
	}
	if err := server.Run(ctx, transport); err != nil {
		return fmt.Errorf("serve mcp over stdio: %w", err)
	}
	return nil
}

// nopWriteCloser wraps an io.Writer with a no-op Close so the caller retains ownership of the stream.
type nopWriteCloser struct {
	io.Writer
}

// Close is a no-op.
func (nopWriteCloser) Close() error {
	return nil
}
