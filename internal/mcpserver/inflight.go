package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// stdinDrainTimeout bounds how long RunStdio waits after stdin EOF for in-flight requests to
// receive responses. It is a package variable so tests can shorten it.
var stdinDrainTimeout = 30 * time.Second

// methodCancelled is the MCP JSON-RPC notification method used by a peer to cancel a request.
const methodCancelled = "notifications/cancelled"

// errLineTooLarge ends the session when one input line exceeds mcp.DefaultMaxLineLength, the same limit the SDK
// applied to a frame before the line check existed.
var errLineTooLarge = errors.New("inbound JSON-RPC frame exceeded the configured maximum line length")

// wireMessage extracts the fields of a JSON-RPC message needed to track in-flight request IDs.
type wireMessage struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

// pendingRequests tracks JSON-RPC request IDs read from stdin whose responses have not yet been
// written to stdout.
type pendingRequests struct {
	mu      sync.Mutex
	ids     map[string]bool
	settled chan struct{}
}

func newPendingRequests() *pendingRequests {
	return &pendingRequests{ids: make(map[string]bool), settled: make(chan struct{}, 1)}
}

func (p *pendingRequests) observeRead(line []byte) {
	for _, msg := range messagesIn(line) {
		key, hasID := idKey(msg.ID)
		switch {
		case msg.Method == methodCancelled:
			var params struct {
				RequestID json.RawMessage `json:"requestId"`
			}
			if json.Unmarshal(msg.Params, &params) == nil {
				if canceled, ok := idKey(params.RequestID); ok {
					p.remove(canceled)
				}
			}
		case msg.Method != "" && hasID:
			p.mu.Lock()
			p.ids[key] = true
			p.mu.Unlock()
		}
	}
}

func (p *pendingRequests) observeWrite(frame []byte) {
	for _, msg := range messagesIn(frame) {
		if key, hasID := idKey(msg.ID); msg.Method == "" && hasID {
			p.remove(key)
		}
	}
}

func (p *pendingRequests) remove(key string) {
	p.mu.Lock()
	delete(p.ids, key)
	p.mu.Unlock()
	select {
	case p.settled <- struct{}{}:
	default:
	}
}

func (p *pendingRequests) wait(ctx context.Context, limit time.Duration) {
	timer := time.NewTimer(limit)
	defer timer.Stop()
	for {
		p.mu.Lock()
		empty := len(p.ids) == 0
		p.mu.Unlock()
		if empty {
			return
		}
		select {
		case <-p.settled:
		case <-timer.C:
			return
		case <-ctx.Done():
			return
		}
	}
}

func messagesIn(line []byte) []wireMessage {
	var single wireMessage
	if err := json.Unmarshal(line, &single); err == nil {
		return []wireMessage{single}
	}
	var batch []wireMessage
	if err := json.Unmarshal(line, &batch); err == nil {
		return batch
	}
	return nil
}

const (
	partialMaxCap  = 64 << 10
	partialSmallSz = 4 << 10
)

func idKey(raw json.RawMessage) (string, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", false
	}
	var v any
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil || v == nil {
		return "", false
	}
	canonical, err := json.Marshal(v)
	if err != nil {
		return "", false
	}
	return string(canonical), true
}

// drainLines feeds every complete '\n'-delimited line in buf to observe and compacts the remaining
// tail back to index 0, releasing oversized backing arrays once drained.
func drainLines(buf []byte, observe func([]byte)) []byte {
	start := 0
	for {
		rel := bytes.IndexByte(buf[start:], '\n')
		if rel < 0 {
			break
		}
		observe(buf[start : start+rel])
		start += rel + 1
	}
	rem := buf[start:]
	if len(rem) == 0 {
		if cap(buf) > partialMaxCap {
			return nil
		}
		return buf[:0]
	}
	if start == 0 {
		return buf
	}
	if cap(buf) > partialMaxCap && len(rem) < partialSmallSz {
		fresh := make([]byte, len(rem))
		copy(fresh, rem)
		return fresh
	}
	n := copy(buf, rem)
	return buf[:n]
}

// requestReader wraps stdin for the SDK. It hands the SDK only complete lines that are JSON the SDK can decode,
// because the SDK ends the session on its first decode error. Every other line is answered with a JSON-RPC
// error through reject, and the session continues.
type requestReader struct {
	ctx     context.Context //nolint:containedctx // io.Reader.Read has no context parameter; ctx bounds EOF drain wait.
	in      io.Reader
	pending *pendingRequests
	// reject writes one error frame to stdout. It is responseWriter.writeRejection in RunStdio.
	reject func(frame []byte) error
	// protocolVersion returns the version of the initialize result written so far, or "". It is
	// responseWriter.protocolVersion in RunStdio.
	protocolVersion func() string
	partial         []byte // bytes of the line that has not ended yet
	ready           []byte // checked lines, each ending in '\n', not yet returned by Read
	readErr         error  // error from in, or from writing a rejection; returned once ready is empty
}

