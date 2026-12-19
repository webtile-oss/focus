package selfupdate

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/webtile-oss/focus/internal/brand"
)

func TestCompareVersionsAndIsReleaseVersion(t *testing.T) {
	if EnvVar != brand.EnvVar("UPDATE_CHECK") {
		t.Fatalf("EnvVar = %q, want %q", EnvVar, brand.EnvVar("UPDATE_CHECK"))
	}

	tests := []struct {
		cur, cand string
		wantCmp   int
		wantOK    bool
	}{
		{"v1.0.0", "v1.0.0", 0, true},
		{"1.0.0", "v1.0.0", 0, true},
		{"v1.0.0", "v1.0.1", -1, true},
		{"v1.2.9", "v1.10.0", -1, true},
		{"v2.0.0", "v1.9.9", 1, true},
		{"dev", "v1.0.0", 0, false},
		{"v1.0.0", "v1.0.0-rc.1", 0, false},
		{"v1.0.0+meta", "v1.0.0", 0, false},
		{"v1.0", "v1.0.0", 0, false},
		{"", "v1.0.0", 0, false},
		{"v1.-1.0", "v1.0.0", 0, false},
	}
	for _, tt := range tests {
		cmp, ok := CompareVersions(tt.cur, tt.cand)
		if cmp != tt.wantCmp || ok != tt.wantOK {
			t.Errorf("CompareVersions(%q, %q) = (%d, %t), want (%d, %t)", tt.cur, tt.cand, cmp, ok, tt.wantCmp, tt.wantOK)
		}
	}

	if !IsReleaseVersion("v0.1.0") || !IsReleaseVersion("1.2.3") {
		t.Fatal("expected release versions to be recognized")
	}
	for _, nonRel := range []string{"dev", "unknown", "v1.0.0-alpha.1", "abc1234", ""} {
		if IsReleaseVersion(nonRel) {
			t.Errorf("IsReleaseVersion(%q) = true, want false", nonRel)
		}
	}
}

func TestManagedPaths(t *testing.T) {
	tests := []struct {
		path    string
		wantMgr string
	}{
		{"/opt/homebrew/Cellar/webtile-focus/0.1.0/bin/webtile-focus", "homebrew"},
		{"/usr/local/Caskroom/webtile-focus/0.1.0/webtile-focus", "homebrew"},
		{"/opt/homebrew/bin/webtile-focus", "homebrew"},
		{"/home/linuxbrew/.linuxbrew/bin/webtile-focus", "homebrew"},
		{`C:\Users\dev\scoop\apps\webtile-focus\current\webtile-focus.exe`, "scoop"},
		{"/scoop/shims/webtile-focus", "scoop"},
		{"/usr/bin/webtile-focus", "system package manager"},
		{"/bin/webtile-focus", "system package manager"},
		{"/usr/sbin/webtile-focus", "system package manager"},
		{"/usr/lib/webtile-focus/webtile-focus", "system package manager"},
		{"/nix/store/abc123-webtile-focus-0.1.0/bin/webtile-focus", "nix"},
		{"/snap/webtile-focus/1/bin/webtile-focus", "snap"},
		{"/home/dev/go/bin/webtile-focus", "go install"},
		{`C:\Users\dev\go\bin\webtile-focus.exe`, "go install"},
		{"/usr/local/bin/webtile-focus", ""},
		{"/home/dev/.local/bin/webtile-focus", ""},
	}
	for _, tt := range tests {
		mgr, hint := Managed(tt.path, "linux")
		if mgr != tt.wantMgr {
			t.Errorf("Managed(%q) manager = %q, want %q", tt.path, mgr, tt.wantMgr)
		}
		if mgr != "" && hint == "" {
			t.Errorf("Managed(%q) returned empty hint for manager %q", tt.path, mgr)
		}
		if mgr == "" && hint != "" {
			t.Errorf("Managed(%q) returned non-empty hint %q for standalone install", tt.path, hint)
		}
	}
}

