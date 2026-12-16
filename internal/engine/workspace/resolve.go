// Package workspace implements the Webtile Focus local workspace code-intelligence
// engine satisfying engine.Backend.
package workspace

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/webtile-oss/focus/internal/config"
	"github.com/webtile-oss/focus/internal/diskpath"
	"github.com/webtile-oss/focus/internal/ferr"
	"github.com/webtile-oss/focus/internal/lsp"
	"github.com/webtile-oss/focus/internal/snapshot"
	"github.com/webtile-oss/focus/internal/trust"
)

const (
	maxContextRadius       = 20
	maxPreallocBytes int64 = 1 << 30 // 1 GiB upper guard for int conversion
)

var workspaceRootMarkers = []string{
	".git",
	"go.work",
	"go.mod",
	"Cargo.toml",
	"package.json",
	"tsconfig.json",
	"pyproject.toml",
}

// ResolvedPosition holds both 0-based LSP coordinates and 1-based user coordinates
// resolved from a {file, line, symbol} or explicit column request.
type ResolvedPosition struct {
	LSP    lsp.Position
	Symbol string
	Line   int
	Column int
}

// ResolveWorkspace canonicalizes workspace if provided; otherwise it walks up from the
// first non-empty hint file looking for project root markers (.git, go.work, go.mod,
// Cargo.toml, package.json, tsconfig.json, pyproject.toml), falling back to the file's
// directory or os.Getwd().
func ResolveWorkspace(workspace string, hintFiles ...string) (string, error) {
	if trimmed := strings.TrimSpace(workspace); trimmed != "" {
		canon, err := trust.CanonicalPath(trimmed)
		if err != nil {
			return "", ferr.Wrap(ferr.CodeInvalidRequest, fmt.Sprintf("resolve workspace %q", filepath.Base(trimmed)), err)
		}
		info, err := os.Stat(canon)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return "", ferr.Wrap(ferr.CodeNotFound, fmt.Sprintf("workspace not found: %s", filepath.Base(trimmed)), err)
			}
			return "", ferr.Wrap(ferr.CodeNotFound, fmt.Sprintf("stat workspace %s", filepath.Base(trimmed)), err)
		}
		if !info.IsDir() {
			return "", ferr.New(ferr.CodeInvalidRequest, fmt.Sprintf("workspace path is not a directory: %s", filepath.Base(trimmed)))
		}
		return canon, nil
	}

	for _, hint := range hintFiles {
		hint = strings.TrimSpace(hint)
		if hint == "" {
			continue
		}
		absHint, err := filepath.Abs(hint)
		if err != nil {
			continue
		}
		absHint = filepath.Clean(absHint)
		startDir := filepath.Dir(absHint)
		if info, statErr := os.Stat(absHint); statErr == nil && info.IsDir() {
			startDir = absHint
		}
		if canonDir, err := trust.CanonicalPath(startDir); err == nil {
			startDir = canonDir
		}
		if root := findWorkspaceRoot(startDir); root != "" {
			return root, nil
		}
		return startDir, nil
	}

	wd, err := os.Getwd()
	if err != nil {
		return "", ferr.Wrap(ferr.CodeInternal, "determine current working directory", err)
	}
	canon, err := trust.CanonicalPath(wd)
	if err != nil {
		return "", ferr.Wrap(ferr.CodeInternal, "canonicalize working directory", err)
	}
	return canon, nil
}

