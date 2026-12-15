// Package delta computes exact line-mapped diagnostic diffs across edits.
//
// Pre-existing diagnostics of every severity (error, warning, info, hint) are
// projected across file edits using Longest Common Subsequence (LCS) line
// mapping so diagnostics that merely shift line numbers never reappear as new.
package delta

import (
	"cmp"
	"path"
	"slices"
	"strings"

	"github.com/webtile-oss/focus/internal/engine"
)

const (
	// maxExactLines bounds the full quadratic DP LCS table. Files whose
	// trimmed middle region exceeds this threshold fall back to Patience
	// unique-line anchors + hash-bucket anchor LCS to bound memory and time.
	maxExactLines = 4000
	// maxExactCells caps DP table memory (~32 MiB with uint16 cells).
	maxExactCells = 16_000_000
	// smallGapExactLimit bounds exact DP on sub-gaps between anchors.
	smallGapExactLimit = 512
	// maxBucketCandidates bounds work during hash-bucket anchor LCS.
	maxBucketCandidates = 2_000_000
	// initialMaxBucketOcc skips ultra-frequent lines (blank lines, braces)
	// during hash-bucket anchor selection; prefix/suffix trimming matches them
	// around anchors.
	initialMaxBucketOcc = 64
	// fallbackLineWindow is the maximum distance (in lines) between an
	// unmatched after diagnostic and an unconsumed before diagnostic's
	// estimated new line during pass-2 fallback matching.
	fallbackLineWindow = 10
)

// DiffResult summarizes the new diagnostics introduced between two snapshots.
type DiffResult struct {
	// New contains diagnostics present in after that did not match any
	// pre-existing diagnostic in before, ordered deterministically.
	New []engine.Diagnostic
	// FilteredPreExisting is the number of diagnostics in after matched to
	// pre-existing diagnostics in before and suppressed.
	FilteredPreExisting int
}

// MapLines computes a 1-based line mapping from oldText to newText using LCS.
//
// The returned slice has length len(oldLines)+1 where index 0 is unused (0).
// For each 1-based old line i, mapping[i] is the corresponding 1-based line
// number in newText, or 0 if old line i was deleted or modified.
//
// Both CRLF and CR line endings are normalized to LF before splitting so
// line-ending differences do not invalidate unchanged lines. For files whose
// changed middle region exceeds 4000 lines, MapLines falls back gracefully to
// Patience unique-line anchors plus bounded hash-bucket anchor LCS.
func MapLines(oldText, newText string) []int {
	oldLines := splitLines(oldText)
	if len(oldLines) == 0 {
		return []int{0}
	}
	mapping := make([]int, len(oldLines)+1)
	newLines := splitLines(newText)
	if len(newLines) == 0 {
		return mapping
	}

	prefix, suffix := trimCommonEnds(oldLines, newLines, 0, 0, mapping)
	oldStart := prefix
	oldEnd := len(oldLines) - suffix
	newStart := prefix
	newEnd := len(newLines) - suffix

	oldMid := oldLines[oldStart:oldEnd]
	newMid := newLines[newStart:newEnd]
	if len(oldMid) == 0 || len(newMid) == 0 {
		return mapping
	}

	if canRunExactLCS(len(oldMid), len(newMid)) {
		mapExactLCS(oldMid, newMid, oldStart, newStart, mapping)
		return mapping
	}

	mapFallbackLCS(oldMid, newMid, oldStart, newStart, mapping)
	return mapping
}

