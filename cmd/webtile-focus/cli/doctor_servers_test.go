package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestDoctorFailsWhenDetectedWorkspaceLanguageHasNoUsableServer(t *testing.T) {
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

	host := doctorHost{
		goVersion:        runtime.Version(),
		goos:             runtime.GOOS,
		goarch:           runtime.GOARCH,
		gomaxprocs:       1,
		getenv:           func(string) string { return "" },
		lookPath:         func(string) (string, error) { return "", exec.ErrNotFound },
		managedBinDir:    func() (string, error) { return filepath.Join(base, "managed"), nil },
		defaultTrustFile: func() (string, error) { return filepath.Join(base, "trust.json"), nil },
	}

	var out, errBuf bytes.Buffer
	code := executeDoctor(t.Context(), []string{"--workspace", wsDir, "--json"}, host, &out, &errBuf)
	if code != exitFailure {
		t.Fatalf("doctor --json = %d, want %d when gopls is missing for a Go workspace (stderr=%s)", code, exitFailure, errBuf.String())
	}
	var report doctorReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("decode doctor json: %v (%s)", err, out.String())
	}
	if report.OK {
		t.Fatal("report.ok = true although the detected Go language has no language server")
	}
	var goServer *doctorServerInfo
	for i := range report.Servers {
		if report.Servers[i].Language == "go" {
			goServer = &report.Servers[i]
		}
	}
	if goServer == nil || !goServer.Detected || goServer.Status != "missing" || !strings.Contains(goServer.Hint, "gopls") {
		t.Fatalf("go server = %+v, want detected, missing, with an install hint", goServer)
	}
	for _, s := range report.Servers {
		if !s.Detected && s.Hint != "" {
			t.Fatalf("language %s is not in the workspace but carries a hint %q", s.Language, s.Hint)
		}
	}

	out.Reset()
	errBuf.Reset()
	code = executeDoctor(t.Context(), []string{"--workspace", wsDir}, host, &out, &errBuf)
	if code != exitFailure {
		t.Fatalf("doctor text = %d, want %d", code, exitFailure)
	}
	if !strings.Contains(out.String(), "FAIL lsp/go [workspace]: missing") || !strings.Contains(out.String(), "hint: install gopls") {
		t.Fatalf("doctor text does not report the missing server clearly:\n%s", out.String())
	}
}
