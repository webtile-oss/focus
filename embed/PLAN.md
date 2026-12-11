# Plan: a code embedding model for guardd / Webtile Focus (2026-12-09)

Status: plan only. Nothing trained or measured yet. Hardware: RTX 3080 10 GB, 31 GB RAM, 1.3 TB free on /home.

## Baseline to beat (potion-code-16M-v2 model card, CoIR via mteb>=2.10, NDCG@10)

| Model | AVG | CosQA | CodeFeedbackST | CodeFeedbackMT |
| --- | --- | --- | --- | --- |
| CodeRankEmbed 137M (teacher, MIT) | 59.14 | 35.92 | 78.11 | 42.61 |
| potion-code-16M-v2 + BM25 hybrid | 43.36 | 21.39 | 61.10 | 45.38 |
| BM25 | 42.31 | 18.75 | 68.15 | 59.19 |
| potion-code-16M-v2 alone | 39.08 | 24.36 | 53.22 | 38.02 |
| potion-code-16M (v1) | 37.05 | 21.37 | 50.27 | 36.26 |

Potion-code-16M-v2 recipe (card): CodeRankEmbed tokenizer + 43k mined code tokens (about 63.5k vocab); Model2Vec distill to 256 dims with PCA; Tokenlearn on 1.2M CornStack (query, doc) pairs, cosine loss; then MultipleNegativesRankingLoss on 1.2M pairs. CornStack covers 6 languages: Python, Java, JavaScript, Go, PHP, Ruby. No TypeScript.

Licences verified via the Hugging Face API: CornStack apache-2.0, CodeRankEmbed mit, potion-code-16M-v2 mit, Qwen3-Embedding-0.6B apache-2.0, Tokenlearn MIT. jina-code-embeddings-0.5b (the local gitnexus model on :8083) is CC-BY-NC-4.0: do not use it as a teacher or data source for an open-source model.

## Levers, cheapest first

1. Fusion: the published hybrid loses to BM25 alone on CodeFeedbackMT (45.38 vs 59.19) and CodeFeedbackST (61.10 vs 68.15). Tune score normalisation and weights (or weighted RRF) so the hybrid is never worse than either part. guardd ships hybrid anyway.
2. Identifier-aware pre-tokenisation: split camelCase, snake_case and digits before lookup, so "parse config" meets parseConfig.
3. Data: add TypeScript and more Go pairs (JSDoc or docstring to function) from permissively licensed repositories; use CornStack hard negatives in the contrastive stage; scale beyond 1.2M pairs.
4. Teacher: measure Qwen3-Embedding-0.6B on CoIR first; switch teacher only if it beats CodeRankEmbed 59.14.
5. Shape: 256 vs 384 dims, vocab size, int8 quantisation; keep the model at or below about 16 MB int8.

## Gates

- G1 Harness: reproduce potion-code-16M-v2 at 39.08 (within 0.3) and BM25 at 42.31 with our own mteb run, before any training.
- G2 Public: our model alone above 39.08 CoIR average and our hybrid above 43.36, with no drop above 1 point on CosQA, CodeFeedbackST or CodeFeedbackMT versus potion-code-16M-v2.
- G3 Product (FocusBench, private): about 200 natural-language queries over LSP symbols in 3 or more real repositories (TypeScript, Python, Go), each with a known correct symbol. Hybrid recall@10 must beat BM25-only by a margin the owner sets.
- G4 Pi: pure-Go encoder (WordPiece tokeniser plus table lookup), CGO_ENABLED=0, int8; index time and query latency measured on real Pi hardware.

## Rules

- Deduplicate all training data against the CoIR test corpora (exact and near-duplicate hashes). Never train on CoIR or FocusBench test splits. Publish the training data list with the model.
- Expected outcome (estimate, not measured): a static model can plausibly gain 1 to 3 CoIR points over potion-code-16M-v2. It will not approach CodeRankEmbed's 59.14. Most product gain is expected from fusion, identifier splitting, TypeScript coverage and LSP symbol units.

## Phases