// Diff returns diagnostics in after that are newly introduced relative to
// before, filtering pre-existing diagnostics across all severities.
//
// fileTextsBefore and fileTextsAfter map file paths to their contents before
// and after the edit. When both before and after texts are available for a
// file, before diagnostics are projected onto after line numbers with
// MapLines. Matching proceeds in two passes, consuming each before diagnostic
// at most once:
//  1. Exact match on (file, mappedLine, severity, code, normalizedMessage).
//  2. Same-file fallback match on (file, severity, code, normalizedMessage)
//     choosing the closest line within a small edit window around the
//     projected line.
func Diff(before, after []engine.Diagnostic, fileTextsBefore, fileTextsAfter map[string]string) DiffResult {
	if len(after) == 0 {
		return DiffResult{New: []engine.Diagnostic{}}
	}

	normTextsBefore := normalizeTextMap(fileTextsBefore)
	normTextsAfter := normalizeTextMap(fileTextsAfter)

	beforeByFile := make(map[string][]engine.Diagnostic)
	for _, d := range before {
		key := normalizePath(d.File)
		beforeByFile[key] = append(beforeByFile[key], d)
	}

	afterByFile := make(map[string][]engine.Diagnostic)
	afterFiles := make([]string, 0)
	for _, d := range after {
		key := normalizePath(d.File)
		if _, seen := afterByFile[key]; !seen {
			afterFiles = append(afterFiles, key)
		}
		afterByFile[key] = append(afterByFile[key], d)
	}

	newDiags := make([]engine.Diagnostic, 0)
	filtered := 0

	for _, fileKey := range afterFiles {
		aList := afterByFile[fileKey]
		bList := beforeByFile[fileKey]
		if len(bList) == 0 {
			newDiags = append(newDiags, aList...)
			continue
		}

		oldText, hasBeforeText := normTextsBefore[fileKey]
		newText, hasAfterText := normTextsAfter[fileKey]

		var lineMap []int
		hasMap := false
		if hasBeforeText && hasAfterText {
			if oldText != newText {
				lineMap = MapLines(oldText, newText)
				hasMap = true
			}
		}

		fileNew, fileFiltered := diffFileDiagnostics(bList, aList, lineMap, hasMap)
		newDiags = append(newDiags, fileNew...)
		filtered += fileFiltered
	}

	sortDiagnostics(newDiags)
	return DiffResult{
		New:                 newDiags,
		FilteredPreExisting: filtered,
	}
}

type projectedDiag struct {
	diag         engine.Diagnostic
	mappedLine   int
	expectedLine int
	normSev      string
	normCode     string
	normMsg      string
}

type exactKey struct {
	line int
	sev  string
	code string
	msg  string
}

type fallbackKey struct {
	sev  string
	code string
	msg  string
}

type fallbackPair struct {
	afterIdx  int
	beforeIdx int
	lineDist  int
	colDist   int
}

