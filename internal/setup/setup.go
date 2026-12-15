// Package setup connects the webtile-focus MCP server, manages the embedded agent SKILL.md files,
// and configures the optional daily update check across supported coding agent harnesses.
package setup

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/webtile-oss/focus/internal/brand"
)

// Process exit codes returned by Run.
const (
	// ExitOK reports that every requested setup action succeeded or the user declined changes.
	ExitOK = 0
	// ExitFailure reports that at least one harness, skill, or update-check operation failed.
	ExitFailure = 1
	// ExitUsage reports invalid options or a refused root invocation.
	ExitUsage = 2
)

// setupServerName is the MCP server key registered in every harness.
var setupServerName = brand.MCPServerName()

const (
	setupMCPArg      = "mcp"
	setupBareCommand = brand.BinaryName
)

// setupToolTimeout bounds one harness command so a hung CLI cannot stall setup. Tests may shorten it.
var setupToolTimeout = 60 * time.Second

// setupWaitDelay bounds how long setup waits for output pipes after a timed-out harness command is killed.
const setupWaitDelay = time.Second

// Options controls one invocation of Run.
type Options struct {
	// Yes applies planned changes without prompting on the controlling terminal.
	Yes bool
	// DryRun prints planned commands and file changes without running commands or touching files.
	DryRun bool
	// Undo removes the webtile-focus MCP server, managed SKILL.md files, and update-check setting.
	Undo bool
	// AllowRoot permits running when Env.Euid == 0.
	AllowRoot bool
	// Harness is a comma-separated list of harnesses to target (empty selects all).
	Harness string
	// UpdateCheck explicitly sets the daily release check preference to "on" or "off" (empty leaves it unset).
	UpdateCheck string
	// Skill selects where SKILL.md is managed: "user" (default when empty), "project", or "off".
	Skill string
	// Hooks is "on" to wire the silent PreToolUse and PostToolUse diagnostics hooks, "off" to skip them, or empty.
	Hooks string
	// PiExposure optionally sets Pi's MCP exposure mode ("codemode", "deferred", "direct", or "hidden").
	PiExposure string
}

// CommandResult holds the captured stdout, stderr, and exit code of one harness CLI invocation.
type CommandResult struct {
	// Stdout is the standard output written by the command.
	Stdout string
	// Stderr is the standard error written by the command.
	Stderr string
	// ExitCode is the process exit status (0 for success).
	ExitCode int
}

// describe returns an error naming reason with the command's own diagnostic text (stderr preferred).
func (r CommandResult) describe(reason string) error {
	text := strings.TrimSpace(r.Stderr)
	if text == "" {
		text = strings.TrimSpace(r.Stdout)
	}
	if text == "" {
		return errors.New(reason)
	}
	return fmt.Errorf("%s: %s", reason, text)
}

// Env supplies host hooks read and called by Run and CheckHarnesses. DefaultEnv returns the real host;
// tests supply an isolated Env backed by t.TempDir().
type Env struct {
	// Home is the user's home directory, holding agent skills dirs and Cursor's fallback config.
	Home string
	// UserConfigDir returns the user's configuration directory, as os.UserConfigDir does.
	UserConfigDir func() (string, error)
	// UserCacheDir returns the user's cache directory, as os.UserCacheDir does. Setup creates its
	// isolated empty working directory under <cache>/webtile/focus so project config never leaks
	// into harness commands.
	UserCacheDir func() (string, error)
	// Cwd is the caller's working directory, used to detect other-scope entries and project skills.
	Cwd string
	// Getenv reads an environment variable, as os.Getenv does.
	Getenv func(string) string
	// LookPath resolves a command name on PATH, as exec.LookPath does.
	LookPath func(string) (string, error)
	// Executable returns the path of the running binary, as os.Executable does.
	Executable func() (string, error)
	// Argv0 is the argv[0] the binary was started with.
	Argv0 string
	// Euid is the effective user ID, or -1 on platforms without one.
	Euid int
	// OpenTerminal opens the controlling terminal for confirmation prompts.
	OpenTerminal func() (io.ReadCloser, error)
	// Now returns the current time, used to timestamp Cursor backup files.
	Now func() time.Time
	// RunCommand executes a harness CLI binary with args in dir and returns its captured output.
	RunCommand func(ctx context.Context, dir, bin string, args []string) (CommandResult, error)
}

