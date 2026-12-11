package lsp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"reflect"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/webtile-oss/focus/internal/ferr"
)

const (
	maxRPCMessageBytes          = 64 << 20 // 64 MiB upper bound on one JSON-RPC message body.
	maxHeaderLineBytes          = 8 << 10  // 8 KiB upper bound on one header line.
	maxHeaderLines              = 32       // Maximum number of header lines per frame.
	rpcBufferBytes              = 64 * 1024
	writeQueueCap               = 64
	maxConcurrentServerRequests = 16
	rpcMethodNotFound           = -32601
)

var (
	contentLengthHeader = []byte("content-length")
	headerColon         = []byte{':'}
	nullLiteral         = []byte("null")
)

// ErrConnClosed is returned when an operation is attempted on a closed JSON-RPC connection.
var ErrConnClosed = errors.New("lsp json-rpc connection closed")

// RPCError represents a JSON-RPC 2.0 error object returned by a language server.
type RPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

// Error formats the JSON-RPC error code and message.
func (e *RPCError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("jsonrpc error %d: %s", e.Code, e.Message)
}

// NotificationHandler processes incoming server-to-client JSON-RPC notifications.
type NotificationHandler func(method string, params json.RawMessage)

// RequestHandler processes incoming server-to-client JSON-RPC requests.
// If it returns a non-nil *RPCError, an error response is sent; otherwise result
// (or JSON null when result is nil) is returned.
type RequestHandler func(method string, params json.RawMessage) (result any, rpcErr *RPCError)

// ConnOption customizes a Conn constructed by NewConn.
type ConnOption func(*Conn)

// WithNotificationHandler sets the callback invoked synchronously in arrival order
// for server-to-client JSON-RPC notifications.
func WithNotificationHandler(h NotificationHandler) ConnOption {
	return func(c *Conn) {
		c.onNotify = h
	}
}

// WithRequestHandler sets a custom handler for server-to-client JSON-RPC requests.
// When unset, Conn uses built-in LSP auto-replies.
func WithRequestHandler(h RequestHandler) ConnOption {
	return func(c *Conn) {
		c.onRequest = h
	}
}

// WithCloser sets an explicit close hook invoked by Conn.Close instead of closing r/w directly.
func WithCloser(fn func() error) ConnOption {
	return func(c *Conn) {
		c.closer = fn
	}
}

type rpcRequestOut struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int64  `json:"id"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcNotificationOut struct {
	JSONRPC string `json:"jsonrpc"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcResponseOut struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

type rpcInbound struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

type rpcResponse struct {
	result json.RawMessage
	err    *RPCError
}

type writeReq struct {
	body  []byte
	errCh chan error
}

// Conn multiplexes Content-Length framed JSON-RPC 2.0 requests, responses, and
// notifications over an io.Reader / io.Writer stream pair.
type Conn struct {
	r         io.Reader
	w         io.Writer
	closer    func() error
	onNotify  NotificationHandler
	onRequest RequestHandler

	nextID atomic.Int64

	writeCh   chan writeReq
	writeStop chan struct{}
	writeDone chan struct{}
	stopOnce  sync.Once

	mu      sync.Mutex
	closed  bool
	readErr error
	pending map[int64]chan rpcResponse

	closeOnce sync.Once
	done      chan struct{}
	replyWG   sync.WaitGroup
	reqSem    chan struct{}
}

// NewConn creates a Conn reading from r and writing to w and starts its background reader
// and writer loops.
func NewConn(r io.Reader, w io.Writer, opts ...ConnOption) *Conn {
	c := &Conn{
		r:         r,
		w:         w,
		writeCh:   make(chan writeReq, writeQueueCap),
		writeStop: make(chan struct{}),
		writeDone: make(chan struct{}),
		pending:   make(map[int64]chan rpcResponse),
		done:      make(chan struct{}),
		reqSem:    make(chan struct{}, maxConcurrentServerRequests),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	go c.writeLoop()
	go c.readLoop()
	return c
}

// Call sends a JSON-RPC 2.0 request and waits for its response or ctx cancellation.
// When params is nil, the "params" key is omitted from the wire object (required by
// strict servers such as rust-analyzer on shutdown).
func (c *Conn) Call(ctx context.Context, method string, params any, result any) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("lsp call %s: %w", method, err)
	}
	id := c.nextID.Add(1)
	ch := make(chan rpcResponse, 1)

	c.mu.Lock()
	if c.closed {
		err := c.readErrLocked()
		c.mu.Unlock()
		return err
	}
	c.pending[id] = ch
	c.mu.Unlock()

	req := rpcRequestOut{
		JSONRPC: "2.0",
		ID:      id,
		Method:  method,
		Params:  params,
	}
	if err := c.writeJSON(ctx, req); err != nil {
		c.removePending(id)
		return fmt.Errorf("lsp write %s: %w", method, err)
	}

	select {
	case resp, ok := <-ch:
		if !ok {
			return c.Err()
		}
		if resp.err != nil {
			return ferr.Wrap(ferr.CodeLSPProtocol, fmt.Sprintf("lsp %s failed", method), resp.err)
		}
		if result != nil {
			trimmed := bytes.TrimSpace(resp.result)
			if len(trimmed) > 0 && !bytes.Equal(trimmed, nullLiteral) {
				if err := json.Unmarshal(trimmed, result); err != nil {
					return ferr.Wrap(ferr.CodeLSPProtocol, fmt.Sprintf("decode lsp %s response", method), err)
				}
			}
		}
		return nil
	case <-ctx.Done():
		c.removePending(id)
		return fmt.Errorf("lsp call %s: %w", method, ctx.Err())
	case <-c.done:
		return c.Err()
	}
}

