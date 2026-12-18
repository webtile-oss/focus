package lsp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/webtile-oss/focus/internal/brand"
	"github.com/webtile-oss/focus/internal/config"
	"github.com/webtile-oss/focus/internal/diskpath"
	"github.com/webtile-oss/focus/internal/ferr"
)

// DiagnosticStatus is the 3-state settle honesty verdict matching engine.DiagnosticStatus.
// A timed-out, indexing, or silent push-only server always reports StatusUnknown, never StatusClean.
type DiagnosticStatus string

const (
	// StatusFound means at least one diagnostic was reported.
	StatusFound DiagnosticStatus = "found"
	// StatusClean means the language server affirmatively settled with zero diagnostics.
	StatusClean DiagnosticStatus = "clean"
	// StatusUnknown means the server timed out, failed, was still indexing, or gave no affirmative empty settle.
	StatusUnknown DiagnosticStatus = "unknown"

	maxSyncFileBytes int64 = 2 << 20 // 2 MiB upper bound on one synced document.
)

var errSyncFileTooLarge = errors.New("file exceeds maximum sync size")

// FileDiagnostic is one diagnostic normalized to 1-based line and rune-column coordinates.
type FileDiagnostic struct {
	File        string
	URI         string
	Line        int
	Column      int
	EndLine     int
	EndColumn   int
	Severity    string
	Code        string
	Source      string
	Message     string
	ContextLine string
	Raw         Diagnostic
}

// DiagnosticsOutcome is the settled diagnostics verdict returned by Client.CheckDiagnostics.
type DiagnosticsOutcome struct {
	Status       DiagnosticStatus
	SettleMethod string
	Server       string
	Language     string
	Duration     time.Duration
	Reason       string
	Diagnostics  []FileDiagnostic
}

// ClientOptions configures a Client created via NewClientFromStreams.
type ClientOptions struct {
	Workspace     string
	Language      string
	ServerName    string
	Settle        SettleStrategy
	InitOptions   map[string]any
	Config        config.Config
	ClientName    string
	ClientVersion string
	// ReopenOnChange makes the client send didClose followed by didOpen instead of didChange when an open
	// document's content changes. Servers that suppress an unchanged empty publishDiagnostics (a clean file
	// edited into another clean file) only report a fresh verdict for a newly opened document.
	ReopenOnChange bool
}

type openDoc struct {
	uri        string
	path       string
	languageID string
	version    int
	modTime    time.Time
	size       int64
	hash       [32]byte
	text       string
	lastUsed   time.Time
	accessSeq  uint64
	changedAt  time.Time
	// dropClear is set after the client closed and reopened the document. Closing a document makes servers
	// clear its diagnostics with an empty notification, which is not a verdict for the reopened document. The
	// next publish without a document version is that clear and is ignored; a publish that carries a version at
	// least as new as the reopened document is a real result and ends the wait. Servers that never send the
	// clear only ever make a check time out as unknown, never clean.
	dropClear bool
}

type pushDiagEntry struct {
	diagnostics []Diagnostic
	version     *int
	receivedAt  time.Time
	stale       bool
}

type pullDiagEntry struct {
	resultID string
	items    []Diagnostic
}

type syncedFile struct {
	path    string
	uri     string
	version int
	text    string
	changed bool
}

// Client manages one live LSP 3.17 session (either a spawned language server process or
// an injected io.ReadWriteCloser stream).
type Client struct {
	conn       *Conn
	workspace  string
	language   string
	serverName string
	settle     SettleStrategy
	cfg        config.Config
	caps       ServerCapabilities
	proc       *managedProcess

	reopenOnChange bool

	syncMu       sync.Mutex
	shutdownOnce sync.Once

	mu              sync.Mutex
	openDocs        map[string]*openDoc
	pushState       map[string]*pushDiagEntry
	pullCache       map[string]pullDiagEntry
	progress        map[string]WorkDoneProgressValue
	lastProgressEnd time.Time
	lastActivity    time.Time
	accessSeq       uint64
	notifyCh        chan struct{}
}

// StartClient spawns resolved as a child language server process for workspace (stripping
// WEBTILE_* variables from its environment), completes the LSP initialize handshake, and
// returns a live Client.
func StartClient(ctx context.Context, resolved ResolvedServer, workspace string, cfg config.Config) (*Client, error) {
	if resolved.Binary == "" {
		return nil, ferr.New(ferr.CodeServerUnavailable, "resolved language server binary path is empty")
	}
	absWorkspace := workspace
	if absWorkspace != "" {
		if abs, err := filepath.Abs(absWorkspace); err == nil {
			absWorkspace = diskpath.TrueCase(filepath.Clean(abs))
		}
	}

	//nolint:gosec,noctx // G204: resolved.Binary is validated by trust-gated ResolveBinary; long-lived LSP child intentionally outlives startup ctx.
	cmd := exec.Command(resolved.Binary, resolved.Args...)
	if absWorkspace != "" {
		dir, err := diskpath.ProcessDir(absWorkspace)
		if err != nil {
			return nil, ferr.Wrap(ferr.CodeServerUnavailable, fmt.Sprintf("cannot start %s in %s", resolved.Name, absWorkspace), err)
		}
		cmd.Dir = dir
	}
	cmd.Env = WithToolchainPath(CleanChildEnvFor(resolved.Name, os.Environ()))
	cmd.WaitDelay = 2 * time.Second
	configureChildProcess(cmd)

	stderrBuf := newRingBuffer(8192)
	cmd.Stderr = stderrBuf

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, ferr.Wrap(ferr.CodeServerUnavailable, "create lsp stdin pipe", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, ferr.Wrap(ferr.CodeServerUnavailable, "create lsp stdout pipe", err)
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, ferr.Wrap(ferr.CodeServerUnavailable, fmt.Sprintf("start %s", resolved.Name), err)
	}
	attachChildProcess(cmd)

	proc := newManagedProcess(cmd, stdin, stdout, stderrBuf)
	client, err := NewClientFromStreams(ctx, proc, ClientOptions{
		Workspace:   absWorkspace,
		Language:    resolved.Language,
		ServerName:  resolved.Name,
		Settle:      resolved.Settle,
		InitOptions: resolved.InitOptions,
		Config:      cfg,

		ReopenOnChange: resolved.ReopenOnChange,
	})
	if err != nil {
		_ = proc.Kill()
		return nil, withStartupStderr(err, stderrBuf.String())
	}
	client.proc = proc
	return client, nil
}

