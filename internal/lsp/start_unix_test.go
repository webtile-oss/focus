//go:build unix

package lsp

import (
	"context"
	"testing"
	"time"

	"github.com/webtile-oss/focus/internal/config"
	"github.com/webtile-oss/focus/internal/ferr"
)

func TestStartClientReturnsAtDeadlineWhenInitializeHangs(t *testing.T) {
	t.Parallel()

	// A server that never answers initialize and does not exit when stdin closes, like a hung gopls.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	resolved := ResolvedServer{Language: "go", Name: "hung-server", Binary: "/bin/sh", Args: []string{"-c", "sleep 30"}}

	start := time.Now()
	client, err := StartClient(ctx, resolved, t.TempDir(), config.Default())
	elapsed := time.Since(start)
	if err == nil {
		_ = client.Shutdown(t.Context())
		t.Fatal("StartClient with a hung initialize returned no error")
	}
	if code, ok := ferr.CodeOf(err); !ok || code != ferr.CodeTimeout {
		t.Fatalf("StartClient error code = %q (ok %v), want %q: %v", code, ok, ferr.CodeTimeout, err)
	}
	// The 5 s deadline plus a small margin. The hung server must be stopped at the deadline, not after a
	// further graceful-exit wait.
	if elapsed > 5600*time.Millisecond {
		t.Fatalf("StartClient returned after %v, want within 5.6s of a 5s deadline", elapsed)
	}
}
