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
	"strings"
	"time"

	"github.com/webtile-oss/focus/internal/brand"
	"github.com/webtile-oss/focus/internal/config"
	"github.com/webtile-oss/focus/internal/daemon"
	"github.com/webtile-oss/focus/internal/engine"
)

// runDiagnostics implements "webtile-focus diagnostics [flags] [files...]".
func runDiagnostics(args []string, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), interruptSignals()...)
	defer stop()
	return executeDiagnostics(ctx, args, os.Getenv, stdout, stderr)
}

func executeDiagnostics(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(brand.BinaryName+" diagnostics", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { printSubcommandUsage(stderr, "diagnostics [flags] [files...]", fs) }

	workspace := fs.String("workspace", "", "workspace root directory (auto-detected from files or cwd when empty)")
	var files stringList
	fs.Var(&files, "file", "file path to check (repeatable; positional file arguments are also accepted)")
	mode := fs.String("mode", "", "diagnostics mode: delta or all (defaults to delta when a baseline exists)")
	captureBaseline := fs.Bool("capture-baseline", false, "capture a pre-edit workspace snapshot and diagnostic baseline")
	includeWarnings := fs.Bool("include-warnings", false, "include warnings in addition to compiler/type errors")
	timeoutMs := fs.Int("timeout-ms", 0, "settle timeout in milliseconds (0 uses configured default)")
	maxDiags := fs.Int("max", 0, "maximum number of diagnostics to return (0 uses default)")
	asJSON := fs.Bool("json", false, "print response as JSON")
	clientFlags := bindDaemonClientFlags(fs, true)
	rtFlags := bindRuntimeFlags(fs)

	positional, err := parseArgs(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitUsage
	}

	modeNorm := strings.ToLower(strings.TrimSpace(*mode))
	if modeNorm != "" && modeNorm != "delta" && modeNorm != "all" {
		_, _ = fmt.Fprintf(stderr, "%s: --mode must be delta or all, got %q\n", brand.BinaryName, *mode)
		return exitUsage
	}
	if *timeoutMs < 0 {
		_, _ = fmt.Fprintf(stderr, "%s: --timeout-ms must be >= 0, got %d\n", brand.BinaryName, *timeoutMs)
		return exitUsage
	}
	if *maxDiags < 0 {
		_, _ = fmt.Fprintf(stderr, "%s: --max must be >= 0, got %d\n", brand.BinaryName, *maxDiags)
		return exitUsage
	}

	cfg, settings, logger, code := resolveClientRuntime(fs, clientFlags, rtFlags, getenv, stderr)
	if code != exitOK {
		return code
	}

	backend, closeBackend, err := connectBackend(ctx, settings, cfg, explicitRuntimeFlags(fs), logger)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		return exitFailure
	}
	defer func() { _ = closeBackend() }()

	allFiles := append([]string(nil), files...)
	allFiles = append(allFiles, positional...)

	res, err := backend.Diagnostics(ctx, engine.DiagnosticsRequest{
		Workspace:       strings.TrimSpace(*workspace),
		Files:           allFiles,
		Mode:            modeNorm,
		CaptureBaseline: *captureBaseline,
		IncludeWarnings: *includeWarnings,
		TimeoutMs:       *timeoutMs,
		MaxDiagnostics:  *maxDiags,
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		return exitFailure
	}

	if *asJSON {
		res.Normalize()
		if err := writeJSON(stdout, res); err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: encode json: %v\n", brand.BinaryName, err)
			return exitFailure
		}
		return exitOK
	}

	printDiagnosticsText(stdout, res)
	return exitOK
}

// runDefinition implements "webtile-focus definition [flags]".
func runDefinition(args []string, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), interruptSignals()...)
	defer stop()
	return executeDefinition(ctx, args, os.Getenv, stdout, stderr)
}

