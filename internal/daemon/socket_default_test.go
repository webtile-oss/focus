package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestMaxSocketPath(t *testing.T) {
	t.Parallel()
	if got := MaxSocketPath("linux"); got != 107 {
		t.Fatalf("linux = %d, want 107", got)
	}
	if got := MaxSocketPath("darwin"); got != 103 {
		t.Fatalf("darwin = %d, want 103", got)
	}
	if got := MaxSocketPath("windows"); got != 0 {
		t.Fatalf("windows = %d, want 0", got)
	}
}

func TestCheckSocketPathNamesTheLimit(t *testing.T) {
	t.Parallel()
	longPath := "/" + strings.Repeat("a", 120) + "/daemon.sock"
	err := checkSocketPathFor(longPath, "darwin")
	if err == nil || !strings.Contains(err.Error(), "103") || !strings.Contains(err.Error(), "darwin") {
		t.Fatalf("darwin error = %v, want limit 103", err)
	}
	err = checkSocketPathFor(longPath, "linux")
	if err == nil || !strings.Contains(err.Error(), "107") || !strings.Contains(err.Error(), "linux") {
		t.Fatalf("linux error = %v, want limit 107", err)
	}
	if err := checkSocketPathFor(longPath, "windows"); err != nil {
		t.Fatalf("windows error = %v, want nil", err)
	}
	if err := checkSocketPathFor(strings.Repeat("x", 103), "darwin"); err != nil {
		t.Fatalf("exact 103 bytes on darwin error = %v, want nil", err)
	}
}

func TestDefaultSocketPathStaysWithinTheSystemLimit(t *testing.T) {
	t.Parallel()
	longDir := "/" + strings.Repeat("very-long-segment/", 8) + "home"
	tests := []struct {
		name      string
		env       socketEnv
		wantExact string
		wantPref  string
	}{
		{
			name: "linux XDG_RUNTIME_DIR fits",
			env: socketEnv{
				goos:         "linux",
				getenv:       func(k string) string { return map[string]string{"XDG_RUNTIME_DIR": "/run/user/1000"}[k] },
				userCacheDir: func() (string, error) { return "/home/u/.cache", nil },
				tempDir:      func() string { return "/var/tmp" },
				uid:          1000,
				privateDir:   func(string) bool { return false },
			},
			wantExact: "/run/user/1000/webtile/focus/daemon.sock",
		},
		{
			name: "linux probes private /run/user/<uid> when XDG_RUNTIME_DIR unset",
			env: socketEnv{
				goos:         "linux",
				getenv:       func(string) string { return "" },
				userCacheDir: func() (string, error) { return longDir + "/.cache", nil },
				tempDir:      func() string { return "/var/tmp" },
				uid:          1000,
				privateDir:   func(d string) bool { return d == "/run/user/1000" },
			},
			wantExact: "/run/user/1000/webtile/focus/daemon.sock",
		},
		{
			name: "linux ignores non-private /run/user/<uid> and uses short temp fallback when cache too long",
			env: socketEnv{
				goos:         "linux",
				getenv:       func(string) string { return "" },
				userCacheDir: func() (string, error) { return longDir + "/.cache", nil },
				tempDir:      func() string { return "/var/tmp" },
				uid:          1000,
				privateDir:   func(string) bool { return false },
			},
			wantPref: "/var/tmp/wtf-",
		},
		{
			name: "darwin never probes /run/user and uses short temp fallback on long HOME",
			env: socketEnv{
				goos:         "darwin",
				getenv:       func(string) string { return "" },
				userCacheDir: func() (string, error) { return longDir + "/Library/Caches", nil },
				tempDir:      func() string { return "/var/folders/1w/5gn/T" },
				uid:          501,
				privateDir:   func(string) bool { t.Error("darwin must not probe /run/user"); return true },
			},
			wantPref: "/var/folders/1w/5gn/T/wtf-",
		},
		{
			name: "darwin uses short cache dir when it fits",
			env: socketEnv{
				goos:         "darwin",
				getenv:       func(string) string { return "" },
				userCacheDir: func() (string, error) { return "/Users/a/Library/Caches", nil },
				tempDir:      func() string { return "/var/folders/1w/5gn/T" },
				uid:          501,
				privateDir:   func(string) bool { return false },
			},
			wantExact: "/Users/a/Library/Caches/webtile/focus/run/daemon.sock",
		},
		{
			name: "returns empty when no candidate fits",
			env: socketEnv{
				goos:         "darwin",
				getenv:       func(string) string { return longDir },
				userCacheDir: func() (string, error) { return longDir, nil },
				tempDir:      func() string { return longDir },
				uid:          501,
				privateDir:   func(string) bool { return false },
			},
			wantExact: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := defaultSocketPath(tc.env)
			if tc.wantExact != "" || tc.wantPref == "" {
				if got != tc.wantExact {
					t.Fatalf("defaultSocketPath = %q, want %q", got, tc.wantExact)
				}
			} else {
				if !strings.HasPrefix(got, tc.wantPref) || !strings.HasSuffix(got, "/daemon.sock") {
					t.Fatalf("defaultSocketPath = %q, want prefix %q and /daemon.sock suffix", got, tc.wantPref)
				}
				if limit := MaxSocketPath(tc.env.goos); len(got) > limit {
					t.Fatalf("len(%q) = %d > %d", got, len(got), limit)
				}
			}
		})
	}
}

func TestIsPrivateDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix permissions")
	}
	t.Parallel()
	root := t.TempDir()

	priv := filepath.Join(root, "priv")
	if err := os.Mkdir(priv, 0o700); err != nil {
		t.Fatal(err)
	}
	if !isPrivateDir(priv) {
		t.Fatalf("isPrivateDir(%q) = false, want true", priv)
	}

	open := filepath.Join(root, "open")
	if err := os.Mkdir(open, 0o755); err != nil { //nolint:gosec // G301: intentional world-readable dir for test.
		t.Fatal(err)
	}
	if err := os.Chmod(open, 0o755); err != nil { //nolint:gosec // G302: bypass umask in test.
		t.Fatal(err)
	}
	if isPrivateDir(open) {
		t.Fatalf("isPrivateDir(0755) = true, want false")
	}

	link := filepath.Join(root, "link")
	if err := os.Symlink(priv, link); err != nil {
		t.Fatal(err)
	}
	if isPrivateDir(link) {
		t.Fatalf("isPrivateDir(symlink) = true, want false")
	}

	reg := filepath.Join(root, "file")
	if err := os.WriteFile(reg, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if isPrivateDir(reg) {
		t.Fatalf("isPrivateDir(file) = true, want false")
	}
	if isPrivateDir(filepath.Join(root, "missing")) {
		t.Fatalf("isPrivateDir(missing) = true, want false")
	}
}

func TestEnsureRunningAndNewRefuseSocketPathOverLimit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix sockets only")
	}
	t.Parallel()
	longSock := filepath.Join(t.TempDir(), strings.Repeat("x", 120), "daemon.sock")

	spawned := false
	_, err := EnsureRunning(t.Context(), EnsureOptions{
		SocketPath: longSock,
		Spawn: func(_ context.Context, _ string, _ []string, _ []string, _ string) error {
			spawned = true
			return nil
		},
	})
	if err == nil || !strings.Contains(err.Error(), "socket path is") {
		t.Fatalf("EnsureRunning error = %v, want socket path length error", err)
	}
	if spawned {
		t.Fatal("EnsureRunning must refuse over-limit socket path before spawning")
	}

	_, err = New(Options{
		Backend:    &fakeBackend{},
		SocketPath: longSock,
		Listen:     "off",
	})
	var cfgErr *ConfigError
	if !errors.As(err, &cfgErr) || !strings.Contains(err.Error(), "socket path is") {
		t.Fatalf("New error = %v, want *ConfigError naming socket limit", err)
	}
}

func TestDaemonSpawnEnvIsolatesPiSessionTempDir(t *testing.T) {
	t.Parallel()
	base := []string{
		"HOME=/home/user",
		"PATH=/usr/bin:/bin",
		"PI_DISK_TMP_ACTIVE=1",
		"PI_SESSION_TMP_ROOT=/home/user/.local/state/pi/tmp/sessions/session.abc",
		"PI_TEMP_BASE=/home/user/.local/state/pi/tmp",
		"PI_SUBAGENTS_TEMP_ROOT=/home/user/.local/state/pi/subagents",
		"TMPDIR=/home/user/.local/state/pi/tmp/sessions/session.abc/tmp",
		"GOTMPDIR=/home/user/.local/state/pi/tmp/sessions/session.abc/gotmp",
	}
	got := daemonSpawnEnv(base, []string{"EXTRA=1"}, "/home/user/.cache/webtile/focus/tmp")
	for _, banned := range []string{"PI_DISK_TMP_ACTIVE=", "PI_SESSION_TMP_ROOT=", "PI_TEMP_BASE=", "PI_SUBAGENTS_TEMP_ROOT=", "session.abc"} {
		for _, entry := range got {
			if strings.Contains(entry, banned) {
				t.Errorf("spawned daemon env leaked %q in %q", banned, entry)
			}
		}
	}
	if !slices.Contains(got, "TMPDIR=/home/user/.cache/webtile/focus/tmp") {
		t.Errorf("missing isolated TMPDIR in %v", got)
	}
	if !slices.Contains(got, "GOTMPDIR=/home/user/.cache/webtile/focus/tmp") {
		t.Errorf("missing isolated GOTMPDIR in %v", got)
	}
	if !slices.Contains(got, "EXTRA=1") {
		t.Errorf("missing EXTRA=1 in %v", got)
	}

	// Non-Pi environment leaves TMPDIR untouched.
	normal := []string{"HOME=/home/user", "TMPDIR=/custom/tmp"}
	if gotNormal := daemonSpawnEnv(normal, nil, "/home/user/.cache/webtile/focus/tmp"); gotNormal != nil {
		t.Fatalf("non-Pi env without extra = %v, want nil (inherit parent)", gotNormal)
	}
}
