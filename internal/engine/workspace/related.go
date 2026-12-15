package workspace

import (
	"bufio"
	"context"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/webtile-oss/focus/internal/lsp"
)

const (
	// maxRelatedFiles bounds the files added to one diagnostics check because they could be broken by an edit.
	maxRelatedFiles = 48
	// maxSiblingsPerDir bounds the same-directory files added for each directory that holds an edited file.
	maxSiblingsPerDir = 24
	// maxDependentScanFiles and maxDependentScanBytes bound the textual search for files that import an edited
	// file, so the lookup stays cheap enough for a post-edit hook.
	maxDependentScanFiles = 1500
	maxDependentScanBytes = 24 << 20
	// maxDependentReadBytes is the part of one file searched for import statements.
	maxDependentReadBytes = 256 << 10
)

// relatedFiles returns the files of lang, other than seeds, that an edit of seeds can break: the other files of
// the same directory (the Go package, the neighbouring modules of a TypeScript or Python package, the other
// translation units of a C library) and the files that import a seed (found by a bounded text search). seeds may include files that no longer
// exist, so the neighbours and importers of a deleted file are found too. The result is sorted and bounded.
func (m *Manager) relatedFiles(ctx context.Context, workspace, lang string, seeds []string, trusted bool) []string {
	if len(seeds) == 0 {
		return nil
	}
	seedSet := make(map[string]struct{}, len(seeds))
	for _, s := range seeds {
		seedSet[s] = struct{}{}
	}

	var related []string
	seen := make(map[string]struct{})
	add := func(p string) bool {
		if _, isSeed := seedSet[p]; isSeed {
			return false
		}
		if _, dup := seen[p]; dup {
			return false
		}
		seen[p] = struct{}{}
		related = append(related, p)
		return true
	}

	dirs := make([]string, 0, len(seeds))
	for _, s := range seeds {
		if d := filepath.Dir(s); !slices.Contains(dirs, d) {
			dirs = append(dirs, d)
		}
	}
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		added := 0
		for _, e := range entries {
			name := e.Name()
			if !e.Type().IsRegular() || strings.HasPrefix(name, ".") {
				continue
			}
			if l, ok := lsp.LanguageForFile(name); !ok || l != lang {
				continue
			}
			if added >= maxSiblingsPerDir {
				break
			}
			if add(filepath.Join(dir, name)) {
				added++
			}
		}
	}

	matcher := newDependentMatcher(workspace, lang, seeds)
	if matcher != nil {
		scanDependents(ctx, workspace, lang, matcher, func(p string) bool {
			add(p)
			return len(related) < maxRelatedFiles
		})
	}

	if len(related) > maxRelatedFiles {
		related = related[:maxRelatedFiles]
	}
	if len(related) > 0 {
		ignored := FilterIgnoredPaths(ctx, workspace, related, trusted)
		related = slices.DeleteFunc(related, func(p string) bool { return ignored[p] })
	}
	slices.Sort(related)
	return related
}

// dependentMatcher decides whether the text of a file imports one of the edited files.
type dependentMatcher struct {
	// matches reports whether the file at filePath with the given text depends on an edited file.
	matches func(filePath, text string) bool
	// skip lists the edited files themselves, which are never reported as dependents.
	skip map[string]struct{}
}

func newDependentMatcher(workspace, lang string, seeds []string) *dependentMatcher {
	skip := make(map[string]struct{}, len(seeds))
	for _, s := range seeds {
		skip[s] = struct{}{}
	}
	var matches func(filePath, text string) bool
	switch lang {
	case "go":
		matches = goDependents(workspace, seeds)
	case "typescript":
		matches = typescriptDependents(seeds)
	case "python":
		matches = pythonDependents(seeds)
	case "rust":
		matches = rustDependents(workspace, seeds)
	case "c":
		matches = cDependents(seeds)
	}
	if matches == nil {
		return nil
	}
	return &dependentMatcher{matches: matches, skip: skip}
}

