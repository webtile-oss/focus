// Command direct runs an ONNX embedding model through one GoMLX compute backend, without hugot's
// pipeline. Workloads, timing and statistics follow ../main.go.
package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gomlx/compute"
	_ "github.com/gomlx/compute/gobackend"
	_ "github.com/gomlx/go-darwinml/compute/mlx"
	_ "github.com/gomlx/go-darwinml/compute/mps"
	"github.com/gomlx/go-huggingface/tokenizers/api"
	"github.com/gomlx/go-huggingface/tokenizers/hftokenizer"
	"github.com/gomlx/gomlx/core/graph"
	"github.com/gomlx/gomlx/core/tensors"
	mlmodel "github.com/gomlx/gomlx/ml/model"
	"github.com/gomlx/onnx-gomlx/onnx"
	"github.com/gomlx/onnx-gomlx/onnx/parser"
)

type config struct {
	backend      string
	modelDir     string
	onnx         string
	label        string
	workloadPath string
	outPath      string
	dumpPath     string
	dumpTokens   string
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
	Backend         string                   `json:"backend"`
	ModelDir        string                   `json:"model_dir"`
	Onnx            string                   `json:"onnx"`
	GOMAXPROCS      int                      `json:"gomaxprocs"`
	NumCPU          int                      `json:"numcpu"`
	BuildSettings   map[string]string        `json:"build_settings"`
	GoVersion       string                   `json:"go_version"`
	LoadMS          float64                  `json:"load_ms"`
	RSSAfterLoadKiB int64                    `json:"rss_after_load_kib"`
	SeqBuckets      []int                    `json:"seq_buckets"`
	BatchBuckets    []int                    `json:"batch_buckets"`
	Workloads       map[string]workloadStats `json:"workloads"`
	RSSEndKiB       int64                    `json:"rss_end_kib"`
	MaxRSSBytes     int64                    `json:"maxrss_bytes"`
	EmbeddingDim    int                      `json:"embedding_dim"`
	CompileNote     string                   `json:"compile_note"`
	Error           *string                  `json:"error"`
}

type embedFunc func([]string) ([][]float32, error)

// sink keeps the rerank similarities reachable so the cosine loop is not optimized away.
var sink []float64

const (
	// maxTokens truncates each encoded text, special tokens included.
	maxTokens = 512
	// graphCacheSize holds one compiled graph per (sequence bucket, batch bucket) pair: 6 x 2.
	graphCacheSize = 12
)

var (
	sequenceBuckets = []int{16, 32, 64, 128, 256, 512}
	batchBuckets    = []int{1, 32}
	// warningPattern selects captured library output lines; they become compile_note.
	warningPattern = regexp.MustCompile(`(?i)warn`)
)