// NewClientFromStreams attaches a Client to an arbitrary io.ReadWriteCloser (such as an
// in-memory pipe pair in tests) and performs the LSP initialize/initialized handshake.
func NewClientFromStreams(ctx context.Context, rwc io.ReadWriteCloser, opts ClientOptions) (*Client, error) {
	if rwc == nil {
		return nil, ferr.New(ferr.CodeInvalidRequest, "lsp stream is nil")
	}

	cfg := normalizeClientConfig(opts.Config)
	settle := opts.Settle
	if settle == "" {
		settle = SettlePush
	}
	clientName := opts.ClientName
	if clientName == "" {
		clientName = brand.BinaryName
	}

	workspace := opts.Workspace
	if workspace != "" {
		if abs, err := filepath.Abs(workspace); err == nil {
			workspace = diskpath.TrueCase(filepath.Clean(abs))
		}
	}

	now := time.Now()
	c := &Client{
		workspace:      workspace,
		language:       opts.Language,
		serverName:     opts.ServerName,
		settle:         settle,
		cfg:            cfg,
		reopenOnChange: opts.ReopenOnChange,
		openDocs:       make(map[string]*openDoc),
		pushState:      make(map[string]*pushDiagEntry),
		pullCache:      make(map[string]pullDiagEntry),
		progress:       make(map[string]WorkDoneProgressValue),
		lastActivity:   now,
		notifyCh:       make(chan struct{}),
	}

	c.conn = NewConn(
		rwc,
		rwc,
		WithNotificationHandler(c.handleNotification),
		WithCloser(rwc.Close),
	)

	initCtx, cancel := withDefaultTimeout(ctx, cfg.RequestTimeout)
	defer cancel()

	var rootURI string
	var folders []WorkspaceFolder
	if workspace != "" {
		rootURI = PathToURI(workspace)
		folders = []WorkspaceFolder{{
			URI:  rootURI,
			Name: filepath.Base(workspace),
		}}
	}

	initParams := InitializeParams{
		ProcessID: os.Getpid(),
		ClientInfo: &ClientInfo{
			Name:    clientName,
			Version: opts.ClientVersion,
		},
		RootURI:               rootURI,
		WorkspaceFolders:      folders,
		Capabilities:          NewClientCapabilities(settle == SettlePull),
		InitializationOptions: opts.InitOptions,
	}

	var initResult InitializeResult
	if err := c.conn.Call(initCtx, "initialize", initParams, &initResult); err != nil {
		c.abortStartup(rwc)
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, ferr.Wrap(ferr.CodeTimeout, "lsp initialize timed out", err)
		}
		return nil, ferr.Wrap(ferr.CodeLSPProtocol, "lsp initialize failed", err)
	}

	if err := c.conn.NotifyContext(initCtx, "initialized", struct{}{}); err != nil {
		c.abortStartup(rwc)
		return nil, ferr.Wrap(ferr.CodeLSPProtocol, "lsp initialized notification failed", err)
	}

	c.caps = initResult.Capabilities
	if c.serverName == "" && initResult.ServerInfo != nil && initResult.ServerInfo.Name != "" {
		c.serverName = initResult.ServerInfo.Name
	}

	// Adapt settle strategy to actual server-advertised capabilities.
	switch c.settle {
	case SettlePull:
		if !c.caps.SupportsPullDiagnostics() {
			c.settle = SettlePush
		}
	case SettleGoplsBarrier:
		if !c.caps.SupportsCommand("gopls.diagnose_files") {
			c.settle = SettlePush
		}
	}

	c.touchActivity()
	return c, nil
}

// SyncDocument stats and reads filePath from disk and ensures the language server has the
// exact current disk contents via textDocument/didOpen or full-text textDocument/didChange.
// When MaxOpenDocs is reached, the least-recently-used open document is evicted with didClose.
func (c *Client) SyncDocument(ctx context.Context, filePath string) (uri string, version int, text string, changed bool, err error) {
	if err := ctx.Err(); err != nil {
		return "", 0, "", false, err
	}
	absPath, err := c.resolveFilePath(filePath)
	if err != nil {
		return "", 0, "", false, ferr.Wrap(ferr.CodeInvalidRequest, "resolve file path", err)
	}
	uri = PathToURI(absPath)

	c.syncMu.Lock()
	defer c.syncMu.Unlock()

	if err := ctx.Err(); err != nil {
		return "", 0, "", false, err
	}

	info, data, err := readSyncFile(absPath, filePath)
	if err != nil {
		return "", 0, "", false, err
	}
	sum := sha256.Sum256(data)

	now := time.Now()
	c.mu.Lock()
	c.lastActivity = now
	c.accessSeq++
	seq := c.accessSeq

	if doc, ok := c.openDocs[uri]; ok {
		doc.lastUsed = now
		doc.accessSeq = seq
		if doc.hash == sum && doc.size == info.Size() {
			// Identical bytes (including a bare mtime touch): the server already has this content.
			doc.modTime = info.ModTime()
			ver := doc.version
			txt := doc.text
			c.mu.Unlock()
			return uri, ver, txt, false, nil
		}

		prev := *doc
		newVersion := doc.version + 1
		newText := string(data)
		doc.version = newVersion
		doc.modTime = info.ModTime()
		doc.size = info.Size()
		doc.hash = sum
		doc.text = newText
		doc.changedAt = now
		doc.dropClear = c.reopenOnChange
		c.markPushStaleLocked(uri)
		langID := doc.languageID
		c.mu.Unlock()

		var notifyErr error
		if c.reopenOnChange {
			notifyErr = c.notifyReopen(ctx, uri, langID, newVersion, newText)
		} else {
			notifyErr = c.conn.NotifyContext(ctx, "textDocument/didChange", DidChangeTextDocumentParams{
				TextDocument: VersionedTextDocumentIdentifier{
					URI:     uri,
					Version: newVersion,
				},
				ContentChanges: []TextDocumentContentChangeEvent{{Text: newText}},
			})
		}
		if notifyErr != nil {
			c.mu.Lock()
			*doc = prev
			c.mu.Unlock()
			return "", 0, "", false, ferr.Wrap(ferr.CodeLSPProtocol, "send didChange", notifyErr)
		}
		return uri, newVersion, newText, true, nil
	}

	evictedURIs := c.evictLRULocked(c.cfg.MaxOpenDocs - 1)
	langID := LanguageIDForFile(absPath)
	if langID == "plaintext" && c.language != "" {
		langID = c.language
	}
	newText := string(data)
	doc := &openDoc{
		uri:        uri,
		path:       absPath,
		languageID: langID,
		version:    1,
		modTime:    info.ModTime(),
		size:       info.Size(),
		hash:       sum,
		text:       newText,
		lastUsed:   now,
		accessSeq:  seq,
		changedAt:  now,
	}
	c.openDocs[uri] = doc
	c.markPushStaleLocked(uri)
	c.mu.Unlock()

	for _, evURI := range evictedURIs {
		_ = c.conn.NotifyContext(ctx, "textDocument/didClose", DidCloseTextDocumentParams{
			TextDocument: TextDocumentIdentifier{URI: evURI},
		})
	}

	notifyErr := c.conn.NotifyContext(ctx, "textDocument/didOpen", DidOpenTextDocumentParams{
		TextDocument: TextDocumentItem{
			URI:        uri,
			LanguageID: langID,
			Version:    1,
			Text:       newText,
		},
	})
	if notifyErr != nil {
		c.mu.Lock()
		delete(c.openDocs, uri)
		c.mu.Unlock()
		return "", 0, "", false, ferr.Wrap(ferr.CodeLSPProtocol, "send didOpen", notifyErr)
	}
	return uri, 1, newText, true, nil
}

