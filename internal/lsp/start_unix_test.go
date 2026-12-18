//go:build unix

package lsp

import (
	"context"
	"os"
	"path/filepath"
	"strings"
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

// TestStartClientPassesForgeTokensOnlyToGopls checks the real spawn path: gopls receives GITHUB_TOKEN and
// GH_TOKEN, any other server does not, and neither receives other credentials.
func TestStartClientPassesForgeTokensOnlyToGopls(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "gh-secret")
	t.Setenv("GH_TOKEN", "gh-cli-secret")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "aws-secret")

	for _, tc := range []struct {
		name       string
		wantTokens bool
	}{
		{name: "gopls", wantTokens: true},
		{name: "rust-analyzer", wantTokens: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			envFile := filepath.Join(t.TempDir(), "env")
			// The fake server records its environment and never answers initialize.
			resolved := ResolvedServer{Language: "go", Name: tc.name, Binary: "/bin/sh", Args: []string{"-c", `env > "$0"; sleep 30`, envFile}}
			ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
			defer cancel()
			if client, err := StartClient(ctx, resolved, t.TempDir(), config.Default()); err == nil {
				_ = client.Shutdown(t.Context())
				t.Fatal("StartClient with a server that never answers returned no error")
			}
			data, err := os.ReadFile(envFile) //nolint:gosec // G304: test file inside t.TempDir().
			if err != nil {
				t.Fatalf("read recorded environment: %v", err)
			}
			env := "\n" + string(data)
			for _, kv := range []string{"GITHUB_TOKEN=gh-secret", "GH_TOKEN=gh-cli-secret"} {
				if got := strings.Contains(env, "\n"+kv+"\n"); got != tc.wantTokens {
					t.Errorf("%s environment has %s = %v, want %v", tc.name, kv, got, tc.wantTokens)
				}
			}
			if strings.Contains(env, "AWS_SECRET_ACCESS_KEY=") {
				t.Errorf("%s environment has AWS_SECRET_ACCESS_KEY", tc.name)
			}
		})
	}
}
