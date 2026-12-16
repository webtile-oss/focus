package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/webtile-oss/focus/internal/config"
	"github.com/webtile-oss/focus/internal/engine"
	"github.com/webtile-oss/focus/internal/ferr"
)

func TestHookNonCodeEditsShortCircuitSilently(t *testing.T) {
	ws := t.TempDir()
	rtDir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", rtDir)

	origLocal := newLocalBackend
	newLocalBackend = func(_ config.Config, _ *slog.Logger, _ bool) (engine.Backend, func() error, error) {
		t.Fatal("non-code hook edit must not connect to backend or start language servers")
		return nil, nil, nil
	}
	t.Cleanup(func() { newLocalBackend = origLocal })

	cases := []struct {
		name     string
		args     []string
		stdin    string
		wantBody string
	}{
		{
			name:     "claude post markdown silent",
			args:     []string{"hook", "--standalone", "--harness", "claude", "--phase", "post"},
			stdin:    fmt.Sprintf(`{"hook_event_name":"PostToolUse","session_id":"s1","cwd":%q,"tool_name":"Edit","tool_input":{"file_path":%q}}`, ws, filepath.Join(ws, "README.md")),
			wantBody: "",
		},
		{
			name:     "claude pre markdown allow",
			args:     []string{"hook", "--standalone", "--harness", "claude", "--phase", "pre"},
			stdin:    fmt.Sprintf(`{"hook_event_name":"PreToolUse","session_id":"s1","cwd":%q,"tool_name":"Edit","tool_input":{"file_path":%q}}`, ws, filepath.Join(ws, "config.json")),
			wantBody: "{}",
		},
		{
			name:     "claude notebook edit non-code silent",
			args:     []string{"hook", "--standalone", "--harness", "claude", "--phase", "post"},
			stdin:    fmt.Sprintf(`{"hook_event_name":"PostToolUse","session_id":"s1","cwd":%q,"tool_name":"NotebookEdit","tool_input":{"notebook_path":%q}}`, ws, filepath.Join(ws, "nb.ipynb")),
			wantBody: "",
		},
		{
			name:     "agy post markdown stages nothing",
			args:     []string{"hook", "--standalone", "--harness", "agy", "--phase", "post"},
			stdin:    fmt.Sprintf(`{"conversationId":"c-md","hookEventName":"PostToolUse","cwd":%q,"toolCall":{"name":"edit_file","args":{"Path":%q}}}`, ws, filepath.Join(ws, "README.md")),
			wantBody: "{}",
		},
		{
			name:     "agy pre markdown allows",
			args:     []string{"hook", "--standalone", "--harness", "agy", "--phase", "pre"},
			stdin:    fmt.Sprintf(`{"conversationId":"c-md","hookEventName":"PreToolUse","cwd":%q,"toolCall":{"name":"edit_file","args":{"Path":%q}}}`, ws, filepath.Join(ws, "notes.toml")),
			wantBody: `{"decision":"allow"}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out, errBuf bytes.Buffer
			code := Execute(tc.args, strings.NewReader(tc.stdin), &out, &errBuf)
			if code != exitOK {
				t.Fatalf("code = %d, want 0 (stderr=%q)", code, errBuf.String())
			}
			if strings.TrimSpace(out.String()) != tc.wantBody {
				t.Fatalf("stdout = %q, want %q", strings.TrimSpace(out.String()), tc.wantBody)
			}
		})
	}

	// Verify Agy PreInvocation has nothing staged from the markdown edit.
	var out, errBuf bytes.Buffer
	code := Execute(
		[]string{"hook", "--standalone", "--harness", "agy", "--phase", "pre-invoke"},
		strings.NewReader(`{"conversationId":"c-md","hookEventName":"PreInvocation"}`),
		&out, &errBuf,
	)
	if code != exitOK || strings.TrimSpace(out.String()) != "{}" {
		t.Fatalf("agy pre-invoke after non-code edit = (%d, %q), want (0, {})", code, out.String())
	}
}

func TestHookNoSupportedFilesResultIsSilent(t *testing.T) {
	ws := t.TempDir()
	fb := &fakeBackend{
		diagRes: &engine.DiagnosticsResult{
			Success:   true,
			Workspace: ws,
			Status:    engine.StatusUnknown,
			Mode:      "delta",
			Servers: []engine.ServerCheckStatus{{
				Status: engine.StatusUnknown,
				Reason: engine.ReasonNoSupportedFiles,
			}},
		},
	}
	withFakeBackend(t, fb)

	var out, errBuf bytes.Buffer
	code := Execute([]string{"hook", "--standalone", "--harness", "claude", "--phase", "post"}, strings.NewReader(fmt.Sprintf(`{"cwd":%q}`, ws)), &out, &errBuf)
	if code != exitOK || out.Len() != 0 {
		t.Fatalf("no-supported-files hook post = (%d, %q), want (0, empty)", code, out.String())
	}
}

func TestHookFailsOpenOnErrorsAndAdvisesOnUntrustedWorkspace(t *testing.T) {
	ws := t.TempDir()

	t.Run("backend connect failure exits 0", func(t *testing.T) {
		origLocal := newLocalBackend
		newLocalBackend = func(_ config.Config, _ *slog.Logger, _ bool) (engine.Backend, func() error, error) {
			return nil, nil, errors.New("daemon unavailable")
		}
		t.Cleanup(func() { newLocalBackend = origLocal })

		for _, tc := range []struct {
			harness string
			phase   string
			wantOut string
		}{
			{"claude", "pre", "{}"},
			{"claude", "post", ""},
			{"codex", "post", ""},
			{"agy", "pre", `{"decision":"allow"}`},
			{"agy", "post", "{}"},
		} {
			var out, errBuf bytes.Buffer
			in := fmt.Sprintf(`{"conversationId":"c1","cwd":%q,"tool_input":{"file_path":"main.go"}}`, ws)
			code := Execute([]string{"hook", "--standalone", "--harness", tc.harness, "--phase", tc.phase}, strings.NewReader(in), &out, &errBuf)
			if code != exitOK {
				t.Errorf("%s/%s exit = %d, want 0", tc.harness, tc.phase, code)
			}
			if strings.TrimSpace(out.String()) != tc.wantOut {
				t.Errorf("%s/%s stdout = %q, want %q", tc.harness, tc.phase, strings.TrimSpace(out.String()), tc.wantOut)
			}
		}
	})

	t.Run("diagnostics error fails open on pre and post", func(t *testing.T) {
		fb := &fakeBackend{diagErr: ferr.New(ferr.CodeNotFound, "workspace missing")}
		withFakeBackend(t, fb)

		var out, errBuf bytes.Buffer
		in := fmt.Sprintf(`{"session_id":"s-err","cwd":%q,"tool_input":{"file_path":"new.go"}}`, ws)
		code := Execute([]string{"hook", "--standalone", "--harness", "claude", "--phase", "pre"}, strings.NewReader(in), &out, &errBuf)
		if code != exitOK || strings.TrimSpace(out.String()) != "{}" {
			t.Fatalf("pre err = (%d, %q), want (0, {})", code, out.String())
		}
		if !fb.diagReq.TolerateMissingFiles || fb.diagReq.SessionID != "s-err" {
			t.Fatalf("pre request = %+v, want TolerateMissingFiles=true and SessionID=s-err", fb.diagReq)
		}
	})

	t.Run("untrusted workspace post emits advisory and exits 0", func(t *testing.T) {
		fb := &fakeBackend{diagErr: ferr.New(ferr.CodeWorkspaceUntrusted, "workspace is untrusted")}
		withFakeBackend(t, fb)

		var out, errBuf bytes.Buffer
		in := fmt.Sprintf(`{"session_id":"s-untrusted","cwd":%q,"tool_input":{"file_path":"app.py"}}`, ws)
		code := Execute([]string{"hook", "--standalone", "--harness", "claude", "--phase", "post"}, strings.NewReader(in), &out, &errBuf)
		if code != exitOK {
			t.Fatalf("untrusted post exit = %d, want 0 (stderr=%s)", code, errBuf.String())
		}
		var env hookSpecificOutputEnvelope
		if err := json.Unmarshal(out.Bytes(), &env); err != nil {
			t.Fatalf("decode untrusted advisory: %v (%q)", err, out.String())
		}
		if !strings.Contains(env.HookSpecificOutput.AdditionalContext, "trust") {
			t.Fatalf("expected trust advisory, got %q", env.HookSpecificOutput.AdditionalContext)
		}
	})
}

func TestHookAgyPendingClearsOnCleanFixAndMergesParallelHooks(t *testing.T) {
	ws := t.TempDir()
	rtDir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", rtDir)

	t.Run("clean fix clears stale pending error and pre-invoke includes user_markdown", func(t *testing.T) {
		convID := "conv-clear-stale"
		fb := &fakeBackend{
			diagRes: &engine.DiagnosticsResult{
				Success:   true,
				Workspace: ws,
				Status:    engine.StatusFound,
				Mode:      "delta",
				Diagnostics: []engine.Diagnostic{{
					File:     "a.go",
					Line:     2,
					Column:   23,
					Severity: "error",
					Message:  `cannot use "broken_a"`,
				}},
				TotalCount: 1,
			},
		}
		withFakeBackend(t, fb)

		// Stage error on a.go.
		var out, errBuf bytes.Buffer
		inA := fmt.Sprintf(`{"conversationId":%q,"hookEventName":"PostToolUse","cwd":%q,"toolCall":{"name":"edit_file","args":{"Path":%q}}}`, convID, ws, filepath.Join(ws, "a.go"))
		if code := Execute([]string{"hook", "--standalone", "--harness", "agy", "--phase", "post"}, strings.NewReader(inA), &out, &errBuf); code != exitOK {
			t.Fatalf("stage a.go = %d (%s)", code, errBuf.String())
		}

		// Stage error on b.go as well.
		fb.diagRes = &engine.DiagnosticsResult{
			Success:   true,
			Workspace: ws,
			Status:    engine.StatusFound,
			Mode:      "delta",
			Diagnostics: []engine.Diagnostic{{
				File:     "b.go",
				Line:     4,
				Column:   10,
				Severity: "error",
				Message:  "undefined: BrokenB",
			}},
			TotalCount: 1,
		}
		out.Reset()
		inB := fmt.Sprintf(`{"conversationId":%q,"hookEventName":"PostToolUse","cwd":%q,"toolCall":{"name":"edit_file","args":{"Path":%q}}}`, convID, ws, filepath.Join(ws, "b.go"))
		if code := Execute([]string{"hook", "--standalone", "--harness", "agy", "--phase", "post"}, strings.NewReader(inB), &out, &errBuf); code != exitOK {
			t.Fatalf("stage b.go = %d (%s)", code, errBuf.String())
		}

		// Fix a.go -> StatusClean removes a.go while keeping b.go.
		fb.diagRes = &engine.DiagnosticsResult{
			Success:   true,
			Workspace: ws,
			Status:    engine.StatusClean,
			Mode:      "delta",
		}
		out.Reset()
		if code := Execute([]string{"hook", "--standalone", "--harness", "agy", "--phase", "post"}, strings.NewReader(inA), &out, &errBuf); code != exitOK {
			t.Fatalf("clean a.go = %d (%s)", code, errBuf.String())
		}

		// PreInvocation drains only b.go and populates metadata.user_markdown.
		out.Reset()
		preIn := fmt.Sprintf(`{"conversationId":%q,"hookEventName":"PreInvocation"}`, convID)
		if code := Execute([]string{"hook", "--standalone", "--harness", "agy", "--phase", "pre-invoke"}, strings.NewReader(preIn), &out, &errBuf); code != exitOK {
			t.Fatalf("pre-invoke = %d (%s)", code, errBuf.String())
		}
		var env agyPreInvocationEnvelope
		if err := json.Unmarshal(out.Bytes(), &env); err != nil {
			t.Fatalf("decode pre-invoke: %v (%q)", err, out.String())
		}
		if len(env.InjectSteps) != 1 {
			t.Fatalf("injectSteps = %+v, want 1 step", env.InjectSteps)
		}
		sm := env.InjectSteps[0].SystemMessage
		if strings.Contains(sm.SystemMessage, "broken_a") {
			t.Fatalf("stale a.go diagnostic was not cleared: %q", sm.SystemMessage)
		}
		if !strings.Contains(sm.SystemMessage, "BrokenB") {
			t.Fatalf("b.go diagnostic was lost: %q", sm.SystemMessage)
		}
		if sm.Metadata == nil || !strings.Contains(sm.Metadata.UserMarkdown, "BrokenB") {
			t.Fatalf("metadata.user_markdown missing or empty: %+v", sm.Metadata)
		}

		// Stage a.go again, then fix a.go -> nothing left -> PreInvocation returns {}.
		fb.diagRes = &engine.DiagnosticsResult{
			Success:     true,
			Workspace:   ws,
			Status:      engine.StatusFound,
			Mode:        "delta",
			Diagnostics: []engine.Diagnostic{{File: "a.go", Line: 2, Column: 1, Severity: "error", Message: "broken_again"}},
			TotalCount:  1,
		}
		out.Reset()
		_ = Execute([]string{"hook", "--standalone", "--harness", "agy", "--phase", "post"}, strings.NewReader(inA), &out, &errBuf)
		fb.diagRes = &engine.DiagnosticsResult{Success: true, Workspace: ws, Status: engine.StatusClean, Mode: "delta"}
		out.Reset()
		_ = Execute([]string{"hook", "--standalone", "--harness", "agy", "--phase", "post"}, strings.NewReader(inA), &out, &errBuf)
		out.Reset()
		_ = Execute([]string{"hook", "--standalone", "--harness", "agy", "--phase", "pre-invoke"}, strings.NewReader(preIn), &out, &errBuf)
		if strings.TrimSpace(out.String()) != "{}" {
			t.Fatalf("pre-invoke after fixing sole broken file = %q, want {}", out.String())
		}
	})

	t.Run("parallel staging preserves every file entry", func(t *testing.T) {
		convID := "conv-parallel"
		getenv := func(k string) string {
			if k == "XDG_RUNTIME_DIR" {
				return rtDir
			}
			return ""
		}
		const n = 8
		var wg sync.WaitGroup
		wg.Add(n)
		for i := range n {
			go func(idx int) {
				defer wg.Done()
				file := fmt.Sprintf("pkg/f%d.go", idx)
				res := &engine.DiagnosticsResult{
					Success:   true,
					Workspace: ws,
					Status:    engine.StatusFound,
					Diagnostics: []engine.Diagnostic{{
						File:     file,
						Line:     1,
						Column:   1,
						Severity: "error",
						Message:  fmt.Sprintf("err_file_%d", idx),
					}},
					TotalCount: 1,
				}
				if err := stageAgyDiagnostics(getenv, convID, ws, []string{file}, res); err != nil {
					t.Errorf("stage %s: %v", file, err)
				}
			}(i)
		}
		wg.Wait()

		drained := drainAgyPending(getenv, convID)
		for i := range n {
			want := fmt.Sprintf("err_file_%d", i)
			if !strings.Contains(drained, want) {
				t.Errorf("parallel drain missing %q:\n%s", want, drained)
			}
		}
	})
}

func TestHookStreamingPayloadOverOneMiBAndMatchers(t *testing.T) {
	bigBlob := strings.Repeat("a", 1200*1024)
	ws := "/repo/big"
	file := "/repo/big/a.go"

	// Place the >1 MiB originalFile BEFORE cwd and tool_input so a 1 MiB truncating reader would lose them.
	payload := fmt.Sprintf(
		`{"tool_response":{"originalFile":%q},"hook_event_name":"PostToolUse","session_id":"s-big","cwd":%q,"tool_name":"Edit","tool_input":{"file_path":%q,"content":%q}}`,
		bigBlob, ws, file, bigBlob,
	)
	p, err := readHookPayload(strings.NewReader(payload))
	if err != nil {
		t.Fatalf("readHookPayload(>1MiB): %v", err)
	}
	if p.Phase != "post" || p.ConversationID != "s-big" || p.Workspace != ws {
		t.Fatalf("unexpected metadata: %+v", p)
	}
	if !slices.Equal(p.Files, []string{file}) {
		t.Fatalf("Files = %v, want [%s]", p.Files, file)
	}

	// NotebookEdit and Antigravity edit keys.
	nbPayload := `{"hook_event_name":"PostToolUse","cwd":"/repo","tool_name":"NotebookEdit","tool_input":{"notebook_path":"/repo/nb.ipynb"}}`
	pNB, err := readHookPayload(strings.NewReader(nbPayload))
	if err != nil || !slices.Equal(pNB.Files, []string{"/repo/nb.ipynb"}) {
		t.Fatalf("NotebookEdit payload = (%+v, %v)", pNB, err)
	}

	agyPayload := `{"hookEventName":"PostToolUse","conversationId":"c1","cwd":"/repo","toolCall":{"name":"replace_file_content","args":{"TargetFile":"/repo/main.go"}}}`
	pAgy, err := readHookPayload(strings.NewReader(agyPayload))
	if err != nil || pAgy.ToolName != "replace_file_content" || !slices.Equal(pAgy.Files, []string{"/repo/main.go"}) {
		t.Fatalf("Agy replace_file_content payload = (%+v, %v)", pAgy, err)
	}
}

func TestHookCodexApplyPatchWorkspaceCwdAndReviewOnly(t *testing.T) {
	ws := t.TempDir()

	patch := "*** Begin Patch\n*** Update File: main.go\n@@\n func main() {}\n*** Add File: pkg/new.go\n+package pkg\n*** Delete File: old.go\n*** Move to: moved.go\n*** End Patch\n"
	raw, err := json.Marshal(map[string]any{
		"hook_event_name": "PostToolUse",
		"session_id":      "cdx-1",
		"cwd":             filepath.Join(ws, "subdir"),
		"workspace_cwd":   ws,
		"tool_name":       "apply_patch",
		"tool_input": map[string]any{
			"command": patch,
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	p, err := readHookPayload(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("readHookPayload(apply_patch): %v", err)
	}
	if p.Workspace != ws {
		t.Fatalf("Workspace = %q, want workspace_cwd %q", p.Workspace, ws)
	}
	wantFiles := []string{"main.go", "pkg/new.go", "old.go", "moved.go"}
	if !slices.Equal(p.Files, wantFiles) {
		t.Fatalf("Files = %v, want %v", p.Files, wantFiles)
	}

	// Verify executeHook forwards the extracted files and session ID.
	fb := &fakeBackend{
		diagRes: &engine.DiagnosticsResult{Success: true, Workspace: ws, Status: engine.StatusClean, Mode: "delta"},
	}
	withFakeBackend(t, fb)
	var out, errBuf bytes.Buffer
	code := Execute([]string{"hook", "--standalone", "--harness", "codex", "--phase", "post"}, bytes.NewReader(raw), &out, &errBuf)
	if code != exitOK || out.Len() != 0 {
		t.Fatalf("codex apply_patch post = (%d, %q, %q)", code, out.String(), errBuf.String())
	}
	if fb.diagReq.Workspace != ws || fb.diagReq.SessionID != "cdx-1" || !slices.Equal(fb.diagReq.Files, wantFiles) {
		t.Fatalf("diagReq = %+v", fb.diagReq)
	}

	// review_only: true must skip backend completely and exit 0.
	origLocal := newLocalBackend
	newLocalBackend = func(_ config.Config, _ *slog.Logger, _ bool) (engine.Backend, func() error, error) {
		t.Fatal("review_only hook must not touch backend")
		return nil, nil, nil
	}
	t.Cleanup(func() { newLocalBackend = origLocal })

	reviewRaw := fmt.Sprintf(`{"hook_event_name":"PreToolUse","cwd":%q,"review_only":true,"tool_name":"apply_patch","tool_input":{"command":"*** Begin Patch\n*** Update File: main.go\n*** End Patch\n"}}`, ws)
	out.Reset()
	errBuf.Reset()
	code = Execute([]string{"hook", "--standalone", "--harness", "codex", "--phase", "pre"}, strings.NewReader(reviewRaw), &out, &errBuf)
	if code != exitOK || strings.TrimSpace(out.String()) != "{}" {
		t.Fatalf("review_only pre = (%d, %q), want (0, {})", code, out.String())
	}
}
