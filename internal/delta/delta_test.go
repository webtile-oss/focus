package delta

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/webtile-oss/focus/internal/engine"
)

func TestMapLinesBasicAndEdits(t *testing.T) {
	t.Parallel()
	t.Run("empty", func(t *testing.T) {
		got := MapLines("", "a\nb")
		if len(got) != 1 || got[0] != 0 {
			t.Fatalf("MapLines empty oldText = %v, want [0]", got)
		}
		got = MapLines("a\nb", "")
		if len(got) != 3 || got[1] != 0 || got[2] != 0 {
			t.Fatalf("MapLines empty newText = %v, want [0 0 0]", got)
		}
	})

	t.Run("insert above", func(t *testing.T) {
		oldText := "line1\nline2\nline3\n"
		newText := "inserted1\ninserted2\nline1\nline2\nline3\n"
		got := MapLines(oldText, newText)
		want := []int{0, 3, 4, 5, 6}
		assertIntSliceEqual(t, got, want)
	})

	t.Run("delete above and modify middle", func(t *testing.T) {
		oldText := "header\nkeep1\noldMid\nkeep2"
		newText := "keep1\nnewMid\nkeep2"
		got := MapLines(oldText, newText)
		want := []int{0, 0, 1, 0, 3}
		assertIntSliceEqual(t, got, want)
	})

	t.Run("crlf normalization", func(t *testing.T) {
		oldText := "a\r\nb\r\nc\r\n"
		newText := "x\na\nb\nc\n"
		got := MapLines(oldText, newText)
		want := []int{0, 2, 3, 4, 5}
		assertIntSliceEqual(t, got, want)
	})
}

func TestDiffShiftsAllSeveritiesZeroFalseRepeats(t *testing.T) {
	t.Parallel()
	oldText := strings.Join([]string{
		"package main",
		"",
		"func main() {",
		"\tunused := 1",      // line 4: error
		"\tdeprecated()",     // line 5: warning
		"\tinfoNote()",       // line 6: info
		"\thintStyle()",      // line 7: hint
		"\tprintln(okValue)", // line 8
		"}",
	}, "\n")

	// Insert 5 lines above line 4 and delete 0 lines; then delete 1 line above later.
	newTextInsert := strings.Join([]string{
		"package main",
		"// added comment 1",
		"// added comment 2",
		"// added comment 3",
		"// added comment 4",
		"// added comment 5",
		"",
		"func main() {",
		"\tunused := 1",      // line 9 (+5)
		"\tdeprecated()",     // line 10 (+5)
		"\tinfoNote()",       // line 11 (+5)
		"\thintStyle()",      // line 12 (+5)
		"\tprintln(okValue)", // line 13
		"}",
	}, "\n")

	before := []engine.Diagnostic{
		{File: "main.go", Line: 4, Column: 2, Severity: "error", Code: "E1", Message: "unused declared and not used"},
		{File: "main.go", Line: 5, Column: 2, Severity: "warning", Code: "W1", Message: "deprecated is deprecated"},
		{File: "main.go", Line: 6, Column: 2, Severity: "info", Code: "I1", Message: "consider simplifying call"},
		{File: "main.go", Line: 7, Column: 2, Severity: "hint", Code: "H1", Message: "inline variable"},
	}

	afterShifted := []engine.Diagnostic{
		{File: "./main.go", Line: 9, Column: 2, Severity: "error", Code: "E1", Message: "unused declared and not used"},
		{File: "main.go", Line: 10, Column: 2, Severity: "warning", Code: "W1", Message: "deprecated is deprecated"},
		{File: "main.go", Line: 11, Column: 2, Severity: "info", Code: "I1", Message: "consider simplifying call"},
		{File: "main.go", Line: 12, Column: 2, Severity: "hint", Code: "H1", Message: "inline variable"},
	}

	res := Diff(
		before,
		afterShifted,
		map[string]string{"main.go": oldText},
		map[string]string{"main.go": newTextInsert},
	)
	if len(res.New) != 0 {
		t.Fatalf("expected 0 new diagnostics after inserting lines above, got %+v", res.New)
	}
	if res.FilteredPreExisting != 4 {
		t.Fatalf("FilteredPreExisting = %d, want 4", res.FilteredPreExisting)
	}

	// Now delete lines above (newTextInsert -> oldText) and verify reverse shift also has 0 repeats.
	resDel := Diff(
		afterShifted,
		before,
		map[string]string{"main.go": newTextInsert},
		map[string]string{"main.go": oldText},
	)
	if len(resDel.New) != 0 {
		t.Fatalf("expected 0 new diagnostics after deleting lines above, got %+v", resDel.New)
	}
	if resDel.FilteredPreExisting != 4 {
		t.Fatalf("FilteredPreExisting = %d, want 4", resDel.FilteredPreExisting)
	}
}

