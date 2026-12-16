package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/webtile-oss/focus/internal/brand"
	"github.com/webtile-oss/focus/internal/engine"
	"github.com/webtile-oss/focus/internal/ferr"
)

func TestIsLoopback(t *testing.T) {
	t.Parallel()

	cases := []struct {
		addr    string
		want    bool
		wantErr bool
	}{
		{"127.0.0.1:4243", true, false},
		{"127.0.1.1:8080", true, false},
		{"[::1]:4243", true, false},
		{"localhost:4243", true, false},
		{"LOCALHOST:4243", true, false},
		{"off", true, false},
		{"OFF", true, false},
		{"0.0.0.0:4243", false, false},
		{"[::]:4243", false, false},
		{":4243", false, false},
		{"192.168.1.5:4243", false, false},
		{"example.com:4243", false, false},
		{"not-a-hostport", false, true},
	}

	for _, tc := range cases {
		got, err := IsLoopback(tc.addr)
		if (err != nil) != tc.wantErr {
			t.Errorf("IsLoopback(%q) err = %v, wantErr = %v", tc.addr, err, tc.wantErr)
			continue
		}
		if got != tc.want {
			t.Errorf("IsLoopback(%q) = %v, want %v", tc.addr, got, tc.want)
		}
	}
}

func TestDefaultSocketPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		if got := DefaultSocketPath(); got != "" {
			t.Errorf("DefaultSocketPath() on windows = %q, want empty", got)
		}
		return
	}
	limit := MaxSocketPath(runtime.GOOS)

	runtimeDir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
	want := filepath.Join(runtimeDir, "webtile", "focus", "daemon.sock")
	got := DefaultSocketPath()
	if len(want) <= limit {
		if got != want {
			t.Errorf("DefaultSocketPath() with XDG_RUNTIME_DIR = %q, want %q", got, want)
		}
	} else if len(got) > limit {
		t.Errorf("DefaultSocketPath() = %q (%d bytes) exceeds OS limit %d", got, len(got), limit)
	}

	cacheDir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", "")
	t.Setenv("XDG_CACHE_HOME", cacheDir)
	gotFallback := DefaultSocketPath()
	if gotFallback != "" {
		if len(gotFallback) > limit {
			t.Errorf("DefaultSocketPath() fallback = %q (%d bytes) exceeds OS limit %d", gotFallback, len(gotFallback), limit)
		}
		if !strings.HasSuffix(gotFallback, "daemon.sock") {
			t.Errorf("DefaultSocketPath() fallback = %q, want daemon.sock suffix", gotFallback)
		}
	}

	// Relative XDG_RUNTIME_DIR must be ignored in favor of a safe absolute fallback.
	t.Setenv("XDG_RUNTIME_DIR", "relative/runtime/dir")
	t.Setenv("XDG_CACHE_HOME", cacheDir)
	gotRel := DefaultSocketPath()
	if gotRel != "" && (!filepath.IsAbs(gotRel) || strings.Contains(gotRel, "relative") || len(gotRel) > limit) {
		t.Errorf("DefaultSocketPath() with relative XDG_RUNTIME_DIR = %q, want safe absolute fallback <= %d bytes", gotRel, limit)
	}
}

