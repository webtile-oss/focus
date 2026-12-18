// Package daemon runs and connects to the shared local webtile-focus daemon so multiple agent
// sessions and subagents reuse one warm language-server pool per user/workspace.
//
// The daemon exposes a REST API (/healthz, /v1/*), a stateless Streamable HTTP MCP endpoint
// (/mcp), Unix domain socket and loopback/authenticated TCP listeners, DNS-rebinding Host
// validation, optional Bearer authentication, file-locked detached autostart, and idle-timeout
// auto-shutdown.
package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/webtile-oss/focus/internal/brand"
	"github.com/webtile-oss/focus/internal/config"
	"github.com/webtile-oss/focus/internal/engine"
	"github.com/webtile-oss/focus/internal/mcpserver"
)

const (
	defaultDrainTimeout = 15 * time.Second
	listenOff           = "off"

	readHeaderTimeout = 10 * time.Second
	serverIdleTimeout = 120 * time.Second
	maxHeaderBytes    = 64 << 10
)

// ErrServerClosed is returned if Serve is called after the Server has already started or been shut down.
var ErrServerClosed = errors.New("daemon: server already started or closed")

// ConfigError reports an invalid daemon configuration (such as a non-loopback listen address
// without an auth token).
type ConfigError struct {
	Message string
}

// Error returns Message.
func (e *ConfigError) Error() string {
	return e.Message
}

// AlreadyRunningError reports that a live daemon already answers on the Unix socket path.
type AlreadyRunningError struct {
	Path string
}

// Error returns a human-readable description naming Path.
func (e *AlreadyRunningError) Error() string {
	return "daemon already running at " + e.Path
}

// Options configures a daemon Server constructed by New.
type Options struct {
	// Backend serves all code-intelligence operations. Required.
	Backend engine.Backend
	// Version is reported by GET /healthz and the mounted /mcp server.
	Version string
	// Listen is the TCP listen address (host:port) or "off" to disable TCP.
	// When both Listen and SocketPath are empty, Listen defaults to config.DefaultListenAddr and
	// SocketPath defaults to DefaultSocketPath(). When only SocketPath is set, TCP is disabled.
	Listen string
	// SocketPath is the Unix domain socket path. Ignored on Windows.
	SocketPath string
	// AuthToken enables Bearer authentication on TCP listeners (except GET /healthz). Mandatory for
	// non-loopback TCP listen addresses (WEBTILE_FOCUS_AUTH_TOKEN). Never logged.
	AuthToken string
	// AllowedHosts lists extra Host header values accepted on TCP listeners in addition to loopback
	// hosts and any explicit non-wildcard listen host.
	AllowedHosts []string
	// AutoStarted marks a daemon launched by EnsureRunning. When true and IdleTimeout is zero,
	// IdleTimeout defaults to config.DefaultDaemonIdleTimeout.
	AutoStarted bool
	// IdleTimeout automatically shuts the daemon down after this duration with zero in-flight
	// requests. Zero disables idle shutdown unless AutoStarted is true.
	IdleTimeout time.Duration
	// DrainTimeout bounds graceful connection draining during shutdown. Defaults to 15 seconds.
	DrainTimeout time.Duration
	// MCPHandler overrides the HTTP handler mounted at /mcp. When nil, New mounts
	// mcpserver.StreamableHTTPHandler(mcpserver.NewServerWithOptions(...)) backed by Backend.
	MCPHandler http.Handler
	// Logger receives structured daemon logs. Defaults to slog.Default().
	Logger *slog.Logger
	// OnListening is called once when Serve begins accepting connections, with the bound TCP
	// address (empty if TCP disabled) and Unix socket path (empty if Unix disabled).
	OnListening func(tcpAddr, unixPath string)
}