func findWorkspaceRoot(startDir string) string {
	dir := filepath.Clean(startDir)
	for {
		for _, marker := range workspaceRootMarkers {
			if _, err := os.Stat(filepath.Join(dir, marker)); err == nil {
				return dir
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

// ResolveFile resolves a workspace-relative or absolute file path, verifies it exists
// as a regular file, and enforces workspace containment (failing closed on symlink
// resolution errors and rejecting both relative and absolute paths escaping workspace).
// It returns the canonical absolute path and the display path (workspace-relative with
// forward slashes when inside workspace).
func ResolveFile(workspace, file string) (absPath, relPath string, err error) {
	trimmed := strings.TrimSpace(file)
	if trimmed == "" {
		return "", "", ferr.New(ferr.CodeInvalidRequest, "file path is required")
	}

	canonWS := ""
	if wsTrim := strings.TrimSpace(workspace); wsTrim != "" {
		c, cErr := trust.CanonicalPath(wsTrim)
		if cErr != nil {
			return "", "", ferr.Wrap(ferr.CodeInvalidRequest, "invalid workspace path", cErr)
		}
		canonWS = filepath.Clean(c)
	}

	label := safePathLabel(canonWS, trimmed)
	isRel := !filepath.IsAbs(trimmed)
	var candidate string
	if isRel {
		if canonWS == "" {
			abs, absErr := filepath.Abs(trimmed)
			if absErr != nil {
				return "", "", ferr.Wrap(ferr.CodeInvalidRequest, fmt.Sprintf("resolve file %q", label), absErr)
			}
			candidate = filepath.Clean(abs)
		} else {
			candidate = filepath.Clean(filepath.Join(canonWS, trimmed))
			if !isWithinDir(canonWS, candidate) {
				return "", "", ferr.New(ferr.CodeInvalidRequest, fmt.Sprintf("file path escapes workspace: %s (pass explicit absolute workspace)", label))
			}
		}
	} else {
		candidate = filepath.Clean(trimmed)
	}

	eval, evalErr := filepath.EvalSymlinks(candidate)
	if evalErr != nil {
		if canonWS != "" && !nearestExistingWithinDir(canonWS, candidate) {
			return "", "", ferr.New(ferr.CodeInvalidRequest, fmt.Sprintf("file path escapes workspace: %s (pass explicit absolute workspace)", label))
		}
		if linfo, lerr := os.Lstat(candidate); lerr == nil && linfo.Mode()&fs.ModeSymlink != 0 {
			return "", "", ferr.New(ferr.CodeInvalidRequest, fmt.Sprintf("file path is an unresolvable symlink: %s", label))
		}
		if errors.Is(evalErr, fs.ErrNotExist) {
			return "", "", ferr.Wrap(ferr.CodeNotFound, fmt.Sprintf("file not found: %s", label), evalErr)
		}
		return "", "", ferr.Wrap(ferr.CodeInvalidRequest, fmt.Sprintf("resolve file %s", label), evalErr)
	}

	resolved := diskpath.TrueCase(filepath.Clean(eval))
	if canonWS != "" && !isWithinDir(canonWS, resolved) {
		return "", "", ferr.New(ferr.CodeInvalidRequest, fmt.Sprintf("file path escapes workspace: %s", label))
	}

	info, err := os.Stat(resolved)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", "", ferr.Wrap(ferr.CodeNotFound, fmt.Sprintf("file not found: %s", label), err)
		}
		return "", "", ferr.Wrap(ferr.CodeNotFound, fmt.Sprintf("stat file %s", label), err)
	}
	if info.IsDir() {
		return "", "", ferr.New(ferr.CodeInvalidRequest, fmt.Sprintf("path is a directory: %s", label))
	}
	if !info.Mode().IsRegular() {
		return "", "", ferr.New(ferr.CodeInvalidRequest, fmt.Sprintf("path is not a regular file: %s", label))
	}

	return resolved, displayPathAlreadyCanon(canonWS, resolved), nil
}

// resolveMissingFile returns the canonical absolute path that file would have inside workspace when it does not
// exist (a file about to be created, or one that was just deleted). It applies the containment rules of
// ResolveFile to the nearest existing ancestor and reports false when file exists, escapes the workspace, or
// cannot be resolved.
func resolveMissingFile(workspace, file string) (string, bool) {
	trimmed := strings.TrimSpace(file)
	wsTrim := strings.TrimSpace(workspace)
	if trimmed == "" || wsTrim == "" {
		return "", false
	}
	canonWS, err := trust.CanonicalPath(wsTrim)
	if err != nil {
		return "", false
	}
	canonWS = filepath.Clean(canonWS)
	candidate := filepath.Clean(trimmed)
	if !filepath.IsAbs(candidate) {
		candidate = filepath.Join(canonWS, candidate)
	}
	if _, err := os.Lstat(candidate); err == nil || !errors.Is(err, fs.ErrNotExist) {
		return "", false
	}
	// Canonicalize the nearest existing ancestor and re-attach the part that does not exist yet.
	existing, missing := candidate, ""
	for {
		parent := filepath.Dir(existing)
		if parent == existing {
			return "", false
		}
		missing = filepath.Join(filepath.Base(existing), missing)
		existing = parent
		if _, err := os.Lstat(existing); err == nil {
			break
		}
	}
	eval, err := filepath.EvalSymlinks(existing)
	if err != nil {
		return "", false
	}
	resolved := filepath.Join(diskpath.TrueCase(filepath.Clean(eval)), missing)
	if !isWithinDir(canonWS, resolved) {
		return "", false
	}
	return resolved, true
}

// nearestExistingWithinDir walks upward from candidate's parent directory until an existing
// ancestor is found and verifies its symlink-resolved path lies within canonWS.
func nearestExistingWithinDir(canonWS, candidate string) bool {
	cur := filepath.Dir(filepath.Clean(candidate))
	for {
		if eval, err := filepath.EvalSymlinks(cur); err == nil {
			return isWithinDir(canonWS, diskpath.TrueCase(filepath.Clean(eval)))
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return false
		}
		cur = parent
	}
}

// safePathLabel returns a display-safe file identifier for error messages (relative path
// when inside workspace or already relative, otherwise filepath.Base) without leaking raw
// host absolute paths.
func safePathLabel(canonWS, raw string) string {
	if raw == "" {
		return ""
	}
	if !filepath.IsAbs(raw) {
		return filepath.ToSlash(filepath.Clean(raw))
	}
	if canonWS != "" {
		if rel, err := filepath.Rel(canonWS, filepath.Clean(raw)); err == nil && !isOutsideRel(rel) && rel != "." {
			return filepath.ToSlash(rel)
		}
	}
	return filepath.Base(raw)
}

// DisplayPath returns a clean forward-slash workspace-relative path when absPath resides
// inside workspace, or a clean absolute path when external to workspace.
func DisplayPath(workspace, absPath string) string {
	cleanWS := ""
	if workspace != "" {
		cleanWS = filepath.Clean(workspace)
		if evalWS, err := filepath.EvalSymlinks(cleanWS); err == nil {
			cleanWS = diskpath.TrueCase(filepath.Clean(evalWS))
		}
	}
	return displayPathWithCanonWS(cleanWS, absPath)
}

func displayPathWithCanonWS(canonWS, absPath string) string {
	cleanPath := filepath.Clean(absPath)
	if eval, err := filepath.EvalSymlinks(cleanPath); err == nil {
		cleanPath = diskpath.TrueCase(filepath.Clean(eval))
	}
	return displayPathAlreadyCanon(canonWS, cleanPath)
}

func displayPathAlreadyCanon(canonWS, cleanPath string) string {
	if canonWS != "" {
		if rel, err := filepath.Rel(canonWS, cleanPath); err == nil && !isOutsideRel(rel) && rel != "." {
			return filepath.ToSlash(rel)
		}
	}
	return filepath.ToSlash(cleanPath)
}

// displayPathCache memoizes DisplayPath computations for a single request whose workspace
// has already been canonicalized once.
type displayPathCache struct {
	canonWS string
	byPath  map[string]string
}

func newDisplayPathCache(canonWS string) *displayPathCache {
	cleanWS := ""
	if canonWS != "" {
		cleanWS = filepath.Clean(canonWS)
	}
	return &displayPathCache{
		canonWS: cleanWS,
		byPath:  make(map[string]string),
	}
}

func (c *displayPathCache) display(absPath string) string {
	if d, ok := c.byPath[absPath]; ok {
		return d
	}
	d := displayPathWithCanonWS(c.canonWS, absPath)
	c.byPath[absPath] = d
	return d
}

func isWithinDir(baseDir, target string) bool {
	rel, err := filepath.Rel(baseDir, target)
	if err != nil {
		return false
	}
	return !isOutsideRel(rel)
}

func isOutsideRel(rel string) bool {
	return rel == "" || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel)
}

// ResolvePosition resolves a 1-based line plus optional symbol name or 1-based column
// override into a 0-based UTF-16 LSP position and 1-based display coordinates.
func ResolvePosition(filePath string, line1Based int, symbol string, col1Based int) (ResolvedPosition, error) {
	if line1Based < 1 {
		return ResolvedPosition{}, ferr.New(ferr.CodeInvalidRequest, fmt.Sprintf("line must be >= 1, got %d", line1Based))
	}
	if col1Based < 0 {
		return ResolvedPosition{}, ferr.New(ferr.CodeInvalidRequest, fmt.Sprintf("column must be >= 1, got %d", col1Based))
	}

	text, err := readBoundedText("", filePath, snapshot.DefaultMaxFileBytes)
	if err != nil {
		return ResolvedPosition{}, err
	}
	return resolvePositionFromText(text, filepath.Base(filePath), line1Based, symbol, col1Based)
}

func resolvePositionInWorkspace(canonWS, absFile, displayPath string, line1Based int, symbol string, col1Based int) (ResolvedPosition, error) {
	if line1Based < 1 {
		return ResolvedPosition{}, ferr.New(ferr.CodeInvalidRequest, fmt.Sprintf("line must be >= 1, got %d", line1Based))
	}
	if col1Based < 0 {
		return ResolvedPosition{}, ferr.New(ferr.CodeInvalidRequest, fmt.Sprintf("column must be >= 1, got %d", col1Based))
	}

	text, err := readBoundedText(canonWS, absFile, snapshot.DefaultMaxFileBytes)
	if err != nil {
		return ResolvedPosition{}, err
	}
	if displayPath == "" {
		displayPath = filepath.Base(absFile)
	}
	return resolvePositionFromText(text, displayPath, line1Based, symbol, col1Based)
}

func resolvePositionFromText(text, displayPath string, line1Based int, symbol string, col1Based int) (ResolvedPosition, error) {
	lines := splitFileLines(text)
	if line1Based > len(lines) {
		return ResolvedPosition{}, ferr.New(
			ferr.CodeInvalidRequest,
			fmt.Sprintf("line %d out of range in %s (file has %d lines)", line1Based, displayPath, len(lines)),
		)
	}
	lineText := lines[line1Based-1]
	sym := strings.TrimSpace(symbol)

	if sym != "" {
		if col1Based > 0 {
			u16 := lsp.Column1BasedToUTF16(lineText, col1Based)
			byteOff := lsp.UTF16ToByteOffset(lineText, u16)
			if strings.HasPrefix(lineText[byteOff:], sym) || identifierAtByte(lineText, byteOff) == sym {
				return ResolvedPosition{
					LSP:    lsp.Position{Line: line1Based - 1, Character: u16},
					Symbol: sym,
					Line:   line1Based,
					Column: lsp.UTF16ToColumn1Based(lineText, u16),
				}, nil
			}
		}
		u16, c1, ok := lsp.FindSymbolUTF16ColumnInFile(displayPath, lineText, sym)
		if !ok {
			return ResolvedPosition{}, ferr.New(
				ferr.CodeSymbolNotFound,
				fmt.Sprintf("symbol %q not found on %s:%d", sym, displayPath, line1Based),
			)
		}
		if col1Based > 0 {
			u16 = lsp.Column1BasedToUTF16(lineText, col1Based)
			c1 = lsp.UTF16ToColumn1Based(lineText, u16)
		}
		return ResolvedPosition{
			LSP:    lsp.Position{Line: line1Based - 1, Character: u16},
			Symbol: sym,
			Line:   line1Based,
			Column: c1,
		}, nil
	}

	if col1Based > 0 {
		u16 := lsp.Column1BasedToUTF16(lineText, col1Based)
		c1 := lsp.UTF16ToColumn1Based(lineText, u16)
		ident := identifierAtByte(lineText, lsp.UTF16ToByteOffset(lineText, u16))
		return ResolvedPosition{
			LSP:    lsp.Position{Line: line1Based - 1, Character: u16},
			Symbol: ident,
			Line:   line1Based,
			Column: c1,
		}, nil
	}

	ident, startByte, found := firstIdentifier(lineText)
	if !found {
		return ResolvedPosition{
			LSP:    lsp.Position{Line: line1Based - 1, Character: 0},
			Line:   line1Based,
			Column: 1,
		}, nil
	}
	u16 := lsp.ByteOffsetToUTF16(lineText, startByte)
	return ResolvedPosition{
		LSP:    lsp.Position{Line: line1Based - 1, Character: u16},
		Symbol: ident,
		Line:   line1Based,
		Column: lsp.UTF16ToColumn1Based(lineText, u16),
	}, nil
}

// ExtractSnippet returns a bounded ±radius line snippet around line1Based formatted as
// "lineNum: text" lines. If radius < 0, config.DefaultContextLines is used.
func ExtractSnippet(filePath string, line1Based, radius int) string {
	if filePath == "" || line1Based < 1 {
		return ""
	}
	if radius < 0 {
		radius = config.DefaultContextLines
	}
	if radius > maxContextRadius {
		radius = maxContextRadius
	}
	text, err := readBoundedText("", filePath, snapshot.DefaultMaxFileBytes)
	if err != nil {
		return ""
	}
	return extractSnippetFromLines(splitFileLines(text), line1Based, radius)
}

func extractSnippetFromLines(lines []string, line1Based, radius int) string {
	if len(lines) == 0 || line1Based < 1 || line1Based > len(lines) {
		return ""
	}
	if radius < 0 {
		radius = config.DefaultContextLines
	}
	if radius > maxContextRadius {
		radius = maxContextRadius
	}
	start := max(1, line1Based-radius)
	end := min(len(lines), line1Based+radius)

	var sb strings.Builder
	for lineNum := start; lineNum <= end; lineNum++ {
		if lineNum > start {
			sb.WriteByte('\n')
		}
		sb.WriteString(strconv.Itoa(lineNum))
		sb.WriteString(": ")
		sb.WriteString(lines[lineNum-1])
	}
	return sb.String()
}

// readBoundedText reads a regular file bounded by maxBytes. When canonWS is non-empty,
// the file is strictly opened through os.OpenRoot(canonWS) so symlink swaps cannot
// escape the workspace. Error messages use workspace-relative or basename labels rather
// than raw host absolute paths.
func readBoundedText(canonWS, filePath string, maxBytes int64) (string, error) {
	if canonWS != "" {
		cleanWS := filepath.Clean(canonWS)
		cleanFile := filepath.Clean(filePath)
		rel, err := filepath.Rel(cleanWS, cleanFile)
		if err != nil || isOutsideRel(rel) || rel == "." {
			return "", ferr.New(ferr.CodeInvalidRequest, fmt.Sprintf("file path escapes workspace: %s", filepath.Base(filePath)))
		}
		displayName := filepath.ToSlash(rel)
		root, err := os.OpenRoot(cleanWS)
		if err != nil {
			return "", ferr.Wrap(ferr.CodeNotFound, fmt.Sprintf("open %s", displayName), err)
		}
		defer func() {
			_ = root.Close()
		}()
		return readFromRoot(root, rel, displayName, maxBytes)
	}

	displayName := filepath.Base(filePath)
	sInfo, err := os.Stat(filePath)
	if err != nil {
		return "", ferr.Wrap(ferr.CodeNotFound, fmt.Sprintf("open %s", displayName), err)
	}
	if sInfo.IsDir() {
		return "", ferr.New(ferr.CodeInvalidRequest, fmt.Sprintf("path is a directory: %s", displayName))
	}
	if !sInfo.Mode().IsRegular() {
		return "", ferr.New(ferr.CodeInvalidRequest, fmt.Sprintf("path is not a regular file: %s", displayName))
	}
	if sInfo.Size() > maxBytes {
		return "", ferr.New(ferr.CodeInvalidRequest, fmt.Sprintf("file exceeds maximum size (%d bytes): %s", maxBytes, displayName))
	}

	//nolint:gosec // G304: filePath is validated via ResolveFile or returned by LSP within bounded size.
	f, err := os.Open(filePath)
	if err != nil {
		return "", ferr.Wrap(ferr.CodeNotFound, fmt.Sprintf("open %s", displayName), err)
	}
	defer func() {
		_ = f.Close()
	}()
	return readBoundedFromFile(f, displayName, maxBytes)
}

func readWorkspaceFileWithRoot(root *os.Root, canonWS, absPath string, maxBytes int64) (string, error) {
	cleanWS := filepath.Clean(canonWS)
	cleanFile := filepath.Clean(absPath)
	rel, err := filepath.Rel(cleanWS, cleanFile)
	if err != nil || isOutsideRel(rel) || rel == "." {
		return "", ferr.New(ferr.CodeInvalidRequest, fmt.Sprintf("file path escapes workspace: %s", filepath.Base(absPath)))
	}
	displayName := filepath.ToSlash(rel)
	if root != nil {
		return readFromRoot(root, rel, displayName, maxBytes)
	}
	return readBoundedText(cleanWS, cleanFile, maxBytes)
}

func readFromRoot(root *os.Root, rel, displayName string, maxBytes int64) (string, error) {
	// Stat through root before Open so FIFOs and directories never block or open.
	sInfo, err := root.Stat(rel)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", ferr.Wrap(ferr.CodeNotFound, fmt.Sprintf("open %s", displayName), err)
		}
		return "", ferr.Wrap(ferr.CodeInvalidRequest, fmt.Sprintf("open %s", displayName), err)
	}
	if sInfo.IsDir() {
		return "", ferr.New(ferr.CodeInvalidRequest, fmt.Sprintf("path is a directory: %s", displayName))
	}
	if !sInfo.Mode().IsRegular() {
		return "", ferr.New(ferr.CodeInvalidRequest, fmt.Sprintf("path is not a regular file: %s", displayName))
	}
	if sInfo.Size() > maxBytes {
		return "", ferr.New(ferr.CodeInvalidRequest, fmt.Sprintf("file exceeds maximum size (%d bytes): %s", maxBytes, displayName))
	}

	f, err := root.Open(rel)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", ferr.Wrap(ferr.CodeNotFound, fmt.Sprintf("open %s", displayName), err)
		}
		return "", ferr.Wrap(ferr.CodeInvalidRequest, fmt.Sprintf("open %s", displayName), err)
	}
	defer func() {
		_ = f.Close()
	}()
	return readBoundedFromFile(f, displayName, maxBytes)
}

