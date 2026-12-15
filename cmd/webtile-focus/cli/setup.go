package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os/signal"
	"strings"

	"github.com/webtile-oss/focus/internal/brand"
	"github.com/webtile-oss/focus/internal/setup"
)

// setupEnvFactory constructs the host environment for `webtile-focus setup`. Tests replace it so
// setup never touches real user home/config/cache directories.
var setupEnvFactory = setup.DefaultEnv

// runSetup implements "webtile-focus setup [flags]".
func runSetup(args []string, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), interruptSignals()...)
	defer stop()
	return executeSetup(ctx, args, setupEnvFactory(), stdout, stderr)
}

// executeSetup parses setup flags and delegates directly to internal/setup.Run.
func executeSetup(ctx context.Context, args []string, env setup.Env, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(brand.BinaryName+" setup", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { printSubcommandUsage(stderr, "setup [flags]", fs) }

	yes := fs.Bool("yes", false, "apply planned changes without prompting")
	harness := fs.String("harness", "", "comma-separated harnesses to target (claude,agy,codex,grok,cursor,pi,opencode,all; empty selects all)")
	dryRun := fs.Bool("dry-run", false, "preview planned commands and file changes without applying them")
	undo := fs.Bool("undo", false, "remove webtile-focus MCP server, managed SKILL.md files, managed hooks, and update-check setting")
	allowRoot := fs.Bool("allow-root", false, "permit running setup as root")
	updateCheck := fs.String("update-check", "", "set daily release check preference: on or off")
	hooks := fs.String("hooks", "", "wire silent PreToolUse and PostToolUse diagnostics hooks: on or off")
	skill := fs.String("skill", setup.SkillScopeUser, "where to manage SKILL.md: user, project, or off")
	piExposure := fs.String("pi-exposure", "", "Pi MCP exposure mode: codemode, deferred, direct, or hidden (empty uses Pi default)")

	positional, err := parseArgs(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitUsage
	}
	if len(positional) > 0 {
		_, _ = fmt.Fprintf(stderr, "%s: setup takes no positional arguments\n", brand.BinaryName)
		return exitUsage
	}

	return setup.Run(ctx, setup.Options{
		Yes:         *yes,
		DryRun:      *dryRun,
		Undo:        *undo,
		AllowRoot:   *allowRoot,
		Harness:     strings.TrimSpace(*harness),
		UpdateCheck: strings.ToLower(strings.TrimSpace(*updateCheck)),
		Hooks:       strings.ToLower(strings.TrimSpace(*hooks)),
		Skill:       strings.ToLower(strings.TrimSpace(*skill)),
		PiExposure:  strings.ToLower(strings.TrimSpace(*piExposure)),
	}, env, stdout, stderr)
}
