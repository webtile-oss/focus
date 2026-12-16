package harnesscan

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"
)

// tomlError is a parse failure of parseTOML. It names the line and what was expected, never the text of the line: a
// configuration file can hold tokens, and an error message must not repeat them.
type tomlError struct {
	line int
	msg  string
}

func (e *tomlError) Error() string {
	return fmt.Sprintf("line %d: %s", e.line, e.msg)
}

// maxTOMLDepth bounds the nesting of arrays and inline tables, so a hostile file cannot exhaust the stack.
const maxTOMLDepth = 64

// parseTOML reads the subset of TOML 1.0 that harness configuration files use and returns it as nested
// map[string]any, []any, string, int64, float64 and bool values. Dates and times are kept as their text in a string.
// It supports comments, bare and quoted keys, dotted keys, [table] and [[array.of.tables]] headers, basic, literal and
// multi-line strings, integers (decimal, hex, octal, binary, underscores), floats, booleans, arrays, and inline tables.
// It rejects duplicate keys and tables, and malformed input, with a *tomlError.
func parseTOML(data []byte) (map[string]any, error) {
	if !utf8.Valid(data) {
		return nil, &tomlError{line: 1, msg: "the file is not valid UTF-8"}
	}
	p := &tomlParser{src: string(data), line: 1}
	root := map[string]any{}
	p.root = root
	p.current = root
	if err := p.parse(); err != nil {
		return nil, err
	}
	return root, nil
}

type tomlParser struct {
	src  string
	pos  int
	line int
	root map[string]any
	// current is the table that key/value lines are written to.
	current map[string]any
	// defined records the tables that a [header] created explicitly, by their dotted path, so a repeat is an error.
	defined map[string]bool
}

func (p *tomlParser) fail(msg string) error {
	return &tomlError{line: p.line, msg: msg}
}

func (p *tomlParser) eof() bool { return p.pos >= len(p.src) }

func (p *tomlParser) peek() byte {
	if p.eof() {
		return 0
	}
	return p.src[p.pos]
}

// skipSpace skips spaces and tabs.
func (p *tomlParser) skipSpace() {
	for !p.eof() && (p.src[p.pos] == ' ' || p.src[p.pos] == '\t') {
		p.pos++
	}
}

// skipComment skips a comment up to, not including, the newline.
func (p *tomlParser) skipComment() {
	if p.peek() == '#' {
		for !p.eof() && p.src[p.pos] != '\n' {
			p.pos++
		}
	}
}

// skipBlank skips whitespace, newlines and comments, as inside an array.
func (p *tomlParser) skipBlank() {
	for !p.eof() {
		switch p.src[p.pos] {
		case ' ', '\t', '\r':
			p.pos++
		case '\n':
			p.pos++
			p.line++
		case '#':
			p.skipComment()
		default:
			return
		}
	}
}

// endLine requires the rest of the line to be blank or a comment, and consumes the newline.
func (p *tomlParser) endLine() error {
	p.skipSpace()
	p.skipComment()
	if p.eof() {
		return nil
	}
	switch p.src[p.pos] {
	case '\r':
		p.pos++
		if p.peek() != '\n' {
			return p.fail("a carriage return must be followed by a newline")
		}
		fallthrough
	case '\n':
		p.pos++
		p.line++
		return nil
	default:
		return p.fail("unexpected text after a value")
	}
}

func (p *tomlParser) parse() error {
	p.defined = map[string]bool{}
	for {
		p.skipBlank()
		if p.eof() {
			return nil
		}
		var err error
		if p.peek() == '[' {
			err = p.parseHeader()
		} else {
			err = p.parseKeyValue(p.current)
		}
		if err != nil {
			return err
		}
		if err := p.endLine(); err != nil {
			return err
		}
	}
}

// parseHeader reads a [table] or [[array.of.tables]] header and makes it the current table.
func (p *tomlParser) parseHeader() error {
	p.pos++ // [
	isArray := false
	if p.peek() == '[' {
		isArray = true
		p.pos++
	}
	p.skipSpace()
	path, err := p.parseKeyPath()
	if err != nil {
		return err
	}
	p.skipSpace()
	if p.peek() != ']' {
		return p.fail("a table header must end with ]")
	}
	p.pos++
	if isArray {
		if p.peek() != ']' {
			return p.fail("an array-of-tables header must end with ]]")
		}
		p.pos++
	}
	joined := strings.Join(path, "\x00")
	if isArray {
		table, err := p.appendArrayTable(path)
		if err != nil {
			return err
		}
		p.current = table
		return nil
	}
	if p.defined[joined] {
		return p.fail("a table is defined twice")
	}
	table, err := p.descend(p.root, path, true)
	if err != nil {
		return err
	}
	p.defined[joined] = true
	p.current = table
	return nil
}

