# Run 3 audit and plan: beating MTEB(Code, v1) and FocusBench

Written 2026-12-11 by the orchestrator. Status: draft for the owner. Nothing in this file has been run yet.

**`PLAN-RUN3.md` (2026-12-11, target MTEB 85 under 0.3B, Runpod $35 cap) supersedes the plan, targets and budgets in sections 2.2, 4, 5, 6 and 8 of this file.** The findings in section 3 still stand and are mapped to steps in `PLAN-RUN3.md` section 10.

Scope:
- Raspberry Pi accommodation is deferred (owner, 2026-12-11). Gate G5, Pi latency and RAM, and the cgo question are out of scope for this plan.
- The 65M parameter cap from the ship bar (rule `r_393a55a40081`) is still in force until the owner changes it (decision D-3 below).
- Run 2 is not finished. At about 10:20 UTC, stage `08a_ettin_lr1e5` was training. The run-2 MTEB numbers do not exist yet. Every MTEB statement about run 2 below is based on the harness, the training data and the two-task smoke subset, not on a full run-2 MTEB result.

Every number is marked as measured (with its source) or as an estimate. Estimates are not results.

## 1. Where we stand (measured)

FocusBench, NDCG@10, alone / with BM25 (RRF):

| Model | Dev (334 queries) | Dev-large (9,119 queries) | Source |
| --- | --- | --- | --- |
| granite-small-r2, untuned | 27.70 / 31.07 | 26.20 / 29.51 | run 1, run 2 stage 01 |
| OASIS-1.5B (best other full-corpus embedding) | 29.00 / 31.47 | not run | run-2 teacher screen |
| BM25 with identifier splitting | 26.20 | 25.74 | run 1, run 2 |
| **granite-final (run 2, 2 epochs)** | **34.88** [31.05, 38.78] / **36.31** [32.42, 40.07] | **33.45** [32.73, 34.22] / **35.34** [34.58, 36.11] | run 2 stage 07 |
| ettin-32m, lr 1e-4, 1 epoch | not run | 28.48 / 33.25 | run 2 stage 08a |
| mxbai-rerank-base-v2 (pool reranker, not full corpus) | 37.61 / 34.77 | 35.56 / 32.27 | teacher screen, stage 04 |

Paired difference, granite-final minus OASIS-1.5B, FocusBench dev, 334 queries, 10,000 bootstrap resamples (computed 2026-12-11 from the stored per-query scores):
- alone: **+5.87 [+2.59, +9.23]**
- with BM25: **+4.85 [+2.29, +7.45]**

So the dev half of the FocusBench bar is met with a paired test, against the baselines as they were configured. Finding B1 below questions that configuration.

MTEB(Code, v1), 12 tasks, mean NDCG@10:
- granite-small-r2: **54.43 in our harness, 55.84 on the public leaderboard** (results pulled 2026-12-11 with mteb `ResultCache`).
- Run-2 granite-final, two-task smoke subset only: CodeTransOceanDL 32.46 and CosQA 35.45, against untuned 32.70 and 35.48. No movement. Not comparable with a 12-task mean.

## 2. What "topple" means: the targets

### 2.1 FocusBench

| Tier | Requirement | Status |
| --- | --- | --- |
| F1 (ship bar) | Beat every full-corpus embedding model on dev, alone and with BM25, with the lower bound of the paired 95% CI above zero; then again once on the locked test split with `--final` | Dev met against the current bar; test not run; the bar itself needs re-measuring (B1, B5) |
| F2 (stretch) | Our model with BM25 beats the best pool reranker used alone (mxbai 37.61 on dev) | Not met: 36.31 |

### 2.2 MTEB(Code, v1)

Public leaderboard, 12-task means, models with all 12 tasks (pulled 2026-12-11; 68 such models):

| Size class | Model to beat | Score | Licence | Notes |
| --- | --- | ---: | --- | --- |
| ≤65M, single vector | motherlode-code-small-en-v0.1 (33M) | 58.73 | custom | next: granite-small-r2 55.84 (Apache-2.0) |
| ≤65M, any | LateOn-Code-edge (17M, multi-vector) | 66.64 | Apache-2.0 | fine-tuned on CoIR train splits; its pretrain-only version scores 57.50 |
| ≤100M | F2LLM-v2-80M | 67.97 | Apache-2.0 | trained on F2LLM-v2 data, which contains MTEB train splits (embed/audit/REPORT.md B2) |
| ≤160M | NightOwl-CodeEmbedding (151M) | 70.91 | Apache-2.0 | next: F2LLM-v2-160M 70.38, LateOn-Code 74.12 (149M) |

Proposed tiers (decision D-1):
- **M0:** above 55.84 (granite-small-r2 on the leaderboard). This is the current bar, corrected (finding A2).
- **M1:** above 58.73. Best single-vector model at ≤65M.
- **M2:** above 66.64. Best model at ≤65M of any kind.
- **M3:** above 67.97 (≤100M) or 70.91 (≤160M). Requires raising the cap.

## 3. Findings: what went wrong

Severity:
- **Critical:** blocks a target as long as it stands.
- **High:** can invalidate a published claim.
- **Medium:** costs points.
- **Low:** hygiene.

### Summary

| ID | Severity | Finding |
| --- | --- | --- |
| A1 | Critical | We trained for FocusBench only and treated MTEB as a side gate. The two benchmarks do not rank models the same way. |
| A2 | High | The MTEB bar (54.43) comes from our harness, which truncates inputs at 512 tokens. The leaderboard number is 55.84. |
| A3 | Critical | The models we must beat on MTEB at ≤100M were trained on MTEB train splits. Our plan forbids training on CoIR. |
| A4 | Medium | The 65M cap was set for the Pi, and the Pi is now deferred. |
| B1 | High | FocusBench baselines ran with generic prompts. One baseline (bge-code-v1, 3.80) is clearly misconfigured. |
| B2 | High | FocusBench is smaller and narrower than the plan required: 819 queries, issue text only, one repository per language per split. |
| B3 | High | FocusBench and the training data come from the same generator. No independent benchmark checks the result. |
| B4 | High | Overlap between the locked test split and the training data has not been checked. |
| B5 | Medium | Several strong small models were never measured on FocusBench, so "every model" means "the 14 we ran". |
| B6 | Medium | Four repositories hold 35.6% of dev-large queries, and selection used the pooled mean. |
| B7 | Low | Paired tests against the bar are not part of the pipeline output. |
| C1 | Medium | Training truncates queries at 128 tokens and documents at 384. Evaluation uses 512 for both. |
| C2 | Medium | Positives come from pinned HEAD, but mined negatives come from PR-time snapshots. |
| C3 | Medium | Every changed symbol counts as a positive. Labels are not denoised. |
| C4 | Medium | 25% of issue queries and 29.4% of positives were lost at the pin, and the loss was not analysed. |
| C5 | High (MTEB) | The training mix covers 2 of the 12 MTEB task types and 5 programming languages. |
| C6 | Low | No per-repository cap and no language weighting. |
| D1 | High | The teacher loss added nothing. Teachers that are strong on MTEB were not used in run 2. |
| D2 | Medium | One round of hard negatives, mined with untuned models; batch of 128 with 4 negatives per query. |
| D3 | Medium | Learning rate, temperature and batch size of the primary student were never swept. |
| D4 | Low | The second epoch was not selected on dev. |
| D5 | Medium | The secondary student (ettin-32m) is far behind. |
| D6 | Lesson | Run 1 distilled from teachers that scored below the baseline, into a student that started from an MLM checkpoint. |
| E1 | High | MTEB runs only at the very end of the pipeline. Nothing steers toward MTEB during training. |
| E2 | Medium | One iteration is a 15-hour serial pipeline on one GPU, with no fast proxy. |
| E3 | Low | Release blocker `1f193a21` (Go tokenizer) does not change benchmark scores but blocks shipping them. |

