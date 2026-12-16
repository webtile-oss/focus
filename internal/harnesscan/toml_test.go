package harnesscan

import (
	"errors"
	"math"
	"reflect"
	"strings"
	"testing"
)

func TestParseTOMLValues(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		src  string
		want map[string]any
	}{
		{name: "empty file", src: "", want: map[string]any{}},
		{name: "comments and blank lines", src: "# a comment\n\n  # another\n", want: map[string]any{}},
		{name: "basic string", src: `a = "hello"`, want: map[string]any{"a": "hello"}},
		{name: "literal string keeps backslashes", src: `a = 'C:\tmp\n'`, want: map[string]any{"a": `C:\tmp\n`}},
		{name: "escapes", src: `a = "t\tn\nq\"b\\u\u00e9U\U0001F600e\e"`, want: map[string]any{"a": "t\tn\nq\"b\\u\u00e9U\U0001F600e\x1b"}},
		{name: "booleans", src: "a = true\nb = false", want: map[string]any{"a": true, "b": false}},
		{name: "integers", src: "a = 42\nb = -7\nc = +3\nd = 1_000\ne = 0xff\nf = 0o17\ng = 0b101\nh = 0", want: map[string]any{"a": int64(42), "b": int64(-7), "c": int64(3), "d": int64(1000), "e": int64(255), "f": int64(15), "g": int64(5), "h": int64(0)}},
		{name: "floats", src: "a = 1.5\nb = -2e3\nc = 6.02e+23", want: map[string]any{"a": 1.5, "b": -2000.0, "c": 6.02e+23}},
		{name: "dates stay text", src: "a = 1979-05-27\nb = 1979-05-27T07:32:00Z\nc = 1979-05-27 07:32:00\nd = 07:32:00", want: map[string]any{"a": "1979-05-27", "b": "1979-05-27T07:32:00Z", "c": "1979-05-27 07:32:00", "d": "07:32:00"}},
		{name: "array", src: `a = [1, 2, 3]`, want: map[string]any{"a": []any{int64(1), int64(2), int64(3)}}},
		{name: "empty array", src: `a = []`, want: map[string]any{"a": []any{}}},
		{name: "multi-line array with comments and trailing comma", src: "a = [\n  \"x\", # first\n  \"y\",\n]\n", want: map[string]any{"a": []any{"x", "y"}}},
		{name: "nested arrays", src: `a = [[1, 2], ["x"]]`, want: map[string]any{"a": []any{[]any{int64(1), int64(2)}, []any{"x"}}}},
		{name: "inline table", src: `a = { b = 1, c = "x", d = { e = true } }`, want: map[string]any{"a": map[string]any{"b": int64(1), "c": "x", "d": map[string]any{"e": true}}}},
		{name: "empty inline table", src: `a = {}`, want: map[string]any{"a": map[string]any{}}},
		{name: "table header", src: "[a]\nb = 1\n[c.d]\ne = 2", want: map[string]any{"a": map[string]any{"b": int64(1)}, "c": map[string]any{"d": map[string]any{"e": int64(2)}}}},
		{name: "quoted table key with dots", src: "[mcp_servers.\"my.server\"]\ncommand = \"x\"", want: map[string]any{"mcp_servers": map[string]any{"my.server": map[string]any{"command": "x"}}}},
		{name: "literal quoted key", src: "['a b']\nc = 1", want: map[string]any{"a b": map[string]any{"c": int64(1)}}},
		{name: "dotted keys", src: "a.b.c = 1\na.b.d = 2", want: map[string]any{"a": map[string]any{"b": map[string]any{"c": int64(1), "d": int64(2)}}}},
		{name: "array of tables", src: "[[s]]\nn = 1\n[[s]]\nn = 2", want: map[string]any{"s": []any{map[string]any{"n": int64(1)}, map[string]any{"n": int64(2)}}}},
		{name: "subtable of an array of tables", src: "[[s]]\nn = 1\n[s.t]\nm = 2", want: map[string]any{"s": []any{map[string]any{"n": int64(1), "t": map[string]any{"m": int64(2)}}}}},
		{name: "multi-line basic string", src: "a = \"\"\"\nline1\nline2\\\n   joined\"\"\"", want: map[string]any{"a": "line1\nline2joined"}},
		{name: "multi-line literal string", src: "a = '''\nraw \\n\nend'''", want: map[string]any{"a": "raw \\n\nend"}},
		{name: "multi-line string with quotes at the end", src: `a = """x"""" `, want: map[string]any{"a": `x"`}},
		{name: "windows line endings", src: "a = 1\r\nb = \"x\"\r\n", want: map[string]any{"a": int64(1), "b": "x"}},
		{name: "table after values", src: "top = 1\n[t]\nin = 2", want: map[string]any{"top": int64(1), "t": map[string]any{"in": int64(2)}}},
		{name: "comment after a value", src: "a = 1 # one\nb = \"#not a comment\" # real", want: map[string]any{"a": int64(1), "b": "#not a comment"}},
		{
			name: "a Codex configuration",
			src: `model = "gpt-5.5"
[features]
hooks = true

[mcp_servers.webtile-scrape]
command = "/usr/local/bin/webtile-scrape"
args = ["mcp"]
env_vars = ["XDG_RUNTIME_DIR", "XDG_DATA_HOME"]
enabled = true

[mcp_servers.other]
url = "https://example.test/mcp"
headers = { "x-key" = "SECRET" }

[hooks.state."/home/u/.codex/hooks.json:post_tool_use:1:0"]
trusted_hash = "sha256:bbbb"
`,
			want: map[string]any{
				"model":    "gpt-5.5",
				"features": map[string]any{"hooks": true},
				"mcp_servers": map[string]any{
					"webtile-scrape": map[string]any{"command": "/usr/local/bin/webtile-scrape", "args": []any{"mcp"}, "env_vars": []any{"XDG_RUNTIME_DIR", "XDG_DATA_HOME"}, "enabled": true},
					"other":          map[string]any{"url": "https://example.test/mcp", "headers": map[string]any{"x-key": "SECRET"}},
				},
				"hooks": map[string]any{"state": map[string]any{"/home/u/.codex/hooks.json:post_tool_use:1:0": map[string]any{"trusted_hash": "sha256:bbbb"}}},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := parseTOML([]byte(tt.src))
			if err != nil {
				t.Fatalf("parseTOML() error = %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("parseTOML() =\n%#v\nwant\n%#v", got, tt.want)
			}
		})
	}
}

