package config

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestFromEnv(t *testing.T) {
	t.Parallel()

	env := map[string]string{
		"WEBTILE_FOCUS_LOG_LEVEL":      "DEBUG",
		"WEBTILE_FOCUS_IDLE_EVICT":     "10m",
		"WEBTILE_FOCUS_DAEMON_IDLE":    "45m",
		"WEBTILE_FOCUS_SETTLE_TIMEOUT": "3s",
		"WEBTILE_FOCUS_MAX_OPEN_DOCS":  "32",
		"WEBTILE_FOCUS_TRUST_FILE":     "/custom/trust.json",
		"WEBTILE_FOCUS_UPDATE_CHECK":   "OFF",
	}
	cfg, err := FromEnv(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("FromEnv() error = %v", err)
	}
	if cfg.LogLevel != "debug" ||
		cfg.IdleEvict != 10*time.Minute ||
		cfg.DaemonIdleTimeout != 45*time.Minute ||
		cfg.SettleTimeout != 3*time.Second ||
		cfg.MaxOpenDocs != 32 ||
		cfg.TrustFile != "/custom/trust.json" ||
		cfg.UpdateCheck != "off" {
		t.Fatalf("unexpected cfg: %+v", cfg)
	}
}

func TestFromEnvErrors(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		env  map[string]string
	}{
		{name: "bad idle evict", env: map[string]string{"WEBTILE_FOCUS_IDLE_EVICT": "notaduration"}},
		{name: "bad daemon idle", env: map[string]string{"WEBTILE_FOCUS_DAEMON_IDLE": "nope"}},
		{name: "bad settle timeout", env: map[string]string{"WEBTILE_FOCUS_SETTLE_TIMEOUT": "bad"}},
		{name: "bad max open docs", env: map[string]string{"WEBTILE_FOCUS_MAX_OPEN_DOCS": "abc"}},
		{name: "invalid log level", env: map[string]string{"WEBTILE_FOCUS_LOG_LEVEL": "verbose"}},
		{name: "invalid update check", env: map[string]string{"WEBTILE_FOCUS_UPDATE_CHECK": "maybe"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := FromEnv(func(k string) string { return tc.env[k] }); err == nil {
				t.Fatalf("FromEnv(%v) expected error, got nil", tc.env)
			}
		})
	}
}

func TestFromEnvNilGetenv(t *testing.T) {
	t.Setenv("WEBTILE_FOCUS_LOG_LEVEL", "warn")
	t.Setenv("WEBTILE_FOCUS_IDLE_EVICT", "2m")
	t.Setenv("WEBTILE_FOCUS_DAEMON_IDLE", "5m")
	t.Setenv("WEBTILE_FOCUS_SETTLE_TIMEOUT", "4s")
	t.Setenv("WEBTILE_FOCUS_MAX_OPEN_DOCS", "16")
	t.Setenv("WEBTILE_FOCUS_TRUST_FILE", "")
	t.Setenv("WEBTILE_FOCUS_UPDATE_CHECK", "on")

	cfg, err := FromEnv(nil)
	if err != nil {
		t.Fatalf("FromEnv(nil) error = %v", err)
	}
	if cfg.LogLevel != "warn" || cfg.IdleEvict != 2*time.Minute || cfg.DaemonIdleTimeout != 5*time.Minute || cfg.MaxOpenDocs != 16 || cfg.UpdateCheck != "on" {
		t.Fatalf("unexpected cfg: %+v", cfg)
	}
}

func TestValidateBounds(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		mutate func(*Config)
	}{
		{name: "invalid log level", mutate: func(c *Config) { c.LogLevel = "verbose" }},
		{name: "negative idle evict", mutate: func(c *Config) { c.IdleEvict = -time.Second }},
		{name: "negative daemon idle", mutate: func(c *Config) { c.DaemonIdleTimeout = -time.Second }},
		{name: "zero settle timeout", mutate: func(c *Config) { c.SettleTimeout = 0 }},
		{name: "negative push debounce", mutate: func(c *Config) { c.PushDebounce = -time.Millisecond }},
		{name: "zero request timeout", mutate: func(c *Config) { c.RequestTimeout = 0 }},
		{name: "zero max open docs", mutate: func(c *Config) { c.MaxOpenDocs = 0 }},
		{name: "negative context lines", mutate: func(c *Config) { c.ContextLines = -1 }},
		{name: "excessive context lines", mutate: func(c *Config) { c.ContextLines = 21 }},
		{name: "invalid update check", mutate: func(c *Config) { c.UpdateCheck = "always" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := Default()
			tc.mutate(&cfg)
			if err := cfg.Validate(); err == nil {
				t.Fatalf("Validate() expected error for %s", tc.name)
			}
		})
	}
}

func TestDefaultPaths(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "cfg"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))

	trustPath, err := DefaultTrustFile()
	if err != nil {
		t.Fatalf("DefaultTrustFile() error = %v", err)
	}
	if !strings.HasSuffix(filepath.ToSlash(trustPath), "/webtile/focus/trust.json") {
		t.Fatalf("DefaultTrustFile() = %q, unexpected suffix", trustPath)
	}

	binDir, err := DefaultManagedBinDir()
	if err != nil {
		t.Fatalf("DefaultManagedBinDir() error = %v", err)
	}
	if !strings.HasSuffix(filepath.ToSlash(binDir), "/webtile/focus/bin") {
		t.Fatalf("DefaultManagedBinDir() = %q, unexpected suffix", binDir)
	}
}