func readBoundedFromFile(f *os.File, displayName string, maxBytes int64) (string, error) {
	if maxBytes < 0 {
		maxBytes = 0
	}
	info, err := f.Stat()
	if err != nil {
		return "", ferr.Wrap(ferr.CodeNotFound, fmt.Sprintf("stat %s", displayName), err)
	}
	if info.IsDir() {
		return "", ferr.New(ferr.CodeInvalidRequest, fmt.Sprintf("path is a directory: %s", displayName))
	}
	if !info.Mode().IsRegular() {
		return "", ferr.New(ferr.CodeInvalidRequest, fmt.Sprintf("path is not a regular file: %s", displayName))
	}
	if info.Size() > maxBytes {
		return "", ferr.New(ferr.CodeInvalidRequest, fmt.Sprintf("file exceeds maximum size (%d bytes): %s", maxBytes, displayName))
	}

	limit := maxBytes + 1
	initCap := min(max(info.Size(), 0), maxBytes, maxPreallocBytes)
	bufCap := int(min(initCap+1, maxPreallocBytes))
	data := make([]byte, 0, bufCap)

	lr := io.LimitReader(f, limit)
	for {
		if len(data) == cap(data) {
			if int64(len(data)) >= limit {
				break
			}
			nextCap := min(max(int64(cap(data))*2, 64), limit, maxPreallocBytes)
			grown := make([]byte, len(data), int(nextCap))
			copy(grown, data)
			data = grown
		}
		n, readErr := lr.Read(data[len(data):cap(data)])
		data = data[:len(data)+n]
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return "", ferr.Wrap(ferr.CodeInternal, fmt.Sprintf("read %s", displayName), readErr)
		}
	}
	if int64(len(data)) > maxBytes {
		return "", ferr.New(ferr.CodeInvalidRequest, fmt.Sprintf("file exceeds maximum size (%d bytes): %s", maxBytes, displayName))
	}
	return string(data), nil
}

