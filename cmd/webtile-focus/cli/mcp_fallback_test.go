package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/webtile-oss/focus/internal/engine"
)

// TestMCPFallbackInProcess makes the daemon directory unusable: the socket sits under a regular file, and HOME and
// the XDG directories point below the same file. The socket is passed explicitly, so the default endpoint is never
// resolved and this test cannot reach a running daemon. Tool calls must still be answered in this process, and the
// warning must be written once to stderr.
func TestMCPFallbackInProcess(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Windows daemon endpoint is TCP on 127.0.0.1, which this test must not reach")
	}
	// A short directory keeps the socket path within the Unix socket length limit.
	base, err := os.MkdirTemp("", "mcpfb")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	ws := t.TempDir()
	fb := &fakeBackend{
		statusRes: &engine.StatusResult{
			Success:   true,
			Workspace: ws,
			Trusted:   true,
			Version:   "fallback-in-process",
		},
	}
	withFakeBackend(t, fb)

	blocker := filepath.Join(base, "blocker")
	if err := os.WriteFile(blocker, []byte("a regular file, not a directory"), 0o600); err != nil {
		t.Fatalf("write blocker: %v", err)
	}
	socket := filepath.Join(blocker, "run", "daemon.sock")
	env := map[string]string{
		"HOME":            blocker,
		"XDG_RUNTIME_DIR": filepath.Join(blocker, "run"),
		"XDG_CACHE_HOME":  filepath.Join(blocker, "cache"),
	}
	for key, value := range env {
		t.Setenv(key, value)
	}
	getenv := func(key string) string { return env[key] }

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	var stderr bytes.Buffer
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	done := make(chan int, 1)
	go func() {
		done <- executeMCP(ctx, []string{"--socket", socket, "--log-level", "error"}, getenv, inR, outW, &stderr)
		_ = outW.Close()
	}()

	reader := bufio.NewReader(outR)
	send := func(msg map[string]any) {
		t.Helper()
		b, err := json.Marshal(msg)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := inW.Write(append(b, '\n')); err != nil {
			t.Fatalf("write rpc frame: %v", err)
		}
	}
	recv := func() map[string]any {
		t.Helper()
		line, err := reader.ReadBytes('\n')
		if err != nil {
			t.Fatalf("read rpc frame: %v (stderr=%s)", err, stderr.String())
		}
		var doc map[string]any
		if err := json.Unmarshal(bytes.TrimSpace(line), &doc); err != nil {
			t.Fatalf("stdout contained non-JSON-RPC line %q: %v", string(line), err)
		}
		return doc
	}

	send(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params": map[string]any{
			"protocolVersion": "2025-03-26",
			"capabilities":    map[string]any{},
			"clientInfo":      map[string]any{"name": "test-client", "version": "1.0"},
		},
	})
	recv()
	send(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})

	for id := 2; id <= 3; id++ {
		send(map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      "workspace_status",
				"arguments": map[string]any{"workspace": ws},
			},
		})
		resp := recv()
		result, _ := resp["result"].(map[string]any)
		if isErr, _ := result["isError"].(bool); isErr {
			t.Fatalf("workspace_status call %d returned isError: %+v", id, result)
		}
		if text := toolText(result); !strings.Contains(text, "fallback-in-process") {
			t.Fatalf("workspace_status call %d did not come from the in-process backend: %s", id, text)
		}
	}

	_ = inW.Close()
	if code := <-done; code != exitOK {
		t.Fatalf("executeMCP exit code = %d, want %d; stderr %s", code, exitOK, stderr.String())
	}
	const warning = "the shared daemon directory cannot be used"
	if n := strings.Count(stderr.String(), warning); n != 1 {
		t.Fatalf("fallback warning written %d times, want once; stderr %s", n, stderr.String())
	}
	if !strings.Contains(stderr.String(), "XDG_RUNTIME_DIR") {
		t.Fatalf("fallback warning does not name the fix; stderr %s", stderr.String())
	}
}

// toolText returns the text of the first content item of a tool result.
func toolText(result map[string]any) string {
	items, _ := result["content"].([]any)
	if len(items) == 0 {
		return ""
	}
	item, _ := items[0].(map[string]any)
	text, _ := item["text"].(string)
	return text
}
