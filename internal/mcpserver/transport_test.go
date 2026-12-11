package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/webtile-oss/focus/internal/engine"
)

const (
	stdioInitialize  = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"stdio-test","version":"v0.0.1"}}}` + "\n"
	stdioInitialized = `{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n"
)

func TestRunStdioWritesOnlyJSONRPCFrames(t *testing.T) {
	t.Parallel()

	clientToServerR, clientToServerW := io.Pipe()
	serverToClientR, serverToClientW := io.Pipe()
	var frames syncBuffer

	server := NewServerWithLogger(okBackend(), "stdio-test", discardLogger())
	served := make(chan error, 1)
	go func() {
		served <- RunStdio(t.Context(), server, clientToServerR, io.MultiWriter(serverToClientW, &frames))
	}()

	client := mcp.NewClient(&mcp.Implementation{Name: "stdio-client", Version: "v0.0.1"}, nil)
	session, err := client.Connect(t.Context(), &mcp.IOTransport{Reader: serverToClientR, Writer: clientToServerW}, nil)
	if err != nil {
		t.Fatalf("client.Connect over stdio: %v", err)
	}
	list, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatalf("ListTools over stdio: %v", err)
	}
	names := make([]string, 0, len(list.Tools))
	for _, tool := range list.Tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	want := []string{"definition", "diagnostics", "hover", "references", "symbols", "workspace_status"}
	if !slices.Equal(names, want) {
		t.Errorf("tool names over stdio = %v, want %v", names, want)
	}

	result, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      toolHover,
		Arguments: json.RawMessage(`{"file":"main.go","line":4,"symbol":"ServeHTTP"}`),
	})
	if err != nil {
		t.Fatalf("CallTool over stdio: %v", err)
	}
	if result.IsError {
		t.Fatalf("CallTool over stdio IsError = true, text %s", textOf(t, result))
	}

	_ = session.Close()
	if err := <-served; err != nil {
		t.Fatalf("RunStdio: %v", err)
	}

	raw := strings.TrimSuffix(frames.String(), "\n")
	if raw == "" {
		t.Fatal("server wrote no frames")
	}
	lines := strings.Split(raw, "\n")
	if len(lines) < 3 {
		t.Errorf("server wrote %d frames, want at least 3", len(lines))
	}
	for i, line := range lines {
		var frame map[string]any
		if err := json.Unmarshal([]byte(line), &frame); err != nil {
			t.Errorf("stdout line %d is not JSON: %v\n%s", i, err, line)
			continue
		}
		if frame["jsonrpc"] != "2.0" {
			t.Errorf("stdout line %d is not JSON-RPC 2.0: %s", i, line)
		}
	}
}

