# Webtile Scavenge: naming, packaging and pure-Go runtime contract

Status: contract, 2026-12-11. Joxo task 3539c22b. Owner of this file: the orchestrating session. Owner decisions taken
on 2026-12-11 (Salman): one shared sidecar runtime (3.1), the models root under `~/.local/share` on every Unix (3.3),
the Hugging Face namespace `webtile-oss` (1), Apache-2.0 for every size (1.2), and the Raspberry Pi 5 as the slowest
hardware target (4). Everything else in sections 1 to 3 was chosen by the orchestrator under the owner's delegation and
says why. Section 4 holds measured numbers from this repository's harness (`gomlxbench/`), with workload and method.

Webtile Scavenge is the code embedding model trained in `embed/` (runs 1 and 2, see `PLAN.md` and `BUILD2.md`). Today it
serves one consumer, the opt-in `symsearch.Scorer` of Webtile Focus. This contract fixes how the model is named, shipped,
stored on disk and run, so that Webtile Track and Webtile Search can consume the same weights later without breaking any
product's standalone guarantee. Whether they should is the subject of `STUDY.md`; how to measure it is `BENCHES.md`.

## 0. Run 3 model (follows `embed/PLAN-RUN3.md`)

Added 2026-12-11 at the owner's request. `embed/PLAN-RUN3.md` is the source of truth for the model; where this contract
disagrees with it, the plan wins and this section says what changes. Sections 1 to 4 below were written for the run 2
candidates (48M and 32M) and their measurements stay valid for those models only.

**What stays.** The naming rule (1), the versioning rule and `vector_space_id` (1.1), the single-file ONNX layout and
its rules (2.1), the manifest as the runtime's only source of model facts (2.2), the shared `webtile-scavenge` sidecar,
its API and socket (3.1), off by default and never blocking (3.2), the shared models root and download-once layout
(3.3), and the token-id parity requirement (4.4 item 5). These do not depend on the model's size.

**What changes for the run 3 model:**

| Item | Run 2 value in this contract | Run 3 value (source: `PLAN-RUN3.md` section 2) |
| --- | --- | --- |
| Base model | granite-small-r2 or ettin-encoder-32m | `google/embeddinggemma-2`, text backbone only, pinned revision `f9972ac2` |
| Parameters and slug | 47,662,464, `webtile-scavenge-48m` | 271.0M measured, so `webtile-scavenge-271m`; about 170M (`webtile-scavenge-170m`, estimate) only if the T8 vocabulary-trimming gate passes. The slug follows the shipped model's measured count. |
| Architecture | ModernBERT encoder, 12 or 22 layers | Gemma-family, 24 layers, hidden size 512, every sixth layer full attention and the rest a 512-token sliding window, 262,144-token vocabulary (49.5% of the weights) |
| Pooling and output | CLS pooling (granite), 384 dims | Mean pooling, then the model's 512-to-768 projection, inside the graph (rule 2.1.1); 768 dims |
| `dims` (Matryoshka) | 384, 256, 128, 64 | 768, 512, 256, 128 (the levels the plan trains) |
| `max_tokens` | query 128, document 384 | query 512; document 1,024 to 2,048, fixed by the T8 throughput test |
| `prefixes` | empty | Per-task query instructions, declared in the model metadata; documents get none. Which instruction each product sends (Focus symbol search, Track errors, Search results) is **open** and is fixed in the run 3 model card before any product turns the model on. |
| Precision | fp32; int8 not published | bf16 or fp32 only: the base model's card forbids fp16. The sidecar runs fp32 on CPU; no int8 until measured (4.4 item 2) |
| Download size | "50 to 200 MB" (3.3) | about 1.08 GB for fp32 at 271M parameters, or about 0.68 GB at 170M (4 bytes per parameter; estimate, not a measured file) |
| Licence | Apache-2.0 (1.2) | Training may proceed; **publishing** a model derived from embeddinggemma-2 waits for owner decision E-2 (the Gemma 4 licence page, to be read in full). No licence is claimed until then. |
| Teachers listed on the card | lineage B (1.2) | papr-embed-code-1-4b, optionally F2LLM-v2-4B (weights only), frozen embeddinggemma-2, mxbai-rerank-base-v2 scores (`PLAN-RUN3.md` section 3) |