### A. Objective and targets

**A1. One benchmark trained, two benchmarks gated. Critical.**
- Evidence: Spearman rank correlation 0.0 between leaderboard MTEB(Code) means and FocusBench dev alone, over the 11 models measured on both (bge-code-v1 excluded as broken). Examples:
  - F2LLM-v2-80M: 67.97 MTEB, 18.98 FocusBench.
  - LateOn-Code: 74.12 MTEB, 23.37 FocusBench.
  - granite-small-r2: 55.84 MTEB, 27.70 FocusBench.
  - The two-task smoke subset of run 2 shows no MTEB movement.
- Consequence: run 2 will most likely land near granite's MTEB score (estimate). Gains on FocusBench do not carry over to MTEB.
- Fix: one model trained on both objectives at once (Phase 2), with an MTEB signal during selection (E1).

**A2. The MTEB bar was set with a truncated harness. High.**
- Evidence: `eval/mteb_run.py` defaults to `--max-length 512`. granite-small-r2 per task, ours minus leaderboard:
  - CodeFeedbackMT: **−7.70**
  - CodeTransOceanContest: **−5.50**
  - The other 10 tasks: within −0.93 to +0.24.
  - Mean: 54.43 against 55.84.
  - Both large gaps are on long-input tasks.
- Consequence:
  - The bar was 1.41 points too low.
  - Our student would be scored with the same truncation, so its number would not be comparable with the leaderboard.
  - No leaderboard claim is possible until this is fixed.
- Fix: score at each model's maximum context (8,192 for granite-small-r2), and gate the harness on reproducing the leaderboard (Phase 0.1).

**A3. "Topple MTEB" conflicts with our own data rule. Critical, owner decision.**
- Evidence:
  - PLAN.md: "Never train on CoIR or FocusBench test splits."
  - The leaders at ≤100M were fine-tuned on CoIR train splits: LateOn-Code-edge gained +9.14 from CoIR fine-tuning, and F2LLM-v2-80M was trained on F2LLM-v2 data, which contains MTEB train splits.
  - The best zero-shot reference points: LateOn-Code-edge-pretrain 57.50, granite-small-r2 55.84.
- Consequence: under the current rule, M2 and M3 are unlikely (estimate: below a 20% chance for M2).
- Fix: decision D-2. Either allow licence-checked, disclosed train splits, or limit the claim to zero-shot models.

**A4. The size cap came from the Pi. Medium, owner decision.**
- The 65M cap exists for Pi latency and RAM.
- With the Pi deferred, the cap now only limits what we can beat on MTEB.
- Decision D-3.

### B. Measurement

**B1. FocusBench baselines may be under-prompted. High.**
- Evidence (`eval/focus_eval.py`):
  - F2LLM-v2 models get "Given a question, retrieve passages that can help answer the question."
  - OASIS, Qwen3-Embedding and the other card-config models get their card's default prompt.
  - bge-code-v1 gets "Given a web search query, retrieve relevant code…" and scores **3.80** alone. That is not a credible score for a 1.5B code model; it points to a pooling, padding or prompt fault.
  - No baseline was given a task instruction such as "Given a GitHub issue, retrieve the code symbol that must change."
- Consequence:
  - The bar may be understated for instruction-tuned models.
  - A reviewer would rightly reject a win measured against mis-prompted baselines.
  - If a baseline jumps by more than about 6 points, the FocusBench claim falls (the paired margin over OASIS is +5.87).
- Fix (Phase 0.3):
  - Write one task instruction now, before seeing any results.
  - Score each instruction-tuned baseline with both its card prompt and the task instruction; the bar is the better of the two.
  - Diagnose bge-code-v1, or exclude it with a written reason.

**B2. FocusBench is too small and too narrow. High.**
- Evidence:
  - Dev 334 plus test 485 makes **819 queries**. PLAN.md Revision 5 required at least 1,200, or a decision margin of at least 3 points.
  - All queries are issue text. Revision 5 also called for commit messages on undocumented symbols and lexical-gap questions.
  - Each split has one repository per language.
  - Per-repository confidence intervals are wide: ripgrep spans [19.86, 45.92].
  - ripgrep gained **+0.00** from fine-tuning (32.19 to 32.20), while Rust repositories in dev-large gained 9 to 15 points (tokio +8.88, sccache +14.95, delta +11.61). A one-repository-per-language split therefore says little about a language.
- Consequence: a single test run on 485 queries from 4 repositories carries a confidence interval of about ±3 points (estimate) and represents each language with a single repository.
- Fix: decision D-5. Expand dev and test before the first `--final` run; test has never been scored, so expanding it blind keeps it clean.

**B3. The benchmark and the training data share one generator. High.**
- Evidence: training pairs are mined with the same issue-to-changed-symbol construction that builds FocusBench (BUILD2.md section 2). The run-2 gain may partly come from learning how that construction labels symbols, rather than from better search.
- Consequence: the FocusBench claim is in-distribution. No independent benchmark checks it.
- Fix: decision D-6. Add an independent function-level localization set, for example one derived from SWE-bench Verified. Its licence and its repository overlap with training are not verified yet.

