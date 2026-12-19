package mcpserver

import (
	"bufio"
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

// stdioFrame is the subset of a JSON-RPC response or error frame that the stdio tests inspect.
type stdioFrame struct {
	ID     json.RawMessage `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// parseStdioFrames decodes every newline-delimited frame written to stdout.
func parseStdioFrames(t *testing.T, out string) []stdioFrame {
	t.Helper()
	var frames []stdioFrame
	for line := range strings.SplitSeq(strings.TrimSuffix(out, "\n"), "\n") {
		if line == "" {
			continue
		}
		var frame stdioFrame
		if err := json.Unmarshal([]byte(line), &frame); err != nil {
			t.Fatalf("stdout line is not a JSON-RPC frame: %v\n%s", err, line)
		}
		frames = append(frames, frame)
	}
	return frames
}

func TestRunStdioSurvivesMalformedLines(t *testing.T) {
	t.Parallel()

	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"x","version":"0"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{"p":"C:\Users"}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`,
		`not json at all`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/list"}`,
	}, "\n") + "\n"

	var out syncBuffer
	server := NewServerWithLogger(okBackend(), "stdio-test", discardLogger())
	if err := RunStdio(t.Context(), server, strings.NewReader(input), &out); err != nil {
		t.Fatalf("RunStdio returned %v at EOF, want nil", err)
	}

	answered := make(map[string]bool)
	parseErrors := 0
	for _, frame := range parseStdioFrames(t, out.String()) {
		if frame.Error != nil && frame.Error.Code == -32700 {
			parseErrors++
			if string(frame.ID) != "null" || frame.Error.Message != "Parse error" {
				t.Errorf("parse error frame id = %s message = %q, want id null and \"Parse error\"", frame.ID, frame.Error.Message)
			}
			continue
		}
		if frame.Result != nil {
			answered[string(frame.ID)] = true
		}
	}
	if parseErrors != 2 {
		t.Errorf("parse error frames = %d, want 2", parseErrors)
	}
	for _, id := range []string{"1", "3", "4"} {
		if !answered[id] {
			t.Errorf("request id %s got no result; stdout:\n%s", id, out.String())
		}
	}
}

func TestRunStdioAnswersSessionFatalShapesWithInvalidRequest(t *testing.T) {
	t.Parallel()

	// On this 2025-06-18 session every batch is refused with its own message (see batchesAllowed).
	const batchMessage = "batch requests are not supported"
	tests := []struct {
		name        string
		line        string
		wantID      string
		wantMessage string
	}{
		{name: "number", line: `123`, wantID: "null"},
		{name: "string", line: `"x"`, wantID: "null"},
		{name: "null", line: `null`, wantID: "null"},
		{name: "empty object", line: `{}`, wantID: "null"},
		{name: "version only", line: `{"jsonrpc":"2.0"}`, wantID: "null"},
		{name: "empty batch", line: `[]`, wantID: "null", wantMessage: batchMessage},
		{name: "batch of number", line: `[1]`, wantID: "null", wantMessage: batchMessage},
		{name: "wrong version keeps id", line: `{"jsonrpc":"1.0","id":5,"method":"tools/list"}`, wantID: "5"},
		{name: "numeric method keeps id", line: `{"jsonrpc":"2.0","id":2,"method":5}`, wantID: "2"},
		{name: "object id", line: `{"jsonrpc":"2.0","id":{},"method":"tools/list"}`, wantID: "null"},
		{name: "non-object error keeps id", line: `{"jsonrpc":"2.0","id":2,"error":"x"}`, wantID: "2"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			input := stdioInitialize + stdioInitialized + tt.line + "\n" + `{"jsonrpc":"2.0","id":3,"method":"tools/list"}` + "\n"
			var out syncBuffer
			server := NewServerWithLogger(okBackend(), "stdio-test", discardLogger())
			if err := RunStdio(t.Context(), server, strings.NewReader(input), &out); err != nil {
				t.Fatalf("RunStdio returned %v, want nil: the session must survive the line", err)
			}

			wantMessage := tt.wantMessage
			if wantMessage == "" {
				wantMessage = "Invalid Request"
			}
			rejected := 0
			answeredLater := false
			for _, frame := range parseStdioFrames(t, out.String()) {
				if frame.Error != nil && frame.Error.Code == -32600 {
					rejected++
					if string(frame.ID) != tt.wantID || frame.Error.Message != wantMessage {
						t.Errorf("invalid request frame id = %s message = %q, want id %s and %q", frame.ID, frame.Error.Message, tt.wantID, wantMessage)
					}
				}
				if string(frame.ID) == "3" && frame.Result != nil {
					answeredLater = true
				}
			}
			if rejected != 1 {
				t.Errorf("invalid request frames = %d, want 1; stdout:\n%s", rejected, out.String())
			}
			if !answeredLater {
				t.Errorf("request id 3 sent after the bad line got no result; stdout:\n%s", out.String())
			}
		})
	}
}