// notifyReopen closes and reopens a document at version, forcing the server to analyse it afresh and publish
// a new verdict even when its diagnostics did not change.
func (c *Client) notifyReopen(ctx context.Context, uri, languageID string, version int, text string) error {
	if err := c.conn.NotifyContext(ctx, "textDocument/didClose", DidCloseTextDocumentParams{
		TextDocument: TextDocumentIdentifier{URI: uri},
	}); err != nil {
		return err
	}
	return c.conn.NotifyContext(ctx, "textDocument/didOpen", DidOpenTextDocumentParams{
		TextDocument: TextDocumentItem{
			URI:        uri,
			LanguageID: languageID,
			Version:    version,
			Text:       text,
		},
	})
}

// reopenDocument discards what the server published for an open, unchanged document and makes it analyse the
// document again. It returns the new document version, or 0 when the document is no longer open.
func (c *Client) reopenDocument(ctx context.Context, uri string) (int, error) {
	c.syncMu.Lock()
	defer c.syncMu.Unlock()

	c.mu.Lock()
	doc, ok := c.openDocs[uri]
	if !ok {
		c.mu.Unlock()
		return 0, nil
	}
	doc.version++
	doc.dropClear = true
	version, text, langID := doc.version, doc.text, doc.languageID
	delete(c.pullCache, uri)
	c.markPushStaleLocked(uri)
	c.mu.Unlock()

	if err := c.notifyReopen(ctx, uri, langID, version, text); err != nil {
		return 0, ferr.Wrap(ferr.CodeLSPProtocol, "reopen document", err)
	}
	return version, nil
}

// ReconcileResult lists the open documents that no longer matched their file on disk.
type ReconcileResult struct {
	// Changed holds absolute paths of documents whose file was edited outside this client and was re-synced.
	Changed []string
	// Deleted holds absolute paths of documents whose file no longer exists and were closed.
	Deleted []string
}

// Any reports whether at least one open document had drifted from disk.
func (r ReconcileResult) Any() bool {
	return len(r.Changed) > 0 || len(r.Deleted) > 0
}

// ReconcileOpenDocs compares every open document with the file on disk. A deleted file is closed and reported
// to the server as deleted so it stops resolving through a phantom buffer; a file edited outside this client is
// re-synced. It is cheap (one stat per open document) and is called before every diagnostics verdict.
func (c *Client) ReconcileOpenDocs(ctx context.Context) (ReconcileResult, error) {
	type openSnapshot struct {
		uri, path string
		modTime   time.Time
		size      int64
	}
	c.mu.Lock()
	docs := make([]openSnapshot, 0, len(c.openDocs))
	for _, d := range c.openDocs {
		docs = append(docs, openSnapshot{uri: d.uri, path: d.path, modTime: d.modTime, size: d.size})
	}
	c.mu.Unlock()
	slices.SortFunc(docs, func(a, b openSnapshot) int { return strings.Compare(a.path, b.path) })

	var res ReconcileResult
	for _, d := range docs {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		info, err := os.Stat(d.path)
		switch {
		case err == nil && info.Mode().IsRegular():
			if info.Size() == d.size && info.ModTime().Equal(d.modTime) {
				continue
			}
			_, _, _, changed, syncErr := c.SyncDocument(ctx, d.path)
			if syncErr != nil {
				if code, ok := ferr.CodeOf(syncErr); ok && code == ferr.CodeNotFound {
					c.closeDeletedDocument(ctx, d.uri)
					res.Deleted = append(res.Deleted, d.path)
					continue
				}
				if err := ctx.Err(); err != nil {
					return res, err
				}
				continue
			}
			if changed {
				res.Changed = append(res.Changed, d.path)
			}
		case err == nil, errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ENOTDIR):
			c.closeDeletedDocument(ctx, d.uri)
			res.Deleted = append(res.Deleted, d.path)
		default:
			// Unreadable for another reason (permissions, I/O): keep the buffer; the verdict for the
			// document itself reports the failure when it is requested.
		}
	}
	return res, nil
}

// closeDeletedDocument forgets an open document whose file is gone and tells the server the file was deleted.
func (c *Client) closeDeletedDocument(ctx context.Context, uri string) {
	c.syncMu.Lock()
	defer c.syncMu.Unlock()

	c.mu.Lock()
	if _, ok := c.openDocs[uri]; !ok {
		c.mu.Unlock()
		return
	}
	delete(c.openDocs, uri)
	delete(c.pullCache, uri)
	delete(c.pushState, uri)
	c.mu.Unlock()

	_ = c.conn.NotifyContext(ctx, "textDocument/didClose", DidCloseTextDocumentParams{
		TextDocument: TextDocumentIdentifier{URI: uri},
	})
	_ = c.conn.NotifyContext(ctx, "workspace/didChangeWatchedFiles", DidChangeWatchedFilesParams{
		Changes: []FileEvent{{URI: uri, Type: FileChangeTypeDeleted}},
	})
}

func readSyncFile(absPath, displayPath string) (os.FileInfo, []byte, error) {
	info, err := os.Stat(absPath)
	if err != nil {
		return nil, nil, ferr.Wrap(ferr.CodeNotFound, fmt.Sprintf("stat %s", displayPath), err)
	}
	if info.IsDir() {
		return nil, nil, ferr.New(ferr.CodeInvalidRequest, fmt.Sprintf("path is a directory: %s", displayPath))
	}
	if !info.Mode().IsRegular() {
		return nil, nil, ferr.New(ferr.CodeInvalidRequest, fmt.Sprintf("path is not a regular file: %s", displayPath))
	}
	if info.Size() > maxSyncFileBytes {
		return nil, nil, ferr.New(ferr.CodeInvalidRequest, fmt.Sprintf("file %s exceeds maximum sync size of %d bytes", displayPath, maxSyncFileBytes))
	}

	//nolint:gosec // G304: reading caller-requested workspace source file with regular-file and size checks to sync with LSP.
	f, err := os.Open(absPath)
	if err != nil {
		return nil, nil, ferr.Wrap(ferr.CodeNotFound, fmt.Sprintf("open %s", displayPath), err)
	}
	defer func() {
		_ = f.Close()
	}()

	fInfo, err := f.Stat()
	if err != nil {
		return nil, nil, ferr.Wrap(ferr.CodeNotFound, fmt.Sprintf("stat %s", displayPath), err)
	}
	if !fInfo.Mode().IsRegular() {
		return nil, nil, ferr.New(ferr.CodeInvalidRequest, fmt.Sprintf("path is not a regular file: %s", displayPath))
	}
	if fInfo.Size() > maxSyncFileBytes {
		return nil, nil, ferr.New(ferr.CodeInvalidRequest, fmt.Sprintf("file %s exceeds maximum sync size of %d bytes", displayPath, maxSyncFileBytes))
	}

	data, err := readLimitedSync(f, fInfo.Size(), maxSyncFileBytes)
	if err != nil {
		if errors.Is(err, errSyncFileTooLarge) {
			return nil, nil, ferr.New(ferr.CodeInvalidRequest, fmt.Sprintf("file %s exceeds maximum sync size of %d bytes", displayPath, maxSyncFileBytes))
		}
		return nil, nil, ferr.Wrap(ferr.CodeNotFound, fmt.Sprintf("read %s", displayPath), err)
	}
	return fInfo, data, nil
}

