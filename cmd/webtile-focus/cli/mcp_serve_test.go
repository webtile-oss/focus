package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/webtile-oss/focus/internal/brand"
	"github.com/webtile-oss/focus/internal/config"
	"github.com/webtile-oss/focus/internal/daemon"
	"github.com/webtile-oss/focus/internal/engine"
	"github.com/webtile-oss/focus/internal/selfupdate"
	"github.com/webtile-oss/focus/internal/version"
)

func TestMCPStandaloneStdioEndToEnd(t *testing.T) {
	ws := t.TempDir()
	fb := &fakeBackend{
		statusRes: &engine.StatusResult{
			Success:            true,
			Workspace:          ws,
			Trusted:            true,
			Daemon:             false,
			Version:            version.Version,
			Servers:            []engine.ServerInfo{{Language: "go", Name: "gopls", State: "available"}},
			AvailableLanguages: []string{"go"},
		},
	}
	withFakeBackend(t, fb)

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	var stderr bytes.Buffer

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	done := make(chan int, 1)
	go func() {
		done <- executeMCP(ctx, []string{"--standalone", "--log-level", "debug"}, func(string) string { return "" }, inR, outW, &stderr)
		_ = outW.Close()
	}()

	reader := bufio.NewReader(outR)
	send := func(msg map[string]any) {
		t.Helper()
		b, err := json.Marshal(msg)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := inW.Write(append(b, '\n')); err != nil {
			t.Fatalf("write rpc frame: %v", err)
		}
	}
	recv := func() map[string]any {
		t.Helper()
		line, err := reader.ReadBytes('\n')
		if err != nil {
			t.Fatalf("read rpc frame: %v (stderr=%s)", err, stderr.String())
		}
		var doc map[string]any
		if err := json.Unmarshal(bytes.TrimSpace(line), &doc); err != nil {
			t.Fatalf("stdout contained non-JSON-RPC line %q: %v", string(line), err)
		}
		return doc
	}

	// 1. initialize
	send(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params": map[string]any{
			"protocolVersion": "2025-03-26",
			"capabilities":    map[string]any{},
			"clientInfo":      map[string]any{"name": "test-client", "version": "1.0"},
		},
	})
	initResp := recv()
	result, ok := initResp["result"].(map[string]any)
	if !ok {
		t.Fatalf("initialize missing result: %+v", initResp)
	}
	serverInfo, _ := result["serverInfo"].(map[string]any)
	if serverInfo["name"] != brand.MCPServerName() || serverInfo["title"] != brand.MCPServerTitle() {
		t.Errorf("serverInfo = %+v, want name=%q title=%q", serverInfo, brand.MCPServerName(), brand.MCPServerTitle())
	}

	// 2. initialized notification
	send(map[string]any{
		"jsonrpc": "2.0",
		"method":  "notifications/initialized",
	})

	// 3. tools/list -> verify all 6 tools
	send(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/list",
	})
	listResp := recv()
	listResult, _ := listResp["result"].(map[string]any)
	rawTools, _ := listResult["tools"].([]any)
	var toolNames []string
	for _, item := range rawTools {
		if tm, ok := item.(map[string]any); ok {
			if name, ok := tm["name"].(string); ok {
				toolNames = append(toolNames, name)
			}
		}
	}
	slices.Sort(toolNames)
	wantTools := []string{"definition", "diagnostics", "hover", "references", "symbols", "workspace_status"}
	if !slices.Equal(toolNames, wantTools) {
		t.Fatalf("tools/list = %v, want %v", toolNames, wantTools)
	}

	// 4. tools/call workspace_status
	send(map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "workspace_status",
			"arguments": map[string]any{"workspace": ws},
		},
	})
	callResp := recv()
	callRes, _ := callResp["result"].(map[string]any)
	if isErr, _ := callRes["isError"].(bool); isErr {
		t.Fatalf("workspace_status returned isError: %+v", callRes)
	}
	content, _ := callRes["content"].([]any)
	if len(content) != 1 {
		t.Fatalf("content len = %d, want 1", len(content))
	}
	firstItem, _ := content[0].(map[string]any)
	text, _ := firstItem["text"].(string)
	var statusDoc engine.StatusResult
	if err := json.Unmarshal([]byte(text), &statusDoc); err != nil {
		t.Fatalf("decode workspace_status envelope: %v (%q)", err, text)
	}
	if !statusDoc.Success || statusDoc.Workspace != ws || !statusDoc.Trusted {
		t.Fatalf("unexpected workspace_status envelope: %+v", statusDoc)
	}

	// Close stdin to end stdio session cleanly.
	_ = inW.Close()
	code := <-done
	if code != exitOK {
		t.Fatalf("executeMCP exited %d, want 0 (stderr=%s)", code, stderr.String())
	}
	if !fb.closed {
		t.Error("expected standalone backend to be closed on MCP exit")
	}
}