// DefaultEnv returns an Env backed by the real host operating system.
func DefaultEnv() Env {
	home, err := os.UserHomeDir()
	if err != nil {
		home = ""
	}
	argv0 := ""
	if len(os.Args) > 0 {
		argv0 = os.Args[0]
	}
	cwd, err := os.Getwd()
	if err != nil {
		cwd = ""
	}
	return Env{
		Home:          home,
		UserConfigDir: os.UserConfigDir,
		UserCacheDir:  os.UserCacheDir,
		Cwd:           cwd,
		Getenv:        os.Getenv,
		LookPath:      exec.LookPath,
		Executable:    os.Executable,
		Argv0:         argv0,
		Euid:          effectiveUID(),
		OpenTerminal:  openControllingTerminal,
		Now:           time.Now,
		RunCommand:    defaultRunCommand,
	}
}

func (e Env) getenv(key string) string {
	if e.Getenv == nil {
		return ""
	}
	return e.Getenv(key)
}

func (e Env) lookPath(file string) (string, error) {
	if e.LookPath == nil {
		return "", exec.ErrNotFound
	}
	return e.LookPath(file)
}

func (e Env) executable() (string, error) {
	if e.Executable == nil {
		return "", errors.New("executable path hook is not configured")
	}
	return e.Executable()
}

func (e Env) userConfigDir() (string, error) {
	if e.UserConfigDir == nil {
		return "", errors.New("user config directory hook is not configured")
	}
	return e.UserConfigDir()
}

func (e Env) userCacheDir() (string, error) {
	if e.UserCacheDir == nil {
		return "", errors.New("user cache directory hook is not configured")
	}
	return e.UserCacheDir()
}

func (e Env) openTerminal() (io.ReadCloser, error) {
	if e.OpenTerminal == nil {
		return nil, errors.New("no controlling terminal")
	}
	return e.OpenTerminal()
}

func (e Env) now() time.Time {
	if e.Now == nil {
		return time.Now()
	}
	return e.Now()
}

func (e Env) runCommand(ctx context.Context, dir, bin string, args []string) (CommandResult, error) {
	if e.RunCommand == nil {
		return defaultRunCommand(ctx, dir, bin, args)
	}
	return e.RunCommand(ctx, dir, bin, args)
}

// HarnessStatus reports whether webtile-focus is connected to one agent harness. It is returned by
// CheckHarnesses for diagnostic commands such as `webtile-focus doctor`.
type HarnessStatus struct {
	// Name is the --harness identifier ("claude", "codex", "grok", "pi", or "opencode").
	Name string
	// Label is the human-readable harness name (for example "Claude Code (claude)").
	Label string
	// Installed reports whether the harness CLI (or Cursor fallback folder for grok) was found.
	Installed bool
	// Connected reports whether webtile-focus is registered in the harness's managed scope.
	Connected bool
	// OtherScope names another scope (such as "local" or "project") that holds webtile-focus.
	OtherScope string
	// Via describes how the harness was inspected ("cli", "cursor-json", or "" when not installed).
	Via string
	// SkillInstalled reports whether a managed SKILL.md exists in this harness's user skills directory.
	SkillInstalled bool
	// Detail is a concise human-readable status summary.
	Detail string
	// Err holds any error encountered while inspecting the harness.
	Err error
}

// ValidHarnesses returns a fresh slice of supported canonical --harness values in canonical order.
func ValidHarnesses() []string {
	names := make([]string, len(setupTools))
	for i, tool := range setupTools {
		names[i] = tool.name
	}
	return names
}

// setupState describes what setup found for one target and what it plans to do.
type setupState int

const (
	// setupStateUnknown is the zero value sentinel so an uninitialized plan is never treated as a change.
	setupStateUnknown setupState = iota
	// setupChange means the target will be added, updated, or removed.
	setupChange
	// setupUnchanged means the target is already in the desired state.
	setupUnchanged
	// setupSkipped means the target is unavailable or preserved untouched; detail explains why.
	setupSkipped
	// setupManual means the change must be performed manually; detail prints the instruction.
	setupManual
	// setupFailed means setup could not inspect the target, so it will not modify it.
	setupFailed
)

// setupPlan is the planned action for one harness or skill target.
type setupPlan struct {
	label  string
	state  setupState
	verb   string
	detail string
	steps  []setupStep
	next   string
}

// setupStep is one command or file mutation in a setupPlan.
type setupStep struct {
	show string
	run  func(ctx context.Context) error
}

// setupRun carries resolved settings for one setup invocation into planning and execution.
type setupRun struct {
	env        Env
	command    string
	dry        bool
	undo       bool
	piExposure string
	// isolated is the empty directory every harness command runs in so caller folder config does
	// not affect global/user checks. Empty on dry runs.
	isolated string
}

func (r setupRun) toolAddArgs(tool setupTool) []string {
	if tool.name == "pi" {
		return piAddArgsWithExposure(r.command, r.piExposure)
	}
	return tool.addArgs(r.command)
}

