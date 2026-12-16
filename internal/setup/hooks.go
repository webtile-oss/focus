package setup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/webtile-oss/focus/internal/brand"
)

// hooksOn is the Options.Hooks value that wires the silent PreToolUse and PostToolUse diagnostics hooks.
const hooksOn = "on"

type jsonHookHarness struct {
	name             string
	bin              string
	envDirVar        string
	dir              string
	file             string
	namedKey         string
	preMatcher       string
	postMatcher      string
	preInvokeTimeout int
	timeout          int
	note             string
}

var jsonHookHarnesses = []jsonHookHarness{
	{
		name:        "claude",
		bin:         "claude",
		envDirVar:   "CLAUDE_CONFIG_DIR",
		dir:         ".claude",
		file:        "settings.json",
		preMatcher:  "Edit|Write|MultiEdit|NotebookEdit",
		postMatcher: "Edit|Write|MultiEdit|NotebookEdit",
	},
	{
		name:             "agy",
		bin:              "agy",
		dir:              filepath.Join(".gemini", "config"),
		file:             "hooks.json",
		namedKey:         brand.BinaryName,
		preMatcher:       "edit_file|write_file|edit_notebook|write_to_file|replace_file_content|multi_replace_file_content",
		postMatcher:      "edit_file|write_file|edit_notebook|write_to_file|replace_file_content|multi_replace_file_content",
		preInvokeTimeout: 5,
		timeout:          10,
	},
	{
		name:        "codex",
		bin:         "codex",
		dir:         ".codex",
		file:        "hooks.json",
		preMatcher:  "apply_patch|Edit|Write",
		postMatcher: "apply_patch|Edit|Write",
		note:        "Codex asks you to review the new hook in its /hooks menu before it first runs",
	},
}

var manualHookHarnesses = []string{"pi", "opencode"}

type hookEntry struct {
	event   string
	matcher string
	command string
	flat    bool
	timeout int
}

func harnessSelected(tools []setupTool, name string) bool {
	for _, tool := range tools {
		if tool.name == name {
			return true
		}
	}
	return false
}

func (r setupRun) planHooks(tools []setupTool, wire bool) []setupPlan {
	var plans []setupPlan
	for _, h := range jsonHookHarnesses {
		if harnessSelected(tools, h.name) {
			plans = append(plans, r.planJSONHook(h, wire))
		}
	}
	if wire {
		for _, name := range manualHookHarnesses {
			if harnessSelected(tools, name) {
				plans = append(plans, r.manualHookPlan(name))
			}
		}
	}
	return plans
}

func (r setupRun) planJSONHook(h jsonHookHarness, wire bool) setupPlan {
	p := setupPlan{label: harnessLabel(h.name) + " hooks"}
	dir := ""
	if h.envDirVar != "" {
		dir = r.envConfigDir(h.envDirVar)
	}
	if dir == "" {
		if r.env.Home == "" {
			p.state = setupSkipped
			p.detail = "the home directory is unknown, so " + h.file + " cannot be found"
			return p
		}
		dir = filepath.Join(r.env.Home, h.dir)
	}
	path := filepath.Join(dir, h.file)
	if wire {
		if _, err := r.env.lookPath(h.bin); err != nil && !hookDirExists(dir) {
			p.state = setupSkipped
			p.detail = h.bin + " is not on PATH and " + dir + " does not exist"
			return p
		}
	}
	file, err := loadCursorMCP(path)
	if err != nil {
		return failedPlan(p, err.Error())
	}
	var desired []hookEntry
	if wire {
		desired, err = h.entries(r.command)
		if err != nil {
			return failedPlan(p, err.Error())
		}
	}
	next, err := h.applyOwned(file.doc, desired)
	if err != nil {
		return failedPlan(p, err.Error())
	}
	if reflect.DeepEqual(file.doc, next) {
		p.state = setupUnchanged
		if wire {
			p.detail = "already wired in " + path + ", not touched"
		} else {
			p.detail = "not added, nothing to remove"
		}
		return p
	}
	removedOnly, err := h.applyOwned(file.doc, nil)
	if err != nil {
		return failedPlan(p, err.Error())
	}
	hadOwned := !reflect.DeepEqual(file.doc, removedOnly)

	p.state = setupChange
	p.detail = path
	switch {
	case !wire:
		p.verb = "remove"
	case hadOwned:
		p.verb = "update"
	default:
		p.verb = "add"
	}
	if wire && h.note != "" {
		p.detail = path + "; " + h.note
	}
	show := "write " + brand.BinaryName + " hooks to " + path
	if !wire {
		show = "remove " + brand.BinaryName + " hooks from " + path
	}
	p.steps = []setupStep{r.jsonHookStep(h, path, desired, show)}
	return p
}

