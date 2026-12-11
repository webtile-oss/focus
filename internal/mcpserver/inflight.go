package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"sync"
	"time"
)

// stdinDrainTimeout bounds how long RunStdio waits after stdin EOF for in-flight requests to
// receive responses. It is a package variable so tests can shorten it.
var stdinDrainTimeout = 30 * time.Second

// methodCancelled is the MCP JSON-RPC notification method used by a peer to cancel a request.
const methodCancelled = "notifications/cancelled"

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

// requestReader wraps stdin to track incoming requests and drain in-flight calls on EOF.
type requestReader struct {
	ctx        context.Context //nolint:containedctx // io.Reader.Read has no context parameter; ctx bounds EOF drain wait.
	in         io.Reader
	pending    *pendingRequests
	partial    []byte
	pendingErr error
}

func (r *requestReader) Read(p []byte) (int, error) {
	if r.pendingErr != nil {
		err := r.pendingErr
		r.pendingErr = nil
		r.pending.wait(r.ctx, stdinDrainTimeout)
		return 0, err
	}
	n, err := r.in.Read(p)
	if n > 0 {
		r.partial = append(r.partial, p[:n]...)
		r.partial = drainLines(r.partial, r.pending.observeRead)
	}
	if err != nil {
		if len(r.partial) > 0 {
			r.pending.observeRead(r.partial)
			r.partial = nil
		}
		if n > 0 {
			r.pendingErr = err
			return n, nil
		}
		r.pending.wait(r.ctx, stdinDrainTimeout)
	}
	return n, err
}

// responseWriter wraps stdout and marks request IDs settled only after their response is written.
type responseWriter struct {
	out     io.Writer
	pending *pendingRequests
	mu      sync.Mutex
	partial []byte
}

func (w *responseWriter) Write(p []byte) (int, error) {
	n, err := w.out.Write(p)
	if n > 0 {
		w.mu.Lock()
		w.partial = append(w.partial, p[:n]...)
		w.partial = drainLines(w.partial, w.pending.observeWrite)
		w.mu.Unlock()
	}
	return n, err
}
