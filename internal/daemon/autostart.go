package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/webtile-oss/focus/internal/brand"
	"github.com/webtile-oss/focus/internal/config"
)

const (
	defaultAutoListen  = config.DefaultListenAddr
	defaultWaitTimeout = 2 * time.Second
	probeTimeout       = 500 * time.Millisecond
	startPollInterval  = 25 * time.Millisecond
	maxDaemonLogBytes  = 1 << 20
	probeBodyBytes     = 4 << 10

	unixHost     = brand.BinaryName
	lockFileName = "daemon.lock"
	logFileName  = "daemon.log"
)

// EnsureOptions configures EnsureRunning.
type EnsureOptions struct {
	// SocketPath is the Unix domain socket of the daemon. Empty uses TCP only; ignored on Windows.
	SocketPath string
	// ListenAddr is the loopback TCP address (host:port) used when SocketPath is empty. Defaults to
	// config.DefaultListenAddr ("127.0.0.1:4243"). Non-loopback addresses are refused.
	ListenAddr string
	// AuthToken is sent as a Bearer token on probes when non-empty.
	AuthToken string
	// Exe is the binary to spawn. Empty defaults to os.Executable().
	Exe string
	// BaseArgs overrides the initial daemon subcommand arguments. Empty defaults to
	// []string{"daemon", "run", "--auto-started"}.
	BaseArgs []string
	// ExtraArgs are appended after the socket/listen flags on the spawned command.
	ExtraArgs []string
	// Env holds "NAME=value" entries appended to the spawned daemon's environment so secrets stay
	// off the process command line.
	Env []string
	// LockPath is the lock file serializing concurrent starts. Empty uses daemon.lock next to
	// SocketPath, or <user cache>/webtile/focus/run/daemon.lock for TCP-only starts.
	LockPath string
	// Version is the caller binary's version. Mismatches with a running daemon are logged as warnings
	// without restarting the daemon.
	Version string
	// WaitTimeout bounds waiting for the daemon to answer /healthz. Defaults to 2 seconds.
	WaitTimeout time.Duration
	// LogPath receives stdout/stderr of the spawned daemon. Empty defaults to
	// <user cache>/webtile/focus/daemon.log.
	LogPath string
	// Spawn overrides detached process spawning (used in tests). Nil uses startDetached.
	Spawn func(ctx context.Context, exe string, args []string, env []string, logPath string) error
	// Logger receives structured start and version-mismatch logs. Defaults to slog.Default().
	Logger *slog.Logger
}

// Endpoint describes a running daemon reachable via either SocketPath or BaseURL.
type Endpoint struct {
	SocketPath string
	BaseURL    string
	Version    string
	Started    bool
}

// EnsureRunning returns the Endpoint of a live webtile-focus daemon, spawning one detached if none
// answers GET /healthz. Concurrent starts are serialized with AcquireLock so only one process
// spawns the daemon while peers wait for it to become healthy.
func EnsureRunning(ctx context.Context, opts EnsureOptions) (Endpoint, error) {
	opts = opts.withDefaults()
	if opts.SocketPath != "" {
		if err := CheckSocketPath(opts.SocketPath); err != nil {
			return Endpoint{}, fmt.Errorf("daemon: %w", err)
		}
	}
	loopback, err := IsLoopback(opts.ListenAddr)
	if err != nil {
		return Endpoint{}, err
	}
	if !loopback {
		return Endpoint{}, fmt.Errorf("daemon: refusing to auto-start a daemon for a non-loopback address %s", opts.ListenAddr)
	}

	target := opts.target()
	if version, ok := probeEndpoint(ctx, target, opts.AuthToken); ok {
		return opts.ready(target, version), nil
	}

	lockPath, err := opts.lockPath()
	if err != nil {
		return Endpoint{}, err
	}
	logPath, err := opts.logPath()
	if err != nil {
		return Endpoint{}, err
	}

	release, err := AcquireLock(lockPath)
	if errors.Is(err, ErrLocked) {
		opts.Logger.Info("another process is starting the daemon; waiting for it", "lock", lockPath)
		return opts.awaitDaemon(ctx, target, logPath, nil)
	}
	if err != nil {
		return Endpoint{}, err
	}
	defer func() {
		if relErr := release(); relErr != nil {
			opts.Logger.Warn("release daemon lock", "path", lockPath, "error", relErr)
		}
	}()

	if version, ok := probeEndpoint(ctx, target, opts.AuthToken); ok {
		return opts.ready(target, version), nil
	}

	exe, err := opts.executable()
	if err != nil {
		return Endpoint{}, err
	}
	opts.Logger.Info("starting the "+brand.BinaryName+" daemon", "exe", exe, "log", logPath)
	var exitCh <-chan error
	if opts.Spawn != nil {
		if err := opts.Spawn(ctx, exe, opts.spawnArgs(), opts.Env, logPath); err != nil {
			return Endpoint{}, fmt.Errorf("daemon: start %s: %w", exe, err)
		}
	} else {
		exitCh, err = startDetached(ctx, exe, opts.spawnArgs(), opts.Env, logPath)
		if err != nil {
			return Endpoint{}, err
		}
	}
	ep, err := opts.awaitDaemon(ctx, target, logPath, exitCh)
	if err != nil {
		return Endpoint{}, err
	}
	ep.Started = true
	return ep, nil
}

