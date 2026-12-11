# guardd Embedding Pipeline — Build, Smoke, Review & Launch Record

This document records the build verification, `SMOKE=1` end-to-end pass, measured 2,000-item GPU throughput and VRAM profile, revised GPU-hour estimate, `joxo-7f` pre-launch review resolution, and full detached run metadata for `embed/`.

All **measured numbers** are separated explicitly from **estimates**.

---

## 1. Gate G1 — Evaluation Harness Check (`PASS`)

Source: `embed/results/g1.json` (benchmark: `MTEB(Code, v1)`, 12 retrieval tasks, NDCG@10 × 100; tolerance: `±0.3` points).

| Model | Revision | Local Mean (Measured) | Published Mean | Delta | Wallclock | Status |
| --- | --- | ---: | ---: | ---: | ---: | --- |
| `minishlab/potion-code-16M-v2` | `d3daf3e31f36d78f75913030b8bdf4a505d5b833` | **41.874** | 41.889 (41.89) | `-0.015` | 1,097.6s | **PASS** |
| `mteb/baseline-bm25s@0_1_10` | `0_1_10` (vendored `eval/bm25_0110.py`) | **44.412** | 44.412 (44.41) | `0.000` | 931.8s | **PASS** |
| `mteb/baseline-bm25s` *(info only)* | `0_5_0` (`mteb 2.28.2` default) | 42.925 | 44.412 | `-1.486` | 1,078.5s | Info (version delta) |

- All 12 `MTEB(Code, v1)` dataset snapshots (637.74 MiB total) are cached locally under `/home/bokroxy/.cache/huggingface/hub/` with exact paths, revisions, and byte sizes recorded in `embed/results/g1.json` and pinned in `embed/models.lock.json`.
- `mteb 2.28.2` ships BM25 revision `0_5_0`; reproducing published `0_1_10` with `eval/bm25_0110.py` matches published MTEB(Code, v1) to `0.000` delta across all 12 tasks.

---

## 2. Environment, Hardening & Pinned Revisions

- **Venv:** `embed/.venv-ml` (Python 3.13, isolated): `torch 2.15.0+cu132`, `transformers 5.27.0`, `mteb 2.28.2`, `sentence-transformers 6.3.0`, `model2vec 0.12.1`, `bm25s 0.3.17`, `PyStemmer 3.2.1`, `datasets 5.2.0`.
- **Added packages (zero upgrades/downgrades):** `tree-sitter==0.27.0`, `tree-sitter-language-pack==2.1.0`, `datasketch==2.0.0`.
- **Explicitly excluded:** `pylate` (never installed; LateOn uses plain `transformers` + `1_Dense/model.safetensors`) and `tokenlearn` (`--dry-run` confirmed it would downgrade `transformers 5.27.0 -> 5.3.0`).
- **Hardening enforced across every script and `pipeline.sh`:**
  - `USE_HUB_KERNELS=0`, `HF_HUB_DISABLE_TELEMETRY=1`, `TOKENIZERS_PARALLELISM=false`, `PYTHONUNBUFFERED=1`, `HF_HUB_OFFLINE=1`, `HF_DATASETS_OFFLINE=1`.
  - `use_kernels=False` and `trust_remote_code=False` on every `transformers` load.
  - `bf16` only on CUDA (never `fp16`; `google/embeddinggemma-2` NaNs in `fp16`).
  - `TMPDIR=/home/bokroxy/.local/state/pi/tmp/sessions/session.wV97lA81` (never `/tmp`, never recursive deletes).
  - Dataset `codefuse-ai/F2LLM-v2` is never downloaded or ingested.
  - FocusBench test split (`~/.local/share/webtile-focusbench/focusbench-test/`, 485 queries) is strictly hash-only during decontamination, never printed/inspected/tuned on, and never invoked by `pipeline.sh` (requires manual `--split test --final` + SHA-256 verification against `bench/focusbench-test.sha256`).
