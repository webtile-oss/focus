package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/webtile-oss/focus/internal/config"
	"github.com/webtile-oss/focus/internal/daemon"
	"github.com/webtile-oss/focus/internal/engine"
	"github.com/webtile-oss/focus/internal/engine/workspace"
	"github.com/webtile-oss/focus/internal/version"
)

// remoteProbeTimeout bounds startup/status probes against a daemon endpoint. Tests may shorten it.
var remoteProbeTimeout = 5 * time.Second

// daemonSpawn overrides detached daemon spawning in EnsureRunning. Nil uses daemon's default startDetached.
var daemonSpawn func(ctx context.Context, exe string, args []string, env []string, logPath string) error

// newLocalBackend constructs an in-process engine.Backend and its cleanup function. Tests may override it.
var newLocalBackend = func(cfg config.Config, logger *slog.Logger, daemonMode bool) (engine.Backend, func() error, error) {
	mgr, err := workspace.NewManager(workspace.Options{
		Config:     cfg,
		Logger:     logger,
		DaemonMode: daemonMode,
	})
	if err != nil {
		return nil, nil, err
	}
	return mgr, mgr.Close, nil
}

// connectBackend returns an engine.Backend and cleanup function for standalone or shared-daemon execution.
func connectBackend(
	ctx context.Context,
	settings daemonClientSettings,
	cfg config.Config,
	rtFlags []*flag.Flag,
	logger *slog.Logger,
) (engine.Backend, func() error, error) {
	if settings.standalone {
		return newLocalBackend(cfg, logger, false)
	}
	return connectDaemonBackend(ctx, settings, rtFlags, logger)
}

// connectDaemonBackend connects to or auto-starts a local daemon, or probes a remote authenticated daemon.
func connectDaemonBackend(
	ctx context.Context,
	s daemonClientSettings,
	rtFlags []*flag.Flag,
	logger *slog.Logger,
) (engine.Backend, func() error, error) {
	sock := s.socketPath()
	if sock == "" {
		ep, err := s.resolveRemoteEndpoint()
		if err != nil {
			return nil, nil, err
		}
		if !ep.loopback || ep.isURL {
			b, err := connectRemoteDaemon(ctx, s, logger)
			if err != nil {
				return nil, nil, err
			}
			return b, b.Close, nil
		}
	}

	opts := daemon.EnsureOptions{
		SocketPath: sock,
		ListenAddr: s.listen,
		AuthToken:  s.authToken,
		BaseArgs:   []string{"serve", "--auto-started"},
		ExtraArgs:  runtimeArgs(rtFlags),
		Env:        s.daemonEnv(),
		Version:    version.Version,
		Spawn:      daemonSpawn,
		Logger:     logger,
	}
	first, err := ensureDaemonClient(ctx, opts, rtFlags)
	if err != nil {
		return nil, nil, err
	}
	b := newDaemonBackend(first, func(ctx context.Context) (*daemon.Client, error) {
		return ensureDaemonClient(ctx, opts, rtFlags)
	})
	return b, b.Close, nil
}

// connectRemoteDaemon probes an already-running remote or explicit-URL daemon without auto-starting it.
func connectRemoteDaemon(ctx context.Context, s daemonClientSettings, logger *slog.Logger) (*daemonBackend, error) {
	ep, err := s.resolveRemoteEndpoint()
	if err != nil {
		return nil, err
	}
	remote, err := daemon.NewClient(daemon.ClientOptions{
		BaseURL:   ep.baseURL,
		AuthToken: s.authToken,
		Logger:    logger,
	})
	if err != nil {
		return nil, err
	}
	probeCtx, cancel := context.WithTimeout(ctx, remoteProbeTimeout)
	defer cancel()
	if _, err := remote.Health(probeCtx); err != nil {
		remote.Close()
		return nil, fmt.Errorf("daemon at %s: %w", ep.display, err)
	}
	return newDaemonBackend(remote, nil), nil
}