// Run executes `webtile-focus setup` with opts against env, writing user-facing plan/status output
// to stdout and prompts/errors to stderr. It returns ExitOK (0), ExitFailure (1), or ExitUsage (2).
func Run(ctx context.Context, opts Options, env Env, stdout, stderr io.Writer) int {
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}

	if opts.UpdateCheck != "" {
		if opts.UpdateCheck != "on" && opts.UpdateCheck != "off" {
			_, _ = fmt.Fprintf(stderr, "%s: --update-check must be on or off, got %q\n", brand.BinaryName, opts.UpdateCheck)
			return ExitUsage
		}
		if opts.Undo {
			_, _ = fmt.Fprintf(stderr, "%s: --update-check cannot be used with --undo\n", brand.BinaryName)
			return ExitUsage
		}
	}

	skillScope := opts.Skill
	if skillScope == "" {
		skillScope = SkillScopeUser
	}
	switch skillScope {
	case SkillScopeUser, SkillScopeProject, SkillScopeOff:
	default:
		_, _ = fmt.Fprintf(stderr, "%s: --skill must be user, project or off, got %q\n", brand.BinaryName, skillScope)
		return ExitUsage
	}

	hooksMode := strings.ToLower(strings.TrimSpace(opts.Hooks))
	switch hooksMode {
	case "", hooksOn, "off":
	default:
		_, _ = fmt.Fprintf(stderr, "%s: --hooks must be on or off, got %q\n", brand.BinaryName, opts.Hooks)
		return ExitUsage
	}

	piExposure := strings.ToLower(strings.TrimSpace(opts.PiExposure))
	switch piExposure {
	case "", "codemode", "deferred", "direct", "hidden":
	default:
		_, _ = fmt.Fprintf(stderr, "%s: --pi-exposure must be codemode, deferred, direct, or hidden, got %q\n", brand.BinaryName, opts.PiExposure)
		return ExitUsage
	}

	tools, err := selectSetupTools(opts.Harness)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		return ExitUsage
	}

	if env.Euid == 0 && !opts.AllowRoot {
		_, _ = fmt.Fprintf(stderr, "%s: setup refuses to run as root because it would configure root's agents; run it as your user, or pass --allow-root\n", brand.BinaryName)
		return ExitUsage
	}

	command, err := setupCommand(env)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		return ExitFailure
	}

	run := setupRun{env: env, command: command, dry: opts.DryRun, undo: opts.Undo, piExposure: piExposure}
	if !opts.DryRun {
		isolated, mkErr := createSetupFolder(env)
		if mkErr != nil {
			_, _ = fmt.Fprintf(stderr, "%s: setup: cannot create an empty folder for the tool commands: %v\n", brand.BinaryName, mkErr)
			return ExitFailure
		}
		defer removeSetupFolder(stderr, isolated)
		run.isolated = isolated
	}

	plans := make([]setupPlan, 0, len(tools)+len(skillDirSpecs)+len(jsonHookHarnesses))
	for _, tool := range tools {
		plans = append(plans, run.planTool(ctx, tool))
	}
	plans = append(plans, run.planSkills(tools, skillScope)...)
	switch {
	case opts.Undo:
		plans = append(plans, run.planHooks(tools, false)...)
	case hooksMode == hooksOn:
		plans = append(plans, run.planHooks(tools, true)...)
	}
	writeSetupPlan(stdout, command, plans)

	failures := countSetupState(plans, setupFailed)
	ucPlan := planUpdateCheck(env, updateCheckRequest{
		value: opts.UpdateCheck,
		yes:   opts.Yes,
		undo:  opts.Undo,
		dry:   opts.DryRun,
	}, stdout)
	if ucPlan.failed {
		failures++
	}

	if opts.DryRun {
		_, _ = fmt.Fprintln(stdout, "dry run: no tool command was run and no file was changed. The already-added checks and the opencode version check run only on a real run.")
		return setupExit(failures)
	}

	changes := countSetupState(plans, setupChange)
	if opts.Undo {
		settingExists := ucPlan.action == updateCheckRemove
		if changes == 0 && !settingExists {
			_, _ = fmt.Fprintln(stdout, "nothing to change")
			return finishSetup(stdout, plans, true, failures)
		}
		if !opts.Yes {
			tty, err := env.openTerminal()
			if err != nil {
				_, _ = fmt.Fprintf(stdout, "No terminal to answer on, so nothing was changed. %s\n", setupNoTerminalHint(command, true, opts.Harness, skillScope, runtime.GOOS))
				return setupExit(failures)
			}
			defer func() { _ = tty.Close() }()
			question := "Remove " + setupServerName + " from these tools?"
			if changes == 0 {
				question = "Remove the " + brand.BinaryName + " update-check setting?"
			}
			if !askSetupReader(stderr, bufio.NewReader(tty), question) {
				_, _ = fmt.Fprintln(stdout, "Nothing was changed.")
				return setupExit(failures)
			}
		}
		failures += applySetupPlans(ctx, plans, true, stdout, stderr)
		if settingExists && removeUpdateCheck(ucPlan.path, stdout) {
			failures++
		}
		return finishSetup(stdout, plans, true, failures)
	}

	if changes == 0 {
		switch ucPlan.action {
		case updateCheckWrite:
			if writeUpdateCheck(ucPlan.path, true, ucPlan.envValue, false, stdout) {
				failures++
			}
		case updateCheckAsk:
			tty, err := env.openTerminal()
			if err != nil {
				_, _ = fmt.Fprintln(stdout, updateCheckNoTerminalLine)
				_, _ = fmt.Fprintln(stdout, "nothing to change")
			} else {
				defer func() { _ = tty.Close() }()
				if askAndWriteUpdateCheck(ucPlan, bufio.NewReader(tty), stdout, stderr) {
					failures++
				}
			}
		case updateCheckDone, updateCheckRemove, updateCheckUnknown:
			if !ucPlan.written {
				_, _ = fmt.Fprintln(stdout, "nothing to change")
			}
		default:
			_, _ = fmt.Fprintf(stdout, "update check: unexpected action %d\n", ucPlan.action)
		}
		return finishSetup(stdout, plans, false, failures)
	}

	var ttyReader *bufio.Reader
	if !opts.Yes {
		tty, err := env.openTerminal()
		if err != nil {
			if ucPlan.action == updateCheckAsk {
				_, _ = fmt.Fprintln(stdout, updateCheckNoTerminalLine)
			}
			hint := setupNoTerminalHint(command, false, opts.Harness, skillScope, runtime.GOOS)
			if ucPlan.written {
				_, _ = fmt.Fprintf(stdout, "No terminal to answer on, so no tools were changed. %s\n", hint)
			} else {
				_, _ = fmt.Fprintf(stdout, "No terminal to answer on, so nothing was changed. %s\n", hint)
			}
			return setupExit(failures)
		}
		defer func() { _ = tty.Close() }()
		ttyReader = bufio.NewReader(tty)
		if !askSetupReader(stderr, ttyReader, "Add "+setupServerName+" to these tools?") {
			if ucPlan.written {
				_, _ = fmt.Fprintln(stdout, "No tools were changed.")
			} else {
				_, _ = fmt.Fprintln(stdout, "Nothing was changed.")
			}
			return setupExit(failures)
		}
	}

	failures += applySetupPlans(ctx, plans, false, stdout, stderr)
	switch ucPlan.action {
	case updateCheckWrite:
		if writeUpdateCheck(ucPlan.path, true, ucPlan.envValue, false, stdout) {
			failures++
		}
	case updateCheckAsk:
		if askAndWriteUpdateCheck(ucPlan, ttyReader, stdout, stderr) {
			failures++
		}
	default:
		// updateCheckDone, updateCheckRemove, or updateCheckUnknown require no further write.
	}
	return finishSetup(stdout, plans, false, failures)
}

