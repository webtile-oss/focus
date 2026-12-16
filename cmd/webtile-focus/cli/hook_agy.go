package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/webtile-oss/focus/internal/brand"
	"github.com/webtile-oss/focus/internal/daemon"
	"github.com/webtile-oss/focus/internal/engine"
	"github.com/webtile-oss/focus/internal/trust"
)

const agyPendingLockTimeout = 2 * time.Second

// agyPreInvocationEnvelope matches Antigravity PreInvocation hook stdout.
type agyPreInvocationEnvelope struct {
	InjectSteps []agyInjectStep `json:"injectSteps"`
}

type agyInjectStep struct {
	SystemMessage agySystemMessage `json:"systemMessage"`
}

type agySystemMessage struct {
	SystemMessage string           `json:"systemMessage"`
	Metadata      *agyStepMetadata `json:"metadata,omitempty"`
}

type agyStepMetadata struct {
	UserMarkdown string `json:"user_markdown,omitempty"`
}

// agyPendingEntry stores formatted diagnostics staged for one file along with the edited file keys
// that triggered it, so a later clean edit of either the file itself or its trigger clears it.
type agyPendingEntry struct {
	Text     string   `json:"text"`
	Triggers []string `json:"triggers,omitempty"`
}

// agyPendingState is the lock-protected per-conversation staging record written by Antigravity
// PostToolUse hooks and drained on PreInvocation.
type agyPendingState struct {
	UpdatedAt time.Time                  `json:"updatedAt"`
	Files     map[string]agyPendingEntry `json:"files,omitempty"`
	General   []string                   `json:"general,omitempty"`
}

func writeAgyPreInvocation(w io.Writer, text string) error {
	return writeCompactJSON(w, agyPreInvocationEnvelope{
		InjectSteps: []agyInjectStep{{
			SystemMessage: agySystemMessage{
				SystemMessage: text,
				Metadata: &agyStepMetadata{
					UserMarkdown: formatAgyUserMarkdown(text),
				},
			},
		}},
	})
}

func formatAgyUserMarkdown(text string) string {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return ""
	}
	return fmt.Sprintf("**%s**\n\n```text\n%s\n```", brand.BinaryName, trimmed)
}

func agyPendingPaths(getenv func(string) string, conversationID string) (dataPath, lockPath, legacyPath string, ok bool) {
	id := strings.TrimSpace(conversationID)
	if id == "" {
		return "", "", "", false
	}
	base := ""
	if getenv != nil {
		base = strings.TrimSpace(getenv("XDG_RUNTIME_DIR"))
		if base == "" {
			base = strings.TrimSpace(getenv("XDG_CACHE_HOME"))
		}
	}
	if base == "" {
		if dir, err := os.UserCacheDir(); err == nil {
			base = dir
		}
	}
	if base == "" {
		return "", "", "", false
	}
	sum := sha256.Sum256([]byte(id))
	stem := hex.EncodeToString(sum[:16])
	dir := filepath.Join(base, "webtile", "focus", "agy-pending")
	return filepath.Join(dir, stem+".json"), filepath.Join(dir, stem+".lock"), filepath.Join(dir, stem+".txt"), true
}

