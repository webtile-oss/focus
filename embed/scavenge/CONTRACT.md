# Webtile Scavenge: naming, packaging and pure-Go runtime contract

Status: proposed contract, 2026-12-11. Joxo task 3539c22b. Owner of this file: the orchestrating session. Sections 1 to
3 are decisions made by the orchestrator under the owner's delegation; each one says what was chosen and why, and can be
vetoed. Section 4 holds measured numbers from this repository's harness (`gomlxbench/`), with workload and method.

Webtile Scavenge is the code embedding model trained in `embed/` (runs 1 and 2, see `PLAN.md` and `BUILD2.md`). Today it
serves one consumer, the opt-in `symsearch.Scorer` of Webtile Focus. This contract fixes how the model is named, shipped,
stored on disk and run, so that Webtile Track and Webtile Search can consume the same weights later without breaking any
product's standalone guarantee. Whether they should is the subject of `STUDY.md`; how to measure it is `BENCHES.md`.

## 1. Naming

| Item | Rule | Example |
| --- | --- | --- |
| Display name | `Webtile Scavenge <N>M`, where N is the total parameter count in millions (embedding table included), rounded to the nearest integer | Webtile Scavenge 48M |
| Slug (Hugging Face repository, directory, CLI value, manifest `name`) | `webtile-scavenge-<n>m`, lowercase | `webtile-scavenge-48m` |
| Hugging Face namespace | `webtile-oss` (the same name as the public GitHub organisation). Not created yet. | `webtile-oss/webtile-scavenge-48m` |
| Version | Semantic version per slug, independent of every product version. See 1.1. | `1.0.0` |
| Full reference | `<slug>@<version>` | `webtile-scavenge-48m@1.0.0` |
| Training run | Recorded in the manifest and the model card, never in the name | `run2-20261210-full` |

The two current candidates map as follows. The size comes from the base model's own parameter count; fine-tuning does not
change it.

| Candidate | Base model (pinned in `models.lock.json`) | Parameters | Slug |
| --- | --- | ---: | --- |
| granite student | `ibm-granite/granite-embedding-small-english-r2` @ `2ab6fa8e` (Apache-2.0) | 47,662,464 | `webtile-scavenge-48m` |
| ettin student | `jhu-clsp/ettin-encoder-32m` (MIT) | about 32.1M | `webtile-scavenge-32m` |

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
- `webtile-scavenge-32m` is released under Apache-2.0 as well (its MIT base permits this), so the family has one licence.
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
  onnx/model_int8.onnx                # dynamic int8, single file (only if section 4.3 allows it)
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

**Chosen:** a fourth small binary, `webtile-scavenge`, is the only Webtile program that links the inference runtime and
loads weights. Focus, Track and Search reach it through a thin client of about 200 lines that uses only the standard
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

**Chosen:** the models root follows Track's existing data-directory rule, because Track is the only product that already
has a data directory and weights are data, not cache (an OS cache cleaner must not delete a 50 to 200 MB download that an
index depends on).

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
small, and the sidecar caps calls at 64 texts; section 4 measures whether that is fast enough.

## 4. Measured cost on CPU (pure Go)

RESULTS_PLACEHOLDER