func readLimitedSync(r io.Reader, sizeHint, maxBytes int64) ([]byte, error) {
	limit := maxBytes + 1
	initCap := min(max(sizeHint+1, 64), limit)
	data := make([]byte, 0, int(initCap))
	lr := io.LimitReader(r, limit)
	for {
		if len(data) == cap(data) {
			if int64(len(data)) >= limit {
				break
			}
			nextCap := min(int64(cap(data))*2, limit)
			grown := make([]byte, len(data), int(nextCap))
			copy(grown, data)
			data = grown
		}
		n, err := lr.Read(data[len(data):cap(data)])
		data = data[:len(data)+n]
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, err
		}
	}
	if int64(len(data)) > maxBytes {
		return nil, errSyncFileTooLarge
	}
	return data, nil
}

// CheckDiagnostics syncs filePaths from disk and settles diagnostics using the server's
// configured strategy (SettlePull, SettleGoplsBarrier, or SettlePush).
// Timeouts, active indexing, server errors, and silent push servers always yield StatusUnknown.
//
// Open documents are first reconciled with disk, so a file deleted or edited outside this client never keeps
// resolving through a stale buffer. Requests for many files are checked in batches of at most half the open
// document limit so a document is never evicted (closed) while its verdict is still being awaited.
func (c *Client) CheckDiagnostics(ctx context.Context, filePaths []string, timeout time.Duration) (DiagnosticsOutcome, error) {
	start := time.Now()
	c.touchActivity()

	if timeout <= 0 {
		timeout = c.cfg.SettleTimeout
	}
	checkCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if len(filePaths) == 0 {
		return DiagnosticsOutcome{
			Status:       StatusClean,
			SettleMethod: string(c.settle),
			Server:       c.serverName,
			Language:     c.language,
			Duration:     time.Since(start),
		}, nil
	}

	reconciled, err := c.ReconcileOpenDocs(checkCtx)
	if err != nil && ctx.Err() != nil {
		return DiagnosticsOutcome{}, ctx.Err()
	}

	paths := slices.Clone(filePaths)
	batchSize := max(1, c.cfg.MaxOpenDocs/2)
	merged := DiagnosticsOutcome{
		Status:       StatusClean,
		SettleMethod: string(c.settle),
		Server:       c.serverName,
		Language:     c.language,
	}
	var unknownReasons []string
	for from := 0; from < len(paths); from += batchSize {
		batch := paths[from:min(from+batchSize, len(paths))]
		out, err := c.checkBatch(checkCtx, batch, reconciled, start)
		if err != nil {
			return DiagnosticsOutcome{}, err
		}
		merged.Diagnostics = append(merged.Diagnostics, out.Diagnostics...)
		switch out.Status {
		case StatusUnknown:
			unknownReasons = append(unknownReasons, out.Reason)
		case StatusFound:
			if merged.Status == StatusClean {
				merged.Status = StatusFound
			}
		}
		if out.Status == StatusUnknown && ctx.Err() != nil {
			break
		}
	}
	if len(unknownReasons) > 0 {
		merged.Status = StatusUnknown
		merged.Reason = unknownReasons[0]
		if len(batchCount(len(paths), batchSize)) > 1 {
			merged.Reason = fmt.Sprintf("%d of %d file batches not verified: %s", len(unknownReasons), len(batchCount(len(paths), batchSize)), unknownReasons[0])
		}
	}
	merged.Duration = time.Since(start)
	return merged, nil
}

// batchCount returns one marker per batch needed to cover total items.
func batchCount(total, batchSize int) []struct{} {
	if total <= 0 || batchSize <= 0 {
		return nil
	}
	return make([]struct{}, (total+batchSize-1)/batchSize)
}

// checkBatch syncs one batch of files and settles their diagnostics. When open documents drifted from disk during
// this call (reconciled), requested documents that did not change themselves may still have a different verdict
// now, so they are analysed again instead of reusing what the server published earlier.
func (c *Client) checkBatch(ctx context.Context, filePaths []string, reconciled ReconcileResult, start time.Time) (DiagnosticsOutcome, error) {
	synced := make([]syncedFile, 0, len(filePaths))
	for _, p := range filePaths {
		uri, ver, txt, changed, err := c.SyncDocument(ctx, p)
		if err != nil {
			code, ok := ferr.CodeOf(err)
			if ok && (code == ferr.CodeNotFound || code == ferr.CodeInvalidRequest) {
				return DiagnosticsOutcome{}, err
			}
			return c.unknownOutcome(c.settle, start, fmt.Sprintf("sync document failed: %v", err)), nil
		}
		absPath, _ := c.resolveFilePath(p)
		synced = append(synced, syncedFile{
			path:    absPath,
			uri:     uri,
			version: ver,
			text:    txt,
			changed: changed,
		})
	}

	if reconciled.Any() {
		for i := range synced {
			if synced[i].changed {
				continue
			}
			if slices.Contains(reconciled.Changed, synced[i].path) {
				// Already re-synced by the reconcile pass of this call; the server is analysing it afresh.
				synced[i].changed = true
				continue
			}
			if c.settle == SettlePull {
				c.mu.Lock()
				delete(c.pullCache, synced[i].uri)
				c.mu.Unlock()
				continue
			}
			ver, err := c.reopenDocument(ctx, synced[i].uri)
			if err != nil {
				return c.unknownOutcome(c.settle, start, fmt.Sprintf("re-sync document failed: %v", err)), nil
			}
			if ver > 0 {
				synced[i].version = ver
				synced[i].changed = true
			}
		}
	}

	switch c.settle {
	case SettlePull:
		return c.checkPullDiagnostics(ctx, synced, start), nil
	case SettleGoplsBarrier:
		return c.checkGoplsBarrierDiagnostics(ctx, synced, start), nil
	default:
		return c.checkPushDiagnostics(ctx, synced, start), nil
	}
}

func (c *Client) checkPullDiagnostics(ctx context.Context, files []syncedFile, start time.Time) DiagnosticsOutcome {
	var all []FileDiagnostic

	for _, f := range files {
		items, reason, ok := c.pullOneFile(ctx, f)
		if !ok {
			return c.unknownOutcome(SettlePull, start, reason)
		}
		all = append(all, normalizeDiagnostics(f.path, f.uri, f.text, items)...)
	}

	status := StatusClean
	if len(all) > 0 {
		status = StatusFound
	}
	return DiagnosticsOutcome{
		Status:       status,
		SettleMethod: string(SettlePull),
		Server:       c.serverName,
		Language:     c.language,
		Duration:     time.Since(start),
		Diagnostics:  all,
	}
}