func TestDiffNewErrorInSameFile(t *testing.T) {
	t.Parallel()
	oldText := "package p\n\nfunc f() {\n\tbadOld()\n\tok()\n}\n"
	newText := "package p\n// comment\n\nfunc f() {\n\tbadOld()\n\tbrandNewBug()\n\tok()\n}\n"

	before := []engine.Diagnostic{
		{File: "p.go", Line: 4, Column: 2, Severity: "error", Message: "undefined: badOld"},
	}
	after := []engine.Diagnostic{
		{File: "p.go", Line: 5, Column: 2, Severity: "error", Message: "undefined: badOld"},
		{File: "p.go", Line: 6, Column: 2, Severity: "error", Message: "undefined: brandNewBug"},
	}

	res := Diff(before, after, map[string]string{"p.go": oldText}, map[string]string{"p.go": newText})
	if res.FilteredPreExisting != 1 {
		t.Fatalf("FilteredPreExisting = %d, want 1", res.FilteredPreExisting)
	}
	if len(res.New) != 1 {
		t.Fatalf("len(New) = %d, want 1 (%+v)", len(res.New), res.New)
	}
	if res.New[0].Message != "undefined: brandNewBug" || res.New[0].Line != 6 {
		t.Fatalf("unexpected new diagnostic: %+v", res.New[0])
	}
}

func TestDiffCrossFileCallerBreakage(t *testing.T) {
	t.Parallel()
	before := []engine.Diagnostic{
		{File: "pkg/api.go", Line: 10, Column: 1, Severity: "warning", Message: "exported func lacks comment"},
	}
	after := []engine.Diagnostic{
		{File: "pkg/api.go", Line: 12, Column: 1, Severity: "warning", Message: "exported func lacks comment"},
		{File: "cmd/caller.go", Line: 25, Column: 8, Severity: "error", Message: "not enough arguments in call to api.Run"},
		{File: "cmd/other.go", Line: 7, Column: 4, Severity: "error", Message: "not enough arguments in call to api.Run"},
	}

	oldAPI := strings.Repeat("\n", 9) + "func Run() {}\n"
	newAPI := strings.Repeat("\n", 11) + "func Run(ctx int) {}\n"

	// Note: untouched files cmd/caller.go and cmd/other.go are not even in fileTexts maps.
	res := Diff(
		before,
		after,
		map[string]string{"pkg/api.go": oldAPI},
		map[string]string{"pkg/api.go": newAPI},
	)
	if res.FilteredPreExisting != 1 {
		t.Fatalf("FilteredPreExisting = %d, want 1", res.FilteredPreExisting)
	}
	if len(res.New) != 2 {
		t.Fatalf("len(New) = %d, want 2 (%+v)", len(res.New), res.New)
	}
	if res.New[0].File != "cmd/caller.go" || res.New[1].File != "cmd/other.go" {
		t.Fatalf("unexpected cross-file diagnostics ordering: %+v", res.New)
	}
}