func buildTarGz(t *testing.T, entries []tarTestEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		hdr := &tar.Header{
			Name:     e.name,
			Typeflag: e.typeflag,
			Mode:     0o755,
			Size:     int64(len(e.data)),
			Linkname: e.linkname,
		}
		if hdr.Typeflag == 0 {
			hdr.Typeflag = tar.TypeReg
		}
		if hdr.Typeflag == tar.TypeSymlink || hdr.Typeflag == tar.TypeLink {
			hdr.Size = 0
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("tar WriteHeader(%s): %v", e.name, err)
		}
		if len(e.data) > 0 && hdr.Typeflag == tar.TypeReg {
			if _, err := tw.Write(e.data); err != nil {
				t.Fatalf("tar Write(%s): %v", e.name, err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tar Close: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("gzip Close: %v", err)
	}
	return buf.Bytes()
}

type tarTestEntry struct {
	name     string
	data     []byte
	typeflag byte
	linkname string
}

func buildZip(t *testing.T, entries []zipTestEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		hdr := &zip.FileHeader{Name: e.name, Method: zip.Deflate}
		mode := e.mode
		if mode == 0 {
			mode = 0o755
		}
		hdr.SetMode(mode)
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatalf("zip CreateHeader(%s): %v", e.name, err)
		}
		if _, err := w.Write(e.data); err != nil {
			t.Fatalf("zip Write(%s): %v", e.name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip Close: %v", err)
	}
	return buf.Bytes()
}

type zipTestEntry struct {
	name string
	data []byte
	mode os.FileMode
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func writeReleaseJSON(w http.ResponseWriter, rel apiRelease) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(rel)
}

func TestClientLatestAndByTag(t *testing.T) {
	const tag = "v1.2.3"
	archive := "webtile-focus_1.2.3_linux_amd64.tar.gz"

	var apiSrv *httptest.Server
	apiSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") != UserAgent {
			http.Error(w, "bad user-agent", http.StatusBadRequest)
			return
		}
		switch r.URL.Path {
		case "/repos/webtile-oss/focus/releases/latest":
			writeReleaseJSON(w, apiRelease{
				TagName: tag,
				Assets: []apiAsset{
					{Name: archive, URL: apiSrv.URL + "/dl/" + archive},
					{Name: checksumsName, URL: apiSrv.URL + "/dl/" + checksumsName},
				},
			})
		case "/repos/webtile-oss/focus/releases/tags/v1.3.0-rc.1":
			rcArchive := "webtile-focus_1.3.0-rc.1_linux_amd64.tar.gz"
			writeReleaseJSON(w, apiRelease{
				TagName:    "v1.3.0-rc.1",
				Prerelease: true,
				Assets: []apiAsset{
					{Name: rcArchive, URL: apiSrv.URL + "/dl/" + rcArchive},
					{Name: checksumsName, URL: apiSrv.URL + "/dl/" + checksumsName},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiSrv.Close()

	c := &Client{
		APIBaseURL: apiSrv.URL,
		GOOS:       "linux",
		GOARCH:     "amd64",
	}
	rel, err := c.Latest(t.Context())
	if err != nil {
		t.Fatalf("Latest: %v", err)
	}
	if rel.Tag != tag {
		t.Fatalf("Tag = %q, want %q", rel.Tag, tag)
	}
	wantPage := "https://github.com/webtile-oss/focus/releases/tag/" + tag
	if rel.PageURL != wantPage {
		t.Fatalf("PageURL = %q, want %q", rel.PageURL, wantPage)
	}
	if rel.ArchiveURL != apiSrv.URL+"/dl/"+archive {
		t.Fatalf("ArchiveURL = %q", rel.ArchiveURL)
	}

	// ByTag allows prereleases.
	rcRel, err := c.ByTag(t.Context(), "v1.3.0-rc.1")
	if err != nil {
		t.Fatalf("ByTag prerelease: %v", err)
	}
	if rcRel.Tag != "v1.3.0-rc.1" {
		t.Fatalf("rc Tag = %q", rcRel.Tag)
	}
}

func TestClientLatestRejectsDraftPrereleaseAndUntrustedHTTP(t *testing.T) {
	tests := []struct {
		name    string
		payload apiRelease
		wantErr string
	}{
		{
			name:    "draft rejected",
			payload: apiRelease{TagName: "v1.0.0", Draft: true},
			wantErr: "draft or prerelease",
		},
		{
			name:    "prerelease rejected",
			payload: apiRelease{TagName: "v1.0.0-rc.1", Prerelease: true},
			wantErr: "draft or prerelease",
		},
		{
			name:    "missing archive rejected",
			payload: apiRelease{TagName: "v1.0.0", Assets: []apiAsset{{Name: checksumsName, URL: "https://github.com/checksums.txt"}}},
			wantErr: "no asset webtile-focus_1.0.0_linux_amd64.tar.gz",
		},
		{
			name: "http url on untrusted host rejected",
			payload: apiRelease{
				TagName: "v1.0.0",
				Assets: []apiAsset{
					{Name: "webtile-focus_1.0.0_linux_amd64.tar.gz", URL: "http://evil.example/archive.tar.gz"},
					{Name: checksumsName, URL: "https://github.com/checksums.txt"},
				},
			},
			wantErr: "not https",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				writeReleaseJSON(w, tt.payload)
			}))
			defer srv.Close()
			c := &Client{APIBaseURL: srv.URL, GOOS: "linux", GOARCH: "amd64"}
			_, err := c.Latest(t.Context())
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Latest error = %v, want substring %q", err, tt.wantErr)
			}
		})
	}
}

func TestClientSplitDownloadBaseURLAndApplyTarGz(t *testing.T) {
	const tag = "v2.1.0"
	archiveName := "webtile-focus_2.1.0_linux_amd64.tar.gz"
	newBinary := []byte("#!/bin/sh\necho focus v2.1.0\n")
	archiveBytes := buildTarGz(t, []tarTestEntry{
		{name: "README.md", data: []byte("docs")},
		{name: "./webtile-focus", data: newBinary},
	})
	sums := fmt.Sprintf("%s  %s\n", sha256Hex(archiveBytes), archiveName)

	dlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/" + archiveName:
			_, _ = w.Write(archiveBytes)
		case "/" + checksumsName:
			_, _ = io.WriteString(w, sums)
		default:
			http.NotFound(w, r)
		}
	}))
	defer dlSrv.Close()

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// Return GitHub URLs to verify DownloadBaseURL rewrites them cleanly.
		writeReleaseJSON(w, apiRelease{
			TagName: tag,
			Assets: []apiAsset{
				{Name: archiveName, URL: "https://github.com/webtile-oss/focus/releases/download/" + tag + "/" + archiveName},
				{Name: checksumsName, URL: "https://github.com/webtile-oss/focus/releases/download/" + tag + "/" + checksumsName},
			},
		})
	}))
	defer apiSrv.Close()

	dir := t.TempDir()
	exe := filepath.Join(dir, "webtile-focus")
	if err := os.WriteFile(exe, []byte("old-binary"), 0o755); err != nil { //nolint:gosec // G306: test executable in t.TempDir.
		t.Fatal(err)
	}

	c := &Client{
		APIBaseURL:      apiSrv.URL,
		DownloadBaseURL: dlSrv.URL,
		GOOS:            "linux",
		GOARCH:          "amd64",
		ExePath:         exe,
	}
	rel, err := c.Latest(t.Context())
	if err != nil {
		t.Fatalf("Latest: %v", err)
	}
	if err := c.Apply(t.Context(), rel); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	got, err := os.ReadFile(exe) //nolint:gosec // G304: test path in t.TempDir.
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, newBinary) {
		t.Fatalf("replaced binary = %q, want %q", got, newBinary)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(exe)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o755 {
			t.Fatalf("mode = %o, want 0755", info.Mode().Perm())
		}
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "webtile-focus" {
		t.Fatalf("leftover files in %s: %v", dir, entries)
	}
}

