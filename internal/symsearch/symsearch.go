// Package symsearch implements an identifier-splitting BM25 workspace symbol
// search index with a pluggable Scorer interface for Reciprocal Rank Fusion
// (RRF) hybrid retrieval.
//
// An Index is immutable after Build and safe for concurrent reads from
// multiple goroutines without locking.
package symsearch

import (
	"cmp"
	"math"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/webtile-oss/focus/internal/engine"
)

const (
	// DefaultRRFK is the standard Reciprocal Rank Fusion smoothing constant
	// used when rrfK <= 0 in SearchHybrid.
	DefaultRRFK = 60.0

	bm25K1         = 1.2
	bm25B          = 0.75
	nameFieldBoost = 2.0
)

// Document represents one indexed symbol.
//
// Text should follow the guardd symbol format:
// "<file> <kind> <name>\n<container>\n<detail>".
// If Text is empty when passed to Build, FormatSymbolText(Symbol) is populated
// automatically.
type Document struct {
	ID     string
	Symbol engine.SymbolHit
	Text   string
}

// FormatSymbolText formats sym in the canonical guardd symbol format:
// "<file> <kind> <name>\n<container>\n<detail>".
func FormatSymbolText(sym engine.SymbolHit) string {
	return sym.File + " " + sym.Kind + " " + sym.Name + "\n" + sym.Container + "\n" + sym.Detail
}

// Scorer scores a query against candidate documents, returning a slice of
// scores aligned with docs where higher values indicate stronger relevance.
//
// Implement Scorer to plug a dense/static embedding model or reranker into
// Index.SearchHybrid with zero refactoring.
type Scorer interface {
	Score(query string, docs []Document) []float64
}

// ScorerFunc adapts a plain function to the Scorer interface.
type ScorerFunc func(query string, docs []Document) []float64

// Score calls f(query, docs), returning nil if f is nil.
func (f ScorerFunc) Score(query string, docs []Document) []float64 {
	if f == nil {
		return nil
	}
	return f(query, docs)
}

type posting struct {
	docID int
	tf    float64
}

type scoredDoc struct {
	docID int
	score float64
}

type hybridDoc struct {
	docID      int
	rrfScore   float64
	bm25Score  float64
	extraScore float64
}

// Index is an immutable, concurrent-read-safe BM25 symbol search index.
type Index struct {
	docs      []Document
	postings  map[string][]posting
	idf       map[string]float64
	docLens   []float64
	avgDocLen float64
}

// Build constructs an immutable BM25 Index from docs.
func Build(docs []Document) *Index {
	idx := &Index{
		docs:     make([]Document, len(docs)),
		postings: make(map[string][]posting),
		docLens:  make([]float64, len(docs)),
	}
	if len(docs) == 0 {
		idx.idf = make(map[string]float64)
		return idx
	}

	tfMap := make(map[string]float64, 32)
	tokBuf := make([]string, 0, 64)
	addTokens := func(text string, weight float64) float64 {
		tokBuf = appendSplitIdentifiers(tokBuf[:0], text)
		for _, tok := range tokBuf {
			tfMap[tok] += weight
		}
		return float64(len(tokBuf)) * weight
	}

	var totalLen float64
	for i, doc := range docs {
		wasEmpty := doc.Text == ""
		if wasEmpty {
			doc.Text = FormatSymbolText(doc.Symbol)
		}
		idx.docs[i] = doc

		clear(tfMap)
		var docLen float64

		switch {
		case doc.Symbol.Name == "":
			docLen += addTokens(doc.Text, 1.0)
		case wasEmpty || matchesFormattedSymbolText(doc.Text, doc.Symbol):
			docLen += addTokens(doc.Symbol.File, 1.0)
			docLen += addTokens(doc.Symbol.Kind, 1.0)
			docLen += addTokens(doc.Symbol.Name, 1.0+nameFieldBoost)
			docLen += addTokens(doc.Symbol.Container, 1.0)
			docLen += addTokens(doc.Symbol.Detail, 1.0)
		case strings.HasPrefix(doc.Text, doc.Symbol.Name) && isTokenBoundary(doc.Text, len(doc.Symbol.Name)):
			docLen += addTokens(doc.Symbol.Name, 1.0+nameFieldBoost)
			if len(doc.Text) > len(doc.Symbol.Name) {
				docLen += addTokens(doc.Text[len(doc.Symbol.Name):], 1.0)
			}
		default:
			docLen += addTokens(doc.Text, 1.0)
			docLen += addTokens(doc.Symbol.Name, nameFieldBoost)
		}

		idx.docLens[i] = docLen
		totalLen += docLen

		for tok, tf := range tfMap {
			idx.postings[tok] = append(idx.postings[tok], posting{docID: i, tf: tf})
		}
	}

	n := float64(len(docs))
	idx.avgDocLen = totalLen / n
	idx.idf = make(map[string]float64, len(idx.postings))
	for tok, list := range idx.postings {
		df := float64(len(list))
		// Non-negative Lucene-style BM25 IDF handles small workspaces cleanly.
		idx.idf[tok] = math.Log(1.0 + (n-df+0.5)/(df+0.5))
	}

	return idx
}