func diffFileDiagnostics(before, after []engine.Diagnostic, lineMap []int, hasMap bool) ([]engine.Diagnostic, int) {
	var prevMapped, nextMapped []int
	if hasMap {
		prevMapped, nextMapped = buildNearestMapped(lineMap)
	}

	projBefore := make([]projectedDiag, len(before))
	exactBuckets := make(map[exactKey][]int, len(before))
	for i, d := range before {
		mapped := d.Line
		expected := d.Line
		if hasMap {
			if d.Line >= 1 && d.Line < len(lineMap) {
				mapped = lineMap[d.Line]
			} else {
				mapped = 0
			}
			expected = estimateLine(d.Line, lineMap, prevMapped, nextMapped)
		}
		pb := projectedDiag{
			diag:         d,
			mappedLine:   mapped,
			expectedLine: expected,
			normSev:      normalizeSeverity(d.Severity),
			normCode:     strings.TrimSpace(d.Code),
			normMsg:      normalizeMessage(d.Message),
		}
		projBefore[i] = pb
		if mapped > 0 {
			k := exactKey{
				line: mapped,
				sev:  pb.normSev,
				code: pb.normCode,
				msg:  pb.normMsg,
			}
			exactBuckets[k] = append(exactBuckets[k], i)
		}
	}

	usedBefore := make([]bool, len(before))
	matchedAfter := make([]bool, len(after))
	afterKeys := make([]fallbackKey, len(after))
	filtered := 0

	// Pass 1: exact match on (file, mappedLine, severity, code, normalizedMessage).
	for ai, d := range after {
		fk := fallbackKey{
			sev:  normalizeSeverity(d.Severity),
			code: strings.TrimSpace(d.Code),
			msg:  normalizeMessage(d.Message),
		}
		afterKeys[ai] = fk
		k := exactKey{
			line: d.Line,
			sev:  fk.sev,
			code: fk.code,
			msg:  fk.msg,
		}
		candidates := exactBuckets[k]
		if len(candidates) == 0 {
			continue
		}
		bestBI := -1
		bestColDist := 0
		for _, bi := range candidates {
			if usedBefore[bi] {
				continue
			}
			colDist := absInt(d.Column - projBefore[bi].diag.Column)
			if bestBI == -1 || colDist < bestColDist {
				bestBI = bi
				bestColDist = colDist
			}
		}
		if bestBI >= 0 {
			usedBefore[bestBI] = true
			matchedAfter[ai] = true
			filtered++
		}
	}

	// Pass 2: same-file fallback match on (file, severity, code, normalizedMessage)
	// choosing the closest line within fallbackLineWindow.
	fallbackBuckets := make(map[fallbackKey][]int)
	for bi, pb := range projBefore {
		if usedBefore[bi] {
			continue
		}
		fk := fallbackKey{sev: pb.normSev, code: pb.normCode, msg: pb.normMsg}
		fallbackBuckets[fk] = append(fallbackBuckets[fk], bi)
	}

	if len(fallbackBuckets) > 0 {
		pairs := make([]fallbackPair, 0)
		for ai, d := range after {
			if matchedAfter[ai] {
				continue
			}
			fk := afterKeys[ai]
			for _, bi := range fallbackBuckets[fk] {
				dist := absInt(d.Line - projBefore[bi].expectedLine)
				if dist <= fallbackLineWindow {
					pairs = append(pairs, fallbackPair{
						afterIdx:  ai,
						beforeIdx: bi,
						lineDist:  dist,
						colDist:   absInt(d.Column - projBefore[bi].diag.Column),
					})
				}
			}
		}

		slices.SortFunc(pairs, func(a, b fallbackPair) int {
			return cmp.Or(
				cmp.Compare(a.lineDist, b.lineDist),
				cmp.Compare(a.colDist, b.colDist),
				cmp.Compare(a.afterIdx, b.afterIdx),
				cmp.Compare(a.beforeIdx, b.beforeIdx),
			)
		})

		for _, p := range pairs {
			if matchedAfter[p.afterIdx] || usedBefore[p.beforeIdx] {
				continue
			}
			matchedAfter[p.afterIdx] = true
			usedBefore[p.beforeIdx] = true
			filtered++
		}
	}

	newDiags := make([]engine.Diagnostic, 0, len(after)-filtered)
	for ai, d := range after {
		if !matchedAfter[ai] {
			newDiags = append(newDiags, d)
		}
	}
	return newDiags, filtered
}

func buildNearestMapped(lineMap []int) (prevMapped, nextMapped []int) {
	n := len(lineMap)
	prevMapped = make([]int, n)
	nextMapped = make([]int, n)

	last := 0
	for i := 1; i < n; i++ {
		if lineMap[i] > 0 {
			last = i
		}
		prevMapped[i] = last
	}
	next := 0
	for i := n - 1; i >= 1; i-- {
		if lineMap[i] > 0 {
			next = i
		}
		nextMapped[i] = next
	}
	return prevMapped, nextMapped
}

func estimateLine(origLine int, lineMap, prevMapped, nextMapped []int) int {
	if len(lineMap) <= 1 {
		return origLine
	}
	if origLine >= 1 && origLine < len(lineMap) && lineMap[origLine] > 0 {
		return lineMap[origLine]
	}

	var lo, hi int
	switch {
	case origLine < 1:
		hi = nextMapped[1]
	case origLine >= len(lineMap):
		lo = prevMapped[len(lineMap)-1]
	default:
		lo = prevMapped[origLine]
		hi = nextMapped[origLine]
	}

	switch {
	case lo > 0 && hi > 0:
		fromLo := lineMap[lo] + (origLine - lo)
		fromHi := max(lineMap[hi]-(hi-origLine), 1)
		return (fromLo + fromHi) / 2
	case lo > 0:
		return max(lineMap[lo]+(origLine-lo), 1)
	case hi > 0:
		return max(lineMap[hi]-(hi-origLine), 1)
	default:
		return origLine
	}
}

