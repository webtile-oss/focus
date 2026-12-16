package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/webtile-oss/focus/internal/daemon"
	"github.com/webtile-oss/focus/internal/harnesscan"
	"github.com/webtile-oss/focus/internal/setup"
)

func TestDoctorHarnessScanReportsBrokenAsFailAndIncludesScanJSON(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	binDir := filepath.Join(root, "bin")
	ws := filepath.Join(root, "ws")
	for _, d := range []string{home, binDir, ws} {
		if err := os.MkdirAll(d, 0o755); err != nil { //nolint:gosec // G301: test dir.
			t.Fatal(err)
		}
	}
	for _, tool := range []string{"claude", "pi"} {
		if err := os.WriteFile(filepath.Join(binDir, tool), []byte("#!/bin/sh\n"), 0o755); err != nil { //nolint:gosec // G306: test bin.
			t.Fatal(err)
		}
	}
	// Claude has a broken ENOENT command -> doctor must report FAIL and ok:false (exit 1).
	if err := os.WriteFile(filepath.Join(home, ".claude.json"),
		[]byte(`{"mcpServers":{"webtile-focus":{"command":"/does/not/exist/webtile-focus","args":["mcp"]}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// Pi has webtile-focus with empty (proxy-only) exposure + pi-mcp-adapter@7.0.1 -> WARN finding, included in report.Scan.
	if err := os.MkdirAll(filepath.Join(home, ".pi", "agent"), 0o700); err != nil {
		t.Fatal(err)
	}
	focusBin := filepath.Join(binDir, "webtile-focus")
	if err := os.WriteFile(focusBin, []byte("#!/bin/sh\n"), 0o755); err != nil { //nolint:gosec // G306: test bin.
		t.Fatal(err)
	}
	focusJSON, err := json.Marshal(focusBin)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".pi", "agent", "mcp.json"),
		[]byte(`{"mcpServers":{"webtile-focus":{"command":`+string(focusJSON)+`,"args":["mcp"]}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".pi", "agent", "settings.json"),
		[]byte(`{"packages":["npm:pi-mcp-adapter@7.0.1"]}`), 0o600); err != nil {
		t.Fatal(err)
	}

	subprocCalled := false
	host := doctorHost{
		goVersion:        "go1.27",
		goos:             "linux",
		goarch:           "amd64",
		gomaxprocs:       2,
		getenv:           func(string) string { return "" },
		lookPath:         func(string) (string, error) { return "", os.ErrNotExist },
		defaultTrustFile: func() (string, error) { return filepath.Join(root, "trust.json"), nil },
		probeDaemon: func(context.Context, daemonClientSettings) (*daemon.HealthResponse, string, error) {
			return nil, filepath.Join(root, "daemon.sock"), daemon.ErrDaemonUnreachable
		},
		setupEnv: func() setup.Env {
			return setup.Env{
				Home: home,
				Cwd:  ws,
				GOOS: "linux",
				Getenv: func(k string) string {
					if k == "PATH" {
						return binDir
					}
					return ""
				},
				RunCommand: func(context.Context, string, string, []string, []string) (setup.CommandResult, error) {
					subprocCalled = true
					return setup.CommandResult{}, nil
				},
			}
		},
	}

	var out, errBuf bytes.Buffer
	code := executeDoctor(t.Context(), []string{"--workspace", ws, "--json"}, host, &out, &errBuf)
	if code != exitFailure {
		t.Fatalf("doctor exit = %d, want %d (stdout=%s stderr=%s)", code, exitFailure, out.String(), errBuf.String())
	}
	if subprocCalled {
		t.Fatal("doctor must never invoke harness subprocesses")
	}

	var rep doctorReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("decode doctor json: %v\n%s", err, out.String())
	}
	if rep.OK {
		t.Fatalf("report.OK = true, want false when registered command is ENOENT")
	}
	if rep.Scan == nil || rep.Scan.Product != "webtile-focus" {
		t.Fatalf("report.Scan missing or wrong product: %+v", rep.Scan)
	}
	var claudeBroken, piAdapter bool
	for _, h := range rep.Harnesses {
		if h.Name == "claude" && h.Broken {
			claudeBroken = true
		}
		if h.Name == "pi" {
			for _, f := range h.Findings {
				if f.Code == harnesscan.CodeShadowedByPiMCPAdapter {
					piAdapter = true
				}
			}
		}
	}
	if !claudeBroken || !piAdapter {
		t.Fatalf("expected claudeBroken=%t piAdapter=%t in %+v", claudeBroken, piAdapter, rep.Harnesses)
	}

	// Text output must print FAIL for ENOENT and WARN for pi-mcp-adapter.
	out.Reset()
	errBuf.Reset()
	code = executeDoctor(t.Context(), []string{"--workspace", ws}, host, &out, &errBuf)
	if code != exitFailure {
		t.Fatalf("doctor text exit = %d, want %d", code, exitFailure)
	}
	if !strings.Contains(out.String(), "FAIL harness/claude:") || !strings.Contains(out.String(), "WARN harness/pi:") {
		t.Fatalf("unexpected doctor text output:\n%s", out.String())
	}
}
