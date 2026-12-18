package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"sync"

	"github.com/webtile-oss/focus/internal/brand"
	"github.com/webtile-oss/focus/internal/daemon"
	"github.com/webtile-oss/focus/internal/engine"
	"github.com/webtile-oss/focus/internal/ferr"
	"github.com/webtile-oss/focus/internal/mcpserver"
	"github.com/webtile-oss/focus/internal/selfupdate"
	"github.com/webtile-oss/focus/internal/trust"
	"github.com/webtile-oss/focus/internal/version"
)

// releaseCheckPaths locates the update-check setting and cache files. Tests replace it so no test
// reads or writes real user directories.
var releaseCheckPaths = selfupdate.DefaultPaths

// releaseCheckClient returns the GitHub release client used by the optional daily release notifier.
// Tests replace it so no test contacts the network.
var releaseCheckClient = func() *selfupdate.Client {
	return &selfupdate.Client{}
}

// runMCP implements "webtile-focus mcp [flags]". Stdout carries strictly JSON-RPC MCP frames.
func runMCP(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), interruptSignals()...)
	defer stop()
	return executeMCP(ctx, args, os.Getenv, stdin, stdout, stderr)
}

// executeMCP parses flags, connects to the shared local daemon (or starts a local standalone manager),
// wires the optional selfupdate.Notifier, and serves MCP over stdio until EOF or ctx cancellation.
func executeMCP(
	ctx context.Context,
	args []string,
	getenv func(string) string,
	stdin io.Reader,
	stdout, stderr io.Writer,
) int {
	fs := flag.NewFlagSet(brand.BinaryName+" mcp", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { printMCPUsage(stderr, fs) }
	clientFlags := bindDaemonClientFlags(fs, true)
	rtFlags := bindRuntimeFlags(fs)

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitUsage
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "%s: mcp takes no positional arguments\n", brand.BinaryName)
		return exitUsage
	}

	cfg, err := rtFlags.resolve(fs, getenv)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		return exitUsage
	}
	settings := clientFlags.resolve(fs, getenv)
	if err := settings.validate(); err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		return exitUsage
	}

	logger, err := newLogger(stderr, cfg.LogLevel)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		return exitUsage
	}

	notifier := newReleaseNotifier(cfg.UpdateCheck, logger)
	rtExplicit := explicitRuntimeFlags(fs)
	lazy := newLazyBackend(func(callCtx context.Context) (engine.Backend, func() error, error) {
		b, closeFn, err := connectBackend(callCtx, settings, cfg, rtExplicit, logger)
		if errors.Is(err, daemon.ErrRuntimeDirUnusable) {
			_, _ = fmt.Fprintf(stderr, "%s: the shared daemon directory cannot be used (%v); tool calls in this session run in this process instead. Point XDG_RUNTIME_DIR and XDG_CACHE_HOME, or --socket, at a writable private directory to use the shared daemon.\n", brand.BinaryName, err)
			return newLocalBackend(cfg, logger, false)
		}
		return b, closeFn, err
	})
	defer func() { _ = lazy.Close() }()

	return serveMCPStdio(ctx, withLaunchWorkspace(lazy, logger), logger, notifier, stdin, stdout, stderr)
}

// lazyBackend defers connecting to (or auto-starting) the daemon until the first tool call so
// initialize and tools/list never spawn a background daemon.
type lazyBackend struct {
	mu      sync.Mutex
	connect func(context.Context) (engine.Backend, func() error, error)
	backend engine.Backend
	closeFn func() error
	closed  bool
}

var _ engine.Backend = (*lazyBackend)(nil)

func newLazyBackend(connect func(context.Context) (engine.Backend, func() error, error)) *lazyBackend {
	return &lazyBackend{connect: connect}
}

func (l *lazyBackend) resolve(ctx context.Context) (engine.Backend, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil, ferr.New(ferr.CodeDaemonUnavailable, "backend closed")
	}
	if l.backend != nil {
		return l.backend, nil
	}
	b, closeFn, err := l.connect(ctx)
	if err != nil {
		if _, ok := ferr.CodeOf(err); ok {
			return nil, err
		}
		return nil, ferr.New(ferr.CodeDaemonUnavailable, err.Error())
	}
	l.backend = b
	l.closeFn = closeFn
	return b, nil
}

func (l *lazyBackend) Close() error {
	l.mu.Lock()
	l.closed = true
	closeFn := l.closeFn
	l.backend = nil
	l.closeFn = nil
	l.mu.Unlock()
	if closeFn != nil {
		return closeFn()
	}
	return nil
}

func (l *lazyBackend) Diagnostics(ctx context.Context, req engine.DiagnosticsRequest) (*engine.DiagnosticsResult, error) {
	b, err := l.resolve(ctx)
	if err != nil {
		return nil, err
	}
	return b.Diagnostics(ctx, req)
}

