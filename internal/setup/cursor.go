package setup

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"time"

	"github.com/webtile-oss/focus/internal/brand"
)

// cursorBackupLayout formats the UTC timestamp in Cursor backup filenames.
const cursorBackupLayout = "20060102T150405Z"

// maxCursorMCPBytes caps how many bytes setup reads from ~/.cursor/mcp.json.
const maxCursorMCPBytes = 4 << 20

// cursorBackupMode restricts backup copies of mcp.json to owner-only permissions
// so any third-party API keys or tokens in the config are never exposed via looser modes.
const cursorBackupMode fs.FileMode = 0o600

// cursorUTF8BOM is stripped before decoding JSON files written by editors that emit a BOM.
var cursorUTF8BOM = []byte("\xef\xbb\xbf")

// cursorMCPFile models ~/.cursor/mcp.json, preserving all keys outside mcpServers["webtile-focus"]
// and creating a byte-for-byte timestamped backup before replacing an existing file atomically.
type cursorMCPFile struct {
	path   string
	raw    []byte
	exists bool
	mode   fs.FileMode
	doc    map[string]any
	// symlink reports that the configured path was a symlink, so path is its target. Deleting the target would
	// leave the link dangling, so setup then rewrites the target instead of deleting it.
	symlink bool
}

// resolveCursorPath resolves symlinks to their target so setup updates the target and keeps the
// link intact. Dangling or unreadable symlinks return an error.
func resolveCursorPath(path string) (string, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return path, nil
	}
	if err != nil {
		return "", err
	}
	if info.Mode()&fs.ModeSymlink == 0 {
		return path, nil
	}
	target, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("%s is a symlink that cannot be followed (%w); fix the link, setup changed nothing", path, err)
	}
	return target, nil
}

// loadCursorMCP reads path (following valid symlinks). A missing file loads as an empty document
// with mode 0600. Invalid JSON or non-regular files fail without changing anything.
func loadCursorMCP(path string) (cursorMCPFile, error) {
	target, err := resolveCursorPath(path)
	if err != nil {
		return cursorMCPFile{}, err
	}
	file := cursorMCPFile{path: target, mode: 0o600, symlink: target != path}
	info, err := os.Stat(target)
	if errors.Is(err, fs.ErrNotExist) {
		file.doc = map[string]any{}
		return file, nil
	}
	if err != nil {
		return cursorMCPFile{}, err
	}
	if !info.Mode().IsRegular() {
		return cursorMCPFile{}, fmt.Errorf("%s is not a regular file", target)
	}
	fh, err := os.Open(target) //nolint:gosec // G304: target is the user's own Cursor configuration under Home.
	if err != nil {
		return cursorMCPFile{}, err
	}
	defer func() { _ = fh.Close() }()
	raw, err := io.ReadAll(io.LimitReader(fh, maxCursorMCPBytes+1))
	if err != nil {
		return cursorMCPFile{}, err
	}
	if len(raw) > maxCursorMCPBytes {
		return cursorMCPFile{}, fmt.Errorf("%s exceeds %d bytes; setup changed nothing", target, maxCursorMCPBytes)
	}
	doc, err := decodeCursorMCP(raw)
	if err != nil {
		return cursorMCPFile{}, fmt.Errorf("%s is not a JSON object (%w); fix or remove it, setup changed nothing", target, err)
	}
	file.raw = raw
	file.exists = true
	file.mode = info.Mode().Perm()
	file.doc = doc
	return file, nil
}

// decodeCursorMCP parses one JSON object, keeping numbers as json.Number so unrelated values
// round-trip unchanged. Empty or whitespace-only files parse as an empty object.
func decodeCursorMCP(raw []byte) (map[string]any, error) {
	data := bytes.TrimPrefix(raw, cursorUTF8BOM)
	if len(bytes.TrimSpace(data)) == 0 {
		return map[string]any{}, nil
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var doc map[string]any
	if err := dec.Decode(&doc); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("data follows the JSON object")
	}
	if doc == nil {
		return nil, errors.New("the value is null")
	}
	return doc, nil
}

// encodeCursorMCP formats doc as 2-space indented JSON with a trailing newline and unescaped HTML.
func encodeCursorMCP(doc map[string]any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(doc); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// servers returns the mcpServers map of f.doc, or an empty map if absent.
func (f cursorMCPFile) servers() (map[string]any, error) {
	raw, ok := f.doc["mcpServers"]
	if !ok {
		return map[string]any{}, nil
	}
	servers, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s: mcpServers is not a JSON object; setup changed nothing", f.path)
	}
	return servers, nil
}

// registered reports whether mcpServers already contains setupServerName.
func (f cursorMCPFile) registered() (bool, error) {
	servers, err := f.servers()
	if err != nil {
		return false, err
	}
	_, ok := servers[setupServerName]
	return ok, nil
}

// withServer sets mcpServers[setupServerName] to entry, or deletes it when entry is nil.
func (f cursorMCPFile) withServer(entry map[string]any) (cursorMCPFile, error) {
	servers, err := f.servers()
	if err != nil {
		return cursorMCPFile{}, err
	}
	if entry == nil {
		delete(servers, setupServerName)
	} else {
		servers[setupServerName] = entry
	}
	f.doc["mcpServers"] = servers
	return f, nil
}