// descend returns the table at path below base, creating tables that are missing. A path through an array of tables
// continues in the array's last table. With create false, a missing table is an error.
func (p *tomlParser) descend(base map[string]any, path []string, create bool) (map[string]any, error) {
	table := base
	for _, key := range path {
		switch next := table[key].(type) {
		case nil:
			if !create {
				return nil, p.fail("a key path leads through a missing table")
			}
			child := map[string]any{}
			table[key] = child
			table = child
		case map[string]any:
			table = next
		case []any:
			if len(next) == 0 {
				return nil, p.fail("a key path leads through an empty array")
			}
			last, ok := next[len(next)-1].(map[string]any)
			if !ok {
				return nil, p.fail("a key path leads through an array of values, not tables")
			}
			table = last
		default:
			return nil, p.fail("a key path leads through a value that is not a table")
		}
	}
	return table, nil
}

func (p *tomlParser) appendArrayTable(path []string) (map[string]any, error) {
	parent, err := p.descend(p.root, path[:len(path)-1], true)
	if err != nil {
		return nil, err
	}
	key := path[len(path)-1]
	child := map[string]any{}
	switch existing := parent[key].(type) {
	case nil:
		parent[key] = []any{child}
	case []any:
		parent[key] = append(existing, child)
	default:
		return nil, p.fail("a key is used as an array of tables and as another kind of value")
	}
	return child, nil
}

// parseKeyPath reads a dotted key: bare or quoted parts separated by dots.
func (p *tomlParser) parseKeyPath() ([]string, error) {
	var path []string
	for {
		p.skipSpace()
		part, err := p.parseKeyPart()
		if err != nil {
			return nil, err
		}
		path = append(path, part)
		p.skipSpace()
		if p.peek() != '.' {
			return path, nil
		}
		p.pos++
	}
}

func isBareKeyByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-'
}

func (p *tomlParser) parseKeyPart() (string, error) {
	switch p.peek() {
	case '"':
		return p.parseBasicString()
	case '\'':
		return p.parseLiteralString()
	}
	start := p.pos
	for !p.eof() && isBareKeyByte(p.src[p.pos]) {
		p.pos++
	}
	if p.pos == start {
		return "", p.fail("a key is missing or has a character that needs quotes")
	}
	return p.src[start:p.pos], nil
}

// parseKeyValue reads "key = value" into table. A dotted key creates the tables on its way.
func (p *tomlParser) parseKeyValue(table map[string]any) error {
	path, err := p.parseKeyPath()
	if err != nil {
		return err
	}
	p.skipSpace()
	if p.peek() != '=' {
		return p.fail("a key must be followed by =")
	}
	p.pos++
	p.skipSpace()
	value, err := p.parseValue(0)
	if err != nil {
		return err
	}
	holder, err := p.descend(table, path[:len(path)-1], true)
	if err != nil {
		return err
	}
	key := path[len(path)-1]
	if _, exists := holder[key]; exists {
		return p.fail("a key is defined twice")
	}
	holder[key] = value
	return nil
}

func (p *tomlParser) parseValue(depth int) (any, error) {
	if depth > maxTOMLDepth {
		return nil, p.fail("values are nested too deeply")
	}
	if p.eof() {
		return nil, p.fail("a value is missing")
	}
	switch c := p.peek(); c {
	case '"':
		if strings.HasPrefix(p.src[p.pos:], `"""`) {
			return p.parseMultilineBasic()
		}
		return p.parseBasicString()
	case '\'':
		if strings.HasPrefix(p.src[p.pos:], `'''`) {
			return p.parseMultilineLiteral()
		}
		return p.parseLiteralString()
	case '[':
		return p.parseArray(depth)
	case '{':
		return p.parseInlineTable(depth)
	default:
		return p.parseScalar()
	}
}

