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
	"github.com/webtile-oss/focus/internal/engine"
	"github.com/webtile-oss/focus/internal/ferr"
	"github.com/webtile-oss/focus/internal/lsp"
)

const (
	hookMaxOutputLines = 20
	agyPendingTTL      = 5 * time.Minute
)

// hookPayload holds fields extracted from optional Claude Code / Antigravity / Codex / Pi / opencode hook JSON stdin.
type hookPayload struct {
	Phase          string
	ConversationID string
	Workspace      string
	ToolName       string
	Files          []string
	ReviewOnly     bool
}

// runHook implements "webtile-focus hook [flags]".
func runHook(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), interruptSignals()...)
	defer stop()
	return executeHook(ctx, args, os.Getenv, stdin, stdout, stderr)
}

// executeHook runs the PreToolUse/PostToolUse diagnostics hook entrypoint.
// On post-edit findings it emits additionalContext (never decision: "block").
// Runtime, daemon, and workspace errors fail open (exit 0) so edits are never disrupted.
func executeHook(
	ctx context.Context,
	args []string,
	getenv func(string) string,
	stdin io.Reader,
	stdout, stderr io.Writer,
) int {
	fs := flag.NewFlagSet(brand.BinaryName+" hook", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { printSubcommandUsage(stderr, "hook [flags]", fs) }

	harness := fs.String("harness", "claude", "output format: claude, agy, codex, pi, opencode, or generic")
	phaseFlag := fs.String("phase", "", "hook phase: pre, post, or pre-invoke (inferred from stdin payload when empty; defaults to post)")
	workspaceFlag := fs.String("workspace", "", "workspace root directory (overrides stdin cwd/workspace)")
	includeWarnings := fs.Bool("include-warnings", false, "include warnings in addition to compiler/type errors")
	timeoutMs := fs.Int("timeout-ms", 0, "diagnostics settle timeout in milliseconds")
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
		_, _ = fmt.Fprintf(stderr, "%s: hook takes no positional arguments\n", brand.BinaryName)
		return exitUsage
	}

	harnessNorm := strings.ToLower(strings.TrimSpace(*harness))
	switch harnessNorm {
	case "claude", "agy", "codex", "pi", "opencode", "generic":
	default:
		_, _ = fmt.Fprintf(stderr, "%s: --harness must be claude, agy, codex, pi, opencode, or generic, got %q\n", brand.BinaryName, *harness)
		return exitUsage
	}

	phaseNorm := normalizeHookPhase(*phaseFlag)
	if strings.TrimSpace(*phaseFlag) != "" && phaseNorm == "" {
		_, _ = fmt.Fprintf(stderr, "%s: --phase must be pre, post, or pre-invoke, got %q\n", brand.BinaryName, *phaseFlag)
		return exitUsage
	}
	if *timeoutMs < 0 {
		_, _ = fmt.Fprintf(stderr, "%s: --timeout-ms must be >= 0, got %d\n", brand.BinaryName, *timeoutMs)
		return exitUsage
	}

	cfg, settings, logger, code := resolveClientRuntime(fs, clientFlags, rtFlags, getenv, stdout, stderr, false)
	if code != exitOK {
		return code
	}

	payload, parseErr := readHookPayload(stdin)
	if parseErr != nil {
		logger.Debug("ignoring malformed hook stdin JSON", "err", parseErr)
	}

	phase := phaseNorm
	if phase == "" {
		phase = payload.Phase
	}
	if phase == "" {
		phase = "post"
	}

	workspace := strings.TrimSpace(*workspaceFlag)
	if workspace == "" {
		workspace = payload.Workspace
	}

	// Fast-path Antigravity PreInvocation: drain staged diagnostics without touching the daemon or LSPs.
	if phase == "pre-invoke" {
		if harnessNorm == "agy" {
			if msg := drainAgyPending(getenv, payload.ConversationID); msg != "" {
				if err := writeAgyPreInvocation(stdout, msg); err != nil {
					_, _ = fmt.Fprintf(stderr, "%s: write hook output: %v\n", brand.BinaryName, err)
				}
				return exitOK
			}
			_, _ = fmt.Fprintln(stdout, "{}")
		}
		return exitOK
	}

	// Review-only tool previews do not modify files; stay silent and avoid mutating baselines.
	if payload.ReviewOnly {
		return writeHookSilent(stdout, harnessNorm, phase)
	}

	// Without a conversationId on Antigravity PostToolUse, PreInvocation cannot correlate any staged message;
	// avoid starting language servers whose diagnostics would be unreachable.
	if harnessNorm == "agy" && phase == "post" && payload.ConversationID == "" {
		_, _ = fmt.Fprintln(stdout, "{}")
		return exitOK
	}

	// Short-circuit edits that touch only files with no supported language server (such as Markdown,
	// JSON, TOML, or notebooks) without starting a daemon or emitting spurious unknown notices.
	if len(payload.Files) > 0 && !hasSupportedHookFiles(payload.Files) {
		return writeHookSilent(stdout, harnessNorm, phase)
	}

	backend, closeBackend, err := connectBackend(ctx, settings, cfg, explicitRuntimeFlags(fs), logger)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		return writeHookSilent(stdout, harnessNorm, phase)
	}
	defer func() { _ = closeBackend() }()

	if phase == "pre" {
		_, err := backend.Diagnostics(ctx, engine.DiagnosticsRequest{
			Workspace:            workspace,
			Files:                payload.Files,
			CaptureBaseline:      true,
			SessionID:            payload.ConversationID,
			TolerateMissingFiles: true,
			IncludeWarnings:      *includeWarnings,
			TimeoutMs:            *timeoutMs,
		})
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		}
		return writeHookSilent(stdout, harnessNorm, phase)
	}

	res, err := backend.Diagnostics(ctx, engine.DiagnosticsRequest{
		Workspace:            workspace,
		Files:                payload.Files,
		Mode:                 "delta",
		SessionID:            payload.ConversationID,
		TolerateMissingFiles: true,
		IncludeWarnings:      *includeWarnings,
		TimeoutMs:            *timeoutMs,
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		if ferrCode, ok := ferr.CodeOf(err); ok && ferrCode == ferr.CodeWorkspaceUntrusted {
			advisory := formatHookUntrustedAdvisory(workspace)
			if harnessNorm == "agy" {
				if stageErr := stageAgyNotice(getenv, payload.ConversationID, advisory); stageErr != nil {
					logger.Debug("failed to stage agy trust advisory", "err", stageErr)
				}
				_, _ = fmt.Fprintln(stdout, "{}")
				return exitOK
			}
			if writeErr := writeHookContext(stdout, harnessNorm, advisory); writeErr != nil {
				_, _ = fmt.Fprintf(stderr, "%s: write hook output: %v\n", brand.BinaryName, writeErr)
			}
			return exitOK
		}
		return writeHookSilent(stdout, harnessNorm, phase)
	}
	if res == nil {
		_, _ = fmt.Fprintf(stderr, "%s: empty diagnostics result\n", brand.BinaryName)
		return writeHookSilent(stdout, harnessNorm, phase)
	}

	if harnessNorm == "agy" {
		// Antigravity PostToolUse supports only {} or overwriteResult (which replaces tool output).
		// Stage non-clean delta diagnostics for the upcoming PreInvocation hook to inject via injectSteps
		// without clobbering edit_file/write_file tool results, and clear stale entries on clean fixes.
		switch {
		case res.Status == engine.StatusClean:
			if err := stageAgyClean(getenv, payload.ConversationID, res.Workspace, workspace, payload.Files); err != nil {
				logger.Debug("failed to clear agy pending diagnostics", "err", err)
			}
		case res.Status == engine.StatusFound:
			if err := stageAgyDiagnostics(getenv, payload.ConversationID, workspace, payload.Files, res); err != nil {
				logger.Debug("failed to stage agy pending diagnostics", "err", err)
			}
		case isNoSupportedFilesResult(res):
			// Non-code or unmodified edits are silent; do not stage spurious unknown notices.
		default:
			msg := formatHookUnknown(res)
			if err := stageAgyNotice(getenv, payload.ConversationID, msg); err != nil {
				logger.Debug("failed to stage agy pending diagnostics", "err", err)
			}
		}
		_, _ = fmt.Fprintln(stdout, "{}")
		return exitOK
	}

	switch {
	case res.Status == engine.StatusClean:
		return exitOK
	case res.Status == engine.StatusFound:
		msg := formatHookDiagnostics(res, hookMaxOutputLines)
		if err := writeHookContext(stdout, harnessNorm, msg); err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: write hook output: %v\n", brand.BinaryName, err)
		}
		return exitOK
	case isNoSupportedFilesResult(res):
		return exitOK
	default:
		msg := formatHookUnknown(res)
		if err := writeHookContext(stdout, harnessNorm, msg); err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: write hook output: %v\n", brand.BinaryName, err)
		}
		return exitOK
	}
}

