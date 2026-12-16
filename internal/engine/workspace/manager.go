package workspace

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/webtile-oss/focus/internal/config"
	"github.com/webtile-oss/focus/internal/delta"
	"github.com/webtile-oss/focus/internal/engine"
	"github.com/webtile-oss/focus/internal/ferr"
	"github.com/webtile-oss/focus/internal/lsp"
	"github.com/webtile-oss/focus/internal/snapshot"
	"github.com/webtile-oss/focus/internal/symsearch"
	"github.com/webtile-oss/focus/internal/trust"
	"github.com/webtile-oss/focus/internal/version"
)

const (
	defaultMaxDiagnostics  = 50
	defaultMaxReferences   = 50
	defaultMaxSymbols      = 30
	maxFilesPerCall        = 500
	maxDiagnosticsCap      = 500
	maxResultsCap          = 500
	maxTimeoutMs           = 300_000 // 5 minutes; prevents int64 overflow when multiplied by time.Millisecond
	maxDiscoverFiles       = 200
	maxDiscoverDepth       = 6
	maxDiscoverEntries     = 4000
	maxSymbolFallbackFiles = 200
	maxDocSymCacheEntries  = 1024
	enclosingSymTimeout    = 1500 * time.Millisecond
	shutdownTimeout        = 3 * time.Second
)

// Compile-time verification that Manager satisfies engine.Backend.
var _ engine.Backend = (*Manager)(nil)

// Options configures a workspace Manager.
type Options struct {
	Config        config.Config
	Logger        *slog.Logger
	Trust         *trust.Store
	ManagedBinDir string
	LookPath      func(string) (string, error)
	DaemonMode    bool
	Scorer        symsearch.Scorer
	ClientFactory func(ctx context.Context, spec lsp.ServerSpec, resolved lsp.ResolvedServer, workspace string) (*lsp.Client, error)
}

type serverKey struct {
	workspace string
	language  string
}

type startFlight struct {
	done chan struct{}
	err  error
}

type serverEntry struct {
	starting    *startFlight
	client      *lsp.Client
	resolved    lsp.ResolvedServer
	state       string // "running", "evicted", "stopped"
	evictedAt   time.Time
	lastError   string
	inFlight    int
	recentFiles []string
}

type docSymCacheEntry struct {
	modTime time.Time
	size    int64
	symbols []lsp.Symbol
	usedSeq uint64
}

// docSymFlight is one in-progress documentSymbol request that concurrent callers for the same file share.
type docSymFlight struct {
	done    chan struct{}
	symbols []lsp.Symbol
	err     error
}

type langDiagResult struct {
	status   engine.ServerCheckStatus
	diags    []engine.Diagnostic
	fatalErr error
}

// Manager is the local workspace code-intelligence engine managing warm LSP clients,
// trust-gated binary resolution, idle eviction, baseline snapshots, and hybrid symbol search.
type Manager struct {
	cfg           config.Config
	logger        *slog.Logger
	trust         *trust.Store
	managedBinDir string
	lookPath      func(string) (string, error)
	daemonMode    bool
	scorer        symsearch.Scorer
	clientFactory func(ctx context.Context, spec lsp.ServerSpec, resolved lsp.ResolvedServer, workspace string) (*lsp.Client, error)

	cancel    context.CancelFunc
	wg        sync.WaitGroup
	closeOnce sync.Once

	mu            sync.Mutex
	closed        bool
	servers       map[serverKey]*serverEntry
	baselines     map[baselineKey]*workspaceBaseline
	baselineSeq   uint64
	docSymCache   map[string]docSymCacheEntry
	docSymSeq     uint64
	docSymFlights map[string]*docSymFlight
}

// NewManager initializes a Manager with validated configuration, trust store, and
// optional background idle-eviction loop when Config.IdleEvict > 0.
func NewManager(opts Options) (*Manager, error) {
	cfg := normalizeManagerConfig(opts.Config)
	if err := cfg.Validate(); err != nil {
		return nil, ferr.Wrap(ferr.CodeInvalidRequest, "invalid engine configuration", err)
	}

	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}

	trustStore := opts.Trust
	if trustStore == nil {
		if cfg.TrustFile != "" {
			trustStore = trust.NewStore(cfg.TrustFile)
		} else if p, err := config.DefaultTrustFile(); err == nil {
			trustStore = trust.NewStore(p)
		} else {
			trustStore = trust.NewStore("")
		}
	}

	managedBinDir := opts.ManagedBinDir
	if managedBinDir == "" && opts.ClientFactory == nil && opts.LookPath == nil {
		if dir, err := config.DefaultManagedBinDir(); err == nil {
			managedBinDir = dir
		}
	}

	lookPath := opts.LookPath
	if lookPath == nil {
		lookPath = lsp.LookPath
	}

	ctx, cancel := context.WithCancel(context.Background())
	m := &Manager{
		cfg:           cfg,
		logger:        logger,
		trust:         trustStore,
		managedBinDir: managedBinDir,
		lookPath:      lookPath,
		daemonMode:    opts.DaemonMode,
		scorer:        opts.Scorer,
		clientFactory: opts.ClientFactory,
		cancel:        cancel,
		servers:       make(map[serverKey]*serverEntry),
		baselines:     make(map[baselineKey]*workspaceBaseline),
		docSymCache:   make(map[string]docSymCacheEntry),
		docSymFlights: make(map[string]*docSymFlight),
	}

	if cfg.IdleEvict > 0 {
		interval := idleEvictInterval(cfg.IdleEvict)
		m.wg.Go(func() {
			m.runIdleEvictor(ctx, interval)
		})
	}

	return m, nil
}

// TrustStore returns the workspace trust store used for project-local server binaries.
func (m *Manager) TrustStore() *trust.Store {
	return m.trust
}

// Close stops the background idle-eviction goroutine and cleanly shuts down all live
// language server clients concurrently. Calling Close more than once is safe.
func (m *Manager) Close() error {
	var closeErr error
	m.closeOnce.Do(func() {
		m.cancel()

		m.mu.Lock()
		m.closed = true
		clients := make([]*lsp.Client, 0, len(m.servers))
		for _, entry := range m.servers {
			if entry.client != nil {
				clients = append(clients, entry.client)
				entry.client = nil
			}
			entry.state = "stopped"
		}
		m.mu.Unlock()

		m.wg.Wait()

		var (
			shutWG sync.WaitGroup
			errMu  sync.Mutex
			errs   []error
		)
		for _, c := range clients {
			shutWG.Go(func() {
				shutCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
				defer cancel()
				if err := c.Shutdown(shutCtx); err != nil {
					errMu.Lock()
					errs = append(errs, err)
					errMu.Unlock()
				}
			})
		}
		shutWG.Wait()
		closeErr = errors.Join(errs...)
	})
	return closeErr
}

