package lsp

import (
	"context"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/webtile-oss/focus/internal/envutil"
	"github.com/webtile-oss/focus/internal/ferr"
)

// SettleStrategy defines how a language server affirmatively settles diagnostics.
type SettleStrategy string

const (
	// SettlePull uses LSP 3.17 textDocument/diagnostic pull requests.
	SettlePull SettleStrategy = "pull"
	// SettleGoplsBarrier uses workspace/executeCommand with gopls.diagnose_files.
	SettleGoplsBarrier SettleStrategy = "gopls_barrier"
	// SettlePush waits for $/progress idle plus version-matched publishDiagnostics and debounce.
	SettlePush SettleStrategy = "push"
)

// BinarySource describes where a resolved language server executable was located.
type BinarySource string

const (
	// SourceProjectLocal indicates the executable came from inside the workspace (requires trust).
	SourceProjectLocal BinarySource = "project-local"
	// SourceManaged indicates the executable came from webtile-focus's managed bin cache directory.
	SourceManaged BinarySource = "managed"
	// SourcePath indicates the executable was resolved from the host PATH.
	SourcePath BinarySource = "path"
)

// CommandCandidate describes one candidate language server executable in preference order.
type CommandCandidate struct {
	Name              string
	Binary            string
	Args              []string
	Settle            SettleStrategy
	ProjectLocalPaths []string
	InitOptions       map[string]any
	// ReopenOnChange asks the client to close and reopen a document instead of sending didChange when its
	// content changes, for servers that never republish an unchanged empty diagnostics set.
	ReopenOnChange bool
	// MinMajorVersion, when positive, accepts the executable only if `--version` reports at least this major
	// version (project-local installs are checked through their package.json instead of being executed).
	MinMajorVersion int
	// VerifyRunnable accepts the executable only if `--version` succeeds, which rejects a toolchain shim whose
	// component is not installed.
	VerifyRunnable bool
	// UnavailableHint tells the user how to fix a rejected executable.
	UnavailableHint string
}

// ServerSpec configures language detection, binary resolution, and settling for one language.
type ServerSpec struct {
	Language          string
	Name              string
	Extensions        []string
	RootMarkers       []string
	Commands          []CommandCandidate
	ProjectLocalPaths []string
	Settle            SettleStrategy
	InitOptions       map[string]any
}

// ResolvedServer describes a concrete language server binary ready to start.
type ResolvedServer struct {
	Language            string
	Name                string
	Binary              string
	Args                []string
	Source              BinarySource
	Settle              SettleStrategy
	InitOptions         map[string]any
	UntrustedLocalFound bool
	ReopenOnChange      bool
}