func main() {
	var cfg config
	flag.StringVar(&cfg.backend, "backend", "", "compute backend: go, mps, mlx or mlx:dynamic")
	flag.StringVar(&cfg.modelDir, "model-dir", "", "model directory")
	flag.StringVar(&cfg.onnx, "onnx", "", "ONNX file name inside the model directory")
	flag.StringVar(&cfg.label, "label", "", "run label")
	flag.StringVar(&cfg.workloadPath, "workload", "", "workload JSON path")
	flag.StringVar(&cfg.outPath, "out", "", "JSONL path, appended to")
	flag.IntVar(&cfg.rounds, "rounds", 10, "timed rounds")
	flag.IntVar(&cfg.warmup, "warmup", 2, "untimed warmup rounds")
	flag.StringVar(&cfg.dumpPath, "dump-vectors", "", "optional JSON path for the 16 dumped vectors")
	flag.StringVar(&cfg.dumpTokens, "dump-tokens", "", "optional JSON path: write the 16 dumped texts' token ids and exit without loading a backend")
	flag.Parse()
	if cfg.modelDir == "" || cfg.onnx == "" || cfg.label == "" || cfg.workloadPath == "" || cfg.outPath == "" {
		log.Fatal("-model-dir, -onnx, -label, -workload and -out are required")
	}
	if cfg.dumpTokens != "" {
		if err := dumpTokens(cfg); err != nil {
			log.Fatal(err)
		}
		return
	}
	if cfg.backend == "" {
		log.Fatal("-backend is required")
	}

	rec := &runRecord{
		Label:        cfg.label,
		Backend:      cfg.backend,
		ModelDir:     cfg.modelDir,
		Onnx:         cfg.onnx,
		GOMAXPROCS:   runtime.GOMAXPROCS(0),
		NumCPU:       runtime.NumCPU(),
		GoVersion:    runtime.Version(),
		SeqBuckets:   sequenceBuckets,
		BatchBuckets: batchBuckets,
		Workloads:    map[string]workloadStats{},
	}
	stopCapture, err := startWarningCapture()
	if err != nil {
		log.Fatalf("start warning capture: %v", err)
	}
	err = run(rec, cfg)
	rec.CompileNote = stopCapture()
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
	m, err := newEmbedder(cfg)
	if err != nil {
		return fmt.Errorf("new embedder: %w", err)
	}
	defer m.close()
	rec.LoadMS = msSince(t0)

	if rec.RSSAfterLoadKiB, err = rssKiB(); err != nil {
		return fmt.Errorf("rss after load: %w", err)
	}

	embed := m.embed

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
	return nil
}

// embedder runs one ONNX embedding model on one GoMLX backend at fixed shape buckets.
type embedder struct {
	parsed    onnx.Model
	store     *mlmodel.Store
	backend   compute.Backend
	exec      *mlmodel.Exec
	tokenizer *hftokenizer.Tokenizer
	padID     int
	meanPool  bool
}

func newEmbedder(cfg config) (*embedder, error) {
	switch cfg.backend {
	case "go", "mps", "mlx", "mlx:dynamic":
	default:
		return nil, fmt.Errorf("unknown backend %q", cfg.backend)
	}
	tk, err := loadTokenizer(cfg.modelDir)
	if err != nil {
		return nil, err
	}
	padID, err := tk.SpecialTokenID(api.TokPad)
	if err != nil {
		return nil, fmt.Errorf("pad token: %w", err)
	}

	parsed, err := parser.ParseFile(filepath.Join(cfg.modelDir, cfg.onnx))
	if err != nil {
		return nil, fmt.Errorf("parse onnx: %w", err)
	}
	parsed = parsed.WithBaseDir(cfg.modelDir)
	outputName, err := embeddingOutput(parsed)
	if err != nil {
		return nil, err
	}

	store := mlmodel.NewStore()
	if err := parsed.VariablesToScope(store.RootScope()); err != nil {
		return nil, fmt.Errorf("variables to scope: %w", err)
	}
	backend, err := compute.NewWithConfig(cfg.backend)
	if err != nil {
		return nil, fmt.Errorf("new backend %q: %w", cfg.backend, err)
	}
	callFunc := func(scope *mlmodel.Scope, inputs []*graph.Node) []*graph.Node {
		return parsed.CallGraph(scope, inputs[0].Graph(), map[string]*graph.Node{
			"input_ids":      inputs[0],
			"attention_mask": inputs[1],
		}, outputName)
	}
	exec, err := mlmodel.NewExec(backend, store, callFunc)
	if err != nil {
		return nil, fmt.Errorf("new exec: %w", err)
	}
	exec.SetMaxCache(graphCacheSize)

	return &embedder{
		parsed:    parsed,
		store:     store,
		backend:   backend,
		exec:      exec,
		tokenizer: tk,
		padID:     padID,
		// Granite is mean-pooled on the host; ettin-32m-body is latency-only and keeps the output as returned.
		meanPool: strings.HasPrefix(filepath.Base(cfg.modelDir), "granite"),
	}, nil
}