func splitLines(text string) []string {
	if text == "" {
		return nil
	}
	if strings.IndexByte(text, '\r') >= 0 {
		text = strings.ReplaceAll(text, "\r\n", "\n")
		text = strings.ReplaceAll(text, "\r", "\n")
	}
	return strings.Split(text, "\n")
}

func trimCommonEnds(oldLines, newLines []string, oldOff, newOff int, mapping []int) (prefix, suffix int) {
	maxPrefix := min(len(oldLines), len(newLines))
	for prefix < maxPrefix && oldLines[prefix] == newLines[prefix] {
		mapping[oldOff+prefix+1] = newOff + prefix + 1
		prefix++
	}

	maxSuffix := min(len(oldLines)-prefix, len(newLines)-prefix)
	for suffix < maxSuffix && oldLines[len(oldLines)-1-suffix] == newLines[len(newLines)-1-suffix] {
		oldIdx := len(oldLines) - 1 - suffix
		newIdx := len(newLines) - 1 - suffix
		mapping[oldOff+oldIdx+1] = newOff + newIdx + 1
		suffix++
	}
	return prefix, suffix
}

func canRunExactLCS(m, n int) bool {
	return m <= maxExactLines && n <= maxExactLines && int64(m)*int64(n) <= maxExactCells
}

func mapExactLCS(oldMid, newMid []string, oldOff, newOff int, mapping []int) {
	m := len(oldMid)
	n := len(newMid)
	if m == 0 || n == 0 {
		return
	}

	stride := n + 1
	dp := make([]uint16, (m+1)*stride)

	for i := m - 1; i >= 0; i-- {
		row := i * stride
		nextRow := (i + 1) * stride
		oldLine := oldMid[i]
		for j := n - 1; j >= 0; j-- {
			switch {
			case oldLine == newMid[j]:
				dp[row+j] = dp[nextRow+j+1] + 1
			case dp[nextRow+j] >= dp[row+j+1]:
				dp[row+j] = dp[nextRow+j]
			default:
				dp[row+j] = dp[row+j+1]
			}
		}
	}

	i, j := 0, 0
	for i < m && j < n {
		switch {
		case oldMid[i] == newMid[j]:
			mapping[oldOff+i+1] = newOff + j + 1
			i++
			j++
		case dp[(i+1)*stride+j] >= dp[i*stride+j+1]:
			i++
		default:
			j++
		}
	}
}

type linePair struct {
	oldIdx int
	newIdx int
}

type occInfo struct {
	count int
	idx   int
}

type lisNode struct {
	oldIdx int
	newIdx int
	prev   int
}