// CheckHarnesses inspects all supported harnesses without modifying any configuration or files.
// It returns one HarnessStatus per harness in ValidHarnesses order.
func CheckHarnesses(ctx context.Context, env Env) []HarnessStatus {
	isolated, mkErr := createSetupFolder(env)
	if mkErr == nil {
		defer func() { _ = os.Remove(isolated) }()
	}
	run := setupRun{env: env, isolated: isolated}

	statuses := make([]HarnessStatus, 0, len(setupTools))
	for _, tool := range setupTools {
		statuses = append(statuses, run.checkHarness(ctx, tool, mkErr))
	}
	return statuses
}

func (r setupRun) checkHarness(ctx context.Context, tool setupTool, isolatedErr error) HarnessStatus {
	st := HarnessStatus{
		Name:           tool.name,
		Label:          tool.label,
		SkillInstalled: r.userSkillInstalled(tool),
	}

	bin, err := r.env.lookPath(tool.bin)
	if err != nil {
		if tool.cursorFallback {
			return r.checkCursorHarness(st)
		}
		st.Detail = "not installed"
		return st
	}

	st.Installed = true
	st.Via = "cli"
	if isolatedErr != nil {
		st.Err = fmt.Errorf("create isolated folder: %w", isolatedErr)
		st.Detail = "could not inspect: " + st.Err.Error()
		return st
	}

	res, err := r.env.runCommand(ctx, r.isolated, bin, tool.checkArgs)
	if err != nil {
		st.Err = err
		st.Detail = "could not read state: " + err.Error()
		return st
	}
	found, err := tool.present(res)
	if err != nil {
		st.Err = err
		st.Detail = fmt.Sprintf("could not read %s's %s: %v", tool.bin, tool.listName, err)
		return st
	}
	st.Connected = found.registered
	st.OtherScope = r.callerFolderScope(ctx, tool, bin, found)
	switch {
	case st.Connected && st.OtherScope != "":
		st.Detail = fmt.Sprintf("connected (also in %s scope)", st.OtherScope)
	case st.Connected:
		st.Detail = "connected"
	case st.OtherScope != "":
		st.Detail = fmt.Sprintf("not connected in managed scope (found in %s scope)", st.OtherScope)
	default:
		st.Detail = "not connected"
	}
	return st
}