func TestParseTOMLSpecialFloats(t *testing.T) {
	t.Parallel()
	got, err := parseTOML([]byte("a = inf\nb = -inf\nc = nan"))
	if err != nil {
		t.Fatal(err)
	}
	a, okA := got["a"].(float64)
	b, okB := got["b"].(float64)
	c, okC := got["c"].(float64)
	if !okA || !okB || !okC || !math.IsInf(a, 1) || !math.IsInf(b, -1) || !math.IsNaN(c) {
		t.Fatalf("special floats = %#v", got)
	}
}

func TestParseTOMLRejects(t *testing.T) {
	t.Parallel()
	const secret = "s3cr3t-token-value"
	tests := []struct {
		name     string
		src      string
		wantLine int
	}{
		{name: "key without value", src: "a =", wantLine: 1},
		{name: "key without equals", src: "a 1", wantLine: 1},
		{name: "duplicate key", src: "a = 1\na = 2", wantLine: 2},
		{name: "duplicate table", src: "[a]\nb = 1\n[a]\nc = 2", wantLine: 3},
		{name: "table over a value", src: "a = 1\n[a]\nb = 2", wantLine: 2},
		{name: "unclosed string", src: "ok = 1\na = \"" + secret, wantLine: 2},
		{name: "unclosed array", src: "a = [1, 2", wantLine: 1},
		{name: "unclosed inline table", src: "a = { b = \"" + secret + "\"", wantLine: 1},
		{name: "unclosed multi-line string reports the last line", src: "a = \"\"\"\n" + secret, wantLine: 2},
		{name: "unknown escape", src: `a = "\q"`, wantLine: 1},
		{name: "short unicode escape", src: `a = "\u12"`, wantLine: 1},
		{name: "text after a value", src: "a = 1 " + secret, wantLine: 1},
		{name: "bare word value", src: "a = " + secret, wantLine: 1},
		{name: "leading zero integer", src: "a = 0755", wantLine: 1},
		{name: "double underscore", src: "a = 1__0", wantLine: 1},
		{name: "missing array comma", src: "a = [1 2]", wantLine: 1},
		{name: "bad table header", src: "[a", wantLine: 1},
		{name: "bad array table header", src: "[[a]", wantLine: 1},
		{name: "key needing quotes", src: "a b = 1", wantLine: 1},
		{name: "path through a value", src: "a = 1\na.b = 2", wantLine: 2},
		{name: "invalid UTF-8", src: "a = \"\xff\"", wantLine: 1},
		{name: "array of tables over a table", src: "[a]\nb = 1\n[[a]]", wantLine: 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := parseTOML([]byte(tt.src))
			if err == nil {
				t.Fatalf("parseTOML(%q) = %#v, want an error", tt.src, got)
			}
			var te *tomlError
			if !errors.As(err, &te) {
				t.Fatalf("error %v is not a *tomlError", err)
			}
			if te.line != tt.wantLine {
				t.Fatalf("error line = %d, want %d (%v)", te.line, tt.wantLine, err)
			}
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("error %q repeats the file content", err)
			}
		})
	}
}

func TestParseTOMLDepthLimit(t *testing.T) {
	t.Parallel()
	src := "a = " + strings.Repeat("[", 200) + strings.Repeat("]", 200)
	if _, err := parseTOML([]byte(src)); err == nil {
		t.Fatal("parseTOML() accepted 200 levels of nesting, want an error")
	}
	ok := "a = " + strings.Repeat("[", 30) + strings.Repeat("]", 30)
	if _, err := parseTOML([]byte(ok)); err != nil {
		t.Fatalf("parseTOML() rejected 30 levels of nesting: %v", err)
	}
}

func FuzzParseTOML(f *testing.F) {
	for _, seed := range []string{"a = 1", "[a.b]\nc = [1, {d = 2}]", "a = \"\"\"x\"\"\"", "[[s]]\nn = 1", "a.b = 'x'"} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(_ *testing.T, data []byte) {
		// The parser must return, with a value or an error, and never panic.
		_, _ = parseTOML(data)
	})
}