func TestServerConfigValidation(t *testing.T) {
	t.Parallel()

	t.Run("nil backend", func(t *testing.T) {
		_, err := New(Options{Listen: "127.0.0.1:0", Logger: discardLogger()})
		if _, ok := errors.AsType[*ConfigError](err); !ok {
			t.Fatalf("err = %v, want *ConfigError", err)
		}
	})

	t.Run("non-loopback requires auth token", func(t *testing.T) {
		_, err := New(Options{Backend: newFakeBackend(), Listen: "0.0.0.0:4243", Logger: discardLogger()})
		ce, ok := errors.AsType[*ConfigError](err)
		if !ok {
			t.Fatalf("err = %v, want *ConfigError", err)
		}
		if !strings.Contains(ce.Error(), brand.EnvVar("AUTH_TOKEN")) {
			t.Errorf("ConfigError = %q, want mention of %s", ce.Error(), brand.EnvVar("AUTH_TOKEN"))
		}
	})

	t.Run("nothing to listen on", func(t *testing.T) {
		_, err := New(Options{Backend: newFakeBackend(), Listen: "off", Logger: discardLogger()})
		if _, ok := errors.AsType[*ConfigError](err); !ok {
			t.Fatalf("err = %v, want *ConfigError", err)
		}
	})

	t.Run("negative idle timeout", func(t *testing.T) {
		_, err := New(Options{Backend: newFakeBackend(), Listen: "127.0.0.1:0", IdleTimeout: -time.Second, Logger: discardLogger()})
		if _, ok := errors.AsType[*ConfigError](err); !ok {
			t.Fatalf("err = %v, want *ConfigError", err)
		}
	})
}

