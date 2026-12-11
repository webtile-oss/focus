package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"

	"github.com/webtile-oss/focus/internal/brand"
	"github.com/webtile-oss/focus/internal/engine"
)

const (
	hookMaxStdinBytes  = 1 << 20
	hookMaxOutputLines = 20
)

// hookPayload holds fields extracted from optional Claude Code / Codex / Pi / opencode hook JSON stdin.
type hookPayload struct {
	Phase     string
	Workspace string
	ToolName  string
	Files     []string
}

// runHook implements "webtile-focus hook [flags]".
func runHook(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), interruptSignals()...)
	defer stop()
	return executeHook(ctx, args, os.Getenv, stdin, stdout, stderr)
}

// executeHook runs the PreToolUse/PostToolUse diagnostics hook entrypoint.
// On post-edit findings it emits additionalContext (never decision: "block").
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

	harness := fs.String("harness", "claude", "output format: claude, codex, pi, opencode, or generic")
	phaseFlag := fs.String("phase", "", "hook phase: pre or post (inferred from stdin payload when empty; defaults to post)")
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
	case "claude", "codex", "pi", "opencode", "generic":
	default:
		_, _ = fmt.Fprintf(stderr, "%s: --harness must be claude, codex, pi, opencode, or generic, got %q\n", brand.BinaryName, *harness)
		return exitUsage
	}

	phaseNorm := strings.ToLower(strings.TrimSpace(*phaseFlag))
	if phaseNorm != "" && phaseNorm != "pre" && phaseNorm != "post" {
		_, _ = fmt.Fprintf(stderr, "%s: --phase must be pre or post, got %q\n", brand.BinaryName, *phaseFlag)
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

	backend, closeBackend, err := connectBackend(ctx, settings, cfg, explicitRuntimeFlags(fs), logger)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		return exitFailure
	}
	defer func() { _ = closeBackend() }()

	if phase == "pre" {
		_, err := backend.Diagnostics(ctx, engine.DiagnosticsRequest{
			Workspace:       workspace,
			Files:           payload.Files,
			CaptureBaseline: true,
			IncludeWarnings: *includeWarnings,
			TimeoutMs:       *timeoutMs,
		})
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
			return exitFailure
		}
		if harnessNorm != "generic" {
			_, _ = fmt.Fprintln(stdout, "{}")
		}
		return exitOK
	}

	res, err := backend.Diagnostics(ctx, engine.DiagnosticsRequest{
		Workspace:       workspace,
		Files:           payload.Files,
		Mode:            "delta",
		IncludeWarnings: *includeWarnings,
		TimeoutMs:       *timeoutMs,
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		return exitFailure
	}
	if res == nil {
		_, _ = fmt.Fprintf(stderr, "%s: empty diagnostics result\n", brand.BinaryName)
		return exitFailure
	}

	switch res.Status {
	case engine.StatusClean:
		return exitOK
	case engine.StatusFound:
		msg := formatHookDiagnostics(res, hookMaxOutputLines)
		if err := writeHookContext(stdout, harnessNorm, msg); err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: write hook output: %v\n", brand.BinaryName, err)
			return exitFailure
		}
		return exitOK
	default:
		msg := formatHookUnknown(res)
		if err := writeHookContext(stdout, harnessNorm, msg); err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: write hook output: %v\n", brand.BinaryName, err)
			return exitFailure
		}
		return exitOK
	}
}

// readHookPayload reads and parses an optional hook JSON document from r without failing on empty
// input or blocking on an interactive terminal.
func readHookPayload(r io.Reader) (hookPayload, error) {
	if r == nil {
		return hookPayload{}, nil
	}
	if f, ok := r.(*os.File); ok {
		if info, err := f.Stat(); err == nil && info.Mode()&os.ModeCharDevice != 0 {
			return hookPayload{}, nil
		}
	}
	raw, err := io.ReadAll(io.LimitReader(r, hookMaxStdinBytes))
	if err != nil {
		return hookPayload{}, err
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return hookPayload{}, nil
	}
	var root map[string]any
	if err := json.Unmarshal(trimmed, &root); err != nil {
		return hookPayload{}, err
	}
	return extractHookPayload(root), nil
}

func extractHookPayload(root map[string]any) hookPayload {
	var p hookPayload
	for _, k := range []string{"hook_event_name", "hookEventName", "event", "phase", "hook"} {
		if v := stringField(root, k); v != "" {
			if norm := normalizeHookPhase(v); norm != "" {
				p.Phase = norm
				break
			}
		}
	}
	for _, k := range []string{"workspace", "cwd", "working_directory", "workingDirectory", "directory", "project_dir", "projectDir"} {
		if v := stringField(root, k); v != "" {
			p.Workspace = v
			break
		}
	}
	for _, k := range []string{"tool_name", "toolName", "tool"} {
		if v := stringField(root, k); v != "" {
			p.ToolName = v
			break
		}
	}

	seen := make(map[string]struct{})
	addFile := func(path string) {
		path = strings.TrimSpace(path)
		if path == "" {
			return
		}
		if _, dup := seen[path]; dup {
			return
		}
		seen[path] = struct{}{}
		p.Files = append(p.Files, path)
	}

	collectFilesFromMap(root, addFile)
	for _, k := range []string{"tool_input", "toolInput", "input", "args", "arguments"} {
		val, ok := root[k]
		if !ok || val == nil {
			continue
		}
		switch typed := val.(type) {
		case map[string]any:
			collectFilesFromMap(typed, addFile)
		case string:
			var nested map[string]any
			if err := json.Unmarshal([]byte(typed), &nested); err == nil {
				collectFilesFromMap(nested, addFile)
			}
		}
	}
	return p
}

func collectFilesFromMap(m map[string]any, add func(string)) {
	for _, k := range []string{"file_path", "filePath", "path", "file", "target_file", "targetFile", "filename"} {
		if v := stringField(m, k); v != "" {
			add(v)
		}
	}
	if rawFiles, ok := m["files"]; ok {
		switch typed := rawFiles.(type) {
		case string:
			add(typed)
		case []any:
			for _, item := range typed {
				if s, ok := item.(string); ok {
					add(s)
				}
			}
		}
	}
	if rawEdits, ok := m["edits"]; ok {
		if edits, ok := rawEdits.([]any); ok {
			for _, item := range edits {
				if em, ok := item.(map[string]any); ok {
					collectFilesFromMap(em, add)
				}
			}
		}
	}
}

func stringField(m map[string]any, key string) string {
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	s, ok := v.(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(s)
}

func normalizeHookPhase(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "pre", "pretooluse", "pre_tool_use", "before", "tool.execute.before", "tool_call":
		return "pre"
	case "post", "posttooluse", "post_tool_use", "after", "tool.execute.after", "tool_result":
		return "post"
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
		// claude and codex
		return writeCompactJSON(w, hookSpecificOutputEnvelope{
			HookSpecificOutput: hookSpecificOutputBody{
				HookEventName:     "PostToolUse",
				AdditionalContext: text,
			},
		})
	}
}
