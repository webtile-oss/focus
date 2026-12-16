package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/webtile-oss/focus/internal/config"
	"github.com/webtile-oss/focus/internal/engine"
)

func TestMCPLazyStartupDoesNotSpawnDaemonOnHandshakeOrToolsList(t *testing.T) {
	var spawnCalls atomic.Int32
	origSpawn := daemonSpawn
	daemonSpawn = func(_ context.Context, _ string, _ []string, _ []string, _ string) error {
		spawnCalls.Add(1)
		return context.Canceled
	}
	t.Cleanup(func() { daemonSpawn = origSpawn })

	var localCalls atomic.Int32
	origLocal := newLocalBackend
	newLocalBackend = func(_ config.Config, _ *slog.Logger, _ bool) (engine.Backend, func() error, error) {
		localCalls.Add(1)
		fb := &fakeBackend{statusRes: &engine.StatusResult{Success: true, Workspace: "/ws"}}
		return fb, fb.Close, nil
	}
	t.Cleanup(func() { newLocalBackend = origLocal })

	for _, tc := range []struct {
		name string
		args []string
	}{
		{"daemon mode", []string{"--socket", filepath.Join(shortSocketDir(t), "lazy.sock")}},
		{"standalone mode", []string{"--standalone"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spawnCalls.Store(0)
			localCalls.Store(0)

			inR, inW := io.Pipe()
			outR, outW := io.Pipe()
			var stderr bytes.Buffer
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()

			done := make(chan int, 1)
			go func() {
				done <- executeMCP(ctx, tc.args, func(string) string { return "" }, inR, outW, &stderr)
				_ = outW.Close()
			}()

			reader := bufio.NewReader(outR)
			send := func(msg map[string]any) {
				b, err := json.Marshal(msg)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := inW.Write(append(b, '\n')); err != nil {
					t.Fatalf("write rpc: %v", err)
				}
			}
			recv := func() map[string]any {
				line, err := reader.ReadBytes('\n')
				if err != nil {
					t.Fatalf("read rpc: %v (stderr=%s)", err, stderr.String())
				}
				var doc map[string]any
				if err := json.Unmarshal(bytes.TrimSpace(line), &doc); err != nil {
					t.Fatalf("decode rpc: %v", err)
				}
				return doc
			}

			send(map[string]any{
				"jsonrpc": "2.0", "id": 1, "method": "initialize",
				"params": map[string]any{"protocolVersion": "2025-03-26", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "t", "version": "1"}},
			})
			_ = recv()
			send(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})
			send(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/list"})
			_ = recv()

			if spawnCalls.Load() != 0 || localCalls.Load() != 0 {
				t.Fatalf("initialize + tools/list triggered backend connect (spawn=%d local=%d)", spawnCalls.Load(), localCalls.Load())
			}

			_ = inW.Close()
			if code := <-done; code != exitOK {
				t.Fatalf("executeMCP exited %d, want 0 (stderr=%s)", code, stderr.String())
			}
			if spawnCalls.Load() != 0 || localCalls.Load() != 0 {
				t.Fatalf("session exit triggered backend connect (spawn=%d local=%d)", spawnCalls.Load(), localCalls.Load())
			}
		})
	}
}

func TestMCPToolCallEmitsStructuredContentOnWire(t *testing.T) {
	ws := t.TempDir()
	fb := &fakeBackend{
		statusRes: &engine.StatusResult{Success: true, Workspace: ws, Trusted: true},
	}
	withFakeBackend(t, fb)

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	var stderr bytes.Buffer
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	done := make(chan int, 1)
	go func() {
		done <- executeMCP(ctx, []string{"--standalone"}, func(string) string { return "" }, inR, outW, &stderr)
		_ = outW.Close()
	}()

	reader := bufio.NewReader(outR)
	send := func(msg map[string]any) {
		b, _ := json.Marshal(msg)
		_, _ = inW.Write(append(b, '\n'))
	}
	recv := func() map[string]any {
		line, err := reader.ReadBytes('\n')
		if err != nil {
			t.Fatalf("read rpc: %v (stderr=%s)", err, stderr.String())
		}
		var doc map[string]any
		if err := json.Unmarshal(bytes.TrimSpace(line), &doc); err != nil {
			t.Fatalf("decode rpc: %v", err)
		}
		return doc
	}

	send(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": "2025-03-26", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "t", "version": "1"}}})
	_ = recv()
	send(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})
	send(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": map[string]any{"name": "workspace_status", "arguments": map[string]any{"workspace": ws}}})
	callResp := recv()
	res, _ := callResp["result"].(map[string]any)
	sc, ok := res["structuredContent"].(map[string]any)
	if !ok || sc["workspace"] != ws || sc["success"] != true {
		t.Fatalf("structuredContent = %#v, want object with workspace=%q success=true", res["structuredContent"], ws)
	}

	_ = inW.Close()
	if code := <-done; code != exitOK {
		t.Fatalf("executeMCP exited %d, want 0", code)
	}
}
