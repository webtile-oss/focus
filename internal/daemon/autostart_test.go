package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/webtile-oss/focus/internal/brand"
)

func TestAcquireLockAndCreateLockFile(t *testing.T) {
	t.Parallel()

	lockPath := filepath.Join(t.TempDir(), "run", "daemon.lock")
	release, err := AcquireLock(lockPath)
	if err != nil {
		t.Fatalf("AcquireLock: %v", err)
	}
	if _, err := AcquireLock(lockPath); !errors.Is(err, ErrLocked) {
		t.Fatalf("second AcquireLock err = %v, want ErrLocked", err)
	}
	if err := release(); err != nil {
		t.Fatalf("release: %v", err)
	}

	release2, err := AcquireLock(lockPath)
	if err != nil {
		t.Fatalf("AcquireLock after release: %v", err)
	}
	if err := release2(); err != nil {
		t.Fatalf("release2: %v", err)
	}

	// Exercise the non-flock fallback helper directly as well.
	exclPath := filepath.Join(t.TempDir(), "excl.lock")
	relExcl, err := createLockFile(exclPath)
	if err != nil {
		t.Fatalf("createLockFile: %v", err)
	}
	if _, err := createLockFile(exclPath); !errors.Is(err, ErrLocked) {
		t.Fatalf("second createLockFile err = %v, want ErrLocked", err)
	}
	if err := relExcl(); err != nil {
		t.Fatalf("relExcl: %v", err)
	}
}

func TestEnsureRunningUnixWithFakeSpawn(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix sockets are not served on Windows")
	}
	t.Parallel()

	dir := shortSocketDir(t)
	sock := filepath.Join(dir, "d.sock")
	logPath := filepath.Join(dir, "daemon.log")

	var spawnCount atomic.Int32
	var gotArgs []string
	var srv *Server
	serveErr := make(chan error, 1)
	testCtx := t.Context()

	spawn := func(_ context.Context, _ string, args []string, _ []string, _ string) error {
		spawnCount.Add(1)
		gotArgs = append([]string(nil), args...)
		var err error
		srv, err = New(Options{
			Backend:    newFakeBackend(),
			Version:    "3.0.0",
			SocketPath: sock,
			Listen:     "off",
			Logger:     discardLogger(),
		})
		if err != nil {
			return err
		}
		go func() { serveErr <- srv.Serve(testCtx) }()
		return nil
	}
	t.Cleanup(func() {
		if srv != nil {
			_ = srv.Shutdown(context.Background())
			<-serveErr
		}
	})

	ep, err := EnsureRunning(t.Context(), EnsureOptions{
		SocketPath:  sock,
		Exe:         "/fake/webtile-focus",
		Version:     "3.0.0",
		LogPath:     logPath,
		WaitTimeout: 2 * time.Second,
		Spawn:       spawn,
		Logger:      discardLogger(),
	})
	if err != nil {
		t.Fatalf("EnsureRunning first call: %v", err)
	}
	if !ep.Started || ep.SocketPath != sock || ep.BaseURL != "" || ep.Version != "3.0.0" {
		t.Errorf("first Endpoint = %+v", ep)
	}
	if spawnCount.Load() != 1 {
		t.Errorf("spawnCount = %d, want 1", spawnCount.Load())
	}
	wantArgs := []string{"daemon", "run", "--auto-started", "--socket", sock, "--listen", "off"}
	if !slices.Equal(gotArgs, wantArgs) {
		t.Errorf("spawn args = %v, want %v", gotArgs, wantArgs)
	}

	// Second call finds live daemon and does not spawn again.
	ep2, err := EnsureRunning(t.Context(), EnsureOptions{
		SocketPath:  sock,
		Exe:         "/fake/webtile-focus",
		Version:     "3.1.0", // version mismatch only logs a warning
		LogPath:     logPath,
		WaitTimeout: 2 * time.Second,
		Spawn:       spawn,
		Logger:      discardLogger(),
	})
	if err != nil {
		t.Fatalf("EnsureRunning second call: %v", err)
	}
	if ep2.Started || ep2.Version != "3.0.0" {
		t.Errorf("second Endpoint = %+v, want Started=false Version=3.0.0", ep2)
	}
	if spawnCount.Load() != 1 {
		t.Errorf("spawnCount after reuse = %d, want 1", spawnCount.Load())
	}

	// Connect Client via NewClientFromEndpoint and verify request succeeds.
	cli, err := NewClientFromEndpoint(ep2, "", discardLogger())
	if err != nil {
		t.Fatalf("NewClientFromEndpoint: %v", err)
	}
	t.Cleanup(cli.Close)
	h, err := cli.Health(t.Context())
	if err != nil || !h.OK {
		t.Fatalf("Health via ensured endpoint: %+v, err=%v", h, err)
	}
}