func executeDefinition(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(brand.BinaryName+" definition", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		printSubcommandUsage(stderr, "definition --file <path> --line <n> --symbol <name> [flags]", fs)
	}

	workspace := fs.String("workspace", "", "workspace root directory")
	file := fs.String("file", "", "source file path (required)")
	line := fs.Int("line", 0, "1-based line number (required)")
	symbol := fs.String("symbol", "", "symbol name on --line (required unless --column is set)")
	column := fs.Int("column", 0, "1-based column override on --line")
	contextLines := fs.Int("context", config.DefaultContextLines, "inline source context lines around each hit (0..20)")
	timeoutMs := fs.Int("timeout-ms", 0, "request timeout in milliseconds")
	asJSON := fs.Bool("json", false, "print response as JSON")
	clientFlags := bindDaemonClientFlags(fs, true)
	rtFlags := bindRuntimeFlags(fs)

	positional, err := parseArgs(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitUsage
	}
	if len(positional) > 0 {
		_, _ = fmt.Fprintf(stderr, "%s: definition takes no positional arguments\n", brand.BinaryName)
		return exitUsage
	}
	if err := validateLocationArgs(*file, *line, *symbol, *column, *contextLines, *timeoutMs); err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		return exitUsage
	}

	cfg, settings, logger, code := resolveClientRuntime(fs, clientFlags, rtFlags, getenv, stderr)
	if code != exitOK {
		return code
	}

	backend, closeBackend, err := connectBackend(ctx, settings, cfg, explicitRuntimeFlags(fs), logger)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		return exitFailure
	}
	defer func() { _ = closeBackend() }()

	res, err := backend.Definition(ctx, engine.LocationRequest{
		Workspace:    strings.TrimSpace(*workspace),
		File:         strings.TrimSpace(*file),
		Line:         *line,
		Symbol:       strings.TrimSpace(*symbol),
		Column:       *column,
		ContextLines: *contextLines,
		TimeoutMs:    *timeoutMs,
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		return exitFailure
	}
	if *asJSON {
		res.Normalize()
		if err := writeJSON(stdout, res); err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: encode json: %v\n", brand.BinaryName, err)
			return exitFailure
		}
		return exitOK
	}
	printLocationsText(stdout, "definition", res)
	return exitOK
}

// runReferences implements "webtile-focus references [flags]".
func runReferences(args []string, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), interruptSignals()...)
	defer stop()
	return executeReferences(ctx, args, os.Getenv, stdout, stderr)
}

func executeReferences(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(brand.BinaryName+" references", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		printSubcommandUsage(stderr, "references --file <path> --line <n> --symbol <name> [flags]", fs)
	}

	workspace := fs.String("workspace", "", "workspace root directory")
	file := fs.String("file", "", "source file path (required)")
	line := fs.Int("line", 0, "1-based line number (required)")
	symbol := fs.String("symbol", "", "symbol name on --line (required unless --column is set)")
	column := fs.Int("column", 0, "1-based column override on --line")
	includeDecl := fs.Bool("include-declaration", false, "include the symbol's own declaration in results")
	maxResults := fs.Int("max", 0, "maximum number of references to return (0 uses default)")
	contextLines := fs.Int("context", config.DefaultContextLines, "inline source context lines around each hit (0..20)")
	timeoutMs := fs.Int("timeout-ms", 0, "request timeout in milliseconds")
	asJSON := fs.Bool("json", false, "print response as JSON")
	clientFlags := bindDaemonClientFlags(fs, true)
	rtFlags := bindRuntimeFlags(fs)

	positional, err := parseArgs(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitUsage
	}
	if len(positional) > 0 {
		_, _ = fmt.Fprintf(stderr, "%s: references takes no positional arguments\n", brand.BinaryName)
		return exitUsage
	}
	if err := validateLocationArgs(*file, *line, *symbol, *column, *contextLines, *timeoutMs); err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		return exitUsage
	}
	if *maxResults < 0 {
		_, _ = fmt.Fprintf(stderr, "%s: --max must be >= 0, got %d\n", brand.BinaryName, *maxResults)
		return exitUsage
	}

	cfg, settings, logger, code := resolveClientRuntime(fs, clientFlags, rtFlags, getenv, stderr)
	if code != exitOK {
		return code
	}

	backend, closeBackend, err := connectBackend(ctx, settings, cfg, explicitRuntimeFlags(fs), logger)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		return exitFailure
	}
	defer func() { _ = closeBackend() }()

	res, err := backend.References(ctx, engine.ReferencesRequest{
		Workspace:          strings.TrimSpace(*workspace),
		File:               strings.TrimSpace(*file),
		Line:               *line,
		Symbol:             strings.TrimSpace(*symbol),
		Column:             *column,
		IncludeDeclaration: *includeDecl,
		MaxResults:         *maxResults,
		ContextLines:       *contextLines,
		TimeoutMs:          *timeoutMs,
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		return exitFailure
	}
	if *asJSON {
		res.Normalize()
		if err := writeJSON(stdout, res); err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: encode json: %v\n", brand.BinaryName, err)
			return exitFailure
		}
		return exitOK
	}
	printLocationsText(stdout, "references", res)
	return exitOK
}