- **Offline model & dataset lock (`embed/models.lock.json`):** all 8 models and 18 datasets (12 MTEB + 6 CornStack) are pinned to 40-char commit SHAs and fully cached locally for 100% offline execution (`common.local_model_snapshot()`):
  - `codefuse-ai/F2LLM-v2-330M` @ `de3ccdfa5c7cd698e70f3161b8c211323ed41c15` (Teacher 1, Qwen3 896d, last-token EOS)
  - `google/embeddinggemma-2` @ `f9972ac22e696a105c482202646979e33e4b5a1e` (Teacher 2, text-only 271M `vision_config=None, audio_config=None`, `bf16`, `embedding_projection` 512→768 inside `EmbeddingGemma2Model.forward()`, mean pooling)
  - `lightonai/LateOn-Code-pretrain` @ `71251a6ee61eee488de7e3ae29f5fb4c3c94699b` (Teacher 3, ModernBERT + `1_Dense/model.safetensors` 768→128, `[Q] `/`[D] `, 32 punctuation skiplist IDs masked on docs, length-normalized MaxSim ranking teacher)
  - `jhu-clsp/ettin-encoder-17m` @ `987607455c61e7a5bbc85f7758e0512ea6d0ae4c` (Primary student, ModernBERT 7L, h=256)
  - `jhu-clsp/ettin-encoder-32m` @ `1b8ba06455dd44f80fc9c1ca9e22806157a57379` (Conditional stretch student, ModernBERT 10L, h=384)
  - `ibm-granite/granite-embedding-small-english-r2` @ `2ab6fa8ea2d674564defd37171ae19079b864b33` (47M CLS baseline)
  - `codefuse-ai/F2LLM-v2-80M` @ `ad88d7a126711f1490cd4bad645dc9d3acc2af6a` (80M last-token EOS baseline)
  - `minishlab/potion-code-16M-v2` @ `d3daf3e31f36d78f75913030b8bdf4a505d5b833` (16M static baseline)

---

## 3. Full Decontaminated Training Dataset (`embed/data/DATA.md`)

Built via `embed/data/build_data.py` in **624.0s** wallclock (CPU + local HF snapshots, compact read-only NumPy decontamination index + disk-streamed per-shard parquets):

- **Source shards:** 25 explicit pinned CornStack (Apache-2.0) shards totaling **28.49 GB** decimal compressed (cap 30.00 GB): Go 8 (8.731 GB), Python 6 (7.875 GB), JavaScript 6 (7.805 GB), Java 3 (2.362 GB), PHP 1 (1.102 GB), Ruby 1 (0.612 GB).
- **Formatting & docstring dropout:** `tree-sitter` parsed **1,453,227 / 1,453,250 (100.00%)** cleanly into the exact `guardd` symbol format (`<path> <kind> <name>\n<signature>\n<doc>\n<first 40 body lines>`). Deterministic 50% docstring dropout applied on train (`583,126 / 1,166,704 = 49.98%`).
- **Decontamination:** 2,949,782 unique exact 128-bit SHA-256 hashes + 2,937,116 128-perm MinHash LSH signatures (18 bands × 7 rows, 5-gram token shingles, verified Jaccard ≥ 0.80) across all 12 MTEB(Code, v1) tasks (including `CodeEditSearchRetrieval` train split), FocusBench dev, and FocusBench test (hash-only after `focusbench-test.sha256` verification):
  - MTEB(Code, v1): **25,210 exact** + **23,521 MinHash** dropped.
  - FocusBench dev: **5 exact** + **22 MinHash** dropped.
  - FocusBench test (hash-only): **13 exact** + **6 MinHash** dropped.
  - Extra candidate negatives dropped by decontamination: **30**.
- **Output splits:**
  - `embed/data/train.parquet`: **1,166,704** rows (314.9 MB) — Go 364,043 (31.20%), JS 288,000 (24.68%), Python 288,000 (24.68%), Java 132,912 (11.39%), Ruby 48,000 (4.11%), PHP 45,749 (3.92%). Mean **11.34** in-pool CornStack candidate negatives (**99.41%** with ≥ 4).
  - `embed/data/val.parquet`: **10,000** rows (2.7 MB), strictly document- and query-disjoint from train.
  - `embed/data/docs.parquet`: **1,209,003** unique formatted symbols (209.8 MB), including 32,299 extra non-positive CornStack candidate negatives.

---

## 4. Pipeline Architecture & Issues Fixed During Smoke