// Notify sends a JSON-RPC 2.0 notification (no response expected).
// When params is nil, the "params" key is omitted from the wire object.
func (c *Conn) Notify(method string, params any) error {
	c.mu.Lock()
	if c.closed {
		err := c.readErrLocked()
		c.mu.Unlock()
		return err
	}
	c.mu.Unlock()

	msg := rpcNotificationOut{
		JSONRPC: "2.0",
		Method:  method,
		Params:  params,
	}
	if err := c.writeJSONNoCtx(msg); err != nil {
		return fmt.Errorf("lsp notify %s: %w", method, err)
	}
	return nil
}

// NotifyContext sends a JSON-RPC 2.0 notification (no response expected), honoring
// ctx cancellation if the outbound stream blocks.
// When params is nil, the "params" key is omitted from the wire object.
func (c *Conn) NotifyContext(ctx context.Context, method string, params any) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("lsp notify %s: %w", method, err)
	}
	c.mu.Lock()
	if c.closed {
		err := c.readErrLocked()
		c.mu.Unlock()
		return err
	}
	c.mu.Unlock()

	msg := rpcNotificationOut{
		JSONRPC: "2.0",
		Method:  method,
		Params:  params,
	}
	if err := c.writeJSON(ctx, msg); err != nil {
		return fmt.Errorf("lsp notify %s: %w", method, err)
	}
	return nil
}

// Done returns a channel that is closed once the reader loop terminates.
func (c *Conn) Done() <-chan struct{} {
	return c.done
}

// Err returns the error that terminated the connection, or ErrConnClosed if closed cleanly.
func (c *Conn) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.readErrLocked()
}

func (c *Conn) readErrLocked() error {
	if c.readErr != nil {
		return c.readErr
	}
	return ErrConnClosed
}

// Close closes the underlying stream(s), cancels pending requests, and stops the reader
// and writer loops.
func (c *Conn) Close() error {
	var closeErr error
	c.closeOnce.Do(func() {
		c.failAll(ErrConnClosed)
		if c.closer != nil {
			closeErr = c.closer()
		} else {
			closeErr = closeStreams(c.r, c.w)
		}
		<-c.writeDone
	})
	return closeErr
}