// embeddingOutput returns last_hidden_state, or the model's only output when it has another name.
func embeddingOutput(model onnx.Model) (string, error) {
	names, _ := model.Outputs()
	if slices.Contains(names, "last_hidden_state") {
		return "last_hidden_state", nil
	}
	if len(names) == 1 {
		return names[0], nil
	}
	return "", fmt.Errorf("no last_hidden_state output among %v", names)
}

func (m *embedder) close() {
	m.exec.Finalize()
	m.store.Finalize()
	m.backend.Finalize()
	_ = m.parsed.Close()
}

// embed pads texts to one (batch bucket, sequence bucket) shape and returns one vector per text.
func (m *embedder) embed(texts []string) ([][]float32, error) {
	seqs := make([][]int, len(texts))
	longest := 0
	for i, text := range texts {
		seqs[i] = encodeText(m.tokenizer, text)
		if len(seqs[i]) == 0 {
			return nil, fmt.Errorf("text %d encoded to no tokens", i)
		}
		longest = max(longest, len(seqs[i]))
	}
	seqLen, err := shapeBucket(longest, sequenceBuckets)
	if err != nil {
		return nil, err
	}
	batchLen, err := shapeBucket(len(texts), batchBuckets)
	if err != nil {
		return nil, err
	}

	ids := make([]int64, batchLen*seqLen)
	mask := make([]int64, batchLen*seqLen)
	for i := range ids {
		ids[i] = int64(m.padID)
	}
	for i, seq := range seqs {
		for j, id := range seq {
			ids[i*seqLen+j] = int64(id)
			mask[i*seqLen+j] = 1
		}
	}
	inputIDs := tensors.FromFlatDataAndDimensions(ids, batchLen, seqLen)
	attentionMask := tensors.FromFlatDataAndDimensions(mask, batchLen, seqLen)
	outputs, err := m.exec.Exec(inputIDs, attentionMask)
	if err != nil {
		return nil, err
	}
	if err := inputIDs.FinalizeAll(); err != nil {
		return nil, err
	}
	if err := attentionMask.FinalizeAll(); err != nil {
		return nil, err
	}
	if len(outputs) != 1 {
		return nil, fmt.Errorf("got %d outputs, want 1", len(outputs))
	}
	hidden := outputs[0]
	hidden.MaterializeLocal()
	if err := hidden.InvalidateOnDevice(); err != nil {
		return nil, err
	}
	dims := hidden.Shape().Dimensions
	if len(dims) != 3 || dims[0] != batchLen || dims[1] != seqLen {
		return nil, fmt.Errorf("output shape %v, want [%d %d width]", dims, batchLen, seqLen)
	}
	width := dims[2]
	var flat []float32
	if err := tensors.ConstFlatData(hidden, func(data []float32) { flat = slices.Clone(data) }); err != nil {
		return nil, err
	}
	if err := hidden.FinalizeAll(); err != nil {
		return nil, err
	}

	vectors := make([][]float32, len(texts))
	for i, seq := range seqs {
		row := flat[i*seqLen*width : (i+1)*seqLen*width]
		if !m.meanPool {
			vectors[i] = slices.Clone(row[:width])
			continue
		}
		sums := make([]float64, width)
		for j := range seq {
			for k, v := range row[j*width : (j+1)*width] {
				sums[k] += float64(v)
			}
		}
		vectors[i] = make([]float32, width)
		for k := range sums {
			vectors[i][k] = float32(sums[k] / float64(len(seq)))
		}
	}
	return vectors, nil
}

func loadTokenizer(modelDir string) (*hftokenizer.Tokenizer, error) {
	content, err := os.ReadFile(filepath.Join(modelDir, "tokenizer.json"))
	if err != nil {
		return nil, fmt.Errorf("read tokenizer.json: %w", err)
	}
	tk, err := hftokenizer.NewFromContent(nil, content)
	if err != nil {
		return nil, fmt.Errorf("new tokenizer: %w", err)
	}
	if err := tk.With(api.EncodeOptions{AddSpecialTokens: true, MaxLen: maxTokens}); err != nil {
		return nil, fmt.Errorf("tokenizer options: %w", err)
	}
	return tk, nil
}