// Diagnostics checks compiler and language-server diagnostics for target workspace files,
// supporting baseline capture, automatic modified-file detection via snapshot diffing,
// line-mapped pre-existing diagnostic filtering, and strict 3-state status honesty.
//
// A stored baseline is kept per workspace and session (DiagnosticsRequest.SessionID) and is retained across
// subsequent delta checks of that session. A later capture by the same session refreshes the baseline of the files
// it covers and keeps what it recorded for the others.
func (m *Manager) Diagnostics(ctx context.Context, req engine.DiagnosticsRequest) (*engine.DiagnosticsResult, error) {
	start := time.Now()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if len(req.Files) > maxFilesPerCall {
		return nil, ferr.New(ferr.CodeInvalidRequest, fmt.Sprintf("too many files: %d (maximum %d)", len(req.Files), maxFilesPerCall))
	}

	modeArg := strings.ToLower(strings.TrimSpace(req.Mode))
	if modeArg != "" && modeArg != "delta" && modeArg != "all" {
		return nil, ferr.New(ferr.CodeInvalidRequest, fmt.Sprintf("invalid diagnostics mode %q (expected \"delta\" or \"all\")", req.Mode))
	}

	ws, err := ResolveWorkspace(req.Workspace, req.Files...)
	if err != nil {
		return nil, err
	}
	trusted := m.isWorkspaceTrusted(ws)

	timeout := m.diagnosticsTimeout(req.TimeoutMs)
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	session := strings.TrimSpace(req.SessionID)
	baseline := m.getBaseline(ws, session)
	mode := modeArg
	switch {
	case req.CaptureBaseline:
		mode = "all"
	case mode == "" && baseline != nil:
		mode = "delta"
	case mode == "":
		mode = "all"
	}

	targets, err := m.resolveDiagnosticTargets(reqCtx, ws, req, baseline, trusted)
	if err != nil {
		return nil, err
	}
	targetAbs, targetRel := targets.abs, targets.rel
	// The files named in the request are the ones a baseline capture refreshes; related files only fill gaps.
	var explicitRel map[string]struct{}
	if len(req.Files) > 0 {
		explicitRel = make(map[string]struct{}, len(targetRel))
		for _, rel := range targetRel {
			explicitRel[rel] = struct{}{}
		}
	}

	// An edit can break files it never touched: the other files of the package and the files importing the
	// edited ones. A baseline and the delta against it cover them as well as the edited files.
	explicitScope := len(req.Files) > 0 || (!req.CaptureBaseline && baseline != nil)
	if explicitScope && (req.CaptureBaseline || (mode == "delta" && baseline != nil)) {
		targetAbs, targetRel = m.withRelatedTargets(reqCtx, ws, targetAbs, targetRel, targets.vanished, trusted)
	}

	filesByLang := make(map[string][]string)
	for _, absPath := range targetAbs {
		if lang, ok := lsp.LanguageForFile(absPath); ok {
			filesByLang[lang] = append(filesByLang[lang], absPath)
		}
	}

	langs := make([]string, 0, len(filesByLang))
	for lang := range filesByLang {
		langs = append(langs, lang)
	}
	slices.Sort(langs)

	if len(langs) == 0 {
		if req.CaptureBaseline {
			snap, snapErr := snapshot.CaptureWithOptions(reqCtx, ws, targetRel, snapshot.CaptureOptions{Trusted: trusted})
			if snapErr != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				m.logger.Warn("capture workspace snapshot failed", "workspace", ws, "err", snapErr)
			} else {
				m.storeBaseline(ws, session, &workspaceBaseline{
					snap:        snap,
					diagnostics: []engine.Diagnostic{},
					fileTexts:   map[string]string{},
					files:       slices.Clone(targetAbs),
					checked:     map[string]struct{}{},
				}, explicitRel)
			}
		}
		reason := engine.ReasonNoSupportedFiles
		if len(targetAbs) == 0 {
			reason = engine.ReasonNoModifiedFiles
		}
		res := &engine.DiagnosticsResult{
			Success:     true,
			Workspace:   ws,
			Status:      engine.StatusUnknown,
			Mode:        mode,
			Diagnostics: []engine.Diagnostic{},
			TotalCount:  0,
			Servers: []engine.ServerCheckStatus{{
				Status:     engine.StatusUnknown,
				DurationMs: time.Since(start).Milliseconds(),
				Reason:     reason,
			}},
			DurationMs: time.Since(start).Milliseconds(),
		}
		res.Normalize()
		return res, nil
	}

	results := make([]langDiagResult, len(langs))

	var wg sync.WaitGroup
	for i, lang := range langs {
		langFiles := filesByLang[lang]
		wg.Go(func() {
			langStart := time.Now()
			defer func() {
				if r := recover(); r != nil {
					spec, _ := lsp.SpecForLanguage(lang)
					m.logger.Error(
						"diagnostics check panicked",
						"workspace", ws,
						"language", lang,
						"panic", r,
						"stack", string(debug.Stack()),
					)
					results[i] = langDiagResult{
						status: engine.ServerCheckStatus{
							Language:   lang,
							Server:     spec.Name,
							Status:     engine.StatusUnknown,
							DurationMs: time.Since(langStart).Milliseconds(),
							Reason:     "internal error",
						},
					}
				}
			}()
			results[i] = m.checkLanguageDiagnostics(reqCtx, ws, lang, langFiles, timeout)
		})
	}
	wg.Wait()

	servers := make([]engine.ServerCheckStatus, 0, len(langs))
	allDiags := make([]engine.Diagnostic, 0)
	anyUnknown := false
	anySettled := false

	untrustedCount := 0
	for _, res := range results {
		if res.fatalErr != nil {
			if code, ok := ferr.CodeOf(res.fatalErr); ok && code == ferr.CodeWorkspaceUntrusted {
				untrustedCount++
			}
		}
	}

	for _, res := range results {
		if res.fatalErr != nil {
			// In polyglot multi-language calls where only a subset of languages have untrusted
			// project-local servers, report those languages as per-server status="unknown" (still
			// blocking execution of untrusted binaries!) so healthy languages still return diagnostics
			// in the same call (FLT-017). Single-language or all-untrusted calls still return top-level
			// WORKSPACE_UNTRUSTED.
			if code, ok := ferr.CodeOf(res.fatalErr); ok && code == ferr.CodeWorkspaceUntrusted && len(langs) > 1 && untrustedCount < len(langs) {
				servers = append(servers, res.status)
				anyUnknown = true
				continue
			}
			return nil, res.fatalErr
		}
		servers = append(servers, res.status)
		switch res.status.Status {
		case engine.StatusUnknown:
			anyUnknown = true
		case engine.StatusClean, engine.StatusFound:
			anySettled = true
		}
		allDiags = append(allDiags, res.diags...)
	}

	checkedFiles, skippedFiles := 0, 0
	if targets.skipped > 0 {
		// Discovery stopped at its limit, so a clean verdict would only describe part of the workspace.
		checkedFiles, skippedFiles = len(targetAbs), targets.skipped
		note := fmt.Sprintf("checked %d of at least %d workspace files (discovery limit); pass files to check the rest", checkedFiles, checkedFiles+skippedFiles)
		for i := range servers {
			switch {
			case servers[i].Status == engine.StatusClean:
				servers[i].Status = engine.StatusUnknown
				servers[i].Reason = note
				anyUnknown = true
			case servers[i].Reason == "":
				servers[i].Reason = note
			}
		}
	}

	// Read current text of all checked files via os.Root for ContextLine + LCS delta.
	currentTexts := make(map[string]string, len(targetAbs))
	root, rootErr := os.OpenRoot(ws)
	if rootErr == nil {
		defer func() {
			_ = root.Close()
		}()
	}
	for i, absPath := range targetAbs {
		disp := targetRel[i]
		if text, readErr := readWorkspaceFileWithRoot(root, ws, absPath, snapshot.DefaultMaxFileBytes); readErr == nil {
			currentTexts[disp] = text
		}
	}

	linesByFile := make(map[string][]string, len(currentTexts))
	for i := range allDiags {
		if allDiags[i].ContextLine == "" {
			lines, cached := linesByFile[allDiags[i].File]
			if !cached {
				if txt, ok := currentTexts[allDiags[i].File]; ok {
					lines = splitFileLines(txt)
				}
				linesByFile[allDiags[i].File] = lines
			}
			if allDiags[i].Line >= 1 && allDiags[i].Line <= len(lines) {
				allDiags[i].ContextLine = strings.TrimSpace(lines[allDiags[i].Line-1])
			}
		} else {
			allDiags[i].ContextLine = strings.TrimSpace(allDiags[i].ContextLine)
		}
	}

	sortEngineDiagnostics(allDiags)

	if req.CaptureBaseline {
		snap, snapErr := snapshot.CaptureWithOptions(reqCtx, ws, targetRel, snapshot.CaptureOptions{Trusted: trusted})
		if snapErr != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			m.logger.Warn("capture workspace snapshot failed", "workspace", ws, "err", snapErr)
		}
		checked := make(map[string]struct{}, len(targetRel))
		for _, rel := range targetRel {
			checked[rel] = struct{}{}
		}
		m.storeBaseline(ws, session, &workspaceBaseline{
			snap:        snap,
			diagnostics: slices.Clone(allDiags),
			fileTexts:   currentTexts,
			files:       slices.Clone(targetAbs),
			checked:     checked,
		}, explicitRel)
	}

	working := allDiags
	filteredPreExisting := 0
	if !req.CaptureBaseline && mode == "delta" && baseline != nil {
		diffRes := delta.Diff(baseline.diagnostics, allDiags, baseline.fileTexts, currentTexts)
		working = diffRes.New
		filteredPreExisting = diffRes.FilteredPreExisting
	}

	filtered := filterDiagnosticsBySeverity(working, req.IncludeWarnings)

	maxDiags := clampLimit(req.MaxDiagnostics, defaultMaxDiagnostics, maxDiagnosticsCap)
	totalCount := len(filtered)
	truncated := false
	if len(filtered) > maxDiags {
		filtered = filtered[:maxDiags]
		truncated = true
	}

	var status engine.DiagnosticStatus
	switch {
	case len(filtered) > 0:
		status = engine.StatusFound
	case anyUnknown:
		status = engine.StatusUnknown
	case anySettled:
		status = engine.StatusClean
	default:
		status = engine.StatusUnknown
	}

	res := &engine.DiagnosticsResult{
		Success:             true,
		Workspace:           ws,
		Status:              status,
		Mode:                mode,
		Diagnostics:         filtered,
		TotalCount:          totalCount,
		Truncated:           truncated,
		FilteredPreExisting: filteredPreExisting,
		CheckedFiles:        checkedFiles,
		SkippedFiles:        skippedFiles,
		Servers:             servers,
		DurationMs:          time.Since(start).Milliseconds(),
	}
	res.Normalize()
	return res, nil
}

// Definition resolves definition locations for the symbol identified by {file, line, symbol}
// (or optional 1-based column), filters ignored paths, and enriches each hit with
// EnclosingSymbol and a ±ContextLines inline snippet.
func (m *Manager) Definition(ctx context.Context, req engine.LocationRequest) (*engine.LocationsResult, error) {
	start := time.Now()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	ws, err := ResolveWorkspace(req.Workspace, req.File)
	if err != nil {
		return nil, err
	}
	absFile, dispFile, err := ResolveFile(ws, req.File)
	if err != nil {
		return nil, err
	}
	lang, ok := lsp.LanguageForFile(absFile)
	if !ok {
		return nil, ferr.New(ferr.CodeServerUnavailable, fmt.Sprintf("no language server configured for %s", filepath.Base(absFile)))
	}
	pos, err := resolvePositionInWorkspace(ws, absFile, dispFile, req.Line, req.Symbol, req.Column)
	if err != nil {
		return nil, err
	}

	reqCtx, cancel := context.WithTimeout(ctx, m.requestTimeout(req.TimeoutMs))
	defer cancel()

	client, release, err := m.getOrStartClient(reqCtx, ws, lang)
	if err != nil {
		return nil, err
	}
	defer release()
	m.recordRecentFiles(ws, lang, []string{absFile})

	locs, err := client.Definition(reqCtx, absFile, pos.LSP)
	if err != nil {
		return nil, err
	}

	filtered := m.filterAndDedupeLocations(reqCtx, ws, locs, m.isWorkspaceTrusted(ws))
	radius := m.resolveContextLines(req.ContextLines)
	hits := m.enrichLocations(reqCtx, client, filtered, radius)

	res := &engine.LocationsResult{
		Success:            true,
		Workspace:          ws,
		ResolvedSymbol:     pos.Symbol,
		ResolvedLine:       pos.Line,
		ResolvedColumn:     pos.Column,
		Hits:               hits,
		TotalCount:         len(hits),
		IndexingIncomplete: client.IsIndexing(),
		Server:             client.ServerName(),
		DurationMs:         time.Since(start).Milliseconds(),
	}
	res.Normalize()
	return res, nil
}