func TestDiffDuplicateDiagnosticsConsumedOnce(t *testing.T) {
	t.Parallel()
	oldText := "package p\nfunc f() {\n\tx := bad()\n\ty := ok()\n}\n"
	newText := "package p\nfunc f() {\n\tx := bad()\n\ty := ok()\n\tz := bad()\n}\n"

	before := []engine.Diagnostic{
		{File: "p.go", Line: 3, Column: 7, Severity: "error", Code: "Undeclared", Message: "undefined: bad"},
	}
	after := []engine.Diagnostic{
		{File: "p.go", Line: 3, Column: 7, Severity: "error", Code: "Undeclared", Message: "undefined: bad"},
		{File: "p.go", Line: 5, Column: 7, Severity: "error", Code: "Undeclared", Message: "undefined: bad"},
	}

	res := Diff(before, after, map[string]string{"p.go": oldText}, map[string]string{"p.go": newText})
	if res.FilteredPreExisting != 1 {
		t.Fatalf("FilteredPreExisting = %d, want 1", res.FilteredPreExisting)
	}
	if len(res.New) != 1 || res.New[0].Line != 5 {
		t.Fatalf("expected only line 5 duplicate as new, got %+v", res.New)
	}

	// Same-line duplicates: 2 before diagnostics at cols 5 and 20, 3 after diagnostics at cols 5, 20, 30.
	sameLineBefore := []engine.Diagnostic{
		{File: "p.go", Line: 3, Column: 5, Severity: "error", Message: "undefined: x"},
		{File: "p.go", Line: 3, Column: 20, Severity: "error", Message: "undefined: x"},
	}
	sameLineAfter := []engine.Diagnostic{
		{File: "p.go", Line: 3, Column: 5, Severity: "error", Message: "undefined: x"},
		{File: "p.go", Line: 3, Column: 20, Severity: "error", Message: "undefined: x"},
		{File: "p.go", Line: 3, Column: 30, Severity: "error", Message: "undefined: x"},
	}
	resSameLine := Diff(sameLineBefore, sameLineAfter, nil, nil)
	if resSameLine.FilteredPreExisting != 2 || len(resSameLine.New) != 1 || resSameLine.New[0].Column != 30 {
		t.Fatalf("same-line duplicates: filtered=%d new=%+v", resSameLine.FilteredPreExisting, resSameLine.New)
	}

	// Severity escalation (warning -> error) must be surfaced as New.
	resEsc := Diff(
		[]engine.Diagnostic{{File: "p.go", Line: 3, Column: 1, Severity: "warning", Code: "W1", Message: "shadowed"}},
		[]engine.Diagnostic{{File: "p.go", Line: 3, Column: 1, Severity: "error", Code: "W1", Message: "shadowed"}},
		nil,
		nil,
	)
	if resEsc.FilteredPreExisting != 0 || len(resEsc.New) != 1 || resEsc.New[0].Severity != "error" {
		t.Fatalf("expected severity upgrade to be reported as New, got filtered=%d new=%+v", resEsc.FilteredPreExisting, resEsc.New)
	}
}