func (r setupRun) checkCursorHarness(st HarnessStatus) HarnessStatus {
	if r.env.Home == "" {
		st.Detail = "not installed"
		return st
	}
	dir := filepath.Join(r.env.Home, ".cursor")
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		st.Detail = "not installed"
		return st
	}
	st.Installed = true
	st.Via = "cursor-json"
	path := filepath.Join(dir, "mcp.json")
	file, err := loadCursorMCP(path)
	if err != nil {
		st.Err = err
		st.Detail = err.Error()
		return st
	}
	registered, err := file.registered()
	if err != nil {
		st.Err = err
		st.Detail = err.Error()
		return st
	}
	st.Connected = registered
	if registered {
		st.Detail = "connected via " + path
	} else {
		st.Detail = "not connected (" + path + ")"
	}
	return st
}

// applySetupPlans runs the planned add, update, or remove steps for each plan in setupChange state
// and returns how many targets failed.
func applySetupPlans(ctx context.Context, plans []setupPlan, undo bool, stdout, stderr io.Writer) int {
	failures := 0
	for _, p := range plans {
		if p.state != setupChange {
			continue
		}
		err := runSetupSteps(ctx, p.steps)
		switch {
		case errors.Is(err, errAlreadyAdded):
			_, _ = fmt.Fprintf(stdout, "%s: already added, not touched\n", p.label)
		case errors.Is(err, errNotAdded):
			_, _ = fmt.Fprintf(stdout, "%s: not added, nothing to remove\n", p.label)
		case err != nil:
			failures++
			_, _ = fmt.Fprintf(stdout, "%s: failed\n", p.label)
			_, _ = fmt.Fprintf(stderr, "%s: setup: %s: %v\n", brand.BinaryName, p.label, err)
		case undo:
			_, _ = fmt.Fprintf(stdout, "%s: removed\n", p.label)
		case p.verb == "update":
			_, _ = fmt.Fprintf(stdout, "%s: updated\n", p.label)
		default:
			_, _ = fmt.Fprintf(stdout, "%s: added\n", p.label)
		}
	}
	return failures
}

// finishSetup prints next-step hints for connected harnesses and returns the final exit code.
func finishSetup(stdout io.Writer, plans []setupPlan, undo bool, failures int) int {
	if undo {
		return setupExit(failures)
	}
	for _, p := range plans {
		connected := p.state == setupUnchanged || (p.state == setupChange && p.verb == "add")
		if connected && p.next != "" {
			_, _ = fmt.Fprintf(stdout, "Next: %s, then ask it to check diagnostics or find references in your repo.\n", p.next)
		}
	}
	return setupExit(failures)
}

// setupExit returns ExitFailure when any failure occurred and ExitOK otherwise.
func setupExit(failures int) int {
	if failures > 0 {
		return ExitFailure
	}
	return ExitOK
}

// setupQuoteShellArg quotes value as one argument for the shell on goos.
func setupQuoteShellArg(value, goos string) (string, bool) {
	if goos == "windows" {
		if strings.Contains(value, `"`) {
			return "", false
		}
		return `"` + value + `"`, true
	}
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'", true
}

// setupRerunArgs returns arguments that repeat setup non-interactively with --yes.
func setupRerunArgs(undo bool, harness, skill, goos string) (string, bool) {
	parts := []string{"setup"}
	if undo {
		parts = append(parts, "--undo")
	}
	if harness != "" {
		quoted, ok := setupQuoteShellArg(harness, goos)
		if !ok {
			return "", false
		}
		parts = append(parts, "--harness", quoted)
	}
	if skill != "" && skill != SkillScopeUser {
		parts = append(parts, "--skill", skill)
	}
	parts = append(parts, "--yes")
	return strings.Join(parts, " "), true
}

// setupRerunHint formats the shell command that re-runs setup non-interactively on goos.
func setupRerunHint(command string, undo bool, harness, skill, goos string) (hint string, ok bool) {
	args, ok := setupRerunArgs(undo, harness, skill, goos)
	if !ok {
		return "", false
	}
	if command == setupBareCommand {
		return setupBareCommand + " " + args, true
	}
	quoted, ok := setupQuoteShellArg(command, goos)
	if !ok {
		return "", false
	}
	if goos == "windows" {
		return "& " + quoted + " " + args, true
	}
	return quoted + " " + args, true
}