func TestRunStdioKeepsLongValidLineWorking(t *testing.T) {
	t.Parallel()

	long := `{"jsonrpc":"2.0","id":3,"method":"tools/list","params":{"p":"` + strings.Repeat("a", 2<<20) + `"}}`
	input := stdioInitialize + stdioInitialized + long + "\n"
	var out syncBuffer
	server := NewServerWithLogger(okBackend(), "stdio-test", discardLogger())
	if err := RunStdio(t.Context(), server, strings.NewReader(input), &out); err != nil {
		t.Fatalf("RunStdio with a 2 MiB request line: %v", err)
	}
	for _, frame := range parseStdioFrames(t, out.String()) {
		if string(frame.ID) == "3" && frame.Result != nil {
			return
		}
	}
	t.Fatalf("2 MiB request line got no result; stdout:\n%s", out.String())
}

func TestRunStdioEndsSessionOnLineOverMaxLength(t *testing.T) {
	t.Parallel()

	tooLong := `{"jsonrpc":"2.0","id":3,"method":"tools/list","params":{"p":"` + strings.Repeat("a", mcp.DefaultMaxLineLength) + `"}}`
	input := stdioInitialize + stdioInitialized + tooLong + "\n"
	var out syncBuffer
	server := NewServerWithLogger(okBackend(), "stdio-test", discardLogger())
	if err := RunStdio(t.Context(), server, strings.NewReader(input), &out); err == nil {
		t.Fatal("RunStdio with a line over mcp.DefaultMaxLineLength returned nil, want an error as before")
	}
}

// stdioSession drives RunStdio over pipes, so that a test can send a line only after it has read the
// server's answer to an earlier one. The pipes have no buffer: a test must read each answer before it
// sends the next line, or the server blocks writing the answer.
type stdioSession struct {
	t      *testing.T
	in     *io.PipeWriter
	out    *bufio.Reader
	done   chan error
	frames []string
}

func startStdioSession(t *testing.T) *stdioSession {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	s := &stdioSession{t: t, in: inW, out: bufio.NewReader(outR), done: make(chan error, 1)}
	server := NewServerWithLogger(okBackend(), "stdio-batch-test", discardLogger())
	go func() {
		s.done <- RunStdio(t.Context(), server, inR, outW)
		_ = outW.Close()
	}()
	t.Cleanup(func() {
		_ = inW.Close()
		_ = outR.Close()
	})
	return s
}

func (s *stdioSession) send(line string) {
	s.t.Helper()
	if _, err := io.WriteString(s.in, line+"\n"); err != nil {
		s.t.Fatalf("write %s: %v", line, err)
	}
}

// next reads one output line.
func (s *stdioSession) next() string {
	s.t.Helper()
	line, err := s.out.ReadString('\n')
	if err != nil {
		s.t.Fatalf("read frame: %v; frames so far: %v", err, s.frames)
	}
	s.frames = append(s.frames, line)
	return strings.TrimSpace(line)
}

