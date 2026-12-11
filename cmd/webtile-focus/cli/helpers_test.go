package cli

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/webtile-oss/focus/internal/config"
	"github.com/webtile-oss/focus/internal/engine"
	"github.com/webtile-oss/focus/internal/selfupdate"
)

type fakeBackend struct {
	mu sync.Mutex

	diagReq   engine.DiagnosticsRequest
	diagCalls int
	diagRes   *engine.DiagnosticsResult
	diagErr   error

	defReq engine.LocationRequest
	defRes *engine.LocationsResult
	defErr error

	refReq engine.ReferencesRequest
	refRes *engine.LocationsResult
	refErr error

	hoverReq engine.LocationRequest
	hoverRes *engine.HoverResult
	hoverErr error

	symReq engine.SymbolsRequest
	symRes *engine.SymbolsResult
	symErr error

	statusReq engine.StatusRequest
	statusRes *engine.StatusResult
	statusErr error

	closed bool
}

var _ engine.Backend = (*fakeBackend)(nil)

func (f *fakeBackend) Diagnostics(_ context.Context, req engine.DiagnosticsRequest) (*engine.DiagnosticsResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.diagReq = req
	f.diagCalls++
	if f.diagErr != nil {
		return nil, f.diagErr
	}
	if f.diagRes != nil {
		cp := *f.diagRes
		return &cp, nil
	}
	return &engine.DiagnosticsResult{
		Success:     true,
		Workspace:   req.Workspace,
		Status:      engine.StatusClean,
		Mode:        "all",
		Diagnostics: []engine.Diagnostic{},
		Servers:     []engine.ServerCheckStatus{},
	}, nil
}

func (f *fakeBackend) Definition(_ context.Context, req engine.LocationRequest) (*engine.LocationsResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.defReq = req
	if f.defErr != nil {
		return nil, f.defErr
	}
	if f.defRes != nil {
		cp := *f.defRes
		return &cp, nil
	}
	return &engine.LocationsResult{Success: true, Hits: []engine.LocationHit{}}, nil
}

func (f *fakeBackend) References(_ context.Context, req engine.ReferencesRequest) (*engine.LocationsResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refReq = req
	if f.refErr != nil {
		return nil, f.refErr
	}
	if f.refRes != nil {
		cp := *f.refRes
		return &cp, nil
	}
	return &engine.LocationsResult{Success: true, Hits: []engine.LocationHit{}}, nil
}

func (f *fakeBackend) Hover(_ context.Context, req engine.LocationRequest) (*engine.HoverResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hoverReq = req
	if f.hoverErr != nil {
		return nil, f.hoverErr
	}
	if f.hoverRes != nil {
		cp := *f.hoverRes
		return &cp, nil
	}
	return &engine.HoverResult{Success: true}, nil
}

func (f *fakeBackend) Symbols(_ context.Context, req engine.SymbolsRequest) (*engine.SymbolsResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.symReq = req
	if f.symErr != nil {
		return nil, f.symErr
	}
	if f.symRes != nil {
		cp := *f.symRes
		return &cp, nil
	}
	return &engine.SymbolsResult{Success: true, Symbols: []engine.SymbolHit{}}, nil
}

func (f *fakeBackend) WorkspaceStatus(_ context.Context, req engine.StatusRequest) (*engine.StatusResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.statusReq = req
	if f.statusErr != nil {
		return nil, f.statusErr
	}
	if f.statusRes != nil {
		cp := *f.statusRes
		return &cp, nil
	}
	return &engine.StatusResult{
		Success:            true,
		Workspace:          req.Workspace,
		Servers:            []engine.ServerInfo{},
		AvailableLanguages: []string{},
	}, nil
}

func (f *fakeBackend) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	return nil
}

// isolatePaths redirects user-scoped release-check and trust paths into t.TempDir() so tests never
// read or write real user home/config/cache directories.
func isolatePaths(t *testing.T) (configDir, cacheDir string) {
	t.Helper()
	base := t.TempDir()
	configDir = filepath.Join(base, "config")
	cacheDir = filepath.Join(base, "cache")

	origPaths := releaseCheckPaths
	origTrust := defaultTrustFilePath
	releaseCheckPaths = func() (selfupdate.UpdateCheckPaths, error) {
		return selfupdate.UpdateCheckPaths{
			Setting: selfupdate.SettingPathIn(configDir),
			Cache:   selfupdate.CachePathIn(cacheDir),
		}, nil
	}
	defaultTrustFilePath = func() (string, error) {
		return filepath.Join(configDir, "trust.json"), nil
	}
	t.Cleanup(func() {
		releaseCheckPaths = origPaths
		defaultTrustFilePath = origTrust
	})
	return configDir, cacheDir
}

func withFakeBackend(t *testing.T, fb *fakeBackend) {
	t.Helper()
	isolatePaths(t)
	origLocal := newLocalBackend
	newLocalBackend = func(_ config.Config, _ *slog.Logger, _ bool) (engine.Backend, func() error, error) {
		return fb, fb.Close, nil
	}
	t.Cleanup(func() {
		newLocalBackend = origLocal
	})
}

var testSocketDirFiles = []string{"d.sock", "daemon.lock", "daemon.log"}

// shortSocketDir returns a 0700 directory keeping Unix socket paths well below the 104-byte
// sockaddr_un sun_path limit without touching /tmp.
func shortSocketDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if len(dir)+len("/d.sock")+24 < 100 {
		if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // G302: owner-only mode for socket dir.
			t.Fatalf("Chmod(%s): %v", dir, err)
		}
		return dir
	}
	root := os.Getenv("GOTMPDIR")
	if root == "" {
		root = os.TempDir()
	}
	//nolint:usetesting // shortSocketDir avoids the 104-byte Unix sun_path limit exceeded by long t.TempDir() paths.
	short, err := os.MkdirTemp(root, "fc")
	if err != nil {
		t.Fatalf("MkdirTemp(%q): %v", root, err)
	}
	if err := os.Chmod(short, 0o700); err != nil { //nolint:gosec // G302: owner-only mode for socket dir.
		t.Fatalf("Chmod(%s): %v", short, err)
	}
	t.Cleanup(func() {
		for _, name := range testSocketDirFiles {
			p := filepath.Join(short, name)
			if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) { //nolint:gosec // G703: exact test socket cleanup.
				t.Errorf("remove %s: %v", p, err)
			}
		}
		if err := os.Remove(short); err != nil && !errors.Is(err, fs.ErrNotExist) { //nolint:gosec // G703: exact test dir cleanup.
			t.Errorf("remove %s: %v", short, err)
		}
	})
	return short
}