// References finds references to the symbol identified by {file, line, symbol}, filters
// gitignored and noise directories, enriches each hit with EnclosingSymbol and a
// ±ContextLines inline snippet, and caps results at MaxResults (default 50, max 500).
func (m *Manager) References(ctx context.Context, req engine.ReferencesRequest) (*engine.LocationsResult, error) {
	start := time.Now()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	ws, err := ResolveWorkspace(req.Workspace, req.File)
	if err != nil {
		return nil, err
	}
	absFile, dispFile, err := ResolveFile(ws, req.File)
	if err != nil {
		return nil, err
	}
	lang, ok := lsp.LanguageForFile(absFile)
	if !ok {
		return nil, ferr.New(ferr.CodeServerUnavailable, fmt.Sprintf("no language server configured for %s", filepath.Base(absFile)))
	}
	pos, err := resolvePositionInWorkspace(ws, absFile, dispFile, req.Line, req.Symbol, req.Column)
	if err != nil {
		return nil, err
	}

	reqCtx, cancel := context.WithTimeout(ctx, m.requestTimeout(req.TimeoutMs))
	defer cancel()

	client, release, err := m.getOrStartClient(reqCtx, ws, lang)
	if err != nil {
		return nil, err
	}
	defer release()
	m.recordRecentFiles(ws, lang, []string{absFile})

	locs, err := client.References(reqCtx, absFile, pos.LSP, req.IncludeDeclaration)
	if err != nil {
		return nil, err
	}

	filtered := m.filterAndDedupeLocations(reqCtx, ws, locs, m.isWorkspaceTrusted(ws))
	sortResolvedLocations(filtered)

	maxResults := clampLimit(req.MaxResults, defaultMaxReferences, maxResultsCap)
	totalCount := len(filtered)
	truncated := false
	if len(filtered) > maxResults {
		filtered = filtered[:maxResults]
		truncated = true
	}

	radius := m.resolveContextLines(req.ContextLines)
	hits := m.enrichLocations(reqCtx, client, filtered, radius)

	res := &engine.LocationsResult{
		Success:            true,
		Workspace:          ws,
		ResolvedSymbol:     pos.Symbol,
		ResolvedLine:       pos.Line,
		ResolvedColumn:     pos.Column,
		Hits:               hits,
		TotalCount:         totalCount,
		Truncated:          truncated,
		IndexingIncomplete: client.IsIndexing(),
		Server:             client.ServerName(),
		DurationMs:         time.Since(start).Milliseconds(),
	}
	res.Normalize()
	return res, nil
}

// Hover returns formatted type signature and documentation text for the symbol at
// {file, line, symbol} (or explicit 1-based column).
func (m *Manager) Hover(ctx context.Context, req engine.LocationRequest) (*engine.HoverResult, error) {
	start := time.Now()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	ws, err := ResolveWorkspace(req.Workspace, req.File)
	if err != nil {
		return nil, err
	}
	absFile, dispFile, err := ResolveFile(ws, req.File)
	if err != nil {
		return nil, err
	}
	lang, ok := lsp.LanguageForFile(absFile)
	if !ok {
		return nil, ferr.New(ferr.CodeServerUnavailable, fmt.Sprintf("no language server configured for %s", filepath.Base(absFile)))
	}
	pos, err := resolvePositionInWorkspace(ws, absFile, dispFile, req.Line, req.Symbol, req.Column)
	if err != nil {
		return nil, err
	}

	reqCtx, cancel := context.WithTimeout(ctx, m.requestTimeout(req.TimeoutMs))
	defer cancel()

	client, release, err := m.getOrStartClient(reqCtx, ws, lang)
	if err != nil {
		return nil, err
	}
	defer release()
	m.recordRecentFiles(ws, lang, []string{absFile})

	hover, err := client.Hover(reqCtx, absFile, pos.LSP)
	if err != nil {
		return nil, err
	}

	contents := ""
	if hover != nil {
		contents = hover.Text()
	}

	return &engine.HoverResult{
		Success:        true,
		Workspace:      ws,
		ResolvedSymbol: pos.Symbol,
		ResolvedLine:   pos.Line,
		ResolvedColumn: pos.Column,
		Contents:       contents,
		Server:         client.ServerName(),
		DurationMs:     time.Since(start).Milliseconds(),
	}, nil
}

// Symbols returns either a file's symbol outline (document mode when req.File != "") or
// ranked workspace symbols (workspace mode when req.Query != "") combining LSP symbol
// candidates with identifier-splitting BM25 and optional RRF hybrid Scorer ranking.
func (m *Manager) Symbols(ctx context.Context, req engine.SymbolsRequest) (*engine.SymbolsResult, error) {
	start := time.Now()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	fileTrim := strings.TrimSpace(req.File)
	queryTrim := strings.TrimSpace(req.Query)
	if fileTrim == "" && queryTrim == "" {
		return nil, ferr.New(ferr.CodeInvalidRequest, "either file or query is required")
	}
	if fileTrim != "" && queryTrim != "" {
		return nil, ferr.New(ferr.CodeInvalidRequest, "file and query are mutually exclusive")
	}

	if fileTrim != "" {
		return m.documentSymbols(ctx, req, fileTrim, start)
	}
	return m.workspaceSymbols(ctx, req, queryTrim, start)
}

func (m *Manager) documentSymbols(ctx context.Context, req engine.SymbolsRequest, file string, start time.Time) (*engine.SymbolsResult, error) {
	ws, err := ResolveWorkspace(req.Workspace, file)
	if err != nil {
		return nil, err
	}
	absFile, dispFile, err := ResolveFile(ws, file)
	if err != nil {
		return nil, err
	}
	lang, ok := lsp.LanguageForFile(absFile)
	if !ok {
		return nil, ferr.New(ferr.CodeServerUnavailable, fmt.Sprintf("no language server configured for %s", filepath.Base(absFile)))
	}

	reqCtx, cancel := context.WithTimeout(ctx, m.requestTimeout(req.TimeoutMs))
	defer cancel()

	client, release, err := m.getOrStartClient(reqCtx, ws, lang)
	if err != nil {
		return nil, err
	}
	defer release()
	m.recordRecentFiles(ws, lang, []string{absFile})

	syms, err := m.documentSymbolsFor(reqCtx, client, absFile)
	if err != nil {
		return nil, err
	}

	hits := make([]engine.SymbolHit, 0, len(syms))
	for _, s := range syms {
		hits = append(hits, lspSymbolToHit(dispFile, s))
	}

	maxResults := maxResultsCap
	if req.MaxResults > 0 {
		maxResults = min(req.MaxResults, maxResultsCap)
	}
	totalCount := len(hits)
	truncated := false
	if len(hits) > maxResults {
		hits = hits[:maxResults]
		truncated = true
	}

	if req.ContextLines > 0 {
		radius := min(req.ContextLines, maxContextRadius)
		if text, readErr := readBoundedText(ws, absFile, snapshot.DefaultMaxFileBytes); readErr == nil {
			lines := splitFileLines(text)
			for i := range hits {
				hits[i].Snippet = extractSnippetFromLines(lines, hits[i].Line, radius)
			}
		}
	}

	res := &engine.SymbolsResult{
		Success:            true,
		Workspace:          ws,
		Mode:               "document",
		Symbols:            hits,
		TotalCount:         totalCount,
		Truncated:          truncated,
		IndexingIncomplete: client.IsIndexing(),
		Source:             "lsp",
		DurationMs:         time.Since(start).Milliseconds(),
	}
	res.Normalize()
	return res, nil
}

