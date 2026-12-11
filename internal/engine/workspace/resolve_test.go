package workspace

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/webtile-oss/focus/internal/ferr"
	"github.com/webtile-oss/focus/internal/snapshot"
	"github.com/webtile-oss/focus/internal/trust"
)

func TestResolveFileWorkspaceContainmentRelativeAndAbsolute(t *testing.T) {
	ws := t.TempDir()
	outsideDir := t.TempDir()

	insideFile := filepath.Join(ws, "pkg", "main.go")
	writeFileMust(t, insideFile, "package pkg\nfunc Hello() {}\n")

	outsideFile := filepath.Join(outsideDir, "secret.go")
	writeFileMust(t, outsideFile, "package secret\nconst Key = \"top-secret\"\n")

	canonWS, err := trust.CanonicalPath(ws)
	if err != nil {
		t.Fatalf("CanonicalPath(ws): %v", err)
	}

	// Valid relative path inside workspace.
	absGot, relGot, err := ResolveFile(canonWS, "pkg/main.go")
	if err != nil {
		t.Fatalf("ResolveFile relative inside: %v", err)
	}
	if relGot != "pkg/main.go" || !isWithinDir(canonWS, absGot) {
		t.Fatalf("unexpected resolved inside file: abs=%q rel=%q", absGot, relGot)
	}

	// Valid absolute path inside workspace.
	absGot2, relGot2, err := ResolveFile(canonWS, insideFile)
	if err != nil {
		t.Fatalf("ResolveFile absolute inside: %v", err)
	}
	if relGot2 != "pkg/main.go" || absGot2 != absGot {
		t.Fatalf("unexpected resolved absolute inside file: abs=%q rel=%q", absGot2, relGot2)
	}

	// Relative traversal escape -> CodeInvalidRequest.
	parentOutside := filepath.Join(filepath.Dir(ws), "rel_escape_target.go")
	writeFileMust(t, parentOutside, "package esc\n")
	t.Cleanup(func() { _ = os.Remove(parentOutside) })

	for _, relEscape := range []string{"../rel_escape_target.go", "pkg/../../rel_escape_target.go", "../does_not_exist.go"} {
		_, _, err := ResolveFile(canonWS, relEscape)
		if err == nil {
			t.Fatalf("ResolveFile(%q): expected escape rejection", relEscape)
		}
		if code, ok := ferr.CodeOf(err); !ok || code != ferr.CodeInvalidRequest {
			t.Fatalf("ResolveFile(%q): expected CodeInvalidRequest, got code=%q err=%v", relEscape, code, err)
		}
	}

	// Absolute external existing file -> CodeInvalidRequest (must NOT allow external absolute paths).
	_, _, err = ResolveFile(canonWS, outsideFile)
	if err == nil {
		t.Fatal("ResolveFile(external existing): expected escape rejection")
	}
	if code, ok := ferr.CodeOf(err); !ok || code != ferr.CodeInvalidRequest {
		t.Fatalf("ResolveFile(external existing): expected CodeInvalidRequest, got code=%q err=%v", code, err)
	}
	if fe, ok := errors.AsType[*ferr.Error](err); ok && strings.Contains(fe.Message, outsideDir) {
		t.Fatalf("ResolveFile(external existing) leaked host dir in error message: %q", fe.Message)
	}

	// Absolute external non-existent file -> CodeInvalidRequest (no existence oracle outside workspace).
	missingOutside := filepath.Join(outsideDir, "nonexistent_secret.go")
	_, _, err = ResolveFile(canonWS, missingOutside)
	if err == nil {
		t.Fatal("ResolveFile(external missing): expected escape rejection")
	}
	if code, ok := ferr.CodeOf(err); !ok || code != ferr.CodeInvalidRequest {
		t.Fatalf("ResolveFile(external missing): expected CodeInvalidRequest, got code=%q err=%v", code, err)
	}
	if fe, ok := errors.AsType[*ferr.Error](err); ok && strings.Contains(fe.Message, outsideDir) {
		t.Fatalf("ResolveFile(external missing) leaked host dir in error message: %q", fe.Message)
	}
}