func mapFallbackLCS(oldMid, newMid []string, oldOff, newOff int, mapping []int) {
	prefix, suffix := trimCommonEnds(oldMid, newMid, oldOff, newOff, mapping)
	oldMid = oldMid[prefix : len(oldMid)-suffix]
	newMid = newMid[prefix : len(newMid)-suffix]
	oldOff += prefix
	newOff += prefix

	if len(oldMid) == 0 || len(newMid) == 0 {
		return
	}
	if len(oldMid) <= smallGapExactLimit && len(newMid) <= smallGapExactLimit {
		mapExactLCS(oldMid, newMid, oldOff, newOff, mapping)
		return
	}

	if anchors := patienceUniqueAnchors(oldMid, newMid); len(anchors) > 0 {
		prevOld, prevNew := 0, 0
		for _, a := range anchors {
			mapping[oldOff+a.oldIdx+1] = newOff + a.newIdx + 1
			if a.oldIdx > prevOld && a.newIdx > prevNew {
				mapFallbackLCS(
					oldMid[prevOld:a.oldIdx],
					newMid[prevNew:a.newIdx],
					oldOff+prevOld,
					newOff+prevNew,
					mapping,
				)
			}
			prevOld = a.oldIdx + 1
			prevNew = a.newIdx + 1
		}
		if prevOld < len(oldMid) && prevNew < len(newMid) {
			mapFallbackLCS(
				oldMid[prevOld:],
				newMid[prevNew:],
				oldOff+prevOld,
				newOff+prevNew,
				mapping,
			)
		}
		return
	}

	anchors := hashBucketAnchors(oldMid, newMid)
	if len(anchors) == 0 {
		return
	}
	prevOld, prevNew := 0, 0
	for _, a := range anchors {
		mapping[oldOff+a.oldIdx+1] = newOff + a.newIdx + 1
		if a.oldIdx > prevOld && a.newIdx > prevNew {
			mapGapSimple(
				oldMid[prevOld:a.oldIdx],
				newMid[prevNew:a.newIdx],
				oldOff+prevOld,
				newOff+prevNew,
				mapping,
			)
		}
		prevOld = a.oldIdx + 1
		prevNew = a.newIdx + 1
	}
	if prevOld < len(oldMid) && prevNew < len(newMid) {
		mapGapSimple(
			oldMid[prevOld:],
			newMid[prevNew:],
			oldOff+prevOld,
			newOff+prevNew,
			mapping,
		)
	}
}

func mapGapSimple(oldGap, newGap []string, oldOff, newOff int, mapping []int) {
	prefix, suffix := trimCommonEnds(oldGap, newGap, oldOff, newOff, mapping)
	oldGap = oldGap[prefix : len(oldGap)-suffix]
	newGap = newGap[prefix : len(newGap)-suffix]
	oldOff += prefix
	newOff += prefix
	if len(oldGap) == 0 || len(newGap) == 0 {
		return
	}
	if len(oldGap) <= smallGapExactLimit && len(newGap) <= smallGapExactLimit {
		mapExactLCS(oldGap, newGap, oldOff, newOff, mapping)
	}
}

func patienceUniqueAnchors(oldLines, newLines []string) []linePair {
	oldOcc := make(map[string]occInfo, len(oldLines))
	for i, line := range oldLines {
		info := oldOcc[line]
		info.count++
		info.idx = i
		oldOcc[line] = info
	}

	newOcc := make(map[string]occInfo, len(newLines))
	for j, line := range newLines {
		if oldOcc[line].count != 1 {
			continue
		}
		info := newOcc[line]
		info.count++
		info.idx = j
		newOcc[line] = info
	}

	candidates := make([]linePair, 0, min(len(oldLines), len(newLines)))
	for i, line := range oldLines {
		if oldOcc[line].count == 1 {
			if ni := newOcc[line]; ni.count == 1 {
				candidates = append(candidates, linePair{oldIdx: i, newIdx: ni.idx})
			}
		}
	}
	if len(candidates) == 0 {
		return nil
	}

	return lisPairs(candidates)
}

