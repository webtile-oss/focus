// Package setup connects the webtile-focus MCP server, manages the embedded agent SKILL.md files,
// wires optional editor hooks, and configures the opt-in daily update check across supported coding
// agent harnesses.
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
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/webtile-oss/focus/internal/brand"
	"github.com/webtile-oss/focus/internal/harnesscan"
)

// Process exit codes returned by Run.
const (
	// ExitOK reports that every requested setup action succeeded or the user declined changes.
	ExitOK = 0
	// ExitFailure reports that at least one harness, skill, hook, or update-check operation failed.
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
	// Undo removes the webtile-focus MCP server, managed SKILL.md files, managed hooks, and update-check setting.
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

// ansiEscapePattern matches ANSI CSI, OSC, and ESC control sequences emitted by terminal-oriented
// harness CLIs so relayed error messages remain readable in plain logs and summaries.
var ansiEscapePattern = regexp.MustCompile(`\x1b(?:\[[0-?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\)|[ -/]+[@-~]|[@-Z\\-_])`)

// stripANSI removes ANSI terminal escape sequences from s.
func stripANSI(s string) string {
	if !strings.ContainsRune(s, '\x1b') {
		return s
	}
	return ansiEscapePattern.ReplaceAllString(s, "")
}

// describe returns an error naming reason with the command's own diagnostic text (stderr preferred),
// stripped of ANSI escape sequences.
func (r CommandResult) describe(reason string) error {
	text := strings.TrimSpace(stripANSI(r.Stderr))
	if text == "" {
		text = strings.TrimSpace(stripANSI(r.Stdout))
	}
	if text == "" {
		return errors.New(reason)
	}
	return fmt.Errorf("%s: %s", reason, text)
}

// Env supplies host hooks read and called by Run, InspectHarnesses, and CheckHarnesses. DefaultEnv
// returns the real host; tests supply an isolated Env backed by t.TempDir().
type Env struct {
	// Home is the user's home directory, holding agent skills dirs and harness configs.
	Home string
	// UserConfigDir returns the user's configuration directory, as os.UserConfigDir does.
	UserConfigDir func() (string, error)
	// UserCacheDir returns the user's cache directory, as os.UserCacheDir does. Setup creates its
	// isolated empty working directory under <cache>/webtile/focus lazily only when a harness CLI
	// command is actually executed so project config never leaks into harness commands.
	UserCacheDir func() (string, error)
	// Cwd is the caller's working directory, used to resolve relative config-dir variables, detect
	// other-scope entries, and place project skills.
	Cwd string
	// Getenv reads an environment variable, as os.Getenv does.
	Getenv func(string) string
	// Environ returns the environment as KEY=value entries, as os.Environ does. Nil means os.Environ.
	Environ func() []string
	// GOOS is the target operating system name, as runtime.GOOS reports it. Empty means runtime.GOOS.
	GOOS string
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
	// Now returns the current time, used to timestamp backup files.
	Now func() time.Time
	// RunCommand executes a harness CLI binary with args in dir using environ and returns its output.
	// Setup runs a harness CLI only to apply add/remove, check opencode's version right before add,
	// or verify opencode config after add — never during planning, doctor, dry-run, or no-op undo.
	RunCommand func(ctx context.Context, dir, bin string, args, environ []string) (CommandResult, error)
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
		Environ:       os.Environ,
		GOOS:          runtime.GOOS,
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
	run := e.RunCommand
	if run == nil {
		run = defaultRunCommand
	}
	return run(ctx, dir, bin, args, e.childEnv())
}

// HarnessStatus reports whether webtile-focus is connected to one agent harness. It is returned by
// InspectHarnesses and CheckHarnesses for diagnostic commands such as `webtile-focus doctor`.
type HarnessStatus struct {
	// Name is the --harness identifier ("claude", "agy", "codex", "grok", "pi", or "opencode").
	Name string
	// Label is the human-readable harness name (for example "Claude Code (claude)").
	Label string
	// Installed reports whether the harness CLI (or Cursor fallback folder for grok) was found.
	Installed bool
	// Connected reports whether webtile-focus is registered and runnable in the harness's managed scope.
	Connected bool
	// OtherScope names another scope (such as "local" or "project") that holds webtile-focus.
	OtherScope string
	// Via describes how the harness was inspected ("cli", "cursor-json", or "" when not installed).
	Via string
	// SkillInstalled reports whether a managed SKILL.md exists in this harness's user skills directory.
	SkillInstalled bool
	// Detail is a concise human-readable status summary.
	Detail string
	// Broken reports a registration that the harness cannot start (such as an ENOENT command).
	Broken bool
	// Findings lists the warning and error findings reported by the read-only harness scan.
	Findings []harnesscan.Finding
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

// setupPlan is the planned action for one harness, skill, or hook target.
type setupPlan struct {
	label  string
	state  setupState
	verb   string
	detail string
	steps  []setupStep
	next   string
	notes  []string
}

// setupStep is one command or file mutation in a setupPlan.
type setupStep struct {
	show     string
	run      func(ctx context.Context) error
	runNotes func(ctx context.Context) ([]string, error)
}

// isolatedFolder creates the empty temporary working directory lazily on the first harness CLI
// command so planning, doctor, dry runs, and no-op undos never touch the filesystem.
type isolatedFolder struct {
	env Env
	dir string
}

func (f *isolatedFolder) path() (string, error) {
	if f.dir != "" {
		return f.dir, nil
	}
	d, err := createSetupFolder(f.env)
	if err != nil {
		return "", fmt.Errorf("cannot create an empty folder for the tool commands: %w", err)
	}
	f.dir = d
	return d, nil
}

func (f *isolatedFolder) cleanup(stderr io.Writer) {
	if f.dir != "" {
		removeSetupFolder(stderr, f.dir)
		f.dir = ""
	}
}

// setupRun carries resolved settings for one setup invocation into planning and execution.
type setupRun struct {
	env           Env
	command       string
	skillCommand  string
	scan          harnesscan.Result
	dry           bool
	undo          bool
	piExposure    string
	explicitTools map[string]bool
	isolated      *isolatedFolder
}

// piAdapterDefaultExposure is the Pi MCP exposure mode Focus defaults to when pi-mcp-adapter is
// detected in Pi's settings.json and --pi-exposure was not explicitly passed. Deferred maps to
// directTools: "search" (0 Turn-1 schema tokens while webtile-focus.ts hooks remain active).
const piAdapterDefaultExposure = "deferred"

// effectivePiExposure returns the Pi --exposure value to pass to `pi mcp add`: explicit
// --pi-exposure always wins; otherwise when pi-mcp-adapter is installed Focus defaults to
// "deferred"; otherwise empty (Pi built-in codemode default).
func (r setupRun) effectivePiExposure() string {
	if r.piExposure != "" {
		return r.piExposure
	}
	if h := r.scan.Harness("pi"); h != nil && h.PiMCPAdapterInstalled {
		return piAdapterDefaultExposure
	}
	return ""
}

func (r setupRun) toolAddArgs(tool setupTool) []string {
	if tool.name == "pi" {
		return piAddArgsWithExposure(r.command, r.effectivePiExposure())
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

	tools, explicitMap, err := selectSetupTools(opts.Harness)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		return ExitUsage
	}

	if env.Euid == 0 && !opts.AllowRoot {
		_, _ = fmt.Fprintf(stderr, "%s: setup refuses to run as root because it would configure root's agents; run it as your user, or pass --allow-root\n", brand.BinaryName)
		return ExitUsage
	}

	command, skillCommand, err := setupCommands(env)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		return ExitFailure
	}

	iso := &isolatedFolder{env: env}
	defer iso.cleanup(stderr)

	run := setupRun{
		env:           env,
		command:       command,
		skillCommand:  skillCommand,
		scan:          Scan(env),
		dry:           opts.DryRun,
		undo:          opts.Undo,
		piExposure:    piExposure,
		explicitTools: explicitMap,
		isolated:      iso,
	}

	plans := make([]setupPlan, 0, len(tools)+len(skillDirSpecs)+len(jsonHookHarnesses)+1)
	skippedTools := make(map[string]bool, len(tools))
	for _, tool := range tools {
		tp := run.planTool(tool)
		if tp.state == setupSkipped {
			skippedTools[tool.name] = true
		}
		plans = append(plans, tp)
	}
	plans = append(plans, run.planSkills(tools, skillScope)...)
	switch {
	case opts.Undo:
		plans = append(plans, run.planHooks(tools, skippedTools, false)...)
	case hooksMode == hooksOn:
		plans = append(plans, run.planHooks(tools, skippedTools, true)...)
	}
	writeSetupPlan(stdout, command, env.goos(), plans)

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
		_, _ = fmt.Fprintln(stdout, "dry run: no tool command was run and no file was changed.")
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
				_, _ = fmt.Fprintf(stdout, "No terminal to answer on, so nothing was changed. %s\n", setupNoTerminalHint(command, true, opts.Harness, skillScope, env.goos()))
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
			hint := setupNoTerminalHint(command, false, opts.Harness, skillScope, env.goos())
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
	if ucPlan.action == updateCheckAsk {
		if askAndWriteUpdateCheck(ucPlan, ttyReader, stdout, stderr) {
			failures++
		}
	}
	return finishSetup(stdout, plans, false, failures)
}

// CheckHarnesses inspects all supported harnesses without modifying any configuration or files,
// and without spawning any subprocess or daemon.
func CheckHarnesses(_ context.Context, env Env) []HarnessStatus {
	_, statuses := InspectHarnesses(env)
	return statuses
}

// InspectHarnesses reads the configuration of every supported harness without running any
// subprocess or writing any files, returning the full scan together with one status per harness.
func InspectHarnesses(env Env) (harnesscan.Result, []HarnessStatus) {
	run := setupRun{env: env, scan: Scan(env)}
	statuses := make([]HarnessStatus, 0, len(setupTools))
	for _, tool := range setupTools {
		statuses = append(statuses, run.checkHarness(tool))
	}
	return run.scan, statuses
}

func (r setupRun) checkHarness(tool setupTool) HarnessStatus {
	st := HarnessStatus{
		Name:           tool.name,
		Label:          tool.label,
		SkillInstalled: r.userSkillInstalled(tool),
	}

	h := r.scan.Harness(tool.name)
	if h == nil || !h.Installed {
		if tool.cursorFallback {
			return r.checkCursorHarness(st, r.scan.Harness("cursor"))
		}
		st.Detail = "not installed"
		return st
	}

	st.Installed = true
	st.Via = "cli"
	st.Findings = reportedFindings(h)
	st.Broken = h.Worst() == harnesscan.SeverityError
	if problem := h.UserFileProblem(); problem != nil {
		st.Err = errors.New(problem.Message)
		st.Detail = "could not read " + tool.bin + "'s configuration: " + problem.Message
		return st
	}
	user := h.User()
	if user != nil && !user.Disabled && brokenEntryReason(user, r.env.goos()) == "" {
		st.Connected = true
	}
	st.OtherScope = strings.Join(plannedScopes(h), " and ")
	switch {
	case user != nil && user.Disabled:
		st.Detail = "registered in " + user.Source + " but switched off"
	case user != nil && st.Broken:
		st.Detail = "registered in " + user.Source + ", but its command cannot start"
	case user != nil && st.OtherScope != "":
		st.Detail = fmt.Sprintf("connected (also in %s scope)", st.OtherScope)
	case user != nil:
		st.Detail = "connected"
	case st.OtherScope != "":
		st.Detail = fmt.Sprintf("not connected in managed scope (found in %s scope)", st.OtherScope)
	default:
		st.Detail = "not connected"
	}
	return st
}

func reportedFindings(h *harnesscan.Harness) []harnesscan.Finding {
	var out []harnesscan.Finding
	for _, f := range h.Findings {
		if f.Severity != harnesscan.SeverityInfo {
			out = append(out, f)
		}
	}
	return out
}

func (r setupRun) checkCursorHarness(st HarnessStatus, h *harnesscan.Harness) HarnessStatus {
	if r.env.Home == "" {
		st.Detail = "not installed"
		return st
	}
	dir := filepath.Join(r.env.Home, ".cursor")
	info, err := os.Lstat(dir)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		st.Detail = "not installed"
		return st
	}
	st.Installed = true
	st.Via = "cursor-json"
	if h != nil {
		st.Findings = reportedFindings(h)
		st.Broken = h.Worst() == harnesscan.SeverityError
	}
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
	if registered && !st.Broken {
		st.Connected = true
	}
	switch {
	case registered && st.Broken:
		st.Detail = "registered in " + path + ", but its command cannot start"
	case registered:
		st.Detail = "connected via " + path
	default:
		st.Detail = "not connected (" + path + ")"
	}
	return st
}

