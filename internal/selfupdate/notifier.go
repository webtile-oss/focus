package selfupdate

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/webtile-oss/focus/internal/brand"
)

// Interval is how old the cached check may be before the next background check runs.
const Interval = 24 * time.Hour

// CheckTimeout bounds the release API call of one background check.
const CheckTimeout = 3 * time.Second

// checkTimeout is CheckTimeout in production and a variable so tests can shorten it.
var checkTimeout = CheckTimeout

// NotifierOptions configures NewNotifier.
type NotifierOptions struct {
	// Enabled is the effective on/off value of the check, as Resolve reports it. When false,
	// nothing is read for the notice and zero network requests are made.
	Enabled bool
	// Current is the version of the running build. Only a vMAJOR.MINOR.PATCH release version is
	// checked; "dev" or commit hashes make zero network requests.
	Current string
	// Client reaches the release API and inspects package-manager ownership. Nil uses a zero Client.
	Client *Client
	// CachePath is the cache file of the last check. Empty keeps the result in memory only.
	CachePath string
	// Logger receives debug records when a check fails. Nil uses slog.Default().
	Logger *slog.Logger
	// Now returns the current time. Nil uses time.Now.
	Now func() time.Time
}

// Notifier tells one MCP session about a newer webtile-focus release. It reads the cache at start,
// runs at most one release check in the background when enabled on a release build, and supplies
// optional server instructions and a one-shot session notice string for mcpserver.Options.Notice.
type Notifier struct {
	enabled   bool
	current   string
	client    *Client
	cachePath string
	logger    *slog.Logger
	now       func() time.Time

	// instructions is set once from the cache at start. Later background checks do not alter it.
	instructions string

	mu sync.Mutex
	// notice holds the notice text while a newer release is known and not yet delivered.
	notice string
	// delivered records whether Notice has already handed out a non-empty notice in this session.
	delivered bool
}

// instructionText is the server instruction when a session starts with a newer release already cached.
const instructionText = "A newer " + brand.BinaryName + " release is available. Mention it to the user at a natural point, and ask before updating " + brand.BinaryName + "."

// NewNotifier returns the notifier for one MCP session. When enabled and Current is a release
// version, it reads the cache and populates Instructions and Notice if the cached release is newer.
func NewNotifier(opts NotifierOptions) *Notifier {
	n := &Notifier{
		enabled:   opts.Enabled,
		current:   opts.Current,
		client:    opts.Client,
		cachePath: opts.CachePath,
		logger:    opts.Logger,
		now:       opts.Now,
	}
	if n.client == nil {
		n.client = &Client{}
	}
	if n.logger == nil {
		n.logger = slog.Default()
	}
	if n.now == nil {
		n.now = time.Now
	}
	if !n.enabled || !IsReleaseVersion(n.current) {
		return n
	}
	cache, found, err := ReadCache(n.cachePath)
	if err != nil {
		n.logger.Debug("release check cache is unreadable", "err", err)
	}
	if found && isNewer(n.current, cache.Latest) {
		n.notice = n.noticeText(cache)
		n.instructions = instructionText
	}
	return n
}

// Instructions returns the server instruction when the cache already named a newer release at
// start, or "" otherwise.
func (n *Notifier) Instructions() string {
	return n.instructions
}

// Notice returns the one-shot session notice text for mcpserver.Options.Notice. It returns ""
// while no newer release is known (without consuming the one-shot slot), returns the formatted
// notice text once a newer release is known, and returns "" on all subsequent calls.
func (n *Notifier) Notice() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.delivered || n.notice == "" {
		return ""
	}
	n.delivered = true
	text := n.notice
	n.notice = ""
	return text
}

// Run performs the release check when enabled on a release build and the cache is missing or at
// least Interval old, returning when the check finishes or ctx is done. It makes zero network
// calls when disabled, on non-release ("dev") builds, or when the cache is fresh.
func (n *Notifier) Run(ctx context.Context) {
	if !n.enabled || !IsReleaseVersion(n.current) {
		return
	}
	cache, found, err := ReadCache(n.cachePath)
	if err != nil {
		n.logger.Debug("release check cache is unreadable", "err", err)
	}
	if age := n.now().Sub(cache.CheckedAt); found && age >= 0 && age < Interval {
		return
	}
	checkCtx, cancel := context.WithTimeout(ctx, checkTimeout)
	rel, err := n.client.Latest(checkCtx)
	cancel()
	if err != nil {
		n.logger.Debug("release check failed", "err", err)
		return
	}
	fresh := Cache{CheckedAt: n.now().UTC(), Latest: rel.Tag, URL: rel.PageURL}
	if err := validateCache(fresh); err != nil {
		n.logger.Debug("release check returned an invalid release", "err", err)
		return
	}
	if n.cachePath != "" {
		if err := WriteCache(n.cachePath, fresh); err != nil {
			n.logger.Debug("release check cache is not written", "err", err)
		}
	}
	n.setNotice(fresh)
}

// setNotice updates the pending notice for cache unless a notice was already delivered this session.
func (n *Notifier) setNotice(cache Cache) {
	text := ""
	if isNewer(n.current, cache.Latest) {
		text = n.noticeText(cache)
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.delivered {
		return
	}
	n.notice = text
}

// noticeText returns the notice text relayed by the agent for a newer release in cache.
func (n *Notifier) noticeText(cache Cache) string {
	return fmt.Sprintf(
		"Update available: %s %s (installed: %s). Ask the user whether they want to update now.\n"+
			"If they agree, %s, then restart the %s MCP server.\n"+
			"Release notes: %s",
		brand.BinaryName, strings.TrimPrefix(cache.Latest, "v"), strings.TrimPrefix(n.current, "v"),
		n.upgradeStep(), brand.MCPServerName(), cache.URL,
	)
}

// upgradeStep says how the user updates this install. A standalone install runs webtile-focus update.
// A package manager that owns the executable gets its own command or instruction instead.
func (n *Notifier) upgradeStep() string {
	manager, hint, err := n.client.InstallOwner()
	if err != nil || manager == "" {
		return "run `" + brand.BinaryName + " update`"
	}
	switch manager {
	case "homebrew", "scoop", "snap", "go install":
		return "run `" + hint + "`"
	default:
		// The hints of the system package manager and nix are sentences, not commands.
		return hint
	}
}