// parseScalar reads a boolean, number, or date up to the next delimiter.
func (p *tomlParser) parseScalar() (any, error) {
	start := p.pos
	for !p.eof() {
		c := p.src[p.pos]
		if c == ',' || c == ']' || c == '}' || c == '#' || c == '\n' || c == '\r' {
			break
		}
		// A date and a time are separated by a space: "1979-05-27 07:32:00".
		if c == ' ' || c == '\t' {
			rest := strings.TrimLeft(p.src[p.pos:], " \t")
			if len(rest) > 0 && rest[0] >= '0' && rest[0] <= '9' && looksLikeDate(p.src[start:p.pos]) {
				p.pos += len(p.src[p.pos:]) - len(rest)
				continue
			}
			break
		}
		p.pos++
	}
	text := strings.TrimRight(p.src[start:p.pos], " \t")
	switch text {
	case "":
		return nil, p.fail("a value is missing")
	case "true":
		return true, nil
	case "false":
		return false, nil
	case "inf", "+inf":
		return math.Inf(1), nil
	case "-inf":
		return math.Inf(-1), nil
	case "nan", "+nan", "-nan":
		return math.NaN(), nil
	}
	if looksLikeDate(text) {
		return text, nil
	}
	clean := strings.ReplaceAll(text, "_", "")
	if n, err := strconv.ParseInt(clean, 0, 64); err == nil && validNumberText(text) {
		return n, nil
	}
	if f, err := strconv.ParseFloat(clean, 64); err == nil && validNumberText(text) {
		return f, nil
	}
	return nil, p.fail("a value is not a string, number, boolean, date, array or table")
}