**Not measured for the run 3 model, and blocking before any product turns it on:**

1. Whether hugot's pure-Go session and onnx-gomlx can run a Gemma-family ONNX export at all, including the
   sliding-window attention. Section 3.4's choice of runtime was made for ModernBERT and is re-checked.
2. CPU latency and memory. The numbers in section 4 are for 48M and 32M models and must not be scaled to 271M.
   Section 4.4's memory finding (about 1.2 GB held for one batch of 32 at granite size) suggests the micro-batch
   measurement matters more here.
3. Token-id parity of the Go tokenizer with the reference tokenizer for the Gemma tokenizer. The whitespace defect in
   4.3 was found on granite's byte-level BPE; the parity test (4.4 item 5, task `1f193a21`) is repeated on the run 3
   tokenizer, and on the trimmed vocabulary if T8 trims it.
4. The 2 GB single-file ONNX limit (2.1 rule 3) holds at about 1.08 GB, but with less room than for the run 2 models.

## 1. Naming

| Item | Rule | Example |
| --- | --- | --- |
| Display name | `Webtile Scavenge <N>M`, where N is the total parameter count in millions (embedding table included), rounded to the nearest integer | Webtile Scavenge 48M |
| Slug (Hugging Face repository, directory, CLI value, manifest `name`) | `webtile-scavenge-<n>m`, lowercase | `webtile-scavenge-48m` |
| Hugging Face namespace | `webtile-oss` (owner decision; the same name as the public GitHub organisation). Not created yet. | `webtile-oss/webtile-scavenge-48m` |
| Version | Semantic version per slug, independent of every product version. See 1.1. | `1.0.0` |
| Full reference | `<slug>@<version>` | `webtile-scavenge-48m@1.0.0` |
| Training run | Recorded in the manifest and the model card, never in the name | `run2-20261210-full` |

The two current candidates map as follows. The size comes from the base model's own parameter count; fine-tuning does not
change it.

| Candidate | Base model (pinned in `models.lock.json`) | Parameters | Slug |
| --- | --- | ---: | --- |
| granite student | `ibm-granite/granite-embedding-small-english-r2` @ `2ab6fa8e` (Apache-2.0) | 47,662,464 | `webtile-scavenge-48m` |
| ettin student | `jhu-clsp/ettin-encoder-32m` (MIT) | about 32.1M | `webtile-scavenge-32m` |

Both rows are run 2 candidates. The run 3 model is `webtile-scavenge-271m` (or `-170m` after vocabulary trimming), see
section 0.

If a later generation produces a different model of the same size, it keeps the slug and takes a new major version. The
slug names a size class, not a base model; the base model is in the manifest.

### 1.1 What a version number means

Products store embeddings in indexes, so the version has to say whether stored vectors are still valid.

- **Major** changes whenever any output vector can change: new weights, a different pooling, a different tokenizer, a
  different maximum sequence length, a different task prefix. A product that sees a new major version must rebuild its
  index.
- **Minor** changes add something without changing any existing output: a new int8 file next to the fp32 file, an added
  Matryoshka dimension, a new calibrated threshold.
- **Patch** changes touch packaging or documentation only: the model card, the notice file, a manifest field that no
  runtime reads.

Every manifest also carries `vector_space_id`: the SHA-256 of the fp32 ONNX file. Products key their stored vectors by
`vector_space_id`, not by version string, so a mistaken version bump can never mix vector spaces. The int8 file shares
the `vector_space_id` of its fp32 parent only if its measured cosine to the fp32 output is at least 0.99 on the parity set
(section 4.3); otherwise it is published as its own major version.