func (r *requestReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for len(r.ready) == 0 {
		if r.readErr != nil {
			err := r.readErr
			r.readErr = nil
			r.pending.wait(r.ctx, stdinDrainTimeout)
			return 0, err
		}
		r.fill(p)
	}
	n := copy(p, r.ready)
	r.ready = r.ready[n:]
	return n, nil
}

// fill reads once from in and checks each line that completes. Bytes already checked stay in ready, so a
// read that fails after complete lines still delivers those lines first.
func (r *requestReader) fill(p []byte) {
	n, err := r.in.Read(p)
	if n > 0 {
		r.partial = append(r.partial, p[:n]...)
		// Only a read that brings a newline can complete a line. Searching the whole unfinished line on every read
		// would make a long line cost time quadratic in its length (seconds for a few MiB in small reads).
		if bytes.IndexByte(p[:n], '\n') >= 0 {
			r.partial = drainLines(r.partial, r.accept)
		}
		if len(r.partial) > mcp.DefaultMaxLineLength {
			r.partial = nil
			r.setErr(errLineTooLarge)
		}
	}
	if err != nil {
		if len(r.partial) > 0 {
			r.accept(r.partial)
			r.partial = nil
		}
		r.setErr(err)
	}
}

// accept checks one complete line. A blank line is skipped. A line that is not JSON, or that the SDK would
// reject as fatal (sessionFatal), is answered with an error frame and is not passed on. Any other line is
// tracked as pending and queued for the SDK with its newline.
func (r *requestReader) accept(raw []byte) {
	if r.readErr != nil {
		return
	}
	line := bytes.TrimSpace(raw)
	switch {
	case len(line) == 0:
		return
	case len(line) > mcp.DefaultMaxLineLength:
		r.setErr(errLineTooLarge)
		return
	case !json.Valid(line):
		r.rejectLine(parseErrorFrame)
		return
	case line[0] == '[' && !batchesAllowed(r.protocolVersion()):
		r.rejectLine(batchRefusedFrame)
		return
	case sessionFatal(line):
		r.rejectLine(invalidRequestFrame(rejectionID(line)))
		return
	}
	r.pending.observeRead(line)
	r.ready = append(r.ready, line...)
	r.ready = append(r.ready, '\n')
}

func (r *requestReader) rejectLine(frame []byte) {
	if err := r.reject(frame); err != nil {
		r.setErr(err)
	}
}

// setErr records err as the read error unless an earlier one is already recorded.
func (r *requestReader) setErr(err error) {
	if r.readErr == nil {
		r.readErr = err
	}
}

// responseWriter wraps stdout and marks request IDs settled only after their response is written.
// mu serializes whole frames: the SDK's writes and the rejections from requestReader never interleave.
// It also records the protocol version of the initialize result that the server writes.
type responseWriter struct {
	out     io.Writer
	pending *pendingRequests
	mu      sync.Mutex
	partial []byte
	// negotiated holds the protocolVersion of the last initialize result written; empty before the first.
	negotiated atomic.Value
}

// protocolVersion returns the protocol version of the initialize result that the server has written, or ""
// when it has written none.
func (w *responseWriter) protocolVersion() string {
	v, _ := w.negotiated.Load().(string)
	return v
}

// Write writes one frame from the SDK. The SDK writes a complete newline-terminated frame per call, so holding
// mu across the call keeps frames whole. The version of an initialize result is recorded before the write, so
// that a client that has read the result and then sends a batch finds the version known.
func (w *responseWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for frame := range bytes.SplitSeq(p, []byte{'\n'}) {
		if v := initializeResultVersion(frame); v != "" {
			w.negotiated.Store(v)
		}
	}
	n, err := w.out.Write(p)
	if n > 0 {
		w.partial = append(w.partial, p[:n]...)
		w.partial = drainLines(w.partial, w.pending.observeWrite)
	}
	return n, err
}

// writeRejection writes an error frame that answers a line the SDK never received. Its ID is not observed as
// settled, because the SDK never tracked it, so a rejection cannot clear a pending request with the same ID.
func (w *responseWriter) writeRejection(frame []byte) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	_, err := w.out.Write(frame)
	return err
}
