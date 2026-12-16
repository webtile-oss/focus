package lsp

import (
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// lexicalStyle describes which parts of a source line are not code: line comments, block comments, and string
// literals. It is a per-line approximation (a literal or comment that continues from an earlier line is not
// known), good enough to prefer the occurrence of a symbol that is code over one named in a string or comment.
type lexicalStyle struct {
	slashComments bool   // "//" starts a line comment and "/* ... */" a block comment
	hashComments  bool   // "#" starts a line comment
	quotes        string // characters that open and close a string literal on one line
	// backtickEscapes is false for Go raw strings, whose backslashes are ordinary characters.
	backtickEscapes bool
	// templateLiterals makes a backtick string a JavaScript template literal, whose ${...} parts are code.
	templateLiterals bool
	// formatStrings makes a string with an f prefix a Python format string, whose {...} parts are code.
	formatStrings bool
}

var (
	cLikeStyle  = lexicalStyle{slashComments: true, quotes: "\"'`"}
	scriptStyle = lexicalStyle{slashComments: true, quotes: "\"'`", backtickEscapes: true, templateLiterals: true}
	pythonStyle = lexicalStyle{hashComments: true, quotes: "\"'", formatStrings: true}
	// Rust uses a single quote for lifetimes ('a) as well as for characters, so only double quotes open a string.
	rustStyle = lexicalStyle{slashComments: true, quotes: "\""}
)

func lexicalStyleForFile(path string) lexicalStyle {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".py", ".pyi":
		return pythonStyle
	case ".rs":
		return rustStyle
	case ".ts", ".tsx", ".mts", ".cts", ".js", ".jsx", ".mjs", ".cjs":
		return scriptStyle
	default:
		return cLikeStyle
	}
}

// codeBytes reports for each byte of line whether it is code, that is outside any string literal and comment.
func codeBytes(line string, style lexicalStyle) []bool {
	code := make([]bool, len(line))
	for i := range code {
		code[i] = true
	}
	mark := func(from, to int) {
		for j := from; j < to && j < len(code); j++ {
			code[j] = false
		}
	}
	for i := 0; i < len(line); {
		c := line[i]
		switch {
		case style.slashComments && c == '/' && strings.HasPrefix(line[i:], "//"):
			mark(i, len(line))
			return code
		case style.slashComments && c == '/' && strings.HasPrefix(line[i:], "/*"):
			end := strings.Index(line[i+2:], "*/")
			if end < 0 {
				mark(i, len(line))
				return code
			}
			mark(i, i+2+end+2)
			i += 2 + end + 2
		case style.hashComments && c == '#':
			mark(i, len(line))
			return code
		case strings.IndexByte(style.quotes, c) >= 0:
			var end int
			switch {
			case c == '`' && style.templateLiterals:
				end = interpolatedEnd(line, i, "${", code)
			case style.formatStrings && isFormatStringPrefix(line[:i]):
				end = interpolatedEnd(line, i, "{", code)
			default:
				end = stringEnd(line, i, style)
				mark(i, end)
			}
			i = end
		default:
			i++
		}
	}
	return code
}

// stringEnd returns the index just past the string literal that opens at line[open], or len(line) when it is not
// closed on this line.
func stringEnd(line string, open int, style lexicalStyle) int {
	quote := line[open]
	escapes := quote != '`' || style.backtickEscapes
	for i := open + 1; i < len(line); i++ {
		switch {
		case escapes && line[i] == '\\':
			i++
		case line[i] == quote:
			return i + 1
		}
	}
	return len(line)
}