func (r setupRun) jsonHookStep(h jsonHookHarness, path string, desired []hookEntry, show string) setupStep {
	now := r.env.now()
	return setupStep{
		show: show,
		run: func(context.Context) error {
			current, err := loadCursorMCP(path)
			if err != nil {
				return err
			}
			updated, err := h.applyOwned(current.doc, desired)
			if err != nil {
				return err
			}
			current.doc = updated
			return saveHookDoc(current, now)
		},
	}
}

func saveHookDoc(f cursorMCPFile, now time.Time) error {
	data, err := encodeCursorMCP(f.doc)
	if err != nil {
		return err
	}
	if f.exists {
		if _, err := writeUniqueBackupFile(cursorBackupPath(f.path, now), f.raw); err != nil {
			return fmt.Errorf("backup %s: %w", f.path, err)
		}
	}
	if err := os.MkdirAll(filepath.Dir(f.path), 0o700); err != nil {
		return err
	}
	return replaceFile(f.path, data, f.mode)
}

func writeUniqueBackupFile(base string, data []byte) (string, error) {
	for i := range 100 {
		path := base
		if i > 0 {
			path = fmt.Sprintf("%s-%d", base, i+1)
		}
		fh, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, cursorBackupMode) //nolint:gosec // G304: exclusive backup beside the user's configuration file.
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		_, err = fh.Write(data)
		if closeErr := fh.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			_ = os.Remove(path)
			return "", err
		}
		return path, nil
	}
	return "", fmt.Errorf("no free backup name beside %s", base)
}

func (h jsonHookHarness) entries(command string) ([]hookEntry, error) {
	pre, err := hookCommand(command, h.name, "pre")
	if err != nil {
		return nil, err
	}
	post, err := hookCommand(command, h.name, "post")
	if err != nil {
		return nil, err
	}
	out := []hookEntry{
		{event: "PreToolUse", matcher: h.preMatcher, command: pre, timeout: h.timeout},
		{event: "PostToolUse", matcher: h.postMatcher, command: post, timeout: h.timeout},
	}
	if h.preInvokeTimeout > 0 {
		preInvoke, err := hookCommand(command, h.name, "pre-invoke")
		if err != nil {
			return nil, err
		}
		out = append(out, hookEntry{
			event:   "PreInvocation",
			command: preInvoke,
			flat:    true,
			timeout: h.preInvokeTimeout,
		})
	}
	return out, nil
}

func (r setupRun) manualHookPlan(name string) setupPlan {
	p := setupPlan{label: harnessLabel(name) + " hooks", state: setupManual}
	pre, err := hookCommand(r.command, name, "pre")
	if err != nil {
		return failedPlan(p, err.Error())
	}
	post, err := hookCommand(r.command, name, "post")
	if err != nil {
		return failedPlan(p, err.Error())
	}
	p.detail = "setup does not write " + name + "'s hook settings; around edits, run " + pre + " and " + post + " from its hook configuration"
	return p
}

func hookCommand(command, harness, phase string) (string, error) {
	program := command
	if command != setupBareCommand {
		quoted, ok := setupQuoteShellArg(command, runtime.GOOS)
		if !ok {
			return "", fmt.Errorf("the binary path %q has a double quote, which a hook command cannot quote", command)
		}
		program = quoted
	}
	return program + " hook --harness " + harness + " --phase " + phase, nil
}

func ownedHookCommand(command string) bool {
	head, _, found := strings.Cut(command, " hook --harness ")
	if !found {
		return false
	}
	return strings.TrimSuffix(programBase(strings.Trim(head, `"'`)), ".exe") == brand.BinaryName
}