var defaultSpecs = []ServerSpec{
	{
		Language:    "go",
		Name:        "gopls",
		Extensions:  []string{".go"},
		RootMarkers: []string{"go.work", "go.mod"},
		Settle:      SettleGoplsBarrier,
		Commands: []CommandCandidate{
			{
				Name:   "gopls",
				Binary: "gopls",
				Settle: SettleGoplsBarrier,
			},
		},
	},
	{
		Language:    "typescript",
		Name:        "tsgo",
		Extensions:  []string{".ts", ".tsx", ".js", ".jsx", ".mts", ".cts", ".mjs", ".cjs"},
		RootMarkers: []string{"tsconfig.json", "jsconfig.json", "package.json"},
		Settle:      SettlePull,
		ProjectLocalPaths: []string{
			"node_modules/.bin/tsgo",
			"node_modules/.bin/typescript-language-server",
		},
		Commands: []CommandCandidate{
			{
				Name:              "tsgo",
				Binary:            "tsgo",
				Args:              []string{"--lsp", "--stdio"},
				Settle:            SettlePull,
				ProjectLocalPaths: []string{"node_modules/.bin/tsgo"},
			},
			{
				// TypeScript 7 ships its native language server as `tsc --lsp --stdio`; earlier releases
				// reuse the name for the compiler, so the version decides whether it qualifies.
				Name:              "tsc",
				Binary:            "tsc",
				Args:              []string{"--lsp", "--stdio"},
				Settle:            SettlePull,
				ProjectLocalPaths: []string{"node_modules/.bin/tsc"},
				MinMajorVersion:   7,
			},
			{
				Name:              "typescript-language-server",
				Binary:            "typescript-language-server",
				Args:              []string{"--stdio"},
				Settle:            SettlePush,
				ReopenOnChange:    true,
				ProjectLocalPaths: []string{"node_modules/.bin/typescript-language-server"},
				InitOptions: map[string]any{
					"tsserver": map[string]any{
						"useSyntaxServer": "never",
					},
				},
			},
		},
	},
	{
		Language:    "python",
		Name:        "basedpyright-langserver",
		Extensions:  []string{".py", ".pyi"},
		RootMarkers: []string{"pyproject.toml", "pyrightconfig.json", "setup.py", "requirements.txt"},
		Settle:      SettlePush,
		ProjectLocalPaths: []string{
			".venv/bin/basedpyright-langserver",
			".venv/bin/pyright-langserver",
			"venv/bin/basedpyright-langserver",
			"venv/bin/pyright-langserver",
			".venv/Scripts/basedpyright-langserver.exe",
			".venv/Scripts/pyright-langserver.exe",
		},
		Commands: []CommandCandidate{
			{
				Name:   "basedpyright-langserver",
				Binary: "basedpyright-langserver",
				Args:   []string{"--stdio"},
				Settle: SettlePush,
				ProjectLocalPaths: []string{
					".venv/bin/basedpyright-langserver",
					"venv/bin/basedpyright-langserver",
					".venv/Scripts/basedpyright-langserver.exe",
					"venv/Scripts/basedpyright-langserver.exe",
				},
			},
			{
				Name:   "pyright-langserver",
				Binary: "pyright-langserver",
				Args:   []string{"--stdio"},
				Settle: SettlePush,
				ProjectLocalPaths: []string{
					".venv/bin/pyright-langserver",
					"venv/bin/pyright-langserver",
					".venv/Scripts/pyright-langserver.exe",
					"venv/Scripts/pyright-langserver.exe",
				},
			},
		},
	},
	{
		Language:    "rust",
		Name:        "rust-analyzer",
		Extensions:  []string{".rs"},
		RootMarkers: []string{"Cargo.toml"},
		Settle:      SettlePull,
		Commands: []CommandCandidate{
			{
				Name:            "rust-analyzer",
				Binary:          "rust-analyzer",
				Settle:          SettlePull,
				VerifyRunnable:  true,
				UnavailableHint: "run `rustup component add rust-analyzer`",
			},
		},
	},
	{
		Language:    "c",
		Name:        "clangd",
		Extensions:  []string{".c", ".h", ".cc", ".cpp", ".cxx", ".hpp", ".m", ".mm"},
		RootMarkers: []string{"compile_commands.json", "CMakeLists.txt", ".clangd", "meson.build"},
		Settle:      SettlePush,
		Commands: []CommandCandidate{
			{
				Name:   "clangd",
				Binary: "clangd",
				Settle: SettlePush,
			},
		},
	},
}

// DefaultRegistry returns a deep copy of the built-in language server specs.
func DefaultRegistry() []ServerSpec {
	out := make([]ServerSpec, len(defaultSpecs))
	for i, s := range defaultSpecs {
		out[i] = cloneServerSpec(s)
	}
	return out
}

// SpecForLanguage returns the built-in ServerSpec for language (case-insensitive).
func SpecForLanguage(language string) (ServerSpec, bool) {
	key := strings.ToLower(strings.TrimSpace(language))
	for _, s := range defaultSpecs {
		if s.Language == key {
			return cloneServerSpec(s), true
		}
	}
	return ServerSpec{}, false
}

// LanguageForFile maps a file path's extension to its registry language key.
func LanguageForFile(path string) (string, bool) {
	ext := strings.ToLower(filepath.Ext(path))
	if ext == "" {
		return "", false
	}
	for _, s := range defaultSpecs {
		if slices.Contains(s.Extensions, ext) {
			return s.Language, true
		}
	}
	return "", false
}