0. Harness: uv venv with mteb, model2vec, tokenlearn, sentence-transformers; CoIR runs for BM25, potion-code-16M-v2, CodeRankEmbed. FocusBench builder from LSP documentSymbol output.

1. Levers 1 and 2 on the existing potion-code-16M-v2 weights (no training).
2. Reproduce the potion recipe from the published featurised datasets (minishlab/tokenlearn-cornstack-*-coderankembed-v2).
3. Add TypeScript and Go data, hard negatives, ablations.
4. Go encoder and Pi benchmark.
5. Publish MIT weights with a data card and submit MTEB results.

Open owner decision: which repository holds this work (no guardd repository exists yet).

## Revision 2026-12-09 (after the MTEB Code leaderboard screenshots)

- MTEB(Code, v1) has 12 tasks: CoIR's 10 plus CodeEditSearchRetrieval and CodeSearchNetRetrieval. Its scores are not comparable with the CoIR 10-task average used above.
- Same 11 tasks (CodeEditSearchRetrieval missing in every results file), computed from embeddings-benchmark/results: potion-code-16M-v2 41.47; lightonai/LateOn-Code-edge 67.04; codefuse-ai/F2LLM-v2-330M 77.26. LateOn-Code card: BM25 44.41 on 12 tasks.
- LateOn-Code-edge: Apache-2.0, 16.8M params, ModernBERT (hidden 256, 7 layers, vocab 50,370, so about 12.9M of the params are the embedding table), multi-vector with 48 dims per token, doc length 2048. Fine-tuned on CoIR train splits; its pretrain-only version scores 57.50 (card).
- F2LLM-v2-330M: Apache-2.0, 334M params, open training data (codefuse-ai/F2LLM-v2). Teacher candidate, not deployable on a Pi.
- New target: train a single-vector encoder of about 17M params (Ettin-17M class) for the Pi, plus a static model distilled from it for the instant tier. Benchmarks to beat: potion-code-16M-v2 41.47 (static tier) and LateOn-Code-edge 67.04 (transformer tier), on MTEB(Code, v1) and FocusBench.
- Pi costs to measure: about 10 MFLOP per token for the 17M encoder (arithmetic estimate); a multi-vector index costs 48 bytes per token in int8, so single-vector is preferred.

## Revision 2: multiple teachers (2026-12-09)

- Precedent: "Jasper and Stella: distillation of SOTA embedding models" (arXiv 2412.19048) distils several larger embedding teachers into one student with three losses and uses Matryoshka (MRL) to cut dimensions. Margin-MSE (arXiv 2010.02666) distils ranking-score margins across architectures.
- Teachers run one at a time on the RTX 3080 (10 GB cannot hold several); their outputs are cached to disk, then the student trains on all cached targets together.
- Licences checked via the Hugging Face API:
  - Eligible teachers: F2LLM-v2-330M (apache-2.0), Qwen3-Embedding-0.6B and 4B (apache-2.0), papr-embed-code-1-0.6b (apache-2.0), google/embeddinggemma-2 (apache-2.0), UltraBERT-Embed-150M (apache-2.0), harrier-oss-v1-270m (mit), Jasper-Token-Compression-600M (mit), CodeRankEmbed (mit), LateOn-Code (apache-2.0).
  - Excluded: naver/splade-code-06B (cc-by-nc-sa-4.0), jina-embeddings-v5-text-nano (cc-by-nc-4.0), jina-code-embeddings (cc-by-nc-4.0), google/embeddinggemma-300m (Gemma terms), API models (voyage-code-3, gemini-embedding-001).
- Deployable baseline found: codefuse-ai/F2LLM-v2-80M (apache-2.0, 67.97 on MTEB Code, single vector). It is Qwen3-based: hidden 320, 8 layers, vocab 151,936, so about 48.6M of its 80M params are the vocabulary table. Measure it on a Pi before training; the 17M student must beat it on cost against quality.
- Rule: every teacher must earn its place in a leave-one-out ablation on held-out tasks and FocusBench.

## Revision 3: student size 27-37M (2026-12-09)

