package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os/signal"
	"strings"
	"time"

	"github.com/webtile-oss/focus/internal/brand"
	"github.com/webtile-oss/focus/internal/ferr"
	"github.com/webtile-oss/focus/internal/selfupdate"
	"github.com/webtile-oss/focus/internal/version"
)

// pinnedLatestTimeout bounds the auxiliary Latest call refreshing the cache after a pinned install.
var pinnedLatestTimeout = selfupdate.CheckTimeout

// updateClientFactory constructs the selfupdate.Client used by `webtile-focus update`. Tests override it.
var updateClientFactory = func() *selfupdate.Client {
	return &selfupdate.Client{}
}

type updateJSONResult struct {
	Current         string `json:"current"`
	Target          string `json:"target,omitempty"`
	Latest          string `json:"latest,omitempty"`
	UpdateAvailable bool   `json:"updateAvailable"`
	Updated         bool   `json:"updated"`
	ReleaseURL      string `json:"releaseUrl,omitempty"`
	ManagedBy       string `json:"managedBy,omitempty"`
	UpgradeHint     string `json:"upgradeHint,omitempty"`
}

// updateManagedFailure is the one stdout object of "update --json" when a package manager owns the
// binary: the jsonFailure fields together with the updateJSONResult fields that earlier releases printed.
type updateManagedFailure struct {
	Success         bool   `json:"success"`
	Code            string `json:"code"`
	Error           string `json:"error"`
	Current         string `json:"current"`
	UpdateAvailable bool   `json:"updateAvailable"`
	Updated         bool   `json:"updated"`
	ManagedBy       string `json:"managedBy"`
	UpgradeHint     string `json:"upgradeHint"`
}

// runUpdate implements "webtile-focus update [--check] [--version vX.Y.Z] [--force] [--json]".
func runUpdate(args []string, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), interruptSignals()...)
	defer stop()
	return executeUpdate(ctx, args, version.Version, updateClientFactory(), stdout, stderr)
}