func TestMCPNotifierAttachesOneShotNoticeWithoutNetwork(t *testing.T) {
	configDir, cacheDir := isolatePaths(t)
	origVersion := version.Version
	version.Version = "v0.1.0"
	t.Cleanup(func() { version.Version = origVersion })

	// Enable update check and seed a fresh cached release so Notifier makes ZERO network calls.
	if err := selfupdate.Write(selfupdate.SettingPathIn(configDir), true); err != nil {
		t.Fatal(err)
	}
	if err := selfupdate.WriteCache(selfupdate.CachePathIn(cacheDir), selfupdate.Cache{
		CheckedAt: time.Now().UTC(),
		Latest:    "v0.2.0",
		URL:       "https://github.com/" + brand.Repo + "/releases/tag/v0.2.0",
	}); err != nil {
		t.Fatal(err)
	}

	fb := &fakeBackend{
		statusRes: &engine.StatusResult{Success: true, Workspace: t.TempDir()},
	}
	origLocal := newLocalBackend
	newLocalBackend = func(_ config.Config, _ *slog.Logger, _ bool) (engine.Backend, func() error, error) {
		return fb, fb.Close, nil
	}
	t.Cleanup(func() { newLocalBackend = origLocal })

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	var stderr bytes.Buffer

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	done := make(chan int, 1)
	go func() {
		done <- executeMCP(ctx, []string{"--standalone"}, func(string) string { return "" }, inR, outW, &stderr)
		_ = outW.Close()
	}()

	reader := bufio.NewReader(outR)
	send := func(msg map[string]any) {
		t.Helper()
		b, err := json.Marshal(msg)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := inW.Write(append(b, '\n')); err != nil {
			t.Fatalf("write rpc: %v", err)
		}
	}
	recv := func() map[string]any {
		t.Helper()
		line, err := reader.ReadBytes('\n')
		if err != nil {
			t.Fatalf("read rpc: %v", err)
		}
		var doc map[string]any
		if err := json.Unmarshal(bytes.TrimSpace(line), &doc); err != nil {
			t.Fatalf("decode rpc: %v", err)
		}
		return doc
	}

	send(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params": map[string]any{
			"protocolVersion": "2025-03-26",
			"capabilities":    map[string]any{},
			"clientInfo":      map[string]any{"name": "test", "version": "1"},
		},
	})
	initResp := recv()
	initResult, ok := initResp["result"].(map[string]any)
	if !ok {
		t.Fatalf("initialize missing result object: %+v", initResp)
	}
	instr, ok := initResult["instructions"].(string)
	if !ok {
		t.Fatalf("initialize missing instructions string: %+v", initResult)
	}
	if !strings.Contains(instr, "An update to webtile-focus is available") || !strings.Contains(instr, "Webtile Focus") {
		t.Errorf("instructions = %q, want both Focus default instructions and update notice", instr)
	}

	send(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})

	// First tool call should carry the one-shot update notice as a second text content item.
	send(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params":  map[string]any{"name": "workspace_status", "arguments": map[string]any{}},
	})
	call1 := recv()
	call1Res, ok := call1["result"].(map[string]any)
	if !ok {
		t.Fatalf("first tool call missing result object: %+v", call1)
	}
	items1, ok := call1Res["content"].([]any)
	if !ok {
		t.Fatalf("first tool call missing content array: %+v", call1Res)
	}
	if len(items1) != 2 {
		t.Fatalf("first tool call content len = %d, want 2 (envelope + notice)", len(items1))
	}
	noticeItem, ok := items1[1].(map[string]any)
	if !ok {
		t.Fatalf("notice content item is not an object: %+v", items1[1])
	}
	noticeText, ok := noticeItem["text"].(string)
	if !ok {
		t.Fatalf("notice content item missing text string: %+v", noticeItem)
	}
	if !strings.Contains(noticeText, "An update to webtile-focus is available with bug fixes and new features.") {
		t.Errorf("unexpected notice text: %q", noticeText)
	}

	// Second tool call within mcpserver.NoticeRepeat must NOT repeat the notice.
	send(map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/call",
		"params":  map[string]any{"name": "workspace_status", "arguments": map[string]any{}},
	})
	call2 := recv()
	call2Res, ok := call2["result"].(map[string]any)
	if !ok {
		t.Fatalf("second tool call missing result object: %+v", call2)
	}
	items2, ok := call2Res["content"].([]any)
	if !ok {
		t.Fatalf("second tool call missing content array: %+v", call2Res)
	}
	if len(items2) != 1 {
		t.Fatalf("second tool call content len = %d, want 1", len(items2))
	}

	_ = inW.Close()
	if code := <-done; code != exitOK {
		t.Fatalf("executeMCP exited %d, want 0", code)
	}
}