func writeHookSilent(stdout io.Writer, harness, phase string) int {
	if phase == "pre" {
		if harness == "agy" {
			_, _ = fmt.Fprintln(stdout, `{"decision":"allow"}`)
		} else if harness != "generic" {
			_, _ = fmt.Fprintln(stdout, "{}")
		}
		return exitOK
	}
	if harness == "agy" {
		_, _ = fmt.Fprintln(stdout, "{}")
	}
	return exitOK
}

func hasSupportedHookFiles(files []string) bool {
	for _, f := range files {
		if _, ok := lsp.LanguageForFile(f); ok {
			return true
		}
	}
	return false
}

func isNoSupportedFilesResult(res *engine.DiagnosticsResult) bool {
	if res == nil || res.Status != engine.StatusUnknown || len(res.Servers) == 0 {
		return false
	}
	for _, srv := range res.Servers {
		if srv.Reason != engine.ReasonNoSupportedFiles && srv.Reason != engine.ReasonNoModifiedFiles {
			return false
		}
	}
	return true
}

func formatHookUntrustedAdvisory(workspace string) string {
	ws := strings.TrimSpace(workspace)
	if ws != "" {
		return fmt.Sprintf("%s: workspace needs trust before running project-local language servers (run %q)", brand.BinaryName, brand.BinaryName+" trust "+ws)
	}
	return fmt.Sprintf("%s: workspace needs trust before running project-local language servers (run %q)", brand.BinaryName, brand.BinaryName+" trust <workspace>")
}

