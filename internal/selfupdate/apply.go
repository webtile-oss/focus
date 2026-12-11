package selfupdate

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/webtile-oss/focus/internal/brand"
)

const (
	checksumsName = "checksums.txt"
	// tempPattern names the scratch files beside the executable. Only files this package created
	// with this pattern are removed on failure.
	tempPattern = "." + brand.BinaryName + "-update-*"
	// maxChecksumsBytes caps checksums.txt.
	maxChecksumsBytes = 1 << 20
	// maxArchiveBytes caps the release archive.
	maxArchiveBytes = 200 << 20
	// maxBinaryBytes caps the extracted executable.
	maxBinaryBytes = 200 << 20
	// binaryMode is the permission of the installed executable.
	binaryMode = 0o755
)

// sizeLimits bounds each download and the extracted executable. Apply uses the package defaults.
type sizeLimits struct {
	checksums int64
	archive   int64
	binary    int64
}

// Apply downloads the archive of rel for the client's platform, verifies its SHA-256 against the
// checksums.txt line for that archive, and atomically replaces the executable with the binary
// inside it. Unless c.Force is true, Apply refuses to overwrite executables owned by a package
// manager and returns an error wrapping ErrManagedInstall. On any failure the executable is left
// unchanged.
func (c *Client) Apply(ctx context.Context, rel *Release) error {
	ctx, cancel := context.WithTimeout(ctx, orDefault(c.downloadTimeout, defaultDownloadTimeout))
	defer cancel()
	return c.apply(ctx, rel, sizeLimits{
		checksums: maxChecksumsBytes,
		archive:   maxArchiveBytes,
		binary:    maxBinaryBytes,
	})
}

// apply implements Apply with explicit size limits so tests can exceed them cheaply.
func (c *Client) apply(ctx context.Context, rel *Release, limits sizeLimits) error {
	if rel == nil {
		return errors.New("nil release")
	}
	goos := c.goos()
	exe, err := c.exePath()
	if err != nil {
		return err
	}
	if !c.Force {
		if manager, hint := Managed(exe, goos); manager != "" {
			return fmt.Errorf("%w: %s was installed by %s; run: %s", ErrManagedInstall, brand.BinaryName, manager, hint)
		}
	}
	archive, err := archiveName(rel.Tag, goos, c.goarch())
	if err != nil {
		return err
	}
	hc := c.httpClient()
	defer hc.CloseIdleConnections()

	var sums bytes.Buffer
	if err := c.fetch(ctx, hc, rel.ChecksumsURL, &sums, limits.checksums); err != nil {
		return err
	}
	want, err := checksumFor(sums.Bytes(), archive)
	if err != nil {
		return err
	}

	dir := filepath.Dir(exe)
	archivePath, err := downloadArchive(ctx, c, hc, dir, rel.ArchiveURL, want, limits.archive)
	if err != nil {
		return err
	}
	defer removeTemp(archivePath)

	binPath, err := stageBinary(dir, archivePath, goos, limits.binary)
	if err != nil {
		return err
	}
	if err := replaceExecutable(goos, binPath, exe); err != nil {
		removeTemp(binPath)
		return err
	}
	return nil
}

// downloadArchive streams the archive at rawURL into a new temp file in dir and returns its path.
// It fails when the SHA-256 of the archive differs from want. On error it removes the temp file.
func downloadArchive(ctx context.Context, c *Client, hc *http.Client, dir, rawURL string, want []byte, limit int64) (string, error) {
	f, err := os.CreateTemp(dir, tempPattern)
	if err != nil {
		return "", fmt.Errorf("create archive temp file in %s: %w", dir, err)
	}
	hasher := sha256.New()
	err = c.fetch(ctx, hc, rawURL, io.MultiWriter(f, hasher), limit)
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}
	if err == nil && !bytes.Equal(hasher.Sum(nil), want) {
		err = fmt.Errorf("checksum mismatch for %s: downloaded archive does not match checksums.txt", rawURL)
	}
	if err != nil {
		removeTemp(f.Name())
		return "", err
	}
	return f.Name(), nil
}