func TestClientApplyWindowsZip(t *testing.T) {
	const tag = "v2.2.0"
	archiveName := "webtile-focus_2.2.0_windows_amd64.zip"
	newBinary := []byte("MZ-focus-v2.2.0")
	archiveBytes := buildZip(t, []zipTestEntry{
		{name: "LICENSE", data: []byte("Apache-2.0")},
		{name: "webtile-focus.exe", data: newBinary},
	})
	sums := fmt.Sprintf("%s  *%s\n", sha256Hex(archiveBytes), archiveName)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/" + archiveName:
			_, _ = w.Write(archiveBytes)
		case "/" + checksumsName:
			_, _ = io.WriteString(w, sums)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	exe := filepath.Join(dir, "webtile-focus.exe")
	if err := os.WriteFile(exe, []byte("old-win-binary"), 0o755); err != nil { //nolint:gosec // G306: test executable in t.TempDir.
		t.Fatal(err)
	}

	c := &Client{
		DownloadBaseURL: srv.URL,
		GOOS:            "windows",
		GOARCH:          "amd64",
		ExePath:         exe,
	}
	rel := &Release{
		Tag:          tag,
		ArchiveURL:   srv.URL + "/" + archiveName,
		ChecksumsURL: srv.URL + "/" + checksumsName,
	}
	if err := c.Apply(t.Context(), rel); err != nil {
		t.Fatalf("Apply zip: %v", err)
	}

	got, err := os.ReadFile(exe) //nolint:gosec // G304: test path in t.TempDir.
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, newBinary) {
		t.Fatalf("replaced binary = %q, want %q", got, newBinary)
	}
	if _, err := os.Stat(exe + ".old"); !os.IsNotExist(err) {
		t.Fatalf("expected .old backup to be removed, stat err = %v", err)
	}
}

func TestClientApplyChecksumMismatchAndArchiveSecurity(t *testing.T) {
	const tag = "v1.5.0"
	archiveName := "webtile-focus_1.5.0_linux_amd64.tar.gz"
	orig := []byte("original-binary")

	validArchive := buildTarGz(t, []tarTestEntry{{name: "webtile-focus", data: []byte("new-binary")}})

	tests := []struct {
		name         string
		archiveBytes []byte
		checksums    string
		wantErr      string
	}{
		{
			name:         "checksum mismatch",
			archiveBytes: validArchive,
			checksums:    strings.Repeat("a", 64) + "  " + archiveName + "\n",
			wantErr:      "checksum mismatch",
		},
		{
			name:         "missing checksum line",
			archiveBytes: validArchive,
			checksums:    sha256Hex(validArchive) + "  other.tar.gz\n",
			wantErr:      "has no line for",
		},
		{
			name:         "duplicate checksum line",
			archiveBytes: validArchive,
			checksums:    sha256Hex(validArchive) + "  " + archiveName + "\n" + sha256Hex(validArchive) + "  " + archiveName + "\n",
			wantErr:      "more than once",
		},
		{
			name: "path traversal entry rejected",
			archiveBytes: buildTarGz(t, []tarTestEntry{
				{name: "../escape", data: []byte("bad")},
				{name: "webtile-focus", data: []byte("ok")},
			}),
			wantErr: "escapes the archive root",
		},
		{
			name: "symlink entry rejected",
			archiveBytes: buildTarGz(t, []tarTestEntry{
				{name: "webtile-focus", typeflag: tar.TypeSymlink, linkname: "/etc/passwd"},
			}),
			wantErr: "is a link",
		},
		{
			name: "nested binary ignored as missing root binary",
			archiveBytes: buildTarGz(t, []tarTestEntry{
				{name: "subdir/webtile-focus", data: []byte("nested")},
			}),
			wantErr: "no webtile-focus entry at the archive root",
		},
		{
			name: "duplicate root binary rejected",
			archiveBytes: buildTarGz(t, []tarTestEntry{
				{name: "webtile-focus", data: []byte("one")},
				{name: "./webtile-focus", data: []byte("two")},
			}),
			wantErr: "more than once",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sums := tt.checksums
			if sums == "" {
				sums = fmt.Sprintf("%s  %s\n", sha256Hex(tt.archiveBytes), archiveName)
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/" + archiveName:
					_, _ = w.Write(tt.archiveBytes)
				case "/" + checksumsName:
					_, _ = io.WriteString(w, sums)
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			dir := t.TempDir()
			exe := filepath.Join(dir, "webtile-focus")
			if err := os.WriteFile(exe, orig, 0o755); err != nil { //nolint:gosec // G306: test binary in t.TempDir.
				t.Fatal(err)
			}
			c := &Client{DownloadBaseURL: srv.URL, GOOS: "linux", GOARCH: "amd64", ExePath: exe}
			rel := &Release{
				Tag:          tag,
				ArchiveURL:   srv.URL + "/" + archiveName,
				ChecksumsURL: srv.URL + "/" + checksumsName,
			}
			err := c.Apply(t.Context(), rel)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Apply error = %v, want substring %q", err, tt.wantErr)
			}
			got, readErr := os.ReadFile(exe) //nolint:gosec // G304: test path in t.TempDir.
			if readErr != nil {
				t.Fatal(readErr)
			}
			if !bytes.Equal(got, orig) {
				t.Fatalf("original binary modified on error: got %q, want %q", got, orig)
			}
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 1 {
				t.Fatalf("leftover temp files after failure: %v", entries)
			}
		})
	}
}