func (m *Manager) workspaceSymbols(ctx context.Context, req engine.SymbolsRequest, query string, start time.Time) (*engine.SymbolsResult, error) {
	ws, err := ResolveWorkspace(req.Workspace)
	if err != nil {
		return nil, err
	}

	reqCtx, cancel := context.WithTimeout(ctx, m.requestTimeout(req.TimeoutMs))
	defer cancel()

	langs := m.workspaceLanguages(ws)
	if len(langs) == 0 {
		res := &engine.SymbolsResult{
			Success:    true,
			Workspace:  ws,
			Mode:       "workspace",
			Symbols:    []engine.SymbolHit{},
			TotalCount: 0,
			Source:     "lsp",
			DurationMs: time.Since(start).Milliseconds(),
		}
		res.Normalize()
		return res, nil
	}

	type rawCandidate struct {
		absPath string
		hit     engine.SymbolHit
	}

	trusted := m.isWorkspaceTrusted(ws)
	dispCache := newDisplayPathCache(ws)
	rawCandidates := make([]rawCandidate, 0)
	fromWorkspaceLSP := false
	indexingIncomplete := false
	startedCount := 0
	var lastErr error
	var untrustedLangs []string

	for _, lang := range langs {
		client, release, err := m.getOrStartClient(reqCtx, ws, lang)
		if err != nil {
			if code, ok := ferr.CodeOf(err); ok && code == ferr.CodeWorkspaceUntrusted {
				// A language whose server is an untrusted project-local binary (a .venv or node_modules
				// install) is left out; the other languages of the workspace are still searched.
				untrustedLangs = append(untrustedLangs, lang)
				lastErr = err
				continue
			}
			lastErr = err
			continue
		}
		startedCount++
		indexingIncomplete = indexingIncomplete || client.IsIndexing()

		wsSyms, wsErr := client.WorkspaceSymbols(reqCtx, query)
		lspHit := wsErr == nil && len(wsSyms) > 0
		if lspHit {
			fromWorkspaceLSP = true
			for _, s := range wsSyms {
				absPath, pathErr := lsp.URIToPath(s.URI)
				if pathErr != nil || absPath == "" {
					continue
				}
				rawCandidates = append(rawCandidates, rawCandidate{
					absPath: absPath,
					hit:     lspSymbolToHit(dispCache.display(absPath), s),
				})
			}
		}
		// A server that has not loaded the project yet (typescript, pyright) answers workspace/symbol with
		// nothing or with an incidental hit, so the outline of every candidate file is read as well whenever the
		// server found nothing or a ranking step needs the whole candidate set.
		if !lspHit || m.scorer != nil {
			fallbackFiles, capped := m.symbolFallbackFiles(reqCtx, ws, lang, trusted)
			if capped {
				indexingIncomplete = true
			}
			for _, f := range fallbackFiles {
				if reqCtx.Err() != nil {
					indexingIncomplete = true
					break
				}
				docSyms, docErr := m.documentSymbolsFor(reqCtx, client, f)
				if docErr != nil {
					continue
				}
				disp := dispCache.display(f)
				for _, s := range docSyms {
					rawCandidates = append(rawCandidates, rawCandidate{
						absPath: f,
						hit:     lspSymbolToHit(disp, s),
					})
				}
			}
		}
		release()
	}

	if startedCount == 0 && lastErr != nil {
		return nil, lastErr
	}
	if len(untrustedLangs) > 0 {
		indexingIncomplete = true
	}

	paths := make([]string, len(rawCandidates))
	for i, c := range rawCandidates {
		paths[i] = c.absPath
	}
	ignored := FilterIgnoredPaths(reqCtx, ws, paths, trusted)

	type dedupeKey struct {
		file string
		name string
		kind string
		line int
	}
	seen := make(map[dedupeKey]struct{}, len(rawCandidates))
	docs := make([]symsearch.Document, 0, len(rawCandidates))
	absByDisplay := make(map[string]string, len(rawCandidates))

	for _, c := range rawCandidates {
		if ignored[c.absPath] {
			continue
		}
		dk := dedupeKey{file: c.hit.File, name: c.hit.Name, kind: c.hit.Kind, line: c.hit.Line}
		if _, dup := seen[dk]; dup {
			continue
		}
		seen[dk] = struct{}{}
		absByDisplay[c.hit.File] = c.absPath
		docs = append(docs, symsearch.Document{
			ID:     fmt.Sprintf("%s:%d:%s:%s", c.hit.File, c.hit.Line, c.hit.Kind, c.hit.Name),
			Symbol: c.hit,
			Text:   symsearch.FormatSymbolText(c.hit),
		})
	}

	maxResults := clampLimit(req.MaxResults, defaultMaxSymbols, maxResultsCap)
	idx := symsearch.Build(docs)
	var ranked []engine.SymbolHit
	var totalCount int
	source := "bm25"

	if m.scorer != nil {
		ranked, totalCount = idx.SearchHybridWithTotal(query, maxResults, m.scorer, symsearch.DefaultRRFK)
		source = "hybrid"
		if len(ranked) == 0 && len(docs) > 0 && fromWorkspaceLSP {
			totalCount = len(docs)
			ranked = docsToHits(docs[:min(len(docs), maxResults)])
			source = "lsp"
		}
	} else {
		ranked, totalCount = idx.SearchWithTotal(query, maxResults)
		if len(ranked) == 0 && len(docs) > 0 && fromWorkspaceLSP {
			totalCount = len(docs)
			ranked = docsToHits(docs[:min(len(docs), maxResults)])
			source = "lsp"
		}
	}
	truncated := totalCount > len(ranked)

	radius := m.resolveContextLines(req.ContextLines)
	if radius > 0 && len(ranked) > 0 {
		root, rootErr := os.OpenRoot(ws)
		if rootErr == nil {
			defer func() {
				_ = root.Close()
			}()
		}
		linesCache := make(map[string][]string)
		for i := range ranked {
			absPath := absByDisplay[ranked[i].File]
			if absPath == "" {
				continue
			}
			lines := cachedFileLines(root, ws, linesCache, absPath, ranked[i].File)
			ranked[i].Snippet = extractSnippetFromLines(lines, ranked[i].Line, radius)
		}
	}

	res := &engine.SymbolsResult{
		Success:            true,
		Workspace:          ws,
		Mode:               "workspace",
		Symbols:            ranked,
		TotalCount:         totalCount,
		Truncated:          truncated,
		IndexingIncomplete: indexingIncomplete,
		UntrustedLanguages: untrustedLangs,
		Source:             source,
		DurationMs:         time.Since(start).Milliseconds(),
	}
	res.Normalize()
	return res, nil
}

// WorkspaceStatus reports workspace trust, daemon mode, build version, idle-eviction
// settings, live/evicted/available/unavailable language server state, and available host
// languages for the workspace.
func (m *Manager) WorkspaceStatus(ctx context.Context, req engine.StatusRequest) (*engine.StatusResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	ws, err := ResolveWorkspace(req.Workspace)
	if err != nil {
		return nil, err
	}

	trusted := m.isWorkspaceTrusted(ws)
	detected := lsp.DetectWorkspaceLanguages(ws)

	type entrySnapshot struct {
		client    *lsp.Client
		resolved  lsp.ResolvedServer
		state     string
		evictedAt time.Time
		lastError string
	}

	tracked := make(map[string]entrySnapshot)
	langSet := make(map[string]struct{}, len(detected))
	for _, l := range detected {
		langSet[l] = struct{}{}
	}

	m.mu.Lock()
	for key, entry := range m.servers {
		if key.workspace != ws {
			continue
		}
		tracked[key.language] = entrySnapshot{
			client:    entry.client,
			resolved:  entry.resolved,
			state:     entry.state,
			evictedAt: entry.evictedAt,
			lastError: entry.lastError,
		}
		langSet[key.language] = struct{}{}
	}
	m.mu.Unlock()

	langs := make([]string, 0, len(langSet))
	for l := range langSet {
		langs = append(langs, l)
	}
	slices.Sort(langs)

	servers := make([]engine.ServerInfo, 0, len(langs))
	availSet := make(map[string]struct{})

	for _, lang := range langs {
		spec, _ := lsp.SpecForLanguage(lang)
		snap, hasEntry := tracked[lang]

		if hasEntry && snap.state == "running" && snap.client != nil && !isClientDead(snap.client) {
			idleSec := max(int64(time.Since(snap.client.LastActivity()).Seconds()), 0)
			name := snap.client.ServerName()
			if name == "" {
				name = spec.Name
			}
			servers = append(servers, engine.ServerInfo{
				Language:       lang,
				Name:           name,
				Workspace:      ws,
				State:          "running",
				Binary:         snap.resolved.Binary,
				Source:         string(snap.resolved.Source),
				Trusted:        trusted,
				Indexing:       snap.client.IsIndexing(),
				OpenDocuments:  snap.client.OpenDocCount(),
				SettleStrategy: string(snap.client.SettleStrategy()),
				IdleSeconds:    idleSec,
				LastError:      snap.lastError,
			})
			availSet[lang] = struct{}{}
			continue
		}

		resolved, resolveErr := lsp.ResolveBinary(ctx, spec, ws, trusted, m.managedBinDir, m.lookPath)
		if resolveErr == nil {
			availSet[lang] = struct{}{}
		} else {
			m.logger.Warn("language server unavailable during status check", "workspace", ws, "language", lang, "err", resolveErr)
		}

		if hasEntry && (snap.state == "evicted" || snap.state == "stopped" || (snap.state == "running" && (snap.client == nil || isClientDead(snap.client)))) {
			state := snap.state
			if state == "running" {
				state = "stopped"
			}
			name := snap.resolved.Name
			if name == "" {
				name = resolved.Name
			}
			if name == "" {
				name = spec.Name
			}
			bin := snap.resolved.Binary
			src := string(snap.resolved.Source)
			settle := string(snap.resolved.Settle)
			if resolveErr == nil {
				if bin == "" {
					bin = resolved.Binary
				}
				if src == "" {
					src = string(resolved.Source)
				}
				if settle == "" {
					settle = string(resolved.Settle)
				}
			}
			var idleSec int64
			if !snap.evictedAt.IsZero() {
				idleSec = max(int64(time.Since(snap.evictedAt).Seconds()), 0)
			}
			lastErr := snap.lastError
			if lastErr == "" && resolveErr != nil {
				lastErr = sanitizePublicError(resolveErr, "language server unavailable")
			}
			servers = append(servers, engine.ServerInfo{
				Language:       lang,
				Name:           name,
				Workspace:      ws,
				State:          state,
				Binary:         bin,
				Source:         src,
				Trusted:        trusted,
				SettleStrategy: settle,
				IdleSeconds:    idleSec,
				LastError:      lastErr,
			})
			continue
		}

		if resolveErr == nil {
			servers = append(servers, engine.ServerInfo{
				Language:       lang,
				Name:           resolved.Name,
				Workspace:      ws,
				State:          "available",
				Binary:         resolved.Binary,
				Source:         string(resolved.Source),
				Trusted:        trusted,
				SettleStrategy: string(resolved.Settle),
			})
		} else {
			servers = append(servers, engine.ServerInfo{
				Language:       lang,
				Name:           spec.Name,
				Workspace:      ws,
				State:          "unavailable",
				Trusted:        trusted,
				SettleStrategy: string(spec.Settle),
				LastError:      sanitizePublicError(resolveErr, "language server unavailable"),
			})
		}
	}

	// Probe all registry languages to populate AvailableLanguages consistently.
	for _, spec := range lsp.DefaultRegistry() {
		if _, already := availSet[spec.Language]; already {
			continue
		}
		if _, err := lsp.ResolveBinary(ctx, spec, ws, trusted, m.managedBinDir, m.lookPath); err == nil {
			availSet[spec.Language] = struct{}{}
		}
	}

	available := make([]string, 0, len(availSet))
	for l := range availSet {
		available = append(available, l)
	}
	slices.Sort(available)

	res := &engine.StatusResult{
		Success:            true,
		Workspace:          ws,
		Trusted:            trusted,
		Daemon:             m.daemonMode,
		Version:            version.Version,
		IdleEvictSeconds:   int64(m.cfg.IdleEvict.Seconds()),
		Servers:            servers,
		AvailableLanguages: available,
	}
	res.Normalize()
	return res, nil
}