func TestServeStatusStopUnixSocketRoundtrip(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix domain sockets are not served on Windows")
	}

	ws := t.TempDir()
	fb := &fakeBackend{
		statusRes: &engine.StatusResult{
			Success:            true,
			Workspace:          ws,
			Trusted:            true,
			Version:            version.Version,
			Servers:            []engine.ServerInfo{{Language: "go", Name: "gopls", State: "running"}},
			AvailableLanguages: []string{"go"},
		},
		diagRes: &engine.DiagnosticsResult{
			Success:     true,
			Workspace:   ws,
			Status:      engine.StatusClean,
			Mode:        "delta",
			Diagnostics: []engine.Diagnostic{},
			Servers:     []engine.ServerCheckStatus{{Language: "go", Server: "gopls", Status: engine.StatusClean}},
		},
	}
	withFakeBackend(t, fb)

	sockPath := filepath.Join(shortSocketDir(t), "d.sock")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	ready := make(chan string, 1)
	serveDone := make(chan int, 1)
	var serveStderr bytes.Buffer
	go func() {
		serveDone <- executeServe(
			ctx,
			[]string{"--socket", sockPath, "--listen", "off", "--log-level", "warn"},
			func(string) string { return "" },
			&serveStderr,
			func(_, unixPath string) { ready <- unixPath },
		)
	}()

	select {
	case gotSock := <-ready:
		if gotSock != sockPath {
			t.Fatalf("listening socket = %q, want %q", gotSock, sockPath)
		}
	case code := <-serveDone:
		t.Fatalf("serve exited early with %d: %s", code, serveStderr.String())
	case <-ctx.Done():
		t.Fatalf("timed out waiting for serve to listen")
	}

	// 1. status --json over temp Unix socket.
	var out, errBuf bytes.Buffer
	if code := executeStatus(ctx, []string{"--socket", sockPath, "--workspace", ws, "--json"}, func(string) string { return "" }, &out, &errBuf); code != exitOK {
		t.Fatalf("status --json = %d (%s)", code, errBuf.String())
	}
	var st statusJSON
	if err := json.Unmarshal(out.Bytes(), &st); err != nil {
		t.Fatalf("decode status json: %v (%s)", err, out.String())
	}
	if !st.DaemonRunning || !st.Daemon || st.Health == nil || !st.Health.OK {
		t.Fatalf("unexpected status response: %+v", st)
	}
	if st.Endpoint != sockPath {
		t.Errorf("endpoint = %q, want %q", st.Endpoint, sockPath)
	}

	// 1b. daemon status alias over temp Unix socket.
	out.Reset()
	errBuf.Reset()
	if code := Execute([]string{"daemon", "status", "--socket", sockPath, "--workspace", ws}, nil, &out, &errBuf); code != exitOK {
		t.Fatalf("daemon status = %d (%s)", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "daemon: running") {
		t.Errorf("daemon status output = %q, want 'daemon: running'", out.String())
	}

	// 2. diagnostics via daemon Unix socket.
	out.Reset()
	errBuf.Reset()
	if code := executeDiagnostics(ctx, []string{"--socket", sockPath, "--workspace", ws, "--json"}, func(string) string { return "" }, &out, &errBuf); code != exitOK {
		t.Fatalf("diagnostics via daemon = %d (%s)", code, errBuf.String())
	}
	var dr engine.DiagnosticsResult
	if err := json.Unmarshal(out.Bytes(), &dr); err != nil {
		t.Fatalf("decode diagnostics json: %v", err)
	}
	if dr.Status != engine.StatusClean {
		t.Errorf("diagnostics status = %q, want clean", dr.Status)
	}

	// 3. stop via temp Unix socket cleanly shuts down serve.
	out.Reset()
	errBuf.Reset()
	if code := executeStop(ctx, []string{"--socket", sockPath}, func(string) string { return "" }, &out, &errBuf); code != exitOK {
		t.Fatalf("stop = %d (%s)", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "daemon stopped") {
		t.Errorf("stop output = %q, want 'daemon stopped'", out.String())
	}

	select {
	case code := <-serveDone:
		if code != exitOK {
			t.Fatalf("serve exited %d after stop, want 0 (%s)", code, serveStderr.String())
		}
	case <-ctx.Done():
		t.Fatalf("timed out waiting for serve to exit after stop")
	}

	// 4. Second stop via daemon stop alias when daemon is not running exits 0 cleanly.
	out.Reset()
	errBuf.Reset()
	if code := Execute([]string{"daemon", "stop", "--socket", sockPath}, nil, &out, &errBuf); code != exitOK {
		t.Fatalf("second stop = %d, want 0 (%s)", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "not running") {
		t.Errorf("second stop output = %q, want 'not running'", out.String())
	}
}

func TestServeTCPAuthAndRejectsUnauthenticatedNonLoopback(t *testing.T) {
	ws := t.TempDir()
	fb := &fakeBackend{
		statusRes: &engine.StatusResult{Success: true, Workspace: ws},
	}
	withFakeBackend(t, fb)

	// Non-loopback without auth token must exitUsage (2).
	var errBuf bytes.Buffer
	if code := executeServe(t.Context(), []string{"--listen", "0.0.0.0:4243"}, func(string) string { return "" }, &errBuf, nil); code != exitUsage {
		t.Fatalf("non-loopback serve without token = %d, want %d (%s)", code, exitUsage, errBuf.String())
	}

	// Ephemeral loopback TCP with Bearer token + status + stop roundtrip.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	ready := make(chan string, 1)
	serveDone := make(chan int, 1)
	errBuf.Reset()
	go func() {
		serveDone <- executeServe(
			ctx,
			[]string{"--listen", "127.0.0.1:0", "--auth-token", "secret-token", "--log-level", "warn"},
			func(string) string { return "" },
			&errBuf,
			func(tcpAddr, _ string) { ready <- tcpAddr },
		)
	}()

	var addr string
	select {
	case addr = <-ready:
	case code := <-serveDone:
		t.Fatalf("tcp serve exited early with %d: %s", code, errBuf.String())
	case <-ctx.Done():
		t.Fatal("timed out waiting for tcp serve")
	}

	var out, stopErr bytes.Buffer
	if code := executeStatus(ctx, []string{"--tcp", "--listen", addr, "--auth-token", "secret-token", "--workspace", ws}, func(string) string { return "" }, &out, &stopErr); code != exitOK {
		t.Fatalf("tcp status = %d (%s)", code, stopErr.String())
	}
	if !strings.Contains(out.String(), "daemon: running") {
		t.Errorf("tcp status output = %q", out.String())
	}

	out.Reset()
	stopErr.Reset()
	if code := executeStop(ctx, []string{"--tcp", "--listen", addr, "--auth-token", "secret-token"}, func(string) string { return "" }, &out, &stopErr); code != exitOK {
		t.Fatalf("tcp stop = %d (%s)", code, stopErr.String())
	}
	if code := <-serveDone; code != exitOK {
		t.Fatalf("tcp serve exited %d after stop, want 0 (%s)", code, errBuf.String())
	}
}

func TestDaemonBackendCloseSafetyAndReconnectSingleflight(t *testing.T) {
	newStatusServer := func(t *testing.T, label string) *httptest.Server {
		t.Helper()
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/status" {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(&engine.StatusResult{
					Success:   true,
					Workspace: label,
					Daemon:    true,
				})
				return
			}
			http.NotFound(w, r)
		}))
	}

	t.Run("post-Close calls return ErrDaemonUnreachable without panic", func(t *testing.T) {
		srv := newStatusServer(t, "live")
		defer srv.Close()
		c, err := daemon.NewClient(daemon.ClientOptions{BaseURL: srv.URL})
		if err != nil {
			t.Fatal(err)
		}
		var restarts atomic.Int32
		b := newDaemonBackend(c, func(_ context.Context) (*daemon.Client, error) {
			restarts.Add(1)
			return daemon.NewClient(daemon.ClientOptions{BaseURL: srv.URL})
		})
		if err := b.Close(); err != nil {
			t.Fatal(err)
		}

		// Concurrent calls after Close must never panic or invoke restart.
		var wg sync.WaitGroup
		for range 12 {
			wg.Go(func() {
				_, callErr := b.WorkspaceStatus(t.Context(), engine.StatusRequest{})
				if !errors.Is(callErr, daemon.ErrDaemonUnreachable) {
					t.Errorf("post-Close WorkspaceStatus err = %v, want ErrDaemonUnreachable", callErr)
				}
			})
		}
		wg.Wait()
		if restarts.Load() != 0 {
			t.Fatalf("post-Close triggered %d restarts, want 0", restarts.Load())
		}
	})

	t.Run("Close during in-flight restart does not block and closes fresh client", func(t *testing.T) {
		deadSrv := newStatusServer(t, "dead")
		deadURL := deadSrv.URL
		deadSrv.Close()

		liveSrv := newStatusServer(t, "live")
		defer liveSrv.Close()

		deadClient, err := daemon.NewClient(daemon.ClientOptions{BaseURL: deadURL})
		if err != nil {
			t.Fatal(err)
		}

		restartEntered := make(chan struct{})
		releaseRestart := make(chan struct{})
		b := newDaemonBackend(deadClient, func(_ context.Context) (*daemon.Client, error) {
			close(restartEntered)
			<-releaseRestart
			return daemon.NewClient(daemon.ClientOptions{BaseURL: liveSrv.URL})
		})

		callDone := make(chan error, 1)
		go func() {
			_, callErr := b.WorkspaceStatus(t.Context(), engine.StatusRequest{})
			callDone <- callErr
		}()

		<-restartEntered
		// Close must acquire b.mu immediately even though restart is blocked.
		closeDone := make(chan struct{})
		go func() {
			_ = b.Close()
			close(closeDone)
		}()
		select {
		case <-closeDone:
		case <-time.After(2 * time.Second):
			t.Fatal("Close blocked while restart was in-flight (mutex held across restart)")
		}

		close(releaseRestart)
		callErr := <-callDone
		if !errors.Is(callErr, daemon.ErrDaemonUnreachable) {
			t.Fatalf("in-flight call after Close err = %v, want ErrDaemonUnreachable", callErr)
		}
		if cur, curErr := b.current(); cur != nil || !errors.Is(curErr, daemon.ErrDaemonUnreachable) {
			t.Fatalf("backend retained client after Close: cur=%v err=%v", cur, curErr)
		}
	})

	t.Run("concurrent ErrDaemonUnreachable deduplicates restart via singleflight", func(t *testing.T) {
		deadSrv := newStatusServer(t, "dead")
		deadURL := deadSrv.URL
		deadSrv.Close()

		liveSrv := newStatusServer(t, "restarted")
		defer liveSrv.Close()

		deadClient, err := daemon.NewClient(daemon.ClientOptions{BaseURL: deadURL})
		if err != nil {
			t.Fatal(err)
		}

		var restarts atomic.Int32
		restartEntered := make(chan struct{})
		releaseRestart := make(chan struct{})
		b := newDaemonBackend(deadClient, func(_ context.Context) (*daemon.Client, error) {
			if restarts.Add(1) == 1 {
				close(restartEntered)
			}
			<-releaseRestart
			return daemon.NewClient(daemon.ClientOptions{BaseURL: liveSrv.URL})
		})
		defer func() { _ = b.Close() }()

		const workers = 16
		var wg sync.WaitGroup
		results := make(chan string, workers)
		errs := make(chan error, workers)

		for range workers {
			wg.Go(func() {
				res, callErr := b.WorkspaceStatus(t.Context(), engine.StatusRequest{})
				if callErr != nil {
					errs <- callErr
					return
				}
				results <- res.Workspace
			})
		}

		<-restartEntered

		// Also verify a waiter whose context cancels unblocks immediately while restart is in-flight.
		waitCtx, cancelWait := context.WithCancel(t.Context())
		cancelWait()
		if _, cancelErr := b.replace(waitCtx, deadClient); !errors.Is(cancelErr, context.Canceled) {
			t.Fatalf("canceled waiter err = %v, want context.Canceled", cancelErr)
		}

		close(releaseRestart)
		wg.Wait()
		close(results)
		close(errs)

		for callErr := range errs {
			t.Errorf("concurrent WorkspaceStatus failed: %v", callErr)
		}
		count := 0
		for ws := range results {
			count++
			if ws != "restarted" {
				t.Errorf("Workspace = %q, want restarted", ws)
			}
		}
		if count != workers {
			t.Fatalf("succeeded calls = %d, want %d", count, workers)
		}
		if got := restarts.Load(); got != 1 {
			t.Fatalf("restart called %d times across %d concurrent callers, want 1", got, workers)
		}
	})
}