// ensureDaemonClient runs daemon.EnsureRunning and returns a configured *daemon.Client.
func ensureDaemonClient(ctx context.Context, opts daemon.EnsureOptions, rtFlags []*flag.Flag) (*daemon.Client, error) {
	ep, err := daemon.EnsureRunning(ctx, opts)
	if err != nil {
		return nil, err
	}
	c, err := daemon.NewClientFromEndpoint(ep, opts.AuthToken, opts.Logger)
	if err != nil {
		return nil, err
	}
	if !ep.Started && len(rtFlags) > 0 && opts.Logger != nil {
		opts.Logger.Warn("a daemon is already running; runtime flags will not take effect until it restarts",
			"flags", flagNames(rtFlags))
	}
	if !ep.Started && opts.SocketPath == "" && opts.AuthToken != "" && opts.Logger != nil {
		opts.Logger.Warn("a daemon is already running and this command did not start it, so its TCP listener may not require --auth-token",
			"flag", flagAuthToken)
	}
	return c, nil
}

// probeDaemonDirect checks whether a daemon is already answering on the configured endpoint without
// starting one. On success, the caller owns and must Close the returned Client.
func probeDaemonDirect(
	ctx context.Context,
	s daemonClientSettings,
	logger *slog.Logger,
) (*daemon.Client, *daemon.HealthResponse, string, error) {
	sock := s.socketPath()
	if sock != "" {
		c, h, err := tryDaemonClient(ctx, daemon.ClientOptions{
			SocketPath: sock,
			Logger:     logger,
		})
		if err == nil {
			return c, h, sock, nil
		}
		// Only fall back to default loopback TCP when the caller did not pin a specific socket path.
		if !errors.Is(err, daemon.ErrDaemonUnreachable) || s.socketExplicit || s.tcp || strings.EqualFold(s.listen, "off") {
			return nil, nil, sock, err
		}
	}

	if s.daemonURL == "" && strings.EqualFold(s.listen, "off") {
		return nil, nil, sock, daemon.ErrDaemonUnreachable
	}
	ep, err := s.resolveRemoteEndpoint()
	if err != nil {
		return nil, nil, s.listen, err
	}
	c, h, err := tryDaemonClient(ctx, daemon.ClientOptions{
		BaseURL:   ep.baseURL,
		AuthToken: s.authToken,
		Logger:    logger,
	})
	if err != nil {
		if sock != "" && errors.Is(err, daemon.ErrDaemonUnreachable) && !s.tcp && !s.listenExplicit && s.daemonURL == "" {
			return nil, nil, sock, err
		}
		return nil, nil, ep.display, err
	}
	return c, h, ep.display, nil
}

func tryDaemonClient(ctx context.Context, opts daemon.ClientOptions) (*daemon.Client, *daemon.HealthResponse, error) {
	c, err := daemon.NewClient(opts)
	if err != nil {
		return nil, nil, err
	}
	probeCtx, cancel := context.WithTimeout(ctx, remoteProbeTimeout)
	defer cancel()
	health, err := c.Health(probeCtx)
	if err != nil {
		c.Close()
		return nil, nil, err
	}
	return c, health, nil
}

// restartFlight deduplicates concurrent daemon reconnect attempts without holding daemonBackend.mu
// across network or process-spawning work.
type restartFlight struct {
	done   chan struct{}
	client *daemon.Client
	err    error
}

// daemonBackend wraps *daemon.Client and transparently restarts a local daemon once if an idle
// daemon shut down between calls.
type daemonBackend struct {
	mu         sync.Mutex
	client     *daemon.Client
	closed     bool
	restarting *restartFlight
	restart    func(ctx context.Context) (*daemon.Client, error)
}

var _ engine.Backend = (*daemonBackend)(nil)

func newDaemonBackend(first *daemon.Client, restart func(ctx context.Context) (*daemon.Client, error)) *daemonBackend {
	return &daemonBackend{client: first, restart: restart}
}

func (b *daemonBackend) current() (*daemon.Client, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed || b.client == nil {
		return nil, daemon.ErrDaemonUnreachable
	}
	return b.client, nil
}