func (m *Manager) getOrStartClient(ctx context.Context, workspace, language string) (*lsp.Client, func(), error) {
	spec, ok := lsp.SpecForLanguage(language)
	if !ok {
		return nil, nil, ferr.New(ferr.CodeServerUnavailable, fmt.Sprintf("unsupported language: %s", language))
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}

	key := serverKey{workspace: workspace, language: spec.Language}

	var (
		entry          *serverEntry
		flight         *startFlight
		toShutdown     *lsp.Client
		trustedChecked bool
		trusted        bool
	)

	for {
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return nil, nil, ferr.New(ferr.CodeInternal, "workspace manager is closed")
		}
		entry = m.servers[key]
		if entry == nil {
			entry = &serverEntry{}
			m.servers[key] = entry
		}

		// Singleflight wait: if another goroutine is starting/replacing this server,
		// release m.mu and select on flight completion or caller ctx cancellation.
		if entry.starting != nil {
			waitFlight := entry.starting
			m.mu.Unlock()
			select {
			case <-waitFlight.done:
				if waitFlight.err != nil &&
					!errors.Is(waitFlight.err, context.Canceled) &&
					!errors.Is(waitFlight.err, context.DeadlineExceeded) {
					return nil, nil, waitFlight.err
				}
				continue
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			}
		}

		// Reuse cached live client unless trust was revoked for a project-local server.
		if entry.client != nil && !isClientDead(entry.client) {
			if entry.resolved.Source == lsp.SourceProjectLocal {
				if !trustedChecked {
					m.mu.Unlock()
					trusted = m.isWorkspaceTrusted(workspace)
					trustedChecked = true
					continue
				}
				if !trusted {
					toShutdown = entry.client
					entry.client = nil
					entry.state = "stopped"
					flight = &startFlight{done: make(chan struct{})}
					entry.starting = flight
					m.mu.Unlock()
					break
				}
			}
			entry.inFlight++
			c := entry.client
			m.mu.Unlock()
			return c, m.makeReleaseFunc(entry), nil
		}

		// Missing or dead client: claim the startup slot.
		if entry.client != nil {
			entry.client = nil
			if entry.state == "running" {
				entry.state = "stopped"
			}
		}
		flight = &startFlight{done: make(chan struct{})}
		entry.starting = flight
		m.mu.Unlock()
		break
	}

	finished := false
	finishFlight := func(err error) {
		if finished {
			return
		}
		finished = true
		flight.err = err
		m.mu.Lock()
		if entry.starting == flight {
			entry.starting = nil
		}
		m.mu.Unlock()
		close(flight.done)
	}
	defer func() {
		if !finished {
			finishFlight(ferr.New(ferr.CodeInternal, "language server startup aborted"))
		}
	}()

	if toShutdown != nil {
		shutCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
		if err := toShutdown.Shutdown(shutCtx); err != nil {
			m.logger.Warn("shutdown revoked project-local language server failed", "workspace", workspace, "language", spec.Language, "err", err)
		}
		cancel()
	}

	if err := ctx.Err(); err != nil {
		finishFlight(err)
		return nil, nil, err
	}

	if !trustedChecked {
		trusted = m.isWorkspaceTrusted(workspace)
	}
	resolved, err := lsp.ResolveBinary(ctx, spec, workspace, trusted, m.managedBinDir, m.lookPath)
	if err != nil {
		m.logger.Warn("resolve language server binary failed", "workspace", workspace, "language", spec.Language, "err", err)
		m.mu.Lock()
		entry.lastError = sanitizePublicError(err, "language server unavailable")
		m.mu.Unlock()
		finishFlight(err)
		return nil, nil, err
	}

	var client *lsp.Client
	if m.clientFactory != nil {
		client, err = m.clientFactory(ctx, spec, resolved, workspace)
	} else {
		client, err = lsp.StartClient(ctx, resolved, workspace, m.cfg)
	}
	if err != nil {
		m.logger.Warn("start language server failed", "workspace", workspace, "language", spec.Language, "server", resolved.Name, "err", err)
		m.mu.Lock()
		entry.lastError = sanitizePublicError(err, "language server failed to start")
		if entry.state == "running" {
			entry.state = "stopped"
		}
		m.mu.Unlock()
		finishFlight(err)
		return nil, nil, err
	}

	m.mu.Lock()
	if m.closed {
		closedErr := ferr.New(ferr.CodeInternal, "workspace manager is closed")
		flight.err = closedErr
		if entry.starting == flight {
			entry.starting = nil
		}
		finished = true
		m.mu.Unlock()
		close(flight.done)
		shutCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
		_ = client.Shutdown(shutCtx)
		cancel()
		return nil, nil, closedErr
	}
	entry.client = client
	entry.resolved = resolved
	entry.state = "running"
	entry.evictedAt = time.Time{}
	entry.lastError = ""
	entry.inFlight++
	if entry.starting == flight {
		entry.starting = nil
	}
	finished = true
	m.mu.Unlock()
	close(flight.done)

	return client, m.makeReleaseFunc(entry), nil
}

func (m *Manager) makeReleaseFunc(entry *serverEntry) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			m.mu.Lock()
			if entry.inFlight > 0 {
				entry.inFlight--
			}
			m.mu.Unlock()
		})
	}
}

func (m *Manager) runIdleEvictor(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.evictIdle(ctx)
		}
	}
}

func (m *Manager) evictIdle(ctx context.Context) {
	now := time.Now()
	var toShutdown []*lsp.Client

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	for key, entry := range m.servers {
		if entry.state != "running" || entry.client == nil || entry.inFlight > 0 {
			continue
		}
		if isClientDead(entry.client) {
			entry.client = nil
			entry.state = "stopped"
			continue
		}
		if now.Sub(entry.client.LastActivity()) >= m.cfg.IdleEvict {
			toShutdown = append(toShutdown, entry.client)
			entry.client = nil
			entry.state = "evicted"
			entry.evictedAt = now
			m.logger.Debug("evicted idle language server", "workspace", key.workspace, "language", key.language)
		}
	}
	m.mu.Unlock()

	for _, c := range toShutdown {
		shutCtx, cancel := context.WithTimeout(ctx, shutdownTimeout)
		if err := c.Shutdown(shutCtx); err != nil {
			m.logger.Debug("error shutting down evicted language server", "server", c.ServerName(), "err", err)
		}
		cancel()
	}
}

func (m *Manager) checkLanguageDiagnostics(
	ctx context.Context,
	workspace string,
	language string,
	files []string,
	timeout time.Duration,
) (res langDiagResult) {
	start := time.Now()
	spec, _ := lsp.SpecForLanguage(language)

	client, release, err := m.getOrStartClient(ctx, workspace, language)
	if err != nil {
		if code, ok := ferr.CodeOf(err); ok && code == ferr.CodeWorkspaceUntrusted {
			res.fatalErr = err
			res.status = engine.ServerCheckStatus{
				Language:   language,
				Server:     spec.Name,
				Status:     engine.StatusUnknown,
				DurationMs: time.Since(start).Milliseconds(),
				Reason:     sanitizePublicError(err, "workspace untrusted for project-local server"),
			}
			return res
		}
		m.logger.Warn("language server unavailable for diagnostics", "workspace", workspace, "language", language, "err", err)
		res.status = engine.ServerCheckStatus{
			Language:   language,
			Server:     spec.Name,
			Status:     engine.StatusUnknown,
			DurationMs: time.Since(start).Milliseconds(),
			Reason:     sanitizePublicError(err, "language server unavailable"),
		}
		return res
	}
	defer release()
	m.recordRecentFiles(workspace, language, files)

	outcome, err := client.CheckDiagnostics(ctx, files, timeout)
	if err != nil {
		if code, ok := ferr.CodeOf(err); ok && (code == ferr.CodeNotFound || code == ferr.CodeInvalidRequest) {
			res.fatalErr = err
			return res
		}
		m.logger.Warn("diagnostics check failed", "workspace", workspace, "language", language, "server", client.ServerName(), "err", err)
		res.status = engine.ServerCheckStatus{
			Language:     language,
			Server:       client.ServerName(),
			Status:       engine.StatusUnknown,
			SettleMethod: string(client.SettleStrategy()),
			DurationMs:   time.Since(start).Milliseconds(),
			Reason:       sanitizePublicError(err, "diagnostics check failed"),
		}
		return res
	}

	var engStatus engine.DiagnosticStatus
	switch outcome.Status {
	case lsp.StatusFound:
		engStatus = engine.StatusFound
	case lsp.StatusClean:
		engStatus = engine.StatusClean
	default:
		engStatus = engine.StatusUnknown
	}

	res.status = engine.ServerCheckStatus{
		Language:     language,
		Server:       outcome.Server,
		Status:       engStatus,
		SettleMethod: outcome.SettleMethod,
		DurationMs:   outcome.Duration.Milliseconds(),
		Reason:       outcome.Reason,
	}

	if len(outcome.Diagnostics) > 0 {
		dispCache := newDisplayPathCache(workspace)
		res.diags = make([]engine.Diagnostic, 0, len(outcome.Diagnostics))
		for _, fd := range outcome.Diagnostics {
			res.diags = append(res.diags, engine.Diagnostic{
				File:        dispCache.display(fd.File),
				Line:        fd.Line,
				Column:      fd.Column,
				EndLine:     fd.EndLine,
				EndColumn:   fd.EndColumn,
				Severity:    fd.Severity,
				Code:        fd.Code,
				Source:      fd.Source,
				Message:     fd.Message,
				ContextLine: strings.TrimSpace(fd.ContextLine),
			})
		}
	}
	return res
}