func TestClientApplyManagedRefusalAndForceOverride(t *testing.T) {
	const tag = "v2.0.0"
	archiveName := "webtile-focus_2.0.0_linux_amd64.tar.gz"
	newBin := []byte("forced-binary")
	archiveBytes := buildTarGz(t, []tarTestEntry{{name: "webtile-focus", data: newBin}})
	sums := fmt.Sprintf("%s  %s\n", sha256Hex(archiveBytes), archiveName)

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.URL.Path {
		case "/" + archiveName:
			_, _ = w.Write(archiveBytes)
		case "/" + checksumsName:
			_, _ = io.WriteString(w, sums)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	managedDir := filepath.Join(t.TempDir(), "Cellar", "webtile-focus", "1.0.0", "bin")
	if err := os.MkdirAll(managedDir, 0o755); err != nil { //nolint:gosec // G301: test dir in t.TempDir.
		t.Fatal(err)
	}
	exe := filepath.Join(managedDir, "webtile-focus")
	if err := os.WriteFile(exe, []byte("brew-binary"), 0o755); err != nil { //nolint:gosec // G306: test binary in t.TempDir.
		t.Fatal(err)
	}
	rel := &Release{
		Tag:          tag,
		ArchiveURL:   srv.URL + "/" + archiveName,
		ChecksumsURL: srv.URL + "/" + checksumsName,
	}

	c := &Client{DownloadBaseURL: srv.URL, GOOS: "linux", GOARCH: "amd64", ExePath: exe}
	err := c.Apply(t.Context(), rel)
	if !errors.Is(err, ErrManagedInstall) {
		t.Fatalf("Apply without Force error = %v, want ErrManagedInstall", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("expected zero HTTP requests when refusing managed path, got %d", hits.Load())
	}

	c.Force = true
	if err := c.Apply(t.Context(), rel); err != nil {
		t.Fatalf("Apply with Force=true: %v", err)
	}
	got, err := os.ReadFile(exe) //nolint:gosec // G304: test path in t.TempDir.
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, newBin) {
		t.Fatalf("binary after Force=true = %q, want %q", got, newBin)
	}
}

func TestClientRedirects(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/webtile-oss/focus/releases/latest":
			http.Redirect(w, r, "/loop", http.StatusFound)
		case "/loop":
			http.Redirect(w, r, "/loop", http.StatusFound)
		case "/repos/webtile-oss/focus/releases/tags/v1.0.0":
			http.Redirect(w, r, "http://evil.example/payload", http.StatusFound)
		}
	}))
	defer srv.Close()

	c := &Client{APIBaseURL: srv.URL, GOOS: "linux", GOARCH: "amd64"}
	if _, err := c.Latest(t.Context()); err == nil || !strings.Contains(err.Error(), "stopped after 5 redirects") {
		t.Fatalf("redirect loop err = %v, want stopped after 5 redirects", err)
	}
	if _, err := c.ByTag(t.Context(), "v1.0.0"); err == nil || !strings.Contains(err.Error(), "non-https") {
		t.Fatalf("non-https redirect err = %v, want non-https refusal", err)
	}
}

func TestClientApplySizeLimits(t *testing.T) {
	const tag = "v1.6.0"
	archiveName := "webtile-focus_1.6.0_linux_amd64.tar.gz"
	bigBin := bytes.Repeat([]byte("A"), 2048)
	archiveBytes := buildTarGz(t, []tarTestEntry{{name: "webtile-focus", data: bigBin}})
	sums := fmt.Sprintf("%s  %s\n", sha256Hex(archiveBytes), archiveName)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/" + archiveName:
			_, _ = w.Write(archiveBytes)
		case "/" + checksumsName:
			_, _ = io.WriteString(w, sums)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	exe := filepath.Join(t.TempDir(), "webtile-focus")
	if err := os.WriteFile(exe, []byte("orig"), 0o755); err != nil { //nolint:gosec // G306: test file.
		t.Fatal(err)
	}
	c := &Client{DownloadBaseURL: srv.URL, GOOS: "linux", GOARCH: "amd64", ExePath: exe}
	rel := &Release{
		Tag:          tag,
		ArchiveURL:   srv.URL + "/" + archiveName,
		ChecksumsURL: srv.URL + "/" + checksumsName,
	}

	if err := c.apply(t.Context(), rel, sizeLimits{checksums: 10, archive: 1 << 20, binary: 1 << 20}); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("checksum limit err = %v, want exceeds", err)
	}
	if err := c.apply(t.Context(), rel, sizeLimits{checksums: 1 << 20, archive: 10, binary: 1 << 20}); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("archive limit err = %v, want exceeds", err)
	}
	if err := c.apply(t.Context(), rel, sizeLimits{checksums: 1 << 20, archive: 1 << 20, binary: 100}); err == nil || !strings.Contains(err.Error(), "limit is 100") {
		t.Fatalf("binary limit err = %v, want limit is 100", err)
	}
}

