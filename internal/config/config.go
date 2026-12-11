// Package config defines runtime configuration defaults, validation, and environment resolution for webtile-focus.
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/webtile-oss/focus/internal/brand"
)

// Default runtime limits and timeouts.
const (
	DefaultLogLevel          = "info"
	DefaultIdleEvict         = 15 * time.Minute
	DefaultDaemonIdleTimeout = 30 * time.Minute
	DefaultSettleTimeout     = 5 * time.Second
	DefaultPushDebounce      = 150 * time.Millisecond
	DefaultRequestTimeout    = 10 * time.Second
	DefaultMaxOpenDocs       = 64
	DefaultContextLines      = 2
	DefaultListenAddr        = "127.0.0.1:4243"
)

// Config holds runtime settings shared by the engine, daemon, MCP server, and CLI.
type Config struct {
	// LogLevel is one of debug, info, warn, error.
	LogLevel string
	// IdleEvict shuts down idle language servers after this duration (0 disables).
	IdleEvict time.Duration
	// DaemonIdleTimeout shuts down an idle daemon after this duration (0 disables).
	DaemonIdleTimeout time.Duration
	// SettleTimeout bounds how long diagnostics wait for a language server to settle.
	SettleTimeout time.Duration
	// PushDebounce waits after a matching push publishDiagnostics before returning.
	PushDebounce time.Duration
	// RequestTimeout bounds navigation/symbol LSP requests.
	RequestTimeout time.Duration
	// MaxOpenDocs bounds simultaneously open documents per language server (LRU eviction).
	MaxOpenDocs int
	// ContextLines is the default ±N inline snippet radius around definition/reference hits.
	ContextLines int
	// TrustFile overrides the workspace trust store path (empty uses <configDir>/webtile/focus/trust.json).
	TrustFile string
	// AllowUntrustedProjectBins allows project-local binaries even without explicit workspace trust (tests only).
	AllowUntrustedProjectBins bool
	// UpdateCheck controls the optional daily release check ("", "on", or "off").
	UpdateCheck string
}

// Default returns a Config populated with safe production defaults.
func Default() Config {
	return Config{
		LogLevel:          DefaultLogLevel,
		IdleEvict:         DefaultIdleEvict,
		DaemonIdleTimeout: DefaultDaemonIdleTimeout,
		SettleTimeout:     DefaultSettleTimeout,
		PushDebounce:      DefaultPushDebounce,
		RequestTimeout:    DefaultRequestTimeout,
		MaxOpenDocs:       DefaultMaxOpenDocs,
		ContextLines:      DefaultContextLines,
	}
}

// FromEnv overlays WEBTILE_FOCUS_* environment variables onto Default.
func FromEnv(getenv func(string) string) (Config, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	cfg := Default()
	if v := strings.TrimSpace(getenv(brand.EnvVar("LOG_LEVEL"))); v != "" {
		cfg.LogLevel = strings.ToLower(v)
	}
	if v := strings.TrimSpace(getenv(brand.EnvVar("IDLE_EVICT"))); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return Config{}, fmt.Errorf("%s: %w", brand.EnvVar("IDLE_EVICT"), err)
		}
		cfg.IdleEvict = d
	}
	if v := strings.TrimSpace(getenv(brand.EnvVar("DAEMON_IDLE"))); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return Config{}, fmt.Errorf("%s: %w", brand.EnvVar("DAEMON_IDLE"), err)
		}
		cfg.DaemonIdleTimeout = d
	}
	if v := strings.TrimSpace(getenv(brand.EnvVar("SETTLE_TIMEOUT"))); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return Config{}, fmt.Errorf("%s: %w", brand.EnvVar("SETTLE_TIMEOUT"), err)
		}
		cfg.SettleTimeout = d
	}
	if v := strings.TrimSpace(getenv(brand.EnvVar("MAX_OPEN_DOCS"))); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return Config{}, fmt.Errorf("%s: %w", brand.EnvVar("MAX_OPEN_DOCS"), err)
		}
		cfg.MaxOpenDocs = n
	}
	if v := strings.TrimSpace(getenv(brand.EnvVar("TRUST_FILE"))); v != "" {
		cfg.TrustFile = v
	}
	if v := strings.TrimSpace(getenv(brand.EnvVar("UPDATE_CHECK"))); v != "" {
		cfg.UpdateCheck = strings.ToLower(v)
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Validate checks that every Config field is within safe bounds.
func (c Config) Validate() error {
	switch c.LogLevel {
	case "debug", "info", "warn", "error":
	default:
		return fmt.Errorf("invalid log level %q (expected debug, info, warn, or error)", c.LogLevel)
	}
	if c.IdleEvict < 0 {
		return fmt.Errorf("idle eviction duration must be >= 0, got %s", c.IdleEvict)
	}
	if c.DaemonIdleTimeout < 0 {
		return fmt.Errorf("daemon idle timeout must be >= 0, got %s", c.DaemonIdleTimeout)
	}
	if c.SettleTimeout <= 0 {
		return fmt.Errorf("settle timeout must be > 0, got %s", c.SettleTimeout)
	}
	if c.PushDebounce < 0 {
		return fmt.Errorf("push debounce must be >= 0, got %s", c.PushDebounce)
	}
	if c.RequestTimeout <= 0 {
		return fmt.Errorf("request timeout must be > 0, got %s", c.RequestTimeout)
	}
	if c.MaxOpenDocs <= 0 {
		return fmt.Errorf("max open docs must be > 0, got %d", c.MaxOpenDocs)
	}
	if c.ContextLines < 0 || c.ContextLines > 20 {
		return fmt.Errorf("context lines must be between 0 and 20, got %d", c.ContextLines)
	}
	switch c.UpdateCheck {
	case "", "on", "off":
	default:
		return fmt.Errorf("update check must be on or off, got %q", c.UpdateCheck)
	}
	return nil
}

// DefaultTrustFile returns <user config dir>/webtile/focus/trust.json.
func DefaultTrustFile() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return brand.DirPath(dir, "trust.json"), nil
}

// DefaultManagedBinDir returns <user cache dir>/webtile/focus/bin.
func DefaultManagedBinDir() (string, error) {
	dir, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Clean(brand.DirPath(dir, "bin")), nil
}