// stageBinary extracts the executable from the archive at archivePath into a new temp file in dir,
// makes it executable, and returns its path. On error it removes the temp file.
func stageBinary(dir, archivePath, goos string, limit int64) (path string, err error) {
	archive, err := os.Open(archivePath) //nolint:gosec // G304: archivePath is a temp file this package created.
	if err != nil {
		return "", fmt.Errorf("open archive: %w", err)
	}
	defer func() { _ = archive.Close() }()

	out, err := os.CreateTemp(dir, tempPattern)
	if err != nil {
		return "", fmt.Errorf("create binary temp file in %s: %w", dir, err)
	}
	defer func() {
		if err != nil {
			_ = out.Close()
			removeTemp(out.Name())
		}
	}()

	if err = extractBinary(archive, goos, limit, out); err != nil {
		return "", err
	}
	if err = out.Chmod(binaryMode); err != nil {
		return "", fmt.Errorf("chmod new executable: %w", err)
	}
	if err = out.Close(); err != nil {
		return "", fmt.Errorf("close new executable: %w", err)
	}
	return out.Name(), nil
}

// replaceExecutable moves the staged binary at newPath over exePath. On Windows a running
// executable cannot be overwritten, so it is renamed to exePath+".old" first and that file is
// removed on a best-effort basis. If the new file cannot be moved in, the original is restored.
func replaceExecutable(goos, newPath, exePath string) error {
	if goos != "windows" {
		if err := os.Rename(newPath, exePath); err != nil {
			return fmt.Errorf("replace executable %s: %w", exePath, err)
		}
		return nil
	}
	old := exePath + ".old"
	_ = os.Remove(old)
	if err := os.Rename(exePath, old); err != nil {
		return fmt.Errorf("move running executable aside: %w", err)
	}
	if err := os.Rename(newPath, exePath); err != nil {
		if restoreErr := os.Rename(old, exePath); restoreErr != nil {
			return fmt.Errorf("replace executable %s: %w; restoring the original also failed: %w", exePath, err, restoreErr)
		}
		return fmt.Errorf("replace executable %s: %w", exePath, err)
	}
	_ = os.Remove(old)
	return nil
}

// fetch streams the body of rawURL into dst and fails when it is longer than limit bytes.
func (c *Client) fetch(ctx context.Context, hc *http.Client, rawURL string, dst io.Writer, limit int64) error {
	resp, err := c.get(ctx, hc, rawURL)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	n, err := io.Copy(dst, io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return fmt.Errorf("download %s: %w", rawURL, err)
	}
	if n > limit {
		return fmt.Errorf("download %s exceeds %d bytes", rawURL, limit)
	}
	return nil
}

// checksumFor returns the SHA-256 digest that the checksums.txt content lists for asset name. Lines
// have the form "<sha256 hex>  <asset name>". Exactly one line must name the asset.
func checksumFor(sums []byte, name string) ([]byte, error) {
	var digest []byte
	for line := range strings.SplitSeq(string(sums), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 || strings.TrimPrefix(fields[1], "*") != name {
			continue
		}
		if digest != nil {
			return nil, fmt.Errorf("%s lists %s more than once", checksumsName, name)
		}
		decoded, err := hex.DecodeString(fields[0])
		if err != nil || len(decoded) != sha256.Size {
			return nil, fmt.Errorf("%s has an invalid SHA-256 for %s", checksumsName, name)
		}
		digest = decoded
	}
	if digest == nil {
		return nil, fmt.Errorf("%s has no line for %s", checksumsName, name)
	}
	return digest, nil
}

// removeTemp deletes a scratch file that this package created, by its exact path.
func removeTemp(path string) {
	_ = os.Remove(path)
}
