package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"

	"github.com/webtile-oss/focus/internal/brand"
	"github.com/webtile-oss/focus/internal/daemon"
)

// runDaemon implements "webtile-focus daemon <run|status|stop> [flags]", providing clean aliases
// to serve, status, and stop (including EnsureRunning's default ["daemon", "run", "--auto-started"]).
func runDaemon(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printDaemonUsage(stderr)
		return exitUsage
	}
	switch args[0] {
	case "-h", "--help":
		printDaemonUsage(stdout)
		return exitOK
	case "run":
		return runServe(args[1:], stderr)
	case "status":
		return runStatus(args[1:], stdout, stderr)
	case "stop":
		return runStop(args[1:], stdout, stderr)
	default:
		_, _ = fmt.Fprintf(stderr, "%s: unknown daemon subcommand %q (expected run, status, or stop)\n", brand.BinaryName, args[0])
		return exitUsage
	}
}

func printDaemonUsage(w io.Writer) {
	_, _ = fmt.Fprintln(w, "Usage:")
	_, _ = fmt.Fprintf(w, "  %s daemon <run|status|stop> [flags]\n", brand.BinaryName)
	_, _ = fmt.Fprintln(w)
	_, _ = fmt.Fprintln(w, "Subcommands:")
	_, _ = fmt.Fprintln(w, "  run      Alias for 'serve' — run the shared local daemon")
	_, _ = fmt.Fprintln(w, "  status   Alias for 'status' — inspect daemon health and language servers")
	_, _ = fmt.Fprintln(w, "  stop     Alias for 'stop' — gracefully shut down the local daemon")
}

// runStop implements "webtile-focus stop [flags]".
func runStop(args []string, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), interruptSignals()...)
	defer stop()
	return executeStop(ctx, args, os.Getenv, stdout, stderr)
}

// executeStop sends POST /v1/shutdown to the running local daemon, exiting 0 if the daemon is already stopped.
func executeStop(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(brand.BinaryName+" stop", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		_, _ = fmt.Fprintln(stderr, "Usage:")
		_, _ = fmt.Fprintf(stderr, "  %s stop [flags]\n", brand.BinaryName)
		_, _ = fmt.Fprintln(stderr)
		_, _ = fmt.Fprintln(stderr, "Flags:")
		fs.PrintDefaults()
	}
	clientFlags := bindDaemonClientFlags(fs, false)

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitUsage
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "%s: stop takes no positional arguments\n", brand.BinaryName)
		return exitUsage
	}

	settings := clientFlags.resolve(fs, getenv)
	if err := settings.validate(); err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		return exitUsage
	}

	client, _, endpoint, err := probeDaemonDirect(ctx, settings, nil)
	if err != nil {
		if errors.Is(err, daemon.ErrDaemonUnreachable) {
			_, _ = fmt.Fprintf(stdout, "%s daemon is not running\n", brand.BinaryName)
			return exitOK
		}
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		return exitFailure
	}
	defer client.Close()

	if err := client.Shutdown(ctx); err != nil {
		if errors.Is(err, daemon.ErrDaemonUnreachable) {
			_, _ = fmt.Fprintf(stdout, "%s daemon is not running\n", brand.BinaryName)
			return exitOK
		}
		_, _ = fmt.Fprintf(stderr, "%s: stop daemon (%s): %v\n", brand.BinaryName, endpoint, err)
		return exitFailure
	}
	_, _ = fmt.Fprintf(stdout, "%s daemon stopped (%s)\n", brand.BinaryName, endpoint)
	return exitOK
}
