package workspace

import (
	"slices"

	"github.com/webtile-oss/focus/internal/engine"
	"github.com/webtile-oss/focus/internal/snapshot"
)

// maxStoredBaselines bounds the baselines a daemon keeps. There is one per workspace and session, and a daemon
// outlives many agent sessions, so the least recently used one is dropped when the limit is reached.
const maxStoredBaselines = 64

// baselineKey identifies a stored baseline: the diagnostics state of a workspace as one session last saw it.
type baselineKey struct {
	workspace string
	session   string
}

// workspaceBaseline is the diagnostics state captured before an edit, used to tell pre-existing errors from new ones.
type workspaceBaseline struct {
	snap        *snapshot.Snapshot
	diagnostics []engine.Diagnostic
	// fileTexts maps the display path of each checked file to its text at capture time.
	fileTexts map[string]string
	// files lists the absolute paths that were checked.
	files []string
	// checked holds the display path of every file the capture covered, including files with no diagnostics.
	checked map[string]struct{}
	usedSeq uint64
}

func (m *Manager) getBaseline(workspace, session string) *workspaceBaseline {
	m.mu.Lock()
	defer m.mu.Unlock()
	b := m.baselines[baselineKey{workspace: workspace, session: session}]
	if b != nil {
		m.baselineSeq++
		b.usedSeq = m.baselineSeq
	}
	return b
}

// storeBaseline records next as the baseline of workspace for session. A capture merges into the baseline the
// session already holds instead of replacing it: files named in explicit are refreshed, files the session has
// not captured yet are added, and files it captured earlier keep their entry, so one agent capturing the state
// of the files around its edit never absorbs an error another edit introduced into a file already recorded.
func (m *Manager) storeBaseline(workspace, session string, next *workspaceBaseline, explicit map[string]struct{}) {
	key := baselineKey{workspace: workspace, session: session}
	m.mu.Lock()
	defer m.mu.Unlock()
	merged := mergeBaselines(m.baselines[key], next, explicit)
	m.baselineSeq++
	merged.usedSeq = m.baselineSeq
	m.baselines[key] = merged
	for len(m.baselines) > maxStoredBaselines {
		var oldest baselineKey
		first := true
		for k, b := range m.baselines {
			if first || b.usedSeq < m.baselines[oldest].usedSeq {
				oldest, first = k, false
			}
		}
		delete(m.baselines, oldest)
	}
}

// latestBaselineLocked returns the most recently used baseline of workspace across sessions, or nil. The caller
// must hold m.mu.
func (m *Manager) latestBaselineLocked(workspace string) *workspaceBaseline {
	var latest *workspaceBaseline
	for key, b := range m.baselines {
		if key.workspace == workspace && (latest == nil || b.usedSeq > latest.usedSeq) {
			latest = b
		}
	}
	return latest
}

func mergeBaselines(prev, next *workspaceBaseline, explicit map[string]struct{}) *workspaceBaseline {
	if prev == nil {
		return next
	}
	// keep holds the files whose earlier entry survives this capture.
	keep := make(map[string]struct{})
	for p := range next.checked {
		if _, refresh := explicit[p]; refresh {
			continue
		}
		if _, known := prev.checked[p]; known {
			keep[p] = struct{}{}
		}
	}

	merged := &workspaceBaseline{
		snap:      next.snap,
		fileTexts: make(map[string]string, len(prev.fileTexts)+len(next.fileTexts)),
		checked:   make(map[string]struct{}, len(prev.checked)+len(next.checked)),
	}
	if merged.snap == nil {
		merged.snap = prev.snap
	}
	for _, d := range prev.diagnostics {
		_, covered := next.checked[d.File]
		_, kept := keep[d.File]
		if covered && !kept {
			continue
		}
		merged.diagnostics = append(merged.diagnostics, d)
	}
	for _, d := range next.diagnostics {
		if _, kept := keep[d.File]; !kept {
			merged.diagnostics = append(merged.diagnostics, d)
		}
	}
	for p, text := range prev.fileTexts {
		merged.fileTexts[p] = text
	}
	for p := range next.checked {
		if _, kept := keep[p]; kept {
			continue
		}
		if text, ok := next.fileTexts[p]; ok {
			merged.fileTexts[p] = text
		} else {
			delete(merged.fileTexts, p)
		}
	}
	for p := range prev.checked {
		merged.checked[p] = struct{}{}
	}
	for p := range next.checked {
		merged.checked[p] = struct{}{}
	}
	merged.files = slices.Concat(prev.files, next.files)
	slices.Sort(merged.files)
	merged.files = slices.Compact(merged.files)
	return merged
}
