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
		timeout:     10,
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
		envDirVar:   "CODEX_HOME",
		dir:         ".codex",
		file:        "hooks.json",
		preMatcher:  "apply_patch|Edit|Write",
		postMatcher: "apply_patch|Edit|Write",
		note:        "Codex asks you to review the new hook in its /hooks menu before it first runs",
	},
}

var manualHookHarnesses = []string{"opencode"}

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

func (r setupRun) planHooks(tools []setupTool, skipped map[string]bool, wire bool) []setupPlan {
	var plans []setupPlan
	for _, h := range jsonHookHarnesses {
		if harnessSelected(tools, h.name) {
			plans = append(plans, r.planJSONHook(h, wire, skipped[h.name]))
		}
	}
	if harnessSelected(tools, "pi") {
		plans = append(plans, r.planPiExtension(wire, skipped["pi"]))
	}
	if wire {
		for _, name := range manualHookHarnesses {
			if harnessSelected(tools, name) {
				if skipped[name] {
					plans = append(plans, setupPlan{
						label:  harnessLabel(name) + " hooks",
						state:  setupSkipped,
						detail: name + " is not installed",
					})
					continue
				}
				plans = append(plans, r.manualHookPlan(name))
			}
		}
	}
	return plans
}

func (r setupRun) planJSONHook(h jsonHookHarness, wire, skipped bool) setupPlan {
	p := setupPlan{label: harnessLabel(h.name) + " hooks"}
	if wire && skipped {
		p.state = setupSkipped
		p.detail = h.bin + " is not installed"
		return p
	}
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
	next, shifted, err := h.applyOwned(file.doc, desired)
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
	removedOnly, _, err := h.applyOwned(file.doc, nil)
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
	if !wire && h.name == "codex" && shifted {
		p.notes = append(p.notes, "removing "+brand.BinaryName+" hooks shifts later entries in "+path+"; Codex tracks hook approvals by array index in [hooks.state], so review and re-approve remaining hooks in /hooks")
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
			ownedNow, err := h.holdsOnlyOwned(current)
			if err != nil {
				return err
			}
			updated, _, err := h.applyOwned(current.doc, desired)
			if err != nil {
				return err
			}
			if len(updated) == 0 && !current.symlink {
				// Nothing is left, so the file is deleted instead of being left as {}. A file that held anything
				// besides setup's own entries is backed up first.
				if !current.exists {
					return nil
				}
				if !ownedNow {
					if _, err := writeUniqueBackupFile(cursorBackupPath(current.path, now), current.raw); err != nil {
						return fmt.Errorf("backup %s: %w", current.path, err)
					}
				}
				return removeOwnedFile(current.path)
			}
			current.doc = updated
			return saveHookDoc(current, now, !ownedNow)
		},
	}
}

// holdsOnlyOwned reports whether f holds exactly the hook entries that setup writes and nothing else, so replacing
// or removing it loses no user content and needs no backup. That is an empty document, or the document that
// applyOwned builds from an empty one for the program that f's own webtile-focus hooks run. A user's edit inside
// setup's own entries (a changed matcher or timeout, an added field) is user content, and so is anything that the
// parsed document cannot show, such as a second object with the same key.
func (h jsonHookHarness) holdsOnlyOwned(f cursorMCPFile) (bool, error) {
	left, _, err := h.applyOwned(f.doc, nil)
	if err != nil {
		return false, err
	}
	if len(left) != 0 || (f.exists && hasDuplicateKeys(f.raw)) {
		return false, nil
	}
	if len(f.doc) == 0 {
		return true, nil
	}
	programs := map[string]bool{}
	collectOwnedHookPrograms(f.doc, programs)
	if len(programs) != 1 {
		return false, nil
	}
	for program := range programs {
		canonical, _, err := h.applyOwned(map[string]any{}, h.entriesForProgram(program))
		if err != nil {
			return false, err
		}
		return reflect.DeepEqual(f.doc, canonical), nil
	}
	return false, nil
}

// collectOwnedHookPrograms adds to programs the program part (before " hook --harness ") of every webtile-focus
// hook command in v.
func collectOwnedHookPrograms(v any, programs map[string]bool) {
	switch v := v.(type) {
	case map[string]any:
		if isOwnedHandler(v) {
			command, _ := v["command"].(string)
			program, _, _ := strings.Cut(command, " hook --harness ")
			programs[program] = true
		}
		for _, item := range v {
			collectOwnedHookPrograms(item, programs)
		}
	case []any:
		for _, item := range v {
			collectOwnedHookPrograms(item, programs)
		}
	}
}