// diagnosticTargets is the set of files a diagnostics call checks.
type diagnosticTargets struct {
	abs, rel []string
	// vanished lists source files recorded in the baseline that no longer exist. They are not checked, but the
	// files that depended on them are.
	vanished []string
	// skipped counts the workspace files left unchecked because discovery stopped at its limit (a lower bound).
	skipped int
}

func (m *Manager) resolveDiagnosticTargets(
	ctx context.Context,
	workspace string,
	req engine.DiagnosticsRequest,
	baseline *workspaceBaseline,
	trusted bool,
) (diagnosticTargets, error) {
	requested := req.Files
	captureBaseline := req.CaptureBaseline
	if len(requested) > 0 {
		absList := make([]string, 0, len(requested))
		relList := make([]string, 0, len(requested))
		var vanished []string
		seen := make(map[string]struct{}, len(requested))
		for _, raw := range requested {
			absPath, relPath, err := ResolveFile(workspace, raw)
			if err != nil {
				if code, _ := ferr.CodeOf(err); req.TolerateMissingFiles && code == ferr.CodeNotFound {
					// A file about to be created or just deleted has nothing to check itself, but the files
					// around it still can break (or be fixed) by it.
					if missing, ok := resolveMissingFile(workspace, raw); ok {
						if _, supported := lsp.LanguageForFile(missing); supported && !slices.Contains(vanished, missing) {
							vanished = append(vanished, missing)
						}
						continue
					}
				}
				return diagnosticTargets{}, err
			}
			if _, dup := seen[absPath]; dup {
				continue
			}
			seen[absPath] = struct{}{}
			absList = append(absList, absPath)
			relList = append(relList, relPath)
		}
		return diagnosticTargets{abs: absList, rel: relList, vanished: vanished}, nil
	}

	// Empty req.Files with an existing baseline: diff working tree to discover modified files.
	if !captureBaseline && baseline != nil && baseline.snap != nil {
		var vanished []string
		// The current snapshot is taken the way the baseline one was, so the two can be compared: a workspace
		// that was trusted after the baseline was captured still diffs against its filesystem-walk baseline.
		currentSnap, snapErr := snapshot.CaptureWithOptions(ctx, workspace, nil, snapshot.CaptureOptions{Trusted: trusted && baseline.snap.IsGit})
		if snapErr != nil {
			if ctx.Err() != nil {
				return diagnosticTargets{}, ctx.Err()
			}
			m.logger.Warn("capture workspace snapshot for delta diff failed", "workspace", workspace, "err", snapErr)
		} else {
			changedRels, diffErr := snapshot.DiffChangedFiles(ctx, baseline.snap, currentSnap)
			switch {
			case errors.Is(diffErr, snapshot.ErrMixedModes):
				// The baseline came from git and git is not available now (trust was withdrawn or git failed).
				// Nothing says what changed, so check the workspace the way a first check does.
				m.logger.Debug("baseline and current snapshot use different modes; checking the whole workspace", "workspace", workspace)
				return m.discoverTargets(ctx, workspace, trusted), nil
			case diffErr != nil:
				if ctx.Err() != nil {
					return diagnosticTargets{}, ctx.Err()
				}
				m.logger.Warn("diff workspace snapshot failed", "workspace", workspace, "err", diffErr)
			case len(changedRels) > 0:
				vanished = vanishedSourceFiles(workspace, changedRels)
				absList, relList := m.filterExistingLanguageFiles(ctx, workspace, changedRels, trusted)
				if len(absList) > 0 {
					return diagnosticTargets{abs: absList, rel: relList, vanished: vanished}, nil
				}
			}
		}
		if len(baseline.files) > 0 {
			absList, relList := m.filterExistingLanguageFiles(ctx, workspace, baseline.files, trusted)
			if len(absList) > 0 {
				return diagnosticTargets{abs: absList, rel: relList, vanished: vanished}, nil
			}
		}
		return diagnosticTargets{vanished: vanished}, nil
	}

	// CaptureBaseline with empty Files, or no baseline yet: inspect recent/open + discovered workspace files.
	return m.discoverTargets(ctx, workspace, trusted), nil
}

// discoverTargets lists the recently used and discovered source files of the workspace, up to the discovery limit.
func (m *Manager) discoverTargets(ctx context.Context, workspace string, trusted bool) diagnosticTargets {
	candidates := m.recentWorkspaceFiles(workspace)
	discovered := discoverWorkspaceFiles(ctx, workspace, "", maxDiscoverFiles+1, trusted)
	candidates = append(candidates, discovered...)
	absList, relList := m.filterExistingLanguageFiles(ctx, workspace, candidates, trusted)
	skipped := 0
	if len(absList) > maxDiscoverFiles {
		skipped = len(absList) - maxDiscoverFiles
		absList = absList[:maxDiscoverFiles]
		relList = relList[:maxDiscoverFiles]
	}
	return diagnosticTargets{abs: absList, rel: relList, skipped: skipped}
}

// vanishedSourceFiles returns the absolute paths of changed workspace-relative paths that are supported source
// files and no longer exist.
func vanishedSourceFiles(workspace string, changedRels []string) []string {
	var out []string
	for _, rel := range changedRels {
		if _, ok := lsp.LanguageForFile(rel); !ok {
			continue
		}
		abs := filepath.Join(workspace, filepath.FromSlash(rel))
		if _, err := os.Lstat(abs); errors.Is(err, fs.ErrNotExist) {
			out = append(out, abs)
		}
	}
	return out
}

// withRelatedTargets adds, for every language among the targets, the files an edit of the targets can break
// (see relatedFiles). vanished files seed the search like edited ones, so a deleted file still brings in its
// neighbours and importers.
func (m *Manager) withRelatedTargets(
	ctx context.Context,
	workspace string,
	absList, relList, vanished []string,
	trusted bool,
) ([]string, []string) {
	seedsByLang := make(map[string][]string)
	for _, p := range slices.Concat(absList, vanished) {
		if lang, ok := lsp.LanguageForFile(p); ok {
			seedsByLang[lang] = append(seedsByLang[lang], p)
		}
	}
	langs := make([]string, 0, len(seedsByLang))
	for lang := range seedsByLang {
		langs = append(langs, lang)
	}
	slices.Sort(langs)

	seen := make(map[string]struct{}, len(absList))
	for _, p := range absList {
		seen[p] = struct{}{}
	}
	outAbs, outRel := slices.Clone(absList), slices.Clone(relList)
	for _, lang := range langs {
		for _, p := range m.relatedFiles(ctx, workspace, lang, seedsByLang[lang], trusted) {
			absPath, relPath, err := ResolveFile(workspace, p)
			if err != nil {
				continue
			}
			if _, dup := seen[absPath]; dup {
				continue
			}
			seen[absPath] = struct{}{}
			outAbs = append(outAbs, absPath)
			outRel = append(outRel, relPath)
		}
	}
	return outAbs, outRel
}

func (m *Manager) filterExistingLanguageFiles(ctx context.Context, workspace string, rawPaths []string, trusted bool) ([]string, []string) {
	if len(rawPaths) == 0 {
		return nil, nil
	}
	type resolvedItem struct {
		absPath string
		relPath string
	}
	resolved := make([]resolvedItem, 0, len(rawPaths))
	resolvedAbs := make([]string, 0, len(rawPaths))
	seen := make(map[string]struct{}, len(rawPaths))
	for _, raw := range rawPaths {
		absPath, relPath, err := ResolveFile(workspace, raw)
		if err != nil {
			continue
		}
		if _, ok := lsp.LanguageForFile(absPath); !ok {
			continue
		}
		if _, dup := seen[absPath]; dup {
			continue
		}
		seen[absPath] = struct{}{}
		resolved = append(resolved, resolvedItem{absPath: absPath, relPath: relPath})
		resolvedAbs = append(resolvedAbs, absPath)
	}
	if len(resolved) == 0 {
		return nil, nil
	}
	ignored := FilterIgnoredPaths(ctx, workspace, resolvedAbs, trusted)
	absList := make([]string, 0, len(resolved))
	relList := make([]string, 0, len(resolved))
	for _, item := range resolved {
		if ignored[item.absPath] {
			continue
		}
		absList = append(absList, item.absPath)
		relList = append(relList, item.relPath)
	}
	return absList, relList
}

type resolvedLocation struct {
	absPath  string
	dispPath string
	loc      lsp.Location
}

func (m *Manager) filterAndDedupeLocations(ctx context.Context, workspace string, locs []lsp.Location, trusted bool) []resolvedLocation {
	if len(locs) == 0 {
		return nil
	}
	dispCache := newDisplayPathCache(workspace)
	raw := make([]resolvedLocation, 0, len(locs))
	paths := make([]string, 0, len(locs))
	for _, loc := range locs {
		absPath, err := lsp.URIToPath(loc.URI)
		if err != nil || absPath == "" {
			continue
		}
		raw = append(raw, resolvedLocation{
			absPath:  absPath,
			dispPath: dispCache.display(absPath),
			loc:      loc,
		})
		paths = append(paths, absPath)
	}
	ignored := FilterIgnoredPaths(ctx, workspace, paths, trusted)

	type locKey struct {
		file string
		line int
		char int
	}
	seen := make(map[locKey]struct{}, len(raw))
	out := make([]resolvedLocation, 0, len(raw))
	for _, item := range raw {
		if ignored[item.absPath] {
			continue
		}
		k := locKey{file: item.dispPath, line: item.loc.Range.Start.Line, char: item.loc.Range.Start.Character}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, item)
	}
	return out
}