func (o EnsureOptions) withDefaults() EnsureOptions {
	o.SocketPath = usableSocketPath(o.SocketPath)
	if o.ListenAddr == "" {
		o.ListenAddr = defaultAutoListen
	}
	if o.WaitTimeout == 0 {
		o.WaitTimeout = defaultWaitTimeout
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	return o
}

func (o EnsureOptions) target() Endpoint {
	if o.SocketPath != "" {
		return Endpoint{SocketPath: o.SocketPath}
	}
	return Endpoint{BaseURL: "http://" + o.ListenAddr}
}

func (o EnsureOptions) lockPath() (string, error) {
	switch {
	case o.LockPath != "":
		return o.LockPath, nil
	case o.SocketPath != "":
		return filepath.Join(filepath.Dir(o.SocketPath), lockFileName), nil
	default:
		return cacheFile("run", lockFileName)
	}
}

func (o EnsureOptions) logPath() (string, error) {
	if o.LogPath != "" {
		return o.LogPath, nil
	}
	return cacheFile(logFileName)
}

func (o EnsureOptions) executable() (string, error) {
	if o.Exe != "" {
		return o.Exe, nil
	}
	exe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("daemon: find %s executable: %w", brand.BinaryName, err)
	}
	return exe, nil
}

func (o EnsureOptions) spawnArgs() []string {
	var args []string
	if len(o.BaseArgs) > 0 {
		args = append(args, o.BaseArgs...)
	} else {
		args = []string{"daemon", "run", "--auto-started"}
	}
	if o.SocketPath != "" {
		args = append(args, "--socket", o.SocketPath, "--listen", listenOff)
	} else {
		args = append(args, "--listen", o.ListenAddr)
	}
	return append(args, o.ExtraArgs...)
}

func (o EnsureOptions) ready(ep Endpoint, version string) Endpoint {
	if o.Version != "" && version != "" && version != o.Version {
		o.Logger.Warn("running daemon has a different version; leaving it running",
			"daemon_version", version, "binary_version", o.Version)
	}
	ep.Version = version
	return ep
}

func (o EnsureOptions) awaitDaemon(ctx context.Context, target Endpoint, logPath string, exitCh <-chan error) (Endpoint, error) {
	client, tr := newProbeClient(target)
	defer tr.CloseIdleConnections()

	deadline := time.NewTimer(o.WaitTimeout)
	defer deadline.Stop()
	ticker := time.NewTicker(startPollInterval)
	defer ticker.Stop()
	for {
		if version, ok := probeEndpointWithClient(ctx, client, target, o.AuthToken); ok {
			return o.ready(target, version), nil
		}
		select {
		case <-ctx.Done():
			return Endpoint{}, fmt.Errorf("daemon: wait for daemon: %w", ctx.Err())
		case waitErr := <-exitCh:
			if version, ok := probeEndpointWithClient(ctx, client, target, o.AuthToken); ok {
				return o.ready(target, version), nil
			}
			if waitErr != nil {
				return Endpoint{}, fmt.Errorf("daemon: exited during startup (%w); see daemon log %s, or run %q to serve standalone",
					waitErr, logPath, brand.BinaryName+" mcp --standalone")
			}
			return Endpoint{}, fmt.Errorf("daemon: exited unexpectedly during startup; see daemon log %s, or run %q to serve standalone",
				logPath, brand.BinaryName+" mcp --standalone")
		case <-deadline.C:
			return Endpoint{}, fmt.Errorf("daemon: not answering within %s; see daemon log %s, or run %q to serve standalone",
				o.WaitTimeout, logPath, brand.BinaryName+" mcp --standalone")
		case <-ticker.C:
		}
	}
}

func newProbeClient(ep Endpoint) (*http.Client, *http.Transport) {
	tr := &http.Transport{DisableKeepAlives: true}
	if path := ep.SocketPath; path != "" {
		tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", path)
		}
	}
	return &http.Client{
		Transport:     tr,
		CheckRedirect: noRedirect,
	}, tr
}

func probeEndpoint(ctx context.Context, ep Endpoint, token string) (string, bool) {
	client, tr := newProbeClient(ep)
	defer tr.CloseIdleConnections()
	return probeEndpointWithClient(ctx, client, ep, token)
}

