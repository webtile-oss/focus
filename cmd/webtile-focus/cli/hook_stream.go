package cli

import (
	"encoding/json"
	"io"
	"os"
	"strings"
)

const (
	// hookMaxStreamBytes caps total stdin read from a hook invocation so huge payloads (such as
	// multi-megabyte tool_response.originalFile fields) are parsed without mid-JSON truncation
	// while still bounding memory and CPU on pathological inputs.
	hookMaxStreamBytes = 32 << 20
	// hookMaxFiles caps the number of file paths extracted from one hook payload.
	hookMaxFiles = 128
	// hookMaxScalarBytes bounds non-patch scalar string fields retained from hook payloads.
	hookMaxScalarBytes = 64 << 10
)

var hookPatchHeaders = []string{
	"*** Update File:",
	"*** Add File:",
	"*** Delete File:",
	"*** Move to:",
}

// skipHookKeys names large content/output fields that carry no workspace or file metadata
// needed by diagnostics hooks and can be skipped during streaming decode.
var skipHookKeys = map[string]struct{}{
	"tool_response":   {},
	"toolResponse":    {},
	"originalFile":    {},
	"original_file":   {},
	"content":         {},
	"new_string":      {},
	"old_string":      {},
	"newString":       {},
	"oldString":       {},
	"new_source":      {},
	"newSource":       {},
	"oldText":         {},
	"newText":         {},
	"structuredPatch": {},
	"stdout":          {},
	"stderr":          {},
	"output":          {},
	"result":          {},
	"diff":            {},
}

type hookFieldCollector struct {
	payload    hookPayload
	seenFiles  map[string]struct{}
	phaseRank  int
	convRank   int
	wsRank     int
	toolRank   int
	wsFromList string
}

func newHookFieldCollector() *hookFieldCollector {
	return &hookFieldCollector{
		seenFiles: make(map[string]struct{}),
		phaseRank: 999,
		convRank:  999,
		wsRank:    999,
		toolRank:  999,
	}
}

func (c *hookFieldCollector) addFile(path string) {
	path = strings.TrimSpace(path)
	if path == "" || len(path) > hookMaxScalarBytes || len(c.payload.Files) >= hookMaxFiles {
		return
	}
	if _, dup := c.seenFiles[path]; dup {
		return
	}
	c.seenFiles[path] = struct{}{}
	c.payload.Files = append(c.payload.Files, path)
}

func (c *hookFieldCollector) addPatchFiles(command string) {
	for _, f := range patchFiles(command) {
		c.addFile(f)
	}
}

func (c *hookFieldCollector) result() hookPayload {
	if c.payload.Workspace == "" {
		c.payload.Workspace = c.wsFromList
	}
	return c.payload
}

// readHookPayload streams and extracts metadata from an optional hook JSON document on r
// without blocking on an interactive terminal or truncating payloads over 1 MiB.
func readHookPayload(r io.Reader) (hookPayload, error) {
	if r == nil {
		return hookPayload{}, nil
	}
	if f, ok := r.(*os.File); ok {
		if info, err := f.Stat(); err == nil && info.Mode()&os.ModeCharDevice != 0 {
			return hookPayload{}, nil
		}
	}
	limited := io.LimitReader(r, hookMaxStreamBytes)
	c := newHookFieldCollector()
	if err := streamHookRoot(limited, c); err != nil {
		return c.result(), err
	}
	return c.result(), nil
}

func streamHookRoot(r io.Reader, c *hookFieldCollector) error {
	dec := json.NewDecoder(r)
	tok, err := dec.Token()
	if err != nil {
		if err == io.EOF {
			return nil
		}
		return err
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return &json.SyntaxError{}
	}
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return err
		}
		key, ok := keyTok.(string)
		if !ok {
			return &json.SyntaxError{}
		}
		if err := readRootField(dec, key, c); err != nil {
			return err
		}
	}
	_, err = dec.Token() // consume '}'
	return err
}