// Len returns the number of documents stored in the index.
func (idx *Index) Len() int {
	if idx == nil {
		return 0
	}
	return len(idx.docs)
}

// Search ranks symbols matching query using identifier-splitting BM25 and
// returns up to topK hits ordered by descending score.
func (idx *Index) Search(query string, topK int) []engine.SymbolHit {
	hits, _ := idx.SearchWithTotal(query, topK)
	return hits
}

// SearchWithTotal ranks symbols matching query using identifier-splitting BM25,
// returning up to topK hits ordered by descending score along with the total
// number of matching documents before truncation.
func (idx *Index) SearchWithTotal(query string, topK int) ([]engine.SymbolHit, int) {
	if idx == nil || len(idx.docs) == 0 || topK <= 0 {
		return []engine.SymbolHit{}, 0
	}

	scores := idx.scoreBM25(query)
	if len(scores) == 0 {
		return []engine.SymbolHit{}, 0
	}

	idx.sortScoredDocs(scores)
	total := len(scores)
	limit := min(topK, total)
	hits := make([]engine.SymbolHit, limit)
	for i := range limit {
		sd := scores[i]
		hit := idx.docs[sd.docID].Symbol
		hit.Score = sd.score
		hits[i] = hit
	}
	return hits, total
}

// SearchHybrid combines BM25 ranks with an optional pluggable Scorer using
// Reciprocal Rank Fusion (RRF): score(d) = sum(1 / (rrfK + rank_i(d))).
//
// If extra is nil, SearchHybrid delegates to Search. If rrfK <= 0,
// DefaultRRFK (60.0) is used.
func (idx *Index) SearchHybrid(query string, topK int, extra Scorer, rrfK float64) []engine.SymbolHit {
	hits, _ := idx.SearchHybridWithTotal(query, topK, extra, rrfK)
	return hits
}

// SearchHybridWithTotal combines BM25 ranks with an optional pluggable Scorer
// using Reciprocal Rank Fusion (RRF), returning up to topK hits along with the
// total number of matched documents before truncation.
func (idx *Index) SearchHybridWithTotal(query string, topK int, extra Scorer, rrfK float64) ([]engine.SymbolHit, int) {
	if idx == nil || len(idx.docs) == 0 || topK <= 0 || strings.TrimSpace(query) == "" {
		return []engine.SymbolHit{}, 0
	}
	if extra == nil {
		return idx.SearchWithTotal(query, topK)
	}
	if rrfK <= 0 {
		rrfK = DefaultRRFK
	}

	bm25Ranked := idx.scoreBM25(query)
	idx.sortScoredDocs(bm25Ranked)

	// Pass a shallow copy so an external Scorer cannot mutate idx.docs.
	docsCopy := make([]Document, len(idx.docs))
	copy(docsCopy, idx.docs)
	rawExtra := extra.Score(query, docsCopy)

	extraLimit := min(len(rawExtra), len(idx.docs))
	extraRanked := make([]scoredDoc, 0, extraLimit)
	for docID := range extraLimit {
		s := rawExtra[docID]
		if s > 0 && !math.IsNaN(s) && !math.IsInf(s, 0) {
			extraRanked = append(extraRanked, scoredDoc{docID: docID, score: s})
		}
	}
	idx.sortScoredDocs(extraRanked)

	candidates := make(map[int]hybridDoc, len(bm25Ranked)+len(extraRanked))
	for i, sd := range bm25Ranked {
		entry := candidates[sd.docID]
		entry.docID = sd.docID
		entry.rrfScore += 1.0 / (rrfK + float64(i+1))
		entry.bm25Score = sd.score
		candidates[sd.docID] = entry
	}
	for i, sd := range extraRanked {
		entry := candidates[sd.docID]
		entry.docID = sd.docID
		entry.rrfScore += 1.0 / (rrfK + float64(i+1))
		entry.extraScore = sd.score
		candidates[sd.docID] = entry
	}
	if len(candidates) == 0 {
		return []engine.SymbolHit{}, 0
	}

	fused := make([]hybridDoc, 0, len(candidates))
	for _, entry := range candidates {
		fused = append(fused, entry)
	}
	slices.SortFunc(fused, func(a, b hybridDoc) int {
		if a.rrfScore != b.rrfScore {
			if a.rrfScore > b.rrfScore {
				return -1
			}
			return 1
		}
		if a.bm25Score != b.bm25Score {
			if a.bm25Score > b.bm25Score {
				return -1
			}
			return 1
		}
		if a.extraScore != b.extraScore {
			if a.extraScore > b.extraScore {
				return -1
			}
			return 1
		}
		return idx.compareDocsTieBreak(a.docID, b.docID)
	})

	total := len(fused)
	limit := min(topK, total)
	hits := make([]engine.SymbolHit, limit)
	for i := range limit {
		entry := fused[i]
		hit := idx.docs[entry.docID].Symbol
		hit.Score = entry.rrfScore
		hits[i] = hit
	}
	return hits, total
}