func programBase(program string) string {
	if i := strings.LastIndexAny(program, `/\`); i >= 0 {
		return program[i+1:]
	}
	return program
}

func isOwnedHandler(handler any) bool {
	obj, ok := handler.(map[string]any)
	if !ok || obj["type"] != "command" {
		return false
	}
	command, ok := obj["command"].(string)
	return ok && ownedHookCommand(command)
}

func cloneHookDoc(doc map[string]any) (map[string]any, error) {
	data, err := encodeCursorMCP(doc)
	if err != nil {
		return nil, err
	}
	return decodeCursorMCP(data)
}

func hookObjectField(doc map[string]any, key string) (map[string]any, error) {
	raw, ok := doc[key]
	if !ok {
		return map[string]any{}, nil
	}
	obj, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s is not a JSON object; setup changed nothing", key)
	}
	return obj, nil
}

func (h jsonHookHarness) applyOwned(doc map[string]any, desired []hookEntry) (map[string]any, error) {
	if h.namedKey != "" {
		return withOwnedNamedHooks(doc, h.namedKey, desired, h.timeout)
	}
	return withOwnedHooks(doc, desired)
}

func withOwnedHooks(doc map[string]any, desired []hookEntry) (map[string]any, error) {
	out, err := cloneHookDoc(doc)
	if err != nil {
		return nil, err
	}
	hooks, err := hookObjectField(out, "hooks")
	if err != nil {
		return nil, err
	}
	anyRemoved := false
	for event, raw := range hooks {
		groups, ok := raw.([]any)
		if !ok {
			return nil, fmt.Errorf("hooks.%s is not a JSON array; setup changed nothing", event)
		}
		kept := make([]any, 0, len(groups))
		removed := false
		for _, item := range groups {
			group, ok := item.(map[string]any)
			if !ok {
				kept = append(kept, item)
				continue
			}
			handlers, ok := group["hooks"].([]any)
			if !ok {
				kept = append(kept, group)
				continue
			}
			remaining := make([]any, 0, len(handlers))
			for _, handler := range handlers {
				if !isOwnedHandler(handler) {
					remaining = append(remaining, handler)
				}
			}
			if len(remaining) == len(handlers) {
				kept = append(kept, group)
				continue
			}
			removed = true
			if len(remaining) == 0 {
				continue
			}
			group["hooks"] = remaining
			kept = append(kept, group)
		}
		if !removed {
			continue
		}
		anyRemoved = true
		if len(kept) == 0 {
			delete(hooks, event)
			continue
		}
		hooks[event] = kept
	}
	for _, want := range desired {
		existing, _ := hooks[want.event].([]any)
		group := map[string]any{
			"matcher": want.matcher,
			"hooks":   []any{map[string]any{"type": "command", "command": want.command}},
		}
		hooks[want.event] = append(existing, group)
	}
	switch {
	case len(hooks) > 0:
		out["hooks"] = hooks
	case anyRemoved:
		delete(out, "hooks")
	}
	return out, nil
}

func withOwnedNamedHooks(doc map[string]any, namedKey string, desired []hookEntry, timeout int) (map[string]any, error) {
	out, err := cloneHookDoc(doc)
	if err != nil {
		return nil, err
	}
	entry, err := hookObjectField(out, namedKey)
	if err != nil {
		return nil, err
	}
	anyRemoved := false
	for event, raw := range entry {
		if event == "enabled" {
			continue
		}
		groups, ok := raw.([]any)
		if !ok {
			return nil, fmt.Errorf("%s.%s is not a JSON array; setup changed nothing", namedKey, event)
		}
		kept := make([]any, 0, len(groups))
		removed := false
		for _, item := range groups {
			if isOwnedHandler(item) {
				removed = true
				continue
			}
			group, ok := item.(map[string]any)
			if !ok {
				kept = append(kept, item)
				continue
			}
			handlers, ok := group["hooks"].([]any)
			if !ok {
				kept = append(kept, group)
				continue
			}
			remaining := make([]any, 0, len(handlers))
			for _, handler := range handlers {
				if !isOwnedHandler(handler) {
					remaining = append(remaining, handler)
				}
			}
			if len(remaining) == len(handlers) {
				kept = append(kept, group)
				continue
			}
			removed = true
			if len(remaining) == 0 {
				continue
			}
			group["hooks"] = remaining
			kept = append(kept, group)
		}
		if !removed {
			continue
		}
		anyRemoved = true
		if len(kept) == 0 {
			delete(entry, event)
			continue
		}
		entry[event] = kept
	}
	for _, want := range desired {
		existing, _ := entry[want.event].([]any)
		handler := map[string]any{"type": "command", "command": want.command}
		effTimeout := want.timeout
		if effTimeout <= 0 {
			effTimeout = timeout
		}
		if effTimeout > 0 {
			handler["timeout"] = json.Number(strconv.Itoa(effTimeout))
		}
		if want.flat {
			entry[want.event] = append(existing, handler)
			continue
		}
		group := map[string]any{
			"matcher": want.matcher,
			"hooks":   []any{handler},
		}
		entry[want.event] = append(existing, group)
	}
	switch {
	case len(entry) > 0:
		out[namedKey] = entry
	case anyRemoved:
		delete(out, namedKey)
	}
	return out, nil
}

func hookDirExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}
