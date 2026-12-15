package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"path/filepath"
	"testing"
	"time"

	"github.com/webtile-oss/focus/internal/engine"
	"github.com/webtile-oss/focus/internal/trust"
)

func diagRequest(workspace string, files []string) engine.DiagnosticsRequest {
	return engine.DiagnosticsRequest{Workspace: workspace, Files: files}
}

// TestMCPCallsWithoutWorkspaceUseTheLaunchDirectory drives every MCP tool through the real stdio server with the
// optional workspace omitted: each one must reach the backend with the directory the MCP server was launched in.
func TestMCPCallsWithoutWorkspaceUseTheLaunchDirectory(t *testing.T) {
	launch := t.TempDir()
	canonLaunch, err := trust.CanonicalPath(launch)
	if err != nil {
		t.Fatal(err)
	}
	origGetwd := mcpGetwd
	mcpGetwd = func() (string, error) { return launch, nil }
	t.Cleanup(func() { mcpGetwd = origGetwd })

	fb := &fakeBackend{}
	withFakeBackend(t, fb)

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	var stderr bytes.Buffer
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	done := make(chan int, 1)
	go func() {
		done <- executeMCP(ctx, []string{"--standalone"}, func(string) string { return "" }, inR, outW, &stderr)
		_ = outW.Close()
	}()

	reader := bufio.NewReader(outR)
	nextID := 0
	call := func(method string, params map[string]any) {
		t.Helper()
		nextID++
		b, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": nextID, "method": method, "params": params})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := inW.Write(append(b, '\n')); err != nil {
			t.Fatalf("write rpc frame: %v", err)
		}
		line, err := reader.ReadBytes('\n')
		if err != nil {
			t.Fatalf("read rpc frame: %v (stderr=%s)", err, stderr.String())
		}
		var doc map[string]any
		if err := json.Unmarshal(bytes.TrimSpace(line), &doc); err != nil {
			t.Fatalf("non-JSON-RPC output %q: %v", line, err)
		}
		if doc["error"] != nil {
			t.Fatalf("%s returned a JSON-RPC error: %v", method, doc["error"])
		}
	}
	tool := func(name string, args map[string]any) {
		call("tools/call", map[string]any{"name": name, "arguments": args})
	}

	call("initialize", map[string]any{
		"protocolVersion": "2025-03-26",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "test-client", "version": "1.0"},
	})
	tool("diagnostics", map[string]any{"files": []string{"main.go"}})
	tool("definition", map[string]any{"file": "main.go", "line": 1, "symbol": "main"})
	tool("references", map[string]any{"file": "main.go", "line": 1, "symbol": "main"})
	tool("hover", map[string]any{"file": "main.go", "line": 1, "symbol": "main"})
	tool("symbols", map[string]any{"query": "Handler"})
	tool("workspace_status", map[string]any{})

	_ = inW.Close()
	if code := <-done; code != exitOK {
		t.Fatalf("executeMCP exited %d (stderr=%s)", code, stderr.String())
	}

	fb.mu.Lock()
	defer fb.mu.Unlock()
	got := map[string]string{
		"diagnostics":      fb.diagReq.Workspace,
		"definition":       fb.defReq.Workspace,
		"references":       fb.refReq.Workspace,
		"hover":            fb.hoverReq.Workspace,
		"symbols":          fb.symReq.Workspace,
		"workspace_status": fb.statusReq.Workspace,
	}
	for name, ws := range got {
		if ws != canonLaunch {
			t.Errorf("%s reached the backend with workspace %q, want the launch directory %q", name, ws, canonLaunch)
		}
	}
}

func TestDefaultWorkspaceBackendKeepsExplicitAndForeignRequests(t *testing.T) {
	launch := filepath.Join(t.TempDir(), "repo")
	other := filepath.Join(t.TempDir(), "other")
	fb := &fakeBackend{}
	b := defaultWorkspaceBackend{Backend: fb, workspace: launch}
	ctx := t.Context()

	cases := []struct {
		name      string
		workspace string
		files     []string
		want      string
	}{
		{"omitted workspace, relative file", "", []string{"pkg/a.go"}, launch},
		{"omitted workspace, absolute file inside", "", []string{filepath.Join(launch, "pkg", "a.go")}, launch},
		{"omitted workspace, absolute file in another repository", "", []string{filepath.Join(other, "b.go")}, ""},
		{"explicit workspace is never replaced", other, []string{"b.go"}, other},
		{"no files at all", "", nil, launch},
	}
	for _, tc := range cases {
		if _, err := b.Diagnostics(ctx, diagRequest(tc.workspace, tc.files)); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		fb.mu.Lock()
		got := fb.diagReq.Workspace
		fb.mu.Unlock()
		if got != tc.want {
			t.Errorf("%s: workspace = %q, want %q", tc.name, got, tc.want)
		}
	}

	empty := defaultWorkspaceBackend{Backend: fb}
	if _, err := empty.Diagnostics(ctx, diagRequest("", nil)); err != nil {
		t.Fatal(err)
	}
	fb.mu.Lock()
	defer fb.mu.Unlock()
	if fb.diagReq.Workspace != "" {
		t.Errorf("without a launch directory the request must stay unchanged, got %q", fb.diagReq.Workspace)
	}
}