func TestUpdateCheckSettingResolveWriteRemove(t *testing.T) {
	tmp := t.TempDir()
	path := SettingPathIn(tmp)
	wantSuffix := filepath.Join("webtile", "focus", "update-check.json")
	if !strings.HasSuffix(path, wantSuffix) {
		t.Fatalf("SettingPathIn = %q, want suffix %q", path, wantSuffix)
	}

	// Default when absent.
	st, err := Resolve("", path)
	if err != nil {
		t.Fatalf("Resolve default: %v", err)
	}
	if !st.On || st.Source != SourceDefault {
		t.Fatalf("default state = %+v, want {On:true Source:default}", st)
	}

	// Write true, verify file permissions & exact bytes.
	if err := Write(path, true); err != nil {
		t.Fatalf("Write(true): %v", err)
	}
	raw, err := os.ReadFile(path) //nolint:gosec // G304: test path in t.TempDir.
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != "{\"enabled\":true,\"version\":2}\n" {
		t.Fatalf("file content = %q", string(raw))
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("setting mode = %o, want 0600", info.Mode().Perm())
		}
	}

	st, err = Resolve("", path)
	if err != nil || !st.On || st.Source != SourceFile {
		t.Fatalf("Resolve file on = (%+v, %v)", st, err)
	}

	// Env var overrides file.
	st, err = Resolve("off", path)
	if err != nil || st.On || st.Source != EnvVar {
		t.Fatalf("Resolve env off = (%+v, %v)", st, err)
	}

	// Invalid env var errors with On=false.
	st, err = Resolve("yes", path)
	if err == nil || st.On {
		t.Fatalf("Resolve invalid env = (%+v, %v), want error", st, err)
	}

	// Corrupt setting files are rejected.
	for _, bad := range []string{`{}`, `{"enabled":null}`, `{"enabled":true,"extra":1}`, `{"enabled":true,"version":2}{}`, `not-json`} {
		if err := os.WriteFile(path, []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Resolve("", path); err == nil {
			t.Errorf("Resolve(%q) succeeded, want error", bad)
		}
	}

	// Remove deletes existing file and reports false when already absent.
	removed, err := Remove(path)
	if err != nil || !removed {
		t.Fatalf("Remove existing = (%t, %v), want (true, nil)", removed, err)
	}
	removed, err = Remove(path)
	if err != nil || removed {
		t.Fatalf("Remove missing = (%t, %v), want (false, nil)", removed, err)
	}
}

func TestDefaultPathsIsolated(t *testing.T) {
	if runtime.GOOS == "linux" {
		cfg := filepath.Join(t.TempDir(), "cfg")
		cache := filepath.Join(t.TempDir(), "cache")
		t.Setenv("XDG_CONFIG_HOME", cfg)
		t.Setenv("XDG_CACHE_HOME", cache)

		paths, err := DefaultPaths()
		if err != nil {
			t.Fatalf("DefaultPaths: %v", err)
		}
		if paths.Setting != filepath.Join(cfg, "webtile", "focus", "update-check.json") {
			t.Fatalf("Setting = %q", paths.Setting)
		}
		if paths.Cache != filepath.Join(cache, "webtile", "focus", "release-check.json") {
			t.Fatalf("Cache = %q", paths.Cache)
		}
	}
}

func TestCacheRecordAndValidation(t *testing.T) {
	path := CachePathIn(t.TempDir())
	now := time.Date(2026, 12, 10, 6, 0, 0, 0, time.UTC)

	if _, found, err := ReadCache(path); err != nil || found {
		t.Fatalf("ReadCache missing = (found %t, err %v)", found, err)
	}

	rel := &Release{
		Tag:     "v1.2.0",
		PageURL: "https://github.com/webtile-oss/focus/releases/tag/v1.2.0",
	}
	if err := Record(path, rel, now); err != nil {
		t.Fatalf("Record: %v", err)
	}
	got, found, err := ReadCache(path)
	if err != nil || !found {
		t.Fatalf("ReadCache recorded = (found %t, err %v)", found, err)
	}
	if !got.CheckedAt.Equal(now) || got.Latest != "v1.2.0" || got.URL != rel.PageURL {
		t.Fatalf("got cache = %+v", got)
	}

	badCaches := []Cache{
		{Latest: "v1.2.0", URL: rel.PageURL},                                                               // zero time
		{CheckedAt: now, Latest: "dev", URL: rel.PageURL},                                                  // non-release
		{CheckedAt: now, Latest: "v1.2.0", URL: "https://evil.example/webtile-oss/focus/v1.2.0"},           // wrong host
		{CheckedAt: now, Latest: "v1.2.0", URL: rel.PageURL + "?foo=bar"},                                  // query string
		{CheckedAt: now, Latest: "v1.2.0", URL: "http://github.com/webtile-oss/focus/releases/tag/v1.2.0"}, // http
	}
	for _, bad := range badCaches {
		if err := WriteCache(path, bad); err == nil {
			t.Errorf("WriteCache(%+v) succeeded, want error", bad)
		}
	}
}