func TestDiffPass2FallbackWindow(t *testing.T) {
	t.Parallel()
	// Line 4 itself is slightly edited (so LCS maps line 4 -> 0), while lines 1..3 and 5..6 match.
	// Pass 2 should match the pre-existing diagnostic at the interpolated line (new line 6).
	oldText := "l1\nl2\nl3\nvar x = badCall(1)\nl5\nl6\n"
	newText := "add1\nadd2\nl1\nl2\nl3\nvar x = badCall(2) // edited\nl5\nl6\n"

	before := []engine.Diagnostic{
		{File: "f.go", Line: 4, Column: 9, Severity: "error", Code: "E1", Message: "undefined: badCall"},
	}
	after := []engine.Diagnostic{
		{File: "f.go", Line: 6, Column: 9, Severity: "error", Code: "E1", Message: "undefined: badCall"},
	}

	res := Diff(before, after, map[string]string{"f.go": oldText}, map[string]string{"f.go": newText})
	if res.FilteredPreExisting != 1 || len(res.New) != 0 {
		t.Fatalf("expected pass-2 fallback to suppress slightly edited line, got filtered=%d new=%+v", res.FilteredPreExisting, res.New)
	}

	// Conversely, if the old diagnostic on line 4 was fixed and a brand-new identical
	// diagnostic appears 40 lines away (outside fallback window), it must be reported as New.
	var oldLines, newLines []string
	for i := 1; i <= 60; i++ {
		oldLines = append(oldLines, fmt.Sprintf("line_%03d", i))
		newLines = append(newLines, fmt.Sprintf("line_%03d", i))
	}
	oldLines[3] = "old_bug()"
	newLines[3] = "fixed_now()"
	newLines[49] = "new_far_bug()"

	resFar := Diff(
		[]engine.Diagnostic{{File: "far.go", Line: 4, Column: 1, Severity: "error", Message: "boom"}},
		[]engine.Diagnostic{{File: "far.go", Line: 50, Column: 1, Severity: "error", Message: "boom"}},
		map[string]string{"far.go": strings.Join(oldLines, "\n")},
		map[string]string{"far.go": strings.Join(newLines, "\n")},
	)
	if resFar.FilteredPreExisting != 0 || len(resFar.New) != 1 || resFar.New[0].Line != 50 {
		t.Fatalf("expected far-away diagnostic to be reported as New, got filtered=%d new=%+v", resFar.FilteredPreExisting, resFar.New)
	}
}

func TestDiffDeterministicOrderingAndPathNormalization(t *testing.T) {
	t.Parallel()
	after := []engine.Diagnostic{
		{File: "z/b.go", Line: 2, Column: 1, Severity: "error", Message: "m2"},
		{File: `a\b.go`, Line: 10, Column: 5, Severity: "warning", Message: "warn"},
		{File: "./a/b.go", Line: 10, Column: 5, Severity: "error", Message: "err"},
		{File: "a/b.go", Line: 3, Column: 9, Severity: "info", Message: "b msg"},
		{File: "a/b.go", Line: 3, Column: 9, Severity: "info", Message: "a msg"},
		{File: "a/b.go", Line: 3, Column: 2, Severity: "hint", Message: "earlier col"},
	}

	res := Diff(nil, after, nil, nil)
	if len(res.New) != len(after) {
		t.Fatalf("len(New) = %d, want %d", len(res.New), len(after))
	}

	gotOrder := make([]string, len(res.New))
	for i, d := range res.New {
		gotOrder[i] = fmt.Sprintf("%s:%d:%d:%s:%s", normalizePath(d.File), d.Line, d.Column, d.Severity, d.Message)
	}
	wantOrder := []string{
		"a/b.go:3:2:hint:earlier col",
		"a/b.go:3:9:info:a msg",
		"a/b.go:3:9:info:b msg",
		"a/b.go:10:5:error:err",
		"a/b.go:10:5:warning:warn",
		"z/b.go:2:1:error:m2",
	}
	for i := range wantOrder {
		if gotOrder[i] != wantOrder[i] {
			t.Fatalf("order[%d] = %q, want %q\nfull=%v", i, gotOrder[i], wantOrder[i], gotOrder)
		}
	}
}