func hashBucketAnchors(oldLines, newLines []string) []linePair {
	buckets := make(map[string][]int, len(newLines))
	for j, line := range newLines {
		buckets[line] = append(buckets[line], j)
	}

	maxOcc := initialMaxBucketOcc
	for maxOcc >= 2 {
		var total int64
		for _, line := range oldLines {
			if c := len(buckets[line]); c > 0 && c <= maxOcc {
				total += int64(c)
			}
		}
		if total <= maxBucketCandidates {
			break
		}
		maxOcc /= 2
	}

	tails := make([]int, 0, 256)
	tailNode := make([]int, 0, 256)
	nodes := make([]lisNode, 0, min(len(oldLines), len(newLines)))

	for oi, line := range oldLines {
		pos := buckets[line]
		if len(pos) == 0 || len(pos) > maxOcc {
			continue
		}
		// Iterate descending so pairs from the same oldIdx cannot chain.
		for _, nj := range slices.Backward(pos) {
			idx, _ := slices.BinarySearch(tails, nj)
			prev := -1
			if idx > 0 {
				prev = tailNode[idx-1]
			}
			nodeID := len(nodes)
			nodes = append(nodes, lisNode{oldIdx: oi, newIdx: nj, prev: prev})
			if idx == len(tails) {
				tails = append(tails, nj)
				tailNode = append(tailNode, nodeID)
			} else {
				tails[idx] = nj
				tailNode[idx] = nodeID
			}
		}
	}

	return reconstructLIS(nodes, tailNode)
}

func lisPairs(candidates []linePair) []linePair {
	tails := make([]int, 0, len(candidates))
	tailNode := make([]int, 0, len(candidates))
	nodes := make([]lisNode, len(candidates))

	for i, c := range candidates {
		idx, _ := slices.BinarySearch(tails, c.newIdx)
		prev := -1
		if idx > 0 {
			prev = tailNode[idx-1]
		}
		nodes[i] = lisNode{oldIdx: c.oldIdx, newIdx: c.newIdx, prev: prev}
		if idx == len(tails) {
			tails = append(tails, c.newIdx)
			tailNode = append(tailNode, i)
		} else {
			tails[idx] = c.newIdx
			tailNode[idx] = i
		}
	}

	return reconstructLIS(nodes, tailNode)
}

func reconstructLIS(nodes []lisNode, tailNode []int) []linePair {
	if len(tailNode) == 0 {
		return nil
	}
	res := make([]linePair, len(tailNode))
	cur := tailNode[len(tailNode)-1]
	for pos := len(res) - 1; pos >= 0 && cur >= 0; pos-- {
		n := nodes[cur]
		res[pos] = linePair{oldIdx: n.oldIdx, newIdx: n.newIdx}
		cur = n.prev
	}
	return res
}

func normalizeTextMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[normalizePath(k)] = v
	}
	return out
}

func normalizePath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	p = strings.ReplaceAll(p, "\\", "/")
	return foldPathCase(path.Clean(p))
}

func normalizeSeverity(sev string) string {
	return strings.ToLower(strings.TrimSpace(sev))
}

func normalizeMessage(msg string) string {
	return strings.Join(strings.Fields(msg), " ")
}

func severityRank(sev string) int {
	switch normalizeSeverity(sev) {
	case "error":
		return 0
	case "warning", "warn":
		return 1
	case "info", "information":
		return 2
	case "hint":
		return 3
	default:
		return 4
	}
}

type sortableDiag struct {
	diag     engine.Diagnostic
	normFile string
	sevRank  int
}

func sortDiagnostics(diags []engine.Diagnostic) {
	if len(diags) <= 1 {
		return
	}
	wrapped := make([]sortableDiag, len(diags))
	for i, d := range diags {
		wrapped[i] = sortableDiag{
			diag:     d,
			normFile: normalizePath(d.File),
			sevRank:  severityRank(d.Severity),
		}
	}
	slices.SortStableFunc(wrapped, func(a, b sortableDiag) int {
		return cmp.Or(
			cmp.Compare(a.normFile, b.normFile),
			cmp.Compare(a.diag.Line, b.diag.Line),
			cmp.Compare(a.diag.Column, b.diag.Column),
			cmp.Compare(a.sevRank, b.sevRank),
			cmp.Compare(a.diag.Severity, b.diag.Severity),
			cmp.Compare(a.diag.Message, b.diag.Message),
			cmp.Compare(a.diag.Code, b.diag.Code),
			cmp.Compare(a.diag.Source, b.diag.Source),
		)
	})
	for i, w := range wrapped {
		diags[i] = w.diag
	}
}

func absInt(x int) int {
	if x < 0 {
		return -x
	}
	return x
}