Scripts under `embed/`:
- `teachers/cache.py`: Resumable, chunked, length-sorted `bf16` caching with strict finiteness checks (`f2llm` 896d fp16 memmap, `gemma2` text-only 768d fp16 memmap, `lateon` per-token symmetric int8 + fp16 scale binary store with int64 offsets).
- `teachers/mine.py`: Same-language GPU dense top-12 retrieval (`f2llm` + `gemma2`) unioned with CornStack `cand_neg_ids`, GPU-dequantized `lateon` length-normalized MaxSim (`MaxSim / |q|`), drops rows where **all 3 teachers** rank a negative above the positive, applies NV-Retriever positive-aware filter at `0.95` keeping 4 hard negatives, and writes global per-teacher margin statistics (`mine_stats.json`).
- `train/distill.py`: Resumable 2-stage `bf16` distillation (fp32 master weights, AdamW, cosine LR with warmup):
  - **Stage 1:** Per-teacher × per-MRL-dim linear projection heads (`h -> d_t`, discarded at export) with cosine alignment to `f2llm` & `gemma2` plus `0.25 ×` direct in-batch MRL InfoNCE.
  - **Stage 2:** Exact GradCache (`B_eff=128`; micro-batches `q=64/d=32` for 17m, `q=32/d=16` for 32m) combining InfoNCE (1 pos + 4 hard negs + in-batch negs, `τ=0.05`) + `λ=5.0` z-scored teacher ensemble Margin-MSE (mapped to cosine-margin scale `(0.20 + 0.10 * z_ens).clamp(0, 0.8)`) + true MRL over `{64,128,256}` (17m) and `{64,128,256,384}` (32m).
  - **Export:** Clean GoMLX-compatible `model.safetensors` (fp32), `config.json`, `tokenizer.json`, `export_meta.json` (mean pooling, L2 norm, no final linear layer, `custom_code: false`), followed by an automatic offline reload verification.
- `train/static.py`: Direct-from-teacher `nn.EmbeddingBag(mode="mean")` (`50,368 × 256`, estimated int8 size **12.89 MB** < 16 MB Pi budget). Stage A aligns token means to `f2llm` + `gemma2`; Stage B trains MRL `{64,128,256}` InfoNCE + 3-teacher Margin-MSE; exports via `model2vec.StaticModel.save_pretrained` with reload parity check.
- `eval/focus_eval.py`: Per-repo NDCG@10 and MRR@10 (pooled + 2,000-resample paired bootstrap 95% CI, macro, per-repo, docstring-free vs documented), identifier-splitting BM25, hybrid RRF, hard test-split `--final` + SHA-256 guard.
- `eval/mteb_run.py`: Hardened offline `MTEB(Code, v1)` runner supporting exported students, static models, and Hub dense baselines alongside G1 baselines.
- `pipeline.sh`: 13-stage resumable runner with atomic done markers, 4 leave-one-teacher-out 250k ablations (17m), static tier, conditional 32m gate (`ettin-17m` FocusBench dev `>= potion + 3.0` AND `MTEB(Code, v1) > 41.89`), and `TEACHER_BS_GEMMA=32`.

### Three Defects Caught and Fixed During Smoke (`smoke` -> `smoke-v2`)

1. **Stage 1/2 cone collapse & Margin-MSE gradient instability:** Initial `smoke` run collapsed `ettin-17m` to 1.33, `ettin-32m` to 0.14, and `abl-17m-no-f2llm` to 0.00 because pure Stage 1 cosine alignment to `embeddinggemma-2`'s narrow cosine cone pulled embeddings toward a constant vector, and normalizing student margins by tiny batch std exploded Stage 2 gradients. Adding `0.25 ×` in-batch MRL InfoNCE in Stage 1 and projecting z-scored teacher ensemble margins onto `(0.20 + 0.10 * z_ens).clamp(0, 0.8)` (`λ=5.0`) eliminated collapse across all 6 smoke models (`ettin-17m` `1.33 -> 15.09`, `ettin-32m` `0.14 -> 15.55`, `abl-17m-no-f2llm` `0.00 -> 11.61`) and produced strictly monotonic MRL curves.
2. **Code-to-code query truncation in MTEB eval:** `eval/focus_eval.py` initially capped query length at `128`/`160` tokens, clipping long code snippets in `CodeTransOceanDL`. Removing the artificial query cap (using `max_length=512` with dynamic padding) raised MTEB 2-task means for `granite-small-r2` (`30.835 -> 34.104`) and `F2LLM-v2-80M` (`27.589 -> 31.469`).
3. **`teachers/mine.py` CPU int8 dequantization bottleneck:** Moving LateOn int8→bf16 dequantization onto GPU with `batch_size=128` accelerated 2,000-row mining **9.8×** (`15.7s -> 1.6s`, **1,250 queries/s**) with identical margin statistics (`f2llm 0.208 / gemma2 0.075 / lateon 0.057`).

