package daemon

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// TestRefusedRequestResponseReachesClient sends a request that the API refuses before reading its body
// (wrong Content-Type) with Connection: close. The client must read the complete 415 response and then a clean
// end of stream. A connection reset here is the Windows symptom, where the response is discarded.
func TestRefusedRequestResponseReachesClient(t *testing.T) {
	t.Parallel()

	api := newAPIHandler(handlerConfig{backend: newFakeBackend(), logger: discardLogger()})
	srv := &http.Server{Handler: drainUnreadBody(api)}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatalf("SetDeadline: %v", err)
	}

	body := strings.Repeat("x", 4096)
	request := fmt.Sprintf("POST /v1/diagnostics HTTP/1.1\r\nHost: 127.0.0.1\r\nContent-Type: text/plain\r\n"+
		"Content-Length: %d\r\nConnection: close\r\n\r\n%s", len(body), body)
	if _, err := io.WriteString(conn, request); err != nil {
		t.Fatalf("write request: %v", err)
	}

	var got bytes.Buffer
	var readErr error
	buf := make([]byte, 512)
	for readErr == nil {
		var n int
		n, readErr = conn.Read(buf)
		got.Write(buf[:n])
	}
	if !errors.Is(readErr, io.EOF) {
		t.Fatalf("read after refused request ended with %v, want io.EOF; received %q", readErr, got.String())
	}
	if !strings.HasPrefix(got.String(), "HTTP/1.1 415 ") {
		t.Fatalf("response status line = %q, want HTTP/1.1 415", firstLine(got.String()))
	}
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\r\n")
	return line
}