// looksLikeDate reports whether s starts like a TOML date or time: 1979-05-27, 07:32:00.
func looksLikeDate(s string) bool {
	if len(s) >= 10 && s[4] == '-' && s[7] == '-' && isDigits(s[:4]) && isDigits(s[5:7]) && isDigits(s[8:10]) {
		return true
	}
	return len(s) >= 8 && s[2] == ':' && s[5] == ':' && isDigits(s[:2]) && isDigits(s[3:5])
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// validNumberText rejects spellings that strconv accepts and TOML does not: a leading or trailing underscore, doubled
// underscores, and the hexadecimal float form.
func validNumberText(s string) bool {
	if strings.HasPrefix(s, "_") || strings.HasSuffix(s, "_") || strings.Contains(s, "__") || strings.Contains(s, "_.") || strings.Contains(s, "._") {
		return false
	}
	lower := strings.ToLower(strings.TrimLeft(s, "+-"))
	if strings.HasPrefix(lower, "0x") || strings.HasPrefix(lower, "0o") || strings.HasPrefix(lower, "0b") {
		return !strings.ContainsAny(lower, ".p") || strings.HasPrefix(lower, "0b")
	}
	// strconv base-0 parsing reads "0755" as octal; TOML forbids leading zeros.
	digits := strings.TrimLeft(s, "+-")
	return len(digits) < 2 || digits[0] != '0' || digits[1] == '.' || digits[1] == 'e' || digits[1] == 'E'
}

func (p *tomlParser) parseArray(depth int) (any, error) {
	p.pos++ // [
	items := []any{}
	for {
		p.skipBlank()
		if p.eof() {
			return nil, p.fail("an array is not closed")
		}
		if p.peek() == ']' {
			p.pos++
			return items, nil
		}
		value, err := p.parseValue(depth + 1)
		if err != nil {
			return nil, err
		}
		items = append(items, value)
		p.skipBlank()
		switch p.peek() {
		case ',':
			p.pos++
		case ']':
		default:
			return nil, p.fail("array values must be separated by commas")
		}
	}
}

func (p *tomlParser) parseInlineTable(depth int) (any, error) {
	p.pos++ // {
	table := map[string]any{}
	p.skipSpace()
	if p.peek() == '}' {
		p.pos++
		return table, nil
	}
	for {
		p.skipSpace()
		if p.eof() || p.peek() == '\n' {
			return nil, p.fail("an inline table is not closed on its line")
		}
		if err := p.parseKeyValueDepth(table, depth+1); err != nil {
			return nil, err
		}
		p.skipSpace()
		switch p.peek() {
		case ',':
			p.pos++
		case '}':
			p.pos++
			return table, nil
		default:
			return nil, p.fail("inline table entries must be separated by commas")
		}
	}
}

// parseKeyValueDepth is parseKeyValue for a table nested depth levels deep.
func (p *tomlParser) parseKeyValueDepth(table map[string]any, depth int) error {
	path, err := p.parseKeyPath()
	if err != nil {
		return err
	}
	p.skipSpace()
	if p.peek() != '=' {
		return p.fail("a key must be followed by =")
	}
	p.pos++
	p.skipSpace()
	value, err := p.parseValue(depth)
	if err != nil {
		return err
	}
	holder, err := p.descend(table, path[:len(path)-1], true)
	if err != nil {
		return err
	}
	key := path[len(path)-1]
	if _, exists := holder[key]; exists {
		return p.fail("a key is defined twice")
	}
	holder[key] = value
	return nil
}

func (p *tomlParser) parseLiteralString() (string, error) {
	p.pos++ // '
	start := p.pos
	for !p.eof() {
		switch p.src[p.pos] {
		case '\'':
			s := p.src[start:p.pos]
			p.pos++
			return s, nil
		case '\n':
			return "", p.fail("a string is not closed on its line")
		}
		p.pos++
	}
	return "", p.fail("a string is not closed")
}

func (p *tomlParser) parseBasicString() (string, error) {
	p.pos++ // "
	var b strings.Builder
	for !p.eof() {
		c := p.src[p.pos]
		switch c {
		case '"':
			p.pos++
			return b.String(), nil
		case '\n':
			return "", p.fail("a string is not closed on its line")
		case '\\':
			p.pos++
			if err := p.parseEscape(&b); err != nil {
				return "", err
			}
		default:
			b.WriteByte(c)
			p.pos++
		}
	}
	return "", p.fail("a string is not closed")
}

// parseEscape reads the escape after a backslash into b.
func (p *tomlParser) parseEscape(b *strings.Builder) error {
	if p.eof() {
		return p.fail("a string ends in a backslash")
	}
	c := p.src[p.pos]
	p.pos++
	switch c {
	case 'b':
		b.WriteByte('\b')
	case 't':
		b.WriteByte('\t')
	case 'n':
		b.WriteByte('\n')
	case 'f':
		b.WriteByte('\f')
	case 'r':
		b.WriteByte('\r')
	case 'e':
		b.WriteByte(0x1b)
	case '"':
		b.WriteByte('"')
	case '\\':
		b.WriteByte('\\')
	case 'u', 'U':
		n := 4
		if c == 'U' {
			n = 8
		}
		if p.pos+n > len(p.src) {
			return p.fail("a unicode escape is cut short")
		}
		code, err := strconv.ParseUint(p.src[p.pos:p.pos+n], 16, 32)
		if err != nil || !utf8.ValidRune(rune(code)) { //nolint:gosec // G115: ParseUint with 32 bits and ValidRune bound the value.
			return p.fail("a unicode escape is not a valid code point")
		}
		p.pos += n
		b.WriteRune(rune(code)) //nolint:gosec // G115: checked by ValidRune above.
	default:
		return p.fail("a string has an unknown escape")
	}
	return nil
}

func (p *tomlParser) parseMultilineLiteral() (string, error) {
	p.pos += 3
	p.skipFirstNewline()
	start := p.pos
	for !p.eof() {
		if strings.HasPrefix(p.src[p.pos:], "'''") {
			end := p.pos
			p.pos += 3
			// Up to two more quotes may end the string: '''a'''' is "a'".
			for extra := 0; extra < 2 && p.peek() == '\''; extra++ {
				end++
				p.pos++
			}
			return p.src[start:end], nil
		}
		if p.src[p.pos] == '\n' {
			p.line++
		}
		p.pos++
	}
	return "", p.fail("a multi-line string is not closed")
}

func (p *tomlParser) parseMultilineBasic() (string, error) {
	p.pos += 3
	p.skipFirstNewline()
	var b strings.Builder
	for !p.eof() {
		if strings.HasPrefix(p.src[p.pos:], `"""`) {
			p.pos += 3
			for extra := 0; extra < 2 && p.peek() == '"'; extra++ {
				b.WriteByte('"')
				p.pos++
			}
			return b.String(), nil
		}
		c := p.src[p.pos]
		switch c {
		case '\\':
			p.pos++
			// A backslash at the end of a line trims the newline and the whitespace after it.
			rest := p.src[p.pos:]
			trimmed := strings.TrimLeft(rest, " \t")
			if strings.HasPrefix(trimmed, "\n") || strings.HasPrefix(trimmed, "\r\n") {
				p.pos += len(rest) - len(trimmed)
				for !p.eof() && (p.src[p.pos] == ' ' || p.src[p.pos] == '\t' || p.src[p.pos] == '\n' || p.src[p.pos] == '\r') {
					if p.src[p.pos] == '\n' {
						p.line++
					}
					p.pos++
				}
				continue
			}
			if err := p.parseEscape(&b); err != nil {
				return "", err
			}
		case '\n':
			p.line++
			b.WriteByte(c)
			p.pos++
		default:
			b.WriteByte(c)
			p.pos++
		}
	}
	return "", p.fail("a multi-line string is not closed")
}

// skipFirstNewline drops the newline that directly follows the opening delimiter of a multi-line string.
func (p *tomlParser) skipFirstNewline() {
	if strings.HasPrefix(p.src[p.pos:], "\r\n") {
		p.pos += 2
		p.line++
	} else if p.peek() == '\n' {
		p.pos++
		p.line++
	}
}