// SplitIdentifiers tokenizes code and natural-language text into lowercase
// search tokens, splitting camelCase, PascalCase, acronyms (HTTPServer ->
// http, server), snake_case, kebab-case, dots, slashes, and digit boundaries.
//
// Whenever an identifier splits into multiple sub-tokens, the lowercased
// compound token is emitted alongside its split sub-tokens so exact identifier
// queries outrank partial matches.
func SplitIdentifiers(text string) []string {
	if text == "" {
		return []string{}
	}
	tokens := appendSplitIdentifiers(make([]string, 0, 16), text)
	if len(tokens) == 0 {
		return []string{}
	}
	return tokens
}

func appendSplitIdentifiers(dst []string, text string) []string {
	if text == "" {
		return dst
	}
	for i := 0; i < len(text); i++ {
		if text[i] >= utf8.RuneSelf {
			return appendSplitIdentifiersUnicode(dst, text)
		}
	}
	return appendSplitIdentifiersASCII(dst, text)
}

func appendSplitIdentifiersASCII(dst []string, text string) []string {
	n := len(text)
	i := 0
	for i < n {
		for i < n && !isASCIIChunk(text[i]) {
			i++
		}
		if i >= n {
			break
		}
		start := i
		for i < n && isASCIIChunk(text[i]) {
			i++
		}
		dst = appendASCIIChunkTokens(dst, text[start:i])
	}
	return dst
}

func isASCIIChunk(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_' || b == '-'
}

func appendASCIIChunkTokens(dst []string, chunk string) []string {
	lo := 0
	for lo < len(chunk) && (chunk[lo] == '_' || chunk[lo] == '-') {
		lo++
	}
	hi := len(chunk)
	for hi > lo && (chunk[hi-1] == '_' || chunk[hi-1] == '-') {
		hi--
	}
	if lo >= hi {
		return dst
	}
	chunk = chunk[lo:hi]

	hasSep := false
	for i := 0; i < len(chunk); i++ {
		if chunk[i] == '_' || chunk[i] == '-' {
			hasSep = true
			break
		}
	}

	if !hasSep {
		dst = append(dst, asciiLowerString(chunk))
		if hasASCIISplit(chunk) {
			dst = appendASCIIAlnumParts(dst, chunk)
		}
		return dst
	}

	dst = append(dst, asciiLowerString(chunk))
	segStart := 0
	for i := 0; i <= len(chunk); i++ {
		if i == len(chunk) || chunk[i] == '_' || chunk[i] == '-' {
			if i > segStart {
				seg := chunk[segStart:i]
				dst = append(dst, asciiLowerString(seg))
				if hasASCIISplit(seg) {
					dst = appendASCIIAlnumParts(dst, seg)
				}
			}
			segStart = i + 1
		}
	}
	return dst
}

func hasASCIISplit(seg string) bool {
	for i := 1; i < len(seg); i++ {
		if isASCIISplitAt(seg, i) {
			return true
		}
	}
	return false
}

func appendASCIIAlnumParts(dst []string, seg string) []string {
	start := 0
	for i := 1; i < len(seg); i++ {
		if isASCIISplitAt(seg, i) {
			dst = append(dst, asciiLowerString(seg[start:i]))
			start = i
		}
	}
	return append(dst, asciiLowerString(seg[start:]))
}