**B4. Test overlap with training is unchecked. High.**
- Evidence: BUILD2.md section 9.5 lists the FocusBench test repository-name overlap as not checked. clap, httpx, hono and bubbletea are widely forked and vendored.
- Consequence: the one-shot test result could be contaminated, with no way to tell afterwards.
- Fix (Phase 0.6): check repository names, forks, vendored copies, and MinHash of the test corpus against all training documents. Hashes only, so no test query is read.

**B5. The bar is missing models. Medium.**
- Never run on FocusBench:
  - LateOn-Code-edge
  - F2LLM-v2-160M
  - harrier-oss-v1-270m
  - granite-embedding-97m-multilingual-r2
  - bekko-embedding-v1-a8m
  - UltraBERT-Embed-150M (evaluation only, never as a teacher)
  - motherlode-code-small (evaluation only, custom licence)
- Consequence: "beats every full-corpus embedding model" is not yet true as worded.
- Fix (Phase 0.4): run every model that loads without `trust_remote_code` and fits 10 GB.

**B6. Selection is dominated by four repositories. Medium.**
- Evidence: in dev-large, yt-dlp (1,009), angular/components (814), vuejs/core (771) and pytorch-lightning (655) hold **3,249 of 9,119 queries (35.6%)**. Selection used the pooled NDCG.
- Three repositories got worse after fine-tuning: sindresorhus/np −6.71 (18 queries), infracost −3.21 (82), msw −3.10 (17).
- Fix: select on the per-repository macro mean, and report the pooled mean next to it.

**B7. Paired tests are not in the pipeline. Low.** The paired CIs against OASIS in section 1 were computed by hand. `summarize2.py` should print paired CIs against every bar model.

### C. Data

**C1. Length mismatch between training and evaluation. Medium.**
- `run2/train.py` uses `--max-q-len 128` and `--max-d-len 384`; evaluation truncates both to 512.
- Issue bodies often run past 128 tokens, so the model never trained on the text it is scored on.
- Fix: train with queries and documents up to 512 tokens. GradCache keeps memory flat; it costs time (estimate: 1.5 to 2 times longer per step).

**C2. Positives and negatives come from different times. Medium.**
- Positives are taken at pinned HEAD (D3). Mined negatives are stored as text from PR-time snapshots and cannot be resolved at the pin (BUILD2.md 9.5).
- Code age could separate positives from negatives, giving the model a shortcut. This was not measured.
- In evaluation, every candidate comes from HEAD.
- Fix: draw negatives from the pinned corpus, the same distribution the evaluation uses.

**C3. Labels are not denoised. Medium.**
- Every symbol a PR changed counts as relevant, including incidental edits: renames, imports, formatting and test helpers.
- The 0.95 positive-aware filter removes false negatives only; it does nothing about false positives.
- Fix: drop positives in test files, and positives whose change is import-only, rename-only or whitespace-only. Fix the rule before training, not after looking at results.

**C4. Data lost at the pin was never analysed. Medium.**
- 24,366 issue queries (25%) and 45,531 positive keys (29.4%) were dropped because the symbol no longer exists at HEAD.
- The loss was not broken down by language or repository, so a bias toward stable code is possible.
- Fix: report the loss by language and repository. Optionally keep the PR-time positive text as a second view.

**C5. The training mix barely touches what MTEB measures. High for MTEB.**
- MTEB(Code, v1) covers:
  - text-to-SQL
  - code translation (contest and deep-learning code)
  - multi-turn code feedback
  - StackOverflow question answering
  - APPS problem-to-solution
  - code editing
  - CodeSearchNet, which includes Java, PHP and Ruby
- Our mix covers issue-to-symbol, plus CornStack docstring-to-code in 5 languages (Go, Python, TypeScript, JavaScript, Rust).
- Java, PHP, Ruby, C++, C# and SQL are absent.
- Fix: Phase 1.5.

**C6. No per-repository cap and no language weighting. Low.**
- The top 10 repositories hold 13.0% of issue queries (rust-clippy alone has 1,330).
- Rust has the most queries (18,130), so data volume does not explain the ripgrep result.
- Fix: cap each repository's share and weight the sampling.

### D. Training

**D1. Teacher distillation contributed nothing. High.**
- Evidence: dev-large alone, with versus without teacher loss: r00 33.41 vs 33.39; r03 33.85 vs 33.92.
- The FocusBench teachers (pool rerankers, about 35 to 37) are only 1 to 4 points above the student, so their margin signal is close to the InfoNCE labels.
- They were scored in bf16, on only 4 negatives per query.
- The teachers that are strong on MTEB (embeddinggemma-2 77.88, F2LLM-v2-330M 75.74, both allowed under option B) were not used in run 2.
- Fix:
  - Drop the reranker Margin-MSE unless an ablation shows a gain.
  - Distil from MTEB-strong embedding teachers on in-batch similarity matrices instead (Phase 2.1).

**D2. Hard negatives are weak. Medium.**
- One round, mined with BM25 and untuned granite.
- Effective batch of 128 queries with 4 negatives each; in-batch negatives drawn across repositories are easy.
- Fix:
  - A second mining round with granite-final over the pinned corpus.
  - Batches drawn from a single repository or task, so in-batch negatives are hard.
  - A larger effective batch (512 or more, through GradCache).

**D3. The primary student's main hyperparameters were never swept. Medium.**
- Learning rate 1e-4, temperature 0.05 and batch 128 were fixed.
- The sweep varied only the CornStack ratio and the teacher weight, and its spread (33.39 to 33.92) lies inside the confidence interval of about ±0.75.
- So the sweep winner is effectively a tie.

**D4. The epoch count was not selected. Low.** Two epochs gave 33.45 alone and 35.34 with BM25; one epoch (r03-l0) gave 33.92 and 35.03. Both differences are within noise. The second epoch cost about 1 GPU-hour and was not chosen on dev.

**D5. The secondary student is weak. Medium.**
- ettin-32m scored 28.48 / 33.25 on dev-large at lr 1e-4, against granite-final's 33.45 / 35.34. It starts from an MLM checkpoint with no retrieval pretraining.
- Fix: either drop it, or distil it from the run-3 winner if a model below 48M is still wanted.

**D6. Run 1 lessons (already corrected in run 2).**
- Run 1 distilled from teachers that scored 21 to 26 on FocusBench, below granite's 27.70.
- Its student started from an MLM encoder (ettin-17m) instead of the best existing retriever.
- It trained on CornStack docstring pairs, which do not look like issue queries.
- The teacher screen should have come before any training.

### E. Process

**E1. MTEB is measured last. High.**
- Stage 09 runs MTEB only after all training is finished, and the smoke run checks 2 tasks.
- No sweep cell was scored on MTEB, so nothing could steer the run toward it.
- Fix:
  - A fast MTEB proxy (Phase 0.2), scored for every sweep cell.
  - The full MTEB run only for finalists.