// LanguageIDForFile returns the LSP TextDocumentItem.languageId string for path.
func LanguageIDForFile(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".go":
		return "go"
	case ".ts", ".mts", ".cts":
		return "typescript"
	case ".tsx":
		return "typescriptreact"
	case ".js", ".mjs", ".cjs":
		return "javascript"
	case ".jsx":
		return "javascriptreact"
	case ".py", ".pyi":
		return "python"
	case ".rs":
		return "rust"
	case ".c", ".h":
		return "c"
	case ".cc", ".cpp", ".cxx", ".hpp":
		return "cpp"
	case ".m":
		return "objective-c"
	case ".mm":
		return "objective-cpp"
	default:
		if lang, ok := LanguageForFile(path); ok {
			return lang
		}
		return "plaintext"
	}
}

var skipDetectDirs = map[string]struct{}{
	".git":         {},
	".hg":          {},
	".svn":         {},
	"node_modules": {},
	".venv":        {},
	"venv":         {},
	"target":       {},
	"vendor":       {},
	"dist":         {},
	"build":        {},
	"__pycache__":  {},
	".next":        {},
	".cache":       {},
}

// DetectWorkspaceLanguages inspects workspace root markers and performs a bounded shallow
// scan to return the sorted list of registry languages present in workspace.
func DetectWorkspaceLanguages(workspace string) []string {
	if workspace == "" {
		return []string{}
	}
	info, err := os.Stat(workspace)
	if err != nil || !info.IsDir() {
		return []string{}
	}
	found := make(map[string]struct{})
	for _, spec := range defaultSpecs {
		for _, marker := range spec.RootMarkers {
			if _, err := os.Stat(filepath.Join(workspace, marker)); err == nil {
				found[spec.Language] = struct{}{}
				break
			}
		}
	}

	const (
		maxDepth   = 6
		maxEntries = 10000
	)
	visited := 0
	rootClean := filepath.Clean(workspace)
	_ = filepath.WalkDir(rootClean, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil //nolint:nilerr // best-effort walk skips unreadable entries
		}
		if p == rootClean {
			return nil
		}
		visited++
		if visited > maxEntries {
			return fs.SkipAll
		}
		name := d.Name()
		if d.IsDir() {
			if _, skip := skipDetectDirs[name]; skip || strings.HasPrefix(name, ".") {
				return filepath.SkipDir
			}
			rel, err := filepath.Rel(rootClean, p)
			if err == nil && strings.Count(rel, string(filepath.Separator))+1 > maxDepth {
				return filepath.SkipDir
			}
			return nil
		}
		if lang, ok := LanguageForFile(name); ok {
			found[lang] = struct{}{}
		}
		return nil
	})

	if len(found) == 0 {
		return []string{}
	}
	out := make([]string, 0, len(found))
	for lang := range found {
		out = append(out, lang)
	}
	slices.Sort(out)
	return out
}