func (m *Manager) enrichLocations(
	ctx context.Context,
	client *lsp.Client,
	locs []resolvedLocation,
	radius int,
) []engine.LocationHit {
	hits := make([]engine.LocationHit, 0, len(locs))
	linesCache := make(map[string][]string)
	docSymsCache := make(map[string][]lsp.Symbol)

	ws := ""
	if client != nil {
		ws = client.Workspace()
	}
	var root *os.Root
	if ws != "" {
		if r, err := os.OpenRoot(ws); err == nil {
			root = r
			defer func() {
				_ = root.Close()
			}()
		}
	}

	for _, item := range locs {
		lines := cachedFileLines(root, ws, linesCache, item.absPath, item.dispPath)
		line1 := item.loc.Range.Start.Line + 1
		endLine1 := item.loc.Range.End.Line + 1
		col1 := 1
		if line1 >= 1 && line1 <= len(lines) {
			col1 = lsp.UTF16ToColumn1Based(lines[line1-1], item.loc.Range.Start.Character)
		} else if item.loc.Range.Start.Character >= 0 {
			col1 = item.loc.Range.Start.Character + 1
		}

		enclosing := m.enclosingSymbol(ctx, client, item.absPath, item.loc.Range.Start, docSymsCache)
		snippet := ""
		if radius > 0 {
			snippet = extractSnippetFromLines(lines, line1, radius)
		}

		hits = append(hits, engine.LocationHit{
			File:            item.dispPath,
			Line:            line1,
			Column:          col1,
			EndLine:         endLine1,
			EnclosingSymbol: enclosing,
			Snippet:         snippet,
		})
	}
	return hits
}

func (m *Manager) enclosingSymbol(
	ctx context.Context,
	client *lsp.Client,
	absPath string,
	pos lsp.Position,
	reqCache map[string][]lsp.Symbol,
) string {
	if client == nil || absPath == "" {
		return ""
	}
	lang, ok := lsp.LanguageForFile(absPath)
	if !ok || lang != client.Language() {
		return ""
	}

	syms, cached := reqCache[absPath]
	if !cached {
		symCtx, cancel := context.WithTimeout(ctx, enclosingSymTimeout)
		fetched, err := m.documentSymbolsFor(symCtx, client, absPath)
		cancel()
		if err != nil {
			reqCache[absPath] = nil
			return ""
		}
		syms = fetched
		reqCache[absPath] = syms
	}
	return findEnclosingSymbol(syms, pos)
}