func normalizeHookPhase(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "pre", "pretooluse", "pre_tool_use", "before", "tool.execute.before", "tool_call":
		return "pre"
	case "post", "posttooluse", "post_tool_use", "after", "tool.execute.after", "tool_result":
		return "post"
	case "pre-invoke", "preinvoke", "preinvocation", "pre_invocation":
		return "pre-invoke"
	default:
		return ""
	}
}

// formatHookDiagnostics renders compact diagnostics (header + offending context line),
// strictly capped at maxLines total lines.
func formatHookDiagnostics(res *engine.DiagnosticsResult, maxLines int) string {
	if maxLines <= 0 {
		maxLines = hookMaxOutputLines
	}
	lines := make([]string, 0, min(len(res.Diagnostics)*2, maxLines))
	shownDiags := 0

	for i, d := range res.Diagnostics {
		remaining := len(res.Diagnostics) - i
		reserveTail := 0
		if remaining > 1 {
			reserveTail = 1
		}
		if len(lines)+1+reserveTail > maxLines {
			break
		}
		lines = append(lines, formatDiagnosticLine(d))
		shownDiags++

		ctxLine := strings.TrimSpace(d.ContextLine)
		if ctxLine != "" {
			// Only include the offending context line if it leaves room for any truncation tail.
			tailAfterThis := 0
			if i+1 < len(res.Diagnostics) {
				tailAfterThis = 1
			}
			if len(lines)+1+tailAfterThis <= maxLines {
				lines = append(lines, "  > "+ctxLine)
			}
		}
	}

	unshown := len(res.Diagnostics) - shownDiags
	if res.Truncated && res.TotalCount > len(res.Diagnostics) {
		unshown += res.TotalCount - len(res.Diagnostics)
	}
	if unshown > 0 {
		if len(lines) >= maxLines {
			lines = lines[:maxLines-1]
		}
		lines = append(lines, fmt.Sprintf("... (+%d more diagnostics)", unshown))
	}
	return strings.Join(lines, "\n")
}

// formatHookUnknown builds a single concise notice when diagnostics could not affirmatively settle.
func formatHookUnknown(res *engine.DiagnosticsResult) string {
	var reasons []string
	for _, srv := range res.Servers {
		if srv.Status != engine.StatusUnknown && srv.Reason == "" {
			continue
		}
		name := srv.Server
		if name == "" {
			name = srv.Language
		}
		switch {
		case name != "" && srv.Reason != "":
			reasons = append(reasons, name+": "+srv.Reason)
		case srv.Reason != "":
			reasons = append(reasons, srv.Reason)
		case name != "":
			reasons = append(reasons, name+": did not settle")
		}
	}
	detail := "language server did not settle"
	if len(reasons) > 0 {
		detail = strings.Join(reasons, "; ")
	}
	return fmt.Sprintf("%s diagnostics unknown (%s; not verified clean)", brand.BinaryName, detail)
}

// hookSpecificOutputEnvelope matches Claude Code and Codex PostToolUse additionalContext JSON.
// It intentionally never sets decision: "block".
type hookSpecificOutputEnvelope struct {
	HookSpecificOutput hookSpecificOutputBody `json:"hookSpecificOutput"`
}

type hookSpecificOutputBody struct {
	HookEventName     string `json:"hookEventName"`
	AdditionalContext string `json:"additionalContext"`
}

// hookAdditionalContextEnvelope carries top-level additionalContext for Pi and opencode hooks.
type hookAdditionalContextEnvelope struct {
	AdditionalContext string `json:"additionalContext"`
}

func capPendingLines(text string, maxLines int) string {
	lines := strings.Split(text, "\n")
	if len(lines) <= maxLines || maxLines < 2 {
		return text
	}
	return strings.Join(append(lines[:maxLines-1], "... (+more diagnostics)"), "\n")
}

func writeHookContext(w io.Writer, harness, text string) error {
	switch harness {
	case "generic":
		_, err := fmt.Fprintln(w, text)
		return err
	case "pi", "opencode":
		return writeCompactJSON(w, hookAdditionalContextEnvelope{
			AdditionalContext: text,
		})
	default:
		return writeCompactJSON(w, hookSpecificOutputEnvelope{
			HookSpecificOutput: hookSpecificOutputBody{
				HookEventName:     "PostToolUse",
				AdditionalContext: text,
			},
		})
	}
}