func (c *Client) pullOneFile(ctx context.Context, f syncedFile) ([]Diagnostic, string, bool) {
	const (
		errServerCancelled = -32802
		errContentModified = -32801
	)

	for {
		c.mu.Lock()
		prev := c.pullCache[f.uri]
		c.mu.Unlock()

		var report DocumentDiagnosticReport
		err := c.conn.Call(ctx, "textDocument/diagnostic", DocumentDiagnosticParams{
			TextDocument:     TextDocumentIdentifier{URI: f.uri},
			PreviousResultID: prev.resultID,
		}, &report)
		if err != nil {
			var rpcErr *RPCError
			if errors.As(err, &rpcErr) && (rpcErr.Code == errServerCancelled || rpcErr.Code == errContentModified) {
				if err := sleepWithContext(ctx, 40*time.Millisecond); err != nil {
					return nil, fmt.Sprintf("pull diagnostics timed out while server busy: %v", err), false
				}
				continue
			}
			return nil, fmt.Sprintf("textDocument/diagnostic failed: %v", err), false
		}

		switch report.Kind {
		case "", DiagnosticReportKindFull:
			items := slices.Clone(report.Items)
			c.mu.Lock()
			c.pullCache[f.uri] = pullDiagEntry{
				resultID: report.ResultID,
				items:    items,
			}
			c.mu.Unlock()
			return items, "", true
		case DiagnosticReportKindUnchanged:
			c.mu.Lock()
			cached := c.pullCache[f.uri]
			if report.ResultID != "" {
				cached.resultID = report.ResultID
				c.pullCache[f.uri] = cached
			}
			items := slices.Clone(cached.items)
			c.mu.Unlock()
			return items, "", true
		default:
			return nil, fmt.Sprintf("unexpected diagnostic report kind %q", report.Kind), false
		}
	}
}

func (c *Client) checkGoplsBarrierDiagnostics(ctx context.Context, files []syncedFile, start time.Time) DiagnosticsOutcome {
	if !c.caps.SupportsCommand("gopls.diagnose_files") {
		return c.checkPushDiagnostics(ctx, files, start)
	}

	uris := make([]string, len(files))
	for i, f := range files {
		uris[i] = f.uri
	}

	err := c.conn.Call(ctx, "workspace/executeCommand", ExecuteCommandParams{
		Command: "gopls.diagnose_files",
		Arguments: []any{
			map[string]any{"Files": uris},
		},
	}, nil)
	if err != nil {
		return c.unknownOutcome(SettleGoplsBarrier, start, fmt.Sprintf("gopls.diagnose_files failed: %v", err))
	}

	if err := c.WaitProgressIdle(ctx); err != nil {
		return c.unknownOutcome(SettleGoplsBarrier, start, fmt.Sprintf("language server still indexing: %v", err))
	}

	// gopls may still be flushing publishDiagnostics notifications after executeCommand returned (and a crash
	// or a slow publish must never read as an empty, clean verdict). Wait until every changed file has a fresh
	// publish, the connection drops, or the settle budget runs out.
	switch outcome, detail := c.waitGoplsPublish(ctx, files); outcome {
	case goplsPublishFresh:
	case goplsPublishConnClosed:
		return c.unknownOutcome(SettleGoplsBarrier, start, fmt.Sprintf("language server connection closed: %v", c.conn.Err()))
	default:
		return c.unknownOutcome(SettleGoplsBarrier, start, "timed out waiting for gopls to publish diagnostics for "+detail)
	}

	rawByFile := make([][]Diagnostic, len(files))
	c.mu.Lock()
	for i, f := range files {
		if st, ok := c.pushState[f.uri]; ok && !st.stale && len(st.diagnostics) > 0 {
			rawByFile[i] = slices.Clone(st.diagnostics)
		}
	}
	c.mu.Unlock()

	var all []FileDiagnostic
	for i, f := range files {
		if len(rawByFile[i]) > 0 {
			all = append(all, normalizeDiagnostics(f.path, f.uri, f.text, rawByFile[i])...)
		}
	}

	status := StatusClean
	if len(all) > 0 {
		status = StatusFound
	}
	return DiagnosticsOutcome{
		Status:       status,
		SettleMethod: string(SettleGoplsBarrier),
		Server:       c.serverName,
		Language:     c.language,
		Duration:     time.Since(start),
		Diagnostics:  all,
	}
}

type goplsPublishOutcome int

const (
	// goplsPublishFresh means every requested file has a non-stale publishDiagnostics entry.
	goplsPublishFresh goplsPublishOutcome = iota
	// goplsPublishConnClosed means the language server connection ended before every file was published.
	goplsPublishConnClosed
	// goplsPublishExpired means the settle budget ran out while at least one file was still stale.
	goplsPublishExpired
)

// waitGoplsPublish blocks until every file in files has a fresh publishDiagnostics entry. The second result names
// the files still waiting when the outcome is goplsPublishExpired.
func (c *Client) waitGoplsPublish(ctx context.Context, files []syncedFile) (goplsPublishOutcome, string) {
	for {
		c.mu.Lock()
		var stale []string
		for _, f := range files {
			st, ok := c.pushState[f.uri]
			if !ok || st.stale {
				stale = append(stale, filepath.Base(f.path))
			}
		}
		ch := c.notifyCh
		c.mu.Unlock()

		if len(stale) == 0 {
			return goplsPublishFresh, ""
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return goplsPublishExpired, describeStaleFiles(stale)
		case <-c.conn.Done():
			return goplsPublishConnClosed, ""
		}
	}
}

func describeStaleFiles(names []string) string {
	if len(names) <= 3 {
		return strings.Join(names, ", ")
	}
	return fmt.Sprintf("%s and %d more files", strings.Join(names[:3], ", "), len(names)-3)
}

func (c *Client) checkPushDiagnostics(ctx context.Context, files []syncedFile, start time.Time) DiagnosticsOutcome {
	for {
		c.mu.Lock()
		indexing := len(c.progress) > 0
		allMatched := true
		latestEvent := c.lastProgressEnd

		for _, f := range files {
			st, ok := c.pushState[f.uri]
			if !ok || st.stale {
				allMatched = false
				break
			}
			if st.version != nil && *st.version < f.version {
				allMatched = false
				break
			}
			if st.receivedAt.After(latestEvent) {
				latestEvent = st.receivedAt
			}
		}
		ch := c.notifyCh
		c.mu.Unlock()

		if !indexing && allMatched {
			debounce := c.cfg.PushDebounce
			elapsed := time.Since(latestEvent)
			if debounce <= 0 || elapsed >= debounce {
				return c.collectPushOutcome(files, start)
			}

			timer := time.NewTimer(debounce - elapsed)
			select {
			case <-ch:
				timer.Stop()
				continue
			case <-timer.C:
				continue
			case <-ctx.Done():
				timer.Stop()
				// If every file already matched and progress is idle, return the received
				// diagnostics rather than discarding settled results on debounce overrun.
				c.mu.Lock()
				stillReady := len(c.progress) == 0 && c.allPushMatchedLocked(files)
				c.mu.Unlock()
				if stillReady {
					return c.collectPushOutcome(files, start)
				}
				return c.unknownOutcome(SettlePush, start, "timed out waiting for push diagnostics to settle")
			case <-c.conn.Done():
				timer.Stop()
				return c.unknownOutcome(SettlePush, start, fmt.Sprintf("language server connection closed: %v", c.conn.Err()))
			}
		}

		select {
		case <-ch:
			continue
		case <-ctx.Done():
			reason := "timed out waiting for matching publishDiagnostics"
			if indexing {
				reason = "language server still indexing ($/progress active)"
			}
			return c.unknownOutcome(SettlePush, start, reason)
		case <-c.conn.Done():
			return c.unknownOutcome(SettlePush, start, fmt.Sprintf("language server connection closed: %v", c.conn.Err()))
		}
	}
}