func (m *Manager) getDocSymCache(absPath string) ([]lsp.Symbol, bool) {
	info, err := os.Stat(absPath)
	if err != nil || info.IsDir() {
		return nil, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	entry, ok := m.docSymCache[absPath]
	if !ok || !entry.modTime.Equal(info.ModTime()) || entry.size != info.Size() {
		return nil, false
	}
	m.docSymSeq++
	entry.usedSeq = m.docSymSeq
	m.docSymCache[absPath] = entry
	return entry.symbols, true
}

func (m *Manager) putDocSymCache(absPath string, syms []lsp.Symbol) {
	info, err := os.Stat(absPath)
	if err != nil || info.IsDir() {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, replacing := m.docSymCache[absPath]; !replacing && len(m.docSymCache) >= maxDocSymCacheEntries {
		var oldest string
		var oldestSeq uint64
		first := true
		for k, e := range m.docSymCache {
			if first || e.usedSeq < oldestSeq {
				oldest, oldestSeq, first = k, e.usedSeq, false
			}
		}
		delete(m.docSymCache, oldest)
	}
	m.docSymSeq++
	m.docSymCache[absPath] = docSymCacheEntry{
		modTime: info.ModTime(),
		size:    info.Size(),
		symbols: slices.Clone(syms),
		usedSeq: m.docSymSeq,
	}
}

// documentSymbolsFor returns the outline of absPath from the cache when the file is unchanged, and otherwise asks
// the language server once: concurrent callers for the same file wait for the one in-flight request instead of
// each issuing their own.
func (m *Manager) documentSymbolsFor(ctx context.Context, client *lsp.Client, absPath string) ([]lsp.Symbol, error) {
	for {
		if syms, ok := m.getDocSymCache(absPath); ok {
			return syms, nil
		}

		m.mu.Lock()
		flight, inFlight := m.docSymFlights[absPath]
		if !inFlight {
			flight = &docSymFlight{done: make(chan struct{})}
			m.docSymFlights[absPath] = flight
		}
		m.mu.Unlock()

		if inFlight {
			select {
			case <-flight.done:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			if flight.err == nil {
				return flight.symbols, nil
			}
			if ctx.Err() == nil && (errors.Is(flight.err, context.Canceled) || errors.Is(flight.err, context.DeadlineExceeded)) {
				// The caller that led the request ran out of time; this caller still has budget, so retry.
				continue
			}
			return nil, flight.err
		}

		syms, err := client.DocumentSymbols(ctx, absPath)
		if err == nil {
			m.putDocSymCache(absPath, syms)
		}
		flight.symbols, flight.err = syms, err
		m.mu.Lock()
		delete(m.docSymFlights, absPath)
		m.mu.Unlock()
		close(flight.done)
		return syms, err
	}
}

func findEnclosingSymbol(syms []lsp.Symbol, pos lsp.Position) string {
	if len(syms) == 0 {
		return ""
	}

	bestContainerIdx := -1
	bestContainerSpan := 0
	bestAnyIdx := -1
	bestAnySpan := 0

	for i, s := range syms {
		if !rangeContains(s.Range, pos) {
			continue
		}
		span := rangeLineSpan(s.Range)
		if bestAnyIdx == -1 || span < bestAnySpan {
			bestAnyIdx = i
			bestAnySpan = span
		}
		if isEnclosingSymbolKind(s.Kind) {
			if bestContainerIdx == -1 || span <= bestContainerSpan {
				bestContainerIdx = i
				bestContainerSpan = span
			}
		}
	}

	chosen := bestContainerIdx
	if chosen == -1 {
		chosen = bestAnyIdx
	}
	if chosen == -1 {
		return ""
	}
	s := syms[chosen]
	if s.ContainerName != "" {
		return s.ContainerName + "." + s.Name
	}
	return s.Name
}

func rangeContains(r lsp.Range, pos lsp.Position) bool {
	if pos.Line < r.Start.Line || pos.Line > r.End.Line {
		return false
	}
	if pos.Line == r.Start.Line && pos.Character < r.Start.Character {
		return false
	}
	if pos.Line == r.End.Line && r.End.Character > 0 && pos.Character > r.End.Character {
		return false
	}
	return true
}

func rangeLineSpan(r lsp.Range) int {
	span := r.End.Line - r.Start.Line
	if span < 0 {
		return 0
	}
	return span
}

func isEnclosingSymbolKind(kind int) bool {
	switch kind {
	case lsp.SymbolKindFunction,
		lsp.SymbolKindMethod,
		lsp.SymbolKindConstructor,
		lsp.SymbolKindClass,
		lsp.SymbolKindStruct,
		lsp.SymbolKindInterface,
		lsp.SymbolKindEnum,
		lsp.SymbolKindModule,
		lsp.SymbolKindNamespace,
		lsp.SymbolKindPackage,
		lsp.SymbolKindObject:
		return true
	default:
		return false
	}
}

func (m *Manager) isWorkspaceTrusted(workspace string) bool {
	if m.cfg.AllowUntrustedProjectBins {
		return true
	}
	if m.trust == nil {
		return false
	}
	ok, err := m.trust.IsTrusted(workspace)
	if err != nil {
		m.logger.Warn("check workspace trust failed", "workspace", workspace, "err", err)
		return false
	}
	return ok
}

func (m *Manager) recordRecentFiles(workspace, language string, files []string) {
	if len(files) == 0 {
		return
	}
	key := serverKey{workspace: workspace, language: language}
	m.mu.Lock()
	defer m.mu.Unlock()
	entry, ok := m.servers[key]
	if !ok {
		return
	}
	for _, f := range files {
		if f == "" {
			continue
		}
		if idx := slices.Index(entry.recentFiles, f); idx >= 0 {
			entry.recentFiles = slices.Delete(entry.recentFiles, idx, idx+1)
		}
		entry.recentFiles = append(entry.recentFiles, f)
	}
	if len(entry.recentFiles) > m.cfg.MaxOpenDocs {
		entry.recentFiles = entry.recentFiles[len(entry.recentFiles)-m.cfg.MaxOpenDocs:]
	}
}

func (m *Manager) recentWorkspaceFiles(workspace string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for key, entry := range m.servers {
		if key.workspace == workspace {
			out = append(out, entry.recentFiles...)
		}
	}
	return out
}

func (m *Manager) workspaceLanguages(workspace string) []string {
	detected := lsp.DetectWorkspaceLanguages(workspace)
	set := make(map[string]struct{}, len(detected))
	for _, l := range detected {
		set[l] = struct{}{}
	}
	m.mu.Lock()
	for key, entry := range m.servers {
		if key.workspace == workspace && entry.state == "running" && entry.client != nil && !isClientDead(entry.client) {
			set[key.language] = struct{}{}
		}
	}
	m.mu.Unlock()

	out := make([]string, 0, len(set))
	for l := range set {
		out = append(out, l)
	}
	slices.Sort(out)
	return out
}

// symbolFallbackFiles lists the files whose outlines are read to answer a workspace symbol query for language:
// recently used files first, then files changed since the baseline, then every other file of the language found
// in the workspace. capped is true when more files exist than maxSymbolFallbackFiles.
func (m *Manager) symbolFallbackFiles(ctx context.Context, workspace, language string, trusted bool) (files []string, capped bool) {
	var candidates []string
	seen := make(map[string]struct{})
	add := func(p string) {
		if p == "" {
			return
		}
		absPath, _, err := ResolveFile(workspace, p)
		if err != nil {
			return
		}
		lang, ok := lsp.LanguageForFile(absPath)
		if !ok || lang != language {
			return
		}
		if _, dup := seen[absPath]; dup {
			return
		}
		seen[absPath] = struct{}{}
		candidates = append(candidates, absPath)
	}

	var (
		recent        []string
		baselineSnap  *snapshot.Snapshot
		baselineFiles []string
	)
	m.mu.Lock()
	if entry, ok := m.servers[serverKey{workspace: workspace, language: language}]; ok {
		recent = slices.Clone(entry.recentFiles)
	}
	if baseline := m.latestBaselineLocked(workspace); baseline != nil {
		baselineSnap = baseline.snap
		baselineFiles = slices.Clone(baseline.files)
	}
	m.mu.Unlock()

	for _, f := range recent {
		add(f)
	}

	if baselineSnap != nil {
		curSnap, snapErr := snapshot.CaptureWithOptions(ctx, workspace, nil, snapshot.CaptureOptions{Trusted: trusted && baselineSnap.IsGit})
		if snapErr != nil {
			if ctx.Err() == nil {
				m.logger.Warn("capture workspace snapshot for symbol fallback failed", "workspace", workspace, "err", snapErr)
			}
		} else {
			changed, diffErr := snapshot.DiffChangedFiles(ctx, baselineSnap, curSnap)
			if diffErr != nil {
				if ctx.Err() == nil && !errors.Is(diffErr, snapshot.ErrMixedModes) {
					m.logger.Warn("diff workspace snapshot for symbol fallback failed", "workspace", workspace, "err", diffErr)
				}
			} else {
				for _, rel := range changed {
					add(rel)
				}
			}
		}
	}
	for _, f := range baselineFiles {
		add(f)
	}

	// Always add the rest of the workspace: files touched recently are only a small, biased part of it.
	for _, f := range discoverWorkspaceFiles(ctx, workspace, language, maxSymbolFallbackFiles+1, trusted) {
		add(f)
	}

	if len(candidates) > maxSymbolFallbackFiles {
		candidates = candidates[:maxSymbolFallbackFiles]
		capped = true
	}
	return candidates, capped
}

func discoverWorkspaceFiles(ctx context.Context, workspace, onlyLanguage string, limit int, trusted bool) []string {
	if workspace == "" || limit <= 0 {
		return nil
	}
	rootClean := filepath.Clean(workspace)
	visited := 0
	candidates := make([]string, 0, min(limit, 32))

	_ = filepath.WalkDir(rootClean, func(p string, d fs.DirEntry, walkErr error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if walkErr != nil {
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if p == rootClean {
			return nil
		}
		visited++
		if visited > maxDiscoverEntries {
			return fs.SkipAll
		}
		name := d.Name()
		if d.IsDir() {
			if _, skip := noiseDirNames[name]; skip || strings.HasPrefix(name, ".") {
				return filepath.SkipDir
			}
			rel, err := filepath.Rel(rootClean, p)
			if err == nil && strings.Count(rel, string(filepath.Separator))+1 > maxDiscoverDepth {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		lang, ok := lsp.LanguageForFile(name)
		if !ok {
			return nil
		}
		if onlyLanguage != "" && lang != onlyLanguage {
			return nil
		}
		candidates = append(candidates, p)
		if len(candidates) >= limit*2 {
			return fs.SkipAll
		}
		return nil
	})

	if len(candidates) == 0 {
		return nil
	}
	ignored := FilterIgnoredPaths(ctx, workspace, candidates, trusted)
	out := make([]string, 0, min(len(candidates), limit))
	for _, p := range candidates {
		if ignored[p] {
			continue
		}
		out = append(out, p)
		if len(out) >= limit {
			break
		}
	}
	return out
}

func sanitizePublicError(err error, fallback string) string {
	if err == nil {
		return ""
	}
	if fe, ok := errors.AsType[*ferr.Error](err); ok && fe.Code != ferr.CodeInternal {
		if msg := strings.TrimSpace(fe.Message); msg != "" {
			return msg
		}
	}
	return fallback
}

func clampLimit(requested, fallback, ceiling int) int {
	if requested <= 0 {
		return min(max(fallback, 1), ceiling)
	}
	return min(requested, ceiling)
}

func clampTimeoutMs(timeoutMs int, fallback time.Duration) time.Duration {
	if timeoutMs <= 0 {
		return fallback
	}
	clamped := min(timeoutMs, maxTimeoutMs)
	return time.Duration(clamped) * time.Millisecond
}

func (m *Manager) diagnosticsTimeout(timeoutMs int) time.Duration {
	return clampTimeoutMs(timeoutMs, m.cfg.SettleTimeout)
}

func (m *Manager) requestTimeout(timeoutMs int) time.Duration {
	return clampTimeoutMs(timeoutMs, m.cfg.RequestTimeout)
}

func (m *Manager) resolveContextLines(requested int) int {
	if requested < 0 {
		return 0
	}
	if requested > 0 {
		return min(requested, maxContextRadius)
	}
	return max(min(m.cfg.ContextLines, maxContextRadius), 0)
}

func normalizeManagerConfig(cfg config.Config) config.Config {
	if cfg == (config.Config{}) {
		return config.Default()
	}
	allCoreZero := cfg.LogLevel == "" &&
		cfg.SettleTimeout == 0 &&
		cfg.RequestTimeout == 0 &&
		cfg.MaxOpenDocs == 0 &&
		cfg.ContextLines == 0
	if cfg.LogLevel == "" {
		cfg.LogLevel = config.DefaultLogLevel
	}
	if cfg.SettleTimeout == 0 {
		cfg.SettleTimeout = config.DefaultSettleTimeout
	}
	if cfg.RequestTimeout == 0 {
		cfg.RequestTimeout = config.DefaultRequestTimeout
	}
	if cfg.MaxOpenDocs == 0 {
		cfg.MaxOpenDocs = config.DefaultMaxOpenDocs
	}
	if allCoreZero {
		cfg.ContextLines = config.DefaultContextLines
	}
	return cfg
}

func idleEvictInterval(idleEvict time.Duration) time.Duration {
	return max(min(idleEvict/4, 30*time.Second), 10*time.Millisecond)
}

func isClientDead(c *lsp.Client) bool {
	if c == nil {
		return true
	}
	select {
	case <-c.Done():
		return true
	default:
		return false
	}
}

func filterDiagnosticsBySeverity(diags []engine.Diagnostic, includeWarnings bool) []engine.Diagnostic {
	out := make([]engine.Diagnostic, 0, len(diags))
	for _, d := range diags {
		sev := strings.ToLower(strings.TrimSpace(d.Severity))
		if sev == "error" {
			out = append(out, d)
			continue
		}
		if includeWarnings && (sev == "warning" || sev == "warn") {
			out = append(out, d)
		}
	}
	return out
}

func sortEngineDiagnostics(diags []engine.Diagnostic) {
	slices.SortStableFunc(diags, func(a, b engine.Diagnostic) int {
		if c := cmp.Compare(a.File, b.File); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Line, b.Line); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Column, b.Column); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Severity, b.Severity); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Message, b.Message); c != 0 {
			return c
		}
		return cmp.Compare(a.Code, b.Code)
	})
}

func sortResolvedLocations(locs []resolvedLocation) {
	slices.SortStableFunc(locs, func(a, b resolvedLocation) int {
		if c := cmp.Compare(a.dispPath, b.dispPath); c != 0 {
			return c
		}
		if c := cmp.Compare(a.loc.Range.Start.Line, b.loc.Range.Start.Line); c != 0 {
			return c
		}
		return cmp.Compare(a.loc.Range.Start.Character, b.loc.Range.Start.Character)
	})
}

func lspSymbolToHit(dispFile string, s lsp.Symbol) engine.SymbolHit {
	line := s.SelectionRange.Start.Line + 1
	if s.SelectionRange.Start.Line == 0 && s.SelectionRange.Start.Character == 0 &&
		s.SelectionRange.End.Line == 0 && s.SelectionRange.End.Character == 0 {
		line = s.Range.Start.Line + 1
	}
	return engine.SymbolHit{
		Name:      s.Name,
		Kind:      lsp.SymbolKindString(s.Kind),
		Container: s.ContainerName,
		File:      dispFile,
		Line:      line,
		EndLine:   s.Range.End.Line + 1,
		Detail:    s.Detail,
	}
}

func docsToHits(docs []symsearch.Document) []engine.SymbolHit {
	hits := make([]engine.SymbolHit, len(docs))
	for i, d := range docs {
		hits[i] = d.Symbol
	}
	return hits
}

func cachedFileLines(root *os.Root, canonWS string, cache map[string][]string, absPath, dispPath string) []string {
	if lines, ok := cache[absPath]; ok {
		return lines
	}
	var (
		text string
		err  error
	)
	rel := filepath.FromSlash(dispPath)
	switch {
	case canonWS != "" && dispPath != "" && filepath.IsLocal(rel):
		if root != nil {
			text, err = readFromRoot(root, rel, dispPath, snapshot.DefaultMaxFileBytes)
		} else {
			text, err = readBoundedText(canonWS, filepath.Join(canonWS, rel), snapshot.DefaultMaxFileBytes)
		}
	case canonWS != "" && isWithinDir(canonWS, filepath.Clean(absPath)):
		text, err = readWorkspaceFileWithRoot(root, canonWS, absPath, snapshot.DefaultMaxFileBytes)
	default:
		text, err = readBoundedText("", absPath, snapshot.DefaultMaxFileBytes)
	}
	if err != nil {
		cache[absPath] = nil
		return nil
	}
	lines := splitFileLines(text)
	cache[absPath] = lines
	return lines
}
