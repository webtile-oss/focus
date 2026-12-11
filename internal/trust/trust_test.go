package trust

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
)

func TestStoreTrustRevokeList(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	ws := filepath.Join(dir, "repo")
	if err := os.MkdirAll(ws, 0o750); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	trustPath := filepath.Join(dir, "cfg", "trust.json")
	store := NewStore(trustPath)

	trusted, err := store.IsTrusted(ws)
	if err != nil || trusted {
		t.Fatalf("initial IsTrusted = (%v, %v), want (false, nil)", trusted, err)
	}
	list, err := store.List()
	if err != nil || list == nil || len(list) != 0 {
		t.Fatalf("initial List() = (%#v, %v), want empty non-nil slice", list, err)
	}
	if err := store.Trust(ws); err != nil {
		t.Fatalf("Trust() error = %v", err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(trustPath)
		if err != nil {
			t.Fatalf("Stat(trust.json) error = %v", err)
		}
		if got := info.Mode().Perm(); got != 0o600 {
			t.Fatalf("trust.json perm = %04o, want 0600", got)
		}
	}
	trusted, err = store.IsTrusted(ws)
	if err != nil || !trusted {
		t.Fatalf("after Trust IsTrusted = (%v, %v), want (true, nil)", trusted, err)
	}
	list, err = store.List()
	if err != nil || len(list) != 1 {
		t.Fatalf("List() = (%v, %v), want 1 item", list, err)
	}
	if err := store.Revoke(ws); err != nil {
		t.Fatalf("Revoke() error = %v", err)
	}
	trusted, err = store.IsTrusted(ws)
	if err != nil || trusted {
		t.Fatalf("after Revoke IsTrusted = (%v, %v), want (false, nil)", trusted, err)
	}
}

func TestCanonicalPathAndSymlink(t *testing.T) {
	t.Parallel()

	if _, err := CanonicalPath(""); err == nil {
		t.Fatal("expected error for empty workspace")
	}

	dir := t.TempDir()
	realWS := filepath.Join(dir, "real-repo")
	if err := os.MkdirAll(realWS, 0o750); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	linkWS := filepath.Join(dir, "link-repo")
	if err := os.Symlink(realWS, linkWS); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	store := NewStore(filepath.Join(dir, "cfg", "trust.json"))
	if err := store.Trust(realWS); err != nil {
		t.Fatalf("Trust(realWS) error = %v", err)
	}
	trusted, err := store.IsTrusted(linkWS)
	if err != nil || !trusted {
		t.Fatalf("IsTrusted(linkWS) = (%v, %v), want (true, nil)", trusted, err)
	}
}

func TestNilAndEmptyStore(t *testing.T) {
	t.Parallel()

	for _, s := range []*Store{nil, NewStore("")} {
		trusted, err := s.IsTrusted("/some/repo")
		if err != nil || trusted {
			t.Fatalf("IsTrusted() = (%v, %v), want (false, nil)", trusted, err)
		}
		list, err := s.List()
		if err != nil || list == nil || len(list) != 0 {
			t.Fatalf("List() = (%#v, %v), want empty non-nil slice", list, err)
		}
		if err := s.Trust("/some/repo"); err == nil {
			t.Fatal("Trust() on unconfigured store should fail")
		}
		if err := s.Revoke("/some/repo"); err == nil {
			t.Fatal("Revoke() on unconfigured store should fail")
		}
	}
}

func TestStoreCorruptAndEmptyFile(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	emptyPath := filepath.Join(dir, "empty.json")
	if err := os.WriteFile(emptyPath, nil, 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	emptyStore := NewStore(emptyPath)
	if trusted, err := emptyStore.IsTrusted(dir); err != nil || trusted {
		t.Fatalf("empty file IsTrusted = (%v, %v), want (false, nil)", trusted, err)
	}

	corruptPath := filepath.Join(dir, "corrupt.json")
	if err := os.WriteFile(corruptPath, []byte("{not-json"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	corruptStore := NewStore(corruptPath)
	if _, err := corruptStore.IsTrusted(dir); err == nil {
		t.Fatal("expected error for corrupt trust.json")
	}
}

func TestStoreSecurityChecks(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	target := filepath.Join(dir, "real.json")
	if err := os.WriteFile(target, []byte(`{"version":1,"entries":{}}`), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	linkPath := filepath.Join(dir, "link.json")
	if err := os.Symlink(target, linkPath); err == nil {
		s := NewStore(linkPath)
		if _, err := s.IsTrusted(dir); err == nil {
			t.Fatal("expected symlink trust.json to be rejected")
		}
		if err := s.Trust(dir); err == nil {
			t.Fatal("expected Trust on symlink trust.json to be rejected")
		}
	}

	if runtime.GOOS != "windows" {
		loosePath := filepath.Join(dir, "loose.json")
		if err := os.WriteFile(loosePath, []byte(`{"version":1,"entries":{}}`), 0o600); err != nil {
			t.Fatalf("WriteFile() error = %v", err)
		}
		//nolint:gosec // G302: intentionally setting loose perms to verify rejection.
		if err := os.Chmod(loosePath, 0o644); err != nil {
			t.Fatalf("Chmod() error = %v", err)
		}
		s := NewStore(loosePath)
		if _, err := s.IsTrusted(dir); err == nil {
			t.Fatal("expected group/world-readable 0644 trust.json to be rejected on unix")
		}

		badDir := filepath.Join(dir, "worldwrite")
		if err := os.MkdirAll(badDir, 0o750); err != nil {
			t.Fatalf("MkdirAll() error = %v", err)
		}
		//nolint:gosec // G302: intentionally setting world-writable perms to verify rejection.
		if err := os.Chmod(badDir, 0o777); err != nil {
			t.Fatalf("Chmod() error = %v", err)
		}
		s2 := NewStore(filepath.Join(badDir, "trust.json"))
		if err := s2.Trust(dir); err == nil {
			t.Fatal("expected world-writable parent dir to be rejected on unix")
		}
	}
}

func TestStoreConcurrentAccess(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	store := NewStore(filepath.Join(dir, "cfg", "trust.json"))
	var wg sync.WaitGroup
	for i := range 8 {
		ws := filepath.Join(dir, fmt.Sprintf("repo-%d", i))
		wg.Go(func() {
			if err := store.Trust(ws); err != nil {
				t.Errorf("Trust(%s) error = %v", ws, err)
			}
			if _, err := store.IsTrusted(ws); err != nil {
				t.Errorf("IsTrusted(%s) error = %v", ws, err)
			}
			if _, err := store.List(); err != nil {
				t.Errorf("List() error = %v", err)
			}
		})
	}
	wg.Wait()
	list, err := store.List()
	if err != nil {
		t.Fatalf("final List() error = %v", err)
	}
	if len(list) != 8 {
		t.Fatalf("len(List()) = %d, want 8", len(list))
	}
}