func TestNotifierDisabledDevCachedAndFresh(t *testing.T) {
	var requests atomic.Int32
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		archive := "webtile-focus_1.5.0_linux_amd64.tar.gz"
		writeReleaseJSON(w, apiRelease{
			TagName: "v1.5.0",
			Assets: []apiAsset{
				{Name: archive, URL: srv.URL + "/" + archive},
				{Name: checksumsName, URL: srv.URL + "/" + checksumsName},
			},
		})
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	fixedNow := func() time.Time { return now }
	discardLogger := slog.New(slog.NewTextHandler(io.Discard, nil))

	standaloneExe := filepath.Join(t.TempDir(), "webtile-focus")
	newClient := func(exe string) *Client {
		return &Client{APIBaseURL: srv.URL, GOOS: "linux", GOARCH: "amd64", ExePath: exe}
	}

	t.Run("disabled makes zero network calls", func(t *testing.T) {
		requests.Store(0)
		cachePath := CachePathIn(t.TempDir())
		n := NewNotifier(NotifierOptions{
			Enabled:   false,
			Current:   "v1.0.0",
			Client:    newClient(standaloneExe),
			CachePath: cachePath,
			Logger:    discardLogger,
			Now:       fixedNow,
		})
		n.Run(t.Context())
		if requests.Load() != 0 {
			t.Fatalf("requests = %d, want 0", requests.Load())
		}
		if n.Instructions() != "" || n.Notice() != "" {
			t.Fatalf("expected empty instructions and notice when disabled")
		}
	})

	t.Run("dev build makes zero network calls", func(t *testing.T) {
		requests.Store(0)
		cachePath := CachePathIn(t.TempDir())
		n := NewNotifier(NotifierOptions{
			Enabled:   true,
			Current:   "dev",
			Client:    newClient(standaloneExe),
			CachePath: cachePath,
			Logger:    discardLogger,
			Now:       fixedNow,
		})
		n.Run(t.Context())
		if requests.Load() != 0 {
			t.Fatalf("requests = %d, want 0", requests.Load())
		}
		if n.Instructions() != "" || n.Notice() != "" {
			t.Fatalf("expected empty instructions and notice on dev build")
		}
	})

	t.Run("fresh cache sets instructions and notice without network", func(t *testing.T) {
		requests.Store(0)
		cachePath := CachePathIn(t.TempDir())
		if err := WriteCache(cachePath, Cache{
			CheckedAt: now.Add(-2 * time.Hour),
			Latest:    "v1.4.0",
			URL:       "https://github.com/webtile-oss/focus/releases/tag/v1.4.0",
		}); err != nil {
			t.Fatal(err)
		}
		n := NewNotifier(NotifierOptions{
			Enabled:   true,
			Current:   "v1.0.0",
			Client:    newClient(standaloneExe),
			CachePath: cachePath,
			Logger:    discardLogger,
			Now:       fixedNow,
		})
		if n.Instructions() == "" {
			t.Fatal("expected non-empty Instructions from cached newer release")
		}
		n.Run(t.Context())
		if requests.Load() != 0 {
			t.Fatalf("fresh cache made %d requests, want 0", requests.Load())
		}
		first := n.Notice()
		if !strings.Contains(first, "An update to webtile-focus is available with bug fixes and new features.") || strings.ContainsAny(first, "0123456789") {
			t.Fatalf("unexpected notice: %q", first)
		}
		if !strings.Contains(first, "run `webtile-focus update`") {
			t.Fatalf("missing standalone update hint: %q", first)
		}
		if second := n.Notice(); second != first {
			t.Fatalf("second Notice() = %q, want the same offer: mcpserver decides when to repeat it", second)
		}
	})

	t.Run("missing cache fetches fresh release and delivers the notice", func(t *testing.T) {
		requests.Store(0)
		cachePath := CachePathIn(t.TempDir())
		brewExe := filepath.Join(t.TempDir(), "Cellar", "webtile-focus", "1.0.0", "bin", "webtile-focus")
		n := NewNotifier(NotifierOptions{
			Enabled:   true,
			Current:   "v1.0.0",
			Client:    newClient(brewExe),
			CachePath: cachePath,
			Logger:    discardLogger,
			Now:       fixedNow,
		})
		if n.Instructions() != "" {
			t.Fatalf("Instructions before Run = %q, want empty", n.Instructions())
		}
		// Calling Notice before Run finishes returns "".
		if pre := n.Notice(); pre != "" {
			t.Fatalf("Notice before Run = %q, want empty", pre)
		}
		n.Run(t.Context())
		if requests.Load() != 1 {
			t.Fatalf("requests = %d, want 1", requests.Load())
		}
		got := n.Notice()
		if !strings.Contains(got, "An update to webtile-focus is available with bug fixes and new features.") {
			t.Fatalf("notice after Run = %q", got)
		}
		if !strings.Contains(got, "run `brew upgrade webtile-focus`") {
			t.Fatalf("expected homebrew hint in notice: %q", got)
		}
		if again := n.Notice(); again != got {
			t.Fatalf("second Notice() = %q, want the same offer", again)
		}

		cached, found, err := ReadCache(cachePath)
		if err != nil || !found || cached.Latest != "v1.5.0" {
			t.Fatalf("cache after Run = (%+v, found=%t, err=%v)", cached, found, err)
		}
	})

	t.Run("up to date build produces empty notice", func(t *testing.T) {
		requests.Store(0)
		cachePath := CachePathIn(t.TempDir())
		n := NewNotifier(NotifierOptions{
			Enabled:   true,
			Current:   "v1.5.0",
			Client:    newClient(standaloneExe),
			CachePath: cachePath,
			Logger:    discardLogger,
			Now:       fixedNow,
		})
		n.Run(t.Context())
		if requests.Load() != 1 {
			t.Fatalf("requests = %d, want 1", requests.Load())
		}
		if got := n.Notice(); got != "" {
			t.Fatalf("Notice on up-to-date build = %q, want empty", got)
		}
	})

	t.Run("concurrent Run and Notice is race-free", func(t *testing.T) {
		cachePath := CachePathIn(t.TempDir())
		n := NewNotifier(NotifierOptions{
			Enabled:   true,
			Current:   "v1.0.0",
			Client:    newClient(standaloneExe),
			CachePath: cachePath,
			Logger:    discardLogger,
			Now:       fixedNow,
		})
		ctx := t.Context()
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			n.Run(ctx)
		}()
		go func() {
			defer wg.Done()
			for range 20 {
				_ = n.Notice()
			}
		}()
		wg.Wait()
	})
}

