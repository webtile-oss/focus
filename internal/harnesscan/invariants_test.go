package harnesscan

import (
	"crypto/sha256"
	"fmt"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// populate writes a configuration for every harness, so that a scan has something to read, and returns the PATH folders.
func populate(t *testing.T, b *box) {
	t.Helper()
	exe := b.exe(filepath.Join(b.bin, "webtile-test"))
	for _, name := range []string{"claude", "agy", "codex", "grok", "pi", "opencode", "cursor", "node"} {
		b.exe(filepath.Join(b.bin, name))
	}
	b.write(filepath.Join(b.home, ".claude.json"), mcpJSON(exe, ""))
	b.write(filepath.Join(b.home, ".claude", "settings.json"), `{"enabledPlugins":{"firecrawl@m":true}}`)
	b.write(filepath.Join(b.home, ".gemini", "config", "mcp_config.json"), mcpJSON(exe, ""))
	b.write(filepath.Join(b.home, ".codex", "config.toml"), fmt.Sprintf("[mcp_servers.webtile-test]\ncommand = %q\n", exe))
	b.write(filepath.Join(b.home, ".grok", "config.toml"), "[mcp_servers.x]\ncommand = \"y\"\n")
	b.write(filepath.Join(b.home, ".cursor", "mcp.json"), mcpJSON(exe, ""))
	b.write(filepath.Join(b.home, ".pi", "agent", "mcp.json"), mcpJSON(exe, ""))
	b.write(filepath.Join(b.home, ".pi", "agent", "settings.json"), `{"packages":["npm:pi-mcp-adapter"]}`)
	b.write(filepath.Join(b.home, ".config", "opencode", "opencode.jsonc"), `{"mcp":{"servers":{"webtile-test":{"type":"local","command":["/nonexistent/x"]}}}}`)
	b.write(filepath.Join(b.cwd, ".mcp.json"), mcpJSON(exe, ""))
}

// snapshot lists every file and folder under roots with its mode, size, modification time and content hash.
func snapshot(t *testing.T, roots ...string) []string {
	t.Helper()
	var lines []string
	for _, root := range roots {
		err := filepath.WalkDir(root, func(path string, _ fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			info, err := os.Lstat(path)
			if err != nil {
				return err
			}
			sum := ""
			if info.Mode().IsRegular() {
				data, err := os.ReadFile(path) //nolint:gosec // G304: test files.
				if err != nil {
					return err
				}
				sum = fmt.Sprintf("%x", sha256.Sum256(data))
			}
			lines = append(lines, fmt.Sprintf("%s %s %d %d %s", path, info.Mode(), info.Size(), info.ModTime().UnixNano(), sum))
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	sort.Strings(lines)
	return lines
}

func TestScanWritesNothing(t *testing.T) {
	b := newBox(t)
	populate(t, b)
	before := snapshot(t, b.root)
	for range 3 {
		b.scan()
	}
	after := snapshot(t, b.root)
	if strings.Join(before, "\n") != strings.Join(after, "\n") {
		t.Fatalf("the scan changed the file system:\nbefore:\n%s\nafter:\n%s", strings.Join(before, "\n"), strings.Join(after, "\n"))
	}
}

// TestScanWorksOnAReadOnlyHome checks that a scan needs no write access anywhere: every folder is read-only, so a write
// of any kind would fail the scan, and the scan has to give the same answer.
func TestScanWorksOnAReadOnlyHome(t *testing.T) {
	if os.Geteuid() == 0 || runtime.GOOS == "windows" {
		t.Skip("a read-only folder does not stop root, and Windows has no mode bits")
	}
	b := newBox(t)
	populate(t, b)
	want, err := jsonOf(b.scan())
	if err != nil {
		t.Fatal(err)
	}
	var dirs []string
	err = filepath.WalkDir(b.root, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			dirs = append(dirs, path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	// Lock deepest folders first, so that every chmod still has search access to its parent.
	sort.Sort(sort.Reverse(sort.StringSlice(dirs)))
	for _, d := range dirs {
		if err := os.Chmod(d, 0o555); err != nil { //nolint:gosec // G302: a read-only folder is what the test needs.
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		sort.Strings(dirs)
		for _, d := range dirs {
			_ = os.Chmod(d, 0o755) //nolint:gosec // G302: the test folders must be removable.
		}
	})
	got, err := jsonOf(b.scan())
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("the scan of a read-only tree differs:\n%s\nwant\n%s", got, want)
	}
}

// TestScanRunsNoSubprocess puts a script in the place of every tool on PATH. A script that runs leaves a marker file, so
// a scan that started any of them is caught.
func TestScanRunsNoSubprocess(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake tools are shell scripts")
	}
	b := newBox(t)
	marker := filepath.Join(b.root, "ran")
	script := fmt.Sprintf("#!/bin/sh\necho \"$0 $*\" >> %q\nexit 0\n", marker)
	for _, name := range []string{"claude", "agy", "codex", "grok", "pi", "opencode", "cursor", "node", "webtile-test"} {
		path := b.write(filepath.Join(b.bin, name), script)
		if err := os.Chmod(path, 0o755); err != nil { //nolint:gosec // G302: a fake tool.
			t.Fatal(err)
		}
	}
	b.write(filepath.Join(b.home, ".claude.json"), mcpJSON(filepath.Join(b.bin, "webtile-test"), ""))
	b.write(filepath.Join(b.home, ".pi", "agent", "mcp.json"), mcpJSON("webtile-test", ""))
	b.goos = "darwin"
	res := b.scan()
	if _, err := os.Stat(marker); err == nil {
		data, _ := os.ReadFile(marker) //nolint:gosec // G304: test file.
		t.Fatalf("the scan ran a program:\n%s", data)
	}
	for _, name := range []string{"claude", "pi"} {
		if h := harnessOf(t, res, name); !h.Installed {
			t.Errorf("%s was not found, so the test proves nothing", name)
		}
	}
}

// TestPackageImportsStayStandard keeps the package copyable: standard library only, and none of the packages that can
// start a program, open a socket or load code.
func TestPackageImportsStayStandard(t *testing.T) {
	t.Parallel()
	banned := map[string]string{
		"os/exec":  "starts programs",
		"net":      "opens sockets",
		"net/http": "opens sockets",
		"syscall":  "reaches the operating system directly",
		"plugin":   "loads code",
		"unsafe":   "is unsafe",
		"os/user":  "reads account databases",
	}
	files, err := filepath.Glob("*.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("no source files: %v", err)
	}
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range f.Imports {
			path, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				t.Fatal(err)
			}
			if first, _, _ := strings.Cut(path, "/"); strings.Contains(first, ".") {
				t.Errorf("%s imports %q, which is not in the standard library", file, path)
			}
			if why, bad := banned[path]; bad {
				t.Errorf("%s imports %q, which %s", file, path, why)
			}
		}
	}
}

// TestPackageOnlyReadsTheFileSystem keeps the scan read-only by listing the os functions that the sources may call.
func TestPackageOnlyReadsTheFileSystem(t *testing.T) {
	t.Parallel()
	forbidden := []string{
		"os.WriteFile", "os.Create", "os.CreateTemp", "os.Mkdir", "os.MkdirAll", "os.MkdirTemp", "os.Remove", "os.RemoveAll",
		"os.Rename", "os.Chmod", "os.Chown", "os.Chtimes", "os.Symlink", "os.Link", "os.Truncate", "os.OpenFile", "os.Setenv",
		"os.Unsetenv", "os.Chdir", "os.StartProcess", "os.Exit",
	}
	files, _ := filepath.Glob("*.go")
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		data, err := os.ReadFile(file) //nolint:gosec // G304: the package's own source.
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(data), "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "//") {
				continue
			}
			for _, call := range forbidden {
				if strings.Contains(line, call+"(") {
					t.Errorf("%s:%d calls %s, but the scan must only read", file, i+1, call)
				}
			}
		}
	}
}

func TestPackageNamesNoProduct(t *testing.T) {
	t.Parallel()
	files, _ := filepath.Glob("*.go")
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		data, err := os.ReadFile(file) //nolint:gosec // G304: the package's own source.
		if err != nil {
			t.Fatal(err)
		}
		for _, product := range []string{"webtile-scrape", "webtile-focus", "webtile-track", "webtile-search", "WEBTILE_"} {
			if strings.Contains(string(data), product) {
				t.Errorf("%s names %q; product facts arrive in a Product value", file, product)
			}
		}
	}
}

func jsonOf(res Result) (string, error) {
	var sb strings.Builder
	for _, h := range res.Harnesses {
		fmt.Fprintf(&sb, "%s installed=%v config=%s bins=%d servers=%+v comp=%+v skills=%+v\n", h.Name, h.Installed, h.ConfigDir, len(h.Binaries), h.Servers, h.Competing, h.Skills)
		for _, f := range h.Findings {
			fmt.Fprintf(&sb, "  %s %s %s\n", f.Severity, f.Code, f.Message)
		}
	}
	return sb.String(), nil
}
