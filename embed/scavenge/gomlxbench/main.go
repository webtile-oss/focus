package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"math"
	"os"
	"os/exec"
	"runtime"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/knights-analytics/hugot"
)

type config struct {
	modelDir     string
	onnx         string
	label        string
	workloadPath string
	outPath      string
	dumpPath     string
	rounds       int
	warmup       int
}

type workloadFile struct {
	Queries     []string `json:"queries"`
	Errors      []string `json:"errors"`
	Symbols     []string `json:"symbols"`
	Snippets    []string `json:"snippets"`
	SearchQuery string   `json:"search_query"`
}

type workloadStats struct {
	FirstMS  float64 `json:"first_ms"`
	N        int     `json:"n"`
	P50MS    float64 `json:"p50_ms"`
	P95MS    float64 `json:"p95_ms"`
	MeanMS   float64 `json:"mean_ms"`
	MinMS    float64 `json:"min_ms"`
	MaxMS    float64 `json:"max_ms"`
	DocsPerS float64 `json:"docs_per_s,omitempty"`
}

type runRecord struct {
	Label           string                   `json:"label"`
	ModelDir        string                   `json:"model_dir"`
	Onnx            string                   `json:"onnx"`
	GOMAXPROCS      int                      `json:"gomaxprocs"`
	NumCPU          int                      `json:"numcpu"`
	BuildSettings   map[string]string        `json:"build_settings"`
	GoVersion       string                   `json:"go_version"`
	LoadMS          float64                  `json:"load_ms"`
	RSSAfterLoadKiB int64                    `json:"rss_after_load_kib"`
	Workloads       map[string]workloadStats `json:"workloads"`
	RSSEndKiB       int64                    `json:"rss_end_kib"`
	MaxRSSBytes     int64                    `json:"maxrss_bytes"`
	EmbeddingDim    int                      `json:"embedding_dim"`
	Error           *string                  `json:"error"`
}

type embedFunc func([]string) ([][]float32, error)

// sink keeps the rerank similarities reachable so the cosine loop is not optimized away.
var sink []float64

func main() {
	var cfg config
	flag.StringVar(&cfg.modelDir, "model-dir", "", "model directory")
	flag.StringVar(&cfg.onnx, "onnx", "", "ONNX file name inside the model directory")
	flag.StringVar(&cfg.label, "label", "", "pipeline name and run label")
	flag.StringVar(&cfg.workloadPath, "workload", "", "workload JSON path")
	flag.StringVar(&cfg.outPath, "out", "", "JSONL path, appended to")
	flag.IntVar(&cfg.rounds, "rounds", 50, "timed rounds")
	flag.IntVar(&cfg.warmup, "warmup", 5, "untimed warmup rounds")
	flag.StringVar(&cfg.dumpPath, "dump-vectors", "", "optional JSON path for the 16 dumped vectors")
	flag.Parse()
	if cfg.modelDir == "" || cfg.onnx == "" || cfg.label == "" || cfg.workloadPath == "" || cfg.outPath == "" {
		log.Fatal("-model-dir, -onnx, -label, -workload and -out are required")
	}

	rec := &runRecord{
		Label:      cfg.label,
		ModelDir:   cfg.modelDir,
		Onnx:       cfg.onnx,
		GOMAXPROCS: runtime.GOMAXPROCS(0),
		NumCPU:     runtime.NumCPU(),
		GoVersion:  runtime.Version(),
		Workloads:  map[string]workloadStats{},
	}
	err := run(rec, cfg)
	if err != nil {
		msg := err.Error()
		rec.Error = &msg
	}
	if werr := appendRecord(cfg.outPath, rec); werr != nil {
		log.Fatalf("write record: %v", werr)
	}
	if err != nil {
		log.Fatal(err)
	}
}

