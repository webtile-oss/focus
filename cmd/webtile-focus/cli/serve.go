package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/webtile-oss/focus/internal/brand"
	"github.com/webtile-oss/focus/internal/config"
	"github.com/webtile-oss/focus/internal/daemon"
	"github.com/webtile-oss/focus/internal/version"
)

// serveFlagValues holds flags specific to `webtile-focus serve`.
type serveFlagValues struct {
	socket       string
	listen       string
	authToken    string
	allowedHosts csvStringList
	idleTimeout  time.Duration
	autoStarted  bool
}

// bindServeFlags registers daemon server flags on fs.
func bindServeFlags(fs *flag.FlagSet) *serveFlagValues {
	s := &serveFlagValues{}
	fs.StringVar(&s.socket, flagSocket, "", "Unix socket path; empty defaults to $XDG_RUNTIME_DIR/webtile/focus/daemon.sock when --listen is also unset")
	fs.StringVar(&s.listen, flagListen, "", "HTTP TCP listen address (default "+config.DefaultListenAddr+" when --socket is also unset), or off to disable TCP")
	fs.StringVar(&s.authToken, flagAuthToken, "", "Bearer token required on authenticated/non-loopback TCP listeners")
	fs.Var(&s.allowedHosts, flagAllowedHosts, "extra Host header values accepted on the TCP listener (comma-separated or repeatable)")
	fs.DurationVar(&s.idleTimeout, flagIdleTimeout, 0, "shut down daemon after this idle duration (0 disables unless auto-started)")
	fs.BoolVar(&s.autoStarted, flagAutoStarted, false, "internal: set when webtile-focus auto-starts the daemon")
	return s
}

// serveSettings holds resolved daemon server configuration.
type serveSettings struct {
	socket       string
	listen       string
	authToken    string
	allowedHosts []string
	idleTimeout  time.Duration
	autoStarted  bool
}

// resolve applies flag > env > default precedence for serve settings.
func (s *serveFlagValues) resolve(fs *flag.FlagSet, getenv func(string) string) (serveSettings, error) {
	explicit := visitedFlags(fs)
	idleTimeout := s.idleTimeout
	if !explicit[flagIdleTimeout] {
		if raw := strings.TrimSpace(getenv(envDaemonIdle)); raw != "" {
			d, err := time.ParseDuration(raw)
			if err != nil {
				return serveSettings{}, fmt.Errorf("%s: %w", envDaemonIdle, err)
			}
			idleTimeout = d
		}
	}
	if idleTimeout < 0 {
		return serveSettings{}, fmt.Errorf("--%s must be >= 0, got %s", flagIdleTimeout, idleTimeout)
	}
	sock := flagOrEnv(explicit[flagSocket], strings.TrimSpace(s.socket), strings.TrimSpace(getenv(envSocket)), "")
	if sock != "" {
		if err := daemon.CheckSocketPath(sock); err != nil {
			return serveSettings{}, fmt.Errorf("--socket: %w", err)
		}
	}
	return serveSettings{
		socket:       sock,
		listen:       flagOrEnv(explicit[flagListen], strings.TrimSpace(s.listen), strings.TrimSpace(getenv(envListen)), ""),
		authToken:    flagOrEnv(explicit[flagAuthToken], strings.TrimSpace(s.authToken), strings.TrimSpace(getenv(envAuthToken)), ""),
		allowedHosts: []string(s.allowedHosts),
		idleTimeout:  idleTimeout,
		autoStarted:  s.autoStarted,
	}, nil
}

// runServe implements "webtile-focus serve [flags]".
func runServe(args []string, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), serveSignals()...)
	defer stop()
	return executeServe(ctx, args, os.Getenv, stderr, nil)
}

// executeServe runs the local HTTP + Streamable HTTP MCP + Unix socket daemon until ctx is canceled,
// POST /v1/shutdown is called, or idle timeout elapses.
func executeServe(
	ctx context.Context,
	args []string,
	getenv func(string) string,
	stderr io.Writer,
	onListening func(tcpAddr, unixPath string),
) int {
	fs := flag.NewFlagSet(brand.BinaryName+" serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { printServeUsage(stderr, fs) }
	serveFlags := bindServeFlags(fs)
	rtFlags := bindRuntimeFlags(fs)

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitUsage
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "%s: serve takes no positional arguments\n", brand.BinaryName)
		return exitUsage
	}

	cfg, err := rtFlags.resolve(fs, getenv)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		return exitUsage
	}
	settings, err := serveFlags.resolve(fs, getenv)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		return exitUsage
	}

	logger, err := newLogger(stderr, cfg.LogLevel)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		return exitUsage
	}

	backend, closeBackend, err := newLocalBackend(cfg, logger, true)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		return exitFailure
	}
	defer func() { _ = closeBackend() }()

	srv, err := daemon.New(daemon.Options{
		Backend:      backend,
		Version:      version.Version,
		Listen:       settings.listen,
		SocketPath:   settings.socket,
		AuthToken:    settings.authToken,
		AllowedHosts: settings.allowedHosts,
		AutoStarted:  settings.autoStarted,
		IdleTimeout:  settings.idleTimeout,
		Logger:       logger,
		OnListening:  onListening,
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		if _, ok := errors.AsType[*daemon.ConfigError](err); ok {
			return exitUsage
		}
		return exitFailure
	}

	if err := srv.Serve(ctx); err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		return exitFailure
	}
	return exitOK
}

// printServeUsage writes serve usage and visible flags (hiding internal --auto-started) to w.
func printServeUsage(w io.Writer, fs *flag.FlagSet) {
	_, _ = fmt.Fprintln(w, "Usage:")
	_, _ = fmt.Fprintf(w, "  %s serve [flags]\n", brand.BinaryName)
	_, _ = fmt.Fprintln(w)
	_, _ = fmt.Fprintln(w, "Flags:")
	fs.VisitAll(func(f *flag.Flag) {
		if f.Name == flagAutoStarted {
			return
		}
		_, _ = fmt.Fprintf(w, "  --%s\n    \t%s (default %q)\n", f.Name, f.Usage, f.DefValue)
	})
}
