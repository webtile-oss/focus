package lsp

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/webtile-oss/focus/internal/config"
	"github.com/webtile-oss/focus/internal/ferr"
)

// errorFor returns a one-line error diagnostic on the first line of a document.
func errorFor(message string) []Diagnostic {
	return []Diagnostic{{
		Range:    Range{Start: Position{Line: 0, Character: 0}, End: Position{Line: 0, Character: 3}},
		Severity: SeverityError,
		Source:   "fake",
		Message:  message,
	}}
}

func publishFor(s *fakeLSPServer, uri string, version *int, diags []Diagnostic) {
	if diags == nil {
		diags = []Diagnostic{}
	}
	s.sendNotification("textDocument/publishDiagnostics", PublishDiagnosticsParams{
		URI:         uri,
		Version:     version,
		Diagnostics: diags,
	})
}

// TestClientCheckDiagnosticsBeyondOpenDocLimitKeepsEveryVerdict covers a language server (Apple clangd) that
// clears the diagnostics of a document the client just closed because of LRU eviction. Checking more files than
// the open document limit must neither wait on evicted documents nor read their close-clear as a clean verdict.
func TestClientCheckDiagnosticsBeyondOpenDocLimitKeepsEveryVerdict(t *testing.T) {
	ws := t.TempDir()
	const fileCount = 12
	files := make([]string, 0, fileCount)
	for i := range fileCount {
		content := fmt.Sprintf("ok %d\n", i)
		if i == 0 {
			content = "BAD first file\n"
		}
		files = append(files, writeTempFile(t, ws, fmt.Sprintf("f%02d.c", i), content))
	}

	cfg := config.Default()
	cfg.MaxOpenDocs = 4
	cfg.PushDebounce = 5 * time.Millisecond

	client, _ := startFakeLSP(t, func(s *fakeLSPServer) {
		s.onDidOpen = func(p DidOpenTextDocumentParams, srv *fakeLSPServer) {
			ver := p.TextDocument.Version
			var diags []Diagnostic
			if strings.HasPrefix(p.TextDocument.Text, "BAD") {
				diags = errorFor("undeclared identifier")
			}
			publishFor(srv, p.TextDocument.URI, &ver, diags)
		}
		s.onDidClose = func(p DidCloseTextDocumentParams, srv *fakeLSPServer) {
			publishFor(srv, p.TextDocument.URI, nil, nil)
		}
	}, ClientOptions{
		Workspace:  ws,
		Language:   "c",
		ServerName: "fake-clangd",
		Settle:     SettlePush,
		Config:     cfg,
	})

	out, err := client.CheckDiagnostics(t.Context(), files, 3*time.Second)
	if err != nil {
		t.Fatalf("CheckDiagnostics: %v", err)
	}
	if out.Status != StatusFound || len(out.Diagnostics) != 1 {
		t.Fatalf("checking %d files with MaxOpenDocs=4 returned %+v, want exactly the error of the first file", fileCount, out)
	}
	if got := out.Diagnostics[0].File; got != files[0] {
		t.Fatalf("diagnostic file = %q, want %q", got, files[0])
	}
}