func TestMapLinesLargeFileFallback(t *testing.T) {
	t.Parallel()
	t.Run("unique lines >4500 with top and bottom edits", func(t *testing.T) {
		const n = 5000
		oldLines := make([]string, n)
		for i := range n {
			oldLines[i] = fmt.Sprintf("func fn_%05d() int { return %d }", i+1, i+1)
		}

		// Edit near top (insert 3 lines at line 10) AND near bottom (delete line 4990, modify line 4995)
		// so prefix+suffix trimming leaves a middle span >4500 lines and forces fallback.
		newLines := make([]string, 0, n+5)
		newLines = append(newLines, oldLines[:10]...)
		newLines = append(newLines, "// inserted A", "// inserted B", "// inserted C")
		newLines = append(newLines, oldLines[10:4989]...)
		// skip oldLines[4989] (1-based line 4990)
		newLines = append(newLines, oldLines[4990:4994]...)
		newLines = append(newLines, "// modified line 4995")
		newLines = append(newLines, oldLines[4995:]...)

		oldText := strings.Join(oldLines, "\n")
		newText := strings.Join(newLines, "\n")

		start := time.Now()
		m := MapLines(oldText, newText)
		elapsed := time.Since(start)
		if elapsed > 2*time.Second {
			t.Fatalf("large file MapLines took too long: %s", elapsed)
		}

		assertValidMonotonicMap(t, oldLines, newLines, m)

		// Unchanged line before top edit: old 5 -> new 5.
		if m[5] != 5 {
			t.Fatalf("m[5] = %d, want 5", m[5])
		}
		// Unchanged line between top (+3) and bottom edits: old 2500 -> new 2503.
		if m[2500] != 2503 {
			t.Fatalf("m[2500] = %d, want 2503", m[2500])
		}
		// Deleted line 4990 -> 0.
		if m[4990] != 0 {
			t.Fatalf("m[4990] = %d, want 0", m[4990])
		}
		// Modified line 4995 -> 0.
		if m[4995] != 0 {
			t.Fatalf("m[4995] = %d, want 0", m[4995])
		}
		// Unchanged line after both edits (+3 -1 = +2): old 4998 -> new 5000.
		if m[4998] != 5000 {
			t.Fatalf("m[4998] = %d, want 5000", m[4998])
		}

		// Verify Diff suppresses a shifted diagnostic at old line 2500 -> new line 2503.
		res := Diff(
			[]engine.Diagnostic{{File: "big.go", Line: 2500, Column: 1, Severity: "warning", Message: "pre-existing"}},
			[]engine.Diagnostic{
				{File: "big.go", Line: 2503, Column: 1, Severity: "warning", Message: "pre-existing"},
				{File: "big.go", Line: 12, Column: 1, Severity: "error", Message: "introduced"},
			},
			map[string]string{"big.go": oldText},
			map[string]string{"big.go": newText},
		)
		if res.FilteredPreExisting != 1 || len(res.New) != 1 || res.New[0].Line != 12 {
			t.Fatalf("large file Diff failed: filtered=%d new=%+v", res.FilteredPreExisting, res.New)
		}
	})

	t.Run("repeated blocks >4500 exercises hash-bucket anchors", func(t *testing.T) {
		// Every line appears 3 times so Patience finds zero unique lines,
		// directly exercising the hash-bucket Hunt-Szymanski fallback.
		const blockSize = 1600
		oldLines := make([]string, 0, blockSize*3)
		for range 3 {
			for i := range blockSize {
				oldLines = append(oldLines, fmt.Sprintf("repeated_pattern_%04d", i))
			}
		}

		newLines := make([]string, 0, len(oldLines)+2)
		newLines = append(newLines, "top_edit_marker")
		newLines = append(newLines, oldLines...)
		newLines = append(newLines, "bottom_edit_marker")

		oldText := strings.Join(oldLines, "\n")
		newText := strings.Join(newLines, "\n")

		start := time.Now()
		m := MapLines(oldText, newText)
		elapsed := time.Since(start)
		if elapsed > 2*time.Second {
			t.Fatalf("hash-bucket MapLines took too long: %s", elapsed)
		}

		assertValidMonotonicMap(t, oldLines, newLines, m)

		matched := 0
		for i := 1; i < len(m); i++ {
			if m[i] == i+1 {
				matched++
			}
		}
		if matched != len(oldLines) {
			t.Fatalf("matched %d/%d shifted lines, want exact %d", matched, len(oldLines), len(oldLines))
		}
	})
}

