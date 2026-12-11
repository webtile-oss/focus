# train3: run-3 student trainer (Joxo task T8, `97f25aa7`)

Implements the training recipe of `embed/PLAN-RUN3.md` sections 2, 3, 5 and 5.1. The plan is the
source of truth; this file documents how the code maps to it, the data interface, and what is
left open.

## Files

| File | Purpose |
| --- | --- |
| `train.py` | Trainer CLI: stage A, stage B, checkpoints and resume, export |
| `config.py` | `TrainConfig`, `StageConfig`, sweep cells S1, S2, S3, S3b |
| `modeling.py` | Student loading (pinned embeddinggemma-2 text backbone), mean pooling, bf16 autocast |
| `losses.py` | Every loss term, with MRL truncation and re-normalisation |
| `gradcache.py` | GradCache (own implementation, no new dependency) |
| `shards.py` | Shard format loader, validator, one-group batch sampler, batch builder |
| `fixtures.py` | Random fixture shards in the shard format (tests and smoke runs) |
| `export.py` | Export in the run-2 format (`guardd-gomlx-encoder-v1`) |
| `average.py` | Checkpoint averaging for cell S4 (two checkpoints of one run, or seeds) |
| `throughput.py` | Tokens/s and GPU-hours per epoch (written for the 3080; not yet run on the GPU) |
| `parity_base.py` | Real-model check: exported untrained base against `HubDenseEncoder` |
| `tiny.py` | Tiny random EmbeddingGemma 2 model and word-level tokenizer for tests |
| `tests/` | pytest suite (CPU, tiny model, no downloads) |

Python: `embed/.venv-ml/bin/python`, run from `embed/`.

## Student

- `google/embeddinggemma-2` at revision `f9972ac22e696a105c482202646979e33e4b5a1e` (checked
  against `models.lock.json`), loaded like `HubDenseEncoder` in `eval/focus_eval.py`: `AutoConfig`
  with `vision_config=None` and `audio_config=None`, `AutoModel`, mean pooling over the attention
  mask, L2 norm. The text model ends in its 512-to-768 `embedding_projection`, so the pooled
  output is the 768-dimensional embedding.
- fp32 master weights; bf16 autocast on CUDA (`bf16: true`); fp16 is never used. CPU runs are fp32.
- Gradient checkpointing (`use_reentrant=False`) on by default.
- Frozen copy of the base for self-distillation: a deep copy of the initial weights, kept in bf16
  on CUDA, created only when a self-distillation term is active and some family enables it.

## Losses (`losses.py`)

`s` is the raw pooled student vector, `t` a teacher vector, `b` the frozen base vector.
`n_d(x) = normalize(x[:d])`. Every term is computed at each MRL level `d` in `mrl_dims`
(default 768, 512, 256, 128) and averaged over the levels with equal weight.

| Term (config name) | Formula | Notes |
| --- | --- | --- |
| `teacher_embed` | `1 - cos(W_{t,d} n_d(s), t)` | One trainable `Linear(d, teacher_dim, bias=False)` per teacher and level (papr: 768/512/256/128 to 2,560). Student projected up, never the teacher down. Mean of the query mean and the document mean. Heads have their own learning rate (`head_lr`) and are never exported. |
| `teacher_kl` | `KL(softmax(t_scores / T_t) ‖ softmax(cos(n_d(q), n_d(c)) / T_s))` | Over the candidate list (sampled positive plus sampled hard negatives) of the family's score teacher. `T_s = kl_student_temperature`, `T_t = kl_teacher_temperature[teacher]` (or `default`). |
| `self_embed` | `1 - cos(n_d(s), n_d(b))` | No head. Only for families with `self_distill: true`. |
| `self_kl` | same KL with the base's cosine scores as target | Control cell S1's self-distillation form. Both sides use `T_s`. |
| `infonce` | cross-entropy over all document columns of the batch, temperature `tau_infonce` | Each query's own hard negatives plus every other document in the batch; other positives of the same query are masked. |
| `spread` | `mean_{i≠j}(q_i·q_j)^2 + mean_{i≠j}(p_i·p_j)^2` | Over the batch's normalised queries and their sampled positives (one positive per query, duplicates kept). |

The total is `Σ weight_term × term`. A term whose inputs are absent for a batch (no routed teacher,
or a family without self-distillation) contributes nothing to that batch.

## Sweep cells (`config.py`, plan section 5.1)