- Ettin encoder configs (from Hugging Face; the transformer-body sizes are my arithmetic for a ModernBERT layer, 4h^2 + 3hi):
  - 17m: hidden 256, 7 layers. Vocabulary table 12.9M, transformer body about 3.9M.
  - 32m: hidden 384, 10 layers. Vocabulary table 19.3M, transformer body about 12.5M.
  - 68m: hidden 512, 19 layers. Vocabulary table 25.8M, transformer body about 42.3M.
  - 150m: hidden 768, 22 layers. Vocabulary table 38.7M, transformer body about 110M.
- F2LLM-v2 on MTEB(Code, v1), from the leaderboard screenshots; transformer body from config arithmetic:
  - 80M: 67.97 (body 31.5M)
  - 160M: 70.38 (body 61.9M)
  - 330M: 75.74 (body 198M)
  - 0.6B: 77.41 (body 440M)
  - 1.7B: 78.76
  - 4B: 80.15
  - 8B: 80.16
  - 14B: 80.75
- Same-recipe LateOn pair: Code-edge 17M scores 66.64; Code 149M scores 74.12.
- Read: about 1.5 to 2.5 points per doubling of transformer-body size up to about 0.5B, then flattening. Pi compute per token grows linearly with body size. Vocabulary parameters cost RAM, not compute per token.
- Experiment: train 17m, 32m and 68m, plus a 17m body with a larger code vocabulary, on the same recipe and teacher cache. Measure score and Pi cost, and pick the smallest model within about 1 point of the next size up that fits the Pi budget.

## Revision 4: teacher roster and timing (2026-12-09)

Measured on the RTX 3080 (trainbench/results.jsonl). Only about 3 GB of VRAM was free: ComfyUI (pid 224169) holds 3.4 GB and the jina llama-server on :8084 holds 2.4 GB. Runs were short (10 to 12 batches), with inputs padded to 256 tokens and small batches, so these are conservative numbers.

- Teacher F2LLM-v2-330M, fp16: 223.7 texts/s, peak 0.72 GiB.
- Teacher F2LLM-v2-0.6B, fp16: 123.0 texts/s, peak 1.21 GiB.
- Student Ettin-17m, bf16 training step (32-token query plus 256-token doc, batch 32): 1,374.9 pairs/s, peak 0.8 GiB.
- Student Ettin-32m, same step: 696.1 pairs/s, peak 1.64 GiB.
- Student Ettin-68m: out of memory at batch 32 with 3 GB free. Estimated at about 200 pairs/s from its compute ratio.
Roster: 3 core teachers from different model families:

- F2LLM-v2-330M (Qwen3 family; it also covers Qwen3-Embedding and papr)
- google/embeddinggemma-2 (Gemma family)
- UltraBERT-Embed-150M (BERT family)
LateOn-Code is an optional fourth, as a ranking teacher. Qwen3-Embedding-4B is excluded for now: about 8 GB of fp16 weights, which cannot fit alongside the running services.

## Revision 5: audit accepted (2026-12-09)

Source: embed/audit/REPORT.md (Antigravity, verdict go-with-changes). The orchestrator spot-checked six claims against primary sources, and all held:

- The F2LLM-v2 dataset tree contains fever, hotpotqa, arguana and mmarco_* parquet files.
- The UltraBERT-Embed-150M card lists codefuse-ai/F2LLM-v2 and nvidia/embed-nemotron-dataset-v1 among its training data.
- pylate 1.6.0 pins transformers<=5.3.0 and sentence-transformers==5.3.0.
- CodeEditSearchRetrieval results are stored under the "train" split (potion-code-16M-v2 scores 46.47 on it).
- The embeddinggemma-2 card says "Do not use float16" and requires following the Gemma Prohibited Use Policy.
- cornstack-python-v1 totals 307.6 GB (decimal).

Changes in force:

- The corrected MTEB(Code, v1) 12-task scores replace the 11-task ones: potion-code-16M-v2 41.89, BM25 44.41, LateOn-Code-edge 66.64, F2LLM-v2-80M 67.97.
- Gate G2 now separates baselines that fine-tuned on CoIR from zero-shot baselines.
- Never ingest codefuse-ai/F2LLM-v2 as training data. The teacher lineage awaits an owner decision (Option A: clean-data teachers only; Option B: Apache-2.0 weights with documented risk).
- Teachers run in bf16 with each model's own pooling and prompts. Stage 1 aligns vectors through per-teacher projection heads. Stage 2 uses z-scored Margin-MSE, NV-Retriever positive-aware negatives and true MRL over {64,128,256}. Do not use Jasper's triplet loss.
- Static tier: distil it directly from the teachers, not from the student.
- Students: Ettin-17m (primary) and Ettin-32m (stretch), with granite-embedding-small-english-r2 as baseline. The 68m model is dropped.
- Data: 20 to 25 sampled CornStack shards (under 30 GB) plus SHA-256 and MinHash deduplication against all 12 MTEB(Code, v1) corpora and FocusBench.
- Phase 0 kill-gate:
  - Measure on FocusBench and on a real Pi: BM25 with identifier splitting, BM25 plus potion-code, granite-small-r2 and F2LLM-v2-80M.
  - Train only if none of these meets both the quality and the Pi budget.
  - G4 uses GoMLX with its pure-Go backend.
- FocusBench:
  - Rust is added as the 4th language, with 2 permissive repositories per language, split by repository: 4 dev repositories and 4 locked test repositories.
  - Queries come from issues, from commits on undocumented symbols (at least 40% docstring-free) and from lexical-gap questions.
  - Metrics: NDCG@10 and MRR@10 with paired bootstrap confidence intervals.
  - Size: at least 1,200 queries, or a decision margin of at least 3 points.
- Environment:
  - Isolated venv (embed/.venv-ml, no system site packages); pylate is not installed.
  - USE_HUB_KERNELS=0, trust_remote_code=False and HF_HUB_OFFLINE=1 during runs.
  - Every model and dataset is pinned by commit SHA.

## Revision 6: owner decisions (2026-12-09)

- Teacher lineage is Option B (owner Salman, 2026-12-09). The teachers are F2LLM-v2-330M, embeddinggemma-2 and LateOn-Code-pretrain, all Apache-2.0 weights. UltraBERT-Embed-150M is dropped. The licensing risk is accepted, documented and not revisited. Teacher outputs are generated only on CornStack and permissive inputs. codefuse-ai/F2LLM-v2 is never ingested.
- The owner told the orchestrator to address every other audit risk.
- FocusBench repositories (all permissive, split by repository):
  - Dev: spf13/cobra (Go, Apache-2.0), pallets/click (Python, BSD-3), colinhacks/zod (TS, MIT), BurntSushi/ripgrep (Rust, Unlicense).
  - Test: charmbracelet/bubbletea (Go, MIT), encode/httpx (Python, BSD-3), honojs/hono (TS, MIT), clap-rs/clap (Rust, Apache-2.0).
  - Test clones live outside the repository, in ~/.local/share/webtile-focusbench/test-repos.
- FocusBench queries:
  - Primary source: merged pull requests linked to an issue. The query is the human-written issue title, plus the first sentence of the issue body when the title is too short. The qrels are the symbols the PR changed, resolved through the language server at the parent commit, keeping only PRs that touch 1 to 3 symbols.
  - Counts of merged PRs linked to issues (GitHub search, 2026-12-09): cobra 86, bubbletea 95, click 322, httpx 274, zod 260, hono 562, clap 477, ripgrep 82. That is 2,158 in total before filtering.
  - If fewer than 1,200 queries survive the filter, the decision margin is 3 points.

## Revision 7: GPU-time estimate and go-ahead (2026-12-09)

The owner approved training and keeping ComfyUI stopped (about 6.5 GB of VRAM free).

Estimate for 1.2M (query, code) pairs, built from the measured rates in audit/trainbench-results.jsonl. Not yet measured: embeddinggemma-2, LateOn-Code-pretrain, and training with hard negatives.