func run(rec *runRecord, cfg config) error {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return errors.New("debug.ReadBuildInfo: no build info")
	}
	rec.BuildSettings = map[string]string{}
	for _, s := range bi.Settings {
		rec.BuildSettings[s.Key] = s.Value
	}

	wl, err := loadWorkload(cfg.workloadPath)
	if err != nil {
		return err
	}

	t0 := time.Now()
	ctx := context.Background()
	session, err := hugot.NewGoSession(ctx)
	if err != nil {
		return fmt.Errorf("new go session: %w", err)
	}
	pipeline, err := session.NewPipeline(hugot.FeatureExtractionConfig{
		ModelPath:    cfg.modelDir,
		Name:         cfg.label,
		OnnxFilename: cfg.onnx,
	})
	if err != nil {
		return fmt.Errorf("new feature extraction pipeline: %w", err)
	}
	rec.LoadMS = msSince(t0)

	if rec.RSSAfterLoadKiB, err = rssKiB(); err != nil {
		return fmt.Errorf("rss after load: %w", err)
	}

	embed := func(texts []string) ([][]float32, error) {
		out, err := pipeline.RunPipeline(ctx, texts)
		if err != nil {
			return nil, err
		}
		return out.Embeddings, nil
	}

	queryFirst := func() (float64, error) {
		vecs, ms, err := timed(embed, wl.Queries[:1])
		if err != nil {
			return 0, err
		}
		rec.EmbeddingDim = len(vecs[0])
		return ms, nil
	}
	if err := measure(rec, "queries", queryFirst, perTextRound(embed, wl.Queries), cfg); err != nil {
		return err
	}

	errorFirst := func() (float64, error) {
		_, ms, err := timed(embed, wl.Errors[:1])
		return ms, err
	}
	if err := measure(rec, "errors", errorFirst, perTextRound(embed, wl.Errors), cfg); err != nil {
		return err
	}

	symbolFirst := func() (float64, error) {
		_, ms, err := timed(embed, wl.Symbols)
		return ms, err
	}
	symbolRound := func() ([]float64, error) {
		_, ms, err := timed(embed, wl.Symbols)
		return []float64{ms}, err
	}
	if err := measure(rec, "symbols", symbolFirst, symbolRound, cfg); err != nil {
		return err
	}
	symbols := rec.Workloads["symbols"]
	symbols.DocsPerS = float64(len(wl.Symbols)) / (symbols.P50MS / 1000)
	rec.Workloads["symbols"] = symbols

	rerankFirst := func() (float64, error) {
		_, ms, err := timed(embed, []string{wl.SearchQuery})
		return ms, err
	}
	rerankRound := func() ([]float64, error) {
		start := time.Now()
		qv, err := embed([]string{wl.SearchQuery})
		if err != nil {
			return nil, err
		}
		head, err := embed(wl.Snippets[0:30])
		if err != nil {
			return nil, err
		}
		tail, err := embed(wl.Snippets[30:60])
		if err != nil {
			return nil, err
		}
		sims, err := cosines(qv[0], append(head, tail...))
		if err != nil {
			return nil, err
		}
		sink = sims
		return []float64{msSince(start)}, nil
	}
	if err := measure(rec, "rerank", rerankFirst, rerankRound, cfg); err != nil {
		return err
	}

	if rec.RSSEndKiB, err = rssKiB(); err != nil {
		return fmt.Errorf("rss end: %w", err)
	}
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return fmt.Errorf("getrusage: %w", err)
	}
	rec.MaxRSSBytes = int64(ru.Maxrss)

	if cfg.dumpPath != "" {
		if err := dumpVectors(embed, wl, cfg.dumpPath); err != nil {
			return fmt.Errorf("dump vectors: %w", err)
		}
	}

	if err := session.Destroy(); err != nil {
		return fmt.Errorf("destroy session: %w", err)
	}
	return nil
}

func loadWorkload(path string) (workloadFile, error) {
	var wl workloadFile
	data, err := os.ReadFile(path)
	if err != nil {
		return wl, fmt.Errorf("read workload: %w", err)
	}
	if err := json.Unmarshal(data, &wl); err != nil {
		return wl, fmt.Errorf("parse workload: %w", err)
	}
	if len(wl.Queries) != 8 || len(wl.Errors) != 4 || len(wl.Symbols) != 32 || len(wl.Snippets) != 60 {
		return wl, fmt.Errorf("workload sizes queries=%d errors=%d symbols=%d snippets=%d, want 8/4/32/60",
			len(wl.Queries), len(wl.Errors), len(wl.Symbols), len(wl.Snippets))
	}
	return wl, nil
}

