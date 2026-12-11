package lsp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRPCMultiplexingAndNilParams(t *testing.T) {
	clientR, serverW := io.Pipe()
	serverR, clientW := io.Pipe()

	conn := NewConn(clientR, clientW)
	t.Cleanup(func() {
		_ = conn.Close()
		_ = serverW.Close()
		_ = serverR.Close()
	})

	// Fake server that buffers 2 concurrent requests and replies in reverse order,
	// and inspects a third "shutdown" request to verify "params" is omitted.
	doneServer := make(chan error, 1)
	go func() {
		br := bufio.NewReader(serverR)
		var first, second rpcInbound
		body1, err := ReadFrame(br)
		if err != nil {
			doneServer <- err
			return
		}
		if err := json.Unmarshal(body1, &first); err != nil {
			doneServer <- err
			return
		}
		body2, err := ReadFrame(br)
		if err != nil {
			doneServer <- err
			return
		}
		if err := json.Unmarshal(body2, &second); err != nil {
			doneServer <- err
			return
		}
		// Reply in reverse order (second before first).
		for _, req := range []rpcInbound{second, first} {
			resBytes, _ := json.Marshal(map[string]string{"echo": req.Method})
			respBytes, _ := json.Marshal(rpcResponseOut{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result:  resBytes,
			})
			if err := WriteFrame(serverW, respBytes); err != nil {
				doneServer <- err
				return
			}
		}

		// Read shutdown request and assert no "params" key is present.
		shutBody, err := ReadFrame(br)
		if err != nil {
			doneServer <- err
			return
		}
		if bytes.Contains(shutBody, []byte(`"params"`)) {
			doneServer <- errors.New("shutdown request must omit params key: " + string(shutBody))
			return
		}
		var shutReq rpcInbound
		if err := json.Unmarshal(shutBody, &shutReq); err != nil {
			doneServer <- err
			return
		}
		respBytes, _ := json.Marshal(rpcResponseOut{
			JSONRPC: "2.0",
			ID:      shutReq.ID,
			Result:  json.RawMessage("null"),
		})
		doneServer <- WriteFrame(serverW, respBytes)
	}()

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	var res1, res2 map[string]string
	var err1, err2 error
	wg.Add(2)
	go func() {
		defer wg.Done()
		err1 = conn.Call(ctx, "method/one", map[string]int{"n": 1}, &res1)
	}()
	go func() {
		defer wg.Done()
		err2 = conn.Call(ctx, "method/two", map[string]int{"n": 2}, &res2)
	}()
	wg.Wait()

	if err1 != nil || res1["echo"] != "method/one" {
		t.Fatalf("call 1 = (%v, %v), want echo=method/one", res1, err1)
	}
	if err2 != nil || res2["echo"] != "method/two" {
		t.Fatalf("call 2 = (%v, %v), want echo=method/two", res2, err2)
	}

	if err := conn.Call(ctx, "shutdown", nil, nil); err != nil {
		t.Fatalf("shutdown call failed: %v", err)
	}
	if err := <-doneServer; err != nil {
		t.Fatalf("server check failed: %v", err)
	}
}

func TestRPCServerRequestAutoReplies(t *testing.T) {
	clientR, serverW := io.Pipe()
	serverR, clientW := io.Pipe()

	conn := NewConn(clientR, clientW)
	t.Cleanup(func() {
		_ = conn.Close()
		_ = serverW.Close()
		_ = serverR.Close()
	})

	br := bufio.NewReader(serverR)
	sendAndRead := func(reqJSON string) rpcInbound {
		t.Helper()
		if err := WriteFrame(serverW, []byte(reqJSON)); err != nil {
			t.Fatalf("WriteFrame: %v", err)
		}
		body, err := ReadFrame(br)
		if err != nil {
			t.Fatalf("ReadFrame: %v", err)
		}
		var resp rpcInbound
		if err := json.Unmarshal(body, &resp); err != nil {
			t.Fatalf("unmarshal response: %v", err)
		}
		return resp
	}

	r1 := sendAndRead(`{"jsonrpc":"2.0","id":10,"method":"window/workDoneProgress/create","params":{"token":"tok-1"}}`)
	if string(r1.ID) != "10" || string(r1.Result) != "null" || r1.Error != nil {
		t.Fatalf("unexpected workDoneProgress/create reply: %+v", r1)
	}

	r2 := sendAndRead(`{"jsonrpc":"2.0","id":"reg-1","method":"client/registerCapability","params":{"registrations":[]}}`)
	if string(r2.ID) != `"reg-1"` || string(r2.Result) != "null" || r2.Error != nil {
		t.Fatalf("unexpected registerCapability reply: %+v", r2)
	}

	r3 := sendAndRead(`{"jsonrpc":"2.0","id":11,"method":"workspace/configuration","params":{"items":[{"section":"python"}]}}`)
	if string(r3.Result) != "[{}]" || r3.Error != nil {
		t.Fatalf("unexpected workspace/configuration (1 item) reply: result=%s err=%v", r3.Result, r3.Error)
	}

	r4 := sendAndRead(`{"jsonrpc":"2.0","id":12,"method":"workspace/configuration","params":{"items":[{"section":"a"},{"section":"b"}]}}`)
	if string(r4.Result) != "[{},{}]" || r4.Error != nil {
		t.Fatalf("unexpected workspace/configuration (2 items) reply: result=%s err=%v", r4.Result, r4.Error)
	}

	r5 := sendAndRead(`{"jsonrpc":"2.0","id":13,"method":"unknown/request"}`)
	if r5.Error == nil || r5.Error.Code != rpcMethodNotFound {
		t.Fatalf("expected method not found error, got %+v", r5)
	}
}