// IsLoopback reports whether listen (host:port) refers to a loopback host (127.0.0.0/8, ::1, or
// localhost). Empty host, 0.0.0.0, and :: return false. "off" (case-insensitive) returns true.
func IsLoopback(listen string) (bool, error) {
	if isListenOff(listen) {
		return true, nil
	}
	host, _, err := net.SplitHostPort(listen)
	if err != nil {
		return false, fmt.Errorf("daemon: listen address %q: %w", listen, err)
	}
	if strings.EqualFold(host, "localhost") {
		return true, nil
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false, nil //nolint:nilerr // non-IP hostnames (other than localhost) are treated as non-loopback.
	}
	return addr.Unmap().WithZone("").IsLoopback(), nil
}

type endpoint struct {
	server   *http.Server
	listener net.Listener
}

// Server hosts the shared webtile-focus HTTP/MCP daemon over Unix domain socket and/or TCP.
type Server struct {
	opts        Options
	logger      *slog.Logger
	startedAt   time.Time
	act         *activity
	endpoints   []endpoint
	tcpAddr     string
	unixPath    string
	idleTimeout time.Duration
	drain       time.Duration

	started   atomic.Bool
	stopOnce  sync.Once
	stopCh    chan struct{}
	serveDone chan struct{}
}

// New validates opts, builds the daemon handlers, claims and binds the configured Unix socket
// and/or TCP listeners, and returns a ready Server. Call Serve to accept requests and Shutdown to
// close listeners cleanly.
func New(opts Options) (*Server, error) {
	if opts.Backend == nil {
		return nil, &ConfigError{Message: "daemon: Backend is required"}
	}
	if opts.IdleTimeout < 0 {
		return nil, &ConfigError{Message: fmt.Sprintf("daemon: idle timeout must be >= 0, got %s", opts.IdleTimeout)}
	}
	if opts.DrainTimeout < 0 {
		return nil, &ConfigError{Message: fmt.Sprintf("daemon: drain timeout must be >= 0, got %s", opts.DrainTimeout)}
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}

	listenAddr, rawSocket := resolveListenTargets(opts.Listen, opts.SocketPath)
	loopback, err := IsLoopback(listenAddr)
	if err != nil {
		return nil, &ConfigError{Message: err.Error()}
	}
	if !loopback && opts.AuthToken == "" {
		return nil, &ConfigError{
			Message: fmt.Sprintf("daemon: listen address %s is not loopback; set --auth-token or %s to serve it",
				listenAddr, brand.EnvVar("AUTH_TOKEN")),
		}
	}

	listenTCP := !isListenOff(listenAddr)
	unixPath := ""
	switch {
	case runtime.GOOS == "windows":
		if rawSocket != "" {
			opts.Logger.Warn("unix sockets are not served on Windows; serving TCP only", "socket", rawSocket)
		}
	case rawSocket != "":
		if err := CheckSocketPath(rawSocket); err != nil {
			return nil, &ConfigError{Message: "daemon: " + err.Error()}
		}
		unixPath = rawSocket
	}
	if !listenTCP && unixPath == "" {
		return nil, &ConfigError{Message: "daemon: nothing to listen on: TCP listen is off and no unix socket path is available"}
	}

	mcpHandler := opts.MCPHandler
	if mcpHandler == nil {
		mcpSrv := mcpserver.NewServerWithOptions(opts.Backend, opts.Version, mcpserver.Options{
			Logger: opts.Logger,
		})
		mcpHandler = mcpserver.StreamableHTTPHandler(mcpSrv)
	}

	s := &Server{
		opts:        opts,
		logger:      opts.Logger,
		startedAt:   time.Now(),
		act:         newActivity(),
		drain:       orDefault(opts.DrainTimeout, defaultDrainTimeout),
		idleTimeout: resolveIdleTimeout(opts.AutoStarted, opts.IdleTimeout),
		stopCh:      make(chan struct{}),
		serveDone:   make(chan struct{}),
	}

	if unixPath != "" {
		if err := ensurePrivateDir(filepath.Dir(unixPath)); err != nil {
			return nil, err
		}
		if err := claimSocketPath(unixPath); err != nil {
			return nil, err
		}
	}

	var tcpLn net.Listener
	if listenTCP {
		//nolint:noctx // New binds the listening socket synchronously before Serve(ctx) runs.
		tcpLn, err = net.Listen("tcp", listenAddr)
		if err != nil {
			return nil, fmt.Errorf("daemon: listen on %s: %w", listenAddr, err)
		}
		s.tcpAddr = tcpLn.Addr().String()
	}

	var unixLn net.Listener
	if unixPath != "" {
		unixLn, err = listenUnix(unixPath)
		if err != nil {
			if tcpLn != nil {
				_ = tcpLn.Close()
			}
			return nil, err
		}
		s.unixPath = unixPath
	}

	if tcpLn != nil {
		extraHosts := append([]string(nil), opts.AllowedHosts...)
		if host, _, splitErr := net.SplitHostPort(listenAddr); splitErr == nil {
			if host != "" && host != "0.0.0.0" && host != "::" {
				extraHosts = append(extraHosts, host)
			}
		}
		tcpHandler := newAPIHandler(handlerConfig{
			backend:      opts.Backend,
			version:      opts.Version,
			startedAt:    s.startedAt,
			mcp:          mcpHandler,
			logger:       opts.Logger,
			authToken:    opts.AuthToken,
			requireAuth:  opts.AuthToken != "",
			checkHost:    true,
			allowedHosts: extraHosts,
			onShutdown:   s.requestShutdown,
		})
		s.endpoints = append(s.endpoints, endpoint{
			server:   newHTTPServer(drainUnreadBody(tcpHandler), opts.Logger, s.act),
			listener: tcpLn,
		})
	}

	if unixLn != nil {
		unixHandler := newAPIHandler(handlerConfig{
			backend:    opts.Backend,
			version:    opts.Version,
			startedAt:  s.startedAt,
			mcp:        mcpHandler,
			logger:     opts.Logger,
			onShutdown: s.requestShutdown,
		})
		s.endpoints = append(s.endpoints, endpoint{
			server:   newHTTPServer(unixHandler, opts.Logger, s.act),
			listener: unixLn,
		})
	}

	return s, nil
}