| Cell | Stage A terms | Stage B terms |
| --- | --- | --- |
| S1 | `teacher_kl`, `self_kl`, `infonce` | none (no stage B) |
| S2 | `teacher_embed`, `teacher_kl`, `self_embed`, `infonce` | none |
| S3 | as S2 | `infonce`, `spread` |
| S3b | as S2 | `infonce`, `spread`, `self_embed` |
| S4 | not a training cell: `average.py` over checkpoints of the best of S1 to S3b | |

Default weights are 1.0 for every active term, except stage A `infonce` at 0.1 ("a small
weight"). These are starting values; the plan leaves weights to T9. A config may change the weight
of an active term; a non-zero weight on a term the cell switches off is rejected, so a run labelled
S1 is always S1.

Defaults: stage A `lr 2e-5`, `head_lr 1e-3`; stage B `lr 5e-6` (lower than stage A, as the plan
requires); both `batch_size 512`, warmup 5%, cosine decay to 5%, AdamW weight decay 0.01, gradient
clipping 1.0. Stage B builds a fresh optimizer and scheduler.

### Config file

`--config cfg.json` holds `TrainConfig` overrides; `stage_a` and `stage_b` are dicts of
`StageConfig` fields. Example:

```json
{
  "max_doc_tokens": 1024,
  "negatives_per_query": 7,
  "micro_batch_queries": 32,
  "micro_batch_docs": 8,
  "kl_teacher_temperature": {"default": 0.05, "mxbai": 1.0},
  "snapshot_every_steps": 1000,
  "stage_a": {"batch_size": 512, "epochs": 1, "weights": {"teacher_kl": 0.5}},
  "stage_b": {"batch_size": 512, "lr": 5e-6}
}
```

## Batches and GradCache

- `shards.epoch_batches`: every batch holds pairs from one `group` (a task family, or one
  repository for FocusBench data). Groups are shuffled internally, cut into `batch_size` batches
  (a last partial batch is kept when it has at least `min_batch_size` queries), and the batch order
  is shuffled. The order depends only on `(seed, stage, epoch)`.
- `shards.build_batch`: per query one positive (sampled from `positive_ids`) and up to
  `negatives_per_query` hard negatives (sampled without replacement); documents are de-duplicated
  into columns. Sampling uses `np.random.default_rng([seed, stage, epoch, batch])`.
- `gradcache.gradcache_step`: encode all chunks without a graph, compute the loss on the cached
  embeddings, backpropagate to them (and to the teacher heads), then re-encode chunk by chunk under
  the saved RNG state and backpropagate the cached gradients. Gradients equal a full-batch pass
  (tested). The effective batch is `batch_size` queries plus their documents regardless of
  `micro_batch_queries` / `micro_batch_docs`, which only set memory use.
- Lengths: queries `max_query_tokens` (512), documents `max_doc_tokens` (default 1,024; fixed after
  the throughput test). The prompt's own tokens are added to the limit, so the text part keeps the
  full budget the teacher saw. Special tokens count against the limit.

## Prompts

The student is trained with EmbeddingGemma prompts: queries `task: code retrieval | query: `
(overridable per family with `query_prompt` in the manifest), documents `title: none | text: `.
They are recorded in `export_meta.json` under `prompts`. See "Open points" for the evaluation side.

## Checkpoints, resume, snapshots

- `<out>/checkpoint/state.pt` (atomic replace): model, heads, optimizer, scheduler, RNG (Python,
  NumPy, torch CPU and CUDA), data position (stage, epoch, batch index, stage step), global step and
  a schedule hash. Written every `checkpoint_minutes` (default 30), optionally every
  `checkpoint_every_steps`, at each stage boundary, and on SIGTERM/SIGINT (then exit status 130).
- Restarting the same command resumes and continues the same schedule. A checkpoint written with a
  different schedule (any setting other than paths, device, logging, checkpoint cadence and
  micro-batch sizes) is refused.
- `<out>/snapshots/stage{A,B}-step{N}.safetensors`: model-only fp32 weights every
  `snapshot_every_steps` and at the end of each stage, for checkpoint averaging. About 1.1 GB each
  for the real model.
- Outputs: `config.json`, `train_log.jsonl` (loss parts, learning rate, tokens/s),
  `export-stageA/` (when a stage B follows), `export/`, `train.done.json`.

## Export format (`export.py`)

Same format as run 2 (`runs/run2-20261210-full/models/granite-final/export`): `model.safetensors`
(fp32), `config.json`, tokenizer files, `export_meta.json` with `format: guardd-gomlx-encoder-v1`,
`pooling: mean`, `normalize: l2`, `final_linear: null`, `custom_code: false`, plus
`teacher_heads_exported: false`, `embedding_dim`, `mrl_dims`, token limits, prompts and the full
training config. The weights hold the text backbone only (`language_model.*`); `config.json` is an
`EmbeddingGemma2Model` config with `vision_config` and `audio_config` null, so plain
`AutoModel.from_pretrained(<dir>)` (what `LocalStudentEncoder` does) builds the text-only model.
Every export is reloaded that way and its probe embeddings must match (max abs diff ≤ 1e-4, fp32).

Score with: `.venv-ml/bin/python eval/mteb_run.py --model <name> --local-model <out>/export --model-kind student`.

## Checkpoint averaging (`average.py`, cell S4)

```sh
.venv-ml/bin/python train3/average.py --inputs <run>/export <run>/snapshots/stageB-step0004000.safetensors \
    --template <run>/export --out <run>/export-avg
```

Inputs are export directories or snapshot files (two checkpoints of one run, or the final exports
of several seeds). The unweighted mean is accumulated in float64 and written as a complete export
directory (config and tokenizer from `--template`), with each input's path and SHA-256 in
`export_meta.json` under `averaging`. Which earlier checkpoint enters the average is chosen on the
validation proxy (plan section 5.1), not by this tool.

## Shard format (`webtile-train3-shards-v1`)

One data directory, all paths in the manifest relative to it.

`manifest.json`:

```json
{
  "format": "webtile-train3-shards-v1",
  "families": {
    "focusbench": {"teacher": "papr", "score_teacher": "mxbai", "self_distill": false},
    "apps": {"teacher": "papr", "score_teacher": "papr", "self_distill": false,
             "query_prompt": "task: code retrieval | query: "},
    "cornstack": {"teacher": null, "score_teacher": null, "self_distill": true}
  },
  "teachers": {
    "papr": {"repo": "papr-ai/papr-embed-code-1-4b", "revision": "<sha>", "dim": 2560,
             "vector_shards": [{"ids": "teachers/papr/vectors-00000.ids.txt",
                                "vectors": "teachers/papr/vectors-00000.npy"}],
             "score_shards": ["teachers/papr/scores-00000.jsonl"]},
    "mxbai": {"repo": "mixedbread-ai/mxbai-rerank-base-v2", "dim": 0,
              "score_shards": ["teachers/mxbai/scores-00000.jsonl"]}
  },
  "text_shards": ["texts/00000.jsonl"],
  "pair_shards": ["pairs/00000.jsonl"]
}
```

- **families**: the per-family teacher routing, chosen once before training (plan section 3).
  `teacher` is the teacher whose vectors are the embedding-matching target (null: none);
  `score_teacher` the teacher whose score lists are the score-KL target (null: none; it may differ
  from `teacher`, for example run-2 reranker scores on FocusBench pairs); `self_distill` enables
  self-distillation from the frozen base for the family (generality set, canary-type inputs);
  `query_prompt` optionally overrides the student's query prompt.
- **Text records** (`texts/*.jsonl`, one JSON object per line):
  `{"id": str, "text": str, "role": "query" | "document", "family": str, "repo": str | null}`.
  Ids are unique across all shards. `text` is the text exactly as the teacher embedded it (already
  cut to the student's token limit, plan section 3), without any prompt.
- **Pair / candidate lists** (`pairs/*.jsonl`):
  `{"query_id": str, "family": str, "group": str, "positive_ids": [str, ...], "negative_ids": [str, ...]}`.
  `group` is the batching unit: the family name for MTEB-type data, `repo:<owner>/<name>` for
  FocusBench data. A group belongs to one family. Candidates are positives plus hard negatives.
- **Teacher vectors**: per shard, `<name>.npy` holding a float16 array of shape `(n, dim)` at the
  teacher's full dimension (not normalised by the trainer's contract; cosine makes the scale
  irrelevant) and `<name>.ids.txt` with the n text ids in row order, one per line. Every query and
  every candidate of a family routed to the teacher must have a vector.
- **Teacher score lists** (`scores-*.jsonl`):
  `{"query_id": str, "candidate_ids": [str, ...], "scores": [float, ...]}`; the raw score of each
  candidate (cosine for an embedding teacher, logit for a reranker). Every candidate of every pair
  of a family routed to the score teacher must have a score.

`ShardSet` validates every reference at load time and refuses the data with the first 20 problems
listed. Text bodies are read from disk on demand (an offset index stays in memory); vector shards
are memory-mapped.

Fixture generator: `.venv-ml/bin/python train3/fixtures.py --out <dir> [--teacher-dim 2560]`.

## Throughput (`throughput.py`)

Measures real GradCache training steps (stage A loss with 2,560-dimensional heads, bf16,
gradient checkpointing, AdamW) on random token ids at exactly 512 query tokens and 1,024 / 2,048
document tokens (worst case: no padding), and reports tokens/s, step time, peak memory and
GPU-hours per epoch for `--n-queries` (default 133,104, plan section 3). `--with-base` adds the
frozen-base forward pass. It has only been run on CPU with `--tiny` to check the code path; the GPU
run is part of T8 and needs the 3080 free (`nvidia-smi`, `systemctl --user list-units 'webtile-*'`).

```sh
.venv-ml/bin/python train3/throughput.py --device cuda --doc-lens 1024 2048 --with-base --out <file>
```

## Tests and checks

```sh
CUDA_VISIBLE_DEVICES="" .venv-ml/bin/python -m pytest train3/tests -q
CUDA_VISIBLE_DEVICES="" .venv-ml/bin/python train3/parity_base.py --export-dir <scratch dir>
```

- `test_losses.py`: each term against hand-computed values on tiny tensors; MRL truncation and
  re-normalisation; level averaging in `combined_loss`.
- `test_gradcache.py`: GradCache gradients (model and heads, all six terms) equal the plain
  full-batch gradients, with and without gradient checkpointing.
- `test_resume.py`: a run killed twice between checkpoints (once in stage A, once in stage B) and
  resumed ends with bit-identical weights to an uninterrupted run; a changed schedule is refused.
- `test_export.py`: export round trip through `LocalStudentEncoder`; averaging of two checkpoints
  and of identical seeds.
- `test_data_and_cells.py`: shard validation, one-group batches, cell term switches, an S1 run.
- `parity_base.py` (real model, CPU, fp32, local cache only): the untrained base exported by
  `export.py` and loaded by `LocalStudentEncoder` against `HubDenseEncoder` on five short texts
  (three queries, two documents, identical prompted input on both sides). Result on 2026-12-11:
  cosines 0.9999999, 0.9999999, 1.0, 1.0000002, 0.9999999 (threshold 0.9999), reload max abs diff 0.0.

## Open points (not decided here)

1. **Evaluation prompts.** The student trains with EmbeddingGemma prompts and records them in
   `export_meta.json`, but `LocalStudentEncoder` (and so `mteb_run.py --model-kind student`)
   applies no prompt, and the MTEB wrapper sets `use_instructions=False`. Plan section 2 says
   per-task query instructions are declared in the model metadata so MTEB applies them. That needs
   a change in `embed/eval/`, which this task does not touch. Until then a student scored through
   `mteb_run.py` sees unprompted input. Training without prompts (`query_prompt: ""`,
   `document_prompt: ""`) is possible but is a recipe decision.
2. **Stage A batch size.** The plan sets the stage A batch from the throughput test (LEAF: small
   batches suffice for embedding matching), but also requires every InfoNCE term to reach an
   effective batch of 512, and stage A contains InfoNCE. One batch size serves all stage A terms;
   the default is 512, and the trainer warns when an active InfoNCE term runs below 512.
3. **"Score KL kept" in S2.** Read as: S2 keeps the routed teacher's score KL and replaces S1's
   score KL from the base with embedding matching to the base (so `self_kl` is off in S2, S3, S3b).
4. **Loss weights, temperatures, head learning rate, spread-out weight**: defaults only; the plan
   leaves them to the T9 sweep. The teacher heads start from random initialisation with no
   head-only warm-up.
5. **Family mixing.** Batches follow the natural size of each group (no re-weighting between
   families); the plan's per-repository cap and language weighting (C6) belong to the data build (T7).
6. **Not in this task:** the vocabulary-pruning gate listed under T8 in plan section 9, a run-2 data
   converter for a smoke run on real data, and the GPU throughput run itself.