// runHover implements "webtile-focus hover [flags]".
func runHover(args []string, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), interruptSignals()...)
	defer stop()
	return executeHover(ctx, args, os.Getenv, stdout, stderr)
}

func executeHover(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(brand.BinaryName+" hover", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { printSubcommandUsage(stderr, "hover --file <path> --line <n> --symbol <name> [flags]", fs) }

	workspace := fs.String("workspace", "", "workspace root directory")
	file := fs.String("file", "", "source file path (required)")
	line := fs.Int("line", 0, "1-based line number (required)")
	symbol := fs.String("symbol", "", "symbol name on --line (required unless --column is set)")
	column := fs.Int("column", 0, "1-based column override on --line")
	timeoutMs := fs.Int("timeout-ms", 0, "request timeout in milliseconds")
	asJSON := fs.Bool("json", false, "print response as JSON")
	clientFlags := bindDaemonClientFlags(fs, true)
	rtFlags := bindRuntimeFlags(fs)

	positional, err := parseArgs(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitUsage
	}
	if len(positional) > 0 {
		_, _ = fmt.Fprintf(stderr, "%s: hover takes no positional arguments\n", brand.BinaryName)
		return exitUsage
	}
	if err := validateLocationArgs(*file, *line, *symbol, *column, 0, *timeoutMs); err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		return exitUsage
	}

	cfg, settings, logger, code := resolveClientRuntime(fs, clientFlags, rtFlags, getenv, stderr)
	if code != exitOK {
		return code
	}

	backend, closeBackend, err := connectBackend(ctx, settings, cfg, explicitRuntimeFlags(fs), logger)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		return exitFailure
	}
	defer func() { _ = closeBackend() }()

	res, err := backend.Hover(ctx, engine.LocationRequest{
		Workspace: strings.TrimSpace(*workspace),
		File:      strings.TrimSpace(*file),
		Line:      *line,
		Symbol:    strings.TrimSpace(*symbol),
		Column:    *column,
		TimeoutMs: *timeoutMs,
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		return exitFailure
	}
	if *asJSON {
		if err := writeJSON(stdout, res); err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: encode json: %v\n", brand.BinaryName, err)
			return exitFailure
		}
		return exitOK
	}
	if res == nil {
		_, _ = fmt.Fprintln(stdout, "no hover information")
		return exitOK
	}
	contents := strings.TrimSpace(res.Contents)
	if contents == "" {
		_, _ = fmt.Fprintln(stdout, "no hover information")
		return exitOK
	}
	_, _ = fmt.Fprintln(stdout, contents)
	return exitOK
}

// runSymbols implements "webtile-focus symbols [flags]".
func runSymbols(args []string, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), interruptSignals()...)
	defer stop()
	return executeSymbols(ctx, args, os.Getenv, stdout, stderr)
}