func TestExtractTarGzDecompressionBombAndEntryLimit(t *testing.T) {
	t.Run("gzip decompression bomb in skipped entries rejected by bounded reader", func(t *testing.T) {
		var buf bytes.Buffer
		gz, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
		if err != nil {
			t.Fatal(err)
		}
		tw := tar.NewWriter(gz)

		// Write four 5 MiB skipped entries (20 MiB total > 1024 + 16 MiB decompressed cap),
		// each individually smaller than the total cap so boundedReader enforces the cumulative limit.
		const chunkSize = 5 << 20
		zeros := make([]byte, chunkSize)
		for i := range 4 {
			hdr := &tar.Header{
				Name:     fmt.Sprintf("padding-%d.bin", i),
				Typeflag: tar.TypeReg,
				Mode:     0o644,
				Size:     chunkSize,
			}
			if err := tw.WriteHeader(hdr); err != nil {
				t.Fatal(err)
			}
			if _, err := tw.Write(zeros); err != nil {
				t.Fatal(err)
			}
		}
		if err := tw.WriteHeader(&tar.Header{
			Name:     "webtile-focus",
			Typeflag: tar.TypeReg,
			Mode:     0o755,
			Size:     4,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte("good")); err != nil {
			t.Fatal(err)
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}

		var out bytes.Buffer
		err = extractTarGz(bytes.NewReader(buf.Bytes()), "webtile-focus", 1024, &out)
		if err == nil || !strings.Contains(err.Error(), "decompressed archive exceeds") {
			t.Fatalf("extractTarGz bomb err = %v, want decompressed archive exceeds", err)
		}
		if out.Len() != 0 {
			t.Fatalf("expected zero bytes extracted from bomb archive, got %d", out.Len())
		}
	})

	t.Run("tar exceeding maxArchiveEntries rejected", func(t *testing.T) {
		entries := make([]tarTestEntry, 0, maxArchiveEntries+2)
		for i := range maxArchiveEntries + 1 {
			entries = append(entries, tarTestEntry{
				name: fmt.Sprintf("file-%04d.txt", i),
				data: []byte("x"),
			})
		}
		entries = append(entries, tarTestEntry{name: "webtile-focus", data: []byte("bin")})
		archive := buildTarGz(t, entries)

		var out bytes.Buffer
		err := extractTarGz(bytes.NewReader(archive), "webtile-focus", 1024, &out)
		if err == nil || !strings.Contains(err.Error(), "exceeds 1024 entries") {
			t.Fatalf("extractTarGz too many entries err = %v, want exceeds 1024 entries", err)
		}
	})
}

func TestClientURLAllowlistAndByTagValidation(t *testing.T) {
	t.Run("isAllowedURL enforces HTTPS host allowlist and configured bases", func(t *testing.T) {
		c := &Client{
			APIBaseURL:      "https://mirror.example.com",
			DownloadBaseURL: "https://assets.example.com",
		}
		allowed := []string{
			"https://api.github.com/repos/webtile-oss/focus/releases/latest",
			"https://github.com/webtile-oss/focus/releases/download/v1.0.0/checksums.txt",
			"https://objects.githubusercontent.com/bucket/asset.tar.gz",
			"https://release-assets.githubusercontent.com/bucket/asset.tar.gz",
			"https://github-releases.githubusercontent.com/bucket/asset.tar.gz",
			"https://mirror.example.com/repos/webtile-oss/focus/releases/latest",
			"https://assets.example.com/checksums.txt",
		}
		for _, raw := range allowed {
			u, err := url.Parse(raw)
			if err != nil {
				t.Fatalf("parse %q: %v", raw, err)
			}
			if !c.isAllowedURL(u) {
				t.Errorf("isAllowedURL(%q) = false, want true", raw)
			}
		}

		disallowed := []string{
			"https://evil.example/payload.tar.gz",
			"https://github.com.evil.example/payload.tar.gz",
			"https://api.github.com:8443/repos",
			"https://user:pass@github.com/releases",
			"http://github.com/webtile-oss/focus",
			"http://127.0.0.1:8080/asset",
			"file:///etc/passwd",
		}
		for _, raw := range disallowed {
			u, err := url.Parse(raw)
			if err != nil {
				t.Fatalf("parse %q: %v", raw, err)
			}
			if c.isAllowedURL(u) {
				t.Errorf("isAllowedURL(%q) = true, want false", raw)
			}
		}
	})

	t.Run("Client.get and Apply reject non-allowlisted HTTPS hosts without dialing", func(t *testing.T) {
		var dialed atomic.Int32
		c := &Client{
			GOOS:    "linux",
			GOARCH:  "amd64",
			ExePath: filepath.Join(t.TempDir(), "webtile-focus"),
			HTTP: &http.Client{
				Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
					dialed.Add(1)
					return nil, errors.New("unexpected network call")
				}),
			},
		}
		if err := os.WriteFile(c.ExePath, []byte("orig"), 0o755); err != nil { //nolint:gosec // G306: test fixture.
			t.Fatal(err)
		}
		rel := &Release{
			Tag:          "v1.0.0",
			ArchiveURL:   "https://evil.example/webtile-focus_1.0.0_linux_amd64.tar.gz",
			ChecksumsURL: "https://evil.example/checksums.txt",
		}
		err := c.Apply(t.Context(), rel)
		if err == nil || !strings.Contains(err.Error(), "disallowed host") {
			t.Fatalf("Apply disallowed HTTPS host err = %v, want disallowed host", err)
		}
		if dialed.Load() != 0 {
			t.Fatalf("Apply dialed %d times for disallowed host, want 0", dialed.Load())
		}
	})

	t.Run("ByTag rejects draft releases and mismatched tag_name", func(t *testing.T) {
		const archive = "webtile-focus_1.2.3_linux_amd64.tar.gz"
		var srv *httptest.Server
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/repos/webtile-oss/focus/releases/tags/v1.2.3-draft":
				writeReleaseJSON(w, apiRelease{
					TagName: "v1.2.3-draft",
					Draft:   true,
					Assets: []apiAsset{
						{Name: "webtile-focus_1.2.3-draft_linux_amd64.tar.gz", URL: srv.URL + "/a"},
						{Name: checksumsName, URL: srv.URL + "/c"},
					},
				})
			case "/repos/webtile-oss/focus/releases/tags/v1.2.3":
				writeReleaseJSON(w, apiRelease{
					TagName: "v1.0.0",
					Assets: []apiAsset{
						{Name: archive, URL: srv.URL + "/a"},
						{Name: checksumsName, URL: srv.URL + "/c"},
					},
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		c := &Client{APIBaseURL: srv.URL, GOOS: "linux", GOARCH: "amd64"}
		if _, err := c.ByTag(t.Context(), "v1.2.3-draft"); err == nil || !strings.Contains(err.Error(), "draft") {
			t.Fatalf("ByTag draft err = %v, want draft error", err)
		}
		if _, err := c.ByTag(t.Context(), "v1.2.3"); err == nil || !strings.Contains(err.Error(), "tag mismatch") {
			t.Fatalf("ByTag mismatch err = %v, want tag mismatch error", err)
		}
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func FuzzCheckEntryName(f *testing.F) {
	seeds := []string{
		"",
		"webtile-focus",
		"./webtile-focus",
		"../escape",
		"a/../../b",
		"/etc/passwd",
		`\windows\system32`,
		`C:\foo\bar`,
		`foo\..\bar`,
		"..hidden",
		"subdir/file.txt",
	}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, name string) {
		err := checkEntryName(name)
		if err != nil {
			return
		}
		if strings.HasPrefix(name, "/") || strings.HasPrefix(name, `\`) {
			t.Fatalf("accepted absolute path %q", name)
		}
		if len(name) >= 2 && name[1] == ':' {
			t.Fatalf("accepted drive-qualified path %q", name)
		}
		segs := strings.FieldsFunc(name, func(r rune) bool { return r == '/' || r == '\\' })
		if slices.Contains(segs, "..") {
			t.Fatalf("accepted traversal path %q", name)
		}
	})
}

func FuzzChecksumFor(f *testing.F) {
	validDigest := strings.Repeat("a", 64)
	f.Add([]byte(validDigest+"  webtile-focus_1.0.0_linux_amd64.tar.gz\n"), "webtile-focus_1.0.0_linux_amd64.tar.gz")
	f.Add([]byte(validDigest+" *webtile-focus_1.0.0_windows_amd64.zip\n"), "webtile-focus_1.0.0_windows_amd64.zip")
	f.Add([]byte("nothex  webtile-focus.tar.gz\n"), "webtile-focus.tar.gz")
	f.Add([]byte(validDigest+"  a.tar.gz\n"+validDigest+"  a.tar.gz\n"), "a.tar.gz")
	f.Add([]byte(""), "a.tar.gz")

	f.Fuzz(func(t *testing.T, sums []byte, name string) {
		digest, err := checksumFor(sums, name)
		if err != nil {
			return
		}
		if len(digest) != sha256.Size {
			t.Fatalf("checksumFor returned %d-byte digest, want %d", len(digest), sha256.Size)
		}
	})
}