**E2. Iterations are slow. Medium.**
- Run 2 took about 15 GPU-hours, serially, on one GPU.
- Each idea costs about a day.
- Fix: proxies (an MTEB subset, a sample of dev-large), and model merging, which needs no training (Phase 2.4).

**E3. The tokenizer release blocker. Low for benchmarks.**
- `1f193a21`: the Go tokenizer merges `"\n\t"` into one token.
- Benchmarks are scored with the Hugging Face tokenizer, so this does not change scores. It does block claiming that the shipped binary reaches those scores.
- Fix it before any release.

### What went right (keep)

- In-domain issue-to-symbol data works: +7.18 FocusBench dev alone over untuned granite, and the win over OASIS is significant in a paired test.
- The reviewed fixes held: double sigmoid, pinned-HEAD positives, decontamination of dev-large, and stale-input fingerprints.
- Starting from the best existing retriever (granite-small-r2) instead of an MLM checkpoint.

## 4. Owner decisions needed

| ID | Question | Recommendation |
| --- | --- | --- |
| D-1 | Which MTEB tier counts as toppled (M0 to M3)? | M2 (best model of any kind at ≤65M, above 66.64). It is a real "first in class" claim and keeps the current cap. |
| D-2 | May we train on MTEB(Code) / CoIR train splits? Each dataset would be licence-checked, decontaminated against every test corpus, and disclosed in the model metadata. | Yes, if D-1 is M2 or higher. The models we must beat did the same. Without it, M1 is the realistic ceiling (estimate). |
| D-3 | With the Pi deferred, keep the 65M cap or raise it to 100M or 150M? | Keep 65M for this run. Raising it moves the target to 67.97 or 70.91 and gives up the small-model story. |
| D-4 | Single-vector only, or is multi-vector allowed? | Single-vector. The product index stores one vector per symbol, and a multi-vector index is 10 to 100 times larger (estimate). |
| D-5 | Expand FocusBench (dev and test) to at least 1,200 queries per split before the first `--final`? | Yes: 3 repositories per language per split, plus commit-message queries on undocumented symbols. |
| D-6 | Add an independent localization benchmark (for example from SWE-bench Verified)? | Yes, as a reported check, not a gate. Licence and repository overlap to be verified first. |
| D-7 | Use embeddinggemma-2 and F2LLM-v2-330M (option B weights) as MTEB distillation teachers? Their outputs on our inputs only; F2LLM-v2 data never ingested. | Yes. This stays within decision `r_c0e4d2e4bbc9`. |

## 5. Plan

GPU jobs run one at a time, as now. Every rule for choosing a model is written down before the run that uses it.

### Phase 0: fix the yardsticks (no training)

| Step | Work | Gate | GPU hours (estimate) |
| --- | --- | --- | ---: |
| 0.1 | MTEB harness at each model's maximum context. Re-score granite-small-r2 and run-2 granite-final. | granite-small-r2 within 0.5 of 55.84 overall and within 1.0 on every task. Otherwise stop: no MTEB claim is possible. | 1–2 |
| 0.2 | MTEB proxy: choose 4 or 5 tasks whose mean best predicts the 12-task mean across the 68 leaderboard models (data already downloaded), subject to running in under 20 minutes. | Spearman of at least 0.9 against the full mean on leaderboard data (target, not measured). | 0.5 |
| 0.3 | Re-run the FocusBench baselines with the fixed task instruction, plus the card prompt; the better score counts. Diagnose or exclude bge-code-v1. Re-run OASIS, Qwen3-Embedding-0.6B and F2LLM-v2 on dev-large. | The bar is re-stated. If any baseline beats granite-final with a paired lower bound above zero, the FocusBench claim is withdrawn until beaten again. | 4–6 |
| 0.4 | Add the missing baselines (B5) on dev and dev-large. | None | 2–3 |
| 0.5 | If D-5: expand FocusBench by building new repositories with the existing builder; test stays hash-locked and unread. | At least 1,200 queries per split (target). | 0 (CPU) |
| 0.6 | Test-overlap audit (B4), hashes only. | Any overlap is removed from training before Phase 2. | 0 (CPU) |
| 0.7 | If D-6: build the independent localization set. | Licence and overlap verified. | 0–1 |
| 0.8 | `summarize` prints paired CIs against every bar model, and pooled plus macro means. | None | 0 |

### Phase 1: data

1. **Second-round hard negatives:**
   - Mine with granite-final over the pinned corpus.
   - Every negative is taken at the pin (fixes C2).
   - Keep the positive-aware filter with its guard.
2. **Positive denoising** with the rule fixed in C3. Report how many positives the rule removes, by language.
3. **Sampling:**
   - Cap each repository's share of queries (proposal: 600; estimate, to be confirmed against the data).
   - Language-balanced sampling.
   - Queries and documents up to 512 tokens (fixes C1).
4. **Loss analysis for C4,** reported only. No change to the data rule without the owner.
5. **MTEB-type data:**
   - **Zero-shot part (always):**
     - Permissive code and text from CornStack in every language it covers, including Java, PHP and Ruby.
     - SQL taken from permissively licensed repositories.
     - Teacher embeddings from embeddinggemma-2 and F2LLM-v2-330M on these inputs (if D-7).
   - **Train-split part (only if D-2):** CoIR / MTEB(Code) train splits whose licences pass a per-dataset check, decontaminated against every MTEB(Code) test corpus and FocusBench (exact and MinHash, as now).
6. **Decontamination** of all new data against the MTEB(Code) test corpora, FocusBench dev, dev-large and the hashed test split.

GPU hours (estimate): 3 to 5. Teacher embeddings are about 1 to 2 hours per million texts per teacher on the 3080 (estimate); negative mining takes about 1 hour.

### Phase 2: training (one multi-task model)

1. **Loss.**
   - InfoNCE on issue-to-symbol, plus α × InfoNCE on MTEB-type pairs, plus β × distillation from the teacher similarity matrices (KL divergence over each batch).
   - Each MTEB task family gets its own query instruction prefix.
   - Reranker Margin-MSE is dropped unless the ablation in step 3 shows a gain (D1).
2. **Batches.**
   - Each batch is drawn from one repository or one task (hard in-batch negatives).
   - Effective batch of 512 queries via GradCache (estimate: fits in 10 GB with the current micro-batches).