func timed(embed embedFunc, texts []string) ([][]float32, float64, error) {
	start := time.Now()
	vecs, err := embed(texts)
	return vecs, msSince(start), err
}

func msSince(start time.Time) float64 {
	return float64(time.Since(start)) / float64(time.Millisecond)
}

// perTextRound runs one pipeline call per text (batch of 1) and returns the per-call milliseconds.
func perTextRound(embed embedFunc, texts []string) func() ([]float64, error) {
	return func() ([]float64, error) {
		ms := make([]float64, 0, len(texts))
		for _, text := range texts {
			_, d, err := timed(embed, []string{text})
			if err != nil {
				return nil, err
			}
			ms = append(ms, d)
		}
		return ms, nil
	}
}

// measure runs first once (recorded as first_ms), then warmup untimed rounds, then rounds timed rounds.
func measure(rec *runRecord, name string, first func() (float64, error), round func() ([]float64, error), cfg config) error {
	firstMS, err := first()
	if err != nil {
		return fmt.Errorf("%s first call: %w", name, err)
	}
	for range cfg.warmup {
		if _, err := round(); err != nil {
			return fmt.Errorf("%s warmup: %w", name, err)
		}
	}
	var samples []float64
	for range cfg.rounds {
		ms, err := round()
		if err != nil {
			return fmt.Errorf("%s round: %w", name, err)
		}
		samples = append(samples, ms...)
	}
	stats, err := summarize(firstMS, samples)
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	rec.Workloads[name] = stats
	return nil
}

func summarize(firstMS float64, samples []float64) (workloadStats, error) {
	if len(samples) == 0 {
		return workloadStats{}, errors.New("no timed samples")
	}
	sorted := slices.Clone(samples)
	sort.Float64s(sorted)
	var sum float64
	for _, v := range sorted {
		sum += v
	}
	return workloadStats{
		FirstMS: firstMS,
		N:       len(sorted),
		P50MS:   nearestRank(sorted, 50),
		P95MS:   nearestRank(sorted, 95),
		MeanMS:  sum / float64(len(sorted)),
		MinMS:   sorted[0],
		MaxMS:   sorted[len(sorted)-1],
	}, nil
}

// nearestRank returns the value at rank ceil(p/100 * n) of the sorted slice (1-based).
func nearestRank(sorted []float64, p float64) float64 {
	rank := int(math.Ceil(p / 100 * float64(len(sorted))))
	if rank < 1 {
		rank = 1
	}
	return sorted[rank-1]
}

func cosines(query []float32, snippets [][]float32) ([]float64, error) {
	sims := make([]float64, len(snippets))
	for i, s := range snippets {
		if len(s) != len(query) {
			return nil, fmt.Errorf("vector length mismatch: query %d, snippet %d has %d", len(query), i, len(s))
		}
		var dot, nq, ns float64
		for j := range query {
			x, y := float64(query[j]), float64(s[j])
			dot += x * y
			nq += x * x
			ns += y * y
		}
		sims[i] = dot / (math.Sqrt(nq) * math.Sqrt(ns))
	}
	return sims, nil
}

func rssKiB() (int64, error) {
	out, err := exec.Command("ps", "-o", "rss=", "-p", strconv.Itoa(os.Getpid())).Output()
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
}

func dumpVectors(embed embedFunc, wl workloadFile, path string) error {
	texts := slices.Concat(wl.Queries, wl.Symbols[:8])
	vectors := make([][]float32, 0, len(texts))
	for _, text := range texts {
		vecs, err := embed([]string{text})
		if err != nil {
			return err
		}
		vectors = append(vectors, vecs[0])
	}
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(f)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(map[string]any{"texts": texts, "vectors": vectors}); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func appendRecord(path string, rec *runRecord) error {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(f)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(rec); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