// ResolveBinary locates the highest-priority executable for spec.
//
// Project-local binaries inside workspace are checked first ONLY when trusted is true.
// When trusted is false, project-local binaries are skipped and recorded via
// UntrustedLocalFound; if neither managedBinDir nor lookPath provides an executable and
// a project-local binary exists, ResolveBinary returns ferr.CodeWorkspaceUntrusted.
func ResolveBinary(
	ctx context.Context,
	spec ServerSpec,
	workspace string,
	trusted bool,
	managedBinDir string,
	lookPath func(string) (string, error),
) (ResolvedServer, error) {
	if lookPath == nil {
		lookPath = LookPath
	}

	untrustedLocalFound := false
	untrustedLocalPath := ""
	var rejected []string
	// accept checks the extra requirements of cand (minimum version, runnable) for an executable found at path.
	accept := func(cand CommandCandidate, path string) bool {
		ok, reason := verifyCandidate(ctx, cand, path)
		if !ok {
			rejected = append(rejected, reason)
		}
		return ok
	}

	// 1. Check project-local paths (strictly trust-gated).
	if workspace != "" {
		for _, cand := range spec.Commands {
			paths := candidateLocalPaths(spec, cand)
			if localPath, ok := findExecutableInWorkspace(workspace, paths); ok {
				if trusted {
					if accept(cand, localPath) {
						return buildResolvedServer(spec, cand, localPath, SourceProjectLocal, false), nil
					}
					continue
				}
				if cand.MinMajorVersion > 0 {
					// An untrusted project-local binary is never executed, so a candidate that depends on its
					// version only counts when the installed package says it qualifies.
					if major, known := localTypeScriptMajor(localPath); !known || major < cand.MinMajorVersion {
						continue
					}
				}
				if !untrustedLocalFound {
					untrustedLocalFound = true
					untrustedLocalPath = localPath
				}
			}
		}
		// Also detect any spec-level project-local path not directly bound to a command candidate.
		if !untrustedLocalFound && len(spec.ProjectLocalPaths) > 0 {
			if localPath, ok := findExecutableInWorkspace(workspace, spec.ProjectLocalPaths); ok {
				if trusted && len(spec.Commands) > 0 {
					return buildResolvedServer(spec, spec.Commands[0], localPath, SourceProjectLocal, false), nil
				}
				untrustedLocalFound = true
				untrustedLocalPath = localPath
			}
		}
	}

	// 2. Check managed bin directory.
	if managedBinDir != "" {
		for _, cand := range spec.Commands {
			if cand.Binary == "" {
				continue
			}
			if managedPath, ok := findExecutableInDir(managedBinDir, cand.Binary); ok && accept(cand, managedPath) {
				return buildResolvedServer(spec, cand, managedPath, SourceManaged, untrustedLocalFound), nil
			}
		}
	}

	// 3. Check PATH via lookPath.
	for _, cand := range spec.Commands {
		if cand.Binary == "" {
			continue
		}
		if p, err := lookPath(cand.Binary); err == nil && p != "" && accept(cand, p) {
			return buildResolvedServer(spec, cand, p, SourcePath, untrustedLocalFound), nil
		}
	}

	if untrustedLocalFound {
		return ResolvedServer{
			Language:            spec.Language,
			Name:                spec.Name,
			UntrustedLocalFound: true,
		}, ferr.New(
			ferr.CodeWorkspaceUntrusted,
			fmt.Sprintf("project-local %s server found at %s, but workspace is untrusted; run `webtile-focus trust` to allow it", spec.Language, untrustedLocalPath),
		)
	}

	if len(rejected) > 0 {
		return ResolvedServer{
			Language: spec.Language,
			Name:     spec.Name,
		}, ferr.New(ferr.CodeServerUnavailable, rejected[0])
	}

	return ResolvedServer{
		Language: spec.Language,
		Name:     spec.Name,
	}, ferr.New(
		ferr.CodeServerUnavailable,
		fmt.Sprintf("no language server binary found for %s", spec.Language),
	)
}

// CleanChildEnv returns a copy of environ for a language server child process: all WEBTILE_* variables
// and third-party service credentials (such as *_API_KEY variables) are stripped case-insensitively.
func CleanChildEnv(environ []string) []string {
	return envutil.CleanLanguageServerEnv(environ)
}

// CleanChildEnvFor is CleanChildEnv for the language server named server. gopls keeps GITHUB_TOKEN and
// GH_TOKEN, which git credential helpers read when the Go toolchain fetches private modules; every other
// server loses them.
func CleanChildEnvFor(server string, environ []string) []string {
	return envutil.CleanLanguageServerEnvFor(server, environ)
}

func buildResolvedServer(
	spec ServerSpec,
	cand CommandCandidate,
	binary string,
	source BinarySource,
	untrustedLocalFound bool,
) ResolvedServer {
	name := cand.Name
	if name == "" {
		name = cand.Binary
	}
	if name == "" {
		name = spec.Name
	}
	settle := cand.Settle
	if settle == "" {
		settle = spec.Settle
	}
	if settle == "" {
		settle = SettlePush
	}
	return ResolvedServer{
		Language:            spec.Language,
		Name:                name,
		Binary:              binary,
		Args:                slices.Clone(cand.Args),
		Source:              source,
		Settle:              settle,
		InitOptions:         mergeInitOptions(spec.InitOptions, cand.InitOptions),
		UntrustedLocalFound: untrustedLocalFound,
		ReopenOnChange:      cand.ReopenOnChange,
	}
}