func assertValidMonotonicMap(t *testing.T, oldLines, newLines []string, m []int) {
	t.Helper()
	if len(m) != len(oldLines)+1 {
		t.Fatalf("len(m) = %d, want %d", len(m), len(oldLines)+1)
	}
	if m[0] != 0 {
		t.Fatalf("m[0] = %d, want 0", m[0])
	}
	prevNew := 0
	for oldLine := 1; oldLine <= len(oldLines); oldLine++ {
		newLine := m[oldLine]
		if newLine == 0 {
			continue
		}
		if newLine < 1 || newLine > len(newLines) {
			t.Fatalf("m[%d] = %d out of range [1, %d]", oldLine, newLine, len(newLines))
		}
		if newLine <= prevNew {
			t.Fatalf("non-monotonic mapping at oldLine %d: m[%d]=%d <= prev=%d", oldLine, oldLine, newLine, prevNew)
		}
		if oldLines[oldLine-1] != newLines[newLine-1] {
			t.Fatalf("mismatched line at old %d -> new %d: %q != %q", oldLine, newLine, oldLines[oldLine-1], newLines[newLine-1])
		}
		prevNew = newLine
	}
}

func assertIntSliceEqual(t *testing.T, got, want []int) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("len = %d (%v), want %d (%v)", len(got), got, len(want), want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("index %d: got %d, want %d (full got=%v want=%v)", i, got[i], want[i], got, want)
		}
	}
}

func FuzzMapLines(f *testing.F) {
	f.Add("", "")
	f.Add("a\nb\nc\n", "x\na\nb\nc\n")
	f.Add("a\r\nb\r\nc\r\n", "a\nb\nd\nc\n")
	f.Add("same\nsame\nsame\n", "same\ninserted\nsame\n")
	f.Add("line1\nline2\nline3", "line3\nline2\nline1")

	f.Fuzz(func(t *testing.T, oldText, newText string) {
		if len(oldText) > 64*1024 || len(newText) > 64*1024 {
			return
		}
		m := MapLines(oldText, newText)
		oldLines := splitLines(oldText)
		newLines := splitLines(newText)
		assertValidMonotonicMap(t, oldLines, newLines, m)
	})
}

func BenchmarkMapLines(b *testing.B) {
	b.Run("exact_200_lines", func(b *testing.B) {
		const n = 200
		oldLines := make([]string, n)
		for i := range n {
			oldLines[i] = fmt.Sprintf("func fn_%04d(x int) int { return x + %d }", i, i)
		}
		newLines := make([]string, 0, n+5)
		newLines = append(newLines, oldLines[:20]...)
		newLines = append(newLines, "// added 1", "// added 2", "// added 3")
		newLines = append(newLines, oldLines[20:100]...)
		newLines = append(newLines, "// edited line")
		newLines = append(newLines, oldLines[101:]...)

		oldText := strings.Join(oldLines, "\n")
		newText := strings.Join(newLines, "\n")

		for b.Loop() {
			_ = MapLines(oldText, newText)
		}
	})

	b.Run("fallback_5000_lines", func(b *testing.B) {
		const n = 5000
		oldLines := make([]string, n)
		for i := range n {
			oldLines[i] = fmt.Sprintf("func fn_%05d() int { return %d }", i+1, i+1)
		}
		newLines := make([]string, 0, n+5)
		newLines = append(newLines, oldLines[:10]...)
		newLines = append(newLines, "// ins A", "// ins B")
		newLines = append(newLines, oldLines[10:4990]...)
		newLines = append(newLines, "// modified")
		newLines = append(newLines, oldLines[4991:]...)

		oldText := strings.Join(oldLines, "\n")
		newText := strings.Join(newLines, "\n")

		for b.Loop() {
			_ = MapLines(oldText, newText)
		}
	})
}
