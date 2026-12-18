package cli

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/webtile-oss/focus/internal/brand"
	"github.com/webtile-oss/focus/internal/config"
	"github.com/webtile-oss/focus/internal/trust"
)

// defaultTrustFilePath locates the workspace trust store file. Tests may override it.
var defaultTrustFilePath = config.DefaultTrustFile

// runTrust implements "webtile-focus trust [dir] [--revoke] [--list] [--trust-file path]".
func runTrust(args []string, stdout, stderr io.Writer) int {
	return executeTrust(args, os.Getenv, stdout, stderr)
}

func executeTrust(args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(brand.BinaryName+" trust", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { printSubcommandUsage(stderr, "trust [dir] [flags]", fs) }

	revoke := fs.Bool("revoke", false, "revoke trust for the workspace directory")
	list := fs.Bool("list", false, "list all trusted workspaces")
	trustFile := fs.String(flagTrustFile, "", "override workspace trust store file path")
	asJSON := fs.Bool("json", false, "print output as JSON")

	positional, err := parseArgs(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitUsage
	}
	if *list && *revoke {
		return reportUsageFailure(stdout, stderr, *asJSON, "--list and --revoke cannot be combined")
	}
	if *list && len(positional) > 0 {
		return reportUsageFailure(stdout, stderr, *asJSON, "trust --list takes no positional arguments")
	}
	if len(positional) > 1 {
		return reportUsageFailure(stdout, stderr, *asJSON, "trust takes at most one directory argument")
	}

	path, err := resolveTrustFile(visitedFlags(fs)[flagTrustFile], strings.TrimSpace(*trustFile), getenv)
	if err != nil {
		return reportCommandFailure(stdout, stderr, *asJSON, exitFailure, err)
	}
	store := trust.NewStore(path)

	if *list {
		entries, err := store.List()
		if err != nil {
			return reportCommandFailure(stdout, stderr, *asJSON, exitFailure, err)
		}
		if entries == nil {
			entries = []string{}
		}
		if *asJSON {
			if err := writeJSON(stdout, map[string]any{
				"trustFile":  path,
				"workspaces": entries,
			}); err != nil {
				_, _ = fmt.Fprintf(stderr, "%s: encode json: %v\n", brand.BinaryName, err)
				return exitFailure
			}
			return exitOK
		}
		if len(entries) == 0 {
			_, _ = fmt.Fprintln(stdout, "no trusted workspaces")
			return exitOK
		}
		for _, ws := range entries {
			_, _ = fmt.Fprintln(stdout, ws)
		}
		return exitOK
	}

	target := ""
	if len(positional) == 1 {
		target = strings.TrimSpace(positional[0])
	} else {
		wd, err := os.Getwd()
		if err != nil {
			return reportCommandFailure(stdout, stderr, *asJSON, exitFailure, fmt.Errorf("determine working directory: %w", err))
		}
		target = wd
	}

	canon, err := trust.CanonicalPath(target)
	if err != nil {
		return reportUsageFailure(stdout, stderr, *asJSON, err.Error())
	}

	if *revoke {
		if err := store.Revoke(canon); err != nil {
			return reportCommandFailure(stdout, stderr, *asJSON, exitFailure, err)
		}
		if *asJSON {
			if err := writeJSON(stdout, map[string]any{
				"trustFile": path,
				"workspace": canon,
				"trusted":   false,
			}); err != nil {
				_, _ = fmt.Fprintf(stderr, "%s: encode json: %v\n", brand.BinaryName, err)
				return exitFailure
			}
			return exitOK
		}
		_, _ = fmt.Fprintf(stdout, "revoked trust for %s\n", canon)
		return exitOK
	}

	info, err := os.Stat(canon)
	if err != nil {
		return reportCommandFailure(stdout, stderr, *asJSON, exitFailure, fmt.Errorf("workspace %s: %w", target, err))
	}
	if !info.IsDir() {
		return reportUsageFailure(stdout, stderr, *asJSON, fmt.Sprintf("workspace path is not a directory: %s", target))
	}
	if err := store.Trust(canon); err != nil {
		return reportCommandFailure(stdout, stderr, *asJSON, exitFailure, err)
	}
	if *asJSON {
		if err := writeJSON(stdout, map[string]any{
			"trustFile": path,
			"workspace": canon,
			"trusted":   true,
		}); err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: encode json: %v\n", brand.BinaryName, err)
			return exitFailure
		}
		return exitOK
	}
	_, _ = fmt.Fprintf(stdout, "trusted %s\n", canon)
	return exitOK
}

func resolveTrustFile(explicit bool, flagVal string, getenv func(string) string) (string, error) {
	if explicit && flagVal != "" {
		return flagVal, nil
	}
	if envVal := strings.TrimSpace(getenv(envTrustFile)); !explicit && envVal != "" {
		return envVal, nil
	}
	if flagVal != "" {
		return flagVal, nil
	}
	return defaultTrustFilePath()
}