func splitFileLines(text string) []string {
	if text == "" {
		return nil
	}
	normalized := text
	if strings.IndexByte(normalized, '\r') >= 0 {
		normalized = strings.ReplaceAll(normalized, "\r\n", "\n")
		normalized = strings.ReplaceAll(normalized, "\r", "\n")
	}
	normalized = strings.TrimSuffix(normalized, "\n")
	return strings.Split(normalized, "\n")
}

func firstIdentifier(line string) (ident string, startByte int, ok bool) {
	i := 0
	for i < len(line) {
		r, size := utf8.DecodeRuneInString(line[i:])
		if isIdentStartRune(r) {
			start := i
			i += size
			for i < len(line) {
				nr, nsize := utf8.DecodeRuneInString(line[i:])
				if !isIdentPartRune(nr) {
					break
				}
				i += nsize
			}
			return line[start:i], start, true
		}
		i += size
	}
	return "", 0, false
}

func identifierAtByte(line string, offset int) string {
	if offset < 0 || offset >= len(line) {
		return ""
	}
	r, _ := utf8.DecodeRuneInString(line[offset:])
	if !isIdentPartRune(r) {
		return ""
	}
	start := offset
	for start > 0 {
		pr, size := utf8.DecodeLastRuneInString(line[:start])
		if !isIdentPartRune(pr) {
			break
		}
		start -= size
	}
	end := offset
	for end < len(line) {
		nr, size := utf8.DecodeRuneInString(line[end:])
		if !isIdentPartRune(nr) {
			break
		}
		end += size
	}
	return line[start:end]
}

func isIdentStartRune(r rune) bool {
	return unicode.IsLetter(r) || r == '_' || r == '$'
}

func isIdentPartRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '$'
}