// initialize sends initialize for version and waits for its result, then sends initialized.
func (s *stdioSession) initialize(version string) {
	s.t.Helper()
	s.send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"` + version + `","capabilities":{},"clientInfo":{"name":"x","version":"0"}}}`)
	if got := s.next(); !strings.Contains(got, `"protocolVersion":"`+version+`"`) {
		s.t.Fatalf("initialize answer = %s, want protocolVersion %s", got, version)
	}
	s.send(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
}

// finish closes the input and requires RunStdio to return nil.
func (s *stdioSession) finish() {
	s.t.Helper()
	_ = s.in.Close()
	if _, err := io.Copy(io.Discard, s.out); err != nil {
		s.t.Fatalf("drain output: %v", err)
	}
	if err := <-s.done; err != nil {
		s.t.Fatalf("RunStdio returned %v at EOF, want nil; frames: %v", err, s.frames)
	}
}

const stdioBatch = `[{"jsonrpc":"2.0","id":7,"method":"tools/list"},{"jsonrpc":"2.0","id":8,"method":"tools/list"}]`

func TestRunStdioRefusesBatchOnSessionThatForbidsBatches(t *testing.T) {
	t.Parallel()

	for _, version := range []string{"2025-06-18", "2025-11-25"} {
		t.Run(version, func(t *testing.T) {
			t.Parallel()
			for run := range 50 {
				s := startStdioSession(t)
				s.initialize(version)
				s.send(stdioBatch)
				want := `{"jsonrpc":"2.0","id":null,"error":{"code":-32600,"message":"batch requests are not supported"}}`
				if got := s.next(); got != want {
					t.Fatalf("run %d: answer to the batch = %s, want %s", run, got, want)
				}
				s.send(`{"jsonrpc":"2.0","id":9,"method":"tools/list"}`)
				var frame stdioFrame
				if err := json.Unmarshal([]byte(s.next()), &frame); err != nil || string(frame.ID) != "9" || frame.Result == nil {
					t.Fatalf("run %d: request 9 after the batch was not answered; frames: %v", run, s.frames)
				}
				s.finish()
			}
		})
	}
}

func TestRunStdioRefusesBatchBeforeInitializeResult(t *testing.T) {
	t.Parallel()

	s := startStdioSession(t)
	s.send(stdioBatch)
	want := `{"jsonrpc":"2.0","id":null,"error":{"code":-32600,"message":"batch requests are not supported"}}`
	if got := s.next(); got != want {
		t.Fatalf("answer to a batch before initialize = %s, want %s", got, want)
	}
	s.initialize("2024-11-05")
	s.send(`{"jsonrpc":"2.0","id":9,"method":"tools/list"}`)
	var frame stdioFrame
	if err := json.Unmarshal([]byte(s.next()), &frame); err != nil || string(frame.ID) != "9" || frame.Result == nil {
		t.Fatalf("request 9 was not answered; frames: %v", s.frames)
	}
	s.finish()
}

func TestRunStdioPassesBatchOnSessionThatAllowsBatches(t *testing.T) {
	t.Parallel()

	for _, version := range []string{"2024-11-05", "2025-03-26"} {
		t.Run(version, func(t *testing.T) {
			t.Parallel()
			s := startStdioSession(t)
			s.initialize(version)
			s.send(stdioBatch)
			got := s.next()
			var batch []stdioFrame
			if err := json.Unmarshal([]byte(got), &batch); err != nil {
				t.Fatalf("answer to the batch = %s, want a JSON array of responses: %v", got, err)
			}
			ids := map[string]bool{}
			for _, frame := range batch {
				if frame.Result != nil {
					ids[string(frame.ID)] = true
				}
			}
			if !ids["7"] || !ids["8"] {
				t.Fatalf("batch answer = %s, want results for ids 7 and 8", got)
			}
			s.send(`{"jsonrpc":"2.0","id":9,"method":"tools/list"}`)
			var frame stdioFrame
			if err := json.Unmarshal([]byte(s.next()), &frame); err != nil || string(frame.ID) != "9" || frame.Result == nil {
				t.Fatalf("request 9 after the batch was not answered; frames: %v", s.frames)
			}
			s.finish()
		})
	}
}

func TestInitializeResultVersion(t *testing.T) {
	t.Parallel()

	tests := []struct {
		frame string
		want  string
	}{
		{`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2024-11-05","capabilities":{}}}`, "2024-11-05"},
		{`{"jsonrpc":"2.0","method":"x","params":{"protocolVersion":"2024-11-05"}}`, ""},
		{`{"jsonrpc":"2.0","id":2,"result":{"content":[{"type":"text","text":"\"protocolVersion\""}]}}`, ""},
		{`{"jsonrpc":"2.0","id":3,"error":{"code":-32600,"message":"protocolVersion"}}`, ""},
		{`not json "protocolVersion"`, ""},
	}
	for _, tt := range tests {
		if got := initializeResultVersion([]byte(tt.frame)); got != tt.want {
			t.Errorf("initializeResultVersion(%s) = %q, want %q", tt.frame, got, tt.want)
		}
	}
}

// smallChunkReader returns data in reads of at most chunk bytes, as a pipe does, and then io.EOF.
type smallChunkReader struct {
	data  []byte
	chunk int
}

func (r *smallChunkReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	n := min(len(p), r.chunk, len(r.data))
	copy(p, r.data[:n])
	r.data = r.data[n:]
	return n, nil
}

// TestRequestReaderScansALongLineOnce feeds a line just under mcp.DefaultMaxLineLength in 128-byte reads. The reader used to
// search the whole unfinished line for a newline on every read, which took tens of seconds for this input; one scan per
// read of the new bytes takes milliseconds. The bound is wide so that a loaded machine cannot fail it.
func TestRequestReaderScansALongLineOnce(t *testing.T) {
	t.Parallel()

	line := `{"jsonrpc":"2.0","id":7,"method":"ping","params":{"p":"` + strings.Repeat("a", mcp.DefaultMaxLineLength-200) + `"}}`
	rr := &requestReader{
		ctx:             t.Context(),
		in:              &smallChunkReader{data: []byte(line + "\n"), chunk: 128},
		pending:         newPendingRequests(),
		reject:          func([]byte) error { return nil },
		protocolVersion: func() string { return "" },
	}
	start := time.Now()
	got, err := io.ReadAll(io.LimitReader(rr, int64(len(line)+1)))
	if err != nil {
		t.Fatalf("read the long line: %v", err)
	}
	if string(got) != line+"\n" {
		t.Fatalf("long line delivered as %d bytes, want %d", len(got), len(line)+1)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("reading a %d-byte line in 128-byte reads took %v, want well under 5s", len(line), elapsed)
	}
}