func executeSymbols(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(brand.BinaryName+" symbols", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { printSubcommandUsage(stderr, "symbols (--file <path> | --query <text>) [flags]", fs) }

	workspace := fs.String("workspace", "", "workspace root directory")
	file := fs.String("file", "", "source file path for document symbol outline")
	query := fs.String("query", "", "workspace symbol search query")
	maxResults := fs.Int("max", 0, "maximum number of symbols to return (0 uses default)")
	contextLines := fs.Int("context", 0, "inline source context lines around each symbol (0..20)")
	timeoutMs := fs.Int("timeout-ms", 0, "request timeout in milliseconds")
	asJSON := fs.Bool("json", false, "print response as JSON")
	clientFlags := bindDaemonClientFlags(fs, true)
	rtFlags := bindRuntimeFlags(fs)

	positional, err := parseArgs(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitUsage
	}
	if len(positional) > 0 {
		_, _ = fmt.Fprintf(stderr, "%s: symbols takes no positional arguments\n", brand.BinaryName)
		return exitUsage
	}

	fileVal := strings.TrimSpace(*file)
	queryVal := strings.TrimSpace(*query)
	if (fileVal == "" && queryVal == "") || (fileVal != "" && queryVal != "") {
		_, _ = fmt.Fprintf(stderr, "%s: symbols requires exactly one of --file or --query\n", brand.BinaryName)
		return exitUsage
	}
	if *contextLines < 0 || *contextLines > 20 {
		_, _ = fmt.Fprintf(stderr, "%s: --context must be between 0 and 20, got %d\n", brand.BinaryName, *contextLines)
		return exitUsage
	}
	if *maxResults < 0 {
		_, _ = fmt.Fprintf(stderr, "%s: --max must be >= 0, got %d\n", brand.BinaryName, *maxResults)
		return exitUsage
	}
	if *timeoutMs < 0 {
		_, _ = fmt.Fprintf(stderr, "%s: --timeout-ms must be >= 0, got %d\n", brand.BinaryName, *timeoutMs)
		return exitUsage
	}

	cfg, settings, logger, code := resolveClientRuntime(fs, clientFlags, rtFlags, getenv, stderr)
	if code != exitOK {
		return code
	}

	backend, closeBackend, err := connectBackend(ctx, settings, cfg, explicitRuntimeFlags(fs), logger)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		return exitFailure
	}
	defer func() { _ = closeBackend() }()

	res, err := backend.Symbols(ctx, engine.SymbolsRequest{
		Workspace:    strings.TrimSpace(*workspace),
		File:         fileVal,
		Query:        queryVal,
		MaxResults:   *maxResults,
		ContextLines: *contextLines,
		TimeoutMs:    *timeoutMs,
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		return exitFailure
	}
	if *asJSON {
		res.Normalize()
		if err := writeJSON(stdout, res); err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: encode json: %v\n", brand.BinaryName, err)
			return exitFailure
		}
		return exitOK
	}
	printSymbolsText(stdout, res)
	return exitOK
}

// statusJSON extends engine.StatusResult with live daemon health metadata for `status --json`.
type statusJSON struct {
	*engine.StatusResult
	DaemonRunning bool                   `json:"daemonRunning"`
	Endpoint      string                 `json:"endpoint,omitempty"`
	UptimeMs      int64                  `json:"uptimeMs,omitempty"`
	Health        *daemon.HealthResponse `json:"health,omitempty"`
}

// runStatus implements "webtile-focus status [flags]".
func runStatus(args []string, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), interruptSignals()...)
	defer stop()
	return executeStatus(ctx, args, os.Getenv, stdout, stderr)
}

func executeStatus(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(brand.BinaryName+" status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { printSubcommandUsage(stderr, "status [flags]", fs) }

	workspace := fs.String("workspace", "", "workspace root directory")
	asJSON := fs.Bool("json", false, "print response as JSON")
	clientFlags := bindDaemonClientFlags(fs, true)
	rtFlags := bindRuntimeFlags(fs)

	positional, err := parseArgs(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitUsage
	}
	if len(positional) > 0 {
		_, _ = fmt.Fprintf(stderr, "%s: status takes no positional arguments\n", brand.BinaryName)
		return exitUsage
	}

	cfg, settings, logger, code := resolveClientRuntime(fs, clientFlags, rtFlags, getenv, stderr)
	if code != exitOK {
		return code
	}

	var (
		res           *engine.StatusResult
		health        *daemon.HealthResponse
		endpoint      string
		daemonRunning bool
	)

	req := engine.StatusRequest{Workspace: strings.TrimSpace(*workspace)}
	if !settings.standalone {
		client, h, ep, probeErr := probeDaemonDirect(ctx, settings, logger)
		if probeErr == nil {
			defer client.Close()
			health = h
			endpoint = ep
			daemonRunning = true
			res, err = client.WorkspaceStatus(ctx, req)
			if err != nil {
				_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
				return exitFailure
			}
		} else if !errors.Is(probeErr, daemon.ErrDaemonUnreachable) {
			_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, probeErr)
			return exitFailure
		}
	}

	if res == nil {
		local, closeLocal, localErr := newLocalBackend(cfg, logger, false)
		if localErr != nil {
			_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, localErr)
			return exitFailure
		}
		defer func() { _ = closeLocal() }()
		res, err = local.WorkspaceStatus(ctx, req)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
			return exitFailure
		}
	}

	if *asJSON {
		res.Normalize()
		out := statusJSON{
			StatusResult:  res,
			DaemonRunning: daemonRunning,
			Endpoint:      endpoint,
			Health:        health,
		}
		if health != nil {
			out.UptimeMs = health.UptimeMs
		}
		if err := writeJSON(stdout, out); err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: encode json: %v\n", brand.BinaryName, err)
			return exitFailure
		}
		return exitOK
	}

	printStatusText(stdout, res, health, endpoint, daemonRunning, settings.standalone)
	return exitOK
}