// ownedOnly reports whether f holds exactly what setup writes and nothing else: no key other than mcpServers, no
// server other than mcpServers["webtile-focus"], and that entry exactly as cursorEntry builds it for its own command.
// Only then is no user content lost by replacing or removing the file without a backup. A user's edit inside the
// webtile-focus entry (for example an added env object) is user content, and so is anything that the parsed
// document cannot show, such as a second object with the same key.
func (f cursorMCPFile) ownedOnly() (bool, error) {
	servers, err := f.servers()
	if err != nil {
		return false, err
	}
	if f.exists && hasDuplicateKeys(f.raw) {
		return false, nil
	}
	for key := range f.doc {
		if key != "mcpServers" {
			return false, nil
		}
	}
	for name, entry := range servers {
		if name != setupServerName {
			return false, nil
		}
		obj, _ := entry.(map[string]any)
		command, ok := obj["command"].(string)
		if !ok || !reflect.DeepEqual(entry, cursorEntry(command)) {
			return false, nil
		}
	}
	return true, nil
}

// empty reports whether f.doc holds nothing, or nothing but an empty mcpServers object.
func (f cursorMCPFile) empty() bool {
	servers, err := f.servers()
	if err != nil || len(servers) != 0 {
		return false
	}
	for key := range f.doc {
		if key != "mcpServers" {
			return false
		}
	}
	return true
}

// onlyServerIsOwned reports whether removing mcpServers["webtile-focus"] from f would leave it empty.
func (f cursorMCPFile) onlyServerIsOwned() bool {
	servers, err := f.servers()
	if err != nil {
		return false
	}
	rest := make(map[string]any, len(servers))
	for name, entry := range servers {
		if name != setupServerName {
			rest[name] = entry
		}
	}
	probe := cursorMCPFile{doc: maps.Clone(f.doc)}
	if probe.doc == nil {
		probe.doc = map[string]any{}
	}
	probe.doc["mcpServers"] = rest
	return probe.empty()
}

// hasDuplicateKeys reports whether raw, a JSON document that decodeCursorMCP accepted, has an object with the same
// key twice. The decoder keeps only the last value, so the parsed document would hide the earlier one.
func hasDuplicateKeys(raw []byte) bool {
	dec := json.NewDecoder(bytes.NewReader(bytes.TrimPrefix(raw, cursorUTF8BOM)))
	dec.UseNumber()
	type frame struct {
		object  bool
		wantKey bool
		keys    map[string]bool
	}
	var stack []*frame
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return false
		}
		if err != nil {
			// The document decoded before, so this does not happen; report a duplicate to stay on the safe side.
			return true
		}
		var top *frame
		if len(stack) > 0 {
			top = stack[len(stack)-1]
		}
		if key, isKey := tok.(string); isKey && top != nil && top.object && top.wantKey {
			if top.keys[key] {
				return true
			}
			top.keys[key] = true
			top.wantKey = false
			continue
		}
		switch tok {
		case json.Delim('{'):
			stack = append(stack, &frame{object: true, wantKey: true, keys: map[string]bool{}})
			continue
		case json.Delim('['):
			stack = append(stack, &frame{})
			continue
		case json.Delim('}'), json.Delim(']'):
			stack = stack[:len(stack)-1]
		}
		// A value (scalar or closed container) ends; the enclosing object wants its next key.
		if len(stack) > 0 && stack[len(stack)-1].object {
			stack[len(stack)-1].wantKey = true
		}
	}
}

// save writes f atomically. When backup is set and f exists, it first creates an exclusive byte-for-byte backup.
func (f cursorMCPFile) save(now time.Time, backup bool) (string, error) {
	data, err := encodeCursorMCP(f.doc)
	if err != nil {
		return "", err
	}
	backupPath := ""
	if f.exists && backup {
		backupPath = cursorBackupPath(f.path, now)
		if err := writeBackupFile(backupPath, f.raw); err != nil {
			return "", fmt.Errorf("backup %s: %w", backupPath, err)
		}
	}
	if err := replaceFile(f.path, data, f.mode); err != nil {
		return backupPath, err
	}
	return backupPath, nil
}

// removeOwnedFile deletes path, a configuration file that holds only entries setup wrote. A missing file is not an
// error, because the file may already be gone.
func removeOwnedFile(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// cursorBackupPath returns the backup filename written beside path before modifying it.
func cursorBackupPath(path string, now time.Time) string {
	return path + "." + brand.BinaryName + "-backup-" + now.UTC().Format(cursorBackupLayout)
}

// cursorEntry builds the mcpServers["webtile-focus"] JSON object for command.
func cursorEntry(command string) map[string]any {
	return map[string]any{"command": command, "args": []any{setupMCPArg}}
}

// writeBackupFile creates path exclusively with 0600 permissions so an existing backup is never
// overwritten and secrets are not copied with looser file modes. Partial files are removed on error.
func writeBackupFile(path string, data []byte) error {
	fh, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, cursorBackupMode) //nolint:gosec // G304: exclusive backup beside the user's Cursor config.
	if err != nil {
		return err
	}
	_, err = fh.Write(data)
	if closeErr := fh.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(path)
		return err
	}
	return nil
}

// replaceFile atomically replaces path via a temporary file in the same directory.
func replaceFile(path string, data []byte, perm fs.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"."+brand.BinaryName+"-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Chmod(perm)
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmpName, path)
	}
	if err != nil {
		_ = os.Remove(tmpName)
	}
	return err
}
