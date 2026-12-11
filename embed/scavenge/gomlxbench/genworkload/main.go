package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"
)

const (
	symbolCount  = 32
	symbolBytes  = 600
	snippetCount = 60
	minLineRunes = 200
	titleRunes   = 80
	snippetRunes = 320
	searchQuery  = "how does webtile search fuse results from several engines"
)

var (
	queries = []string{
		"retry the http request with exponential backoff after a 429",
		"where is the workspace symbol index rebuilt after a file save",
		"parse the daemon socket path from the environment",
		"function that splits camelCase identifiers into tokens",
		"close the language server process when the workspace is idle",
		"validate the bearer token on loopback requests",
		"merge duplicate search results by canonical url",
		"load configuration flags then environment then file",
	}
	errorTexts = []string{
		"panic: runtime error: invalid memory address or nil pointer dereference [signal SIGSEGV: segmentation violation code=0x1 addr=0x0 pc=0x4a2b1c] goroutine 18 [running]: github.com/example/app/internal/store.(*Store).Get(0x0, {0x0, 0x0})",
		"error TS2345: Argument of type 'string | undefined' is not assignable to parameter of type 'string'. Type 'undefined' is not assignable to type 'string'.",
		"error[E0382]: borrow of moved value: `config` --> src/main.rs:42:20 value borrowed here after move",
		`Traceback (most recent call last): File "app/db.py", line 88, in connect raise ConnectionError("database is locked") sqlite3.OperationalError: database is locked`,
	}
	listMarkerRE = regexp.MustCompile(`^([-*]|\d+\.)\s+`)
)

type workload struct {
	Queries           []string `json:"queries"`
	Errors            []string `json:"errors"`
	Symbols           []string `json:"symbols"`
	SymbolsTotal      int      `json:"symbols_total"`
	Snippets          []string `json:"snippets"`
	SnippetsQualified int      `json:"snippets_qualified"`
	SearchQuery       string   `json:"search_query"`
	FocusCommit       string   `json:"focus_commit"`
	SearchCommit      string   `json:"search_commit"`
	TrackCommit       string   `json:"track_commit"`
}

func gitOutput(dir string, args ...string) string {
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).Output()
	if err != nil {
		log.Fatalf("git -C %s %s: %v", dir, strings.Join(args, " "), err)
	}
	return string(out)
}

func receiverName(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.StarExpr:
		return receiverName(e.X)
	case *ast.ParenExpr:
		return receiverName(e.X)
	case *ast.IndexExpr:
		return receiverName(e.X)
	case *ast.IndexListExpr:
		return receiverName(e.X)
	case *ast.Ident:
		return e.Name
	}
	log.Fatalf("unexpected receiver type %T", expr)
	return ""
}

// truncateRunes cuts b to at most limit bytes, backing up to the start of a rune.
func truncateRunes(b []byte, limit int) []byte {
	if len(b) <= limit {
		return b
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(b[cut]) {
		cut--
	}
	return b[:cut]
}

func fileSymbols(root, rel string) []string {
	abs := filepath.Join(root, rel)
	src, err := os.ReadFile(abs)
	if err != nil {
		log.Fatalf("read %s: %v", abs, err)
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, abs, src, 0)
	if err != nil {
		log.Fatalf("parse %s: %v", abs, err)
	}
	var texts []string
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok {
			continue
		}
		name := fn.Name.Name
		if fn.Recv != nil && len(fn.Recv.List) > 0 {
			name = receiverName(fn.Recv.List[0].Type) + "." + name
		}
		start := fset.Position(fn.Pos()).Offset
		end := fset.Position(fn.End()).Offset
		body := truncateRunes(src[start:end], symbolBytes)
		texts = append(texts, fmt.Sprintf("%s function %s\n%s", rel, name, body))
	}
	return texts
}

func firstRunes(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		r = r[:n]
	}
	return string(r)
}

// snippetLines returns the kept lines of path in file order. A line is kept when, after
// trimming, it does not start with "|", "```" or "#", one leading list marker is removed,
// whitespace is collapsed, and the result is at least minLineRunes characters.
func snippetLines(path string) []string {
	data, err := os.ReadFile(path)
	if err != nil {
		log.Fatalf("read %s: %v", path, err)
	}
	var kept []string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "|") || strings.HasPrefix(line, "```") || strings.HasPrefix(line, "#") {
			continue
		}
		line = listMarkerRE.ReplaceAllString(line, "")
		line = strings.Join(strings.Fields(line), " ")
		if utf8.RuneCountInString(line) >= minLineRunes {
			kept = append(kept, line)
		}
	}
	return kept
}

func snippetsFrom(paths ...string) ([]string, int) {
	var lines []string
	for _, path := range paths {
		lines = append(lines, snippetLines(path)...)
	}
	var out []string
	for _, line := range lines {
		if len(out) == snippetCount {
			break
		}
		out = append(out, firstRunes(line, titleRunes)+"\n"+firstRunes(line, snippetRunes))
	}
	return out, len(lines)
}

func main() {
	outPath := flag.String("out", "", "path of the workload JSON to write")
	flag.Parse()
	if *outPath == "" {
		log.Fatal("-out is required")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		log.Fatal(err)
	}
	focusRoot := filepath.Join(home, "Documents", "GitHub", "focus")
	searchRoot := filepath.Join(home, "Documents", "GitHub", "search")
	trackRoot := filepath.Join(home, "Documents", "GitHub", "track")

	var symbols []string
	total := 0
	for _, rel := range strings.Split(strings.TrimSpace(gitOutput(focusRoot, "ls-files", "internal/*.go")), "\n") {
		if rel == "" || strings.HasSuffix(rel, "_test.go") {
			continue
		}
		for _, text := range fileSymbols(focusRoot, rel) {
			total++
			if len(symbols) < symbolCount {
				symbols = append(symbols, text)
			}
		}
	}

	snippets, qualified := snippetsFrom(
		filepath.Join(searchRoot, "docs", "SPEC.md"),
		filepath.Join(trackRoot, "docs", "SPEC.md"),
	)

	w := workload{
		Queries:           queries,
		Errors:            errorTexts,
		Symbols:           symbols,
		SymbolsTotal:      total,
		Snippets:          snippets,
		SnippetsQualified: qualified,
		SearchQuery:       searchQuery,
		FocusCommit:       strings.TrimSpace(gitOutput(focusRoot, "rev-parse", "HEAD")),
		SearchCommit:      strings.TrimSpace(gitOutput(searchRoot, "rev-parse", "HEAD")),
		TrackCommit:       strings.TrimSpace(gitOutput(trackRoot, "rev-parse", "HEAD")),
	}

	f, err := os.Create(*outPath)
	if err != nil {
		log.Fatal(err)
	}
	enc := json.NewEncoder(f)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(w); err != nil {
		log.Fatal(err)
	}
	if err := f.Close(); err != nil {
		log.Fatal(err)
	}
	fmt.Fprintf(os.Stderr, "symbols=%d (total %d) snippets=%d (qualified lines %d)\n", len(symbols), total, len(snippets), qualified)
}