func resolveClientRuntime(
	fs *flag.FlagSet,
	clientFlags *daemonClientFlags,
	rtFlags *runtimeFlags,
	getenv func(string) string,
	stderr io.Writer,
) (config.Config, daemonClientSettings, *slog.Logger, int) {
	cfg, err := rtFlags.resolve(fs, getenv)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		return config.Config{}, daemonClientSettings{}, nil, exitUsage
	}
	settings := clientFlags.resolve(fs, getenv)
	if err := settings.validate(); err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		return config.Config{}, daemonClientSettings{}, nil, exitUsage
	}
	logger, err := newLogger(stderr, cfg.LogLevel)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		return config.Config{}, daemonClientSettings{}, nil, exitUsage
	}
	return cfg, settings, logger, exitOK
}

func validateLocationArgs(file string, line int, symbol string, column, contextLines, timeoutMs int) error {
	if strings.TrimSpace(file) == "" {
		return errors.New("--file is required")
	}
	if line <= 0 {
		return fmt.Errorf("--line must be >= 1, got %d", line)
	}
	if strings.TrimSpace(symbol) == "" && column <= 0 {
		return errors.New("--symbol or --column (> 0) is required")
	}
	if column < 0 {
		return fmt.Errorf("--column must be >= 0, got %d", column)
	}
	if contextLines < 0 || contextLines > 20 {
		return fmt.Errorf("--context must be between 0 and 20, got %d", contextLines)
	}
	if timeoutMs < 0 {
		return fmt.Errorf("--timeout-ms must be >= 0, got %d", timeoutMs)
	}
	return nil
}

func formatDiagnosticLine(d engine.Diagnostic) string {
	line := fmt.Sprintf("%s:%d:%d: %s: %s", d.File, d.Line, d.Column, d.Severity, d.Message)
	if d.Code != "" {
		line += " [" + d.Code + "]"
	}
	return line
}

func printDiagnosticsText(w io.Writer, res *engine.DiagnosticsResult) {
	if res == nil {
		return
	}
	for _, d := range res.Diagnostics {
		_, _ = fmt.Fprintln(w, formatDiagnosticLine(d))
	}

	var parts []string
	parts = append(parts, fmt.Sprintf("%d diagnostics", len(res.Diagnostics)))
	if res.Mode != "" {
		parts = append(parts, "mode="+res.Mode)
	}
	if res.FilteredPreExisting > 0 {
		parts = append(parts, fmt.Sprintf("%d pre-existing filtered", res.FilteredPreExisting))
	}
	if res.Truncated {
		parts = append(parts, fmt.Sprintf("truncated from %d", res.TotalCount))
	}
	_, _ = fmt.Fprintf(w, "status: %s (%s)\n", res.Status, strings.Join(parts, ", "))

	if res.Status == engine.StatusUnknown {
		for _, srv := range res.Servers {
			if srv.Status == engine.StatusUnknown || srv.Reason != "" {
				name := srv.Server
				if name == "" {
					name = srv.Language
				}
				if srv.Reason != "" {
					_, _ = fmt.Fprintf(w, "  %s (%s): %s — %s\n", name, srv.Language, srv.Status, srv.Reason)
				} else {
					_, _ = fmt.Fprintf(w, "  %s (%s): %s\n", name, srv.Language, srv.Status)
				}
			}
		}
	}
}