func isASCIISplitAt(seg string, i int) bool {
	prev := seg[i-1]
	cur := seg[i]
	prevDigit := prev >= '0' && prev <= '9'
	curDigit := cur >= '0' && cur <= '9'
	switch {
	case prevDigit != curDigit:
		return true
	case prev >= 'a' && prev <= 'z' && cur >= 'A' && cur <= 'Z':
		return true
	case prev >= 'A' && prev <= 'Z' && cur >= 'A' && cur <= 'Z' && i+1 < len(seg) && seg[i+1] >= 'a' && seg[i+1] <= 'z':
		return true
	default:
		return false
	}
}

func asciiLowerString(s string) string {
	firstUpper := -1
	for i := 0; i < len(s); i++ {
		if s[i] >= 'A' && s[i] <= 'Z' {
			firstUpper = i
			break
		}
	}
	if firstUpper < 0 {
		return s
	}
	var stackBuf [64]byte
	var buf []byte
	if len(s) <= len(stackBuf) {
		buf = stackBuf[:len(s)]
	} else {
		buf = make([]byte, len(s))
	}
	copy(buf, s[:firstUpper])
	for i := firstUpper; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		buf[i] = c
	}
	return string(buf)
}

func appendSplitIdentifiersUnicode(dst []string, text string) []string {
	if strings.TrimSpace(text) == "" {
		return dst
	}

	runes := []rune(text)
	n := len(runes)

	i := 0
	for i < n {
		for i < n && !isChunkRune(runes[i]) {
			i++
		}
		if i >= n {
			break
		}
		start := i
		for i < n && isChunkRune(runes[i]) {
			i++
		}
		dst = appendChunkTokens(dst, runes[start:i])
	}
	return dst
}

func matchesFormattedSymbolText(text string, sym engine.SymbolHit) bool {
	if len(text) != len(sym.File)+1+len(sym.Kind)+1+len(sym.Name)+1+len(sym.Container)+1+len(sym.Detail) {
		return false
	}
	off := 0
	if !strings.HasPrefix(text[off:], sym.File) {
		return false
	}
	off += len(sym.File)
	if text[off] != ' ' {
		return false
	}
	off++
	if !strings.HasPrefix(text[off:], sym.Kind) {
		return false
	}
	off += len(sym.Kind)
	if text[off] != ' ' {
		return false
	}
	off++
	if !strings.HasPrefix(text[off:], sym.Name) {
		return false
	}
	off += len(sym.Name)
	if text[off] != '\n' {
		return false
	}
	off++
	if !strings.HasPrefix(text[off:], sym.Container) {
		return false
	}
	off += len(sym.Container)
	if text[off] != '\n' {
		return false
	}
	off++
	return text[off:] == sym.Detail
}

func isTokenBoundary(text string, idx int) bool {
	if idx >= len(text) {
		return true
	}
	b := text[idx]
	if b < utf8.RuneSelf {
		return !isASCIIChunk(b)
	}
	r, _ := utf8.DecodeRuneInString(text[idx:])
	return !isChunkRune(r)
}

func isChunkRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-'
}

func appendChunkTokens(dst []string, chunk []rune) []string {
	// Trim leading/trailing '_' and '-'.
	lo := 0
	for lo < len(chunk) && (chunk[lo] == '_' || chunk[lo] == '-') {
		lo++
	}
	hi := len(chunk)
	for hi > lo && (chunk[hi-1] == '_' || chunk[hi-1] == '-') {
		hi--
	}
	if lo >= hi {
		return dst
	}
	chunk = chunk[lo:hi]

	// Partition into alphanumeric segments separated by '_' or '-'.
	var segs [][]rune
	segStart := 0
	for i, r := range chunk {
		if r == '_' || r == '-' {
			if i > segStart {
				segs = append(segs, chunk[segStart:i])
			}
			segStart = i + 1
		}
	}
	if segStart < len(chunk) {
		segs = append(segs, chunk[segStart:])
	}
	if len(segs) == 0 {
		return dst
	}

	compound := strings.ToLower(string(chunk))
	subGroups := make([][]string, len(segs))
	totalSub := 0
	for i, seg := range segs {
		parts := splitAlnumRun(seg)
		subGroups[i] = parts
		totalSub += len(parts)
	}
	if totalSub == 0 {
		return dst
	}

	// Emit full compound token when the identifier splits into >1 sub-tokens
	// or differs from the sole sub-token (e.g. contains internal separators).
	if totalSub > 1 || subGroups[0][0] != compound {
		dst = append(dst, compound)
	}

	for i, parts := range subGroups {
		if len(segs) > 1 && len(parts) > 1 {
			segLower := strings.ToLower(string(segs[i]))
			if segLower != compound {
				dst = append(dst, segLower)
			}
		}
		dst = append(dst, parts...)
	}
	return dst
}