// Addr returns the bound TCP address when TCP is enabled, or the Unix socket path otherwise.
func (s *Server) Addr() string {
	if s.tcpAddr != "" {
		return s.tcpAddr
	}
	return s.unixPath
}

// TCPAddr returns the bound TCP host:port address, or "" when TCP is disabled.
func (s *Server) TCPAddr() string {
	return s.tcpAddr
}

// SocketPath returns the bound Unix domain socket path, or "" when Unix socket is disabled.
func (s *Server) SocketPath() string {
	return s.unixPath
}

// Serve accepts requests on all bound listeners until ctx is canceled, Shutdown or POST /v1/shutdown
// is invoked, IdleTimeout elapses without activity, or a listener fails. It drains in-flight
// requests cleanly before returning nil on normal shutdown.
func (s *Server) Serve(ctx context.Context) error {
	if !s.started.CompareAndSwap(false, true) {
		return ErrServerClosed
	}
	defer close(s.serveDone)

	serveErrs := make(chan error, len(s.endpoints))
	for _, ep := range s.endpoints {
		go func() {
			err := ep.server.Serve(ep.listener)
			if errors.Is(err, http.ErrServerClosed) {
				err = nil
			}
			serveErrs <- err
		}()
	}
	pending := len(s.endpoints)

	s.logger.Info("daemon listening", "tcp", s.tcpAddr, "unix", s.unixPath)
	if s.opts.OnListening != nil {
		s.opts.OnListening(s.tcpAddr, s.unixPath)
	}

	var idleTick <-chan time.Time
	if s.idleTimeout > 0 {
		ticker := time.NewTicker(idleCheckInterval(s.idleTimeout))
		defer ticker.Stop()
		idleTick = ticker.C
	}

	var runErr error
stop:
	for {
		select {
		case <-ctx.Done():
			break stop
		case <-s.stopCh:
			break stop
		case <-idleTick:
			if s.act.idleFor() >= s.idleTimeout {
				s.logger.Info("daemon idle timeout reached; shutting down", "idleTimeout", s.idleTimeout)
				break stop
			}
		case err := <-serveErrs:
			pending--
			if err != nil {
				runErr = fmt.Errorf("daemon: serve: %w", err)
			}
			break stop
		}
	}

	s.logger.Info("daemon shutting down", "drainTimeout", s.drain)
	shutdownErr := shutdownEndpoints(ctx, s.endpoints, s.drain, s.logger)
	for ; pending > 0; pending-- {
		<-serveErrs
	}
	if runErr != nil {
		return runErr
	}
	return shutdownErr
}