---

## 5. `SMOKE=1` End-to-End Verification (`runs/smoke-v2` — ALL 13 STAGES PASSED)

All 13 stages (`01_baselines_focusbench_dev` through `13_summary`) exited `0` offline (`HF_HUB_OFFLINE=1`). Smoke training used 2,000 raw Ruby rows (`1,248` surviving hard-negative mining; `512` rows for ablations), 1 epoch Stage 1 + 1 epoch Stage 2, and a 2-task MTEB subset (`CosQA`, `CodeTransOceanDL`). FocusBench dev numbers for the 4 baselines are **full measured dev metrics** (334 queries, 10,268 symbols).

### Measured FocusBench Dev Baselines (Full 334 Queries, 10,268 Symbols)

| Model | NDCG@10 | 95% CI | MRR@10 | Macro NDCG@10 | No-Doc NDCG@10 | +BM25 RRF NDCG@10 |
| --- | ---: | --- | ---: | ---: | ---: | ---: |
| `bm25-ident` | **26.20** | [22.78, 29.77] | 24.32 | 26.21 | 19.71 | — |
| `minishlab/potion-code-16M-v2` | **16.98** | [14.13, 20.32] | 16.25 | 18.73 | 13.86 | 23.75 |
| `ibm-granite/granite-embedding-small-english-r2` (47M) | **27.70** | [24.01, 31.45] | 25.57 | 31.90 | 29.28 | **31.07** |
| `codefuse-ai/F2LLM-v2-80M` (80M) | **18.98** | [15.82, 22.26] | 17.85 | 23.51 | 21.25 | 25.66 |

### Measured `SMOKE=1` Trained Artifacts (`runs/smoke-v2`, 1,248 Ruby rows, 1+1 ep)

| Model | FocusBench Dev NDCG@10 | MRL Curve (d → NDCG@10) | +BM25 RRF | MTEB 2-Task Mean | Export Size & Reload Parity |
| --- | ---: | --- | ---: | ---: | --- |
| `ettin-17m` | 15.09 | 256: 15.09 → 128: 14.07 → 64: 9.68 | 23.69 | 20.541 | 67.2 MB fp32 (`max_diff=0.002302`) |
| `ettin-32m` *(forced in smoke)* | 15.55 | 384: 15.55 → 256: 14.30 → 128: 13.25 → 64: 10.54 | 24.92 | 25.625 | 127.5 MB fp32 (`max_diff=0.002211`) |
| `abl-17m-all3` (512 rows) | 12.04 | — | — | 19.465 | 67.2 MB (`max_diff=0.001578`) |
| `abl-17m-no-f2llm` (512 rows) | 11.61 | — | — | 18.697 | 67.2 MB (`max_diff=0.001776`) |
| `abl-17m-no-gemma2` (512 rows) | 10.96 | — | — | 18.728 | 67.2 MB (`max_diff=0.002634`) |
| `abl-17m-no-lateon` (512 rows) | 12.32 | — | — | 19.418 | 67.2 MB (`max_diff=0.002800`) |
| `static-256d` | 5.17 | — | 14.66 | 17.431 | 12.89 MB int8 est (`max_diff=0.000000`) |

- Gate check artifact `runs/smoke-v2/gate_32m.json` correctly computed `gate_passed: false` (`delta=-1.889 < 3.0`, `mteb=20.541 <= 41.89`) and verified the `32m` code path via `smoke: true`.

---

## 6. Measured 2,000-Item Throughput & Revised GPU-Hour Estimate