func (l *lazyBackend) Definition(ctx context.Context, req engine.LocationRequest) (*engine.LocationsResult, error) {
	b, err := l.resolve(ctx)
	if err != nil {
		return nil, err
	}
	return b.Definition(ctx, req)
}

func (l *lazyBackend) References(ctx context.Context, req engine.ReferencesRequest) (*engine.LocationsResult, error) {
	b, err := l.resolve(ctx)
	if err != nil {
		return nil, err
	}
	return b.References(ctx, req)
}

func (l *lazyBackend) Hover(ctx context.Context, req engine.LocationRequest) (*engine.HoverResult, error) {
	b, err := l.resolve(ctx)
	if err != nil {
		return nil, err
	}
	return b.Hover(ctx, req)
}

func (l *lazyBackend) Symbols(ctx context.Context, req engine.SymbolsRequest) (*engine.SymbolsResult, error) {
	b, err := l.resolve(ctx)
	if err != nil {
		return nil, err
	}
	return b.Symbols(ctx, req)
}

func (l *lazyBackend) WorkspaceStatus(ctx context.Context, req engine.StatusRequest) (*engine.StatusResult, error) {
	b, err := l.resolve(ctx)
	if err != nil {
		return nil, err
	}
	return b.WorkspaceStatus(ctx, req)
}

// mcpGetwd reports the launch directory of this MCP session. Tests replace it.
var mcpGetwd = os.Getwd

// withLaunchWorkspace binds the directory this MCP server was launched in as the default workspace of its backend.
// If the directory cannot be determined the backend is returned unchanged and requests keep naming a workspace.
func withLaunchWorkspace(backend engine.Backend, logger *slog.Logger) engine.Backend {
	wd, err := mcpGetwd()
	if err != nil {
		logger.Warn("launch directory unavailable; MCP calls must name a workspace", "err", err)
		return backend
	}
	canon, err := trust.CanonicalPath(wd)
	if err != nil {
		canon = filepath.Clean(wd)
	}
	return defaultWorkspaceBackend{Backend: backend, workspace: canon}
}

// newReleaseNotifier configures the optional daily release notifier. When disabled or running a "dev"
// build, zero network requests are made.
func newReleaseNotifier(envValue string, logger *slog.Logger) *selfupdate.Notifier {
	paths, err := releaseCheckPaths()
	if err != nil {
		logger.Debug("user directories unavailable; release check uses memory only", "err", err)
	}
	state, err := selfupdate.Resolve(envValue, paths.Setting)
	if err != nil {
		logger.Warn("release check setting unreadable; keeping check disabled", "err", err)
	}
	return selfupdate.NewNotifier(selfupdate.NotifierOptions{
		Enabled:   state.On,
		Current:   version.Version,
		Client:    releaseCheckClient(),
		CachePath: paths.Cache,
		Logger:    logger,
	})
}

// serveMCPStdio serves backend over stdio MCP, running notifier.Run in the background and waiting for it
// before returning.
func serveMCPStdio(
	ctx context.Context,
	backend engine.Backend,
	logger *slog.Logger,
	notifier *selfupdate.Notifier,
	stdin io.Reader,
	stdout, stderr io.Writer,
) int {
	instructions := mcpserver.DefaultInstructions
	var noticeFn func() string
	if notifier != nil {
		if extra := notifier.Instructions(); extra != "" {
			instructions = instructions + "\n\n" + extra
		}
		noticeFn = notifier.Notice
	}
	server := mcpserver.NewServerWithOptions(backend, version.Version, mcpserver.Options{
		Logger:       logger,
		Instructions: instructions,
		Notice:       noticeFn,
	})

	checkCtx, stopCheck := context.WithCancel(ctx)
	checked := make(chan struct{})
	go func() {
		defer close(checked)
		if notifier != nil {
			notifier.Run(checkCtx)
		}
	}()
	defer func() {
		stopCheck()
		<-checked
	}()

	err := mcpserver.RunStdio(ctx, server, stdin, stdout)

	if ctx.Err() != nil {
		return exitOK
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		return exitFailure
	}
	return exitOK
}

// printMCPUsage writes mcp usage and flags to w.
func printMCPUsage(w io.Writer, fs *flag.FlagSet) {
	_, _ = fmt.Fprintln(w, "Usage:")
	_, _ = fmt.Fprintf(w, "  %s mcp [flags]\n", brand.BinaryName)
	_, _ = fmt.Fprintln(w)
	_, _ = fmt.Fprintln(w, "Flags:")
	fs.VisitAll(func(f *flag.Flag) {
		_, _ = fmt.Fprintf(w, "  --%s\n    \t%s (default %q)\n", f.Name, f.Usage, f.DefValue)
	})
}