func splitAlnumRun(run []rune) []string {
	n := len(run)
	if n == 0 {
		return nil
	}

	parts := make([]string, 0, 4)
	start := 0
	for i := 1; i < n; i++ {
		prev := run[i-1]
		cur := run[i]
		prevDigit := unicode.IsDigit(prev)
		curDigit := unicode.IsDigit(cur)

		split := false
		switch {
		case prevDigit != curDigit:
			// Letter <-> digit boundary.
			split = true
		case unicode.IsLower(prev) && unicode.IsUpper(cur):
			// camelCase boundary: lower -> Upper.
			split = true
		case unicode.IsUpper(prev) && unicode.IsUpper(cur) && i+1 < n && unicode.IsLower(run[i+1]):
			// Acronym boundary: HTTPServer -> HTTP | Server.
			split = true
		}

		if split {
			parts = append(parts, strings.ToLower(string(run[start:i])))
			start = i
		}
	}
	parts = append(parts, strings.ToLower(string(run[start:])))
	return parts
}

const denseScoreThreshold = 16384

func (idx *Index) scoreBM25(query string) []scoredDoc {
	rawTokens := SplitIdentifiers(query)
	if len(rawTokens) == 0 || idx.avgDocLen <= 0 {
		return nil
	}

	// Deduplicate query terms so compound/sub-token overlaps stay balanced.
	seen := make(map[string]struct{}, len(rawTokens))

	if len(idx.docs) <= denseScoreThreshold {
		scores := make([]float64, len(idx.docs))
		touched := make([]int, 0, 32)
		for _, tok := range rawTokens {
			if _, dup := seen[tok]; dup {
				continue
			}
			seen[tok] = struct{}{}

			plist := idx.postings[tok]
			if len(plist) == 0 {
				continue
			}
			idf := idx.idf[tok]
			for _, p := range plist {
				dl := idx.docLens[p.docID]
				denom := p.tf + bm25K1*(1.0-bm25B+bm25B*(dl/idx.avgDocLen))
				if denom <= 0 {
					continue
				}
				inc := idf * (p.tf * (bm25K1 + 1.0)) / denom
				if inc <= 0 {
					continue
				}
				if scores[p.docID] == 0 {
					touched = append(touched, p.docID)
				}
				scores[p.docID] += inc
			}
		}
		if len(touched) == 0 {
			return nil
		}
		out := make([]scoredDoc, len(touched))
		for i, docID := range touched {
			out[i] = scoredDoc{docID: docID, score: scores[docID]}
		}
		return out
	}

	scores := make(map[int]float64)
	for _, tok := range rawTokens {
		if _, dup := seen[tok]; dup {
			continue
		}
		seen[tok] = struct{}{}

		plist := idx.postings[tok]
		if len(plist) == 0 {
			continue
		}
		idf := idx.idf[tok]
		for _, p := range plist {
			dl := idx.docLens[p.docID]
			denom := p.tf + bm25K1*(1.0-bm25B+bm25B*(dl/idx.avgDocLen))
			if denom <= 0 {
				continue
			}
			inc := idf * (p.tf * (bm25K1 + 1.0)) / denom
			if inc <= 0 {
				continue
			}
			scores[p.docID] += inc
		}
	}
	if len(scores) == 0 {
		return nil
	}
	out := make([]scoredDoc, 0, len(scores))
	for docID, sc := range scores {
		out = append(out, scoredDoc{docID: docID, score: sc})
	}
	return out
}

func (idx *Index) sortScoredDocs(ranked []scoredDoc) {
	slices.SortFunc(ranked, func(a, b scoredDoc) int {
		if a.score != b.score {
			if a.score > b.score {
				return -1
			}
			return 1
		}
		return idx.compareDocsTieBreak(a.docID, b.docID)
	})
}

func (idx *Index) compareDocsTieBreak(a, b int) int {
	sa, sb := idx.docs[a].Symbol, idx.docs[b].Symbol
	return cmp.Or(
		cmp.Compare(sa.Name, sb.Name),
		cmp.Compare(sa.File, sb.File),
		cmp.Compare(sa.Line, sb.Line),
		cmp.Compare(a, b),
	)
}