// interpolatedEnd marks the text of the string literal that opens at line[open] as not code and returns the index
// just past the literal. The parts that start with opener and end at the matching "}" ("${...}" in a template
// literal, "{...}" in a Python format string) stay code, because that is where a symbol is really used.
func interpolatedEnd(line string, open int, opener string, code []bool) int {
	quote := line[open]
	code[open] = false
	for i := open + 1; i < len(line); {
		switch {
		case line[i] == '\\':
			code[i] = false
			if i+1 < len(line) {
				code[i+1] = false
			}
			i += 2
		case line[i] == quote:
			code[i] = false
			return i + 1
		case opener == "{" && strings.HasPrefix(line[i:], "{{"):
			// A doubled brace writes a literal brace in a format string.
			code[i], code[i+1] = false, false
			i += 2
		case strings.HasPrefix(line[i:], opener):
			for j := range len(opener) {
				code[i+j] = false
			}
			i += len(opener)
			for depth := 1; i < len(line) && depth > 0; i++ {
				switch line[i] {
				case '{':
					depth++
				case '}':
					depth--
				}
				if depth == 0 {
					code[i] = false
				}
			}
		default:
			code[i] = false
			i++
		}
	}
	return len(line)
}

// isFormatStringPrefix reports whether the string literal that starts right after before is a Python format
// string: its prefix letters (r, b, u, f in any case) include an f.
func isFormatStringPrefix(before string) bool {
	n := 0
	hasF := false
	for i := len(before) - 1; i >= 0 && n < 3; i-- {
		switch before[i] {
		case 'f', 'F':
			hasF = true
		case 'r', 'R', 'b', 'B', 'u', 'U':
		default:
			return hasF && !isIdentByte(before[i])
		}
		n++
	}
	return hasF && n < 3
}

func isIdentByte(b byte) bool {
	return b == '_' || b == '$' || b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= 0x80
}

// FindSymbolUTF16ColumnInFile is FindSymbolUTF16Column for a line of the named file: the comment and string
// syntax of the file's language decides which occurrences are code.
func FindSymbolUTF16ColumnInFile(path, lineText, symbol string) (utf16Col int, col1Based int, ok bool) {
	return findSymbolColumn(lineText, symbol, lexicalStyleForFile(path))
}

// FindSymbolUTF16Column locates symbol in lineText respecting identifier word boundaries and returns its
// 0-based UTF-16 column, 1-based rune column, and whether a match was found. An occurrence in code wins over
// one inside a string literal or comment (using C-like syntax); the first occurrence anywhere is returned only
// when the line has none in code.
func FindSymbolUTF16Column(lineText, symbol string) (utf16Col int, col1Based int, ok bool) {
	return findSymbolColumn(lineText, symbol, cLikeStyle)
}

func findSymbolColumn(lineText, symbol string, style lexicalStyle) (utf16Col int, col1Based int, ok bool) {
	if symbol == "" || lineText == "" {
		return 0, 0, false
	}
	firstRune, _ := utf8.DecodeRuneInString(symbol)
	lastRune, _ := utf8.DecodeLastRuneInString(symbol)
	checkLeft := isIdentRune(firstRune)
	checkRight := isIdentRune(lastRune)

	var code []bool
	first := -1
	searchFrom := 0
	for searchFrom <= len(lineText)-len(symbol) {
		rel := strings.Index(lineText[searchFrom:], symbol)
		if rel < 0 {
			break
		}
		idx := searchFrom + rel
		end := idx + len(symbol)

		leftOK := true
		if checkLeft && idx > 0 {
			prev, _ := utf8.DecodeLastRuneInString(lineText[:idx])
			leftOK = !isIdentRune(prev)
		}
		rightOK := true
		if checkRight && end < len(lineText) {
			next, _ := utf8.DecodeRuneInString(lineText[end:])
			rightOK = !isIdentRune(next)
		}
		if leftOK && rightOK {
			if first < 0 {
				first = idx
			}
			if code == nil {
				code = codeBytes(lineText, style)
			}
			if code[idx] {
				return columnsAt(lineText, idx)
			}
		}
		_, size := utf8.DecodeRuneInString(lineText[idx:])
		if size <= 0 {
			size = 1
		}
		searchFrom = idx + size
	}
	if first < 0 {
		return 0, 0, false
	}
	return columnsAt(lineText, first)
}

func columnsAt(lineText string, byteIdx int) (utf16Col int, col1Based int, ok bool) {
	u16 := ByteOffsetToUTF16(lineText, byteIdx)
	return u16, UTF16ToColumn1Based(lineText, u16), true
}