func withAgyPendingLock(lockPath string, fn func() error) error {
	dir := filepath.Dir(lockPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	deadline := time.Now().Add(agyPendingLockTimeout)
	backoff := 2 * time.Millisecond
	for {
		release, err := daemon.AcquireLock(lockPath)
		if err == nil {
			defer func() { _ = release() }()
			return fn()
		}
		if !errors.Is(err, daemon.ErrLocked) || time.Now().After(deadline) {
			return err
		}
		time.Sleep(backoff)
		if backoff < 20*time.Millisecond {
			backoff *= 2
		}
	}
}

func loadAgyPendingStateLocked(dataPath, legacyPath string) agyPendingState {
	state := agyPendingState{
		Files: make(map[string]agyPendingEntry),
	}
	if info, err := os.Stat(dataPath); err == nil && info.Mode().IsRegular() {
		if raw, err := os.ReadFile(dataPath); err == nil { //nolint:gosec // G304: hashed path under user runtime/cache dir.
			var decoded agyPendingState
			if json.Unmarshal(raw, &decoded) == nil && time.Since(decoded.UpdatedAt) <= agyPendingTTL {
				state = decoded
				if state.Files == nil {
					state.Files = make(map[string]agyPendingEntry)
				}
				return state
			}
		}
	}
	// Migrate any unexpired legacy .txt file written by an earlier binary.
	if info, err := os.Stat(legacyPath); err == nil && info.Mode().IsRegular() && time.Since(info.ModTime()) <= agyPendingTTL {
		if raw, err := os.ReadFile(legacyPath); err == nil { //nolint:gosec // G304: hashed path under user runtime/cache dir.
			if prev := strings.TrimSpace(string(raw)); prev != "" {
				state.UpdatedAt = info.ModTime().UTC()
				state.General = []string{prev}
			}
		}
	}
	return state
}

func saveAgyPendingStateLocked(dataPath, legacyPath string, state agyPendingState) error {
	_ = os.Remove(legacyPath)
	if len(state.Files) == 0 && len(state.General) == 0 {
		if err := os.Remove(dataPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	state.UpdatedAt = time.Now().UTC()
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	dir := filepath.Dir(dataPath)
	tmp, err := os.CreateTemp(dir, ".pending-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, dataPath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

func normalizePendingFileKey(resWorkspace, payloadWorkspace, file string) string {
	f := strings.TrimSpace(file)
	if f == "" {
		return ""
	}
	if filepath.IsAbs(f) {
		canonFile := f
		if c, err := trust.CanonicalPath(f); err == nil {
			canonFile = c
		}
		for _, ws := range []string{resWorkspace, payloadWorkspace} {
			ws = strings.TrimSpace(ws)
			if ws == "" {
				continue
			}
			for _, candidate := range []string{f, canonFile} {
				if rel, err := filepath.Rel(ws, candidate); err == nil && rel != "." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && rel != ".." {
					f = rel
					break
				}
			}
			if !filepath.IsAbs(f) {
				break
			}
		}
	}
	f = filepath.ToSlash(filepath.Clean(f))
	f = strings.TrimPrefix(f, "./")
	if runtime.GOOS == "darwin" {
		f = strings.ToLower(f)
	}
	return f
}

func normalizedPendingKeys(resWorkspace, payloadWorkspace string, files []string) []string {
	seen := make(map[string]struct{}, len(files))
	var out []string
	for _, f := range files {
		k := normalizePendingFileKey(resWorkspace, payloadWorkspace, f)
		if k == "" {
			continue
		}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func clearPendingKeys(state *agyPendingState, keys []string) {
	if len(keys) == 0 {
		clear(state.Files)
		state.General = nil
		return
	}
	keySet := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		keySet[k] = struct{}{}
	}
	for fileKey, entry := range state.Files {
		if _, direct := keySet[fileKey]; direct {
			delete(state.Files, fileKey)
			continue
		}
		for _, trig := range entry.Triggers {
			if _, hit := keySet[trig]; hit {
				delete(state.Files, fileKey)
				break
			}
		}
	}
	if len(state.Files) == 0 {
		state.General = nil
	}
}

// stageAgyClean removes previously staged diagnostics for checkedFiles (or all entries if no files
// were scoped) when a subsequent PostToolUse check settles clean.
func stageAgyClean(getenv func(string) string, conversationID, resWorkspace, payloadWorkspace string, checkedFiles []string) error {
	dataPath, lockPath, legacyPath, ok := agyPendingPaths(getenv, conversationID)
	if !ok {
		return nil
	}
	keys := normalizedPendingKeys(resWorkspace, payloadWorkspace, checkedFiles)
	return withAgyPendingLock(lockPath, func() error {
		state := loadAgyPendingStateLocked(dataPath, legacyPath)
		clearPendingKeys(&state, keys)
		return saveAgyPendingStateLocked(dataPath, legacyPath, state)
	})
}

// stageAgyDiagnostics atomically merges file-scoped diagnostics into the conversation's pending
// staging record under a cross-process file lock.
func stageAgyDiagnostics(getenv func(string) string, conversationID, payloadWorkspace string, checkedFiles []string, res *engine.DiagnosticsResult) error {
	if res == nil {
		return nil
	}
	dataPath, lockPath, legacyPath, ok := agyPendingPaths(getenv, conversationID)
	if !ok {
		return nil
	}
	triggers := normalizedPendingKeys(res.Workspace, payloadWorkspace, checkedFiles)

	// Group diagnostics by normalized file key so parallel hooks on distinct files merge cleanly
	// and a subsequent edit of one file replaces only that file's entries.
	byFile := make(map[string][]engine.Diagnostic)
	for _, d := range res.Diagnostics {
		k := normalizePendingFileKey(res.Workspace, payloadWorkspace, d.File)
		if k == "" {
			k = "_workspace"
		}
		byFile[k] = append(byFile[k], d)
	}

	return withAgyPendingLock(lockPath, func() error {
		state := loadAgyPendingStateLocked(dataPath, legacyPath)
		if len(triggers) > 0 {
			clearPendingKeys(&state, triggers)
		}
		for k, diags := range byFile {
			sub := &engine.DiagnosticsResult{
				Diagnostics: diags,
				TotalCount:  len(diags),
			}
			formatted := strings.TrimSpace(formatHookDiagnostics(sub, hookMaxOutputLines))
			if formatted == "" {
				continue
			}
			state.Files[k] = agyPendingEntry{
				Text:     formatted,
				Triggers: triggers,
			}
		}
		if len(byFile) == 0 {
			if msg := strings.TrimSpace(formatHookDiagnostics(res, hookMaxOutputLines)); msg != "" {
				if !slices.Contains(state.General, msg) {
					state.General = append(state.General, msg)
				}
			}
		}
		return saveAgyPendingStateLocked(dataPath, legacyPath, state)
	})
}

// stageAgyNotice atomically appends a non-file-scoped notice (such as an unknown settle reason or
// trust advisory) to the conversation's pending staging record under a cross-process file lock.
func stageAgyNotice(getenv func(string) string, conversationID, msg string) error {
	msg = strings.TrimSpace(msg)
	if msg == "" {
		return nil
	}
	dataPath, lockPath, legacyPath, ok := agyPendingPaths(getenv, conversationID)
	if !ok {
		return nil
	}
	return withAgyPendingLock(lockPath, func() error {
		state := loadAgyPendingStateLocked(dataPath, legacyPath)
		if !slices.Contains(state.General, msg) {
			state.General = append(state.General, msg)
		}
		return saveAgyPendingStateLocked(dataPath, legacyPath, state)
	})
}

func drainAgyPending(getenv func(string) string, conversationID string) string {
	dataPath, lockPath, legacyPath, ok := agyPendingPaths(getenv, conversationID)
	if !ok {
		return ""
	}
	var parts []string
	err := withAgyPendingLock(lockPath, func() error {
		state := loadAgyPendingStateLocked(dataPath, legacyPath)
		_ = os.Remove(dataPath)
		_ = os.Remove(legacyPath)
		if len(state.Files) == 0 && len(state.General) == 0 {
			return nil
		}
		if !state.UpdatedAt.IsZero() && time.Since(state.UpdatedAt) > agyPendingTTL {
			return nil
		}
		keys := make([]string, 0, len(state.Files))
		for k := range state.Files {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			if txt := strings.TrimSpace(state.Files[k].Text); txt != "" {
				parts = append(parts, txt)
			}
		}
		for _, g := range state.General {
			if txt := strings.TrimSpace(g); txt != "" {
				parts = append(parts, txt)
			}
		}
		return nil
	})
	if err != nil || len(parts) == 0 {
		return ""
	}
	return capPendingLines(strings.Join(parts, "\n"), hookMaxOutputLines)
}
