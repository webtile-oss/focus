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
		_, _ = fmt.Fprintf(stderr, "%s: --list and --revoke cannot be combined\n", brand.BinaryName)
		return exitUsage
	}
	if *list && len(positional) > 0 {
		_, _ = fmt.Fprintf(stderr, "%s: trust --list takes no positional arguments\n", brand.BinaryName)
		return exitUsage
	}
	if len(positional) > 1 {
		_, _ = fmt.Fprintf(stderr, "%s: trust takes at most one directory argument\n", brand.BinaryName)
		return exitUsage
	}

	path, err := resolveTrustFile(visitedFlags(fs)[flagTrustFile], strings.TrimSpace(*trustFile), getenv)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		return exitFailure
	}
	store := trust.NewStore(path)

	if *list {
		entries, err := store.List()
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
			return exitFailure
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
			_, _ = fmt.Fprintf(stderr, "%s: determine working directory: %v\n", brand.BinaryName, err)
			return exitFailure
		}
		target = wd
	}

	canon, err := trust.CanonicalPath(target)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		return exitUsage
	}

	if *revoke {
		if err := store.Revoke(canon); err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
			return exitFailure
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
		_, _ = fmt.Fprintf(stderr, "%s: workspace %s: %v\n", brand.BinaryName, target, err)
		return exitFailure
	}
	if !info.IsDir() {
		_, _ = fmt.Fprintf(stderr, "%s: workspace path is not a directory: %s\n", brand.BinaryName, target)
		return exitUsage
	}
	if err := store.Trust(canon); err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		return exitFailure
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