func executeUpdate(
	ctx context.Context,
	args []string,
	current string,
	client *selfupdate.Client,
	stdout, stderr io.Writer,
) int {
	fs := flag.NewFlagSet(brand.BinaryName+" update", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { printSubcommandUsage(stderr, "update [--check] [--version vX.Y.Z] [--force] [--json]", fs) }

	check := fs.Bool("check", false, "report whether a newer release exists without installing it")
	pinned := fs.String("version", "", "install a specific release tag, for example v0.1.0")
	force := fs.Bool("force", false, "allow replacing an executable owned by a package manager")
	asJSON := fs.Bool("json", false, "print result as JSON")

	positional, err := parseArgs(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitUsage
	}
	if len(positional) > 0 {
		return reportUsageFailure(stdout, stderr, *asJSON, "update takes no positional arguments")
	}

	explicit := visitedFlags(fs)
	if explicit["version"] && (!strings.HasPrefix(*pinned, "v") || !selfupdate.IsReleaseVersion(*pinned)) {
		return reportUsageFailure(stdout, stderr, *asJSON, fmt.Sprintf("--version must have the form vX.Y.Z, got %q", *pinned))
	}
	if explicit["version"] && *check {
		return reportUsageFailure(stdout, stderr, *asJSON, "--check cannot be combined with --version")
	}

	if client == nil {
		client = &selfupdate.Client{}
	}
	clientCopy := *client
	if *force {
		clientCopy.Force = true
	}

	manager, hint, err := clientCopy.InstallOwner()
	if err != nil {
		return reportCommandFailure(stdout, stderr, *asJSON, exitFailure, err)
	}
	if manager != "" && !clientCopy.Force {
		msg := fmt.Sprintf("%s was installed by %s; run: %s (or pass --force)", brand.BinaryName, manager, hint)
		if *asJSON {
			// One object only: the failure fields and the managedBy and upgradeHint fields that
			// earlier releases printed here.
			_ = writeJSON(stdout, updateManagedFailure{
				Code:        string(ferr.CodeInvalidRequest),
				Error:       msg,
				Current:     current,
				ManagedBy:   manager,
				UpgradeHint: hint,
			})
		}
		_, _ = fmt.Fprintln(stderr, msg)
		return exitFailure
	}

	if explicit["version"] {
		rel, err := clientCopy.ByTag(ctx, *pinned)
		if err != nil {
			return reportCommandFailure(stdout, stderr, *asJSON, exitFailure, err)
		}
		code := installFocusRelease(ctx, &clientCopy, rel, current, *asJSON, stdout, stderr)
		if code == exitOK {
			latestCtx, cancel := context.WithTimeout(ctx, pinnedLatestTimeout)
			latest, latestErr := clientCopy.Latest(latestCtx)
			cancel()
			if latestErr == nil && selfupdate.IsReleaseVersion(latest.Tag) {
				recordLatestRelease(latest, stderr)
			}
		}
		return code
	}

	if _, isRelease := selfupdate.CompareVersions(current, current); !isRelease {
		return reportUsageFailure(stdout, stderr, *asJSON, fmt.Sprintf("build %s is not a release; choose a release with: %s update --version vX.Y.Z", current, brand.BinaryName))
	}

	latest, err := clientCopy.Latest(ctx)
	if err != nil {
		return reportCommandFailure(stdout, stderr, *asJSON, exitFailure, err)
	}
	cmp, ok := selfupdate.CompareVersions(current, latest.Tag)
	if !ok {
		return reportFailure(stdout, stderr, *asJSON, exitFailure, ferr.CodeInternal, fmt.Sprintf("latest release tag %q is not a vMAJOR.MINOR.PATCH version", latest.Tag))
	}
	recordLatestRelease(latest, stderr)

	if cmp >= 0 {
		if *asJSON {
			if err := writeJSON(stdout, updateJSONResult{
				Current:         current,
				Latest:          latest.Tag,
				UpdateAvailable: false,
				Updated:         false,
				ReleaseURL:      latest.PageURL,
			}); err != nil {
				_, _ = fmt.Fprintf(stderr, "%s: encode json: %v\n", brand.BinaryName, err)
				return exitFailure
			}
			return exitOK
		}
		_, _ = fmt.Fprintf(stdout, "%s %s is up to date\n", brand.BinaryName, current)
		return exitOK
	}

	if *check {
		if *asJSON {
			if err := writeJSON(stdout, updateJSONResult{
				Current:         current,
				Latest:          latest.Tag,
				UpdateAvailable: true,
				Updated:         false,
				ReleaseURL:      latest.PageURL,
			}); err != nil {
				_, _ = fmt.Fprintf(stderr, "%s: encode json: %v\n", brand.BinaryName, err)
				return exitFailure
			}
			return exitOK
		}
		_, _ = fmt.Fprintf(stdout, "update available: %s -> %s (%s)\n", current, latest.Tag, latest.PageURL)
		return exitOK
	}

	return installFocusRelease(ctx, &clientCopy, latest, current, *asJSON, stdout, stderr)
}

func recordLatestRelease(rel *selfupdate.Release, stderr io.Writer) {
	paths, err := releaseCheckPaths()
	if err != nil || paths.Cache == "" {
		return
	}
	if err := selfupdate.Record(paths.Cache, rel, time.Now()); err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: update check cache not written: %v\n", brand.BinaryName, err)
	}
}

func installFocusRelease(
	ctx context.Context,
	client *selfupdate.Client,
	rel *selfupdate.Release,
	current string,
	asJSON bool,
	stdout, stderr io.Writer,
) int {
	if err := client.Apply(ctx, rel); err != nil {
		return reportCommandFailure(stdout, stderr, asJSON, exitFailure, fmt.Errorf("update failed: %w", err))
	}
	if asJSON {
		if err := writeJSON(stdout, updateJSONResult{
			Current:         current,
			Target:          rel.Tag,
			Latest:          rel.Tag,
			UpdateAvailable: true,
			Updated:         true,
			ReleaseURL:      rel.PageURL,
		}); err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: encode json: %v\n", brand.BinaryName, err)
			return exitFailure
		}
		return exitOK
	}
	_, _ = fmt.Fprintf(stdout, "updated %s %s -> %s\n", brand.BinaryName, current, rel.Tag)
	_, _ = fmt.Fprintf(stdout, "note: restart any running %s daemon to load the new version\n", brand.BinaryName)
	return exitOK
}