func TestRPCCancellationAndClose(t *testing.T) {
	clientR, serverW := io.Pipe()
	serverR, clientW := io.Pipe()

	// Read frames from serverR so Call never blocks on pipe writes and synchronize
	// deterministically on each received request before calling Conn.Close.
	reqSeen := make(chan string, 4)
	go func() {
		br := bufio.NewReader(serverR)
		for {
			body, err := ReadFrame(br)
			if err != nil {
				return
			}
			var req rpcInbound
			if json.Unmarshal(body, &req) == nil && req.Method != "" {
				reqSeen <- req.Method
			}
		}
	}()

	conn := NewConn(clientR, clientW)
	t.Cleanup(func() {
		_ = conn.Close()
		_ = serverW.Close()
		_ = serverR.Close()
	})

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	err := conn.Call(ctx, "slow/method", nil, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded, got %v", err)
	}
	select {
	case m := <-reqSeen:
		if m != "slow/method" {
			t.Fatalf("expected slow/method frame, got %q", m)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for slow/method frame on serverR")
	}

	// Start a blocking call and wait until the server has read its request frame before closing.
	callErrCh := make(chan error, 1)
	go func() {
		callErrCh <- conn.Call(t.Context(), "blocked/method", nil, nil)
	}()

	select {
	case m := <-reqSeen:
		if m != "blocked/method" {
			t.Fatalf("expected blocked/method frame, got %q", m)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for blocked/method frame on serverR")
	}

	if err := conn.Close(); err != nil {
		t.Fatalf("Close error: %v", err)
	}

	select {
	case err := <-callErrCh:
		if err == nil || !strings.Contains(err.Error(), "closed") {
			t.Fatalf("expected closed error on blocked Call, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("blocked Call did not unblock after Conn.Close")
	}

	select {
	case <-conn.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("Conn.Done did not close after Conn.Close")
	}
}

func TestReadFrameNegativeCases(t *testing.T) {
	t.Parallel()

	oversizedHeader := "X-Pad: " + strings.Repeat("a", maxHeaderLineBytes+32) + "\r\nContent-Length: 2\r\n\r\n{}"
	var tooManyHeaders strings.Builder
	for range maxHeaderLines + 2 {
		tooManyHeaders.WriteString("X-Extra: 1\r\n")
	}
	tooManyHeaders.WriteString("Content-Length: 2\r\n\r\n{}")

	cases := []struct {
		name  string
		input string
	}{
		{
			name:  "oversized header line",
			input: oversizedHeader,
		},
		{
			name:  "too many header lines",
			input: tooManyHeaders.String(),
		},
		{
			name:  "too many leading blank lines",
			input: strings.Repeat("\r\n", maxHeaderLines+2) + "Content-Length: 2\r\n\r\n{}",
		},
		{
			name:  "negative content-length",
			input: "Content-Length: -5\r\n\r\n",
		},
		{
			name:  "oversized content-length",
			input: "Content-Length: 67108865\r\n\r\n",
		},
		{
			name:  "overflow content-length",
			input: "Content-Length: 99999999999999999999999999\r\n\r\n",
		},
		{
			name:  "non-numeric content-length",
			input: "Content-Length: abc\r\n\r\n",
		},
		{
			name:  "empty content-length",
			input: "Content-Length:   \r\n\r\n",
		},
		{
			name:  "missing content-length",
			input: "Content-Type: application/vscode-jsonrpc; charset=utf-8\r\n\r\n{}",
		},
		{
			name:  "truncated body",
			input: "Content-Length: 10\r\n\r\n{\"a\"",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			br := bufio.NewReaderSize(strings.NewReader(tc.input), rpcBufferBytes)
			body, err := ReadFrame(br)
			if err == nil {
				t.Fatalf("ReadFrame(%s) unexpectedly succeeded with body=%q", tc.name, string(body))
			}
		})
	}
}

func TestRPCWedgedPipeWriteCancelAndClose(t *testing.T) {
	t.Parallel()

	clientR, serverW := io.Pipe()
	serverR, clientW := io.Pipe()
	// Deliberately never read from serverR so writes to clientW block immediately.
	t.Cleanup(func() {
		_ = serverW.Close()
		_ = serverR.Close()
	})

	conn := NewConn(clientR, clientW)

	callCtx, callCancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer callCancel()
	if err := conn.Call(callCtx, "wedged/call", map[string]string{"k": "v"}, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Call on wedged pipe = %v, want DeadlineExceeded", err)
	}

	notifyCtx, notifyCancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer notifyCancel()
	if err := conn.NotifyContext(notifyCtx, "wedged/notify", nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("NotifyContext on wedged pipe = %v, want DeadlineExceeded", err)
	}

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- conn.Close()
	}()
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Conn.Close on wedged pipe returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Conn.Close deadlocked on wedged write pipe")
	}
	select {
	case <-conn.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("Conn.Done did not close after Conn.Close on wedged pipe")
	}
}

type nonComparableRWC struct {
	tags   []string // makes struct non-comparable
	closed *int
}

func (n nonComparableRWC) Read(_ []byte) (int, error)  { return 0, io.EOF }
func (n nonComparableRWC) Write(p []byte) (int, error) { return len(p), nil }
func (n nonComparableRWC) Close() error {
	*n.closed++
	return nil
}

func TestCloseStreamsNonComparableDoesNotPanic(t *testing.T) {
	t.Parallel()
	closed := 0
	rwc := nonComparableRWC{tags: []string{"a"}, closed: &closed}
	if err := closeStreams(rwc, rwc); err != nil {
		t.Fatalf("closeStreams error: %v", err)
	}
	if closed == 0 {
		t.Fatal("expected Close to be invoked")
	}
}

func TestRPCPanicRecoveryFailsConn(t *testing.T) {
	t.Parallel()

	clientR, serverW := io.Pipe()
	serverR, clientW := io.Pipe()
	go func() {
		_, _ = io.Copy(io.Discard, serverR)
	}()

	conn := NewConn(clientR, clientW, WithNotificationHandler(func(_ string, _ json.RawMessage) {
		panic("boom in notification handler")
	}))
	t.Cleanup(func() {
		_ = conn.Close()
		_ = serverW.Close()
		_ = serverR.Close()
	})

	if err := WriteFrame(serverW, []byte(`{"jsonrpc":"2.0","method":"boom/notify"}`)); err != nil {
		t.Fatalf("WriteFrame: %v", err)
	}
	select {
	case <-conn.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("Conn did not terminate after handler panic")
	}
	if err := conn.Err(); err == nil || !strings.Contains(err.Error(), "panic") {
		t.Fatalf("conn.Err() = %v, want panic error", err)
	}
}

func FuzzReadFrame(f *testing.F) {
	f.Add([]byte("Content-Length: 2\r\n\r\n{}"))
	f.Add([]byte("Content-Type: application/vscode-jsonrpc; charset=utf-8\r\nContent-Length: 15\r\n\r\n{\"jsonrpc\":\"2\"}"))
	f.Add([]byte("Content-Length: -1\r\n\r\n"))
	f.Add([]byte("Content-Length: 0\r\n\r\n"))
	f.Add([]byte("Content-Length: 999999999\r\n\r\n"))
	f.Add([]byte("Bad-Header-Only\r\n\r\n"))
	f.Add([]byte("\r\n\r\nContent-Length: 2\r\n\r\n{}"))

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64*1024 {
			return
		}
		br := bufio.NewReaderSize(bytes.NewReader(data), rpcBufferBytes)
		body, err := ReadFrame(br)
		if err != nil {
			return
		}
		if len(body) > maxRPCMessageBytes {
			t.Fatalf("ReadFrame returned body of %d bytes exceeding max", len(body))
		}
	})
}

func BenchmarkReadWriteFrame(b *testing.B) {
	payload := []byte(`{"jsonrpc":"2.0","id":42,"method":"textDocument/diagnostic","params":{"textDocument":{"uri":"file:///workspace/internal/lsp/rpc.go"}}}`)
	var buf bytes.Buffer
	buf.Grow(256)
	bw := bufio.NewWriterSize(&buf, rpcBufferBytes)
	br := bufio.NewReaderSize(&buf, rpcBufferBytes)

	for b.Loop() {
		buf.Reset()
		bw.Reset(&buf)
		if err := WriteFrame(bw, payload); err != nil {
			b.Fatal(err)
		}
		if err := bw.Flush(); err != nil {
			b.Fatal(err)
		}
		br.Reset(&buf)
		got, err := ReadFrame(br)
		if err != nil {
			b.Fatal(err)
		}
		if len(got) != len(payload) {
			b.Fatalf("len = %d, want %d", len(got), len(payload))
		}
	}
}
