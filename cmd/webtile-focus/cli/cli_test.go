package cli

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/webtile-oss/focus/internal/brand"
	"github.com/webtile-oss/focus/internal/daemon"
	"github.com/webtile-oss/focus/internal/ferr"
	"github.com/webtile-oss/focus/internal/selfupdate"
	"github.com/webtile-oss/focus/internal/setup"
	"github.com/webtile-oss/focus/internal/trust"
	"github.com/webtile-oss/focus/internal/version"
)

func TestExecuteHelpDispatchAndVersion(t *testing.T) {
	tests := []struct {
		name       string
		args       []string
		wantCode   int
		wantStdout string
		wantStderr string
	}{
		{
			name:       "help long flag",
			args:       []string{"--help"},
			wantCode:   exitOK,
			wantStdout: "Webtile Focus (webtile-focus)",
		},
		{
			name:       "help short flag",
			args:       []string{"-h"},
			wantCode:   exitOK,
			wantStdout: "diagnostics",
		},
		{
			name:       "no args prints usage and exits 2",
			args:       nil,
			wantCode:   exitUsage,
			wantStdout: "Usage:",
		},
		{
			name:       "unknown global flag exits 2",
			args:       []string{"--bogus"},
			wantCode:   exitUsage,
			wantStderr: "flag provided but not defined",
		},
		{
			name:       "unknown command exits 2",
			args:       []string{"does-not-exist"},
			wantCode:   exitUsage,
			wantStderr: "unknown command does-not-exist",
		},
		{
			name:       "version succeeds",
			args:       []string{"version"},
			wantCode:   exitOK,
			wantStdout: version.Info() + "\n",
		},
		{
			name:       "long --version flag succeeds",
			args:       []string{"--version"},
			wantCode:   exitOK,
			wantStdout: version.Info() + "\n",
		},
		{
			name:       "single-dash -version flag succeeds",
			args:       []string{"-version"},
			wantCode:   exitOK,
			wantStdout: version.Info() + "\n",
		},
		{
			name:       "short -v flag succeeds",
			args:       []string{"-v"},
			wantCode:   exitOK,
			wantStdout: version.Info() + "\n",
		},
		{
			name:       "version with extra arg exits 2",
			args:       []string{"version", "extra"},
			wantCode:   exitUsage,
			wantStderr: "version takes no arguments",
		},
		{
			name:       "--version with extra arg exits 2",
			args:       []string{"--version", "extra"},
			wantCode:   exitUsage,
			wantStderr: "version takes no arguments",
		},
		{
			name:       "help takes precedence over --version",
			args:       []string{"--version", "--help"},
			wantCode:   exitOK,
			wantStdout: "Webtile Focus (webtile-focus)",
		},
		{
			name:       "update --version still dispatches to update subcommand",
			args:       []string{"update", "--version", "not-a-tag"},
			wantCode:   exitUsage,
			wantStderr: "--version must have the form vX.Y.Z",
		},
		{
			name:       "daemon with no subcommand exits 2",
			args:       []string{"daemon"},
			wantCode:   exitUsage,
			wantStderr: "daemon <run|status|stop>",
		},
		{
			name:       "daemon unknown subcommand exits 2",
			args:       []string{"daemon", "restart"},
			wantCode:   exitUsage,
			wantStderr: "unknown daemon subcommand",
		},
		{
			name:       "daemon help exits 0",
			args:       []string{"daemon", "--help"},
			wantCode:   exitOK,
			wantStdout: "Alias for 'serve'",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var out, errBuf bytes.Buffer
			got := Execute(tc.args, strings.NewReader(""), &out, &errBuf)
			if got != tc.wantCode {
				t.Fatalf("Execute(%v) = %d, want %d (stdout=%q stderr=%q)", tc.args, got, tc.wantCode, out.String(), errBuf.String())
			}
			if tc.wantStdout != "" && !strings.Contains(out.String(), tc.wantStdout) {
				t.Errorf("stdout = %q, want substring %q", out.String(), tc.wantStdout)
			}
			if tc.wantStderr != "" && !strings.Contains(errBuf.String(), tc.wantStderr) {
				t.Errorf("stderr = %q, want substring %q", errBuf.String(), tc.wantStderr)
			}
		})
	}
}