### 1.2 Licence and attribution

- `webtile-scavenge-48m` is released under Apache-2.0, as its base model requires; the IBM notice is kept.
- `webtile-scavenge-32m` is released under Apache-2.0 as well (its MIT base permits this), so the family has one licence
  (owner decision, 2026-12-11).
- The model card lists every training source with its licence and commit: CornStack (Apache-2.0), the mined issue-to-symbol
  pairs, and the teacher models (owner decision of 2026-12-09, Option B, risk documented in `PLAN.md` revision 6).
- Per owner decision D2 of 2026-12-10, the card carries the attribution list of the 15 MPL-2.0 repositories (repository
  and pinned commit), in `ATTRIBUTION.md` inside the model repository. Raw `train.parquet` stays private.
- The products stay MIT. They never embed the weights; they download them on request (section 2).

## 2. Artifacts

### 2.1 Layout of one published version

```
webtile-scavenge-48m/                 # Hugging Face repository, one git tag per version (v1.0.0)
  manifest.json                       # read by the Go runtime; schema in 2.2
  tokenizer.json                      # Hugging Face tokenizers format (byte-level BPE for ModernBERT)
  config.json                         # transformers config of the encoder
  onnx/model.onnx                     # fp32, single file, no external data
  onnx/model_int8.onnx                # dynamic int8; not published in version 1 (section 4.4, item 2)
  model.safetensors                   # canonical weights for Python users; never read by the Go runtime
  modules.json, sentence_bert_config.json, 1_Pooling/config.json   # sentence-transformers loading
  README.md                           # model card
  ATTRIBUTION.md, NOTICE, LICENSE
```

Rules for the ONNX files:

1. The graph ends with the model's own pooling and L2 normalisation, and exposes one rank-2 output named
   `sentence_embedding` (`[batch, dim]`). Reason: granite-small-r2 pools on the CLS token
   (`1_Pooling/config.json`: `pooling_mode_cls_token: true`), while hugot's feature-extraction pipeline mean-pools any
   rank-3 output and passes a rank-2 output through unchanged. Putting pooling inside the graph makes every runtime
   produce the same vector.
2. Inputs are `input_ids` and `attention_mask` (int64). No `token_type_ids`.
3. Each file is a single `.onnx` file without external data. Both models are far below the 2 GB protobuf limit.
4. Opset and exporter version are recorded in the manifest.

Matryoshka truncation (run 2 trains nested dimensions) is done by the runtime: keep the first `d` values and
re-normalise. Allowed values of `d` are listed in the manifest.

### 2.2 `manifest.json`

```json
{
  "schema": 1,
  "name": "webtile-scavenge-48m",
  "display_name": "Webtile Scavenge 48M",
  "version": "1.0.0",
  "vector_space_id": "sha256:<fp32 onnx digest>",
  "base_model": {"repo": "ibm-granite/granite-embedding-small-english-r2", "revision": "2ab6fa8ea2d674564defd37171ae19079b864b33", "license": "apache-2.0"},
  "training_run": "run2-20261210-full",
  "parameters": 47662464,
  "dims": [384, 256, 128, 64],
  "max_tokens": {"query": 128, "document": 384},
  "prefixes": {"query": "", "document": ""},
  "files": {
    "tokenizer.json": {"sha256": "<hex>", "bytes": 0},
    "onnx/model.onnx": {"sha256": "<hex>", "bytes": 0, "precision": "fp32", "opset": 0},
    "onnx/model_int8.onnx": {"sha256": "<hex>", "bytes": 0, "precision": "int8-dynamic", "opset": 0}
  },
  "thresholds": {},
  "license": "apache-2.0"
}
```

- `max_tokens` matches the training lengths of run 2 (query 128, document 384). The runtime truncates to these.
- `prefixes` is empty for run 2 (no task prefixes). A multi-task run 3 that adds prefixes is a new major version.
- `thresholds` holds calibrated cut-offs per consumer, for example `"track_tier3b_cosine"` (see `BENCHES.md` section 1.6).
  Products read thresholds from the manifest; users never tune them.