func TestRunStdioDrainsInFlightCallAfterEOF(t *testing.T) {
	t.Parallel()

	started := make(chan struct{})
	release := make(chan struct{})
	eofSeen := make(chan struct{})

	be := okBackend()
	be.statusFn = func(context.Context, engine.StatusRequest) (*engine.StatusResult, error) {
		close(started)
		<-release
		return &engine.StatusResult{Success: true, Workspace: "/repo", Version: "drain-ok"}, nil
	}

	call := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"workspace_status","arguments":{}}}` + "\n"
	reader := &signalEOFReader{
		r:     strings.NewReader(stdioInitialize + stdioInitialized + call),
		onEOF: eofSeen,
	}
	var out syncBuffer
	done := make(chan error, 1)
	go func() {
		done <- RunStdio(t.Context(), NewServerWithLogger(be, "stdio-test", discardLogger()), reader, &out)
	}()

	<-started
	<-eofSeen
	select {
	case err := <-done:
		t.Fatalf("RunStdio exited before in-flight call completed: %v", err)
	default:
	}
	close(release)

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("RunStdio: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("RunStdio did not return after in-flight call completed")
	}

	lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("got %d responses, want 2:\n%s", len(lines), out.String())
	}
	if !strings.Contains(lines[1], `"id":2`) || !strings.Contains(lines[1], "drain-ok") {
		t.Errorf("second response did not contain drained tool answer: %s", lines[1])
	}
}

func TestRequestReaderDeliversBytesBeforeDrainingOnSameReadEOF(t *testing.T) {
	t.Parallel()

	t.Run("unit Read stashes EOF until subsequent Read", func(t *testing.T) {
		pending := newPendingRequests()
		payload := []byte(`{"jsonrpc":"2.0","id":9,"method":"tools/call"}` + "\n")
		rr := &requestReader{
			ctx:     t.Context(),
			in:      &oneShotEOFReader{data: payload},
			pending: pending,
		}

		buf := make([]byte, 256)
		n, err := rr.Read(buf)
		if err != nil {
			t.Fatalf("first Read err = %v, want nil so caller receives final bytes first", err)
		}
		if string(buf[:n]) != string(payload) {
			t.Fatalf("first Read bytes = %q, want %q", buf[:n], payload)
		}

		secondDone := make(chan error, 1)
		go func() {
			n2, err2 := rr.Read(buf)
			if n2 != 0 {
				secondDone <- errors.New("unexpected non-zero read on EOF drain")
				return
			}
			secondDone <- err2
		}()

		pending.observeWrite([]byte(`{"jsonrpc":"2.0","id":9,"result":{}}`))

		select {
		case err2 := <-secondDone:
			if !errors.Is(err2, io.EOF) {
				t.Fatalf("second Read err = %v, want io.EOF", err2)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("second Read hung instead of draining cleanly")
		}
	})

	t.Run("RunStdio completes request returned with io.EOF on same Read", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()

		be := okBackend()
		be.statusFn = func(context.Context, engine.StatusRequest) (*engine.StatusResult, error) {
			return &engine.StatusResult{Success: true, Workspace: "/repo", Version: "eof-same-read"}, nil
		}

		call := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"workspace_status","arguments":{}}}` + "\n"
		in := &oneShotEOFReader{data: []byte(stdioInitialize + stdioInitialized + call)}
		var out syncBuffer
		if err := RunStdio(ctx, NewServerWithLogger(be, "stdio-test", discardLogger()), in, &out); err != nil {
			t.Fatalf("RunStdio with one-shot EOF reader: %v", err)
		}
		lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
		if len(lines) != 2 {
			t.Fatalf("got %d responses, want 2:\n%s", len(lines), out.String())
		}
		if !strings.Contains(lines[1], `"id":2`) || !strings.Contains(lines[1], "eof-same-read") {
			t.Errorf("second response = %s, want id:2 and eof-same-read", lines[1])
		}
	})
}

func TestResponseWriterHandlesSplitAndByteByByteWrites(t *testing.T) {
	t.Parallel()

	t.Run("byte-by-byte response settles pending ID", func(t *testing.T) {
		pending := newPendingRequests()
		pending.observeRead([]byte(`{"jsonrpc":"2.0","id":42,"method":"tools/call"}`))

		var out bytes.Buffer
		rw := &responseWriter{out: &out, pending: pending}
		frame := []byte(`{"jsonrpc":"2.0","id":42,"result":{"ok":true}}` + "\n")
		for i := range len(frame) - 1 {
			if _, err := rw.Write(frame[i : i+1]); err != nil {
				t.Fatalf("Write byte %d: %v", i, err)
			}
			pending.mu.Lock()
			stillPending := pending.ids["42"]
			pending.mu.Unlock()
			if !stillPending {
				t.Fatalf("ID 42 cleared prematurely at byte %d before newline", i)
			}
		}
		if _, err := rw.Write(frame[len(frame)-1:]); err != nil {
			t.Fatalf("Write final newline: %v", err)
		}

		done := make(chan struct{})
		go func() {
			pending.wait(t.Context(), 2*time.Second)
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("pending.wait stalled after byte-by-byte response completed")
		}
	})

	t.Run("two-chunk split and short write observe only written bytes", func(t *testing.T) {
		pending := newPendingRequests()
		pending.observeRead([]byte(`{"jsonrpc":"2.0","id":"req-7","method":"tools/call"}`))

		var out bytes.Buffer
		rw := &responseWriter{out: &shortWriter{w: &out, maxPerWrite: 5}, pending: pending}
		frame := []byte(`{"jsonrpc":"2.0","id":"req-7","result":{}}` + "\n")
		for rest := frame; len(rest) > 0; {
			n, _ := rw.Write(rest)
			rest = rest[n:]
		}
		pending.mu.Lock()
		remaining := len(pending.ids)
		pending.mu.Unlock()
		if remaining != 0 {
			t.Fatalf("pending IDs remaining = %d, want 0", remaining)
		}
	})
}