func (c *Client) allPushMatchedLocked(files []syncedFile) bool {
	for _, f := range files {
		st, ok := c.pushState[f.uri]
		if !ok || st.stale {
			return false
		}
		if st.version != nil && *st.version < f.version {
			return false
		}
	}
	return true
}

func (c *Client) collectPushOutcome(files []syncedFile, start time.Time) DiagnosticsOutcome {
	rawByFile := make([][]Diagnostic, len(files))
	c.mu.Lock()
	for i, f := range files {
		if st, ok := c.pushState[f.uri]; ok && len(st.diagnostics) > 0 {
			rawByFile[i] = slices.Clone(st.diagnostics)
		}
	}
	c.mu.Unlock()

	var all []FileDiagnostic
	for i, f := range files {
		if len(rawByFile[i]) > 0 {
			all = append(all, normalizeDiagnostics(f.path, f.uri, f.text, rawByFile[i])...)
		}
	}

	status := StatusClean
	if len(all) > 0 {
		status = StatusFound
	}
	return DiagnosticsOutcome{
		Status:       status,
		SettleMethod: string(SettlePush),
		Server:       c.serverName,
		Language:     c.language,
		Duration:     time.Since(start),
		Diagnostics:  all,
	}
}

func (c *Client) unknownOutcome(method SettleStrategy, start time.Time, reason string) DiagnosticsOutcome {
	return DiagnosticsOutcome{
		Status:       StatusUnknown,
		SettleMethod: string(method),
		Server:       c.serverName,
		Language:     c.language,
		Duration:     time.Since(start),
		Reason:       reason,
	}
}

// Definition resolves definition locations for the symbol at pos in file.
func (c *Client) Definition(ctx context.Context, file string, pos Position) ([]Location, error) {
	c.touchActivity()
	reqCtx, cancel := withDefaultTimeout(ctx, c.cfg.RequestTimeout)
	defer cancel()

	// Do not resolve through buffers of files deleted or rewritten outside this client.
	_, _ = c.ReconcileOpenDocs(reqCtx)
	uri, _, _, _, err := c.SyncDocument(reqCtx, file)
	if err != nil {
		return nil, err
	}
	var raw json.RawMessage
	err = c.conn.Call(reqCtx, "textDocument/definition", TextDocumentPositionParams{
		TextDocument: TextDocumentIdentifier{URI: uri},
		Position:     pos,
	}, &raw)
	if err != nil {
		return nil, wrapRequestError("textDocument/definition", err)
	}
	locs, err := ParseLocations(raw)
	if err != nil {
		return nil, ferr.Wrap(ferr.CodeLSPProtocol, "parse definition locations", err)
	}
	return locs, nil
}

// References resolves reference locations for the symbol at pos in file.
func (c *Client) References(ctx context.Context, file string, pos Position, includeDecl bool) ([]Location, error) {
	c.touchActivity()
	reqCtx, cancel := withDefaultTimeout(ctx, c.cfg.RequestTimeout)
	defer cancel()

	// Do not resolve through buffers of files deleted or rewritten outside this client.
	_, _ = c.ReconcileOpenDocs(reqCtx)
	uri, _, _, _, err := c.SyncDocument(reqCtx, file)
	if err != nil {
		return nil, err
	}
	var raw json.RawMessage
	err = c.conn.Call(reqCtx, "textDocument/references", ReferenceParams{
		TextDocument: TextDocumentIdentifier{URI: uri},
		Position:     pos,
		Context:      ReferenceContext{IncludeDeclaration: includeDecl},
	}, &raw)
	if err != nil {
		return nil, wrapRequestError("textDocument/references", err)
	}
	locs, err := ParseLocations(raw)
	if err != nil {
		return nil, ferr.Wrap(ferr.CodeLSPProtocol, "parse reference locations", err)
	}
	return locs, nil
}

// Hover queries type and documentation hover info for the symbol at pos in file.
func (c *Client) Hover(ctx context.Context, file string, pos Position) (*Hover, error) {
	c.touchActivity()
	reqCtx, cancel := withDefaultTimeout(ctx, c.cfg.RequestTimeout)
	defer cancel()

	// Do not resolve through buffers of files deleted or rewritten outside this client.
	_, _ = c.ReconcileOpenDocs(reqCtx)
	uri, _, _, _, err := c.SyncDocument(reqCtx, file)
	if err != nil {
		return nil, err
	}
	var raw json.RawMessage
	err = c.conn.Call(reqCtx, "textDocument/hover", TextDocumentPositionParams{
		TextDocument: TextDocumentIdentifier{URI: uri},
		Position:     pos,
	}, &raw)
	if err != nil {
		return nil, wrapRequestError("textDocument/hover", err)
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	var hover Hover
	if err := json.Unmarshal(trimmed, &hover); err != nil {
		return nil, ferr.Wrap(ferr.CodeLSPProtocol, "parse hover response", err)
	}
	return &hover, nil
}

// DocumentSymbols returns the normalized symbol outline for file.
func (c *Client) DocumentSymbols(ctx context.Context, file string) ([]Symbol, error) {
	c.touchActivity()
	reqCtx, cancel := withDefaultTimeout(ctx, c.cfg.RequestTimeout)
	defer cancel()

	uri, _, _, _, err := c.SyncDocument(reqCtx, file)
	if err != nil {
		return nil, err
	}
	var raw json.RawMessage
	err = c.conn.Call(reqCtx, "textDocument/documentSymbol", DocumentSymbolParams{
		TextDocument: TextDocumentIdentifier{URI: uri},
	}, &raw)
	if err != nil {
		return nil, wrapRequestError("textDocument/documentSymbol", err)
	}
	syms, err := ParseDocumentSymbols(uri, raw)
	if err != nil {
		return nil, ferr.Wrap(ferr.CodeLSPProtocol, "parse document symbols", err)
	}
	return syms, nil
}

// WorkspaceSymbols queries symbols matching query across the workspace.
func (c *Client) WorkspaceSymbols(ctx context.Context, query string) ([]Symbol, error) {
	c.touchActivity()
	reqCtx, cancel := withDefaultTimeout(ctx, c.cfg.RequestTimeout)
	defer cancel()

	var raw json.RawMessage
	err := c.conn.Call(reqCtx, "workspace/symbol", WorkspaceSymbolParams{
		Query: query,
	}, &raw)
	if err != nil {
		return nil, wrapRequestError("workspace/symbol", err)
	}
	syms, err := ParseWorkspaceSymbols(raw)
	if err != nil {
		return nil, ferr.Wrap(ferr.CodeLSPProtocol, "parse workspace symbols", err)
	}
	return syms, nil
}

// WaitProgressIdle blocks until no $/progress tokens remain active or ctx/connection ends.
func (c *Client) WaitProgressIdle(ctx context.Context) error {
	for {
		c.mu.Lock()
		if len(c.progress) == 0 {
			c.mu.Unlock()
			return nil
		}
		ch := c.notifyCh
		c.mu.Unlock()

		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		case <-c.conn.Done():
			return c.conn.Err()
		}
	}
}