// saveHookDoc writes f atomically. When backup is set and f exists, it first creates an exclusive backup of f.raw.
func saveHookDoc(f cursorMCPFile, now time.Time, backup bool) error {
	data, err := encodeCursorMCP(f.doc)
	if err != nil {
		return err
	}
	if f.exists && backup {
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
	program, err := hookProgram(command)
	if err != nil {
		return nil, err
	}
	return h.entriesForProgram(program), nil
}

// entriesForProgram returns the hook entries that setup writes for h when the hook commands run program, the
// already quoted program part of a hook command.
func (h jsonHookHarness) entriesForProgram(program string) []hookEntry {
	out := []hookEntry{
		{event: "PreToolUse", matcher: h.preMatcher, command: hookCommandFor(program, h.name, "pre"), timeout: h.timeout},
		{event: "PostToolUse", matcher: h.postMatcher, command: hookCommandFor(program, h.name, "post"), timeout: h.timeout},
	}
	if h.preInvokeTimeout > 0 {
		out = append(out, hookEntry{
			event:   "PreInvocation",
			command: hookCommandFor(program, h.name, "pre-invoke"),
			flat:    true,
			timeout: h.preInvokeTimeout,
		})
	}
	return out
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
	p.detail = "setup does not write " + name + "'s hook settings; run " + pre + " before edits and " + post + " after edits from its hook configuration"
	return p
}

func hookCommand(command, harness, phase string) (string, error) {
	program, err := hookProgram(command)
	if err != nil {
		return "", err
	}
	return hookCommandFor(program, harness, phase), nil
}

// hookProgram returns command quoted for a hook command line, or command itself when it is the bare binary name.
func hookProgram(command string) (string, error) {
	if command == setupBareCommand {
		return command, nil
	}
	quoted, ok := setupQuoteShellArg(command, runtime.GOOS)
	if !ok {
		return "", fmt.Errorf("the binary path %q has a double quote, which a hook command cannot quote", command)
	}
	return quoted, nil
}

// hookCommandFor returns the hook command line that runs program, an already quoted program, for harness and phase.
func hookCommandFor(program, harness, phase string) string {
	return program + " hook --harness " + harness + " --phase " + phase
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
	if !ok || raw == nil {
		return map[string]any{}, nil
	}
	obj, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s is not a JSON object; setup changed nothing", key)
	}
	return obj, nil
}

func buildHookHandler(want hookEntry, defaultTimeout int) map[string]any {
	handler := map[string]any{"type": "command", "command": want.command}
	effTimeout := want.timeout
	if effTimeout <= 0 {
		effTimeout = defaultTimeout
	}
	if effTimeout > 0 {
		handler["timeout"] = json.Number(strconv.Itoa(effTimeout))
	}
	return handler
}

func buildHookGroup(want hookEntry, defaultTimeout int) any {
	handler := buildHookHandler(want, defaultTimeout)
	if want.flat {
		return handler
	}
	return map[string]any{
		"matcher": want.matcher,
		"hooks":   []any{handler},
	}
}

func (h jsonHookHarness) applyOwned(doc map[string]any, desired []hookEntry) (map[string]any, bool, error) {
	if h.namedKey != "" {
		out, err := withOwnedNamedHooks(doc, h.namedKey, desired, h.timeout)
		return out, false, err
	}
	return withOwnedHooks(doc, desired)
}