| Step | GPU hours |
| --- | --- |
| Phase 0: harness check plus FocusBench baselines (BM25 and potion run on CPU) | 0.5 |
| Teacher throughput probe | 0.2 |
| Teacher cache: F2LLM-v2-330M (bf16) | 1.7 |
| Teacher cache: embeddinggemma-2 (bf16) | 2.0 |
| Teacher cache: LateOn-Code-pretrain token vectors (int8, about 28 GB on disk) | 0.8 |
| Hard-negative mining (NV-Retriever, positive-aware) | 0.2 |
| Student 17m: Stage 1 (2 epochs over pairs) plus Stage 2 (1 epoch, 4 negatives) | 1.7 |
| Student 32m: same | 3.4 |
| Leave-one-teacher-out ablations (4 runs of 17m on 250k pairs) | 1.4 |
| Static tier distilled from the teachers | 0.3 |
| Evaluation: MTEB(Code, v1) plus FocusBench, about 6 models | 1.5 |
| Total | about 14 (range 10 to 25) |

The Pi half of the Phase 0 kill-gate cannot be measured, because no Pi is available. Training proceeds on the owner's instruction, and that gate is recorded as unmeasured.

## Revision 8: run 2, beat every measured model (owner, 2026-12-10)

Owner rule: nothing ships unless our model beats every other measured model. The student budget is raised to 65M parameters.

Run 1 findings (RESULTS-run1.md):
- The teachers score only 21 to 26 NDCG@10 on FocusBench dev.
- granite-embedding-small-english-r2 (47.7M, Apache-2.0) is best at 27.70, and 31.07 with BM25.
- CornStack docstring pairs do not match issue-style queries.

Bar (FocusBench decides):
- Our model alone, and our model + BM25, must beat every measured model on FocusBench dev.
- It must then beat them again once on the locked test split.
- MTEB(Code, v1) is reported. It must beat granite-small-r2 (54.43) and potion (41.87). F2LLM-v2-80M (61.69) is a stretch target because it is above the size budget.

Changes for run 2:
1. **In-domain supervised data.**
   - Mine issue-to-changed-symbol pairs from permissively licensed GitHub repositories in Go, Python, TypeScript/JavaScript and Rust, using the FocusBench construction.
   - Exclude the 8 FocusBench repositories and their forks.
   - Hold out about 10% of the mined repositories as a larger dev set ("dev-large") to reduce noise. The official test split stays locked.
2. **Teacher screening on FocusBench dev before any distillation.** Candidates: embedding models and cross-encoder rerankers with permissive licences that fit about 6 GB of VRAM in bf16. Keep the top 2 or 3.
3. **Students up to 65M parameters:**
   - granite-small-r2 fine-tuned (the primary candidate, since it starts from the best model);
   - ettin-encoder-32m distilled (secondary).
   - ettin-68m is over budget.
4. **Loss.** InfoNCE on real issue-to-symbol labels with same-repository hard negatives (positive-aware), plus teacher Margin-MSE as an auxiliary loss. Mix in CornStack with docstring dropout for generality.
5. **Selection bias.** Teacher choice and hyperparameters are tuned on dev and dev-large only. The winner is checked once on test with `--final`.

## Revision 9: owner ship bar and scan decision (2026-12-10)

- **D1 settled (ship bar):** our model (at most 65M params) must beat **every full-corpus embedding model** on FocusBench (dev, then locked test once) — both alone and with BM25 RRF (current full-corpus bar: `Kwaipilot/OASIS-code-embedding-1.5B` 29.00 / 31.47, `granite-small-r2` 27.70 / 31.07, `BM25-ident` 26.20) — and topple every other embedding model at a smaller or equal size on MTEB(Code, v1) (beat `granite-small-r2` 54.43, `potion-code-16M-v2` 41.89). Pool rerankers (`mxbai` 37.61 / 34.77) are teachers and upper-bound reference only, not full-corpus competitors.
- **D2 settled (owner 2026-12-10):** no PII/secret scan on mined issue text; keep the 15 MPL-2.0 repositories in the training set (include repo/commit attribution list in the model card if weights are published; keep raw `train.parquet` private unless MPL-2.0 notices are attached).
- **D3 settled (orchestrator choice, owner delegated 2026-12-10):** keep **pinned HEAD positive text** (matches FocusBench evaluation and `guardd`'s live HEAD index; avoids training on deleted symbols; already active in `run2-20261210-full`).
