package harnesscan

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
)

// readFile returns the content of the regular file at path. A missing file returns (nil, false) without a finding: most
// tools have only some of the files. A file that is too large, is not a regular file, or cannot be read returns
// (nil, false) with a finding of h. Symbolic links are followed, because users link their configuration files.
func (s *scanner) readFile(h *Harness, path string) ([]byte, bool) {
	if path == "" {
		return nil, false
	}
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false
	}
	if err != nil {
		s.add(h, CodeConfigUnreadable, SeverityWarn, path, path+" cannot be inspected ("+errText(err)+")")
		return nil, false
	}
	if !info.Mode().IsRegular() {
		s.add(h, CodeConfigUnreadable, SeverityWarn, path, path+" is not a regular file, so it was not read")
		return nil, false
	}
	if info.Size() > MaxFileBytes {
		s.add(h, CodeConfigTooLarge, SeverityWarn, path, fmt.Sprintf("%s is %d bytes, over the %d bytes that the scan reads, so it was not read", path, info.Size(), MaxFileBytes))
		return nil, false
	}
	f, err := os.Open(path) //nolint:gosec // G304: path is one of the fixed configuration files of a harness.
	if err != nil {
		s.add(h, CodeConfigUnreadable, SeverityWarn, path, path+" cannot be opened ("+errText(err)+")")
		return nil, false
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, MaxFileBytes+1))
	if err != nil {
		s.add(h, CodeConfigUnreadable, SeverityWarn, path, path+" cannot be read ("+errText(err)+")")
		return nil, false
	}
	if len(data) > MaxFileBytes {
		s.add(h, CodeConfigTooLarge, SeverityWarn, path, path+" grew past the size that the scan reads, so it was not read")
		return nil, false
	}
	return bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")), true
}

// errText names the cause of a file system error without repeating the path.
func errText(err error) string {
	if pe, ok := errors.AsType[*fs.PathError](err); ok {
		err = pe.Err
	}
	return err.Error()
}

// readJSON decodes the JSON file at path into dst. With jsonc set, comments and trailing commas are accepted. It
// returns false for a missing file, and for a file that cannot be used, which becomes a finding. The finding names the
// byte offset of a syntax error and never the text around it.
func (s *scanner) readJSON(h *Harness, path string, dst any, jsonc bool) bool {
	data, ok := s.readFile(h, path)
	if !ok {
		return false
	}
	if jsonc {
		data = stripJSONC(data)
	}
	if err := json.Unmarshal(data, dst); err != nil {
		s.add(h, CodeConfigInvalid, SeverityWarn, path, path+" is not valid JSON"+jsonErrorWhere(err)+"; it was not used")
		return false
	}
	return true
}

// jsonErrorWhere describes where a JSON error is, without quoting the file.
func jsonErrorWhere(err error) string {
	if syn, ok := errors.AsType[*json.SyntaxError](err); ok {
		return fmt.Sprintf(" (syntax error at byte %d)", syn.Offset)
	}
	if _, ok := errors.AsType[*json.UnmarshalTypeError](err); ok {
		return " (a value has an unexpected type)"
	}
	return ""
}

// readTOML parses the TOML file at path. It returns nil for a missing file and for a file that cannot be used; the
// latter becomes a finding that names the line and never its text.
func (s *scanner) readTOML(h *Harness, path string) map[string]any {
	data, ok := s.readFile(h, path)
	if !ok {
		return nil
	}
	doc, err := parseTOML(data)
	if err != nil {
		s.add(h, CodeConfigInvalid, SeverityWarn, path, path+" is not valid TOML ("+err.Error()+"); it was not used")
		return nil
	}
	return doc
}

// stripJSONC removes // and /* */ comments and the commas that precede a closing bracket, outside strings, so that
// encoding/json reads a JSON-with-comments file. Offsets of a later syntax error shift, which is acceptable for a message.
func stripJSONC(data []byte) []byte {
	out := make([]byte, 0, len(data))
	inString := false
	for i := 0; i < len(data); i++ {
		c := data[i]
		if inString {
			out = append(out, c)
			switch c {
			case '\\':
				if i+1 < len(data) {
					i++
					out = append(out, data[i])
				}
			case '"':
				inString = false
			}
			continue
		}
		switch {
		case c == '"':
			inString = true
			out = append(out, c)
		case c == '/' && i+1 < len(data) && data[i+1] == '/':
			for i < len(data) && data[i] != '\n' {
				i++
			}
			if i < len(data) {
				out = append(out, '\n')
			}
		case c == '/' && i+1 < len(data) && data[i+1] == '*':
			i += 2
			for i+1 < len(data) && (data[i] != '*' || data[i+1] != '/') {
				if data[i] == '\n' {
					out = append(out, '\n')
				}
				i++
			}
			i++
		case c == ',':
			// A comma is trailing when the next token, past blanks and comments, closes an object or an array.
			if trailingComma(data, i+1) {
				continue
			}
			out = append(out, c)
		default:
			out = append(out, c)
		}
	}
	return out
}

// trailingComma reports whether the first token at or after i, skipping blanks and comments, is } or ].
func trailingComma(data []byte, i int) bool {
	for i < len(data) {
		switch c := data[i]; {
		case c == ' ' || c == '\t' || c == '\r' || c == '\n':
			i++
		case c == '/' && i+1 < len(data) && data[i+1] == '/':
			for i < len(data) && data[i] != '\n' {
				i++
			}
		case c == '/' && i+1 < len(data) && data[i+1] == '*':
			i += 2
			for i+1 < len(data) && (data[i] != '*' || data[i+1] != '/') {
				i++
			}
			i += 2
		default:
			return c == '}' || c == ']'
		}
	}
	return false
}
