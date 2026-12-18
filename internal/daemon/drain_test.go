package daemon

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestRefusedRequestResponseReachesClient sends a request that the API refuses before reading its body
// (wrong Content-Type) with Connection: close. The client must read the complete 415 response and then a clean
// end of stream. A connection reset here is the Windows symptom, where the response is discarded.
func TestRefusedRequestResponseReachesClient(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		bodyDelay  time.Duration
		wantStatus string
	}{
		{name: "body sent with the headers", wantStatus: "HTTP/1.1 415 "},
		{name: "body sent 100 ms after the headers", bodyDelay: 100 * time.Millisecond, wantStatus: "HTTP/1.1 415 "},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			api := newAPIHandler(handlerConfig{backend: newFakeBackend(), logger: discardLogger()})
			srv := &http.Server{Handler: drainUnreadBody(api), ReadHeaderTimeout: 5 * time.Second}
			ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatalf("listen: %v", err)
			}
			go func() { _ = srv.Serve(ln) }()
			t.Cleanup(func() { _ = srv.Close() })

			conn, err := new(net.Dialer).DialContext(t.Context(), "tcp", ln.Addr().String())
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			t.Cleanup(func() { _ = conn.Close() })
			if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
				t.Fatalf("SetDeadline: %v", err)
			}

			body := strings.Repeat("x", 4096)
			headers := fmt.Sprintf("POST /v1/diagnostics HTTP/1.1\r\nHost: 127.0.0.1\r\nContent-Type: text/plain\r\n"+
				"Content-Length: %d\r\nConnection: close\r\n\r\n", len(body))
			if _, err := io.WriteString(conn, headers); err != nil {
				t.Fatalf("write headers: %v", err)
			}
			time.Sleep(tt.bodyDelay)
			if _, err := io.WriteString(conn, body); err != nil {
				t.Fatalf("write body: %v", err)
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
			if !strings.HasPrefix(got.String(), tt.wantStatus) {
				t.Fatalf("response status line = %q, want prefix %q", firstLine(got.String()), tt.wantStatus)
			}
		})
	}
}

// TestDrainSkipsBodyReadToEOF checks that a handler which reads its body to EOF is not read again by the drain.
func TestDrainSkipsBodyReadToEOF(t *testing.T) {
	t.Parallel()

	body := &eofCountingBody{r: strings.NewReader("payload")}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/diagnostics", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Body = body
	handler := drainUnreadBody(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.ReadAll(r.Body); err != nil {
			t.Errorf("ReadAll: %v", err)
		}
		w.WriteHeader(http.StatusOK)
	}))
	handler.ServeHTTP(httptest.NewRecorder(), req)
	if body.readsAfterEOF != 0 {
		t.Fatalf("body was read %d more times after EOF; the drain should skip a body the handler read to EOF", body.readsAfterEOF)
	}
}

// eofCountingBody counts reads made after it has returned io.EOF.
type eofCountingBody struct {
	r             io.Reader
	sawEOF        bool
	readsAfterEOF int
}

func (b *eofCountingBody) Read(p []byte) (int, error) {
	if b.sawEOF {
		b.readsAfterEOF++
	}
	n, err := b.r.Read(p)
	if err == io.EOF {
		b.sawEOF = true
	}
	return n, err
}

func (b *eofCountingBody) Close() error { return nil }

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\r\n")
	return line
}