func TestClientDaemonRoundtripTCPAndMCP(t *testing.T) {
	t.Parallel()

	be := newFakeBackend()
	srv, err := New(Options{
		Backend: be,
		Version: "1.4.2",
		Listen:  "127.0.0.1:0",
		Logger:  discardLogger(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(t.Context()) }()
	t.Cleanup(func() {
		_ = srv.Shutdown(context.Background())
		<-serveErr
	})

	if srv.TCPAddr() == "" || srv.Addr() != srv.TCPAddr() {
		t.Fatalf("Addr()=%q TCPAddr()=%q", srv.Addr(), srv.TCPAddr())
	}

	cli, err := NewClient(ClientOptions{
		BaseURL: "http://" + srv.TCPAddr(),
		Logger:  discardLogger(),
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(cli.Close)

	verifyFullRoundtrip(t, cli, be, "1.4.2")

	// Also verify Streamable HTTP POST /mcp mounted on the daemon.
	mcpClient := mcp.NewClient(&mcp.Implementation{Name: "daemon-mcp-test", Version: "0.0.1"}, nil)
	session, err := mcpClient.Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint: "http://" + srv.TCPAddr() + "/mcp",
	}, nil)
	if err != nil {
		t.Fatalf("mcp Connect over daemon /mcp: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })

	list, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatalf("mcp ListTools: %v", err)
	}
	if len(list.Tools) != 6 {
		t.Fatalf("mcp ListTools count = %d, want 6", len(list.Tools))
	}
	res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      "hover",
		Arguments: json.RawMessage(`{"file":"def.go","line":10,"symbol":"DoWork"}`),
	})
	if err != nil || res.IsError {
		t.Fatalf("mcp CallTool hover err=%v isError=%v", err, res != nil && res.IsError)
	}

	// Verify POST /v1/shutdown gracefully stops Serve with nil error.
	if err := cli.Shutdown(t.Context()); err != nil {
		t.Fatalf("cli.Shutdown: %v", err)
	}
	select {
	case err := <-serveErr:
		if err != nil {
			t.Fatalf("Serve after /v1/shutdown returned %v, want nil", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Serve did not exit after POST /v1/shutdown")
	}
	// Replace serveErr so cleanup does not block on second receive.
	serveErr <- nil
}

func TestClientDaemonRoundtripUnixSocket(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix sockets are not served on Windows")
	}
	t.Parallel()

	sock := filepath.Join(shortSocketDir(t), "d.sock")
	be := newFakeBackend()
	srv, err := New(Options{
		Backend:    be,
		Version:    "2.0.0-unix",
		SocketPath: sock,
		Listen:     "off",
		Logger:     discardLogger(),
	})
	if err != nil {
		t.Fatalf("New unix server: %v", err)
	}
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(t.Context()) }()
	t.Cleanup(func() {
		_ = srv.Shutdown(context.Background())
		<-serveErr
	})

	if srv.TCPAddr() != "" || srv.SocketPath() != sock || srv.Addr() != sock {
		t.Fatalf("TCPAddr=%q SocketPath=%q Addr=%q", srv.TCPAddr(), srv.SocketPath(), srv.Addr())
	}

	cli, err := NewClient(ClientOptions{
		SocketPath: sock,
		Logger:     discardLogger(),
	})
	if err != nil {
		t.Fatalf("NewClient unix: %v", err)
	}
	t.Cleanup(cli.Close)

	verifyFullRoundtrip(t, cli, be, "2.0.0-unix")

	if err := cli.Shutdown(t.Context()); err != nil {
		t.Fatalf("unix cli.Shutdown: %v", err)
	}
	select {
	case err := <-serveErr:
		if err != nil {
			t.Fatalf("Serve unix returned %v, want nil", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("unix Serve did not exit after /v1/shutdown")
	}
	serveErr <- nil
}

func verifyFullRoundtrip(t *testing.T, cli *Client, be *fakeBackend, wantVersion string) {
	t.Helper()

	health, err := cli.Health(t.Context())
	if err != nil {
		t.Fatalf("Health: %v", err)
	}
	if !health.OK || health.Service != brand.BinaryName || health.Version != wantVersion || health.UptimeMs < 0 {
		t.Errorf("Health = %+v", health)
	}

	diagReq := engine.DiagnosticsRequest{Workspace: "/repo", Files: []string{"main.go"}, Mode: "delta", IncludeWarnings: true, TimeoutMs: 5000, MaxDiagnostics: 25}
	diagRes, err := cli.Diagnostics(t.Context(), diagReq)
	if err != nil {
		t.Fatalf("Diagnostics: %v", err)
	}
	if !diagRes.Success || diagRes.Status != engine.StatusFound || len(diagRes.Diagnostics) != 1 {
		t.Errorf("Diagnostics result = %+v", diagRes)
	}
	be.mu.Lock()
	if !reflect.DeepEqual(be.lastDiagnostics, diagReq) {
		t.Errorf("lastDiagnostics = %+v, want %+v", be.lastDiagnostics, diagReq)
	}
	be.mu.Unlock()

	defReq := engine.LocationRequest{Workspace: "/repo", File: "main.go", Line: 10, Symbol: "DoWork", ContextLines: 2, TimeoutMs: 5000}
	defRes, err := cli.Definition(t.Context(), defReq)
	if err != nil {
		t.Fatalf("Definition: %v", err)
	}
	if !defRes.Success || len(defRes.Hits) != 1 || defRes.Hits[0].File != "def.go" {
		t.Errorf("Definition result = %+v", defRes)
	}

	refReq := engine.ReferencesRequest{Workspace: "/repo", File: "main.go", Line: 10, Symbol: "DoWork", IncludeDeclaration: true, MaxResults: 50, ContextLines: 2, TimeoutMs: 5000}
	refRes, err := cli.References(t.Context(), refReq)
	if err != nil {
		t.Fatalf("References: %v", err)
	}
	if !refRes.Success || len(refRes.Hits) != 1 || refRes.Hits[0].File != "caller.go" {
		t.Errorf("References result = %+v", refRes)
	}

	hoverReq := engine.LocationRequest{Workspace: "/repo", File: "main.go", Line: 10, Symbol: "DoWork", TimeoutMs: 5000}
	hoverRes, err := cli.Hover(t.Context(), hoverReq)
	if err != nil {
		t.Fatalf("Hover: %v", err)
	}
	if !hoverRes.Success || hoverRes.Contents != "func DoWork() error" {
		t.Errorf("Hover result = %+v", hoverRes)
	}

	symReq := engine.SymbolsRequest{Workspace: "/repo", Query: "DoWork", MaxResults: 10, TimeoutMs: 5000}
	symRes, err := cli.Symbols(t.Context(), symReq)
	if err != nil {
		t.Fatalf("Symbols: %v", err)
	}
	if !symRes.Success || len(symRes.Symbols) != 1 || symRes.Symbols[0].Name != "DoWork" {
		t.Errorf("Symbols result = %+v", symRes)
	}

	statusRes, err := cli.WorkspaceStatus(t.Context(), engine.StatusRequest{Workspace: "/repo"})
	if err != nil {
		t.Fatalf("WorkspaceStatus: %v", err)
	}
	if !statusRes.Success || !statusRes.Daemon || len(statusRes.Servers) != 1 {
		t.Errorf("WorkspaceStatus result = %+v, want Daemon=true", statusRes)
	}
}

func TestAuthHostValidationErrorsAndBodyLimit(t *testing.T) {
	t.Parallel()

	const token = "super-secret-focus-token"
	be := newFakeBackend()
	be.definitionFn = func(context.Context, engine.LocationRequest) (*engine.LocationsResult, error) {
		return nil, ferr.New(ferr.CodeSymbolNotFound, "missing symbol")
	}
	be.hoverFn = func(context.Context, engine.LocationRequest) (*engine.HoverResult, error) {
		panic("sensitive panic secret")
	}

	srv, err := New(Options{
		Backend:      be,
		Version:      "1.0.0",
		Listen:       "127.0.0.1:0",
		AuthToken:    token,
		AllowedHosts: []string{"focus.internal"},
		Logger:       discardLogger(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(t.Context()) }()
	t.Cleanup(func() {
		_ = srv.Shutdown(context.Background())
		<-serveErr
	})

	baseURL := "http://" + srv.TCPAddr()

	// 1. GET /healthz succeeds without token.
	unauthCli, err := NewClient(ClientOptions{BaseURL: baseURL, Logger: discardLogger()})
	if err != nil {
		t.Fatalf("NewClient unauth: %v", err)
	}
	t.Cleanup(unauthCli.Close)
	if _, err := unauthCli.Health(t.Context()); err != nil {
		t.Fatalf("GET /healthz should be exempt from bearer auth, got %v", err)
	}

	// 2. Missing bearer token fails with UNAUTHORIZED.
	if _, err := unauthCli.WorkspaceStatus(t.Context(), engine.StatusRequest{}); err == nil {
		t.Fatal("expected UNAUTHORIZED error without token")
	} else if code, ok := ferr.CodeOf(err); !ok || code != ferr.CodeUnauthorized {
		t.Errorf("error = %v, want UNAUTHORIZED", err)
	}

	// 3. Wrong bearer token fails with UNAUTHORIZED and WWW-Authenticate header.
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, baseURL+statusPath, bytes.NewReader([]byte(`{}`)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer wrong-token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("wrong token request: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("WWW-Authenticate") != "Bearer" {
		t.Errorf("status=%d WWW-Authenticate=%q, want 401 Bearer", resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
	}

	// 4. DNS rebinding Host header rejected with 403 FORBIDDEN_HOST.
	evilReq, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, baseURL+healthzPath, nil)
	evilReq.Host = "evil.attacker.test:4243"
	evilResp, err := http.DefaultClient.Do(evilReq)
	if err != nil {
		t.Fatalf("evil host request: %v", err)
	}
	var evilErr ErrorResponse
	_ = json.NewDecoder(evilResp.Body).Decode(&evilErr)
	_ = evilResp.Body.Close()
	if evilResp.StatusCode != http.StatusForbidden || evilErr.Code != forbiddenHostCode {
		t.Errorf("evil host status=%d body=%+v, want 403 FORBIDDEN_HOST", evilResp.StatusCode, evilErr)
	}

	// 5. Explicitly allowed Host passes.
	allowedReq, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, baseURL+healthzPath, nil)
	allowedReq.Host = "focus.internal:4243"
	allowedResp, err := http.DefaultClient.Do(allowedReq)
	if err != nil {
		t.Fatalf("allowed host request: %v", err)
	}
	_ = allowedResp.Body.Close()
	if allowedResp.StatusCode != http.StatusOK {
		t.Errorf("allowed host status = %d, want 200", allowedResp.StatusCode)
	}

	// 6. Valid bearer token preserves typed ferr errors and sanitizes panics.
	authCli, err := NewClient(ClientOptions{BaseURL: baseURL, AuthToken: token, Logger: discardLogger()})
	if err != nil {
		t.Fatalf("NewClient auth: %v", err)
	}
	t.Cleanup(authCli.Close)

	_, err = authCli.Definition(t.Context(), engine.LocationRequest{File: "a.go", Line: 1, Symbol: "Missing"})
	if code, ok := ferr.CodeOf(err); !ok || code != ferr.CodeSymbolNotFound {
		t.Errorf("Definition error = %v, want SYMBOL_NOT_FOUND", err)
	}

	_, err = authCli.Hover(t.Context(), engine.LocationRequest{File: "a.go", Line: 1, Symbol: "Panic"})
	if code, ok := ferr.CodeOf(err); !ok || code != ferr.CodeInternal {
		t.Errorf("Hover panic error = %v, want INTERNAL_ERROR", err)
	}
	if err != nil && strings.Contains(err.Error(), "sensitive") {
		t.Errorf("panic error leaked internal detail: %v", err)
	}

	// 7. Oversized POST body rejected with 413 BODY_TOO_LARGE.
	var huge bytes.Buffer
	huge.WriteString(`{"workspace":"`)
	huge.Write(bytes.Repeat([]byte("a"), int(maxBodyBytes)+128))
	huge.WriteString(`"}`)
	hugeReq, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, baseURL+diagnosticsPath, bytes.NewReader(huge.Bytes()))
	hugeReq.Header.Set("Content-Type", "application/json")
	hugeReq.Header.Set("Authorization", "Bearer "+token)
	hugeResp, err := http.DefaultClient.Do(hugeReq)
	if err != nil {
		t.Fatalf("huge request: %v", err)
	}
	var hugeErr ErrorResponse
	_ = json.NewDecoder(hugeResp.Body).Decode(&hugeErr)
	_ = hugeResp.Body.Close()
	if hugeResp.StatusCode != http.StatusRequestEntityTooLarge || hugeErr.Code != bodyTooLargeCode {
		t.Errorf("huge status=%d body=%+v, want 413 BODY_TOO_LARGE", hugeResp.StatusCode, hugeErr)
	}
}

func TestSecurityOriginCSRFHeadersAndInputSanitization(t *testing.T) {
	t.Parallel()

	srv, err := New(Options{
		Backend:      newFakeBackend(),
		Version:      "sec-test",
		Listen:       "127.0.0.1:0",
		AllowedHosts: []string{"focus.internal"},
		Logger:       discardLogger(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(t.Context()) }()
	t.Cleanup(func() {
		_ = srv.Shutdown(context.Background())
		<-serveErr
	})

	baseURL := "http://" + srv.TCPAddr()

	t.Run("cross-origin Origin header rejected with 403 on /v1/* and /mcp", func(t *testing.T) {
		for _, tc := range []struct {
			path   string
			origin string
		}{
			{statusPath, "https://evil.example"},
			{mcpPath, "https://evil.example"},
			{statusPath, "null"},
			{mcpPath, "javascript://127.0.0.1"},
		} {
			req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, baseURL+tc.path, bytes.NewReader([]byte(`{}`)))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Origin", tc.origin)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("POST %s Origin=%q: %v", tc.path, tc.origin, err)
			}
			var body ErrorResponse
			_ = json.NewDecoder(resp.Body).Decode(&body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusForbidden || body.Code != forbiddenHostCode {
				t.Errorf("POST %s Origin=%q status=%d body=%+v, want 403 %s", tc.path, tc.origin, resp.StatusCode, body, forbiddenHostCode)
			}
		}

		// Allowed loopback and configured origins pass and carry security response headers.
		for _, origin := range []string{"http://127.0.0.1:4243", "https://focus.internal:4243"} {
			req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, baseURL+healthzPath, nil)
			req.Header.Set("Origin", origin)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("GET /healthz Origin=%q: %v", origin, err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Errorf("GET /healthz Origin=%q status=%d, want 200", origin, resp.StatusCode)
			}
			if got := resp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
				t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
			}
			if got := resp.Header.Get("Cross-Origin-Resource-Policy"); got != "same-origin" {
				t.Errorf("Cross-Origin-Resource-Policy = %q, want same-origin", got)
			}
		}
	})

	t.Run("POST /v1/shutdown without application/json Content-Type rejected with 415", func(t *testing.T) {
		for _, ct := range []string{"", "text/plain", "application/x-www-form-urlencoded"} {
			req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, baseURL+shutdownPath, nil)
			if ct != "" {
				req.Header.Set("Content-Type", ct)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("POST /v1/shutdown CT=%q: %v", ct, err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusUnsupportedMediaType {
				t.Errorf("POST /v1/shutdown CT=%q status=%d, want 415", ct, resp.StatusCode)
			}
		}
		// Daemon must still be alive after rejected shutdown attempts.
		healthReq, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, baseURL+healthzPath, nil)
		healthResp, err := http.DefaultClient.Do(healthReq)
		if err != nil {
			t.Fatalf("healthz after rejected shutdown: %v", err)
		}
		_ = healthResp.Body.Close()
		if healthResp.StatusCode != http.StatusOK {
			t.Fatalf("healthz status = %d, want 200", healthResp.StatusCode)
		}
	})

	t.Run("unknown-field errors sanitize huge and unsafe field names", func(t *testing.T) {
		cases := []struct {
			name string
			body string
			want string
		}{
			{"safe short field", `{"bogus":1}`, "unknown field bogus"},
			{"huge field name", `{"` + strings.Repeat("a", 5000) + `":1}`, "unknown field"},
			{"unsafe chars field", `{"bad field!":1}`, "unknown field"},
		}
		for _, tc := range cases {
			req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, baseURL+diagnosticsPath, strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("%s request: %v", tc.name, err)
			}
			var body ErrorResponse
			_ = json.NewDecoder(resp.Body).Decode(&body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest || body.Code != string(ferr.CodeInvalidRequest) || body.Error != tc.want {
				t.Errorf("%s: status=%d body=%+v, want 400 INVALID_REQUEST %q", tc.name, resp.StatusCode, body, tc.want)
			}
		}
	})

	t.Run("huge timeoutMs does not overflow to negative duration", func(t *testing.T) {
		ctx, cancel := withOptionalDeadline(t.Context(), math.MaxInt)
		defer cancel()
		deadline, ok := ctx.Deadline()
		if !ok {
			t.Fatal("withOptionalDeadline(math.MaxInt) did not set a deadline")
		}
		rem := time.Until(deadline)
		if rem <= 0 || rem > maxRequestDeadline {
			t.Errorf("remaining deadline = %s, want (0, %s]", rem, maxRequestDeadline)
		}
		if ctx.Err() != nil {
			t.Errorf("ctx.Err() = %v, want nil (overflow would expire immediately)", ctx.Err())
		}
	})

	t.Run("client refuses redirects", func(t *testing.T) {
		redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, baseURL+healthzPath, http.StatusFound)
		}))
		t.Cleanup(redir.Close)

		cli, err := NewClient(ClientOptions{BaseURL: redir.URL, Logger: discardLogger()})
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		t.Cleanup(cli.Close)
		if _, err := cli.Health(t.Context()); err == nil {
			t.Fatal("expected error on 302 redirect response, got nil")
		}
	})
}

