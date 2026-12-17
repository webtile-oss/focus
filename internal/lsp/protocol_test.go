package lsp

import (
	"encoding/json"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestClientCapabilitiesPullGate(t *testing.T) {
	pushCaps := NewClientCapabilities(false)
	rawPush, err := json.Marshal(pushCaps)
	if err != nil {
		t.Fatalf("marshal push capabilities: %v", err)
	}
	if strings.Contains(string(rawPush), `"diagnostic"`) {
		t.Fatalf("push capabilities must not advertise textDocument.diagnostic (breaks pyright): %s", rawPush)
	}
	if !pushCaps.TextDocument.PublishDiagnostics.VersionSupport {
		t.Fatal("expected publishDiagnostics.versionSupport=true")
	}
	if !pushCaps.Window.WorkDoneProgress {
		t.Fatal("expected window.workDoneProgress=true")
	}

	pullCaps := NewClientCapabilities(true)
	rawPull, err := json.Marshal(pullCaps)
	if err != nil {
		t.Fatalf("marshal pull capabilities: %v", err)
	}
	if !strings.Contains(string(rawPull), `"diagnostic":{}`) {
		t.Fatalf("pull capabilities should advertise textDocument.diagnostic: %s", rawPull)
	}
}

func TestServerCapabilitiesHelpers(t *testing.T) {
	var res InitializeResult
	raw := `{
		"capabilities": {
			"diagnosticProvider": {"interFileDependencies": true, "workspaceDiagnostics": false},
			"executeCommandProvider": {"commands": ["gopls.diagnose_files", "gopls.tidy"]}
		},
		"serverInfo": {"name": "test-lsp", "version": "1.0.0"}
	}`
	if err := json.Unmarshal([]byte(raw), &res); err != nil {
		t.Fatalf("unmarshal initialize result: %v", err)
	}
	if !res.Capabilities.SupportsPullDiagnostics() {
		t.Fatal("expected SupportsPullDiagnostics=true")
	}
	if !res.Capabilities.SupportsCommand("gopls.diagnose_files") {
		t.Fatal("expected SupportsCommand(gopls.diagnose_files)=true")
	}
	if res.Capabilities.SupportsCommand("gopls.other") {
		t.Fatal("expected SupportsCommand(gopls.other)=false")
	}

	emptyCaps := ServerCapabilities{DiagnosticProvider: json.RawMessage("false")}
	if emptyCaps.SupportsPullDiagnostics() {
		t.Fatal("expected diagnosticProvider=false to report SupportsPullDiagnostics=false")
	}
}

func TestDiagnosticCodeAndSeverityAndSymbolKind(t *testing.T) {
	tests := []struct {
		code any
		want string
	}{
		{nil, ""},
		{"E0308", "E0308"},
		{float64(2322), "2322"},
		{float64(1.5), "1.5"},
		{42, "42"},
		{int64(99), "99"},
		{json.Number("1001"), "1001"},
	}
	for _, tc := range tests {
		d := Diagnostic{Code: tc.code}
		if got := d.CodeString(); got != tc.want {
			t.Errorf("CodeString(%#v) = %q, want %q", tc.code, got, tc.want)
		}
	}

	if got := SeverityString(SeverityError); got != "error" {
		t.Errorf("SeverityString(1) = %q", got)
	}
	if got := SeverityString(SeverityWarning); got != "warning" {
		t.Errorf("SeverityString(2) = %q", got)
	}
	if got := SeverityString(SeverityInfo); got != "info" {
		t.Errorf("SeverityString(3) = %q", got)
	}
	if got := SeverityString(SeverityHint); got != "hint" {
		t.Errorf("SeverityString(4) = %q", got)
	}
	if got := SeverityString(99); got != "unknown" {
		t.Errorf("SeverityString(99) = %q", got)
	}

	if got := SymbolKindString(SymbolKindFunction); got != "function" {
		t.Errorf("SymbolKindString(function) = %q", got)
	}
	if got := SymbolKindString(SymbolKindStruct); got != "struct" {
		t.Errorf("SymbolKindString(struct) = %q", got)
	}
	if got := SymbolKindString(SymbolKindTypeParameter); got != "typeParameter" {
		t.Errorf("SymbolKindString(typeParameter) = %q", got)
	}
	if got := SymbolKindString(999); got != "unknown" {
		t.Errorf("SymbolKindString(999) = %q", got)
	}
}

func TestPathURIHelpers(t *testing.T) {
	dir := t.TempDir()
	sample := filepath.Join(dir, "my dir", "file#1.go")
	uri := PathToURI(sample)
	if !strings.HasPrefix(uri, "file:///") {
		t.Fatalf("PathToURI(%q) = %q, expected file:/// prefix", sample, uri)
	}
	if !strings.Contains(uri, "my%20dir") || !strings.Contains(uri, "file%231.go") {
		t.Fatalf("PathToURI(%q) = %q, expected percent-encoding", sample, uri)
	}
	roundTrip, err := URIToPath(uri)
	if err != nil {
		t.Fatalf("URIToPath(%q) error: %v", uri, err)
	}
	if roundTrip != filepath.Clean(sample) {
		t.Fatalf("URIToPath(%q) = %q, want %q", uri, roundTrip, filepath.Clean(sample))
	}

	// Cross-platform Windows drive letter handling.
	winURI := PathToURI(`C:\Users\dev\my project\app.ts`)
	if winURI != "file:///C:/Users/dev/my%20project/app.ts" {
		t.Fatalf("Windows PathToURI = %q", winURI)
	}
	winPath, err := URIToPath("file:///c%3A/Users/dev/my%20project/app.ts")
	if err != nil {
		t.Fatalf("Windows URIToPath error: %v", err)
	}
	wantWin := "C:/Users/dev/my project/app.ts"
	if runtime.GOOS == "windows" {
		wantWin = filepath.FromSlash(wantWin)
	}
	if winPath != wantWin {
		t.Fatalf("Windows URIToPath = %q, want %q", winPath, wantWin)
	}

	// UNC path handling.
	uncURI := PathToURI(`\\filesrv\share\pkg\main.go`)
	if uncURI != "file://filesrv/share/pkg/main.go" {
		t.Fatalf("UNC PathToURI = %q", uncURI)
	}
	uncPath, err := URIToPath(uncURI)
	if err != nil {
		t.Fatalf("UNC URIToPath error: %v", err)
	}
	wantUNC := "//filesrv/share/pkg/main.go"
	if runtime.GOOS == "windows" {
		wantUNC = `\\filesrv\share\pkg\main.go`
	}
	if uncPath != wantUNC {
		t.Fatalf("UNC URIToPath = %q, want %q", uncPath, wantUNC)
	}

	if _, err := URIToPath("https://example.com/a.go"); err == nil {
		t.Fatal("expected error for non-file URI scheme")
	}
}

func TestWindowsDriveURINormalization(t *testing.T) {
	if got := PathToURI(`c:\Users\dev\app.ts`); got != "file:///C:/Users/dev/app.ts" {
		t.Fatalf("PathToURI(lowercase drive) = %q, want file:///C:/Users/dev/app.ts", got)
	}
	if got := PathToURI(`C:\Users\dev\app.ts`); got != "file:///C:/Users/dev/app.ts" {
		t.Fatalf("PathToURI(uppercase drive) = %q, want file:///C:/Users/dev/app.ts", got)
	}
	wantPath := "C:/Users/dev/app.ts"
	if runtime.GOOS == "windows" {
		wantPath = `C:\Users\dev\app.ts`
	}
	for _, raw := range []string{
		"file:///c%3A/Users/dev/app.ts",
		"file:///c:/Users/dev/app.ts",
		"file:///C%3A/Users/dev/app.ts",
		"file:///C:/Users/dev/app.ts",
	} {
		gotPath, err := URIToPath(raw)
		if err != nil {
			t.Fatalf("URIToPath(%q) error: %v", raw, err)
		}
		if gotPath != wantPath {
			t.Fatalf("URIToPath(%q) = %q, want %q", raw, gotPath, wantPath)
		}
		if gotCanon := canonicalURI(raw); gotCanon != "file:///C:/Users/dev/app.ts" {
			t.Fatalf("canonicalURI(%q) = %q, want file:///C:/Users/dev/app.ts", raw, gotCanon)
		}
	}

	// Verify publishDiagnostics emitted with vscode-uri's lowercase encoded drive letter
	// matches an open document registered under the uppercase drive URI.
	c := &Client{
		openDocs:  map[string]*openDoc{"file:///C:/Users/dev/app.ts": {uri: "file:///C:/Users/dev/app.ts", version: 1}},
		pushState: make(map[string]*pushDiagEntry),
		notifyCh:  make(chan struct{}),
	}
	rawParams := json.RawMessage(`{"uri":"file:///c%3A/Users/dev/app.ts","diagnostics":[{"range":{"start":{"line":0,"character":0},"end":{"line":0,"character":5}},"severity":1,"message":"type mismatch"}]}`)
	c.handleNotification("textDocument/publishDiagnostics", rawParams)
	entry, ok := c.pushState["file:///C:/Users/dev/app.ts"]
	if !ok || len(entry.diagnostics) != 1 || entry.diagnostics[0].Message != "type mismatch" {
		t.Fatalf("publishDiagnostics with lowercase encoded drive URI was dropped: entry=%+v ok=%v", entry, ok)
	}
}

func TestUTF16AndFindSymbolColumn(t *testing.T) {
	// Line contains multi-byte BMP rune 'é' (2 UTF-8 bytes, 1 UTF-16 unit) and
	// supplementary plane emoji '🚀' (4 UTF-8 bytes, 2 UTF-16 code units).
	line := `const café = "🚀"; foobar(); foo(bar)`

	// Byte offset of "foo(bar)"
	idxFoo := strings.Index(line, "foo(bar)")
	if idxFoo < 0 {
		t.Fatal("missing foo(bar)")
	}
	// Runes before "foo(bar)":
	// `const café = "🚀"; foobar(); `
	// Let's verify ByteOffsetToUTF16 vs UTF16ToColumn1Based vs FindSymbolUTF16Column.
	u16, col1, ok := FindSymbolUTF16Column(line, "foo")
	if !ok {
		t.Fatal("expected to find symbol foo")
	}
	wantU16 := ByteOffsetToUTF16(line, idxFoo)
	if u16 != wantU16 {
		t.Fatalf("utf16Col = %d, want %d (must skip foobar and account for surrogate pair)", u16, wantU16)
	}
	// Prefix `const café = "🚀"; foobar(); ` has 28 runes (including 'é' and '🚀'):
	// - 1-based rune column is 29 (28 + 1)
	// - 0-based UTF-16 offset is 29 (28 runes + 1 extra surrogate code unit for '🚀')
	if u16 != 29 {
		t.Fatalf("expected utf16Col=29 (28 runes + 1 extra surrogate unit), got %d", u16)
	}
	if col1 != 29 {
		t.Fatalf("expected col1Based=29 (1-based rune index), got %d", col1)
	}
	// With two supplementary-plane emoji before target, UTF-16 offset exceeds 1-based rune column.
	twoEmoji := "🚀🔥 target"
	u16Two, col1Two, ok := FindSymbolUTF16Column(twoEmoji, "target")
	if !ok || u16Two != 5 || col1Two != 4 {
		t.Fatalf("FindSymbolUTF16Column(%q, target) = (%d, %d, %v), want (5, 4, true)", twoEmoji, u16Two, col1Two, ok)
	}
	if gotByte := UTF16ToByteOffset(line, u16); gotByte != idxFoo {
		t.Fatalf("UTF16ToByteOffset(%d) = %d, want %d", u16, gotByte, idxFoo)
	}
	if gotBack := Column1BasedToUTF16(line, col1); gotBack != u16 {
		t.Fatalf("Column1BasedToUTF16(%d) = %d, want %d", col1, gotBack, u16)
	}

	// Verify UTF16ToColumn1Based right after emoji '🚀'
	emojiLine := "a🚀b"
	// 'a': utf16=0, col1=1; '🚀': utf16=1..2, col1=2; 'b': utf16=3, col1=3
	if got := UTF16ToColumn1Based(emojiLine, 0); got != 1 {
		t.Fatalf("UTF16ToColumn1Based(0) = %d, want 1", got)
	}
	if got := UTF16ToColumn1Based(emojiLine, 1); got != 2 {
		t.Fatalf("UTF16ToColumn1Based(1) = %d, want 2", got)
	}
	if got := UTF16ToColumn1Based(emojiLine, 2); got != 2 {
		t.Fatalf("UTF16ToColumn1Based(2 trailing surrogate) = %d, want 2", got)
	}
	if got := UTF16ToColumn1Based(emojiLine, 3); got != 3 {
		t.Fatalf("UTF16ToColumn1Based(3) = %d, want 3", got)
	}
	if got := ByteOffsetToUTF16(emojiLine, len("a🚀")); got != 3 {
		t.Fatalf("ByteOffsetToUTF16 after emoji = %d, want 3", got)
	}

	// Non-matching word boundary: "foo" inside "foobar" only.
	if _, _, ok := FindSymbolUTF16Column("foobar()", "foo"); ok {
		t.Fatal("should not match foo inside foobar")
	}

	// Non-ASCII symbol name match.
	u16Cafe, col1Cafe, ok := FindSymbolUTF16Column(line, "café")
	if !ok || u16Cafe != 6 || col1Cafe != 7 {
		t.Fatalf("FindSymbolUTF16Column(café) = (%d, %d, %v), want (6, 7, true)", u16Cafe, col1Cafe, ok)
	}
}

func TestHoverFormattingVariants(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "MarkupContent",
			raw:  `{"contents":{"kind":"markdown","value":"func Foo() int\n\nComputes Foo."}}`,
			want: "func Foo() int\n\nComputes Foo.",
		},
		{
			name: "MarkedString plain string",
			raw:  `{"contents":"simple hover"}`,
			want: "simple hover",
		},
		{
			name: "MarkedString object",
			raw:  `{"contents":{"language":"go","value":"var x int"}}`,
			want: "```go\nvar x int\n```",
		},
		{
			name: "MarkedString array",
			raw:  `{"contents":[{"language":"ts","value":"const n: number"},"Docs here"]}`,
			want: "```ts\nconst n: number\n```\n\nDocs here",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var h Hover
			if err := json.Unmarshal([]byte(tc.raw), &h); err != nil {
				t.Fatalf("unmarshal hover: %v", err)
			}
			if got := h.Text(); got != tc.want {
				t.Fatalf("Hover.Text() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestParseDocumentSymbolsAndLocations(t *testing.T) {
	uri := "file:///workspace/a.go"

	hierRaw := json.RawMessage(`[
		{
			"name": "Server",
			"detail": "struct",
			"kind": 23,
			"range": {"start":{"line":1,"character":0},"end":{"line":10,"character":1}},
			"selectionRange": {"start":{"line":1,"character":5},"end":{"line":1,"character":11}},
			"children": [
				{
					"name": "Start",
					"kind": 6,
					"range": {"start":{"line":3,"character":0},"end":{"line":5,"character":1}},
					"selectionRange": {"start":{"line":3,"character":15},"end":{"line":3,"character":20}}
				}
			]
		}
	]`)
	syms, err := ParseDocumentSymbols(uri, hierRaw)
	if err != nil {
		t.Fatalf("ParseDocumentSymbols hierarchical error: %v", err)
	}
	if len(syms) != 2 {
		t.Fatalf("len(syms) = %d, want 2", len(syms))
	}
	if syms[0].Name != "Server" || syms[0].ContainerName != "" || syms[0].URI != uri {
		t.Fatalf("unexpected parent symbol: %+v", syms[0])
	}
	if syms[1].Name != "Start" || syms[1].ContainerName != "Server" {
		t.Fatalf("unexpected child symbol: %+v", syms[1])
	}

	flatRaw := json.RawMessage(`[
		{
			"name": "Helper",
			"kind": 12,
			"containerName": "pkg",
			"location": {"uri":"file:///workspace/a.go","range":{"start":{"line":12,"character":0},"end":{"line":14,"character":1}}}
		}
	]`)
	flatSyms, err := ParseDocumentSymbols(uri, flatRaw)
	if err != nil {
		t.Fatalf("ParseDocumentSymbols flat error: %v", err)
	}
	if len(flatSyms) != 1 || flatSyms[0].Name != "Helper" || flatSyms[0].ContainerName != "pkg" {
		t.Fatalf("unexpected flat symbol: %+v", flatSyms)
	}

	// Single Location, []Location, []LocationLink
	singleLoc, err := ParseLocations(json.RawMessage(`{"uri":"file:///a.go","range":{"start":{"line":2,"character":4},"end":{"line":2,"character":8}}}`))
	if err != nil || len(singleLoc) != 1 || singleLoc[0].Range.Start.Line != 2 {
		t.Fatalf("single location parse = %+v, err=%v", singleLoc, err)
	}
	links, err := ParseLocations(json.RawMessage(`[{"targetUri":"file:///b.go","targetRange":{"start":{"line":1,"character":0},"end":{"line":5,"character":1}},"targetSelectionRange":{"start":{"line":1,"character":5},"end":{"line":1,"character":9}}}]`))
	if err != nil || len(links) != 1 || links[0].URI != "file:///b.go" || links[0].Range.Start.Character != 5 {
		t.Fatalf("locationLink parse = %+v, err=%v", links, err)
	}

	if empty := NormalizeDocumentSymbols(uri, nil); empty == nil || len(empty) != 0 {
		t.Fatalf("NormalizeDocumentSymbols(nil) = %#v, want empty non-nil slice", empty)
	}
}

func FuzzUTF16Conversion(f *testing.F) {
	f.Add("", 0)
	f.Add("hello world", 5)
	f.Add("a🚀b", 1)
	f.Add(`const café = "🚀"; foobar(); foo(bar)`, 20)
	f.Add("日本語テスト🔥🎉", 10)
	f.Add("abc", -5)
	f.Add("abc", 999)

	f.Fuzz(func(t *testing.T, line string, offset int) {
		if len(line) > 4096 {
			return
		}
		// Never panic on arbitrary offsets or invalid UTF-8.
		u16 := ByteOffsetToUTF16(line, offset)
		bOff := UTF16ToByteOffset(line, offset)
		col1 := UTF16ToColumn1Based(line, offset)
		backU16 := Column1BasedToUTF16(line, offset)
		if u16 < 0 || bOff < 0 || bOff > len(line) || col1 < 1 || backU16 < 0 {
			t.Fatalf("invalid bounds for line=%q offset=%d: u16=%d bOff=%d col1=%d backU16=%d", line, offset, u16, bOff, col1, backU16)
		}

		if utf8.ValidString(line) && len(line) <= 512 {
			for byteIdx := range line {
				gotU16 := ByteOffsetToUTF16(line, byteIdx)
				gotByte := UTF16ToByteOffset(line, gotU16)
				if gotByte != byteIdx {
					t.Fatalf("UTF16 round-trip failed for %q at byte %d: u16=%d -> byte=%d", line, byteIdx, gotU16, gotByte)
				}
				gotCol := UTF16ToColumn1Based(line, gotU16)
				if gotBack := Column1BasedToUTF16(line, gotCol); gotBack != gotU16 {
					t.Fatalf("Column1Based round-trip failed for %q at byte %d: u16=%d col=%d -> u16=%d", line, byteIdx, gotU16, gotCol, gotBack)
				}
			}
		}
	})
}

func FuzzURIRoundTrip(f *testing.F) {
	f.Add("")
	f.Add("/workspace/main.go")
	f.Add("/workspace/my dir/file#1.go")
	f.Add("/workspace/a?b=1&c=%20/test.ts")
	f.Add(`C:\Users\dev\my project\app.ts`)
	f.Add(`\\filesrv\share\pkg\main.go`)
	f.Add("file:///tmp/test.go")
	f.Add("https://example.com/a.go")

	f.Fuzz(func(t *testing.T, raw string) {
		if len(raw) > 2048 {
			return
		}
		uri := PathToURI(raw)
		_, _ = URIToPath(raw)
		if uri != "" {
			_, _ = URIToPath(uri)
		}

		// For clean POSIX-style single-segment paths without NUL, backslashes, or slashes,
		// verify lossless PathToURI -> URIToPath round-trip.
		if runtime.GOOS != "windows" && utf8.ValidString(raw) && raw != "" && raw != "." && raw != ".." &&
			!strings.ContainsAny(raw, "/\\\x00") {
			full := "/workspace/" + raw
			gotURI := PathToURI(full)
			gotPath, err := URIToPath(gotURI)
			if err != nil {
				t.Fatalf("URIToPath(PathToURI(%q) = %q) failed: %v", full, gotURI, err)
			}
			if gotPath != full {
				t.Fatalf("URI round-trip mismatch: path=%q uri=%q got=%q", full, gotURI, gotPath)
			}
		}
	})
}

func TestFindSymbolColumnPrefersCodeOverStringsAndComments(t *testing.T) {
	cases := []struct {
		name   string
		file   string
		line   string
		symbol string
		want   int // 1-based rune column, 0 when no match is expected
	}{
		{"go: string before the call", "main.go", `	fmt.Println("Helper called:", Helper(42))`, "Helper", 32},
		{"go: line comment before code", "main.go", `x := 1 // Helper does it` + "\n", "Helper", 11},
		{"go: block comment before code", "main.go", `/* Helper */ Helper()`, "Helper", 14},
		{"go: escaped quote does not end the string", "main.go", `s := "say \"Helper\" " + Helper()`, "Helper", 26},
		{"go: raw string", "main.go", "s := `Helper` + Helper()", "Helper", 17},
		{"go: rune literal does not hide the call", "main.go", `c := 'H'; Helper()`, "Helper", 11},
		{"only occurrence is in a string: first one is returned", "main.go", `log("Helper failed")`, "Helper", 6},
		{"only occurrence is in a comment: first one is returned", "main.go", `x := 1 // Helper`, "Helper", 11},
		{"unterminated string hides the rest of the line", "main.go", `s := "Helper`, "Helper", 7},
		{"python: hash comment", "app.py", `x = 1  # Helper here` + "\n" + ``, "Helper", 10},
		{"python: code after a string", "app.py", `print("Helper:", Helper(1))`, "Helper", 18},
		{"python: f-string interpolation is code", "app.py", `print(f"Helper {Helper(1)}")`, "Helper", 17},
		{"python: doubled braces are literal text", "app.py", `print(f"{{Helper}} {Helper(1)}")`, "Helper", 21},
		{"python: floor division is not a comment", "app.py", `y = a // Helper(2)`, "Helper", 10},
		{"rust: lifetimes do not open a string", "lib.rs", `fn f<'a>(x: &'a str) -> Helper<'a> { Helper::new("Helper") }`, "Helper", 25},
		{"rust: double quoted string", "lib.rs", `println!("Helper {}", Helper(1));`, "Helper", 23},
		{"typescript: template literal interpolation is code", "app.ts", "const s = `Helper ${Helper()}`;", "Helper", 21},
		{"typescript: template literal without interpolation", "app.ts", "const s = `Helper`; Helper();", "Helper", 21},
		{"no occurrence", "main.go", `fmt.Println(1)`, "Helper", 0},
		{"word boundary still applies", "main.go", `HelperX(1); Helper()`, "Helper", 13},
		{"non-ASCII text before the call", "main.go", `s := "é🚀Helper"; Helper()`, "Helper", 18},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			line := strings.TrimSuffix(tc.line, "\n")
			_, col1, ok := FindSymbolUTF16ColumnInFile(tc.file, line, tc.symbol)
			if (tc.want != 0) != ok || (ok && col1 != tc.want) {
				t.Fatalf("FindSymbolUTF16ColumnInFile(%q, %q, %q) = col %d ok %v, want col %d", tc.file, line, tc.symbol, col1, ok, tc.want)
			}
		})
	}
}