## 3. Runtime and storage contract

### 3.1 One sidecar runtime, not three embedded runtimes

**Owner decision (2026-12-11):** a fourth small binary, `webtile-scavenge`, is the only Webtile program that links the
inference runtime and loads weights. Focus, Track and Search reach it through a thin client of about 200 lines that uses only the standard
library, the same way they already reach their own daemons.

Why:

- **The standalone promise stays true.** Search's spec forbids bundled neural weights (section 2.2), Track's core is
  zero-inference by contract (section 1.1), and Focus ships "no built-in neural weights in the v0.1 binary". None of the
  three gains a dependency on hugot or GoMLX, and none grows in size.
- **One copy of the model in memory.** With three embedded runtimes, a user with all three products would load the same
  weights up to three times. The measured resident memory of one loaded model is in section 4.
- **It follows the suite's existing pattern:** per-user daemon, `0600` Unix socket in a `0700` directory on Linux and
  macOS, loopback TCP on Windows, 30-minute idle exit, `doctor`, `setup`, `setup --undo`, shared installer.

Rejected alternative: link hugot into each product behind a build tag. It doubles the release matrix and still loads the
model once per product process.

| Item | Value |
| --- | --- |
| Binary and MCP-free daemon | `webtile-scavenge` (no MCP server; it has no agent-facing tools) |
| Socket | `$XDG_RUNTIME_DIR/webtile/scavenge/daemon.sock`, else `<userCacheDir>/webtile/scavenge/daemon.sock` |
| Windows | loopback TCP `127.0.0.1:4246`, Bearer token at `<models root>/../scavenge/token` with mutual HMAC check, the same rule as Track |
| `catalog.json` | new entry `scavenge` on port 4246, marked `kind: "runtime"` so update announcements do not advertise it as a product |
| API | `POST /v1/embed` `{model, version, kind: "query"|"document", texts: [...], dim}` returns `{vector_space_id, dim, vectors}`; `POST /v1/rerank` reserved for a later cross-encoder; `GET /healthz` |
| Limits | at most 64 texts per call; texts truncated to the manifest's `max_tokens` |

### 3.2 When products use it

The rule for every product is the same, and it keeps each product's default behaviour unchanged:

1. **Off by default.** No product downloads a model, starts the sidecar or changes its ranking unless the user turned
   semantic ranking on (`semantic = "on"` in the product's config, or `WEBTILE_<PRODUCT>_SEMANTIC=on`). `setup` may ask
   once, with the download size in the question, following the update-check pattern (ask only when no setting exists).
2. **Never blocking.** If the sidecar is not running, the product starts it in the background and answers the current
   request without it (Focus: BM25 plus LSP; Track: tiers 1 to 4; Search: deterministic RRF). Track's hooks never wait
   for the sidecar.
3. **Typed, honest degradation.** If the model is missing, the version is not one the product accepts, or the sidecar
   fails, the product answers as in step 2 and reports the reason in `doctor` and in a response field
   (`semantic: "unavailable"` with a reason code). It never fails the request because of the model.
4. **Pinned versions.** Each product release embeds the list of `<slug>@<version>` and manifest SHA-256 values it accepts.
   The sidecar serves only versions present on disk with a matching manifest digest.
5. **Index keys.** Stored vectors (Focus symbol index, Track card vectors) are keyed by `vector_space_id` and `dim`, and
   are rebuilt when either changes.

### 3.3 Where weights live

There is no `os.UserDataDir` in Go, and the three products disagree today: Focus and Search use `os.UserConfigDir` and
`os.UserCacheDir` (on macOS `~/Library/Application Support` and `~/Library/Caches`), while Track stores its data under
`$XDG_DATA_HOME`, `%LOCALAPPDATA%`, or `~/.local/share` on every Unix including macOS (`internal/config/config.go`,
`ResolveDataDir`).

**Owner decision (2026-12-11):** the models root follows Track's existing data-directory rule, because Track is the only
product that already has a data directory and weights are data, not cache (an OS cache cleaner must not delete a 50 to
200 MB download that an index depends on). On macOS this is `~/.local/share/webtile/models`, not `~/Library`.

1. `WEBTILE_MODELS_DIR`, if set to an absolute path.
2. Else `$XDG_DATA_HOME/webtile/models`, if `XDG_DATA_HOME` is set to an absolute path.
3. Else on Windows `%LOCALAPPDATA%\webtile\models`.
4. Else `~/.local/share/webtile/models`.

Layout under the root:

```
<root>/webtile-scavenge-48m/1.0.0/            # one directory per version, contents as in 2.1 minus model.safetensors
<root>/webtile-scavenge-48m/1.0.0/users/focus # empty marker files: which products use this version
<root>/.lock                                  # advisory file lock held during download and removal
<root>/.partial-<random>/                     # download staging, same filesystem
```

- **Download once.** Whichever product (or `webtile-scavenge pull`) downloads first takes `<root>/.lock`, downloads into
  a staging directory, verifies every file's SHA-256 against the manifest and the manifest against the product's pinned
  digest, then renames the directory into place. Others wait on the lock and then find the version present.
- **Source.** `https://huggingface.co/webtile-oss/<slug>/resolve/<git tag>/<path>`. Integrity comes from the pinned
  digests, so a mirror (for example a GitHub release asset) is equally safe.
- **Shared removal.** `setup --undo` of a product removes only its own marker. A version directory is deleted only when
  no marker remains. `webtile-scavenge remove <slug>@<version>` does the same check.
- **No symlinks**, so the layout behaves the same on Windows.
- Directories are created `0700`, files `0600`. The models root is never inside a repository.

### 3.4 Runtime library

**Chosen:** `github.com/knights-analytics/hugot` with its pure-Go session (`hugot.NewGoSession`, backed by GoMLX's Go
backend and `onnx-gomlx`), `CGO_ENABLED=0`, on ONNX files laid out as in 2.1. All three are Apache-2.0.

Considered and rejected for now:
- `gomlx/go-huggingface` native transformer loading: it maps BERT and Qwen3 tensor names but not ModernBERT's
  (`Wqkv`, `Wi`, alternating local and global attention), which both candidates use (`audit/REPORT.md`, finding M3).
- XLA or ONNX Runtime backends: both need cgo or a shared library, which breaks the single static binary.

hugot's own README says the Go backend is meant for small models and batches of about 32 inputs. Both candidates are
small, and the sidecar caps calls at 64 texts; section 4 measures whether that is fast enough. The sidecar sets shape
buckets explicitly (hugot's `GoMLXOptions` bucket fields, or GoMLX directly as in `gomlxbench/direct/`), because
hugot's default for the Go backend is no buckets and an unbounded graph cache.

All GoMLX modules (gomlx, compute, compute-onnx, onnx-gomlx, go-huggingface, and go-darwinml if ever used) are pinned
and upgraded together as one set, to the versions the pinned gomlx release requires. They are not released in
lockstep: upgrading go-darwinml alone to v0.1.19 broke the build of gomlx v0.28.39 (section 4.5).

## 4. Measured cost on CPU (pure Go)

All numbers in this section were measured on 2026-12-11 by lane M (brief executed by a Haiku 5.5 worker, analysed by the
orchestrator). Raw records: `results/gomlx-darwin-arm64.jsonl` (per-workload timings),
`results/gomlx-darwin-arm64-time.jsonl` (exit status, wall time, peak memory), `results/parity.json`,
`results/artifacts.json` (model files with SHA-256), `results/binary-sizes.json`, `results/env.json`.

### 4.1 Method

- **Machine:** Apple M4 (4 performance and 6 efficiency cores, FEAT_SME2), 16 GB, macOS 26.5.2, Go 1.27.2.
- **Runtime:** hugot v0.9.0 pure-Go session (gomlx v0.28.39, compute v0.1.33, onnx-gomlx v0.5.36), `CGO_ENABLED=0`,
  `-trimpath -ldflags='-s -w'`. Two builds of the same harness (`gomlxbench/`): standard, and with `GOEXPERIMENT=simd`.
- **Models:**
  - `granite-small-r2`: `onnx-community/granite-embedding-small-english-r2-ONNX` @ `1dc7835b`, the run 2 base (48M).
  - `ettin-32m-body`: the ONNX file of `cross-encoder/ettin-reranker-32m-v1` @ `b33e5ceb`. It is used for timing only:
    it is the ettin-encoder-32m body with a reranking head, the closest available export of the 32M candidate.
  - fp32 and the published dynamic-int8 file of each.
- **Workloads** (`gomlxbench/workload.json`):
  - `queries`: 8 short queries (9 to 14 tokens), one call each.
  - `errors`: 4 error messages, one call each.
  - `symbols`: 32 Focus function texts (path, kind, name, first 600 bytes of source; 29 to 209 tokens in the 8
    counted), one call of 32.
  - `rerank`: one query plus 60 spec paragraphs (title and snippet, at most 400 characters), in two calls of 30, plus 60
    cosines.
- **Rounds:** 2 untimed warm-up rounds, then 10 timed rounds; p50 and p95 by nearest rank. Memory is the resident set
  read with `ps` just after load and at the end, and the peak from `/usr/bin/time -l`. One benchmark process at a time.

### 4.2 Latency and memory (fp32, `GOEXPERIMENT=simd`, `GOMAXPROCS=10` unless stated)

| Model and build | Query p50 / p95 | Error p50 / p95 | 32 symbols p50 | Rerank 60 p50 / p95 | RSS after load | RSS at end |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| granite-small-r2 | 10.0 / 10.8 ms | 9.6 / 22.1 ms | 533 ms (60 per s) | 863 / 911 ms | 249 MB | 2,104 MB |
| granite-small-r2, 4 threads | 10.0 / 10.6 ms | 9.3 / 11.6 ms | 756 ms | 1,105 / 1,120 ms | 248 MB | 1,968 MB |
| granite-small-r2, standard build | 17.9 / 21.0 ms | 48.8 / 93.7 ms | 7,004 ms | 10,676 / 11,023 ms | 248 MB | 1,973 MB |
| granite-small-r2, int8 | 27.4 / 33.5 ms | 82.6 / 161.0 ms | 12,748 ms | 19,227 / 19,385 ms | 116 MB | 2,697 MB |
| ettin-32m-body | 4.1 / 4.3 ms | 4.9 / 7.8 ms | 331 ms (97 per s) | 571 / 589 ms | 430 MB | 1,479 MB |
| ettin-32m-body, 4 threads | 4.1 / 4.3 ms | 4.8 / 7.0 ms | 409 ms | 710 / 719 ms | 429 MB | 1,413 MB |
| ettin-32m-body, int8 | 16.0 / 20.1 ms | 37.3 / 73.3 ms | 6,015 ms | 8,975 / 9,340 ms | 144 MB | 2,112 MB |

Load time was 61 to 109 ms in every run. Binary sizes: harness 19.7 MB (standard) and 22.8 MB (simd), against 10.5 MB
for `webtile-focus` built the same way.

### 4.3 Parity with onnxruntime

The same 16 texts were encoded by the Go runtime and by onnxruntime 1.32.0 (tokenizers 0.23.3) in Python (`gomlxbench/reference.py`), both
mean-pooling `last_hidden_state` (this measures the runtime, not granite's own CLS pooling):

- Go fp32 against onnxruntime fp32: cosine 1.000000 on all 8 queries; 0.9898 to 0.9995 on the 8 code texts (mean over
  all 16: 0.9983).
- **Cause found: the Go tokenizer splits whitespace differently.** Lane M2 compared token ids
  (`results/tokenizer-parity.json`). All 8 queries tokenize identically. All 8 code texts differ, at the first newline
  followed by a tab: `go-huggingface/tokenizers/hftokenizer` (v0.4.40, the tokenizer hugot uses) emits one token (996)
  for `"\n\t"`, while Hugging Face `tokenizers` 0.23.3 emits two (187, 186). The Go side is 1 to 15 tokens shorter per
  text. granite's `tokenizer.json` uses the GPT-2 byte-level pre-tokenizer regex, whose `\s+(?!\S)` branch needs a
  lookahead that Go's `regexp` package does not support; an approximation of that branch is the likely origin, not
  verified in the library's source.
- Go int8 against Go fp32: 0.9916 to 0.9978 (mean 0.9952).

### 4.4 What the measurements fix in this contract

1. **Release builds of `webtile-scavenge` use `GOEXPERIMENT=simd`.** It cut batch encoding by a factor of 13 (symbols
   7,004 to 533 ms; rerank 10,676 to 863 ms) and query latency by 1.8. Because it is a Go experiment, the sidecar's Go
   version is pinned, and `webtile-scavenge doctor` reports a warning when `debug.ReadBuildInfo` does not list
   `GOEXPERIMENT=simd` among the build settings (the harness recorded it there).
2. **Version 1 publishes fp32 only.** In this runtime the dynamic-int8 files were 2.7 to 24 times slower and used more
   memory at the end of the run (2.7 GB against 2.1 GB for granite). `onnx/model_int8.onnx` is not published until a
   runtime with an int8 fast path is measured faster than fp32.
3. **Memory is bounded by the sidecar, not by the library.** Resident memory grew from about 250 MB after load to about
   2 GB by the end of every granite run. Fixed shape buckets alone did not fix it (section 4.5); a Go memory limit
   lowered it to 1.3 GB. The sidecar therefore runs with fixed buckets and `GOMEMLIMIT`, and splits document batches
   into micro-batches (section 4.5). No RAM budget is promised until the micro-batch measurement exists.
4. **Exports must end in the pooled embedding.** The community ONNX export of `ettin-encoder-32m` exposes only the
   masked-language-model head (`logits`, 50,368 values per token). All ten runs with it were stopped by the memory guard
   at 6.0 to 8.6 GB. Section 2.1 rule 1 (one rank-2 `sentence_embedding` output) is therefore a hard requirement, and
   `webtile-scavenge` refuses an ONNX file whose outputs differ from the manifest.
5. **Training and serving must tokenize identically.** The model is trained with Hugging Face `tokenizers` and served
   with the Go tokenizer; on code they disagree at every newline-plus-indent (4.3). Training would then see token
   sequences the product never sends. Before any release, `webtile-scavenge` passes a token-id parity test against the
   reference tokenizer on a fixed set of code and prose texts (all ids equal), and the fix lands in the Go tokenizer
   (upstream in go-huggingface, or a pre-tokenizer in the sidecar that reproduces the reference split). Until then,
   stored vectors (Focus symbols, Track cards) are produced only by the sidecar that also encodes the queries, never
   imported from a Python build.
6. **Against the hardware bar.** On this M4 the Track limit of `STUDY.md` G5 holds with room (query p95 10.8 ms, limit
   50 ms). The Search limit (1 s) holds for 60 results with the 32M body (589 ms p95) and for granite without shape
   buckets (911 ms), but not for granite with the coarse buckets of 4.5 (1,145 ms); a cap of 40 candidates, or finer
   buckets, brings granite under it [A]. The owner's bar is a Raspberry Pi
   5, which has not been measured, so this is not a pass.

### 4.5 Apple GPU backends, shape buckets and memory limits (lane M2)

Method: a second harness (`gomlxbench/direct/`) calls GoMLX directly (onnx-gomlx parse, model store, exec) instead of
through hugot, so that a backend can be chosen. It pads every call to fixed buckets (sequence 16, 32, 64, 128, 256, 512;
batch 1 and 32) and mean-pools on the host. Built with `CGO_ENABLED=1 GOEXPERIMENT=simd` (20.98 MB; it links the Metal
and Foundation frameworks). Same workloads, 10 rounds after 2 warm-up rounds, fp32, `GOMAXPROCS` unset. Versions:
gomlx v0.28.39, compute v0.1.33, go-darwinml v0.1.10 (the version gomlx v0.28.39 requires; `go-darwinml@latest`,
v0.1.19, needs compute v0.1.41 and breaks the build of gomlx v0.28.39), MLX 0.32.5. Raw records:
`results/gpu-darwin-m4.jsonl`, `results/gpu-darwin-m4-time.jsonl`, `results/parity-gpu.json`,
`results/gpu-darwin-m4-memlimit.jsonl`.

**Metal did not run.** Every `mps`, `mlx` and `mlx:dynamic` run failed while compiling the first graph, for both models,
with `ConvertDType: dtype Float64 not supported in "mps" backend` (and the same for `mlx`), raised from onnx-gomlx's
conversion of an ONNX `Range` node. The ONNX graphs build a float64 index range that Apple's GPU frameworks cannot
hold. No Metal number exists; making it run would mean rewriting those nodes in the exported graph or a change in
onnx-gomlx.

**CPU with fixed buckets** (`go` backend, simd):

| Model and setting | Query p50 / p95 | Error p50 / p95 | 32 symbols p50 | Rerank 60 p50 / p95 | RSS after load | RSS at end | Peak |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| granite-small-r2 | 9.7 / 9.9 ms | 8.3 / 15.0 ms | 534 ms | 1,107 / 1,145 ms | 219 MB | 1,772 MB | 1.73 GiB |
| granite-small-r2, `GOMEMLIMIT=1GiB` | 9.6 / 10.0 ms | 8.2 / 15.8 ms | 577 ms | 1,222 / 1,436 ms | 217 MB | 1,286 MB | 1.26 GiB |
| granite-small-r2, `GOMEMLIMIT=600MiB` | 9.7 / 10.0 ms | 8.1 / 15.9 ms | 639 ms | 1,338 / 1,416 ms | 218 MB | 1,295 MB | 1.26 GiB |
| ettin-32m-body | 4.2 / 4.3 ms | 5.3 / 8.6 ms | 306 ms | 631 / 687 ms | 346 MB | 1,497 MB | 1.46 GiB |

Parity of the bucketed Go vectors against onnxruntime: the same as hugot's (min 0.9898, mean 0.9983); padding to
buckets changed no vector.

What this shows:

1. **Metal is not a path today**, so the macOS sidecar build stays `CGO_ENABLED=0`, the same as every other platform.
   The GoMLX authors' own note that the Go backend is often faster than `mps` or `mlx` for small models on Apple Silicon
   could not be checked.
2. **Buckets are not what makes memory grow.** With only 12 possible shapes, memory still rose from 219 MB to 1.77 GB.
   A Go memory limit cut the peak by 27%, to 1.26 GiB, even with a 600 MiB limit, at a cost of 0 to 20% in batch
   latency. So about 1.2 GB is memory the program really holds, most likely the intermediate tensors of one batch of 32
   texts at the 256-token bucket (for example, the attention scores alone are 32 × 12 heads × 256 × 256 × 4 bytes =
   100 MB per layer, and granite has 12 layers) [A]. The lever is the document batch size, not the cache: the sidecar
   splits document batches into micro-batches of 8 (to be measured), and its admission limit of 64 texts per call stays.
3. **Padding to buckets costs Search latency.** Reranking 60 results took 1,107 ms with buckets against 863 ms without
   (granite), because short snippets are padded up to the next bucket. Sequence buckets for the sidecar are therefore
   finer at the short end (16, 24, 32, 48, 64, 96, 128, 192, 256, 512), measured before release.
