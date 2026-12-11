package selfupdate

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/webtile-oss/focus/internal/brand"
)

// releaseURLPathPrefix is the GitHub path prefix of a webtile-focus release page.
var releaseURLPathPrefix = brand.ReleaseTagPathPrefix()

// Cache stores the result of the last release check that reached GitHub. It is written atomically
// so concurrent sessions never leave a partial file.
type Cache struct {
	// CheckedAt is when the check ran, in UTC.
	CheckedAt time.Time `json:"checked_at"`
	// Latest is the tag of the latest stable release, for example v1.0.1.
	Latest string `json:"latest"`
	// URL is the release page of Latest.
	URL string `json:"url"`
}

// ReadCache returns the cache at path. found is false when there is no file or path is empty.
// Unknown fields, trailing data, missing required fields, non-release versions, and unsafe URLs
// return an error with found false so callers ignore and heal corrupt caches.
func ReadCache(path string) (cache Cache, found bool, err error) {
	if path == "" {
		return Cache{}, false, nil
	}
	data, err := os.ReadFile(path) //nolint:gosec // G304: path is the user cache file or a caller-chosen test path.
	if errors.Is(err, fs.ErrNotExist) {
		return Cache{}, false, nil
	}
	if err != nil {
		return Cache{}, false, fmt.Errorf("read release check cache: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cache); err != nil {
		return Cache{}, false, fmt.Errorf("read release check cache %s: %w", path, err)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return Cache{}, false, fmt.Errorf("read release check cache %s: unexpected trailing data", path)
	}
	if err := validateCache(cache); err != nil {
		return Cache{}, false, fmt.Errorf("read release check cache %s: %w", path, err)
	}
	return cache, true, nil
}

// WriteCache replaces the cache at path with c. Parent directories are created when missing.
func WriteCache(path string, c Cache) error {
	if path == "" {
		return errors.New("write release check cache: empty path")
	}
	if err := validateCache(c); err != nil {
		return fmt.Errorf("write release check cache %s: %w", path, err)
	}
	data, err := json.Marshal(c)
	if err != nil {
		return fmt.Errorf("encode release check cache: %w", err)
	}
	if err := writeFileAtomic(path, append(data, '\n'), settingMode); err != nil {
		return fmt.Errorf("write release check cache %s: %w", path, err)
	}
	return nil
}

// Record stores rel as the result of a check at now.
func Record(path string, rel *Release, now time.Time) error {
	if rel == nil {
		return fmt.Errorf("write release check cache %s: nil release", path)
	}
	return WriteCache(path, Cache{CheckedAt: now.UTC(), Latest: rel.Tag, URL: rel.PageURL})
}

// validateCache reports why c is not a complete, safe release check cache.
func validateCache(c Cache) error {
	if c.CheckedAt.IsZero() {
		return errors.New("missing checked_at field")
	}
	if !IsReleaseVersion(c.Latest) {
		return fmt.Errorf("invalid latest release %q", c.Latest)
	}
	if !validReleaseURL(c.URL) {
		return fmt.Errorf("invalid release url %q", c.URL)
	}
	return nil
}

// validReleaseURL reports whether raw is a plain https GitHub release page URL for webtile-focus,
// with no control characters, whitespace, credentials, query, fragment, percent-escapes, or extra
// path segments.
func validReleaseURL(raw string) bool {
	if raw == "" {
		return false
	}
	for _, r := range raw {
		if r <= 0x20 || r >= 0x7f {
			return false
		}
	}
	if strings.ContainsAny(raw, "?#%") {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	if u.Scheme != "https" || u.Opaque != "" || u.User != nil || !strings.EqualFold(u.Host, "github.com") {
		return false
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return false
	}
	tag, ok := strings.CutPrefix(u.Path, releaseURLPathPrefix)
	return ok && IsReleaseVersion(tag)
}