func readRootField(dec *json.Decoder, key string, c *hookFieldCollector) error {
	if _, skip := skipHookKeys[key]; skip {
		return skipJSONValue(dec)
	}
	if rank, ok := phaseKeyRank(key); ok {
		s, err := readOptionalString(dec)
		if err != nil {
			return err
		}
		if norm := normalizeHookPhase(s); norm != "" && rank < c.phaseRank {
			c.phaseRank = rank
			c.payload.Phase = norm
		}
		return nil
	}
	if rank, ok := convKeyRank(key); ok {
		s, err := readOptionalString(dec)
		if err != nil {
			return err
		}
		if s != "" && rank < c.convRank {
			c.convRank = rank
			c.payload.ConversationID = s
		}
		return nil
	}
	if rank, ok := workspaceKeyRank(key); ok {
		s, err := readOptionalString(dec)
		if err != nil {
			return err
		}
		if s != "" && rank < c.wsRank {
			c.wsRank = rank
			c.payload.Workspace = s
		}
		return nil
	}
	if rank, ok := toolNameKeyRank(key); ok {
		s, err := readOptionalString(dec)
		if err != nil {
			return err
		}
		if s != "" && rank < c.toolRank {
			c.toolRank = rank
			c.payload.ToolName = s
		}
		return nil
	}
	switch key {
	case "review_only", "reviewOnly":
		b, err := readOptionalBool(dec)
		if err != nil {
			return err
		}
		if b {
			c.payload.ReviewOnly = true
		}
		return nil
	case "workspacePaths":
		return readFirstWorkspacePath(dec, c)
	case "toolCall":
		return readToolCallObject(dec, c)
	case "tool_input", "toolInput", "input", "args", "arguments":
		return readNestedFileContainer(dec, c)
	default:
		return readFileBearingField(dec, key, c)
	}
}

func readToolCallObject(dec *json.Decoder, c *hookFieldCollector) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	if tok == nil {
		return nil
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return skipAfterFirstToken(dec, tok)
	}
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return err
		}
		key, ok := keyTok.(string)
		if !ok {
			return &json.SyntaxError{}
		}
		switch key {
		case "name":
			s, err := readOptionalString(dec)
			if err != nil {
				return err
			}
			if s != "" && c.toolRank > 100 {
				c.toolRank = 100
				c.payload.ToolName = s
			}
		case "args", "arguments", "input":
			if err := readNestedFileContainer(dec, c); err != nil {
				return err
			}
		default:
			if err := skipJSONValue(dec); err != nil {
				return err
			}
		}
	}
	_, err = dec.Token()
	return err
}

func readNestedFileContainer(dec *json.Decoder, c *hookFieldCollector) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	switch v := tok.(type) {
	case nil:
		return nil
	case string:
		trimmed := strings.TrimSpace(v)
		if strings.HasPrefix(trimmed, "{") {
			sub := json.NewDecoder(strings.NewReader(trimmed))
			_ = readNestedFileContainer(sub, c)
		} else {
			c.addPatchFiles(v)
		}
		return nil
	case json.Delim:
		if v == '{' {
			for dec.More() {
				keyTok, err := dec.Token()
				if err != nil {
					return err
				}
				key, ok := keyTok.(string)
				if !ok {
					return &json.SyntaxError{}
				}
				if err := readFileBearingField(dec, key, c); err != nil {
					return err
				}
			}
			_, err = dec.Token()
			return err
		}
		return skipAfterFirstToken(dec, tok)
	default:
		return nil
	}
}

func readFileBearingField(dec *json.Decoder, key string, c *hookFieldCollector) error {
	if _, skip := skipHookKeys[key]; skip {
		return skipJSONValue(dec)
	}
	if isFilePathKey(key) {
		s, err := readOptionalString(dec)
		if err != nil {
			return err
		}
		c.addFile(s)
		return nil
	}
	switch key {
	case "files":
		return readFilesField(dec, c)
	case "edits":
		return readEditsArray(dec, c)
	case "command", "cmd", "patch":
		return readCommandPatchField(dec, c)
	default:
		return skipJSONValue(dec)
	}
}

func readFilesField(dec *json.Decoder, c *hookFieldCollector) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	switch v := tok.(type) {
	case nil:
		return nil
	case string:
		c.addFile(v)
		return nil
	case json.Delim:
		if v == '[' {
			for dec.More() {
				item, err := dec.Token()
				if err != nil {
					return err
				}
				if s, ok := item.(string); ok {
					c.addFile(s)
				} else if err := skipAfterFirstToken(dec, item); err != nil {
					return err
				}
			}
			_, err = dec.Token()
			return err
		}
		return skipAfterFirstToken(dec, tok)
	default:
		return nil
	}
}

func readEditsArray(dec *json.Decoder, c *hookFieldCollector) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '[' {
		return skipAfterFirstToken(dec, tok)
	}
	for dec.More() {
		if err := readNestedFileContainer(dec, c); err != nil {
			return err
		}
	}
	_, err = dec.Token()
	return err
}