3. **Sweep.** About 8 cells, 1 epoch each:
   - learning rate {5e-5, 1e-4, 2e-4}
   - temperature {0.02, 0.05}
   - α {0.5, 1}
   - β {0, 1}

   Each cell is scored on dev-large (macro mean) and on the MTEB proxy.

   Selection rule, written now: maximise the MTEB proxy, subject to dev-large macro NDCG with BM25 being no lower than run-2 granite-final minus 0.5.
4. **Specialists and merging.**
   - From the same starting point, train one FocusBench specialist and one MTEB specialist.
   - Merge them by linear weight interpolation with the weight w in {0.3, 0.5, 0.7}, and select with the same rule.
   - Merging needs no training.
5. **Seeds.** Train the chosen recipe with 2 seeds to measure variance. The choice of epoch count is part of the sweep (fixes D4).
6. **Secondary student (ettin-32m).** Dropped, unless a model below 48M is still wanted. If it is, distil it from the winner.

GPU hours (estimate): 20 to 30. At 512-token queries, one sweep cell is about 2 hours, plus the specialists, the seeds and 3 proxy runs.

### Phase 3: final evaluation (once)

1. Full MTEB(Code, v1), 12 tasks, at full context, for the single chosen model only. Compare it with the leaderboard numbers in section 2.2.
2. FocusBench test with `--final`, once, alone and with BM25, with paired CIs against every bar model.
3. The independent localization set (if D-6), reported only.
4. If the targets are met:
   - A model card with the training-data list, the MPL-2.0 attribution, and a non-zero-shot disclosure if D-2 applied.
   - A results PR to `embeddings-benchmark/results`. The owner merges.
   - Restore GitNexus embedding (`systemctl --user start gitnexus-embed-proxy.service`).

GPU hours (estimate): 3 to 5.

**Total (estimate): 35 to 50 GPU-hours, about 2 to 3 days on the 3080, one job at a time.**

## 6. Expected outcomes and stop rules

These are estimates, not results. Anchors:
- LateOn-Code-edge: 57.50 before CoIR fine-tuning, 66.64 after.
- granite-97m-multilingual-r2: 60.43.
- harrier-oss-v1-270m: 63.44.
- F2LLM-v2-80M: 67.97.

| Scenario | MTEB(Code, v1) (estimate) | Tier likely reached | FocusBench dev alone / with BM25 (estimate) |
| --- | --- | --- | --- |
| Zero-shot, ≤65M, single vector | 57–61 | M0 likely; M1 about even odds; M2 unlikely | 35–38 / 36–39 |
| Train splits, ≤65M, single vector | 62–67 | M1 likely; M2 possible | 35–38 / 36–39 |
| Train splits, ≤150M | 68–72 | M3 possible | 36–40 / 37–41 |

Stop rules:
- **Phase 0.1:** the harness does not reproduce 55.84 within 0.5. Stop all MTEB work until it does.
- **Phase 0.3:** a re-prompted baseline beats granite-final with a paired lower bound above zero. The FocusBench claim is withdrawn, and Phase 2 must beat the new bar.
- **After the first 4 sweep cells:** the proxy gain over untuned granite is below +2 points, and D-2 is "no". Report that M1 or higher is out of reach without train splits, and ask the owner before spending the rest.
- **Multi-task:** it costs more than 1.0 point of dev-large macro NDCG, and merging does not recover it. Report the trade-off; do not hide it.

## 7. Not verified

- How the MTEB leaderboard displays or filters models trained on train splits (zero-shot marking).
- Licences of the individual CoIR / MTEB(Code) train splits.
- The licence of SWE-bench Verified, and its repository overlap with our training data.
- The cause of the bge-code-v1 score (pooling, padding side or prompt).
- Run-2 MTEB results (stage 09 pending).
- Every GPU-hour figure and every expected score in sections 5 and 6.

## 8. Owner target (2026-12-11): first place on MTEB(Code, v1) and a very high FocusBench, under 0.3B parameters

Owner statement (Salman, 2026-12-11): "I need a model that can score very highly in FocusBench and topple 1st place in MTEB, yet remaining comfortably under 0.3B."

This section replaces the targets, decisions, plan and estimates in sections 2.2, 4, 5 and 6. The 65M cap no longer applies to this model; the ceiling is 0.3B parameters.

### 8.1 What first place means (measured, leaderboard results pulled 2026-12-11)