func TestParseArgsInterspersedAndTerminator(t *testing.T) {
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	var files stringList
	fs.Var(&files, "file", "file")
	mode := fs.String("mode", "", "mode")
	asJSON := fs.Bool("json", false, "json")

	pos, err := parseArgs(fs, []string{"pos1.go", "--file", "a.go", "--json", "--mode=--", "pos2.go", "--", "--not-a-flag"})
	if err != nil {
		t.Fatalf("parseArgs: %v", err)
	}
	if !*asJSON || *mode != "--" {
		t.Fatalf("flags parsed wrong: json=%v mode=%q", *asJSON, *mode)
	}
	if len(files) != 1 || files[0] != "a.go" {
		t.Fatalf("files = %v, want [a.go]", files)
	}
	wantPos := []string{"pos1.go", "pos2.go", "--not-a-flag"}
	if strings.Join(pos, ",") != strings.Join(wantPos, ",") {
		t.Fatalf("positional = %v, want %v", pos, wantPos)
	}
	visited := visitedFlags(fs)
	for _, name := range []string{"file", "json", "mode"} {
		if !visited[name] {
			t.Errorf("visitedFlags missing %q", name)
		}
	}
}

func TestTrustAddListRevoke(t *testing.T) {
	isolatePaths(t)
	tmp := t.TempDir()
	trustFile := filepath.Join(tmp, "trust.json")
	repoA := filepath.Join(tmp, "repo-a")
	repoB := filepath.Join(tmp, "repo-b")
	if err := os.MkdirAll(repoA, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(repoB, 0o750); err != nil {
		t.Fatal(err)
	}

	// Empty list initially.
	var out, errBuf bytes.Buffer
	if code := Execute([]string{"trust", "--list", "--trust-file", trustFile}, nil, &out, &errBuf); code != exitOK {
		t.Fatalf("trust --list = %d (%s)", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "no trusted workspaces") {
		t.Errorf("expected empty list message, got %q", out.String())
	}

	// Trust repoA and repoB (interspersed flags!).
	out.Reset()
	errBuf.Reset()
	if code := Execute([]string{"trust", repoA, "--trust-file", trustFile}, nil, &out, &errBuf); code != exitOK {
		t.Fatalf("trust repoA = %d (%s)", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "trusted ") {
		t.Errorf("unexpected stdout: %q", out.String())
	}
	out.Reset()
	if code := Execute([]string{"trust", "--trust-file", trustFile, repoB}, nil, &out, &errBuf); code != exitOK {
		t.Fatalf("trust repoB = %d (%s)", code, errBuf.String())
	}

	// List as JSON.
	out.Reset()
	if code := Execute([]string{"trust", "--list", "--json", "--trust-file", trustFile}, nil, &out, &errBuf); code != exitOK {
		t.Fatalf("trust --list --json = %d (%s)", code, errBuf.String())
	}
	var listed struct {
		Workspaces []string `json:"workspaces"`
	}
	if err := json.Unmarshal(out.Bytes(), &listed); err != nil {
		t.Fatalf("decode trust list json: %v (%q)", err, out.String())
	}
	if len(listed.Workspaces) != 2 {
		t.Fatalf("listed workspaces = %v, want 2", listed.Workspaces)
	}

	// Revoke repoA.
	out.Reset()
	if code := Execute([]string{"trust", "--revoke", repoA, "--trust-file", trustFile}, nil, &out, &errBuf); code != exitOK {
		t.Fatalf("trust --revoke = %d (%s)", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "revoked trust") {
		t.Errorf("unexpected revoke stdout: %q", out.String())
	}

	// Verify store state directly.
	store := trust.NewStore(trustFile)
	trustedA, err := store.IsTrusted(repoA)
	if err != nil || trustedA {
		t.Fatalf("repoA should not be trusted: trusted=%v err=%v", trustedA, err)
	}
	trustedB, err := store.IsTrusted(repoB)
	if err != nil || !trustedB {
		t.Fatalf("repoB should remain trusted: trusted=%v err=%v", trustedB, err)
	}

	// Invalid flag combinations -> exitUsage.
	out.Reset()
	errBuf.Reset()
	if code := Execute([]string{"trust", "--list", "--revoke", "--trust-file", trustFile}, nil, &out, &errBuf); code != exitUsage {
		t.Fatalf("trust --list --revoke = %d, want %d", code, exitUsage)
	}
	if code := Execute([]string{"trust", "--list", repoA, "--trust-file", trustFile}, nil, &out, &errBuf); code != exitUsage {
		t.Fatalf("trust --list <dir> = %d, want %d", code, exitUsage)
	}
}

func TestDoctorJSONAndTextIsolated(t *testing.T) {
	base := t.TempDir()
	wsDir := filepath.Join(base, "proj")
	if err := os.MkdirAll(wsDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "go.mod"), []byte("module example.com/proj\n\ngo 1.24\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "main.go"), []byte("package main\nfunc main() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	trustFile := filepath.Join(base, "trust.json")
	if err := trust.NewStore(trustFile).Trust(wsDir); err != nil {
		t.Fatal(err)
	}

	fakeGopls := filepath.Join(base, "bin", "gopls")
	host := doctorHost{
		goVersion:  runtime.Version(),
		goos:       runtime.GOOS,
		goarch:     runtime.GOARCH,
		gomaxprocs: 4,
		getenv:     func(string) string { return "" },
		lookPath: func(bin string) (string, error) {
			if bin == "gopls" {
				return fakeGopls, nil
			}
			return "", exec.ErrNotFound
		},
		managedBinDir:    func() (string, error) { return filepath.Join(base, "managed"), nil },
		defaultTrustFile: func() (string, error) { return trustFile, nil },
		setupEnv: func() setup.Env {
			return setup.Env{
				Home:          filepath.Join(base, "home"),
				UserConfigDir: func() (string, error) { return filepath.Join(base, "cfg"), nil },
				UserCacheDir:  func() (string, error) { return filepath.Join(base, "cache"), nil },
				Cwd:           wsDir,
				Getenv:        func(string) string { return "" },
				LookPath:      func(string) (string, error) { return "", exec.ErrNotFound },
				Executable:    func() (string, error) { return filepath.Join(base, "webtile-focus"), nil },
				Euid:          1000,
			}
		},
		probeDaemon: func(_ context.Context, _ daemonClientSettings) (*daemon.HealthResponse, string, error) {
			return &daemon.HealthResponse{
				OK:       true,
				Service:  brand.BinaryName,
				Version:  "v0.1.0",
				UptimeMs: 12000,
			}, "unix:///test/d.sock", nil
		},
	}

	var out, errBuf bytes.Buffer
	code := executeDoctor(t.Context(), []string{"--workspace", wsDir, "--json"}, host, &out, &errBuf)
	if code != exitOK {
		t.Fatalf("doctor --json = %d (stderr=%s)", code, errBuf.String())
	}
	var report doctorReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("decode doctor json: %v (%s)", err, out.String())
	}
	if !report.OK {
		t.Fatalf("report.OK = false, want true")
	}
	if !report.Trust.Trusted || report.Trust.TrustedCount != 1 {
		t.Errorf("trust = %+v, want trusted=true count=1", report.Trust)
	}
	if !report.Daemon.Running || report.Daemon.Version != "v0.1.0" {
		t.Errorf("daemon = %+v, want running v0.1.0", report.Daemon)
	}
	foundGo := false
	for _, s := range report.Servers {
		if s.Language == "go" {
			foundGo = true
			if !s.Detected || s.Status != "available" || s.Binary != fakeGopls {
				t.Errorf("go server = %+v, want detected available %s", s, fakeGopls)
			}
		}
	}
	if !foundGo {
		t.Fatalf("go server missing from report: %+v", report.Servers)
	}
	if len(report.Harnesses) != len(setup.ValidHarnesses()) {
		t.Errorf("harnesses count = %d, want %d", len(report.Harnesses), len(setup.ValidHarnesses()))
	}

	// Text mode too.
	out.Reset()
	errBuf.Reset()
	code = executeDoctor(t.Context(), []string{"--workspace", wsDir}, host, &out, &errBuf)
	if code != exitOK {
		t.Fatalf("doctor text = %d (stderr=%s)", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "OK lsp/go [workspace]: available") {
		t.Errorf("unexpected doctor text:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "OK daemon: running") {
		t.Errorf("expected daemon running line:\n%s", out.String())
	}

	// Nil health with nil error from probeDaemon must not panic.
	nilProbeHost := host
	nilProbeHost.probeDaemon = func(_ context.Context, _ daemonClientSettings) (*daemon.HealthResponse, string, error) {
		return nil, "unix:///test/d.sock", nil
	}
	out.Reset()
	errBuf.Reset()
	code = executeDoctor(t.Context(), []string{"--workspace", wsDir, "--json"}, nilProbeHost, &out, &errBuf)
	if code != exitOK {
		t.Fatalf("doctor nil probe = %d (stderr=%s)", code, errBuf.String())
	}
	var nilReport doctorReport
	if err := json.Unmarshal(out.Bytes(), &nilReport); err != nil {
		t.Fatalf("decode nil probe report: %v", err)
	}
	if nilReport.Daemon.Running || nilReport.Daemon.Error == "" {
		t.Fatalf("unexpected daemon info on nil health/nil err: %+v", nilReport.Daemon)
	}
}

func TestSetupDryRunIsolated(t *testing.T) {
	base := t.TempDir()
	binDir := filepath.Join(base, "bin")
	fakeExe := filepath.Join(binDir, brand.BinaryName)
	fakeClaude := filepath.Join(binDir, "claude")
	if err := os.MkdirAll(binDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fakeExe, []byte("fake"), 0o755); err != nil { //nolint:gosec // G306: executable test fixture.
		t.Fatal(err)
	}
	if err := os.WriteFile(fakeClaude, []byte("#!/bin/sh\n"), 0o755); err != nil { //nolint:gosec // G306: executable test fixture.
		t.Fatal(err)
	}

	origFactory := setupEnvFactory
	setupEnvFactory = func() setup.Env {
		return setup.Env{
			Home:          filepath.Join(base, "home"),
			UserConfigDir: func() (string, error) { return filepath.Join(base, "config"), nil },
			UserCacheDir:  func() (string, error) { return filepath.Join(base, "cache"), nil },
			Cwd:           base,
			GOOS:          "linux",
			Getenv: func(k string) string {
				if k == "PATH" {
					return binDir
				}
				return ""
			},
			LookPath: func(name string) (string, error) {
				if name == "claude" {
					return fakeClaude, nil
				}
				return "", exec.ErrNotFound
			},
			Executable: func() (string, error) { return fakeExe, nil },
			Argv0:      fakeExe,
			Euid:       1000,
			Now:        time.Now,
		}
	}
	t.Cleanup(func() { setupEnvFactory = origFactory })

	var out, errBuf bytes.Buffer
	code := Execute([]string{"setup", "--dry-run", "--harness", "claude", "--skill", "user"}, nil, &out, &errBuf)
	if code != exitOK {
		t.Fatalf("setup --dry-run = %d (stdout=%q stderr=%q)", code, out.String(), errBuf.String())
	}
	if !strings.Contains(out.String(), "dry run:") {
		t.Errorf("expected dry run notice, got %q", out.String())
	}
	if !strings.Contains(out.String(), "claude mcp add") {
		t.Errorf("expected planned claude command, got %q", out.String())
	}

	// Invalid harness -> exitUsage.
	out.Reset()
	errBuf.Reset()
	if code := Execute([]string{"setup", "--dry-run", "--harness", "unknown-tool"}, nil, &out, &errBuf); code != exitUsage {
		t.Fatalf("setup invalid harness = %d, want %d", code, exitUsage)
	}
}

func TestUpdateCheckAndApplyIsolated(t *testing.T) {
	isolatePaths(t)
	tmp := t.TempDir()
	fakeExe := filepath.Join(tmp, brand.BinaryName)
	if runtime.GOOS == "windows" {
		fakeExe += ".exe"
	}
	if err := os.WriteFile(fakeExe, []byte("old-binary"), 0o755); err != nil { //nolint:gosec // G306: executable test fixture.
		t.Fatal(err)
	}

	tag := "v0.2.0"
	goos := runtime.GOOS
	goarch := runtime.GOARCH
	archiveExt := ".tar.gz"
	if goos == "windows" {
		archiveExt = ".zip"
	}
	archiveName := fmt.Sprintf("%s_0.2.0_%s_%s%s", brand.BinaryName, goos, goarch, archiveExt)
	archiveBytes := buildReleaseArchive(t, goos, []byte("new-binary-v0.2.0"))
	sum := sha256.Sum256(archiveBytes)
	checksumsText := fmt.Sprintf("%s  %s\n", hex.EncodeToString(sum[:]), archiveName)

	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/" + brand.Repo + "/releases/latest", "/repos/" + brand.Repo + "/releases/tags/" + tag:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name":   tag,
				"draft":      false,
				"prerelease": false,
				"assets": []map[string]any{
					{"name": archiveName, "browser_download_url": srvURL + "/dl/" + archiveName},
					{"name": "checksums.txt", "browser_download_url": srvURL + "/dl/checksums.txt"},
				},
			})
		case "/dl/" + archiveName:
			_, _ = w.Write(archiveBytes)
		case "/dl/checksums.txt":
			_, _ = w.Write([]byte(checksumsText))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	client := &selfupdate.Client{
		APIBaseURL:      srv.URL,
		DownloadBaseURL: srv.URL + "/dl",
		GOOS:            goos,
		GOARCH:          goarch,
		ExePath:         fakeExe,
	}

	// Dev build without --version returns exitUsage.
	var out, errBuf bytes.Buffer
	if code := executeUpdate(t.Context(), nil, "dev", client, &out, &errBuf); code != exitUsage {
		t.Fatalf("dev update = %d, want %d (%s)", code, exitUsage, errBuf.String())
	}

	// --check --json on older release reports updateAvailable=true without modifying binary.
	out.Reset()
	errBuf.Reset()
	if code := executeUpdate(t.Context(), []string{"--check", "--json"}, "v0.1.0", client, &out, &errBuf); code != exitOK {
		t.Fatalf("update --check --json = %d (%s)", code, errBuf.String())
	}
	var checkRes updateJSONResult
	if err := json.Unmarshal(out.Bytes(), &checkRes); err != nil {
		t.Fatalf("decode update check json: %v (%q)", err, out.String())
	}
	if !checkRes.UpdateAvailable || checkRes.Updated || checkRes.Latest != tag {
		t.Fatalf("unexpected checkRes: %+v", checkRes)
	}

	// Actual update replaces the executable atomically.
	out.Reset()
	errBuf.Reset()
	if code := executeUpdate(t.Context(), []string{"--version", tag, "--json"}, "dev", client, &out, &errBuf); code != exitOK {
		t.Fatalf("update --version = %d (%s)", code, errBuf.String())
	}
	gotBin, err := os.ReadFile(fakeExe) //nolint:gosec // G304: reading test fixture inside t.TempDir().
	if err != nil {
		t.Fatal(err)
	}
	if string(gotBin) != "new-binary-v0.2.0" {
		t.Fatalf("replaced binary = %q, want %q", string(gotBin), "new-binary-v0.2.0")
	}

	// Managed install refused without --force.
	managedClient := *client
	managedClient.ExePath = filepath.Join(tmp, "Cellar", brand.BinaryName, "0.1.0", "bin", brand.BinaryName)
	out.Reset()
	errBuf.Reset()
	if code := executeUpdate(t.Context(), []string{"--check"}, "v0.1.0", &managedClient, &out, &errBuf); code != exitFailure {
		t.Fatalf("managed install without --force = %d, want %d", code, exitFailure)
	}
	if !strings.Contains(errBuf.String(), "homebrew") {
		t.Errorf("expected homebrew hint in stderr, got %q", errBuf.String())
	}
}

func TestRemoteDaemonTLSAndCleartextProtection(t *testing.T) {
	resolve := func(args []string, env map[string]string) daemonClientSettings {
		t.Helper()
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		cf := bindDaemonClientFlags(fs, true)
		if err := fs.Parse(args); err != nil {
			t.Fatalf("parse %v: %v", args, err)
		}
		return cf.resolve(fs, func(k string) string { return env[k] })
	}

	// 1. Remote HTTPS URL with token validates cleanly and resolves to https:// base URL.
	httpsSettings := resolve([]string{"--daemon-url", "https://focus.example.com:8443/", "--auth-token", "tok"}, nil)
	if err := httpsSettings.validate(); err != nil {
		t.Fatalf("https remote validate: %v", err)
	}
	ep, err := httpsSettings.resolveRemoteEndpoint()
	if err != nil || ep.baseURL != "https://focus.example.com:8443" || ep.loopback {
		t.Fatalf("https resolveRemoteEndpoint = (%+v, %v)", ep, err)
	}
	if httpsSettings.socketPath() != "" {
		t.Fatalf("expected empty socketPath with --daemon-url, got %q", httpsSettings.socketPath())
	}

	// 2. Remote HTTPS URL without auth-token is rejected.
	noTok := resolve([]string{"--daemon-url", "https://focus.example.com"}, nil)
	if err := noTok.validate(); err == nil || !strings.Contains(err.Error(), "auth-token") {
		t.Fatalf("remote https without token err = %v, want auth-token error", err)
	}

	// 3. Plaintext HTTP to non-loopback remote host is refused with ferr.CodeInvalidRequest.
	for _, tc := range []struct {
		name string
		args []string
	}{
		{name: "daemon-url http remote", args: []string{"--daemon-url", "http://192.0.2.10:4243", "--auth-token", "tok"}},
		{name: "listen remote host:port", args: []string{"--listen", "192.0.2.10:4243", "--auth-token", "tok"}},
		{name: "listen http remote url", args: []string{"--listen", "http://remote.example:4243", "--auth-token", "tok"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := resolve(tc.args, nil)
			err := s.validate()
			if err == nil {
				t.Fatalf("expected cleartext remote refusal for %v", tc.args)
			}
			code, ok := ferr.CodeOf(err)
			if !ok || code != ferr.CodeInvalidRequest {
				t.Fatalf("error code = (%q, %t), want %q (err=%v)", code, ok, ferr.CodeInvalidRequest, err)
			}
			if !strings.Contains(err.Error(), "https://") || !strings.Contains(err.Error(), "SSH tunnel") {
				t.Fatalf("expected https:// and SSH tunnel guidance in %q", err.Error())
			}

			// Defense-in-depth: connectRemoteDaemon also refuses directly.
			if _, connErr := connectRemoteDaemon(t.Context(), s, nil); connErr == nil {
				t.Fatal("connectRemoteDaemon unexpectedly succeeded for plaintext remote endpoint")
			} else if c, ok := ferr.CodeOf(connErr); !ok || c != ferr.CodeInvalidRequest {
				t.Fatalf("connectRemoteDaemon code = (%q, %t), want %q (err=%v)", c, ok, ferr.CodeInvalidRequest, connErr)
			}
		})
	}

	// 4. WEBTILE_FOCUS_ALLOW_INSECURE_HTTP=1 explicitly overrides cleartext refusal.
	override := resolve(
		[]string{"--daemon-url", "http://192.0.2.10:4243", "--auth-token", "tok"},
		map[string]string{envAllowInsecureHTTP: "1"},
	)
	if err := override.validate(); err != nil {
		t.Fatalf("override with %s=1 failed: %v", envAllowInsecureHTTP, err)
	}

	// 5. Loopback endpoints over http:// and bare host:port remain allowed without override.
	for _, args := range [][]string{
		{"--tcp", "--listen", "127.0.0.1:4243"},
		{"--tcp", "--listen", "localhost:4243"},
		{"--tcp", "--listen", "[::1]:4243"},
		{"--daemon-url", "http://127.0.0.1:4243"},
		{"--daemon-url", "http://localhost:4243"},
		{"--daemon-url", "http://[::1]:4243"},
	} {
		s := resolve(args, nil)
		if err := s.validate(); err != nil {
			t.Errorf("loopback %v failed validate: %v", args, err)
		}
	}
}

func buildReleaseArchive(t *testing.T, goos string, binContent []byte) []byte {
	t.Helper()
	binName := brand.BinaryName
	if goos == "windows" {
		binName += ".exe"
	}
	var buf bytes.Buffer
	if goos == "windows" {
		zw := zip.NewWriter(&buf)
		fw, err := zw.Create(binName)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fw.Write(binContent); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	if err := tw.WriteHeader(&tar.Header{
		Name: binName,
		Mode: 0o755,
		Size: int64(len(binContent)),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(binContent); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}