// setupNoTerminalHint returns the instruction shown when setup cannot open a controlling terminal.
func setupNoTerminalHint(command string, undo bool, harness, skill, goos string) string {
	if hint, ok := setupRerunHint(command, undo, harness, skill, goos); ok {
		return "Run: " + hint
	}
	args, ok := setupRerunArgs(undo, harness, skill, goos)
	if !ok {
		return "This command has a double quote, which the hint cannot quote. Run setup again with --yes."
	}
	return "This binary's path has a double quote, which the hint cannot quote. Run setup from the folder " +
		filepath.Dir(command) + ` instead, with: .\` + filepath.Base(command) + " " + args
}

// selectSetupTools returns the harnesses named by list in setupTools order. Empty or "all" selects all.
func selectSetupTools(list string) ([]setupTool, error) {
	trimmed := strings.TrimSpace(list)
	if trimmed == "" || strings.EqualFold(trimmed, "all") {
		return setupTools, nil
	}
	wanted := make(map[string]bool)
	for raw := range strings.SplitSeq(list, ",") {
		name := strings.ToLower(strings.TrimSpace(raw))
		if name == "all" {
			return setupTools, nil
		}
		matched := ""
		for _, tool := range setupTools {
			if tool.matches(name) {
				matched = tool.name
				break
			}
		}
		if matched == "" {
			return nil, fmt.Errorf("unknown harness %q (expected claude, agy, codex, grok, cursor, pi, opencode, or all)", name)
		}
		wanted[matched] = true
	}
	var selected []setupTool
	for _, tool := range setupTools {
		if wanted[tool.name] {
			selected = append(selected, tool)
		}
	}
	return selected, nil
}

// setupCommand returns the command registered in agent harnesses for this binary. It prefers the
// bare binary name when PATH resolves it to this exact executable, so the registration survives
// updates; otherwise it returns the absolute started path (preserving symlinks like Homebrew).
func setupCommand(env Env) (string, error) {
	exe, err := env.executable()
	if err != nil {
		return "", fmt.Errorf("cannot locate this binary: %w", err)
	}
	if found, err := env.lookPath(setupBareCommand); err == nil && sameFile(found, exe) {
		return setupBareCommand, nil
	}
	started := env.Argv0
	if started != "" && !strings.ContainsAny(started, `/\`) {
		resolved, err := env.lookPath(started)
		if err != nil {
			started = ""
		} else {
			started = resolved
		}
	}
	if started != "" {
		if abs, err := filepath.Abs(started); err == nil && sameFile(abs, exe) {
			return abs, nil
		}
	}
	return filepath.Abs(exe)
}

// sameFile reports whether a and b refer to the same file, following symlinks.
func sameFile(a, b string) bool {
	infoA, err := os.Stat(a)
	if err != nil {
		return false
	}
	infoB, err := os.Stat(b)
	if err != nil {
		return false
	}
	return os.SameFile(infoA, infoB)
}

// planTool determines the planned action for one harness. Dry runs invoke no harness CLI.
func (r setupRun) planTool(ctx context.Context, tool setupTool) setupPlan {
	bin, err := r.env.lookPath(tool.bin)
	if err != nil {
		if tool.cursorFallback {
			return r.planCursor(tool)
		}
		return setupPlan{label: tool.label, state: setupSkipped, detail: tool.bin + " is not on PATH"}
	}
	if r.dry {
		return r.planDry(tool, bin)
	}

	p := setupPlan{label: tool.label, next: tool.next}
	if tool.gate != nil && !r.undo {
		reason, err := tool.gate(ctx, r.env, r.isolated, bin)
		if err != nil {
			return failedPlan(p, "could not check the version: "+err.Error())
		}
		if reason != "" {
			p.state = setupSkipped
			p.detail = reason + ", or add it by hand with: " + quoteCommand(append([]string{tool.bin}, r.toolAddArgs(tool)...))
			return p
		}
	}

	res, err := r.env.runCommand(ctx, r.isolated, bin, tool.checkArgs)
	if err != nil {
		return failedPlan(p, "could not read the current state: "+err.Error())
	}
	found, err := tool.present(res)
	if err != nil {
		return failedPlan(p, fmt.Sprintf("could not read %s's %s: %v", tool.bin, tool.listName, err))
	}
	note := scopeNote(r.callerFolderScope(ctx, tool, bin, found))
	if r.undo {
		if !found.registered {
			p.state = setupUnchanged
			p.detail = withNote("not added, nothing to remove", note)
			return p
		}
		if tool.removeArgs == nil {
			p.state = setupManual
			p.detail = tool.manualRemove
			return p
		}
		p.state, p.verb = setupChange, "remove"
		p.detail = note
		p.steps = []setupStep{r.commandStep(tool, bin, "remove", tool.removeArgs)}
		return p
	}
	if found.registered {
		p.state = setupUnchanged
		p.detail = withNote("already added, not touched", note)
		return p
	}
	p.state, p.verb = setupChange, "add"
	p.detail = note
	p.steps = []setupStep{r.commandStep(tool, bin, "add", r.toolAddArgs(tool))}
	return p
}

// callerFolderScope returns the scope of a webtile-focus server visible in Env.Cwd but not in the
// isolated directory, or "" when none exists. Errors are ignored because the note is advisory.
func (r setupRun) callerFolderScope(ctx context.Context, tool setupTool, bin string, managed setupPresence) string {
	if r.env.Cwd == "" {
		return ""
	}
	res, err := r.env.runCommand(ctx, r.env.Cwd, bin, tool.checkArgs)
	if err != nil {
		return ""
	}
	here, err := tool.present(res)
	if err != nil {
		return ""
	}
	if here.otherScope != "" {
		return here.otherScope
	}
	if tool.folderScope != "" && here.registered && !managed.registered {
		return tool.folderScope
	}
	return ""
}

// withNote appends note to detail separated by "; ", or returns detail unchanged when note is "".
func withNote(detail, note string) string {
	if note == "" {
		return detail
	}
	return detail + "; " + note
}

// planDry returns the dry-run plan for an installed harness without running any CLI command.
func (r setupRun) planDry(tool setupTool, bin string) setupPlan {
	p := setupPlan{label: tool.label, state: setupChange, next: tool.next}
	args := r.toolAddArgs(tool)
	p.verb = "add"
	if r.undo {
		if tool.removeArgs == nil {
			p.state = setupManual
			p.detail = tool.manualRemove
			return p
		}
		args = tool.removeArgs
		p.verb = "remove"
	}
	p.detail = "whether " + setupServerName + " is already registered is checked on a real run"
	p.steps = []setupStep{r.commandStep(tool, bin, p.verb, args)}
	return p
}

// planCursor plans the Cursor ~/.cursor/mcp.json fallback for Grok Build when grok is not on PATH.
func (r setupRun) planCursor(tool setupTool) setupPlan {
	p := setupPlan{label: tool.label, next: tool.next}
	if r.env.Home == "" {
		p.state = setupSkipped
		p.detail = tool.bin + " is not on PATH and the home directory is unknown, so the Cursor configuration cannot be found"
		return p
	}
	dir := filepath.Join(r.env.Home, ".cursor")
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		p.state = setupSkipped
		p.detail = tool.bin + " is not on PATH and " + dir + " does not exist"
		return p
	}
	path := filepath.Join(dir, "mcp.json")
	file, err := loadCursorMCP(path)
	if err != nil {
		return failedPlan(p, err.Error())
	}
	registered, err := file.registered()
	if err != nil {
		return failedPlan(p, err.Error())
	}
	p.detail = tool.bin + " is not on PATH, so " + path + " is used"
	if r.undo {
		if !registered {
			p.state = setupUnchanged
			p.detail = "not added, nothing to remove"
			return p
		}
		p.state, p.verb = setupChange, "remove"
		p.steps = []setupStep{r.cursorStep(file, nil)}
		return p
	}
	if registered {
		p.state = setupUnchanged
		p.detail = "already added to " + path + ", not touched"
		return p
	}
	p.state, p.verb = setupChange, "add"
	p.steps = []setupStep{r.cursorStep(file, cursorEntry(r.command))}
	return p
}

// failedPlan marks p as setupFailed with reason.
func failedPlan(p setupPlan, reason string) setupPlan {
	p.state = setupFailed
	p.detail = reason
	return p
}

// errAlreadyAdded and errNotAdded represent idempotent no-op outcomes reported by harness CLIs.
var (
	errAlreadyAdded = errors.New("the server is already added")
	errNotAdded     = errors.New("the server is not added")
)

// createSetupFolder creates an empty temporary directory under <userCacheDir>/webtile/focus/ so
// harness commands run outside any project tree.
func createSetupFolder(env Env) (string, error) {
	cacheDir, err := env.userCacheDir()
	if err != nil {
		return "", err
	}
	if cacheDir == "" {
		return "", errors.New("user cache directory is empty")
	}
	parent := brand.DirPath(cacheDir)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return "", err
	}
	return os.MkdirTemp(parent, "setup-")
}

// removeSetupFolder deletes the empty isolated folder created by createSetupFolder.
func removeSetupFolder(stderr io.Writer, dir string) {
	if err := os.Remove(dir); err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: setup: could not remove the folder %s: %v\n", brand.BinaryName, dir, err)
	}
}

// commandStep returns the setupStep that runs args with bin in the isolated directory.
func (r setupRun) commandStep(tool setupTool, bin, verb string, args []string) setupStep {
	return setupStep{
		show: quoteCommand(append([]string{tool.bin}, args...)),
		run: func(ctx context.Context) error {
			res, err := r.env.runCommand(ctx, r.isolated, bin, args)
			if err != nil {
				return err
			}
			output := res.Stdout + res.Stderr
			if verb == "add" && tool.addedText != "" && strings.Contains(output, tool.addedText) {
				return errAlreadyAdded
			}
			if verb == "remove" && tool.missingText != "" && strings.Contains(output, tool.missingText) {
				return errNotAdded
			}
			if res.ExitCode != 0 {
				return res.describe(fmt.Sprintf("%s exited with status %d", tool.bin, res.ExitCode))
			}
			return nil
		},
	}
}

// cursorStep returns the setupStep that updates or removes mcpServers["webtile-focus"] in file.
func (r setupRun) cursorStep(file cursorMCPFile, entry map[string]any) setupStep {
	now := r.env.now()
	backup := cursorBackupPath(file.path, now)
	var show string
	switch {
	case entry == nil:
		show = fmt.Sprintf("back up %s to %s, then remove mcpServers.%s from %s", file.path, backup, setupServerName, file.path)
	case file.exists:
		show = fmt.Sprintf("back up %s to %s, then add mcpServers.%s to %s", file.path, backup, setupServerName, file.path)
	default:
		show = fmt.Sprintf("create %s with mcpServers.%s", file.path, setupServerName)
	}
	return setupStep{
		show: show,
		run: func(context.Context) error {
			current, err := loadCursorMCP(file.path)
			if err != nil {
				return err
			}
			updated, err := current.withServer(entry)
			if err != nil {
				return err
			}
			_, err = updated.save(now)
			return err
		},
	}
}

// runSetupSteps executes steps sequentially and stops at the first error.
func runSetupSteps(ctx context.Context, steps []setupStep) error {
	for _, step := range steps {
		if err := step.run(ctx); err != nil {
			return err
		}
	}
	return nil
}

// countSetupState counts plans currently in state.
func countSetupState(plans []setupPlan, state setupState) int {
	n := 0
	for _, p := range plans {
		if p.state == state {
			n++
		}
	}
	return n
}

// writeSetupPlan writes the registered command and planned actions to w.
func writeSetupPlan(w io.Writer, command string, plans []setupPlan) {
	_, _ = fmt.Fprintf(w, "command: %s\n", describeSetupCommand(command))
	for _, p := range plans {
		switch p.state {
		case setupChange:
			header := fmt.Sprintf("%s: %s", p.label, p.verb)
			if p.detail != "" {
				header += " (" + p.detail + ")"
			}
			_, _ = fmt.Fprintln(w, header)
			for _, step := range p.steps {
				_, _ = fmt.Fprintf(w, "    %s\n", step.show)
			}
		case setupUnchanged:
			_, _ = fmt.Fprintf(w, "%s: %s\n", p.label, p.detail)
		case setupSkipped:
			_, _ = fmt.Fprintf(w, "%s: skipped, %s\n", p.label, p.detail)
		case setupManual:
			_, _ = fmt.Fprintf(w, "%s: by hand, %s\n", p.label, p.detail)
		case setupFailed:
			_, _ = fmt.Fprintf(w, "%s: failed, %s\n", p.label, p.detail)
		case setupStateUnknown:
			_, _ = fmt.Fprintf(w, "%s: unknown state\n", p.label)
		default:
			_, _ = fmt.Fprintf(w, "%s: unexpected state %d\n", p.label, p.state)
		}
	}
}

// describeSetupCommand explains why setup registers command.
func describeSetupCommand(command string) string {
	if command == setupBareCommand {
		return brand.BinaryName + " (PATH resolves it to this binary, so the name survives updates)"
	}
	return command + " (this binary; " + brand.BinaryName + " is not on PATH as this binary)"
}

// quoteCommand formats argv for display, quoting arguments containing spaces or tabs.
func quoteCommand(argv []string) string {
	parts := make([]string, len(argv))
	for i, arg := range argv {
		if strings.ContainsAny(arg, " \t") {
			parts[i] = `"` + arg + `"`
		} else {
			parts[i] = arg
		}
	}
	return strings.Join(parts, " ")
}

// askSetupReader writes question on stderr and reads one answer line from r. Empty, "y", or "yes"
// means true; any other answer or EOF means false.
func askSetupReader(stderr io.Writer, r *bufio.Reader, question string) bool {
	_, _ = fmt.Fprintf(stderr, "%s [Y/n] ", question)
	line, err := r.ReadString('\n')
	if err != nil && line == "" {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "", "y", "yes":
		return true
	default:
		return false
	}
}