func printLocationsText(w io.Writer, kind string, res *engine.LocationsResult) {
	if res == nil {
		return
	}
	if len(res.Hits) == 0 {
		_, _ = fmt.Fprintf(w, "no %s found\n", kind)
		if res.IndexingIncomplete {
			_, _ = fmt.Fprintln(w, "note: language server is still indexing; results may be incomplete")
		}
		return
	}
	for i, hit := range res.Hits {
		if i > 0 {
			_, _ = fmt.Fprintln(w)
		}
		header := fmt.Sprintf("%s:%d:%d", hit.File, hit.Line, hit.Column)
		if hit.EnclosingSymbol != "" {
			header += " (" + hit.EnclosingSymbol + ")"
		}
		_, _ = fmt.Fprintln(w, header)
		if hit.Snippet != "" {
			for line := range strings.SplitSeq(strings.TrimRight(hit.Snippet, "\n"), "\n") {
				_, _ = fmt.Fprintf(w, "  %s\n", line)
			}
		}
	}
	if res.Truncated {
		_, _ = fmt.Fprintf(w, "... showing %d of %d %s\n", len(res.Hits), res.TotalCount, kind)
	}
	if res.IndexingIncomplete {
		_, _ = fmt.Fprintln(w, "note: language server is still indexing; results may be incomplete")
	}
}

func printSymbolsText(w io.Writer, res *engine.SymbolsResult) {
	if res == nil {
		return
	}
	if len(res.Symbols) == 0 {
		_, _ = fmt.Fprintln(w, "no symbols found")
		if res.IndexingIncomplete {
			_, _ = fmt.Fprintln(w, "note: language server is still indexing; results may be incomplete")
		}
		return
	}
	for _, sym := range res.Symbols {
		line := fmt.Sprintf("%s:%d: %s %s", sym.File, sym.Line, sym.Kind, sym.Name)
		if sym.Container != "" {
			line += " (in " + sym.Container + ")"
		}
		if sym.Detail != "" {
			line += " — " + sym.Detail
		}
		_, _ = fmt.Fprintln(w, line)
		if sym.Snippet != "" {
			for sline := range strings.SplitSeq(strings.TrimRight(sym.Snippet, "\n"), "\n") {
				_, _ = fmt.Fprintf(w, "  %s\n", sline)
			}
		}
	}
	if res.Truncated {
		_, _ = fmt.Fprintf(w, "... showing %d of %d symbols\n", len(res.Symbols), res.TotalCount)
	}
	if res.IndexingIncomplete {
		_, _ = fmt.Fprintln(w, "note: language server is still indexing; results may be incomplete")
	}
}

func printStatusText(
	w io.Writer,
	res *engine.StatusResult,
	health *daemon.HealthResponse,
	endpoint string,
	daemonRunning bool,
	standalone bool,
) {
	switch {
	case standalone:
		_, _ = fmt.Fprintln(w, "daemon: standalone")
	case daemonRunning && health != nil:
		uptime := (time.Duration(health.UptimeMs) * time.Millisecond).Truncate(time.Second)
		_, _ = fmt.Fprintf(w, "daemon: running (%s, version %s, uptime %s)\n", endpoint, health.Version, uptime)
	default:
		_, _ = fmt.Fprintln(w, "daemon: not running (starts on demand)")
	}
	if res == nil {
		return
	}
	_, _ = fmt.Fprintf(w, "workspace: %s (trusted: %t)\n", res.Workspace, res.Trusted)
	if len(res.AvailableLanguages) > 0 {
		_, _ = fmt.Fprintf(w, "languages: %s\n", strings.Join(res.AvailableLanguages, ", "))
	}
	if len(res.Servers) == 0 {
		_, _ = fmt.Fprintln(w, "servers: none detected for workspace")
		return
	}
	_, _ = fmt.Fprintln(w, "servers:")
	for _, srv := range res.Servers {
		name := srv.Name
		if name == "" {
			name = srv.Language
		}
		details := []string{srv.State}
		if srv.Source != "" {
			details = append(details, "source="+srv.Source)
		}
		if srv.SettleStrategy != "" {
			details = append(details, "settle="+srv.SettleStrategy)
		}
		if srv.State == "running" {
			details = append(details, fmt.Sprintf("open=%d", srv.OpenDocuments))
			if srv.Indexing {
				details = append(details, "indexing")
			}
		}
		if srv.LastError != "" {
			details = append(details, "error="+srv.LastError)
		}
		_, _ = fmt.Fprintf(w, "  %s (%s): %s\n", name, srv.Language, strings.Join(details, ", "))
	}
}

func printSubcommandUsage(w io.Writer, synopsis string, fs *flag.FlagSet) {
	_, _ = fmt.Fprintln(w, "Usage:")
	_, _ = fmt.Fprintf(w, "  %s %s\n", brand.BinaryName, synopsis)
	_, _ = fmt.Fprintln(w)
	_, _ = fmt.Fprintln(w, "Flags:")
	fs.PrintDefaults()
}