func candidateLocalPaths(spec ServerSpec, cand CommandCandidate) []string {
	seen := make(map[string]struct{})
	var out []string
	add := func(p string) {
		if p == "" {
			return
		}
		if _, ok := seen[p]; ok {
			return
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	for _, p := range cand.ProjectLocalPaths {
		add(p)
	}
	for _, p := range spec.ProjectLocalPaths {
		if len(spec.Commands) == 1 || pathMatchesBinary(p, cand.Binary) {
			add(p)
		}
	}
	return out
}

func pathMatchesBinary(relPath, binary string) bool {
	if binary == "" {
		return false
	}
	base := filepath.Base(filepath.FromSlash(relPath))
	stem := strings.TrimSuffix(strings.TrimSuffix(strings.TrimSuffix(strings.ToLower(base), ".exe"), ".cmd"), ".bat")
	return stem == strings.ToLower(binary)
}

func findExecutableInWorkspace(workspace string, relPaths []string) (string, bool) {
	rootAbs, err := filepath.Abs(workspace)
	if err != nil {
		return "", false
	}
	rootPrefix := rootAbs + string(filepath.Separator)
	for _, rel := range relPaths {
		if rel == "" {
			continue
		}
		joined := filepath.Clean(filepath.Join(rootAbs, filepath.FromSlash(rel)))
		if !strings.HasPrefix(joined, rootPrefix) {
			continue
		}
		for _, candidate := range executableVariants(joined) {
			if isExecutableFile(candidate) {
				return candidate, true
			}
		}
	}
	return "", false
}

func findExecutableInDir(dir, binary string) (string, bool) {
	base := filepath.Join(dir, binary)
	for _, candidate := range executableVariants(base) {
		if isExecutableFile(candidate) {
			return candidate, true
		}
	}
	return "", false
}

func executableVariants(p string) []string {
	if runtime.GOOS != "windows" {
		return []string{p}
	}
	lower := strings.ToLower(p)
	if strings.HasSuffix(lower, ".exe") || strings.HasSuffix(lower, ".cmd") || strings.HasSuffix(lower, ".bat") {
		return []string{p}
	}
	return []string{p + ".exe", p + ".cmd", p + ".bat", p}
}

func isExecutableFile(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	if runtime.GOOS == "windows" {
		return true
	}
	return info.Mode().Perm()&0o111 != 0
}

func cloneServerSpec(s ServerSpec) ServerSpec {
	out := ServerSpec{
		Language:          s.Language,
		Name:              s.Name,
		Extensions:        slices.Clone(s.Extensions),
		RootMarkers:       slices.Clone(s.RootMarkers),
		ProjectLocalPaths: slices.Clone(s.ProjectLocalPaths),
		Settle:            s.Settle,
		InitOptions:       cloneMap(s.InitOptions),
	}
	if len(s.Commands) > 0 {
		out.Commands = make([]CommandCandidate, len(s.Commands))
		for i, c := range s.Commands {
			out.Commands[i] = CommandCandidate{
				Name:              c.Name,
				Binary:            c.Binary,
				Args:              slices.Clone(c.Args),
				Settle:            c.Settle,
				ProjectLocalPaths: slices.Clone(c.ProjectLocalPaths),
				InitOptions:       cloneMap(c.InitOptions),
				ReopenOnChange:    c.ReopenOnChange,
				MinMajorVersion:   c.MinMajorVersion,
				VerifyRunnable:    c.VerifyRunnable,
				UnavailableHint:   c.UnavailableHint,
			}
		}
	}
	return out
}

func mergeInitOptions(base, override map[string]any) map[string]any {
	if len(base) == 0 && len(override) == 0 {
		return nil
	}
	out := cloneMap(base)
	if out == nil {
		out = make(map[string]any, len(override))
	}
	for k, v := range override {
		if m, ok := v.(map[string]any); ok {
			out[k] = cloneMap(m)
		} else {
			out[k] = v
		}
	}
	return out
}

func cloneMap(src map[string]any) map[string]any {
	if src == nil {
		return nil
	}
	dst := make(map[string]any, len(src))
	maps.Copy(dst, src)
	for k, v := range dst {
		if m, ok := v.(map[string]any); ok {
			dst[k] = cloneMap(m)
		}
	}
	return dst
}