func TestIdleTimeoutAutoShutdown(t *testing.T) {
	t.Parallel()

	inFlightStarted := make(chan struct{})
	releaseInFlight := make(chan struct{})

	be := newFakeBackend()
	be.diagnosticsFn = func(context.Context, engine.DiagnosticsRequest) (*engine.DiagnosticsResult, error) {
		close(inFlightStarted)
		<-releaseInFlight
		return &engine.DiagnosticsResult{Success: true, Status: engine.StatusClean, Mode: "all"}, nil
	}

	srv, err := New(Options{
		Backend:     be,
		Version:     "idle-test",
		Listen:      "127.0.0.1:0",
		IdleTimeout: 60 * time.Millisecond,
		Logger:      discardLogger(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(t.Context()) }()

	cli, err := NewClient(ClientOptions{BaseURL: "http://" + srv.TCPAddr(), Logger: discardLogger()})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(cli.Close)

	// Start an in-flight request that lasts longer than IdleTimeout; server must NOT exit while active.
	reqDone := make(chan error, 1)
	go func() {
		_, callErr := cli.Diagnostics(t.Context(), engine.DiagnosticsRequest{})
		reqDone <- callErr
	}()

	<-inFlightStarted
	if got := srv.act.idleFor(); got != 0 {
		t.Fatalf("idleFor() while request in flight = %s, want 0", got)
	}
	holdTimer := time.NewTimer(100 * time.Millisecond)
	defer holdTimer.Stop()
	select {
	case err := <-serveErr:
		t.Fatalf("server exited while request was in flight: %v", err)
	case <-holdTimer.C:
	}

	close(releaseInFlight)
	if err := <-reqDone; err != nil {
		t.Fatalf("in-flight Diagnostics failed: %v", err)
	}

	// Now that no requests are in flight (even with keep-alive idle connection open), idle timeout fires.
	select {
	case err := <-serveErr:
		if err != nil {
			t.Fatalf("Serve after idle timeout returned %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		_ = srv.Shutdown(context.Background())
		t.Fatal("server did not shut down after IdleTimeout elapsed")
	}
}

func TestShutdownBeforeServeAndUnreachableClient(t *testing.T) {
	t.Parallel()

	srv, err := New(Options{
		Backend: newFakeBackend(),
		Listen:  "127.0.0.1:0",
		Logger:  discardLogger(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	addr := srv.TCPAddr()

	if err := srv.Shutdown(t.Context()); err != nil {
		t.Fatalf("Shutdown before Serve: %v", err)
	}
	// Second Shutdown is a no-op.
	if err := srv.Shutdown(t.Context()); err != nil {
		t.Fatalf("second Shutdown: %v", err)
	}
	if err := srv.Serve(t.Context()); !errors.Is(err, ErrServerClosed) {
		t.Errorf("Serve after Shutdown = %v, want ErrServerClosed", err)
	}

	cli, err := NewClient(ClientOptions{BaseURL: "http://" + addr, Logger: discardLogger()})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(cli.Close)

	_, err = cli.Health(t.Context())
	if !errors.Is(err, ErrDaemonUnreachable) {
		t.Errorf("Health on closed daemon = %v, want ErrDaemonUnreachable", err)
	}
	fe, ok := errors.AsType[*ferr.Error](err)
	if !ok || fe.Code != ferr.CodeDaemonUnavailable {
		t.Errorf("error = %v, want *ferr.Error(DAEMON_UNAVAILABLE)", err)
	} else if fe.Message != "daemon unreachable" || fe.Err == nil {
		t.Errorf("ferr.Error Message=%q Err=%v, want sanitized message with wrapped cause", fe.Message, fe.Err)
	}

	// Shutdown with an already-canceled context after Serve has exited must still return nil.
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if err := srv.Shutdown(canceled); err != nil {
		t.Errorf("Shutdown(canceledCtx) after already stopped = %v, want nil", err)
	}
}
