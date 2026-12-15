// Package trust manages explicit per-workspace trust decisions for project-local language server binaries
// (such as node_modules/.bin/tsc or .venv/bin/pyright), which must never be executed automatically from
// untrusted repositories because agent hooks run outside the model sandbox.
package trust

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/webtile-oss/focus/internal/diskpath"
)

const maxTrustFileBytes int64 = 1 << 20 // 1 MiB

type storeFile struct {
	Version int               `json:"version"`
	Entries map[string]string `json:"entries"` // canonical workspace path -> RFC3339 timestamp
}

// Store persists trusted workspace roots in a private 0600 JSON file.
type Store struct {
	path string
	mu   sync.RWMutex
	now  func() time.Time
}

// NewStore opens or creates a Store backed by path.
func NewStore(path string) *Store {
	return &Store{
		path: path,
		now:  time.Now,
	}
}

// CanonicalPath resolves symlinks and cleans path so equivalent workspace spellings match reliably. On a
// case-insensitive macOS volume it also returns the casing stored on disk, so myRepo and MYREPO are one workspace.
func CanonicalPath(workspace string) (string, error) {
	if workspace == "" {
		return "", errors.New("workspace path is empty")
	}
	abs, err := filepath.Abs(workspace)
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return diskpath.TrueCase(filepath.Clean(resolved)), nil
	}
	return diskpath.TrueCase(filepath.Clean(abs)), nil
}

// IsTrusted reports whether workspace has been explicitly trusted.
func (s *Store) IsTrusted(workspace string) (bool, error) {
	if s == nil || s.path == "" {
		return false, nil
	}
	canon, err := CanonicalPath(workspace)
	if err != nil {
		return false, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	sf, err := s.readLocked()
	if err != nil {
		return false, err
	}
	_, ok := sf.Entries[canon]
	return ok, nil
}

// Trust records workspace as explicitly trusted for running project-local server binaries.
func (s *Store) Trust(workspace string) error {
	if s == nil || s.path == "" {
		return errors.New("trust store path is not configured")
	}
	canon, err := CanonicalPath(workspace)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sf, err := s.readLocked()
	if err != nil {
		return err
	}
	sf.Entries[canon] = s.now().UTC().Format(time.RFC3339)
	return s.writeLocked(sf)
}

// Revoke removes workspace from the trusted list.
func (s *Store) Revoke(workspace string) error {
	if s == nil || s.path == "" {
		return errors.New("trust store path is not configured")
	}
	canon, err := CanonicalPath(workspace)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sf, err := s.readLocked()
	if err != nil {
		return err
	}
	delete(sf.Entries, canon)
	return s.writeLocked(sf)
}

// List returns all trusted canonical workspace paths in sorted order.
func (s *Store) List() ([]string, error) {
	if s == nil || s.path == "" {
		return []string{}, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	sf, err := s.readLocked()
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(sf.Entries))
	for k := range sf.Entries {
		out = append(out, k)
	}
	slices.Sort(out)
	return out, nil
}

func (s *Store) readLocked() (storeFile, error) {
	sf := storeFile{Version: 1, Entries: make(map[string]string)}

	linfo, err := os.Lstat(s.path)
	if errors.Is(err, fs.ErrNotExist) {
		return sf, nil
	}
	if err != nil {
		return sf, fmt.Errorf("stat trust file: %w", err)
	}
	if linfo.Mode()&os.ModeSymlink != 0 {
		return sf, fmt.Errorf("trust file %q must not be a symlink", s.path)
	}
	if err := checkPrivateFile(s.path, linfo); err != nil {
		return sf, err
	}
	if linfo.Size() > maxTrustFileBytes {
		return sf, fmt.Errorf("trust file %q exceeds %d bytes", s.path, maxTrustFileBytes)
	}

	dir := filepath.Dir(s.path)
	dirInfo, err := os.Lstat(dir)
	if err != nil {
		return sf, fmt.Errorf("stat trust dir: %w", err)
	}
	if dirInfo.Mode()&os.ModeSymlink != 0 {
		return sf, fmt.Errorf("trust directory %q must not be a symlink", dir)
	}
	if err := checkPrivateDir(dir, dirInfo); err != nil {
		return sf, err
	}

	f, err := os.Open(s.path)
	if errors.Is(err, fs.ErrNotExist) {
		return sf, nil
	}
	if err != nil {
		return sf, fmt.Errorf("read trust file: %w", err)
	}
	defer func() {
		_ = f.Close()
	}()

	finfo, err := f.Stat()
	if err != nil {
		return sf, fmt.Errorf("stat open trust file: %w", err)
	}
	if err := checkPrivateFile(s.path, finfo); err != nil {
		return sf, err
	}

	data, err := io.ReadAll(io.LimitReader(f, maxTrustFileBytes+1))
	if err != nil {
		return sf, fmt.Errorf("read trust file: %w", err)
	}
	if int64(len(data)) > maxTrustFileBytes {
		return sf, fmt.Errorf("trust file %q exceeds %d bytes", s.path, maxTrustFileBytes)
	}
	if len(data) == 0 {
		return sf, nil
	}
	if err := json.Unmarshal(data, &sf); err != nil {
		return sf, fmt.Errorf("parse trust file: %w", err)
	}
	if sf.Entries == nil {
		sf.Entries = make(map[string]string)
	}
	return sf, nil
}

func (s *Store) writeLocked(sf storeFile) error {
	dir := filepath.Dir(s.path)
	created := false
	if _, err := os.Lstat(dir); errors.Is(err, fs.ErrNotExist) {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create trust dir: %w", err)
		}
		created = true
	} else if err != nil {
		return fmt.Errorf("stat trust dir: %w", err)
	}

	dirInfo, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("stat trust dir: %w", err)
	}
	if dirInfo.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("trust directory %q must not be a symlink", dir)
	}
	if err := checkPrivateDir(dir, dirInfo); err != nil {
		return err
	}
	if created && dirInfo.Mode().Perm()&0o077 != 0 {
		//nolint:gosec // G302: dir is a private directory requiring owner rwx (0700).
		if err := os.Chmod(dir, 0o700); err != nil {
			return fmt.Errorf("chmod trust dir: %w", err)
		}
	}

	if existing, err := os.Lstat(s.path); err == nil {
		if existing.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("trust file %q must not be a symlink", s.path)
		}
		if err := checkPrivateFile(s.path, existing); err != nil {
			return err
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("stat trust file: %w", err)
	}

	sf.Version = 1
	data, err := json.MarshalIndent(sf, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp, err := os.CreateTemp(dir, ".trust-*.json")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Chmod(0o600)
	}
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmpName, s.path)
	}
	if err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}