// scanDependents walks the workspace for files of lang whose text depends on an edited file and passes each to
// found until found returns false or the scan budget is spent.
func scanDependents(ctx context.Context, workspace, lang string, matcher *dependentMatcher, found func(string) bool) {
	root := filepath.Clean(workspace)
	files, bytesRead, entries := 0, 0, 0
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if walkErr != nil {
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if p == root {
			return nil
		}
		if entries++; entries > maxDiscoverEntries*4 {
			return fs.SkipAll
		}
		name := d.Name()
		if d.IsDir() {
			if _, skip := noiseDirNames[name]; skip || strings.HasPrefix(name, ".") {
				return filepath.SkipDir
			}
			if rel, err := filepath.Rel(root, p); err == nil && strings.Count(rel, string(filepath.Separator))+1 > maxDiscoverDepth {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		if l, ok := lsp.LanguageForFile(name); !ok || l != lang {
			return nil
		}
		if _, isSeed := matcher.skip[p]; isSeed {
			return nil
		}
		if files++; files > maxDependentScanFiles {
			return fs.SkipAll
		}
		text, n := readHead(p, maxDependentReadBytes)
		if bytesRead += n; bytesRead > maxDependentScanBytes {
			return fs.SkipAll
		}
		if matcher.matches(p, text) && !found(p) {
			return fs.SkipAll
		}
		return nil
	})
}

func readHead(p string, limit int) (string, int) {
	f, err := os.Open(p) //nolint:gosec // G304: p comes from walking the workspace and is only read as text.
	if err != nil {
		return "", 0
	}
	defer func() { _ = f.Close() }()
	buf := make([]byte, limit)
	n, _ := f.Read(buf)
	return string(buf[:n]), n
}

var goModulePattern = regexp.MustCompile(`(?m)^\s*module\s+("[^"]+"|\S+)`)

// goDependents matches files that import the package of any edited Go file by its full import path.
func goDependents(workspace string, seeds []string) func(string, string) bool {
	var needles []string
	seenDirs := map[string]struct{}{}
	for _, s := range seeds {
		dir := filepath.Dir(s)
		if _, dup := seenDirs[dir]; dup {
			continue
		}
		seenDirs[dir] = struct{}{}
		if importPath := goImportPath(workspace, dir); importPath != "" {
			needles = append(needles, `"`+importPath+`"`, "`"+importPath+"`")
		}
	}
	if len(needles) == 0 {
		return nil
	}
	return func(_, text string) bool {
		for _, n := range needles {
			if strings.Contains(text, n) {
				return true
			}
		}
		return false
	}
}

// goImportPath derives the import path of the package in dir from the nearest go.mod at or above dir (no
// higher than the workspace root).
func goImportPath(workspace, dir string) string {
	root := filepath.Clean(workspace)
	cur := filepath.Clean(dir)
	for {
		if data, err := os.ReadFile(filepath.Join(cur, "go.mod")); err == nil { //nolint:gosec // G304: go.mod inside the workspace, parsed as text.
			m := goModulePattern.FindSubmatch(data)
			if m == nil {
				return ""
			}
			module := strings.Trim(string(m[1]), `"`)
			rel, err := filepath.Rel(cur, dir)
			if err != nil || rel == "." {
				return module
			}
			return module + "/" + filepath.ToSlash(rel)
		}
		if cur == root {
			return ""
		}
		parent := filepath.Dir(cur)
		if parent == cur || !isWithinDir(root, parent) {
			return ""
		}
		cur = parent
	}
}

var importSpecifierPattern = regexp.MustCompile(`(?:from|import|require)\s*\(?\s*['"]([^'"\n]+)['"]`)

var scriptExtensions = []string{".d.ts", ".tsx", ".jsx", ".mts", ".cts", ".mjs", ".cjs", ".ts", ".js", ".json"}

func trimScriptExtension(name string) string {
	for _, ext := range scriptExtensions {
		if strings.HasSuffix(name, ext) {
			return strings.TrimSuffix(name, ext)
		}
	}
	return name
}

// typescriptDependents matches files with an import specifier that names an edited module (or, for an index
// file, its directory). The match is deliberately generous: a file checked without need costs little, a missed
// importer would hide a broken build.
func typescriptDependents(seeds []string) func(string, string) bool {
	names := make(map[string]struct{})
	for _, s := range seeds {
		stem := trimScriptExtension(filepath.Base(s))
		names[stem] = struct{}{}
		if stem == "index" {
			names[filepath.Base(filepath.Dir(s))] = struct{}{}
		}
	}
	return func(_, text string) bool {
		for _, m := range importSpecifierPattern.FindAllStringSubmatch(text, -1) {
			spec := m[1]
			if i := strings.IndexAny(spec, "?#"); i >= 0 {
				spec = spec[:i]
			}
			base := trimScriptExtension(path.Base(spec))
			if _, ok := names[base]; ok {
				return true
			}
		}
		return false
	}
}

// pythonDependents matches files with an import statement that mentions an edited module name.
func pythonDependents(seeds []string) func(string, string) bool {
	var stems []string
	for _, s := range seeds {
		stem := strings.TrimSuffix(strings.TrimSuffix(filepath.Base(s), ".pyi"), ".py")
		if stem == "__init__" {
			stem = filepath.Base(filepath.Dir(s))
		}
		if stem != "" && !slices.Contains(stems, stem) {
			stems = append(stems, regexp.QuoteMeta(stem))
		}
	}
	if len(stems) == 0 {
		return nil
	}
	pattern := regexp.MustCompile(`(?m)^[ \t]*(?:from|import)[ \t]+[^\n#]*\b(?:` + strings.Join(stems, "|") + `)\b`)
	return func(_, text string) bool { return pattern.MatchString(text) }
}

// rustDependents treats every other Rust file of the crate that owns an edited file as a dependent, because
// modules reach each other through paths rather than file imports.
func rustDependents(workspace string, seeds []string) func(string, string) bool {
	var crates []string
	for _, s := range seeds {
		if c := crateRoot(workspace, filepath.Dir(s)); c != "" && !slices.Contains(crates, c) {
			crates = append(crates, c)
		}
	}
	if len(crates) == 0 {
		return nil
	}
	return func(filePath, _ string) bool {
		for _, c := range crates {
			if isWithinDir(c, filePath) {
				return true
			}
		}
		return false
	}
}

func crateRoot(workspace, dir string) string {
	root := filepath.Clean(workspace)
	cur := filepath.Clean(dir)
	for {
		if _, err := os.Stat(filepath.Join(cur, "Cargo.toml")); err == nil {
			return cur
		}
		parent := filepath.Dir(cur)
		if parent == cur || cur == root || !isWithinDir(root, parent) {
			return ""
		}
		cur = parent
	}
}

var includePattern = regexp.MustCompile(`(?m)^[ \t]*#[ \t]*include[ \t]*["<]([^">\n]+)[">]`)

// cDependents matches files that #include an edited header.
func cDependents(seeds []string) func(string, string) bool {
	names := make(map[string]struct{})
	for _, s := range seeds {
		switch strings.ToLower(filepath.Ext(s)) {
		case ".h", ".hpp":
			names[filepath.Base(s)] = struct{}{}
		}
	}
	if len(names) == 0 {
		return nil
	}
	return func(_, text string) bool {
		sc := bufio.NewScanner(strings.NewReader(text))
		for sc.Scan() {
			if m := includePattern.FindStringSubmatch(sc.Text()); m != nil {
				if _, ok := names[path.Base(m[1])]; ok {
					return true
				}
			}
		}
		return false
	}
}