// withOwnedHooks updates or removes webtile-focus entries in doc.hooks while preserving the array
// slot index of any existing owned group so other tools' indices (and Codex [hooks.state] hashes)
// remain stable across updates. It reports shifted=true when removing an owned group shifts at
// least one subsequent non-owned group to a lower index.
func withOwnedHooks(doc map[string]any, desired []hookEntry) (map[string]any, bool, error) {
	out, err := cloneHookDoc(doc)
	if err != nil {
		return nil, false, err
	}
	hooks, err := hookObjectField(out, "hooks")
	if err != nil {
		return nil, false, err
	}
	desiredByEvent := make(map[string][]hookEntry, len(desired))
	var desiredOrder []string
	for _, w := range desired {
		if _, seen := desiredByEvent[w.event]; !seen {
			desiredOrder = append(desiredOrder, w.event)
		}
		desiredByEvent[w.event] = append(desiredByEvent[w.event], w)
	}

	anyRemoved := false
	shifted := false
	placedEvents := make(map[string]bool, len(desiredByEvent))

	for event, raw := range hooks {
		groups, ok := raw.([]any)
		if !ok {
			return nil, false, fmt.Errorf("hooks.%s is not a JSON array; setup changed nothing", event)
		}
		wantForEvent := desiredByEvent[event]
		kept := make([]any, 0, len(groups)+len(wantForEvent))
		removed := false
		removedSlotBeforeNonOwned := false
		sawRemovedGroup := false

		for _, item := range groups {
			group, ok := item.(map[string]any)
			if !ok {
				if sawRemovedGroup {
					removedSlotBeforeNonOwned = true
				}
				kept = append(kept, item)
				continue
			}
			handlers, ok := group["hooks"].([]any)
			if !ok {
				if sawRemovedGroup {
					removedSlotBeforeNonOwned = true
				}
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
				if sawRemovedGroup {
					removedSlotBeforeNonOwned = true
				}
				kept = append(kept, group)
				continue
			}
			removed = true
			if len(remaining) == 0 {
				// Purely owned group: replace in-place at its original slot when updating.
				if len(wantForEvent) > 0 && !placedEvents[event] {
					for _, w := range wantForEvent {
						kept = append(kept, buildHookGroup(w, 0))
					}
					placedEvents[event] = true
				} else {
					sawRemovedGroup = true
				}
				continue
			}
			// Mixed group: keep non-owned handlers in place.
			group["hooks"] = remaining
			kept = append(kept, group)
		}
		if removedSlotBeforeNonOwned {
			shifted = true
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

	for _, event := range desiredOrder {
		if placedEvents[event] {
			continue
		}
		existing, _ := hooks[event].([]any)
		for _, want := range desiredByEvent[event] {
			existing = append(existing, buildHookGroup(want, 0))
		}
		hooks[event] = existing
	}

	switch {
	case len(hooks) > 0:
		out["hooks"] = hooks
	case anyRemoved:
		delete(out, "hooks")
	}
	return out, shifted, nil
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
	desiredByEvent := make(map[string][]hookEntry, len(desired))
	var desiredOrder []string
	for _, w := range desired {
		if _, seen := desiredByEvent[w.event]; !seen {
			desiredOrder = append(desiredOrder, w.event)
		}
		desiredByEvent[w.event] = append(desiredByEvent[w.event], w)
	}

	anyRemoved := false
	placedEvents := make(map[string]bool, len(desiredByEvent))

	for event, raw := range entry {
		if event == "enabled" {
			continue
		}
		groups, ok := raw.([]any)
		if !ok {
			return nil, fmt.Errorf("%s.%s is not a JSON array; setup changed nothing", namedKey, event)
		}
		wantForEvent := desiredByEvent[event]
		kept := make([]any, 0, len(groups)+len(wantForEvent))
		removed := false
		for _, item := range groups {
			if isOwnedHandler(item) {
				removed = true
				if len(wantForEvent) > 0 && !placedEvents[event] {
					for _, w := range wantForEvent {
						kept = append(kept, buildHookGroup(w, timeout))
					}
					placedEvents[event] = true
				}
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
				if len(wantForEvent) > 0 && !placedEvents[event] {
					for _, w := range wantForEvent {
						kept = append(kept, buildHookGroup(w, timeout))
					}
					placedEvents[event] = true
				}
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

	for _, event := range desiredOrder {
		if placedEvents[event] {
			continue
		}
		existing, _ := entry[event].([]any)
		for _, want := range desiredByEvent[event] {
			existing = append(existing, buildHookGroup(want, timeout))
		}
		entry[event] = existing
	}

	hasNonMetadata := false
	for k := range entry {
		if k != "enabled" {
			hasNonMetadata = true
			break
		}
	}
	switch {
	case hasNonMetadata:
		out[namedKey] = entry
	case anyRemoved:
		delete(out, namedKey)
	case len(entry) > 0:
		out[namedKey] = entry
	}
	return out, nil
}