| Rank | Model | Parameters | MTEB(Code, v1) mean | Licence |
| ---: | --- | ---: | ---: | --- |
| 1 | papr-ai/papr-embed-code-1-4b | 4.0B | **81.13** | Apache-2.0 |
| 2 | codefuse-ai/F2LLM-v2-14B | 14.0B | 80.75 | Apache-2.0 |
| 3 | codefuse-ai/C2LLM-7B | 7.7B | 80.75 | Apache-2.0 |
| 4 | Bytedance/Seed1.6-embedding-1215 | not stated | 80.71 | none stated |
| 5 | Qwen/Qwen3-Embedding-8B | 7.6B | 80.69 | Apache-2.0 |
| 14 | **google/embeddinggemma-2** | **271M text backbone** | **77.88** (Google's card reports 78.68) | Apache-2.0 (Gemma 4 licence page) |

- Target: a 12-task mean above 81.13, with a margin, because the top 5 are within 0.44 points of each other and the board moves. Working target: **at least 81.5**.
- The Hugging Face leaderboard page sorts by Borda rank by default, not by mean. Topping the mean does not guarantee first place on that page. We claim first place by mean, and report the Borda rank as it stands on release day.

### 8.2 The only viable base under 0.3B

- embeddinggemma-2 is the only model at or below 0.3B within 4 points of first place.
  - Its card gives 740M total parameters: a 270M text backbone (130M transformer plus a 140M token-embedding table with a 262,144-token vocabulary), plus vision (170M) and audio (300M) encoders that can be left out.
  - Text only, it is about 271M parameters (measured from the safetensors: `language_model.embed_tokens.weight` is 134.2M).
  - It has an 8,192-token context, 768-dimensional output with MRL, mean pooling, and must not run in float16.
- The next models under 0.3B are far behind:
  - LateOn-Code: 74.12, multi-vector.
  - UltraBERT-Embed-150M: 73.30. It was trained on F2LLM-v2 data, which our rules exclude.
  - NightOwl: 70.91.
- Starting from granite-small-r2 (55.84) or any 150M model would need a gain of more than 10 points.
- **"Comfortably under 0.3B": vocabulary pruning (optional).** The 134M token table is half the model. Keeping only tokens seen in English and code (for example 64k of 262k) would bring the text model to about 165M parameters (estimate). This is only allowed if the pruned model loses at most 0.2 points of MTEB and FocusBench before fine-tuning (gate). Pruning also changes the tokenizer that the Go runtime must match (see blocker `1f193a21`).

### 8.3 How hard first place is (measured per-task, leaderboard data)

Per-task scores. The gap row is #1 minus embeddinggemma-2.

| | Apps | CoIR-CSN | Edit | FB-MT | FB-ST | CSN-CC | CSN | TO-Contest | TO-DL | CosQA | SO-QA | Text2SQL |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| papr-embed-code-1-4b (#1) | 92.6 | 89.8 | 80.1 | 95.6 | 90.1 | 95.6 | 92.3 | 93.0 | 35.1 | 40.3 | 96.7 | 72.3 |
| embeddinggemma-2 | 89.3 | 86.9 | 80.5 | 88.2 | 82.1 | 96.6 | 90.8 | 83.7 | 36.6 | 51.3 | 87.3 | 61.1 |
| F2LLM-v2-330M | 83.9 | 85.7 | 59.0 | 93.0 | 88.6 | 89.7 | 88.6 | 87.9 | 36.9 | 39.4 | 92.0 | 64.3 |
| gap (#1 − gemma) | +3.3 | +2.9 | −0.4 | +7.4 | +8.0 | −1.0 | +1.5 | +9.3 | −1.5 | −11.1 | +9.4 | +11.2 |

What the table says:
- **If one model matched the best model under 0.3B on every task, it would average 80.57, still below 81.13.** First place therefore requires new records for this size on several tasks.
- Taking embeddinggemma-2's scores and swapping in F2LLM-v2-330M's on the tasks where it is better gives 79.86. F2LLM-v2-330M is a 334M model trained on MTEB train splits, so this is a stand-in for "gemma plus train-split fine-tuning" (estimate).
- The gap sits almost entirely in six tasks that have public train splits: Text2SQL, SO-QA, TO-Contest, FB-ST, FB-MT and Apps. Small models fine-tuned on those splits score high on exactly these tasks: F2LLM-v2-330M reaches 93.0 on FB-MT and 92.0 on SO-QA.
- embeddinggemma-2 has an outlier strength to protect: CosQA 51.3, against 40.3 for #1. Losing it costs about 0.9 points of the mean.
- **Chance of beating 81.13 (my judgement, not a measurement): about 25 to 40%** with everything in 8.4. Below 5% without MTEB train splits. Lower again for first place by Borda rank.

### 8.4 Method

1. **Base:** the embeddinggemma-2 text backbone (vision and audio removed). Optionally vocabulary-pruned, behind the gate in 8.2.
2. **MTEB(Code) train splits (required).**
   - Fine-tune on the public train splits of the gap tasks (Apps, CodeFeedback MT and ST, StackOverflowQA, SyntheticText2SQL, CodeTransOcean, CodeSearchNet, CosQA).
   - Each dataset is licence-checked first.
   - Everything is decontaminated against every MTEB(Code) test corpus and FocusBench (exact plus MinHash).
   - The training data is disclosed in the model metadata, so the leaderboard shows the model as not zero-shot.
3. **Teacher distillation from a 4B to 8B Apache-2.0 embedder.** Candidates: Qwen3-Embedding-8B (80.69), papr-embed-code-1-4b (81.13) or C2LLM-7B (80.75); their training-data terms are to be checked. The teacher scores each query against its positive and its hard negatives, and the student learns those scores (KL over the score lists) on top of InfoNCE. An 8B teacher in bf16 needs about 16 GB for weights, so this step needs a rented 40 to 80 GB GPU.
4. **Hard negatives** mined by the teacher from each task's own corpus, with false-negative filtering (the positive-aware rule with its guard).
5. **Per-task query instructions**, declared in the model metadata so MTEB applies them. embeddinggemma-2 was already trained with task prefixes.
6. **FocusBench in the same model:**
   - The run-2 issue-to-symbol data, corrected as in Phase 1 of section 5: negatives at the pin, denoised labels, 512-token queries.
   - Distillation from mxbai-rerank-base-v2 on FocusBench-domain pairs only.
7. **Protecting what the base already does well (CosQA, Edit, CSN-CC, TO-DL):**
   - Self-distillation from the frozen original embeddinggemma-2 on general code and text.
   - At the end, linear weight interpolation between the fine-tuned and the original weights (several weights tried, chosen by the written rule).
8. **Lengths:** train at 1,024 to 2,048 tokens; evaluate at 8,192, the model's maximum (fixes A2).
9. **Selection rule, written before any run:** maximise the MTEB proxy (Phase 0.2), subject to FocusBench dev-large macro NDCG with BM25 being at least run-2 granite-final's 35.34. The full MTEB run only for finalists. FocusBench test `--final` once.

### 8.5 FocusBench target

- **Required:** beat every full-corpus embedding model on dev, after the baselines are re-prompted (B1) and the missing ones added (B5), with paired 95% lower bounds above zero, alone and with BM25. Then once on test.
- **Stretch:** above the mxbai pool reranker used alone (37.61 on dev).
- **Expected (estimate):** 36 to 41 alone on dev. embeddinggemma-2 starts at 26.38 (granite started at 27.70 and gained 7.18 from run-2 data). A 270M model should gain at least as much, but the MTEB training pulls in another direction (A1), so this is uncertain.

### 8.6 Decisions needed from the owner

| ID | Question | Recommendation |
| --- | --- | --- |
| E-1 | Allow MTEB(Code) train splits, licence-checked, decontaminated and disclosed (the model shows as not zero-shot)? | Yes. Without them first place is below 5% (estimate). Every model above 80 that discloses its data trained on such data. |
| E-2 | Use embeddinggemma-2 as the base of a published model? Its card links Apache 2.0 through the Gemma 4 licence page; the earlier audit noted Gemma use-policy text in the README. | Yes, after reading the Gemma 4 licence page in full and recording what a derivative must carry. |
| E-3 | Add a 4B to 8B teacher outside lineage B (Qwen3-Embedding-8B preferred)? This changes rule `r_c0e4d2e4bbc9`. | Yes, Qwen3-Embedding-8B, after checking its card's data terms. **Settled 2026-12-11 in `PLAN-RUN3.md` section 0, item 6:** papr-embed-code-1-4b main, F2LLM-v2-4B optional second; rule `r_c0e4d2e4bbc9` edited to match. |
| E-4 | Rent a 40 to 80 GB GPU for teacher scoring (about 10 to 30 GPU-hours, estimate; price not checked)? | Yes. The 3080 cannot hold an 8B teacher in bf16. |
| E-5 | Stop run 2 now? Its remaining stages train and score ettin-32m, which this plan drops, and run MTEB with the truncated harness. | Yes, stop it and use the GPU for Phase 0. Rerunning the same command resumes at the first missing marker if needed. |

### 8.7 Plan and budget (estimates)

| Phase | Work | Where | GPU hours (estimate) |
| --- | --- | --- | ---: |
| 0 | Fix the MTEB harness (8,192 tokens). Gate: reproduce granite-small-r2 55.84 and embeddinggemma-2 77.88 (or the card's 78.68) within 0.5. MTEB proxy. Re-prompted FocusBench baselines; embeddinggemma-2 on dev-large. Optional vocabulary-pruning test. | 3080 | 8–12 |
| 1 | Licence inventory of the train splits; decontamination; FocusBench data fixes. | CPU | 0 |
| 2 | Teacher scores and hard negatives for all training queries. | rented GPU | 10–30 |
| 3 | Sweep, about 6 cells, 1 epoch each, scored on the proxy and dev-large. | 3080, or rented | 30–60 |
| 4 | Final training, 2 seeds; weight interpolation with the base. | 3080, or rented | 15–25 |
| 5 | Full MTEB at 8,192 tokens and FocusBench test, each once. | 3080 | 4–6 |

**Total: about 70 to 130 GPU-hours, roughly 4 to 7 days of wall time with one job at a time (estimate).**

Throughput for a 270M model at 1,024 tokens on the 3080 has not been measured. Phase 0 measures it before any long run.

Stop rules:
- Phase 0: if the harness cannot reproduce embeddinggemma-2 within 0.5, there is no first-place claim until it does.
- After the first 3 sweep cells: if the proxy predicts a full mean below 79.5 (estimate threshold, to be set from the proxy's error once Phase 0 has measured it), report to the owner before spending the rest.
- If FocusBench dev-large with BM25 falls below 35.34 and weight interpolation cannot recover it, report the trade-off. Do not ship a model that loses FocusBench to win MTEB.

### 8.8 Owner answers (2026-12-11, second message) and what changes

Owner: "Can't rent, I'm willing to wait the time needed to train. Let's aim for 81.5. For E-1, isn't this overfitting? Stop run 2."

**Run 2 stopped** at about 10:52 UTC (`systemctl --user stop webtile-embed-run2.service`).
- Markers present: stages 00 to 07, plus `08a_ettin_lr1e4` and `08a_ettin_lr1e5`.
- Not run: `08a_ettin_lr5e5` (partly trained, discarded), `08b`, `08`, `09_mteb` and `10_summary`.
- Rerunning the same command resumes at the first missing marker. That is not planned, because the ettin stages are dropped and stage 09 used the truncated harness.

**No rented GPU (E-4: no).** Consequences:
- The teacher must run on the 3080.
  - The card has 10,240 MiB; the desktop session uses about 1,600 MiB (measured 2026-12-11), which leaves about 8,600 MiB.
  - A 4B model in bf16 needs about 8,040 MB for its weights alone (estimate: 4.02B parameters × 2 bytes).
  - Options, in order:
    1. Run bf16 with GPU-using desktop apps closed during the teacher pass. Discord, Brave and Antigravity together hold about 710 MiB. This needs the owner's agreement.
    2. Move the last few layers to the CPU (slower).
    3. Int8 weight-only. This changes the teacher's scores slightly; measure the difference against bf16 on 1,000 pairs, the same way as finding M4 in BUILD2.md.
- **The teacher is a bi-encoder, so each text is embedded once,** and every query–document score is then a dot product. Cost grows with the number of texts, not the number of pairs. Vectors are stored on disk in fp16 (estimate: 1 million texts × 2,560 dimensions × 2 bytes ≈ 5.1 GB).
- **Teacher: papr-embed-code-1-4b** (E-3, settled 2026-12-11 in `PLAN-RUN3.md` section 0, item 6).
  - It is the current first-place model.
  - It is Qwen3-Embedding-4B further trained on the train splits of 8 of the 10 CoIR tasks, plus SciFact. Its card states that no test split was used and that its MTEB metadata declares this training data.
  - Licence: Apache-2.0.
- Optional: the MacBook Air could embed part of the corpus with the same teacher as a separate job. Its throughput is not known. Only if the owner wants it.
- **Budget, everything local (estimate): 100 to 250 GPU-hours, which is 1 to 3 weeks of wall time.** This replaces the table in 8.7. Throughput of the teacher and of the 270M student on the 3080 is measured in Phase 0 before any long run.

**Target 81.5.** Measurement noise is large compared with the margin:
- papr's card reports that its SyntheticText2SQL score moves between 65 and 72 for the same weights, depending on batch size and hardware. The corpus contains near-identical SQL answers, so floating-point ties decide the order.
- That one task can move the 12-task mean by up to about 0.6 points. A lead of 0.37 over 81.13 could be noise.
- Fixes:
  - Also run papr-embed-code-1-4b through our harness (same mteb version, same GPU, bf16), and claim first place only if we beat it there and against its leaderboard number.
  - Report the mean both with and without SyntheticText2SQL.

**E-1: is training on the train splits overfitting?** Not in the usual sense, but it has real risks.
- Overfitting usually means memorising training examples and failing on unseen ones. The train and test splits are disjoint, so a test score after train-split training still measures performance on unseen examples.
- What it does change is what the score means. The score becomes in-domain: the model has seen these exact task formats, so MTEB no longer measures how well it handles code retrieval it was never trained for. That is why the leaderboard records training data.
- The current first-place model did exactly this (its card says "CoIR is therefore mostly an in-domain result for this model, not a zero-shot one"). Its card also shows the cost: on retrieval tasks it was not trained on, it dropped against its own base (TREC-COVID −5.96, SciDocs −2.87, ArguAna −2.51, FiQA −2.13).
- Real overfitting can still enter in three ways. Each gets a guard:
  1. **Leakage between train and test splits** (near-duplicate items).
     - Guard: decontaminate every training text against every MTEB(Code) test query and document, exact and MinHash, and report the counts.
  2. **Choosing the model by its test score.**
     - My earlier plan did this (the Phase 0.2 proxy used MTEB test tasks). It is withdrawn as a selection tool.
     - Selection now uses validation slices held out from the train splits (official dev splits where they exist, otherwise 5% per task), plus FocusBench dev-large.
     - The MTEB test runs once, on the single chosen model. Reproduction runs on public models in Phase 0 do not count against this.
  3. **Specialising so far that real use gets worse.**
     - Guard 1, canary tasks: three MTEB(Code) tasks get no training data at all — CosQA, CodeEditSearchRetrieval and CodeTransOceanDL. These are tasks where embeddinggemma-2 already matches or beats first place. If any of them falls by more than 1 point against the base, the model is forgetting, and we blend back toward the base weights.
     - Guard 2, FocusBench: it is our real use case. It must not fall below its floor.
     - Guard 3, general retrieval: report a few non-code retrieval tasks we never train on (NFCorpus, FiQA2018, ArguAna, TREC-COVID), the same check papr's card used.
- The training data is disclosed in the model metadata, as papr did.
- Recommendation: approve E-1 with these guards. Without the train splits, first place is below 5% (estimate).

**Phase 0.1 has started** (it needs no decision):
- `eval/mteb_run.py` now defaults to each model's own maximum input length, capped at 8,192 tokens, and uses token-budget batching (`--token-budget`, default 32,768 padded tokens per batch).
- `eval/focus_eval.py` encoders accept both options; FocusBench keeps its 512-token default.
- Smoke check with granite-small-r2:

  | Task | New harness | Leaderboard | Old 512-token harness |
  | --- | ---: | ---: | ---: |
  | CodeTransOceanContest | 77.78 | 77.63 | 72.14 |
  | CosQA | 35.48 | 35.58 | 35.48 |

- The full 12-task run is in progress (unit `webtile-phase0-mteb-granite`, log `runs/phase0/mteb-granite-ctx8192.log`).

### 8.9 Renting on Runpod for the teacher step only (proposal, 2026-12-11)

Owner question: what would be rented, how much it costs, and how to keep the spend low. Runpod is set up (skills plus MCP, OAuth). The account is prepaid with a balance of $0.00, and no pods exist (both checked 2026-12-11). Rule `r_9a663f7b5dd9` (no rented GPUs) still stands until the owner changes it.

**What is rented:** one on-demand Secure Cloud GPU Pod.
- It is a container on a machine with one GPU, billed per second, with a temporary container disk.
- No network volume and no Serverless. Serverless costs 2.8× the Pod rate for an RTX A5000 ($0.75 against $0.27 per hour) and 1.7× for an L40S ($1.89 against $1.09).
- Community Cloud showed no availability for the useful cards on 2026-12-11, and Runpod no longer accepts new Community hosts. Spot (interruptible) Pods exist only through the GraphQL API; neither the MCP nor `runpodctl` can create them, and their price was not visible.

**Rental scope:** the teacher pass only, i.e. papr-embed-code-1-4b embedding every training query and candidate document once. Training the student stays on the 3080.

**Measured work (run-2 data, `runs/run2-20261210-full/data/`):**
- 133,104 queries (10.5M characters).
- 1,085,040 candidate documents (761.1M characters). These are the documents referenced as positives, mined negatives or retrieved negatives, out of 1,937,496 in total, so scoring only candidates removes 45% of the characters.

**Estimated total including new work:** about 0.5 to 0.9 billion tokens.
- The run-2 data above: about 0.22 billion tokens, assuming about 3.5 characters per token (not measured).
- Second-round mining: plus 0.1 to 0.2 billion.
- MTEB train splits, capped per task: plus 0.15 to 0.5 billion.
- Compute: about 8 GFLOP per token (2 × 4.02B parameters).

**Price per job** (live Secure Cloud on-demand prices 2026-12-11; dense BF16 peaks from NVIDIA datasheets; 40% utilisation assumed; 0.7 billion tokens):

| GPU | $/h | Dense BF16 TFLOPS | Hours (estimate) | Cost (estimate) | Availability 2026-12-11 |
| --- | ---: | ---: | ---: | ---: | --- |
| RTX A5000 24 GB | 0.27 | 111 | 35 | $9.5 | LOW (CA-MTL-1) |
| L40S 48 GB | 1.09 | 362 | 11 | $11.7 | LOW |
| A40 48 GB | 0.59 | 150 | 26 | $15.3 | LOW |
| H100 SXM 80 GB | 4.39 | 989 | 4 | $17.3 | HIGH |
| RTX 4090 24 GB | 0.89 | 165 | 24 | $21 | LOW |
| A100 SXM 80 GB | 2.19 | 312 | 12.5 | $27 | HIGH |
| Local RTX 3080 (for comparison) | 0 | 59.5 | 65 if the model fit; 100 to 200 with int8 or offload | $0 plus electricity | n/a |

- The 3080 cannot hold the 4B teacher in BF16 next to the desktop (8.04 GB of weights, about 8.6 GB free). Renting therefore saves about 4 to 8 days for about $10 to $15 (estimate).
- The A5000 figure: one source lists A5000 BF16 at 55.5 TFLOPS (a GeForce-style half rate with FP32 accumulate), while TechPowerUp and Runpod's guide list 111. The pilot settles it.

**How the spend is kept low:**
1. **Rent the teacher pass only;** train the student locally. A rented training run would cost about $50 to $65 (rough estimate) and is not proposed.
2. **Cut tokens before renting:**
   - Score only the candidate documents (measured −45%).
   - Remove exact duplicate texts.
   - Cap inputs at 512 tokens.
   - Cap the MTEB train splits per task.
3. **Maximise tokens per dollar:**
   - Use vLLM's embedding mode, which packs sequences and wastes nothing on padding, in BF16, with inputs sorted by length.
   - Compute teacher scores for the candidate pairs on the pod.
   - Download vectors and scores; Runpod charges nothing for ingress or egress.
4. **No idle time:**
   - The job script is built and tested on the 3080 with 1,000 texts first, at no cost.
   - Use a stock image, so there is no image build.
   - The job starts on boot, downloads the model from Hugging Face, and writes results in shards; a local watcher pulls each shard as it finishes.
   - The pod is terminated through the MCP as soon as the last shard is home.
   - A watchdog terminates it if no shard arrives for 20 minutes, and a hard runtime limit applies.
   - Container disk only, so nothing is billed after termination. A 50 GB container disk costs about $0.007 per hour.
5. **Pilot first:** 15 to 20 minutes on one A5000 and one L40S, about $0.10 to $0.40 together. Measure tokens per second, then pick the cheapest card per token.
6. **Hard cap:**
   - Add only the budget as prepaid credit (proposal: $25). Prepaid means spending cannot exceed what is loaded.
   - Enable the low-balance email.
   - At $0, Runpod terminates pods without a network volume and their data is lost. Because shards stream home as they finish, at most the shard in progress would be lost.
   - Deploying needs at least one hour's worth of credit.
7. **Optional, faster:** several pods in parallel cost the same in total (the bill is GPU-hours × price) and divide the wall time, at about $0.05 to $0.10 of start-up overhead per pod.