// Shutdown cleanly terminates the LSP session by sending shutdown (with no params, as
// required by strict servers such as rust-analyzer), sending exit, closing the stream,
// and reaping any spawned child process.
func (c *Client) Shutdown(ctx context.Context) error {
	var shutdownErr error
	c.shutdownOnce.Do(func() {
		shutCtx, cancel := withDefaultTimeout(ctx, 3*time.Second)
		defer cancel()

		stop := context.AfterFunc(shutCtx, func() {
			_ = c.conn.Close()
		})
		defer stop()

		// Pass nil params so the "params" field is completely omitted on the wire.
		if err := c.conn.Call(shutCtx, "shutdown", nil, nil); err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, ErrConnClosed) {
				shutdownErr = err
			}
		}
		_ = c.conn.NotifyContext(shutCtx, "exit", nil)
		if err := c.conn.Close(); err != nil && shutdownErr == nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, os.ErrClosed) {
				shutdownErr = err
			}
		}
		<-c.conn.Done()
	})
	return shutdownErr
}

// LastActivity returns the timestamp of the most recent LSP request or document sync.
func (c *Client) LastActivity() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastActivity
}

// OpenDocCount returns the number of documents currently tracked as open on the server.
func (c *Client) OpenDocCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.openDocs)
}

// IsIndexing reports whether any $/progress token is currently active.
func (c *Client) IsIndexing() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.progress) > 0
}

// SettleStrategy returns the effective diagnostic settle strategy in use by this client.
func (c *Client) SettleStrategy() SettleStrategy {
	return c.settle
}

// ServerName returns the display name of the language server backing this client.
func (c *Client) ServerName() string {
	return c.serverName
}

// Language returns the registry language identifier served by this client.
func (c *Client) Language() string {
	return c.language
}

// Workspace returns the canonical workspace root associated with this client.
func (c *Client) Workspace() string {
	return c.workspace
}

// Capabilities returns a deep clone of the ServerCapabilities returned during initialize.
func (c *Client) Capabilities() ServerCapabilities {
	return cloneServerCapabilities(c.caps)
}

func cloneServerCapabilities(caps ServerCapabilities) ServerCapabilities {
	out := ServerCapabilities{
		TextDocumentSync:        bytes.Clone(caps.TextDocumentSync),
		DiagnosticProvider:      bytes.Clone(caps.DiagnosticProvider),
		DefinitionProvider:      bytes.Clone(caps.DefinitionProvider),
		ReferencesProvider:      bytes.Clone(caps.ReferencesProvider),
		HoverProvider:           bytes.Clone(caps.HoverProvider),
		DocumentSymbolProvider:  bytes.Clone(caps.DocumentSymbolProvider),
		WorkspaceSymbolProvider: bytes.Clone(caps.WorkspaceSymbolProvider),
	}
	if caps.ExecuteCommandProvider != nil {
		out.ExecuteCommandProvider = &ExecuteCommandOptions{
			Commands: slices.Clone(caps.ExecuteCommandProvider.Commands),
		}
	}
	return out
}

// Done returns a channel that closes when the underlying JSON-RPC connection terminates.
func (c *Client) Done() <-chan struct{} {
	return c.conn.Done()
}

func (c *Client) handleNotification(method string, params json.RawMessage) {
	switch method {
	case "textDocument/publishDiagnostics":
		var p PublishDiagnosticsParams
		if err := json.Unmarshal(params, &p); err != nil {
			return
		}
		key := canonicalURI(p.URI)
		c.mu.Lock()
		doc, open := c.openDocs[key]
		if !open {
			// A document that is not open has no pending verdict. Servers also clear the diagnostics of a
			// document the client just closed (an evicted one, for example) with an empty notification, which
			// is not an affirmative clean result.
			c.mu.Unlock()
			return
		}
		if p.Version != nil && *p.Version < doc.version {
			// Reject stale diagnostics from an older document version.
			c.mu.Unlock()
			return
		}
		if doc.dropClear {
			doc.dropClear = false
			if p.Version == nil {
				c.mu.Unlock()
				return
			}
		}
		c.pushState[key] = &pushDiagEntry{
			diagnostics: slices.Clone(p.Diagnostics),
			version:     cloneIntPtr(p.Version),
			receivedAt:  time.Now(),
			stale:       false,
		}
		c.prunePushStateLocked(key)
		c.broadcastLocked()
		c.mu.Unlock()

	case "$/progress":
		var p ProgressParams
		if err := json.Unmarshal(params, &p); err != nil {
			return
		}
		key := p.TokenKey()
		if key == "" {
			return
		}
		c.mu.Lock()
		switch p.Value.Kind {
		case "begin", "report":
			c.progress[key] = p.Value
			c.broadcastLocked()
		case "end":
			delete(c.progress, key)
			c.lastProgressEnd = time.Now()
			c.broadcastLocked()
		}
		c.mu.Unlock()
	}
}

func (c *Client) markPushStaleLocked(uri string) {
	if st, ok := c.pushState[uri]; ok {
		st.stale = true
		st.diagnostics = nil
	} else {
		c.pushState[uri] = &pushDiagEntry{stale: true}
	}
}

func (c *Client) evictLRULocked(targetMax int) []string {
	if targetMax < 0 {
		targetMax = 0
	}
	var evicted []string
	for len(c.openDocs) > targetMax {
		var oldestURI string
		var oldestSeq uint64
		first := true
		for u, doc := range c.openDocs {
			if first || doc.accessSeq < oldestSeq || (doc.accessSeq == oldestSeq && u < oldestURI) {
				oldestURI = u
				oldestSeq = doc.accessSeq
				first = false
			}
		}
		if first {
			break
		}
		delete(c.openDocs, oldestURI)
		delete(c.pullCache, oldestURI)
		delete(c.pushState, oldestURI)
		evicted = append(evicted, oldestURI)
	}
	c.prunePushStateLocked("")
	return evicted
}

func (c *Client) prunePushStateLocked(keepURI string) {
	maxPush := max(c.cfg.MaxOpenDocs, 1) * 4
	if len(c.pushState) <= maxPush {
		return
	}
	for u, st := range c.pushState {
		if u == keepURI {
			continue
		}
		if _, isOpen := c.openDocs[u]; !isOpen && st.stale {
			delete(c.pushState, u)
		}
	}
	if len(c.pushState) <= maxPush {
		return
	}
	for u := range c.pushState {
		if len(c.pushState) <= maxPush {
			break
		}
		if u == keepURI {
			continue
		}
		if _, isOpen := c.openDocs[u]; !isOpen {
			delete(c.pushState, u)
		}
	}
}

func (c *Client) broadcastLocked() {
	close(c.notifyCh)
	c.notifyCh = make(chan struct{})
}

func (c *Client) touchActivity() {
	c.mu.Lock()
	c.lastActivity = time.Now()
	c.mu.Unlock()
}