func TestResolveFileSymlinkEscapeRejection(t *testing.T) {
	ws := t.TempDir()
	outsideDir := t.TempDir()

	insideFile := filepath.Join(ws, "real.go")
	writeFileMust(t, insideFile, "package main\n")

	outsideFile := filepath.Join(outsideDir, "outside.go")
	writeFileMust(t, outsideFile, "package outside\n")

	escapeFileLink := filepath.Join(ws, "escape_file.go")
	if err := os.Symlink(outsideFile, escapeFileLink); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	escapeDirLink := filepath.Join(ws, "escape_dir")
	if err := os.Symlink(outsideDir, escapeDirLink); err != nil {
		t.Skipf("dir symlink unavailable: %v", err)
	}

	brokenLink := filepath.Join(ws, "broken_link.go")
	if err := os.Symlink(filepath.Join(outsideDir, "missing.go"), brokenLink); err != nil {
		t.Skipf("broken symlink unavailable: %v", err)
	}

	inWSLink := filepath.Join(ws, "in_ws_link.go")
	if err := os.Symlink(insideFile, inWSLink); err != nil {
		t.Skipf("in-workspace symlink unavailable: %v", err)
	}

	canonWS, err := trust.CanonicalPath(ws)
	if err != nil {
		t.Fatalf("CanonicalPath(ws): %v", err)
	}

	cases := []struct {
		name string
		arg  string
	}{
		{"relative file symlink escape", "escape_file.go"},
		{"absolute file symlink escape", escapeFileLink},
		{"relative dir symlink escape existing", "escape_dir/outside.go"},
		{"relative dir symlink escape missing", "escape_dir/missing.go"},
		{"broken symlink inside workspace", "broken_link.go"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := ResolveFile(canonWS, tc.arg)
			if err == nil {
				t.Fatalf("ResolveFile(%q): expected rejection", tc.arg)
			}
			if code, ok := ferr.CodeOf(err); !ok || code != ferr.CodeInvalidRequest {
				t.Fatalf("ResolveFile(%q): expected CodeInvalidRequest, got code=%q err=%v", tc.arg, code, err)
			}
		})
	}

	// Symlink staying inside workspace resolves to canonical in-workspace target.
	absGot, relGot, err := ResolveFile(canonWS, "in_ws_link.go")
	if err != nil {
		t.Fatalf("ResolveFile(in_ws_link.go): unexpected error: %v", err)
	}
	if relGot != "real.go" || !isWithinDir(canonWS, absGot) {
		t.Fatalf("unexpected resolution for in-workspace symlink: abs=%q rel=%q", absGot, relGot)
	}
}

func TestResolvePositionDoesNotLeakLineTextOnSymbolNotFound(t *testing.T) {
	ws := t.TempDir()
	canaryValue := "canary-line-payload-do-not-leak-98765"
	filePath := filepath.Join(ws, "config.go")
	writeFileMust(t, filePath, "package main\n\nconst privateSetting = \""+canaryValue+"\"\n")

	canonWS, err := trust.CanonicalPath(ws)
	if err != nil {
		t.Fatalf("CanonicalPath: %v", err)
	}

	// Standalone ResolvePosition.
	_, err = ResolvePosition(filePath, 3, "MissingIdentifier", 0)
	if err == nil {
		t.Fatal("expected CodeSymbolNotFound")
	}
	if code, ok := ferr.CodeOf(err); !ok || code != ferr.CodeSymbolNotFound {
		t.Fatalf("expected CodeSymbolNotFound, got code=%q err=%v", code, err)
	}
	if strings.Contains(err.Error(), canaryValue) || strings.Contains(err.Error(), "privateSetting") {
		t.Fatalf("ResolvePosition leaked line content in error: %q", err.Error())
	}
	if strings.Contains(err.Error(), ws) {
		t.Fatalf("ResolvePosition leaked raw workspace host path in error: %q", err.Error())
	}

	// Workspace-scoped resolvePositionInWorkspace.
	_, err = resolvePositionInWorkspace(canonWS, filePath, "config.go", 3, "MissingIdentifier", 0)
	if err == nil {
		t.Fatal("expected CodeSymbolNotFound")
	}
	if code, ok := ferr.CodeOf(err); !ok || code != ferr.CodeSymbolNotFound {
		t.Fatalf("expected CodeSymbolNotFound, got code=%q err=%v", code, err)
	}
	if strings.Contains(err.Error(), canaryValue) || strings.Contains(err.Error(), "privateSetting") {
		t.Fatalf("resolvePositionInWorkspace leaked line content in error: %q", err.Error())
	}
	if !strings.Contains(err.Error(), "config.go:3") {
		t.Fatalf("expected error message to identify config.go:3, got %q", err.Error())
	}
}