func probeEndpointWithClient(ctx context.Context, client *http.Client, ep Endpoint, token string) (string, bool) {
	probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, ep.requestURL(healthzPath), nil)
	if err != nil {
		return "", false
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", false
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", false
	}
	var answer HealthResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, probeBodyBytes)).Decode(&answer); err != nil {
		return "", false
	}
	if !answer.OK || (answer.Service != "" && answer.Service != brand.BinaryName) {
		return "", false
	}
	return answer.Version, true
}

func (e Endpoint) requestURL(path string) string {
	if e.SocketPath != "" {
		return "http://" + unixHost + path
	}
	return e.BaseURL + path
}

func cacheFile(elem ...string) (string, error) {
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("daemon: find user cache directory: %w", err)
	}
	return brand.DirPath(cache, elem...), nil
}

func startDetached(ctx context.Context, exe string, args []string, env []string, logPath string) (<-chan error, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	logFile, err := openDaemonLog(logPath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = logFile.Close() }()

	workDir := daemonWorkDir()
	if workDir != "" && exe != "" && !filepath.IsAbs(exe) && filepath.Base(exe) != exe {
		if abs, absErr := filepath.Abs(exe); absErr == nil {
			exe = abs
		}
	}

	cmd := daemonCommand(exe, args, env, workDir)
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.SysProcAttr = detachedAttrs()
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("daemon: start %s: %w", exe, err)
	}
	exitCh := make(chan error, 1)
	go func() { exitCh <- cmd.Wait() }()
	return exitCh, nil
}

func daemonCommand(exe string, args, env []string, dir string) *exec.Cmd {
	cmd := exec.Command(exe, args...) //nolint:gosec,noctx // G204: exe/args are constructed by EnsureRunning; detached daemon intentionally outlives caller ctx.
	cmd.Dir = dir
	cacheTmp := ""
	if dir, err := cacheFile("tmp"); err == nil {
		if ensureErr := ensurePrivateDir(dir); ensureErr == nil {
			cacheTmp = dir
		}
	}
	if merged := daemonSpawnEnv(os.Environ(), env, cacheTmp); merged != nil {
		cmd.Env = merged
	}
	return cmd
}

// daemonSpawnEnv builds the environment for an auto-started daemon. When invoked inside a sandboxed
// Pi bwrap session (PI_DISK_TMP_ACTIVE=1 or PI_SESSION_TMP_ROOT set), it scrubs Pi's ephemeral
// per-session temp variables and redirects TMPDIR/GOTMPDIR to cacheTmp so the shared daemon and its
// language servers never write into or get trapped inside a dying session temp mount.
func daemonSpawnEnv(base, extra []string, cacheTmp string) []string {
	piSandboxed := false
	for _, entry := range base {
		k, v, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if (k == "PI_DISK_TMP_ACTIVE" && strings.TrimSpace(v) == "1") ||
			(k == "PI_SESSION_TMP_ROOT" && strings.TrimSpace(v) != "") {
			piSandboxed = true
			break
		}
	}
	if !piSandboxed {
		if len(extra) == 0 {
			return nil
		}
		return append(append([]string(nil), base...), extra...)
	}
	out := make([]string, 0, len(base)+len(extra)+2)
	for _, entry := range base {
		k, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		switch k {
		case "PI_DISK_TMP_ACTIVE", "PI_SESSION_TMP_ROOT", "PI_TEMP_BASE", "PI_SUBAGENTS_TEMP_ROOT":
			continue
		case "TMPDIR", "GOTMPDIR":
			if cacheTmp != "" {
				continue
			}
		}
		out = append(out, entry)
	}
	if cacheTmp != "" {
		out = append(out, "TMPDIR="+cacheTmp, "GOTMPDIR="+cacheTmp)
	}
	return append(out, extra...)
}

func daemonWorkDir() string {
	return resolveDaemonWorkDir(os.UserCacheDir, os.UserHomeDir)
}

func resolveDaemonWorkDir(userCacheDir, userHomeDir func() (string, error)) string {
	if cache, err := userCacheDir(); err == nil && filepath.IsAbs(cache) {
		dir := brand.DirPath(cache)
		if err := os.MkdirAll(dir, 0o700); err == nil {
			return dir
		}
	}
	if home, err := userHomeDir(); err == nil && filepath.IsAbs(home) {
		if info, err := os.Stat(home); err == nil && info.IsDir() {
			return home
		}
	}
	return ""
}

func openDaemonLog(path string) (*os.File, error) {
	if err := ensurePrivateDir(filepath.Dir(path)); err != nil {
		return nil, err
	}
	if info, err := os.Stat(path); err == nil && info.Size() > maxDaemonLogBytes {
		if err := os.Truncate(path, 0); err != nil {
			return nil, fmt.Errorf("daemon: truncate log %s: %w", path, err)
		}
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600) //nolint:gosec // G304: log path is configured by the daemon caller.
	if err != nil {
		return nil, fmt.Errorf("daemon: open log %s: %w", path, err)
	}
	return f, nil
}