func (c *Client) resolveFilePath(p string) (string, error) {
	if p == "" {
		return "", errors.New("file path is empty")
	}
	if !filepath.IsAbs(p) && c.workspace != "" {
		p = filepath.Join(c.workspace, p)
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	// The server publishes diagnostics for the file as stored on disk, so documents are opened under that
	// spelling (a wrongly cased path would never match what the server reports).
	return diskpath.TrueCase(filepath.Clean(abs)), nil
}

// withStartupStderr attaches the language server's last stderr output to a startup failure so the reason the
// server could not start (a missing toolchain component, a broken shim) is preserved for callers. The text is
// sanitized and bounded because it comes from a child process.
func withStartupStderr(err error, stderr string) error {
	tail := sanitizeStderrTail(stderr)
	if tail == "" {
		return err
	}
	code, ok := ferr.CodeOf(err)
	if !ok {
		code = ferr.CodeLSPProtocol
	}
	msg := tail
	if fe, isFerr := errors.AsType[*ferr.Error](err); isFerr && fe.Message != "" {
		msg = fe.Message + ": " + tail
	}
	return ferr.Wrap(code, msg, err)
}

func sanitizeStderrTail(stderr string) string {
	fields := strings.Fields(strings.Map(func(r rune) rune {
		if r < ' ' && r != '\n' && r != '\t' {
			return ' '
		}
		if r == 0x7f {
			return ' '
		}
		return r
	}, stderr))
	tail := strings.Join(fields, " ")
	const maxTail = 240
	if len(tail) > maxTail {
		tail = tail[:maxTail]
		for len(tail) > 0 && !utf8.ValidString(tail) {
			tail = tail[:len(tail)-1]
		}
		tail += "..."
	}
	return tail
}

func normalizeDiagnostics(filePath, uri, text string, diags []Diagnostic) []FileDiagnostic {
	if len(diags) == 0 {
		return nil
	}
	lines := strings.Split(text, "\n")
	out := make([]FileDiagnostic, 0, len(diags))
	for _, d := range diags {
		startLineText := lineAt(lines, d.Range.Start.Line)
		endLineText := lineAt(lines, d.Range.End.Line)
		out = append(out, FileDiagnostic{
			File:        filePath,
			URI:         uri,
			Line:        d.Range.Start.Line + 1,
			Column:      UTF16ToColumn1Based(startLineText, d.Range.Start.Character),
			EndLine:     d.Range.End.Line + 1,
			EndColumn:   UTF16ToColumn1Based(endLineText, d.Range.End.Character),
			Severity:    SeverityString(d.Severity),
			Code:        d.CodeString(),
			Source:      d.Source,
			Message:     d.Message,
			ContextLine: strings.TrimRight(startLineText, "\r"),
			Raw:         d,
		})
	}
	return out
}

func lineAt(lines []string, idx int) string {
	if idx < 0 || idx >= len(lines) {
		return ""
	}
	return strings.TrimRight(lines[idx], "\r")
}

func canonicalURI(uri string) string {
	if p, err := URIToPath(uri); err == nil {
		return PathToURI(p)
	}
	return uri
}

func cloneIntPtr(v *int) *int {
	if v == nil {
		return nil
	}
	cp := *v
	return &cp
}

func normalizeClientConfig(cfg config.Config) config.Config {
	if cfg.SettleTimeout <= 0 {
		cfg.SettleTimeout = config.DefaultSettleTimeout
	}
	if cfg.RequestTimeout <= 0 {
		cfg.RequestTimeout = config.DefaultRequestTimeout
	}
	if cfg.MaxOpenDocs <= 0 {
		cfg.MaxOpenDocs = config.DefaultMaxOpenDocs
	}
	if cfg.PushDebounce < 0 {
		cfg.PushDebounce = config.DefaultPushDebounce
	}
	return cfg
}

func withDefaultTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if _, hasDeadline := ctx.Deadline(); hasDeadline || d <= 0 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, d)
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func wrapRequestError(method string, err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return ferr.Wrap(ferr.CodeTimeout, fmt.Sprintf("%s timed out", method), err)
	}
	if _, ok := ferr.CodeOf(err); ok {
		return err
	}
	return ferr.Wrap(ferr.CodeLSPProtocol, fmt.Sprintf("%s failed", method), err)
}

type managedProcess struct {
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	stdout    io.ReadCloser
	stderr    *ringBuffer
	exited    chan struct{}
	waitErr   error
	closeOnce sync.Once
}

func newManagedProcess(cmd *exec.Cmd, stdin io.WriteCloser, stdout io.ReadCloser, stderr *ringBuffer) *managedProcess {
	mp := &managedProcess{
		cmd:    cmd,
		stdin:  stdin,
		stdout: stdout,
		stderr: stderr,
		exited: make(chan struct{}),
	}
	go func() {
		mp.waitErr = cmd.Wait()
		releaseChildProcess(cmd)
		close(mp.exited)
	}()
	return mp
}

func (p *managedProcess) WaitErr() error {
	select {
	case <-p.exited:
		return p.waitErr
	default:
		return nil
	}
}

func (p *managedProcess) Read(b []byte) (int, error) {
	return p.stdout.Read(b)
}

func (p *managedProcess) Write(b []byte) (int, error) {
	return p.stdin.Write(b)
}

// Close closes the streams and waits up to 2 seconds for the server to exit on its own before killing its
// process group.
func (p *managedProcess) Close() error {
	return p.stop(2 * time.Second)
}

// Kill closes the streams and kills the process group without waiting for a graceful exit. It is used when
// the initialize handshake failed: a server that never answered initialize does not exit on stdin EOF either.
func (p *managedProcess) Kill() error {
	return p.stop(0)
}

// stop closes the streams once, then waits up to grace for the server to exit before killing its process group.
func (p *managedProcess) stop(grace time.Duration) error {
	var firstErr error
	p.closeOnce.Do(func() {
		if err := p.stdin.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
			firstErr = err
		}
		if err := p.stdout.Close(); err != nil && !errors.Is(err, os.ErrClosed) && firstErr == nil {
			firstErr = err
		}
		timer := time.NewTimer(grace)
		defer timer.Stop()
		select {
		case <-p.exited:
			releaseChildProcess(p.cmd)
		case <-timer.C:
			if p.cmd.Process != nil {
				_ = killProcessGroup(p.cmd)
			}
			<-p.exited
			releaseChildProcess(p.cmd)
		}
	})
	return firstErr
}

// processKiller is implemented by a stream that owns a child process, such as managedProcess.
type processKiller interface {
	Kill() error
}

// abortStartup closes the connection after a failed handshake. A process stream is killed first and at once:
// a server that did not finish initialize would otherwise be waited for through the graceful-exit grace period.
func (c *Client) abortStartup(rwc io.ReadWriteCloser) {
	if killer, ok := rwc.(processKiller); ok {
		_ = killer.Kill()
	}
	_ = c.conn.Close()
}

type ringBuffer struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func newRingBuffer(maxBytes int) *ringBuffer {
	return &ringBuffer{max: maxBytes}
}

func (r *ringBuffer) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(p) >= r.max {
		r.buf = append(r.buf[:0], p[len(p)-r.max:]...)
		return len(p), nil
	}
	if len(r.buf)+len(p) > r.max {
		drop := len(r.buf) + len(p) - r.max
		r.buf = append(r.buf[:0], r.buf[drop:]...)
	}
	r.buf = append(r.buf, p...)
	return len(p), nil
}

func (r *ringBuffer) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return string(r.buf)
}