Measured on RTX 3080 (10,240 MiB total; ~5.9 GiB free alongside `gitnexus-llama-embed.service` at 2,428 MiB + desktop ~1.5 GiB) using 2,000 multi-language rows sampled from full `embed/data/train.parquet` (`eval/bench_throughput.py`, saved in `runs/smoke-v2/throughput_2k.json`, plus `gemma2` verified at `batch_size=32` matching `pipeline.sh`):

### Measured Steady-State Throughput & Peak VRAM (2,000 Multi-Language Items)

| Component | Batch / Config | Measured Rate | Peak VRAM (Measured) | Notes |
| --- | --- | --- | ---: | --- |
| `codefuse-ai/F2LLM-v2-330M` | `bs=64d / 128q`, bf16 | **1,056.1 q/s**, **347.9 d/s** (523.4 txt/s) | **1.39 GB** | 896d fp16 memmap (~4.0 GB disk) |
| `google/embeddinggemma-2` (text-only) | `bs=32d / 64q`, bf16 *(pipeline)* | **1,119.9 q/s**, **271.3 d/s** (436.8 txt/s) | **2.09 GB** | 768d fp16 memmap (~3.4 GB disk); `bs=64` was 3.63 GB / 282.5 d/s |
| `lightonai/LateOn-Code-pretrain` | `bs=64d / 128q`, bf16 | **2,298.0 q/s**, **546.5 d/s** (883.0 txt/s) | **0.96 GB** | Avg 21.8 q / 113.5 d toks → **~21.1 GB** int8 disk store |
| `teachers/mine.py` (GPU int8 dequant) | `bs=128`, GPU | **1,250 q/s** (1.6s / 2k Ruby rows) | **< 1.0 GB** | 62.3% kept on Ruby smoke; multi-lang range est 65–94% |
| `jhu-clsp/ettin-encoder-17m` Stage 1 | `bs=64`, bf16 | **720.6 pairs/s** | **2.61 GB** | MRL `{64,128,256}` + teacher heads + in-batch NCE |
| `jhu-clsp/ettin-encoder-17m` Stage 2 | `B_eff=128` (`64q/32d` GradCache) | **142.4 rows/s** (1 pos + 4 negs) | **1.21 GB** | InfoNCE + z-scored 3-teacher Margin-MSE + MRL |
| `jhu-clsp/ettin-encoder-32m` Stage 1 | `bs=32`, bf16 | **332.9 pairs/s** | **2.94 GB** | MRL `{64,128,256,384}` + teacher heads + in-batch NCE |
| `jhu-clsp/ettin-encoder-32m` Stage 2 | `B_eff=128` (`32q/16d` GradCache) | **63.0 rows/s** (1 pos + 4 negs) | **1.51 GB** | InfoNCE + z-scored 3-teacher Margin-MSE + MRL |

Every stage stays at or below **2.94 GB peak VRAM**, leaving ≥ **3.0 GB** free headroom alongside `gitnexus-llama-embed.service`.

### Revised Full-Run GPU-Hour Estimate (Exact Dataset Counts: 1,176,704 Queries, 1,209,003 Docs)

| Stage | Basis (Estimated) | Low (750k mined) | High (1.10M mined) |
| --- | --- | ---: | ---: |
| `01–02` Baselines (FocusBench dev + MTEB `granite` & `F2LLM-80M`) | Measured smoke + MTEB scaling | 0.35 h | 0.45 h |
| `03` Cache `F2LLM-v2-330M` | 1.177M q @ 1,056/s + 1.209M d @ 348/s | 1.27 h | 1.32 h |
| `04` Cache `embeddinggemma-2` (`bs=32`) | 1.177M q @ 1,120/s + 1.209M d @ 271/s | 1.53 h | 1.58 h |
| `05` Cache `LateOn-Code-pretrain` | 1.177M q @ 2,298/s + 1.209M d @ 547/s | 0.75 h | 0.78 h |
| `06` Hard-negative mining (`mine.py`) | 1.177M q @ 1,250/s + 2× NVMe I/O margin | 0.30 h | 0.50 h |
| `07` Train `ettin-encoder-17m` (2 ep S1 + 1 ep S2) | 720.6 pairs/s S1, 142.4 rows/s S2 | 2.04 h | 2.99 h |
| `09a–d` 4× 250k ablations (`ettin-17m`, 2 ep S1 + 1 ep S2 each) | Fixed 4 × 250k rows | 2.72 h | 2.72 h |
| `10` Train `static-256d` (3 ep A + 2 ep B) | EmbeddingBag GPU (~2.4s / 1,248 rows 1+1 ep) | 0.25 h | 0.45 h |
| `08, 09, 11` Evals (MTEB 12-task + FocusBench dev for 6 trained models) | Full 12-task MTEB + dev | 0.70 h | 1.05 h |
| **Subtotal — without conditional `32m`** | | **9.91 h** | **11.84 h** |
| `12` Conditional `ettin-encoder-32m` (2 ep S1 + 1 ep S2 + eval) | 332.9 pairs/s S1, 63.0 rows/s S2 + eval | 4.75 h | 6.90 h |
| **Total — with conditional `32m`** | | **14.66 h** | **18.74 h** |

