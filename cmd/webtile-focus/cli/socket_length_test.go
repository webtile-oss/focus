package cli

import (
	"bytes"
	"errors"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/webtile-oss/focus/internal/daemon"
)

func TestSocketPathOverLimitIsRefusedBeforeDaemonStarts(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix sockets only")
	}
	longSock := filepath.Join(t.TempDir(), strings.Repeat("x", 120), "daemon.sock")

	commands := [][]string{
		{"diagnostics", "--socket", longSock},
		{"status", "--socket", longSock},
		{"stop", "--socket", longSock},
		{"doctor", "--socket", longSock},
		{"mcp", "--socket", longSock},
		{"serve", "--socket", longSock},
	}
	for _, args := range commands {
		t.Run(args[0], func(t *testing.T) {
			var out, errBuf bytes.Buffer
			code := Execute(args, nil, &out, &errBuf)
			if code != exitUsage {
				t.Fatalf("Execute(%v) = %d, want %d (stderr=%q)", args, code, exitUsage, errBuf.String())
			}
			if !strings.Contains(errBuf.String(), "socket path is") {
				t.Fatalf("stderr = %q, want socket length error", errBuf.String())
			}
		})
	}

	t.Run("env var WEBTILE_FOCUS_SOCKET over limit", func(t *testing.T) {
		t.Setenv(envSocket, longSock)
		var out, errBuf bytes.Buffer
		code := Execute([]string{"status"}, nil, &out, &errBuf)
		if code != exitUsage || !strings.Contains(errBuf.String(), "socket path is") {
			t.Fatalf("status with long env socket = (%d, %q), want exit 2 with limit", code, errBuf.String())
		}
	})
}

func TestStoppedProbeReportsDefaultUnixSocketNotTCP(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix sockets only")
	}
	t.Parallel()
	sock := filepath.Join(t.TempDir(), "daemon.sock")
	// Use a loopback port that is not listening so the probe cannot hit any host daemon.
	settings := daemonClientSettings{
		socket: sock,
		listen: "127.0.0.1:1",
	}
	_, _, ep, err := probeDaemonDirect(t.Context(), settings, nil)
	if !errors.Is(err, daemon.ErrDaemonUnreachable) {
		t.Fatalf("err = %v, want ErrDaemonUnreachable", err)
	}
	if ep != sock {
		t.Fatalf("stopped unix probe endpoint = %q, want default unix socket %q (not TCP)", ep, sock)
	}
}