func TestEnsureRunningTCPWithFakeSpawnAndPeerLockWait(t *testing.T) {
	t.Parallel()

	// Keep an ephemeral TCP listener bound throughout the test (no close-and-rebind TOCTOU).
	// It answers 503 until the peer signals readiness after EnsureRunning enters awaitDaemon.
	var ready atomic.Bool
	probed := make(chan struct{}, 8)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != healthzPath {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if !ready.Load() {
			select {
			case probed <- struct{}{}:
			default:
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(HealthResponse{
			OK:      true,
			Service: brand.BinaryName,
			Version: "4.0.0",
		})
	}))
	t.Cleanup(ts.Close)
	addr := ts.Listener.Addr().String()

	dir := t.TempDir()
	lockPath := filepath.Join(dir, "run", "daemon.lock")
	logPath := filepath.Join(dir, "daemon.log")

	// Hold the lock as if another process is starting the daemon.
	release, err := AcquireLock(lockPath)
	if err != nil {
		t.Fatalf("AcquireLock peer: %v", err)
	}

	peerDone := make(chan struct{})
	go func() {
		defer close(peerDone)
		// Wait for initial probe (pre-lock) and first awaitDaemon probe (post-ErrLocked).
		<-probed
		<-probed
		ready.Store(true)
		_ = release()
	}()
	t.Cleanup(func() { <-peerDone })

	spawnCalled := false
	ep, err := EnsureRunning(t.Context(), EnsureOptions{
		ListenAddr:  addr,
		LockPath:    lockPath,
		LogPath:     logPath,
		Exe:         "/fake/webtile-focus",
		WaitTimeout: 2 * time.Second,
		Spawn: func(context.Context, string, []string, []string, string) error {
			spawnCalled = true
			return nil
		},
		Logger: discardLogger(),
	})
	if err != nil {
		t.Fatalf("EnsureRunning peer wait: %v", err)
	}
	if spawnCalled {
		t.Error("Spawn should not have been called while peer held lock")
	}
	if ep.Started || ep.BaseURL != "http://"+addr || ep.Version != "4.0.0" {
		t.Errorf("Endpoint = %+v", ep)
	}
}

func TestEnsureRunningRefusesNonLoopbackAndTimesOutWithLogPath(t *testing.T) {
	t.Parallel()

	if _, err := EnsureRunning(t.Context(), EnsureOptions{
		ListenAddr: "0.0.0.0:4243",
		Logger:     discardLogger(),
	}); err == nil {
		t.Fatal("expected error for non-loopback ListenAddr")
	}

	dir := t.TempDir()
	logPath := filepath.Join(dir, "logs", "daemon.log")
	lockPath := filepath.Join(dir, "run", "daemon.lock")

	// Keep a loopback listener bound that never reports healthy (avoids ephemeral-port TOCTOU).
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(ts.Close)

	_, err := EnsureRunning(t.Context(), EnsureOptions{
		ListenAddr:  ts.Listener.Addr().String(),
		LockPath:    lockPath,
		LogPath:     logPath,
		Exe:         "/fake/webtile-focus",
		WaitTimeout: 120 * time.Millisecond,
		Spawn:       func(context.Context, string, []string, []string, string) error { return nil },
		Logger:      discardLogger(),
	})
	if err == nil || !strings.Contains(err.Error(), logPath) {
		t.Fatalf("timeout error = %v, want error naming logPath %q", err, logPath)
	}
}

func TestEnsureRunningFailsFastOnChildExit(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CACHE_HOME", dir)

	logPath := filepath.Join(dir, "logs", "daemon.log")
	lockPath := filepath.Join(dir, "run", "daemon.lock")

	// Keep a loopback listener bound that always returns 503 so probes fail without port TOCTOU.
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(ts.Close)

	start := time.Now()
	_, err := EnsureRunning(t.Context(), EnsureOptions{
		ListenAddr:  ts.Listener.Addr().String(),
		LockPath:    lockPath,
		LogPath:     logPath,
		Exe:         os.Args[0],
		BaseArgs:    []string{"-nonexistent-focus-test-flag"},
		WaitTimeout: 5 * time.Second,
		Logger:      discardLogger(),
	})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected error when spawned child exits immediately")
	}
	if !strings.Contains(err.Error(), logPath) {
		t.Errorf("error = %v, want mention of logPath %q", err, logPath)
	}
	if !strings.Contains(err.Error(), "exited during startup") {
		t.Errorf("error = %v, want mention of exited during startup", err)
	}
	if elapsed >= 2*time.Second {
		t.Errorf("EnsureRunning took %s after fast child crash, want fast failure well under WaitTimeout", elapsed)
	}
}

func TestOpenDaemonLogTruncatesAndResolveDaemonWorkDir(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	logPath := filepath.Join(dir, "logs", "daemon.log")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	oversized := bytes.Repeat([]byte("x"), maxDaemonLogBytes+64)
	if err := os.WriteFile(logPath, oversized, 0o600); err != nil {
		t.Fatalf("write oversized log: %v", err)
	}

	f, err := openDaemonLog(logPath)
	if err != nil {
		t.Fatalf("openDaemonLog: %v", err)
	}
	_, _ = f.WriteString("fresh\n")
	_ = f.Close()

	data, err := os.ReadFile(logPath) //nolint:gosec // G304: test reads log file inside t.TempDir().
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	if string(data) != "fresh\n" {
		t.Errorf("log after truncation = %q, want %q", string(data), "fresh\n")
	}

	cacheDir := filepath.Join(t.TempDir(), "cache")
	homeDir := t.TempDir()
	got := resolveDaemonWorkDir(
		func() (string, error) { return cacheDir, nil },
		func() (string, error) { return homeDir, nil },
	)
	if want := filepath.Join(cacheDir, "webtile", "focus"); got != want {
		t.Errorf("resolveDaemonWorkDir = %q, want %q", got, want)
	}
	gotFallback := resolveDaemonWorkDir(
		func() (string, error) { return "relative/not-abs", nil },
		func() (string, error) { return homeDir, nil },
	)
	if gotFallback != homeDir {
		t.Errorf("resolveDaemonWorkDir fallback = %q, want %q", gotFallback, homeDir)
	}
}