func readCommandPatchField(dec *json.Decoder, c *hookFieldCollector) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	switch v := tok.(type) {
	case nil:
		return nil
	case string:
		c.addPatchFiles(v)
		return nil
	case json.Delim:
		if v == '[' {
			var parts []string
			for dec.More() {
				item, err := dec.Token()
				if err != nil {
					return err
				}
				if s, ok := item.(string); ok {
					parts = append(parts, s)
				} else if err := skipAfterFirstToken(dec, item); err != nil {
					return err
				}
			}
			_, err = dec.Token()
			if err != nil {
				return err
			}
			c.addPatchFiles(strings.Join(parts, " "))
			return nil
		}
		return skipAfterFirstToken(dec, tok)
	default:
		return nil
	}
}

func readFirstWorkspacePath(dec *json.Decoder, c *hookFieldCollector) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '[' {
		return skipAfterFirstToken(dec, tok)
	}
	for dec.More() {
		item, err := dec.Token()
		if err != nil {
			return err
		}
		if s, ok := item.(string); ok {
			if trimmed := strings.TrimSpace(s); trimmed != "" && len(trimmed) <= hookMaxScalarBytes && c.wsFromList == "" {
				c.wsFromList = trimmed
			}
		} else if err := skipAfterFirstToken(dec, item); err != nil {
			return err
		}
	}
	_, err = dec.Token()
	return err
}

func readOptionalString(dec *json.Decoder) (string, error) {
	tok, err := dec.Token()
	if err != nil {
		return "", err
	}
	if s, ok := tok.(string); ok {
		if len(s) > hookMaxScalarBytes {
			return "", nil
		}
		return strings.TrimSpace(s), nil
	}
	if err := skipAfterFirstToken(dec, tok); err != nil {
		return "", err
	}
	return "", nil
}

func readOptionalBool(dec *json.Decoder) (bool, error) {
	tok, err := dec.Token()
	if err != nil {
		return false, err
	}
	if b, ok := tok.(bool); ok {
		return b, nil
	}
	if err := skipAfterFirstToken(dec, tok); err != nil {
		return false, err
	}
	return false, nil
}

func skipJSONValue(dec *json.Decoder) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	return skipAfterFirstToken(dec, tok)
}

func skipAfterFirstToken(dec *json.Decoder, tok json.Token) error {
	delim, ok := tok.(json.Delim)
	if !ok || (delim != '{' && delim != '[') {
		return nil
	}
	depth := 1
	for depth > 0 {
		next, err := dec.Token()
		if err != nil {
			return err
		}
		if d, ok := next.(json.Delim); ok {
			switch d {
			case '{', '[':
				depth++
			case '}', ']':
				depth--
			}
		}
	}
	return nil
}

// patchFiles returns the file paths named by apply_patch headers in command, or nil when command is not a patch.
func patchFiles(command string) []string {
	if !strings.Contains(command, "*** Begin Patch") {
		return nil
	}
	var out []string
	for line := range strings.SplitSeq(command, "\n") {
		line = strings.TrimSpace(line)
		for _, header := range hookPatchHeaders {
			if rest, ok := strings.CutPrefix(line, header); ok {
				if trimmed := strings.TrimSpace(rest); trimmed != "" {
					out = append(out, trimmed)
				}
			}
		}
	}
	return out
}

func phaseKeyRank(key string) (int, bool) {
	switch key {
	case "hook_event_name":
		return 0, true
	case "hookEventName":
		return 1, true
	case "event":
		return 2, true
	case "phase":
		return 3, true
	case "hook":
		return 4, true
	default:
		return 0, false
	}
}

func convKeyRank(key string) (int, bool) {
	switch key {
	case "conversationId":
		return 0, true
	case "conversation_id":
		return 1, true
	case "session_id":
		return 2, true
	case "sessionId":
		return 3, true
	case "sessionID":
		return 4, true
	default:
		return 0, false
	}
}

func workspaceKeyRank(key string) (int, bool) {
	switch key {
	case "workspace":
		return 0, true
	case "workspace_cwd":
		return 1, true
	case "workspaceCwd":
		return 2, true
	case "cwd":
		return 3, true
	case "working_directory":
		return 4, true
	case "workingDirectory":
		return 5, true
	case "directory":
		return 6, true
	case "project_dir":
		return 7, true
	case "projectDir":
		return 8, true
	default:
		return 0, false
	}
}

func toolNameKeyRank(key string) (int, bool) {
	switch key {
	case "tool_name":
		return 0, true
	case "toolName":
		return 1, true
	case "tool":
		return 2, true
	default:
		return 0, false
	}
}

func isFilePathKey(key string) bool {
	switch key {
	case "file_path", "filePath", "FilePath",
		"notebook_path", "notebookPath", "NotebookPath",
		"path", "Path",
		"file",
		"target_file", "targetFile", "TargetFile",
		"AbsolutePath", "absolute_path", "absolutePath",
		"filename":
		return true
	default:
		return false
	}
}