- **Estimated disk usage for full run:** ~29 GB teacher cache (`f2llm` 4.0 GB + `gemma2` 3.4 GB + `lateon` 21.1 GB) + ~2 GB mined parquets + ~1 GB checkpoints/exports ≈ **~32 GB** (1.3 TB free on `/home`).
- **Expected wallclock:** **~10–12 GPU-h** if `32m` gate is not triggered, **~15–19 GPU-h** if `32m` is triggered (center estimate **~11h / ~16.5h**, inside the plan's 10–25 GPU-h envelope).

---

## 7. `joxo-7f` Independent Pre-Launch Review Resolution

Review: `embed/audit/PRELAUNCH-REVIEW.md` (joxo-7f, 2026-12-09). Verdict: launch after B1 and B2. Antigravity did not pick up the review within 60 minutes and Joxo released the task, so joxo-7f claimed it and applied both fixes itself.

- **B1 (temporary directory), fixed.**
  - `pipeline.sh` now defaults `TMPDIR` to `/home/bokroxy/.local/state/pi/tmp/embed-pipeline` and sets `TORCHINDUCTOR_CACHE_DIR=$TMPDIR/torchinductor`.
  - The pipeline's scratch directories (2.7 GB) were moved, not deleted, from `session.wV97lA81` to `embed-pipeline/moved-from-session/`: `build_data_shards_full`, `smoke`, `tmp`, `mteb2108.BkEs`, `mtebsrc.CkT5`, `ts-scratch`, `torchinductor_bokroxy` and `jl-*`. Cleaning them up is the owner's decision.
- **B2 (32m gate), fixed.**
  - New rule: `ettin-17m + BM25 RRF >= bm25-ident + 3.0 NDCG@10 (dev) AND ettin-17m MTEB(Code, v1) > 41.89`.
  - `gate_32m.json` now records the BM25-ident and granite-small-r2 hybrid reference scores.
  - Verified on the `runs/smoke-v2` outputs: hybrid 23.691 against BM25 26.2, a delta of -2.509, so `gate_passed: false`.
- **Accepted as a note:** the Stage 2 margin target `(0.20 + 0.10 * z_ens).clamp(0, 0.8)` is a deliberate deviation from pure Margin-MSE; it is the collapse fix described in section 4.

---

## 8. Full Run Launch & Monitoring

- **Run id:** `run-20261209-full`. **Unit:** `webtile-embed-pipeline.service` (systemd user unit). **Launched:** 2026-12-09 by joxo-7f.
- **Log:** `embed/runs/run-20261209-full/pipeline.log`. Environment: `SMOKE=0`, `TMPDIR=~/.local/state/pi/tmp/embed-pipeline`, `HF_HUB_OFFLINE=1`, `HF_DATASETS_OFFLINE=1`, `USE_HUB_KERNELS=0`.
- **Monitor:**
  - `systemctl --user status webtile-embed-pipeline`
  - `tail -f embed/runs/run-20261209-full/pipeline.log`
  - `nvidia-smi`
- **First check, 45 seconds after launch:** the unit was active and stage 01 (FocusBench dev baselines) was running. granite-small-r2 reproduced 27.70, and 31.07 with BM25.
- **Estimate:** 9.9 to 11.8 GPU hours without the 32m; 14.7 to 18.7 GPU hours if the 32m gate passes.
