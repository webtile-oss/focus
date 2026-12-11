package symsearch

import (
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/webtile-oss/focus/internal/engine"
)

func TestSplitIdentifiers(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   string
		want []string
	}{
		{
			name: "camelCase",
			in:   "camelCase",
			want: []string{"camelcase", "camel", "case"},
		},
		{
			name: "PascalCase",
			in:   "PascalCase",
			want: []string{"pascalcase", "pascal", "case"},
		},
		{
			name: "acronym prefix HTTPServer",
			in:   "HTTPServer",
			want: []string{"httpserver", "http", "server"},
		},
		{
			name: "acronym middle XMLHttpRequest",
			in:   "XMLHttpRequest",
			want: []string{"xmlhttprequest", "xml", "http", "request"},
		},
		{
			name: "acronym with digit parseHTTP2Request",
			in:   "parseHTTP2Request",
			want: []string{"parsehttp2request", "parse", "http", "2", "request"},
		},
		{
			name: "snake_case",
			in:   "snake_case_name",
			want: []string{"snake_case_name", "snake", "case", "name"},
		},
		{
			name: "kebab-case",
			in:   "kebab-case-flag",
			want: []string{"kebab-case-flag", "kebab", "case", "flag"},
		},
		{
			name: "mixed snake and camel",
			in:   "parse_HTTPServer",
			want: []string{"parse_httpserver", "parse", "httpserver", "http", "server"},
		},
		{
			name: "dots slashes and digits",
			in:   "internal/net/v2.ClientPool",
			want: []string{"internal", "net", "v2", "v", "2", "clientpool", "client", "pool"},
		},
		{
			name: "single lowercase word no duplicate",
			in:   "server",
			want: []string{"server"},
		},
		{
			name: "leading trailing underscores",
			in:   "__init__",
			want: []string{"init"},
		},
		{
			name: "empty and punctuation only",
			in:   "   --- ... / () ",
			want: []string{},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := SplitIdentifiers(tc.in)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("SplitIdentifiers(%q) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

func TestFormatSymbolText(t *testing.T) {
	t.Parallel()
	sym := engine.SymbolHit{
		Name:      "HTTPServer",
		Kind:      "struct",
		Container: "nethttp",
		File:      "internal/net/server.go",
		Line:      12,
		Detail:    "type HTTPServer struct",
	}
	want := "internal/net/server.go struct HTTPServer\nnethttp\ntype HTTPServer struct"
	if got := FormatSymbolText(sym); got != want {
		t.Fatalf("FormatSymbolText = %q, want %q", got, want)
	}
}

func sampleDocs() []Document {
	syms := []engine.SymbolHit{
		{
			Name:      "HTTPServer",
			Kind:      "struct",
			Container: "server",
			File:      "internal/net/server.go",
			Line:      15,
			Detail:    "type HTTPServer struct",
		},
		{
			Name:      "HTTPServerConfig",
			Kind:      "struct",
			Container: "server",
			File:      "internal/net/config.go",
			Line:      8,
			Detail:    "type HTTPServerConfig struct",
		},
		{
			Name:      "StartWorker",
			Kind:      "function",
			Container: "worker",
			File:      "internal/worker/run.go",
			Line:      42,
			Detail:    "func StartWorker(srv *HTTPServer) error",
		},
		{
			Name:      "VerifyJWT",
			Kind:      "function",
			Container: "auth",
			File:      "internal/auth/jwt.go",
			Line:      27,
			Detail:    "func VerifyJWT(token string) (*Claims, error)",
		},
		{
			Name:      "CalculateChecksum",
			Kind:      "function",
			Container: "hash",
			File:      "internal/hash/crc.go",
			Line:      10,
			Detail:    "func CalculateChecksum(data []byte) uint32",
		},
	}

	docs := make([]Document, len(syms))
	for i, s := range syms {
		docs[i] = Document{
			ID:     s.File + ":" + s.Name,
			Symbol: s,
			Text:   FormatSymbolText(s),
		}
	}
	return docs
}

func TestBM25SearchRankingAccuracy(t *testing.T) {
	t.Parallel()
	idx := Build(sampleDocs())
	if idx.Len() != 5 {
		t.Fatalf("Len() = %d, want 5", idx.Len())
	}

	// Exact symbol match must outrank partial match and detail-only mention,
	// and completely unrelated symbols must not appear.
	hits := idx.Search("HTTPServer", 10)
	if len(hits) != 3 {
		t.Fatalf("Search(HTTPServer) returned %d hits (%+v), want 3", len(hits), hits)
	}
	if hits[0].Name != "HTTPServer" {
		t.Fatalf("top hit = %q, want HTTPServer (all=%+v)", hits[0].Name, hits)
	}
	if hits[0].Score <= hits[1].Score {
		t.Fatalf("expected exact match score (%f) > second hit (%f)", hits[0].Score, hits[1].Score)
	}

	// Natural split query ("http server") matches HTTPServer first, then HTTPServerConfig.
	splitHits := idx.Search("http server", 2)
	if len(splitHits) != 2 {
		t.Fatalf("Search(http server, topK=2) len = %d, want 2", len(splitHits))
	}
	if splitHits[0].Name != "HTTPServer" || splitHits[1].Name != "HTTPServerConfig" {
		t.Fatalf("splitHits = [%s, %s], want [HTTPServer, HTTPServerConfig]", splitHits[0].Name, splitHits[1].Name)
	}

	// Unrelated query returns empty slice.
	none := idx.Search("nonexistentQuantumWidget", 5)
	if len(none) != 0 {
		t.Fatalf("expected 0 hits for unrelated query, got %+v", none)
	}
}

func TestSearchHybridRRFWithMockScorer(t *testing.T) {
	t.Parallel()
	docs := sampleDocs()
	// Leave Text empty on one doc to verify Build auto-formats it via FormatSymbolText.
	docs[3].Text = ""
	idx := Build(docs)

	t.Run("rrf combines bm25 and extra scorer ranks", func(t *testing.T) {
		// For query "server", BM25 ranks: 1=HTTPServer, 2=HTTPServerConfig, 3=StartWorker.
		// Mock dense scorer strongly prefers HTTPServerConfig (rank 1) and VerifyJWT (rank 2),
		// and does not score HTTPServer (0).
		// With k=60:
		//   HTTPServerConfig: 1/(60+2) + 1/(60+1) = 1/62 + 1/61  (rank 1!)
		//   HTTPServer:       1/(60+1)            = 1/61
		//   VerifyJWT:        1/(60+2)            = 1/62
		//   StartWorker:      1/(60+3)            = 1/63
		mock := ScorerFunc(func(_ string, d []Document) []float64 {
			scores := make([]float64, len(d))
			for i, doc := range d {
				switch doc.Symbol.Name {
				case "HTTPServerConfig":
					scores[i] = 0.95
				case "VerifyJWT":
					scores[i] = 0.80
				}
			}
			// Attempt to mutate docs slice to prove SearchHybrid protects Index.
			d[0].Symbol.Name = "MUTATED"
			return scores
		})

		hits := idx.SearchHybrid("server", 4, mock, 60)
		if len(hits) != 4 {
			t.Fatalf("len(hits) = %d, want 4 (%+v)", len(hits), hits)
		}

		wantNames := []string{"HTTPServerConfig", "HTTPServer", "VerifyJWT", "StartWorker"}
		for i, want := range wantNames {
			if hits[i].Name != want {
				t.Fatalf("hit[%d].Name = %q, want %q (all=%+v)", i, hits[i].Name, want, hits)
			}
		}

		wantTopScore := 1.0/62.0 + 1.0/61.0
		if math.Abs(hits[0].Score-wantTopScore) > 1e-12 {
			t.Fatalf("top RRF score = %.12f, want %.12f", hits[0].Score, wantTopScore)
		}

		// Verify index remained unmutated.
		check := idx.Search("HTTPServer", 1)
		if len(check) != 1 || check[0].Name != "HTTPServer" {
			t.Fatalf("index was mutated by external Scorer: %+v", check)
		}
	})

	t.Run("semantic-only match when bm25 has zero lexical overlap", func(t *testing.T) {
		mock := ScorerFunc(func(_ string, d []Document) []float64 {
			scores := make([]float64, len(d))
			for i, doc := range d {
				if doc.Symbol.Name == "VerifyJWT" {
					scores[i] = 0.92
				}
			}
			return scores
		})

		hits := idx.SearchHybrid("authenticate user session", 3, mock, 0)
		if len(hits) != 1 || hits[0].Name != "VerifyJWT" {
			t.Fatalf("expected semantic hit VerifyJWT, got %+v", hits)
		}
		wantScore := 1.0 / (DefaultRRFK + 1.0)
		if math.Abs(hits[0].Score-wantScore) > 1e-12 {
			t.Fatalf("default rrfK score = %.12f, want %.12f", hits[0].Score, wantScore)
		}
	})

	t.Run("nil extra scorer delegates to BM25", func(t *testing.T) {
		bm25Hits := idx.Search("HTTPServer", 3)
		hybridHits := idx.SearchHybrid("HTTPServer", 3, nil, 60)
		if !reflect.DeepEqual(bm25Hits, hybridHits) {
			t.Fatalf("SearchHybrid with nil Scorer = %+v, want %+v", hybridHits, bm25Hits)
		}
	})

	t.Run("adversarial scorer outputs handled safely", func(t *testing.T) {
		badScorer := ScorerFunc(func(_ string, _ []Document) []float64 {
			return []float64{math.NaN(), math.Inf(1), -5.0}
		})
		hits := idx.SearchHybrid("VerifyJWT", 5, badScorer, 60)
		if len(hits) != 1 || hits[0].Name != "VerifyJWT" {
			t.Fatalf("expected BM25 result despite NaN/Inf/short extra scores, got %+v", hits)
		}
	})
}

func TestEdgeCasesAndConcurrentReads(t *testing.T) {
	t.Parallel()
	var nilIdx *Index
	if nilIdx.Len() != 0 || len(nilIdx.Search("foo", 5)) != 0 || len(nilIdx.SearchHybrid("foo", 5, nil, 60)) != 0 {
		t.Fatalf("nil index should return empty results")
	}

	emptyIdx := Build(nil)
	if emptyIdx.Len() != 0 || len(emptyIdx.Search("foo", 5)) != 0 {
		t.Fatalf("empty index should return empty results")
	}

	idx := Build(sampleDocs())
	if len(idx.Search("", 5)) != 0 || len(idx.Search("   ", 5)) != 0 || len(idx.Search("HTTPServer", 0)) != 0 {
		t.Fatalf("empty query or topK=0 should return empty slice")
	}

	// Verify concurrent reads under -race.
	mock := ScorerFunc(func(_ string, d []Document) []float64 {
		out := make([]float64, len(d))
		for i := range d {
			out[i] = float64(len(d) - i)
		}
		return out
	})

	var wg sync.WaitGroup
	for g := range 16 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for range 50 {
				if worker%2 == 0 {
					hits := idx.Search("HTTPServer", 3)
					if len(hits) == 0 || hits[0].Name != "HTTPServer" {
						t.Errorf("concurrent Search returned unexpected hits: %+v", hits)
						return
					}
				} else {
					hits := idx.SearchHybrid("server", 3, mock, 60)
					if len(hits) == 0 {
						t.Errorf("concurrent SearchHybrid returned empty hits")
						return
					}
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestNilScorerFuncAndSearchWithTotal(t *testing.T) {
	t.Parallel()

	var nilScorer ScorerFunc
	if got := nilScorer.Score("HTTPServer", sampleDocs()); got != nil {
		t.Fatalf("ScorerFunc(nil).Score() = %v, want nil", got)
	}

	idx := Build(sampleDocs())

	// Passing typed-nil ScorerFunc(nil) as Scorer must not panic and should preserve BM25 hits.
	hits, total := idx.SearchHybridWithTotal("HTTPServer", 2, nilScorer, 60)
	if len(hits) != 2 || total != 3 {
		t.Fatalf("SearchHybridWithTotal(nilScorer, topK=2) = (len=%d, total=%d), want (2, 3)", len(hits), total)
	}
	if hits[0].Name != "HTTPServer" {
		t.Fatalf("top hit = %q, want HTTPServer", hits[0].Name)
	}

	// SearchWithTotal reports full match count even when topK truncates results.
	bm25Hits, bm25Total := idx.SearchWithTotal("HTTPServer", 1)
	if len(bm25Hits) != 1 || bm25Total != 3 || bm25Hits[0].Name != "HTTPServer" {
		t.Fatalf("SearchWithTotal(HTTPServer, 1) = (%+v, %d), want 1 hit and total=3", bm25Hits, bm25Total)
	}

	// Verify doc.Text starting with doc.Symbol.Name produces identical scores to separate tokenization.
	customDocs := []Document{
		{
			ID:     "1",
			Symbol: engine.SymbolHit{Name: "HTTPServer", Kind: "struct", File: "a.go", Line: 1},
			Text:   "HTTPServer handles requests",
		},
		{
			ID:     "2",
			Symbol: engine.SymbolHit{Name: "HTTPServer", Kind: "struct", File: "b.go", Line: 2},
			Text:   "handles HTTPServer requests",
		},
	}
	customIdx := Build(customDocs)
	customHits := customIdx.Search("HTTPServer", 2)
	if len(customHits) != 2 {
		t.Fatalf("expected 2 custom hits, got %+v", customHits)
	}
	if math.Abs(customHits[0].Score-customHits[1].Score) > 1e-12 {
		t.Fatalf("prefix name optimization altered BM25 score: %f vs %f", customHits[0].Score, customHits[1].Score)
	}
}

func FuzzSplitIdentifiers(f *testing.F) {
	f.Add("")
	f.Add("HTTPServer")
	f.Add("XMLHttpRequest")
	f.Add("parseHTTP2Request")
	f.Add("parse_HTTPServer")
	f.Add("kebab-case-flag")
	f.Add("__init__")
	f.Add("foo__bar--baz")
	f.Add("internal/net/v2.ClientPool")
	f.Add("caféServer_über2")
	f.Add("   --- ... / () ")

	f.Fuzz(func(t *testing.T, text string) {
		if len(text) > 4096 {
			return
		}
		got := SplitIdentifiers(text)
		for _, tok := range got {
			if tok == "" {
				t.Fatalf("SplitIdentifiers(%q) produced empty token in %v", text, got)
			}
			if tok != strings.ToLower(tok) {
				t.Fatalf("SplitIdentifiers(%q) produced non-lowercase token %q", text, tok)
			}
		}

		// Verify ASCII fast path matches Unicode rune path identically for pure ASCII inputs.
		isASCII := true
		for i := 0; i < len(text); i++ {
			if text[i] >= utf8.RuneSelf {
				isASCII = false
				break
			}
		}
		if isASCII {
			want := appendSplitIdentifiersUnicode(make([]string, 0, 16), text)
			if len(want) == 0 {
				want = []string{}
			}
			if !slices.Equal(got, want) {
				t.Fatalf("ASCII fast path mismatch for %q:\n got=%v\nwant=%v", text, got, want)
			}
		}
	})
}

func BenchmarkSearch(b *testing.B) {
	const numDocs = 2000
	docs := make([]Document, numDocs)
	for i := range numDocs {
		sym := engine.SymbolHit{
			Name:      fmt.Sprintf("HTTPWorkerHandler%04d", i),
			Kind:      "function",
			Container: fmt.Sprintf("pkg%02d", i%32),
			File:      fmt.Sprintf("internal/pkg%02d/handler_%04d.go", i%32, i),
			Line:      10 + i%200,
			Detail:    fmt.Sprintf("func HTTPWorkerHandler%04d(ctx context.Context, req *Request) error", i),
		}
		docs[i] = Document{
			ID:     sym.File + ":" + sym.Name,
			Symbol: sym,
			Text:   FormatSymbolText(sym),
		}
	}
	idx := Build(docs)

	b.Run("Build", func(b *testing.B) {
		for b.Loop() {
			_ = Build(docs)
		}
	})

	b.Run("Search", func(b *testing.B) {
		for b.Loop() {
			_ = idx.Search("http worker handler 0042", 20)
		}
	})

	b.Run("SplitIdentifiers", func(b *testing.B) {
		const sample = "internal/net/v2.ClientPool parse_HTTP2ServerRequest kebab-case-flag"
		for b.Loop() {
			_ = SplitIdentifiers(sample)
		}
	})
}