func TestIDKeyRejectsWhitespacePaddedNull(t *testing.T) {
	t.Parallel()

	invalid := []json.RawMessage{
		nil,
		json.RawMessage(""),
		json.RawMessage("   "),
		json.RawMessage("null"),
		json.RawMessage(" null "),
		json.RawMessage("\t null \n"),
	}
	for _, raw := range invalid {
		if key, ok := idKey(raw); ok || key != "" {
			t.Errorf("idKey(%q) = (%q, %v), want (\"\", false)", string(raw), key, ok)
		}
	}

	if key, ok := idKey(json.RawMessage(" 1 ")); !ok || key != "1" {
		t.Errorf("idKey(\" 1 \") = (%q, %v), want (\"1\", true)", key, ok)
	}
	if key, ok := idKey(json.RawMessage(` "abc" `)); !ok || key != `"abc"` {
		t.Errorf(`idKey(" \"abc\" ") = (%q, %v), want ("\"abc\"", true)`, key, ok)
	}

	pending := newPendingRequests()
	pending.observeRead([]byte(`{"jsonrpc":"2.0","id": null ,"method":"tools/call"}`))
	pending.mu.Lock()
	count := len(pending.ids)
	pending.mu.Unlock()
	if count != 0 {
		t.Fatalf("whitespace-padded null ID tracked as pending (%d entries)", count)
	}
}

type signalEOFReader struct {
	r     io.Reader
	once  sync.Once
	onEOF chan struct{}
}

func (s *signalEOFReader) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if errors.Is(err, io.EOF) {
		s.once.Do(func() { close(s.onEOF) })
	}
	return n, err
}

type oneShotEOFReader struct {
	data []byte
	done bool
}

func (r *oneShotEOFReader) Read(p []byte) (int, error) {
	if r.done {
		return 0, io.EOF
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	if len(r.data) == 0 {
		r.done = true
		return n, io.EOF
	}
	return n, nil
}

type shortWriter struct {
	w           io.Writer
	maxPerWrite int
}

func (s *shortWriter) Write(p []byte) (int, error) {
	if len(p) > s.maxPerWrite {
		n, _ := s.w.Write(p[:s.maxPerWrite])
		return n, io.ErrShortWrite
	}
	return s.w.Write(p)
}

func TestRunStdioCanceledCallDoesNotStallDrain(t *testing.T) {
	t.Parallel()

	started := make(chan struct{})
	be := okBackend()
	be.statusFn = func(ctx context.Context, _ engine.StatusRequest) (*engine.StatusResult, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	}

	inR, inW := io.Pipe()
	var out syncBuffer
	done := make(chan error, 1)
	go func() {
		done <- RunStdio(t.Context(), NewServerWithLogger(be, "stdio-test", discardLogger()), inR, &out)
	}()

	_, _ = io.WriteString(inW, stdioInitialize+stdioInitialized)
	_, _ = io.WriteString(inW, `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"workspace_status","arguments":{}}}`+"\n")
	<-started
	_, _ = io.WriteString(inW, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":7,"reason":"user canceled"}}`+"\n")
	_ = inW.Close()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("RunStdio: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("RunStdio stalled waiting for canceled request after stdin EOF")
	}
}

func TestStreamableHTTPHandlerServesTools(t *testing.T) {
	t.Parallel()

	httpServer := httptest.NewServer(StreamableHTTPHandler(NewServerWithLogger(okBackend(), "http-test", discardLogger())))
	t.Cleanup(httpServer.Close)

	client := mcp.NewClient(&mcp.Implementation{Name: "http-client", Version: "v0.0.1"}, nil)
	session, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: httpServer.URL}, nil)
	if err != nil {
		t.Fatalf("client.Connect over HTTP: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })

	info := session.InitializeResult().ServerInfo
	if info.Name != "webtile-focus" || info.Title != "Webtile Focus" || info.WebsiteURL != "https://webtile.sh/focus/" || info.Version != "http-test" {
		t.Errorf("ServerInfo over HTTP = %+v", info)
	}

	list, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatalf("ListTools over HTTP: %v", err)
	}
	if len(list.Tools) != 6 {
		t.Errorf("tools over HTTP = %d, want 6", len(list.Tools))
	}

	result, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      toolDefinition,
		Arguments: json.RawMessage(`{"file":"main.go","line":42,"symbol":"ServeHTTP"}`),
	})
	if err != nil {
		t.Fatalf("CallTool over HTTP: %v", err)
	}
	if result.IsError {
		t.Fatalf("CallTool over HTTP IsError = true, text %s", textOf(t, result))
	}
	requireMinified(t, textOf(t, result))
}