func (b *daemonBackend) replace(ctx context.Context, stale *daemon.Client) (*daemon.Client, error) {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil, daemon.ErrDaemonUnreachable
	}
	if b.client != stale {
		c := b.client
		b.mu.Unlock()
		if c == nil {
			return nil, daemon.ErrDaemonUnreachable
		}
		return c, nil
	}
	if b.restarting != nil {
		flight := b.restarting
		b.mu.Unlock()
		select {
		case <-flight.done:
			if flight.err != nil {
				return nil, flight.err
			}
			b.mu.Lock()
			if b.closed || b.client == nil {
				b.mu.Unlock()
				return nil, daemon.ErrDaemonUnreachable
			}
			c := b.client
			b.mu.Unlock()
			return c, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	flight := &restartFlight{done: make(chan struct{})}
	b.restarting = flight
	b.mu.Unlock()

	fresh, err := func() (c *daemon.Client, rerr error) {
		defer func() {
			if p := recover(); p != nil {
				b.mu.Lock()
				b.restarting = nil
				flight.err = daemon.ErrDaemonUnreachable
				b.mu.Unlock()
				close(flight.done)
				panic(p)
			}
		}()
		return b.restart(ctx)
	}()

	var toClose *daemon.Client
	b.mu.Lock()
	b.restarting = nil
	switch {
	case b.closed:
		toClose = fresh
		flight.err = daemon.ErrDaemonUnreachable
		b.mu.Unlock()
		close(flight.done)
		if toClose != nil {
			toClose.Close()
		}
		return nil, daemon.ErrDaemonUnreachable
	case err != nil:
		flight.err = err
		b.mu.Unlock()
		close(flight.done)
		return nil, err
	case fresh == nil:
		flight.err = daemon.ErrDaemonUnreachable
		b.mu.Unlock()
		close(flight.done)
		return nil, daemon.ErrDaemonUnreachable
	default:
		toClose = b.client
		b.client = fresh
		flight.client = fresh
		b.mu.Unlock()
		close(flight.done)
		if toClose != nil && toClose != fresh {
			toClose.Close()
		}
		return fresh, nil
	}
}

// Close releases idle HTTP transport connections held by the active daemon client and prevents
// future calls or in-flight reconnects from reviving it.
func (b *daemonBackend) Close() error {
	b.mu.Lock()
	b.closed = true
	c := b.client
	b.client = nil
	b.mu.Unlock()
	if c != nil {
		c.Close()
	}
	return nil
}

func withDaemon[T any](ctx context.Context, b *daemonBackend, op func(*daemon.Client) (T, error)) (T, error) {
	var zero T
	stale, err := b.current()
	if err != nil {
		return zero, err
	}
	out, err := op(stale)
	if !errors.Is(err, daemon.ErrDaemonUnreachable) || b.restart == nil {
		return out, err
	}
	fresh, err := b.replace(ctx, stale)
	if err != nil {
		return zero, err
	}
	return op(fresh)
}

func (b *daemonBackend) Diagnostics(ctx context.Context, req engine.DiagnosticsRequest) (*engine.DiagnosticsResult, error) {
	return withDaemon(ctx, b, func(c *daemon.Client) (*engine.DiagnosticsResult, error) {
		return c.Diagnostics(ctx, req)
	})
}

func (b *daemonBackend) Definition(ctx context.Context, req engine.LocationRequest) (*engine.LocationsResult, error) {
	return withDaemon(ctx, b, func(c *daemon.Client) (*engine.LocationsResult, error) {
		return c.Definition(ctx, req)
	})
}

func (b *daemonBackend) References(ctx context.Context, req engine.ReferencesRequest) (*engine.LocationsResult, error) {
	return withDaemon(ctx, b, func(c *daemon.Client) (*engine.LocationsResult, error) {
		return c.References(ctx, req)
	})
}

func (b *daemonBackend) Hover(ctx context.Context, req engine.LocationRequest) (*engine.HoverResult, error) {
	return withDaemon(ctx, b, func(c *daemon.Client) (*engine.HoverResult, error) {
		return c.Hover(ctx, req)
	})
}

func (b *daemonBackend) Symbols(ctx context.Context, req engine.SymbolsRequest) (*engine.SymbolsResult, error) {
	return withDaemon(ctx, b, func(c *daemon.Client) (*engine.SymbolsResult, error) {
		return c.Symbols(ctx, req)
	})
}

func (b *daemonBackend) WorkspaceStatus(ctx context.Context, req engine.StatusRequest) (*engine.StatusResult, error) {
	return withDaemon(ctx, b, func(c *daemon.Client) (*engine.StatusResult, error) {
		return c.WorkspaceStatus(ctx, req)
	})
}