func closeStreams(r io.Reader, w io.Writer) error {
	var firstErr error
	rc, rOK := r.(io.Closer)
	wc, wOK := w.(io.Closer)
	if wOK {
		if err := wc.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if rOK {
		same := false
		if wOK {
			rt := reflect.TypeOf(rc)
			wt := reflect.TypeOf(wc)
			if rt != nil && rt == wt && rt.Comparable() {
				same = any(rc) == any(wc)
			}
		}
		if !same {
			if err := rc.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

func (c *Conn) removePending(id int64) {
	c.mu.Lock()
	delete(c.pending, id)
	c.mu.Unlock()
}

func (c *Conn) writeJSON(ctx context.Context, v any) error {
	body, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return c.writeBody(ctx.Done(), ctx.Err, body)
}

func (c *Conn) writeJSONNoCtx(v any) error {
	body, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return c.writeBody(nil, nil, body)
}

func (c *Conn) writeBody(ctxDone <-chan struct{}, ctxErr func() error, body []byte) error {
	select {
	case <-c.writeStop:
		return c.Err()
	default:
	}
	req := writeReq{
		body:  body,
		errCh: make(chan error, 1),
	}
	select {
	case c.writeCh <- req:
	case <-ctxDone:
		return ctxErr()
	case <-c.writeStop:
		return c.Err()
	case <-c.done:
		return c.Err()
	}

	select {
	case err := <-req.errCh:
		return err
	case <-ctxDone:
		return ctxErr()
	case <-c.writeStop:
		return c.Err()
	case <-c.done:
		return c.Err()
	}
}

func (c *Conn) writeLoop() {
	defer close(c.writeDone)
	defer func() {
		if r := recover(); r != nil {
			c.failAll(fmt.Errorf("lsp rpc panic: %v", r))
		}
	}()

	bw := bufio.NewWriterSize(c.w, rpcBufferBytes)
	for {
		select {
		case <-c.writeStop:
			return
		default:
		}
		select {
		case <-c.writeStop:
			return
		case req := <-c.writeCh:
			err := WriteFrame(bw, req.body)
			if err == nil {
				err = bw.Flush()
			}
			req.errCh <- err
			if err != nil {
				c.failAll(err)
				return
			}
		}
	}
}

func (c *Conn) readLoop() {
	defer func() {
		c.replyWG.Wait()
		close(c.done)
	}()
	defer func() {
		if r := recover(); r != nil {
			c.failAll(fmt.Errorf("lsp rpc panic: %v", r))
		}
	}()

	br := bufio.NewReaderSize(c.r, rpcBufferBytes)
	for {
		body, err := ReadFrame(br)
		if err != nil {
			c.failAll(err)
			return
		}
		var msg rpcInbound
		if err := json.Unmarshal(body, &msg); err != nil {
			// Ignore malformed non-JSON noise if any; framing remains intact.
			continue
		}
		c.dispatch(msg)
	}
}

func (c *Conn) failAll(err error) {
	c.mu.Lock()
	c.closed = true
	if c.readErr == nil {
		if errors.Is(err, io.EOF) {
			c.readErr = io.EOF
		} else {
			c.readErr = err
		}
	}
	for id, ch := range c.pending {
		delete(c.pending, id)
		close(ch)
	}
	c.mu.Unlock()
	c.stopOnce.Do(func() {
		close(c.writeStop)
	})
}

func (c *Conn) dispatch(msg rpcInbound) {
	idBytes := bytes.TrimSpace(msg.ID)
	hasID := len(idBytes) > 0 && !bytes.Equal(idBytes, nullLiteral)

	if msg.Method != "" && !hasID {
		// Server-to-client notification: handle synchronously to preserve arrival order.
		if c.onNotify != nil {
			c.onNotify(msg.Method, msg.Params)
		}
		return
	}

	if msg.Method != "" && hasID {
		// Server-to-client request: reply asynchronously with bounded concurrency so
		// bidirectional pipes never deadlock and unbounded bursts cannot exhaust goroutines.
		idCopy := bytes.Clone(idBytes)
		method := msg.Method
		paramsCopy := bytes.Clone(msg.Params)
		select {
		case c.reqSem <- struct{}{}:
		case <-c.writeStop:
			return
		}
		c.replyWG.Go(func() {
			defer func() { <-c.reqSem }()
			c.handleServerRequest(idCopy, method, paramsCopy)
		})
		return
	}

	if hasID {
		// Response to one of our client-to-server requests.
		id, ok := parseInt64Bytes(idBytes)
		if !ok {
			return
		}
		c.mu.Lock()
		ch, ok := c.pending[id]
		if ok {
			delete(c.pending, id)
		}
		c.mu.Unlock()
		if ok {
			ch <- rpcResponse{
				result: msg.Result,
				err:    msg.Error,
			}
			close(ch)
		}
	}
}

func (c *Conn) handleServerRequest(id json.RawMessage, method string, params json.RawMessage) {
	defer func() {
		if r := recover(); r != nil {
			c.failAll(fmt.Errorf("lsp rpc panic: %v", r))
		}
	}()

	var (
		res    any
		rpcErr *RPCError
	)
	if c.onRequest != nil {
		res, rpcErr = c.onRequest(method, params)
	} else {
		res, rpcErr = defaultServerRequestReply(method, params)
	}

	out := rpcResponseOut{
		JSONRPC: "2.0",
		ID:      id,
	}
	switch {
	case rpcErr != nil:
		out.Error = rpcErr
	case res == nil:
		out.Result = json.RawMessage("null")
	default:
		raw, err := json.Marshal(res)
		if err != nil {
			out.Error = &RPCError{Code: -32603, Message: err.Error()}
		} else {
			out.Result = raw
		}
	}
	if err := c.writeJSONNoCtx(out); err != nil {
		c.failAll(err)
	}
}

func defaultServerRequestReply(method string, params json.RawMessage) (any, *RPCError) {
	switch method {
	case "window/workDoneProgress/create",
		"client/registerCapability",
		"client/unregisterCapability",
		"window/showMessageRequest":
		return nil, nil
	case "workspace/configuration":
		count := 1
		var req struct {
			Items []json.RawMessage `json:"items"`
		}
		if len(params) > 0 && json.Unmarshal(params, &req) == nil && len(req.Items) > 0 {
			count = len(req.Items)
		}
		items := make([]map[string]any, count)
		for i := range items {
			items[i] = map[string]any{}
		}
		return items, nil
	default:
		return nil, &RPCError{
			Code:    rpcMethodNotFound,
			Message: "method not found: " + method,
		}
	}
}

// WriteFrame writes a single Content-Length framed JSON-RPC message to w.
func WriteFrame(w io.Writer, body []byte) error {
	var hdrBuf [64]byte
	hdr := append(hdrBuf[:0], "Content-Length: "...)
	hdr = strconv.AppendInt(hdr, int64(len(body)), 10)
	hdr = append(hdr, '\r', '\n', '\r', '\n')
	if _, err := w.Write(hdr); err != nil {
		return err
	}
	if len(body) > 0 {
		if _, err := w.Write(body); err != nil {
			return err
		}
	}
	return nil
}

// ReadFrame reads one Content-Length framed JSON-RPC message body from br.
func ReadFrame(br *bufio.Reader) ([]byte, error) {
	contentLength := -1
	headerLines := 0
	blankLines := 0
	for {
		line, err := br.ReadSlice('\n')
		if err != nil {
			if errors.Is(err, bufio.ErrBufferFull) {
				return nil, fmt.Errorf("lsp header line exceeds limit (%d bytes)", maxHeaderLineBytes)
			}
			return nil, err
		}
		if len(line) > maxHeaderLineBytes {
			return nil, fmt.Errorf("lsp header line exceeds %d bytes", maxHeaderLineBytes)
		}
		trimmed := bytes.TrimRight(line, "\r\n")
		if len(trimmed) == 0 {
			if contentLength >= 0 {
				break
			}
			if headerLines > 0 {
				return nil, errors.New("missing Content-Length header")
			}
			blankLines++
			if blankLines > maxHeaderLines {
				return nil, fmt.Errorf("lsp frame exceeds maximum header lines (%d)", maxHeaderLines)
			}
			continue
		}
		headerLines++
		if headerLines > maxHeaderLines {
			return nil, fmt.Errorf("lsp frame exceeds maximum header lines (%d)", maxHeaderLines)
		}
		name, val, ok := bytes.Cut(trimmed, headerColon)
		if !ok {
			continue
		}
		if bytes.EqualFold(bytes.TrimSpace(name), contentLengthHeader) {
			n, parseErr := parseContentLength(val)
			if parseErr != nil {
				return nil, parseErr
			}
			contentLength = n
		}
	}
	body := make([]byte, contentLength)
	if _, err := io.ReadFull(br, body); err != nil {
		return nil, err
	}
	return body, nil
}

func parseContentLength(raw []byte) (int, error) {
	v := bytes.TrimSpace(raw)
	if len(v) == 0 {
		return 0, fmt.Errorf("invalid Content-Length header %q", raw)
	}
	n := 0
	for _, b := range v {
		if b < '0' || b > '9' {
			return 0, fmt.Errorf("invalid Content-Length header %q", raw)
		}
		d := int(b - '0')
		if n > (maxRPCMessageBytes-d)/10 {
			return 0, fmt.Errorf("invalid Content-Length header %q", raw)
		}
		n = n*10 + d
	}
	return n, nil
}

func parseInt64Bytes(b []byte) (int64, bool) {
	if len(b) == 0 {
		return 0, false
	}
	neg := false
	i := 0
	if b[0] == '-' {
		neg = true
		i = 1
		if len(b) == 1 {
			return 0, false
		}
	}
	const (
		maxPos = uint64(math.MaxInt64)
		maxNeg = uint64(math.MaxInt64) + 1
	)
	limit := maxPos
	if neg {
		limit = maxNeg
	}
	var u uint64
	for ; i < len(b); i++ {
		c := b[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		d := uint64(c - '0')
		if u > (limit-d)/10 {
			return 0, false
		}
		u = u*10 + d
	}
	if neg {
		if u == maxNeg {
			return math.MinInt64, true
		}
		return -int64(u), true
	}
	return int64(u), true
}