func TestReadBoundedTextOversizedNonRegularAndRootContainment(t *testing.T) {
	ws := t.TempDir()
	outsideDir := t.TempDir()

	canonWS, err := trust.CanonicalPath(ws)
	if err != nil {
		t.Fatalf("CanonicalPath: %v", err)
	}

	// 1. Oversized file (> 2 MiB) rejected without leaking host absolute path.
	bigPath := filepath.Join(ws, "huge.go")
	bigData := bytes.Repeat([]byte("a"), int(snapshot.DefaultMaxFileBytes)+1)
	if err := os.WriteFile(bigPath, bigData, 0o600); err != nil {
		t.Fatalf("write huge file: %v", err)
	}

	for _, testWS := range []string{"", canonWS} {
		_, err := readBoundedText(testWS, bigPath, snapshot.DefaultMaxFileBytes)
		if err == nil {
			t.Fatalf("readBoundedText(ws=%q, huge.go): expected size rejection", testWS)
		}
		if code, ok := ferr.CodeOf(err); !ok || code != ferr.CodeInvalidRequest {
			t.Fatalf("readBoundedText(ws=%q, huge.go): expected CodeInvalidRequest, got code=%q err=%v", testWS, code, err)
		}
		if fe, ok := errors.AsType[*ferr.Error](err); ok && strings.Contains(fe.Message, ws) {
			t.Fatalf("readBoundedText(ws=%q, huge.go) leaked raw host path: %q", testWS, fe.Message)
		}
	}

	// 2. Directory rejected as non-regular.
	subDir := filepath.Join(ws, "subdir")
	if err := os.MkdirAll(subDir, 0o750); err != nil {
		t.Fatalf("mkdir subdir: %v", err)
	}
	if _, err := readBoundedText(canonWS, subDir, snapshot.DefaultMaxFileBytes); err == nil {
		t.Fatal("expected error reading directory via readBoundedText")
	} else if code, _ := ferr.CodeOf(err); code != ferr.CodeInvalidRequest {
		t.Fatalf("expected CodeInvalidRequest for directory, got %q", code)
	}

	// 3. Symlink inside workspace pointing outside workspace rejected by os.OpenRoot.
	outsideSecret := filepath.Join(outsideDir, "secret.txt")
	writeFileMust(t, outsideSecret, "top-secret\n")
	swapLink := filepath.Join(ws, "swap.go")
	if err := os.Symlink(outsideSecret, swapLink); err == nil {
		if _, err := readBoundedText(canonWS, swapLink, snapshot.DefaultMaxFileBytes); err == nil {
			t.Fatal("expected os.OpenRoot to reject symlink escape in readBoundedText")
		} else if code, _ := ferr.CodeOf(err); code != ferr.CodeInvalidRequest {
			t.Fatalf("expected CodeInvalidRequest for symlink escape, got code=%q err=%v", code, err)
		}
	}

	// 4. FIFO (named pipe) rejected by both ResolveFile and readBoundedText without hanging.
	fifoPath := filepath.Join(ws, "pipe.go")
	if createTestFIFO(t, fifoPath) {
		if _, _, err := ResolveFile(canonWS, "pipe.go"); err == nil {
			t.Fatal("ResolveFile(fifo): expected non-regular rejection")
		} else if code, _ := ferr.CodeOf(err); code != ferr.CodeInvalidRequest {
			t.Fatalf("ResolveFile(fifo): expected CodeInvalidRequest, got code=%q err=%v", code, err)
		}

		if _, err := readBoundedText(canonWS, fifoPath, snapshot.DefaultMaxFileBytes); err == nil {
			t.Fatal("readBoundedText(ws, fifo): expected non-regular rejection")
		} else if code, _ := ferr.CodeOf(err); code != ferr.CodeInvalidRequest {
			t.Fatalf("readBoundedText(ws, fifo): expected CodeInvalidRequest, got code=%q err=%v", code, err)
		}

		if _, err := readBoundedText("", fifoPath, snapshot.DefaultMaxFileBytes); err == nil {
			t.Fatal("readBoundedText('', fifo): expected non-regular rejection")
		} else if code, _ := ferr.CodeOf(err); code != ferr.CodeInvalidRequest {
			t.Fatalf("readBoundedText('', fifo): expected CodeInvalidRequest, got code=%q err=%v", code, err)
		}
	}
}