// Shutdown requests a graceful shutdown and waits until Serve finishes draining or ctx expires.
// Calling Shutdown before Serve closes all bound listeners directly. Multiple calls are safe.
func (s *Server) Shutdown(ctx context.Context) error {
	s.requestShutdown()
	if s.started.CompareAndSwap(false, true) {
		var closeErr error
		for _, ep := range s.endpoints {
			if err := ep.listener.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
				closeErr = errors.Join(closeErr, err)
			}
		}
		close(s.serveDone)
		return closeErr
	}
	select {
	case <-s.serveDone:
		return nil
	default:
	}
	select {
	case <-s.serveDone:
		return nil
	case <-ctx.Done():
		for _, ep := range s.endpoints {
			_ = ep.server.Close()
		}
		return ctx.Err()
	}
}

func (s *Server) requestShutdown() {
	s.stopOnce.Do(func() {
		close(s.stopCh)
	})
}

func resolveListenTargets(listen, socketPath string) (string, string) {
	if listen == "" && socketPath == "" {
		return config.DefaultListenAddr, DefaultSocketPath()
	}
	if listen == "" {
		return listenOff, socketPath
	}
	return listen, socketPath
}

func resolveIdleTimeout(autoStarted bool, explicit time.Duration) time.Duration {
	if explicit > 0 {
		return explicit
	}
	if autoStarted {
		return config.DefaultDaemonIdleTimeout
	}
	return 0
}

func newHTTPServer(h http.Handler, logger *slog.Logger, act *activity) *http.Server {
	return &http.Server{
		Handler:           act.wrap(h),
		ReadHeaderTimeout: readHeaderTimeout,
		IdleTimeout:       serverIdleTimeout,
		MaxHeaderBytes:    maxHeaderBytes,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
	}
}

func shutdownEndpoints(ctx context.Context, endpoints []endpoint, drain time.Duration, logger *slog.Logger) error {
	drainCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), drain)
	defer cancel()

	results := make(chan error, len(endpoints))
	for _, ep := range endpoints {
		go func() { results <- ep.server.Shutdown(drainCtx) }()
	}

	var shutdownErr error
	forced := false
	for range endpoints {
		err := <-results
		switch {
		case err == nil:
		case errors.Is(err, context.DeadlineExceeded):
			forced = true
		default:
			shutdownErr = errors.Join(shutdownErr, fmt.Errorf("daemon: shutdown: %w", err))
		}
	}
	if forced {
		logger.Warn("daemon drain timeout reached; closing remaining connections", "drainTimeout", drain)
		for _, ep := range endpoints {
			_ = ep.server.Close()
		}
	}
	return shutdownErr
}

func orDefault(value, fallback time.Duration) time.Duration {
	if value == 0 {
		return fallback
	}
	return value
}

func isListenOff(listen string) bool {
	return strings.EqualFold(listen, listenOff)
}

func idleCheckInterval(idleTimeout time.Duration) time.Duration {
	return min(max(idleTimeout/10, 10*time.Millisecond), time.Second)
}