// applySetupPlans runs the planned add, update, or remove steps for each plan in setupChange state
// and returns how many targets failed.
func applySetupPlans(ctx context.Context, plans []setupPlan, undo bool, stdout, stderr io.Writer) int {
	failures := 0
	for i := range plans {
		p := plans[i]
		if p.state != setupChange {
			continue
		}
		notes, err := runSetupSteps(ctx, p.steps)
		skip, skipped := errors.AsType[*setupSkipError](err)
		switch {
		case skipped:
			plans[i].state, plans[i].detail = setupSkipped, skip.reason
			_, _ = fmt.Fprintf(stdout, "%s: skipped, %s\n", p.label, skip.reason)
		case errors.Is(err, errAlreadyAdded):
			_, _ = fmt.Fprintf(stdout, "%s: already added, not touched\n", p.label)
		case errors.Is(err, errNotAdded):
			_, _ = fmt.Fprintf(stdout, "%s: not added, nothing to remove\n", p.label)
		case err != nil:
			failures++
			_, _ = fmt.Fprintf(stdout, "%s: failed\n", p.label)
			_, _ = fmt.Fprintf(stderr, "%s: setup: %s: %v\n", brand.BinaryName, p.label, err)
		case undo || p.verb == "remove":
			_, _ = fmt.Fprintf(stdout, "%s: removed\n", p.label)
		case p.verb == "update":
			_, _ = fmt.Fprintf(stdout, "%s: updated\n", p.label)
			writeApplyNotes(stdout, notes)
		default:
			_, _ = fmt.Fprintf(stdout, "%s: added\n", p.label)
			writeApplyNotes(stdout, notes)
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
		connected := p.state == setupUnchanged || (p.state == setupChange && (p.verb == "add" || p.verb == "update"))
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
func selectSetupTools(list string) ([]setupTool, map[string]bool, error) {
	trimmed := strings.TrimSpace(list)
	if trimmed == "" || strings.EqualFold(trimmed, "all") {
		return setupTools, map[string]bool{}, nil
	}
	wanted := make(map[string]bool)
	for raw := range strings.SplitSeq(list, ",") {
		name := strings.ToLower(strings.TrimSpace(raw))
		if name == "all" {
			return setupTools, map[string]bool{}, nil
		}
		matched := ""
		for _, tool := range setupTools {
			if tool.matches(name) {
				matched = tool.name
				break
			}
		}
		if matched == "" {
			return nil, nil, fmt.Errorf("unknown harness %q (expected claude, agy, codex, grok, cursor, pi, opencode, or all)", name)
		}
		wanted[matched] = true
	}
	var selected []setupTool
	for _, tool := range setupTools {
		if wanted[tool.name] {
			selected = append(selected, tool)
		}
	}
	return selected, wanted, nil
}

// setupCommands returns the command registered in agent harnesses and the command named in SKILL.md.
// Off macOS the registered command is the bare name when PATH resolves it to this executable; on
// macOS it is the stable absolute path (preserving symlinks like /opt/homebrew/bin/webtile-focus)
// because desktop-launched tools inherit PATH=/usr/bin:/bin and cannot resolve bare names.
func setupCommands(env Env) (registered, skill string, err error) {
	exe, err := env.executable()
	if err != nil {
		return "", "", fmt.Errorf("cannot locate this binary: %w", err)
	}
	bareOnPath := false
	if found, lerr := env.lookPath(setupBareCommand); lerr == nil && sameFile(found, exe) {
		bareOnPath = true
	}
	registered, err = absoluteSetupCommand(env, exe)
	if err != nil {
		return "", "", err
	}
	if bareOnPath {
		skill = setupBareCommand
		if env.goos() != "darwin" {
			registered = setupBareCommand
		}
	} else {
		skill = registered
	}
	return registered, skill, nil
}

// absoluteSetupCommand returns the absolute path to register for exe while keeping symlinks intact.
func absoluteSetupCommand(env Env, exe string) (string, error) {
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
	if env.goos() == "darwin" {
		for _, dir := range darwinToolDirs(env.Home) {
			if link := filepath.Join(dir, setupBareCommand); sameFile(link, exe) {
				return link, nil
			}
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

// planTool determines the planned action for one harness using the read-only harness scan.
// Planning runs no subprocesses and writes no files.
func (r setupRun) planTool(tool setupTool) setupPlan {
	h := r.scan.Harness(tool.name)
	if h == nil || !h.Installed {
		if tool.cursorFallback {
			return r.planCursor(tool)
		}
		return setupPlan{label: tool.label, state: setupSkipped, detail: tool.bin + " is not on PATH"}
	}
	bin := toolBinary(h)
	if r.dry {
		return r.planDry(tool, h, bin)
	}

	p := setupPlan{label: tool.label, next: tool.next, notes: planNotes(h)}
	if problem := h.UserFileProblem(); problem != nil {
		return failedPlan(p, fmt.Sprintf("could not read %s's configuration: %s", tool.bin, problem.Message))
	}
	user := h.User()
	note := scopeNote(plannedScopes(h))
	if r.undo {
		if user == nil {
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
		p.steps = []setupStep{r.commandStep(tool, h, bin, "remove", tool.removeArgs)}
		return p
	}
	if user != nil {
		return r.planRegistered(tool, h, bin, user, p, note)
	}

	p.state, p.verb = setupChange, "add"
	p.detail = note
	p.steps = r.addSteps(tool, h, bin)
	if tool.gate != nil {
		p.steps = append([]setupStep{r.gateStep(tool, bin)}, p.steps...)
	}
	return p
}

// setupSkipError is returned by an apply-time gate step when a harness is skipped without failure.
type setupSkipError struct{ reason string }

func (e *setupSkipError) Error() string { return e.reason }

// gateStep checks version prerequisites right before applying an add (never during planning).
func (r setupRun) gateStep(tool setupTool, bin string) setupStep {
	return setupStep{
		show: quoteCommand([]string{tool.bin, "--version"}) + " (checked before the add)",
		run: func(ctx context.Context) error {
			dir, err := r.isolated.path()
			if err != nil {
				return err
			}
			reason, err := tool.gate(ctx, r.env, dir, bin)
			if err != nil {
				return fmt.Errorf("could not check the version: %w", err)
			}
			if reason != "" {
				return &setupSkipError{reason: reason + ", or add it by hand with: " + quoteCommand(append([]string{tool.bin}, r.toolAddArgs(tool)...))}
			}
			return nil
		},
	}
}

// planRegistered plans a harness that already has a user-scope entry. Broken entries are replaced,
// explicit Pi exposure changes update the entry, and Codex entries missing env_vars are updated;
// switched-off entries are never re-enabled.
func (r setupRun) planRegistered(tool setupTool, h *harnesscan.Harness, bin string, user *harnesscan.Server, p setupPlan, note string) setupPlan {
	if reason := brokenEntryReason(user, r.env.goos()); reason != "" && tool.repair {
		p.state, p.verb = setupChange, "update"
		p.detail = withNote("the registered entry is replaced: "+reason, note)
		p.steps = r.repairSteps(tool, h, bin)
		return p
	}
	if tool.name == "pi" && !user.Disabled {
		targetExposure := r.piExposure
		if targetExposure == "" && h.PiMCPAdapterInstalled && user.Exposure == "" {
			targetExposure = piAdapterDefaultExposure
		}
		if targetExposure != "" && !strings.EqualFold(user.Exposure, targetExposure) {
			p.state, p.verb = setupChange, "update"
			detail := "setting Pi exposure to " + targetExposure
			if user.Exposure != "" {
				detail = fmt.Sprintf("changing Pi exposure from %s to %s", user.Exposure, targetExposure)
			} else if r.piExposure == "" && h.PiMCPAdapterInstalled {
				detail = "setting Pi exposure to " + targetExposure + " for pi-mcp-adapter"
			}
			p.detail = withNote(detail, note)
			p.steps = r.repairSteps(tool, h, bin)
			return p
		}
	}
	if missing := missingForwardedEnv(user); tool.forwardEnv && len(missing) > 0 && !user.Disabled {
		p.state, p.verb = setupChange, "update"
		p.detail = withNote("the entry does not pass "+strings.Join(missing, ", ")+" to the server, so the server and the command line can use different runtime and data folders", note)
		p.steps = []setupStep{r.forwardEnvStep(h)}
		return p
	}
	p.state = setupUnchanged
	p.detail = withNote("already added, not touched", note)
	return p
}

func (r setupRun) addSteps(tool setupTool, h *harnesscan.Harness, bin string) []setupStep {
	steps := []setupStep{r.commandStep(tool, h, bin, "add", r.toolAddArgs(tool))}
	if tool.forwardEnv {
		steps = append(steps, r.forwardEnvStep(h))
	}
	return steps
}

func (r setupRun) repairSteps(tool setupTool, h *harnesscan.Harness, bin string) []setupStep {
	steps := r.addSteps(tool, h, bin)
	if !tool.removeFirst || tool.removeArgs == nil {
		return steps
	}
	remove := r.commandStep(tool, h, bin, "remove", tool.removeArgs)
	return append([]setupStep{{
		show: remove.show,
		run: func(ctx context.Context) error {
			if err := remove.run(ctx); err != nil && !errors.Is(err, errNotAdded) {
				return err
			}
			return nil
		},
	}}, steps...)
}

func (r setupRun) forwardEnvStep(h *harnesscan.Harness) setupStep {
	path := ""
	if len(h.UserFiles) > 0 {
		path = h.UserFiles[0]
	}
	return setupStep{
		show: fmt.Sprintf("set env_vars = [%s] on [mcp_servers.%s] in %s", strings.Join(codexForwardedEnv, ", "), setupServerName, path),
		run: func(context.Context) error {
			if path == "" {
				return errors.New("the Codex configuration file is unknown")
			}
			return editCodexEnvVars(path, codexForwardedEnv, r.env.scanEnv())
		},
	}
}

// withNote appends note to detail separated by "; ", or returns detail unchanged when note is "".
func withNote(detail, note string) string {
	if note == "" {
		return detail
	}
	return detail + "; " + note
}

// planDry returns the dry-run plan for an installed harness without running any CLI command.
func (r setupRun) planDry(tool setupTool, h *harnesscan.Harness, bin string) setupPlan {
	p := setupPlan{label: tool.label, state: setupChange, next: tool.next, notes: planNotes(h)}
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
	p.steps = []setupStep{r.commandStep(tool, h, bin, p.verb, args)}
	if tool.forwardEnv && !r.undo {
		p.steps = append(p.steps, r.forwardEnvStep(h))
	}
	return p
}

// planCursor plans the Cursor ~/.cursor/mcp.json fallback for Grok Build when grok is not on PATH.
func (r setupRun) planCursor(tool setupTool) setupPlan {
	p := setupPlan{label: tool.label, next: tool.next}
	if h := r.scan.Harness("cursor"); h != nil {
		p.notes = planNotes(h)
	}
	if r.env.Home == "" {
		p.state = setupSkipped
		p.detail = tool.bin + " is not on PATH and the home directory is unknown, so the Cursor configuration cannot be found"
		return p
	}
	dir := filepath.Join(r.env.Home, ".cursor")
	if info, err := os.Lstat(dir); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return failedPlan(p, fmt.Sprintf("refusing symlink directory %s", dir))
		}
		if !info.IsDir() {
			return failedPlan(p, fmt.Sprintf("%s is not a directory", dir))
		}
	} else {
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
		if h := r.scan.Harness("cursor"); h != nil {
			if reason := brokenEntryReason(h.User(), r.env.goos()); reason != "" {
				p.state, p.verb = setupChange, "update"
				p.detail = "the registered entry in " + path + " is replaced: " + reason
				p.steps = []setupStep{r.cursorStep(file, cursorEntry(r.command))}
				return p
			}
		}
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

// commandStep returns the setupStep that runs args with bin in the lazily created isolated folder.
func (r setupRun) commandStep(tool setupTool, h *harnesscan.Harness, bin, verb string, args []string) setupStep {
	if verb == "add" && tool.verifiedAdd {
		return r.verifiedAddStep(tool, h, bin, args)
	}
	return setupStep{
		show: quoteCommand(append([]string{tool.bin}, args...)),
		run: func(ctx context.Context) error {
			dir, err := r.isolated.path()
			if err != nil {
				return err
			}
			res, err := r.env.runCommand(ctx, dir, bin, args)
			if err != nil {
				return err
			}
			output := stripANSI(res.Stdout + res.Stderr)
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

// verifiedAddStep snapshots opencode global configs before add, verifies that the active opencode
// binary can read the updated config and see the server, and restores the previous files if the
// active binary fails. Secondary opencode copies are checked non-fatally and returned as advisory
// notes without rolling back a verified active binary.
func (r setupRun) verifiedAddStep(tool setupTool, h *harnesscan.Harness, bin string, args []string) setupStep {
	var scanned []harnesscan.Binary
	if h != nil {
		scanned = h.Binaries
	}
	return setupStep{
		show: quoteCommand(append([]string{tool.bin}, args...)),
		runNotes: func(ctx context.Context) ([]string, error) {
			dir, err := r.isolated.path()
			if err != nil {
				return nil, err
			}
			files := opencodeConfigFiles(r.env)
			snaps, err := snapshotFiles(files)
			if err != nil {
				return nil, fmt.Errorf("back up the %s config before adding: %w", tool.bin, err)
			}
			res, err := r.env.runCommand(ctx, dir, bin, args)
			if err == nil && res.ExitCode != 0 {
				err = res.describe(fmt.Sprintf("%s exited with status %d", tool.bin, res.ExitCode))
			}
			var warnings []string
			if err == nil {
				warnings, err = verifyOpencodeReaders(ctx, r.env, dir, opencodeBinaries(r.env, bin, scanned))
			}
			if err == nil {
				return warnings, nil
			}
			if rerr := restoreFiles(snaps); rerr != nil {
				return nil, errors.Join(err, fmt.Errorf("restoring the %s config also failed: %w", tool.bin, rerr))
			}
			return nil, fmt.Errorf("%w (setup restored the previous %s config)", err, tool.bin)
		},
	}
}

// cursorStep returns the setupStep that updates or removes mcpServers["webtile-focus"] in file. A file that holds
// nothing else is written without a backup, and undo deletes it instead of leaving an empty document behind.
func (r setupRun) cursorStep(file cursorMCPFile, entry map[string]any) setupStep {
	now := r.env.now()
	owned, _ := file.ownedOnly() // an invalid mcpServers value already failed the plan in registered()
	return setupStep{
		show: cursorStepShow(file, entry, owned, cursorBackupPath(file.path, now)),
		run: func(context.Context) error {
			current, err := loadCursorMCP(file.path)
			if err != nil {
				return err
			}
			ownedNow, err := current.ownedOnly()
			if err != nil {
				return err
			}
			updated, err := current.withServer(entry)
			if err != nil {
				return err
			}
			if entry == nil && !file.symlink && updated.empty() {
				// Nothing is left, so the file is deleted instead of being left as an empty document. A file that
				// held anything besides setup's own entry is backed up first.
				if !current.exists {
					return nil
				}
				if !ownedNow {
					if err := writeBackupFile(cursorBackupPath(current.path, now), current.raw); err != nil {
						return fmt.Errorf("backup %s: %w", current.path, err)
					}
				}
				return removeOwnedFile(current.path)
			}
			_, err = updated.save(now, !ownedNow)
			return err
		},
	}
}

// cursorStepShow describes the cursorStep change for the plan output. It names the backup only when one is written.
func cursorStepShow(file cursorMCPFile, entry map[string]any, owned bool, backup string) string {
	switch {
	case entry == nil && owned && !file.symlink:
		return fmt.Sprintf("delete %s, which holds only mcpServers.%s", file.path, setupServerName)
	case entry == nil && !file.symlink && file.onlyServerIsOwned():
		return fmt.Sprintf("back up %s to %s, then delete %s, which holds nothing else once mcpServers.%s is removed", file.path, backup, file.path, setupServerName)
	case entry == nil:
		return fmt.Sprintf("back up %s to %s, then remove mcpServers.%s from %s", file.path, backup, setupServerName, file.path)
	case file.exists && owned:
		return fmt.Sprintf("add mcpServers.%s to %s, which holds nothing else and needs no backup", setupServerName, file.path)
	case file.exists:
		return fmt.Sprintf("back up %s to %s, then add mcpServers.%s to %s", file.path, backup, setupServerName, file.path)
	default:
		return fmt.Sprintf("create %s with mcpServers.%s", file.path, setupServerName)
	}
}

// runSetupSteps executes steps sequentially, collecting any post-apply advisory notes, and stops at
// the first error.
func runSetupSteps(ctx context.Context, steps []setupStep) ([]string, error) {
	var notes []string
	for _, step := range steps {
		if step.runNotes != nil {
			stepNotes, err := step.runNotes(ctx)
			if err != nil {
				return nil, err
			}
			notes = append(notes, stepNotes...)
			continue
		}
		if err := step.run(ctx); err != nil {
			return nil, err
		}
	}
	return notes, nil
}

// writeApplyNotes prints post-apply advisory notes with the same 4-space indentation as plan notes
// so installer summary parsers leave the harness status line intact.
func writeApplyNotes(w io.Writer, notes []string) {
	for _, note := range notes {
		_, _ = fmt.Fprintf(w, "    note: %s\n", note)
	}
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
func writeSetupPlan(w io.Writer, command, goos string, plans []setupPlan) {
	_, _ = fmt.Fprintf(w, "command: %s\n", describeSetupCommand(command, goos))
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
		for _, note := range p.notes {
			_, _ = fmt.Fprintf(w, "    note: %s\n", note)
		}
	}
}

// describeSetupCommand explains why setup registers command.
func describeSetupCommand(command, goos string) string {
	switch {
	case command == setupBareCommand:
		return brand.BinaryName + " (PATH resolves it to this binary, so the name survives updates)"
	case goos == "darwin":
		return command + " (absolute path: a tool started from the macOS desktop has no shell PATH, so a bare name would fail)"
	default:
		return command + " (this binary; " + brand.BinaryName + " is not on PATH as this binary)"
	}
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

// askYesNoDefaultNo writes question on stderr and reads one answer line from r. Only "y" or "yes"
// returns true; empty, "n", or EOF returns false.
func askYesNoDefaultNo(stderr io.Writer, r *bufio.Reader, question string) bool {
	_, _ = fmt.Fprintf(stderr, "%s [y/N] ", question)
	line, err := r.ReadString('\n')
	if err != nil && line == "" {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return true
	default:
		return false
	}
}