// encodeText returns the token ids with special tokens, truncated to maxTokens.
func encodeText(tk *hftokenizer.Tokenizer, text string) []int {
	ids := tk.EncodeWithAnnotations(text).IDs
	return ids[:min(len(ids), maxTokens)]
}

// shapeBucket returns the smallest bucket that holds n.
func shapeBucket(n int, buckets []int) (int, error) {
	for _, b := range buckets {
		if n <= b {
			return b, nil
		}
	}
	return 0, fmt.Errorf("length %d exceeds the largest bucket %d", n, buckets[len(buckets)-1])
}

func dumpTokens(cfg config) error {
	wl, err := loadWorkload(cfg.workloadPath)
	if err != nil {
		return err
	}
	tk, err := loadTokenizer(cfg.modelDir)
	if err != nil {
		return err
	}
	texts := dumpTexts(wl)
	tokenIDs := make([][]int, len(texts))
	for i, text := range texts {
		tokenIDs[i] = encodeText(tk, text)
	}
	return writeJSON(cfg.dumpTokens, map[string]any{"texts": texts, "token_ids": tokenIDs})
}

// dumpTexts returns the 16 texts of the vector dump: 8 queries, then the first 8 symbols.
func dumpTexts(wl workloadFile) []string {
	return slices.Concat(wl.Queries, wl.Symbols[:8])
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
	texts := dumpTexts(wl)
	vectors := make([][]float32, 0, len(texts))
	for _, text := range texts {
		vecs, err := embed([]string{text})
		if err != nil {
			return err
		}
		vectors = append(vectors, vecs[0])
	}
	return writeJSON(path, map[string]any{"texts": texts, "vectors": vectors})
}

func writeJSON(path string, v any) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(f)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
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

// warningLines collects the captured output lines that match warningPattern.
type warningLines struct {
	mu    sync.Mutex
	lines []string
	wg    sync.WaitGroup
}

// tee copies r to the original descriptor dst line by line and records the warning lines.
func (c *warningLines) tee(r *os.File, dst int) {
	defer c.wg.Done()
	reader := bufio.NewReader(r)
	for {
		line, err := reader.ReadString('\n')
		if line != "" {
			_, _ = syscall.Write(dst, []byte(line))
			if warningPattern.MatchString(line) {
				c.mu.Lock()
				c.lines = append(c.lines, strings.TrimRight(line, "\r\n"))
				c.mu.Unlock()
			}
		}
		if err != nil {
			return
		}
	}
}

// startWarningCapture routes file descriptors 1 and 2 through pipes at the descriptor level, so output
// from the C and C++ libraries is seen too. The returned stop function restores both descriptors and
// returns the warning lines joined by newlines.
func startWarningCapture() (func() string, error) {
	savedOut, err := syscall.Dup(1)
	if err != nil {
		return nil, err
	}
	savedErr, err := syscall.Dup(2)
	if err != nil {
		return nil, err
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	if err := syscall.Dup2(int(outW.Fd()), 1); err != nil {
		return nil, err
	}
	if err := syscall.Dup2(int(errW.Fd()), 2); err != nil {
		return nil, err
	}
	c := &warningLines{}
	c.wg.Add(2)
	go c.tee(outR, savedOut)
	go c.tee(errR, savedErr)
	return func() string {
		_ = syscall.Dup2(savedOut, 1)
		_ = syscall.Dup2(savedErr, 2)
		_ = outW.Close()
		_ = errW.Close()
		c.wg.Wait()
		_ = outR.Close()
		_ = errR.Close()
		_ = syscall.Close(savedOut)
		_ = syscall.Close(savedErr)
		return strings.Join(c.lines, "\n")
	}, nil
}