func TestClientIgnoresPublishDiagnosticsForDocumentsThatAreNotOpen(t *testing.T) {
	ws := t.TempDir()
	open := writeTempFile(t, ws, "open.c", "ok\n")
	closedURI := PathToURI(ws + "/never_opened.c")

	client, srv := startFakeLSP(t, nil, ClientOptions{
		Workspace: ws, Language: "c", ServerName: "fake-clangd", Settle: SettlePush, Config: config.Default(),
	})
	if _, _, _, _, err := client.SyncDocument(t.Context(), open); err != nil {
		t.Fatalf("SyncDocument: %v", err)
	}
	publishFor(srv, closedURI, nil, nil)
	publishFor(srv, PathToURI(open), nil, errorFor("on the open document"))

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		client.mu.Lock()
		entry, ok := client.pushState[PathToURI(open)]
		got := ok && !entry.stale
		client.mu.Unlock()
		if got {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	client.mu.Lock()
	defer client.mu.Unlock()
	if _, tracked := client.pushState[closedURI]; tracked {
		t.Fatal("publishDiagnostics for a document that is not open must be ignored")
	}
	if _, tracked := client.pushState[PathToURI(open)]; !tracked {
		t.Fatal("publishDiagnostics for the open document was not recorded")
	}
}

func TestClientReconcileOpenDocsClosesDeletedFileAndResyncsEditedFile(t *testing.T) {
	ws := t.TempDir()
	deleted := writeTempFile(t, ws, "deleted.go", "package p\nfunc Helper() {}\n")
	edited := writeTempFile(t, ws, "edited.go", "package p\nvar a = 1\n")
	untouched := writeTempFile(t, ws, "untouched.go", "package p\nvar u = 1\n")

	client, srv := startFakeLSP(t, nil, ClientOptions{
		Workspace: ws, Language: "go", ServerName: "fake-gopls", Settle: SettlePush, Config: config.Default(),
	})
	ctx := t.Context()
	for _, f := range []string{deleted, edited, untouched} {
		if _, _, _, _, err := client.SyncDocument(ctx, f); err != nil {
			t.Fatalf("SyncDocument(%s): %v", f, err)
		}
	}

	if err := os.Remove(deleted); err != nil {
		t.Fatal(err)
	}
	editedText := "package p\nvar a = 22222\n"
	writeTempFile(t, ws, "edited.go", editedText)

	res, err := client.ReconcileOpenDocs(ctx)
	if err != nil {
		t.Fatalf("ReconcileOpenDocs: %v", err)
	}
	if !slices.Equal(res.Deleted, []string{deleted}) || !slices.Equal(res.Changed, []string{edited}) {
		t.Fatalf("ReconcileOpenDocs = %+v, want deleted %q and changed %q", res, deleted, edited)
	}
	if client.OpenDocCount() != 2 {
		t.Fatalf("OpenDocCount() = %d after the deleted file was reconciled, want 2", client.OpenDocCount())
	}

	waitFor(t, "server to see the deletion", func() bool {
		srv.mu.Lock()
		defer srv.mu.Unlock()
		return slices.Contains(srv.closedURIs, PathToURI(deleted)) &&
			slices.Contains(srv.watchedEvents, FileEvent{URI: PathToURI(deleted), Type: FileChangeTypeDeleted}) &&
			srv.opened[PathToURI(edited)].Text == editedText
	})

	again, err := client.ReconcileOpenDocs(ctx)
	if err != nil || again.Any() {
		t.Fatalf("second ReconcileOpenDocs = (%+v, %v), want no drift", again, err)
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func definesHelper(text string) bool {
	return strings.Contains(text, "func Helper") || strings.Contains(text, "def Helper")
}

// symbolAwareDiagnostics reports "undefined: Helper" for every open document that calls Helper() while no open
// document defines it, the way a type checker resolves symbols through the buffers the client keeps open.
func symbolAwareDiagnostics(s *fakeLSPServer, uri string) []Diagnostic {
	s.mu.Lock()
	defer s.mu.Unlock()
	doc, ok := s.opened[uri]
	if !ok || !strings.Contains(doc.Text, "Helper()") || definesHelper(doc.Text) {
		return nil
	}
	for _, other := range s.opened {
		if definesHelper(other.Text) {
			return nil
		}
	}
	return errorFor("undefined: Helper")
}

func TestClientDeletedFileIsNotKeptAliveByAPhantomBuffer(t *testing.T) {
	for _, settle := range []SettleStrategy{SettleGoplsBarrier, SettlePush} {
		t.Run(string(settle), func(t *testing.T) {
			ws := t.TempDir()
			helper := writeTempFile(t, ws, "helper.go", "package main\nfunc Helper() int { return 42 }\n")
			mainFile := writeTempFile(t, ws, "main.go", "package main\nfunc main() { _ = Helper() }\n")

			cfg := config.Default()
			cfg.PushDebounce = 5 * time.Millisecond
			client, _ := startFakeLSP(t, func(s *fakeLSPServer) {
				s.serverCaps = ServerCapabilities{ExecuteCommandProvider: &ExecuteCommandOptions{Commands: []string{"gopls.diagnose_files"}}}
				publish := func(uri string) {
					s.mu.Lock()
					ver := s.versions[uri]
					s.mu.Unlock()
					publishFor(s, uri, &ver, symbolAwareDiagnostics(s, uri))
				}
				s.onDidOpen = func(p DidOpenTextDocumentParams, srv *fakeLSPServer) { publish(p.TextDocument.URI) }
				s.onDidChange = func(p DidChangeTextDocumentParams, srv *fakeLSPServer) { publish(p.TextDocument.URI) }
				s.onExecuteCommand = func(p ExecuteCommandParams, srv *fakeLSPServer) (any, *RPCError, time.Duration) {
					args, _ := p.Arguments[0].(map[string]any)
					uris, _ := args["Files"].([]any)
					for _, u := range uris {
						publish(fmt.Sprint(u))
					}
					return nil, nil, 0
				}
			}, ClientOptions{Workspace: ws, Language: "go", ServerName: "fake-gopls", Settle: settle, Config: cfg})

			ctx := t.Context()
			out, err := client.CheckDiagnostics(ctx, []string{helper, mainFile}, 2*time.Second)
			if err != nil || out.Status != StatusClean {
				t.Fatalf("initial check = (%+v, %v), want clean", out, err)
			}

			if err := os.Remove(helper); err != nil {
				t.Fatal(err)
			}
			writeTempFile(t, ws, "main.go", "package main\nfunc main() { v := Helper(); _ = v }\n")

			out, err = client.CheckDiagnostics(ctx, []string{mainFile}, 2*time.Second)
			if err != nil {
				t.Fatalf("CheckDiagnostics: %v", err)
			}
			if out.Status != StatusFound || len(out.Diagnostics) != 1 || out.Diagnostics[0].Message != "undefined: Helper" {
				t.Fatalf("after deleting helper.go the check returned %+v, want undefined: Helper", out)
			}
		})
	}
}

func TestClientExternallyEditedDependencyInvalidatesCachedVerdict(t *testing.T) {
	ws := t.TempDir()
	helper := writeTempFile(t, ws, "helper.py", "def Helper(): ...\n")
	user := writeTempFile(t, ws, "user.py", "x = Helper()\n")

	cfg := config.Default()
	cfg.PushDebounce = 5 * time.Millisecond
	client, _ := startFakeLSP(t, func(s *fakeLSPServer) {
		// Like a push server that does not re-analyse unchanged dependents on its own: a verdict is only
		// published for a document when it is opened or changed.
		publish := func(uri string) {
			s.mu.Lock()
			ver := s.versions[uri]
			s.mu.Unlock()
			publishFor(s, uri, &ver, symbolAwareDiagnostics(s, uri))
		}
		s.onDidOpen = func(p DidOpenTextDocumentParams, srv *fakeLSPServer) { publish(p.TextDocument.URI) }
		s.onDidChange = func(p DidChangeTextDocumentParams, srv *fakeLSPServer) { publish(p.TextDocument.URI) }
	}, ClientOptions{Workspace: ws, Language: "python", ServerName: "fake-pyright", Settle: SettlePush, Config: cfg})

	ctx := t.Context()
	out, err := client.CheckDiagnostics(ctx, []string{helper, user}, 2*time.Second)
	if err != nil || out.Status != StatusClean {
		t.Fatalf("initial check = (%+v, %v), want clean", out, err)
	}

	// An editor, formatter or shell command rewrites the dependency behind the client's back.
	writeTempFile(t, ws, "helper.py", "def Other(): ...\n")

	out, err = client.CheckDiagnostics(ctx, []string{user}, 2*time.Second)
	if err != nil {
		t.Fatalf("CheckDiagnostics: %v", err)
	}
	if out.Status != StatusFound || len(out.Diagnostics) != 1 {
		t.Fatalf("after the dependency was edited externally the check returned %+v, want undefined: Helper", out)
	}
}

func TestClientGoplsBarrierNeverReportsCleanWhenServerCrashesOrPublishesLate(t *testing.T) {
	newClient := func(t *testing.T, behave func(srv *fakeLSPServer, uri string)) (*Client, string) {
		t.Helper()
		ws := t.TempDir()
		file := writeTempFile(t, ws, "main.go", "package main\nfunc main() { broken }\n")
		client, _ := startFakeLSP(t, func(s *fakeLSPServer) {
			s.serverCaps = ServerCapabilities{ExecuteCommandProvider: &ExecuteCommandOptions{Commands: []string{"gopls.diagnose_files"}}}
			s.onExecuteCommand = func(p ExecuteCommandParams, srv *fakeLSPServer) (any, *RPCError, time.Duration) {
				behave(srv, PathToURI(file))
				return nil, nil, 0
			}
		}, ClientOptions{Workspace: ws, Language: "go", ServerName: "gopls", Settle: SettleGoplsBarrier, Config: config.Default()})
		return client, file
	}

	t.Run("publish later than the old 200ms grace window is still reported", func(t *testing.T) {
		client, file := newClient(t, func(srv *fakeLSPServer, uri string) {
			go func() {
				time.Sleep(350 * time.Millisecond)
				ver := 1
				publishFor(srv, uri, &ver, errorFor("DROPPED FATAL ERROR"))
			}()
		})
		out, err := client.CheckDiagnostics(t.Context(), []string{file}, 5*time.Second)
		if err != nil {
			t.Fatalf("CheckDiagnostics: %v", err)
		}
		if out.Status != StatusFound || len(out.Diagnostics) != 1 {
			t.Fatalf("slow publish returned %+v, want the published error", out)
		}
	})

	t.Run("crash after the command answers is unknown", func(t *testing.T) {
		client, file := newClient(t, func(srv *fakeLSPServer, uri string) {
			go func() {
				time.Sleep(20 * time.Millisecond)
				_ = srv.w.Close()
			}()
		})
		out, err := client.CheckDiagnostics(t.Context(), []string{file}, 5*time.Second)
		if err != nil {
			t.Fatalf("CheckDiagnostics: %v", err)
		}
		if out.Status != StatusUnknown || !strings.Contains(out.Reason, "connection closed") {
			t.Fatalf("crashed server returned %+v, want unknown with a closed-connection reason", out)
		}
	})

	t.Run("a server that never publishes is unknown after the settle timeout", func(t *testing.T) {
		client, file := newClient(t, func(*fakeLSPServer, string) {})
		out, err := client.CheckDiagnostics(t.Context(), []string{file}, 300*time.Millisecond)
		if err != nil {
			t.Fatalf("CheckDiagnostics: %v", err)
		}
		if out.Status != StatusUnknown || !strings.Contains(out.Reason, "main.go") {
			t.Fatalf("silent server returned %+v, want unknown naming main.go", out)
		}
	})
}

// quietCleanServer models typescript-language-server 6.x: opening a document publishes its diagnostics, closing
// one clears them with an empty notification, and an edit that leaves a clean file clean publishes nothing at
// all. Like the real server it never sets a document version on what it publishes when versioned is false.
func quietCleanServer(versioned bool) func(*fakeLSPServer) {
	return func(s *fakeLSPServer) { quietCleanBehaviour(s, versioned) }
}

func quietCleanBehaviour(s *fakeLSPServer, versioned bool) {
	var mu sync.Mutex
	last := map[string]int{}
	versionOf := func(v int) *int {
		if !versioned {
			return nil
		}
		return &v
	}
	s.onDidOpen = func(p DidOpenTextDocumentParams, srv *fakeLSPServer) {
		ver := versionOf(p.TextDocument.Version)
		var diags []Diagnostic
		if strings.Contains(p.TextDocument.Text, "BAD") {
			diags = errorFor("type error")
		}
		mu.Lock()
		last[p.TextDocument.URI] = len(diags)
		mu.Unlock()
		// The analysis result arrives after the close notification cleared the diagnostics.
		time.Sleep(40 * time.Millisecond)
		publishFor(srv, p.TextDocument.URI, ver, diags)
	}
	s.onDidClose = func(p DidCloseTextDocumentParams, srv *fakeLSPServer) {
		publishFor(srv, p.TextDocument.URI, nil, nil)
	}
	s.onDidChange = func(p DidChangeTextDocumentParams, srv *fakeLSPServer) {
		text := p.ContentChanges[len(p.ContentChanges)-1].Text
		n := 0
		if strings.Contains(text, "BAD") {
			n = 1
		}
		mu.Lock()
		prev := last[p.TextDocument.URI]
		last[p.TextDocument.URI] = n
		mu.Unlock()
		if prev == 0 && n == 0 {
			return
		}
		var diags []Diagnostic
		if n > 0 {
			diags = errorFor("type error")
		}
		publishFor(srv, p.TextDocument.URI, versionOf(p.TextDocument.Version), diags)
	}
}

func TestClientReopenOnChangeSettlesCleanToCleanEdits(t *testing.T) {
	for _, versioned := range []bool{false, true} {
		name := "unversioned publishes"
		if versioned {
			name = "versioned publishes"
		}
		t.Run(name, func(t *testing.T) { testReopenOnChangeSettlesCleanToCleanEdits(t, versioned) })
	}
}

func testReopenOnChangeSettlesCleanToCleanEdits(t *testing.T, versioned bool) {
	ws := t.TempDir()
	file := writeTempFile(t, ws, "a.ts", "export const a = 1;\n")
	cfg := config.Default()
	cfg.PushDebounce = 5 * time.Millisecond

	client, _ := startFakeLSP(t, quietCleanServer(versioned), ClientOptions{
		Workspace: ws, Language: "typescript", ServerName: "typescript-language-server", Settle: SettlePush,
		Config: cfg, ReopenOnChange: true,
	})
	ctx := t.Context()
	out, err := client.CheckDiagnostics(ctx, []string{file}, time.Second)
	if err != nil || out.Status != StatusClean {
		t.Fatalf("first check = (%+v, %v), want clean", out, err)
	}

	writeTempFile(t, ws, "a.ts", "export const a = 2;\n")
	start := time.Now()
	out, err = client.CheckDiagnostics(ctx, []string{file}, time.Second)
	if err != nil || out.Status != StatusClean {
		t.Fatalf("clean-to-clean edit = (%+v, %v), want clean without a settle timeout", out, err)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("clean-to-clean edit took %s, want well under the settle timeout", elapsed)
	}

	writeTempFile(t, ws, "a.ts", "export const a: number = BAD;\n")
	out, err = client.CheckDiagnostics(ctx, []string{file}, time.Second)
	if err != nil || out.Status != StatusFound || len(out.Diagnostics) != 1 {
		t.Fatalf("clean-to-broken edit = (%+v, %v), want the type error and never a clean from the close notification", out, err)
	}
}

func TestClientWithoutReopenOnChangeStaysUnknownWhenServerStaysSilent(t *testing.T) {
	ws := t.TempDir()
	file := writeTempFile(t, ws, "a.ts", "export const a = 1;\n")
	cfg := config.Default()
	cfg.PushDebounce = 5 * time.Millisecond
	client, _ := startFakeLSP(t, quietCleanServer(false), ClientOptions{
		Workspace: ws, Language: "typescript", ServerName: "typescript-language-server", Settle: SettlePush, Config: cfg,
	})
	ctx := t.Context()
	if out, err := client.CheckDiagnostics(ctx, []string{file}, time.Second); err != nil || out.Status != StatusClean {
		t.Fatalf("first check = (%+v, %v), want clean", out, err)
	}
	writeTempFile(t, ws, "a.ts", "export const a = 2;\n")
	out, err := client.CheckDiagnostics(ctx, []string{file}, 150*time.Millisecond)
	if err != nil || out.Status != StatusUnknown {
		t.Fatalf("silent server returned (%+v, %v); a clean verdict must never be guessed", out, err)
	}
}

func TestWithStartupStderrKeepsServerOutputInErrorMessage(t *testing.T) {
	base := ferr.New(ferr.CodeLSPProtocol, "lsp initialize failed")
	err := withStartupStderr(base, "error: Unknown binary 'rust-analyzer' in official toolchain\x1b[0m\x00\nhelp: run `rustup component add rust-analyzer`\n")
	var fe *ferr.Error
	if !ferrAs(err, &fe) {
		t.Fatalf("error %v is not a ferr.Error", err)
	}
	want := "lsp initialize failed: error: Unknown binary 'rust-analyzer' in official toolchain [0m help: run `rustup component add rust-analyzer`"
	if fe.Message != want {
		t.Fatalf("message = %q, want %q", fe.Message, want)
	}
	if fe.Code != ferr.CodeLSPProtocol {
		t.Fatalf("code = %q, want %q", fe.Code, ferr.CodeLSPProtocol)
	}
	if got := withStartupStderr(base, "  \n"); got != base {
		t.Fatalf("blank stderr must return the original error, got %v", got)
	}
	long := withStartupStderr(base, strings.Repeat("é", 600))
	var longFE *ferr.Error
	if !ferrAs(long, &longFE) || len(longFE.Message) > 300 {
		t.Fatalf("stderr tail is not bounded: %d bytes", len(longFE.Message))
	}
}

func ferrAs(err error, target **ferr.Error) bool {
	fe, ok := err.(*ferr.Error)
	if ok {
		*target = fe
	}
	return ok
}

func TestClientNavigationDoesNotResolveThroughDeletedBuffers(t *testing.T) {
	ws := t.TempDir()
	keep := writeTempFile(t, ws, "keep.go", "package p\nvar a = 1\n")
	gone := writeTempFile(t, ws, "gone.go", "package p\nvar b = 2\n")
	client, srv := startFakeLSP(t, nil, ClientOptions{
		Workspace: ws, Language: "go", ServerName: "fake-gopls", Settle: SettlePush, Config: config.Default(),
	})
	ctx := t.Context()
	for _, f := range []string{keep, gone} {
		if _, _, _, _, err := client.SyncDocument(ctx, f); err != nil {
			t.Fatalf("SyncDocument(%s): %v", f, err)
		}
	}
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Definition(ctx, keep, Position{Line: 1, Character: 4}); err != nil {
		t.Fatalf("Definition: %v", err)
	}
	waitFor(t, "the deleted buffer to be closed on the server", func() bool {
		srv.mu.Lock()
		defer srv.mu.Unlock()
		return slices.Contains(srv.closedURIs, PathToURI(gone))
	})
	if client.OpenDocCount() != 1 {
		t.Fatalf("OpenDocCount() = %d, want 1 after the deleted buffer was dropped", client.OpenDocCount())
	}
}
