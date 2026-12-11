# Webtile Scavenge, run 3: plan (target MTEB(Code, v1) mean 85, under 0.3B parameters)

Written 2026-12-11 by the orchestrator session. This file replaces the plan, targets and budgets in `AUDIT-RUN3.md` sections 2.2, 4, 5, 6 and 8. The findings in `AUDIT-RUN3.md` section 3 still stand, and each one is mapped to a step below.

Every number is labelled as measured (with its source) or as an estimate. Estimates are not results.

**Revision 2 (2026-12-11, approved by the owner):** recipe changes from a review of published work, added to sections 2, 3, 5, 5.1, 6, 7, 8 and 9. Section 12 lists every source, what it measured and how far it transfers to this model. The parameter cap is unchanged.

**Revision 3 (2026-12-11, approved by the owner):** closes gaps a worker would otherwise have to guess at, without changing direction. Added to sections 0, 3, 4, 5, 6, 8 and 9: the teacher decision E-3 is recorded as settled; teacher input length and instructions are fixed, so T6's full pass waits for T8; the MRL rule for the teacher heads; exact-match-only decontamination against the hashed FocusBench test split; a cost check on the MTEB train data before the full pass; G2 calibration on models trained with and without the train splits; and FocusBench as a co-objective in selection.

**This file is the source of truth** for run 3 (owner, 2026-12-11). Team rules, `AUDIT-RUN3.md`, `embed/scavenge/CONTRACT.md` and the Joxo task texts follow it; where one disagrees, this file wins and the other is corrected. When something here is unclear, the owner is asked.

## 0. Owner directions in force (Salman, 2026-12-11)

1. **Targets:**
   - Very high FocusBench.
   - An MTEB(Code, v1) mean of **85**. The first-place target of 81.5 is now the first checkpoint.
   - One model, comfortably under 0.3B parameters.
2. **Raspberry Pi accommodation is deferred.**
3. **Runpod renting is approved with a hard $35 cap.**
   - The account is prepaid. The balance was **$0.00** when checked at 11:20 UTC, so the owner still has to load it.
   - Training stays on the local RTX 3080.
4. **Run 2 is stopped.**
5. **The 0.3B cap stays** (owner, 2026-12-11, after the parameter review in section 2). Added to the plan:
   - distillation by matching the teacher's embeddings, not only its score lists (section 5);
   - a contrastive fine-tuning stage with a spread-out regularizer after distillation (section 5);
   - checkpoint averaging as a default candidate in the sweep (sections 5.1 and 9);
   - vocabulary trimming that funds extra layers, as an escalation only (section 7.5).
6. **Teachers are the ones in section 3** (owner, 2026-12-11, revision 3). This settles `AUDIT-RUN3.md` question E-3: papr-embed-code-1-4b is the main teacher and F2LLM-v2-4B the optional second, replacing the lineage-B-only rule of 2026-12-09 (Joxo rule `r_c0e4d2e4bbc9`, edited to match).

Still open, and blocking the steps named:

| ID | Question | Blocks | Default if unanswered |
| --- | --- | --- | --- |
| E-1 | **Settled 2026-12-11 (owner): yes, including splits whose licence is unknown.** Train splits: Apps 5,000; CodeFeedbackMT 53,106; CodeFeedbackST 125,220; CodeTransOceanContest 561; CodeTransOceanDL 564; SyntheticText2SQL 100,000 (row counts from `data/mteb_train/inventory.json`). CosQA's train split stays excluded (canary, section 4.5). The CodeSearchNet tasks have no train split. Every split is decontaminated and disclosed on the model card, with its licence as found (most CoIR cards state none: recorded as "unknown", risk on the card) | T6 (MTEB part), T7 (MTEB part), T9 | n/a |
| E-2 | Publish a model derived from embeddinggemma-2 (Gemma 4 licence page to be read in full)? | T10 (publishing only) | Training may proceed; publishing waits. |
| E-5b | Share-alike data (StackOverflow content is CC-BY-SA), if T2 finds it in a needed split | T7 | Excluded. |
| D-4 | Single-vector only? | none | Single-vector: the product index stores one vector per symbol, and the leaderboard model must be the shipped model. |
| D-5 | Expand FocusBench to at least 1,200 queries per split before the first `--final`? | T4 step 5 | Not expanded. |

## 1. What 85 means (measured, leaderboard results pulled 2026-12-11, 68 models with all 12 tasks)

- First place today: papr-embed-code-1-4b, **81.13** (4B parameters). **No model scores 85 or more.**
- **Best result per task across all 68 models of any size averages 85.24.** The per-task bests come from 14B, 10B, 8B, 7B and closed models; there is also one 149M model (LateOn-Code on CodeTransOceanDL).
- **The best per task among models of 300M or fewer averages 80.58.**
- Three tasks have low ceilings for every model:
  - CodeTransOceanDL: best ever 41.00.
  - CosQA: best ever 52.18.
  - SyntheticText2SQL: best ever 78.75. papr's card reports 65 to 72 for the same weights depending on batch size and hardware, because near-duplicate SQL answers tie.
- If those three reach their best-ever scores, the other nine tasks must average **94.23**. The best-ever results on those nine average **94.55**.

**In plain terms:** 85 means our 0.27B model matching the best result ever recorded by any model, on almost every task at once.

My judgement (not a measurement):
- 85: below 3%.
- 81.5 (first place by mean): about 25 to 40%, with train splits and everything below.

The plan therefore pursues 85 with pre-registered gates, so every escalation is justified by a measurement, and no claim is made that the measurements do not support.

### What "ironclad" means here

No plan can make a score certain. This plan makes four things certain:

1. **No invalid claim.**
   - The test splits are never used for choosing.
   - The test-run budget is fixed in advance.
   - Training data is decontaminated and disclosed.
   - Results are reproduced on a second machine.
2. **No unbounded spend.** Prepaid $35 hard cap, a spend ledger, a runtime limit on every pod and a watchdog.
3. **No wasted weeks.** Each phase ends with a numeric go/no-go gate written below, before the phase starts.
4. **No lost work.** Every long job checkpoints and resumes; one GPU job at a time on the 3080 through `systemd-run --user`.

## 2. Model

- **Base:** google/embeddinggemma-2, text backbone only (vision and audio towers removed).
  - 271.0M parameters, measured from the safetensors at the pinned revision `f9972ac2`:
    - 134.2M (49.5%) is the 262,144-token embedding table;
    - 130.1M is the 24 transformer layers (about 5.42M each);
    - 6.7M is projections (per-layer input projection and the 512-to-768 output projection).
  - Hidden size 512, 24 layers (every sixth uses full attention, the rest a 512-token sliding window), 8,192-token context, mean pooling, 768-dimensional output with MRL.
  - Must run in bf16 or fp32 (its card forbids fp16).
  - Starting MTEB(Code) mean: 77.88 on the leaderboard, 78.68 in Google's card and in Table 7 of the EmbeddingGemma 2 paper (arXiv 2610.37364).
    - The leaderboard result is for revision `914f7f89`, not our pinned `f9972ac2`. G0 records whether the weights differ.
    - SyntheticText2SQL alone explains more than the whole 0.8-point gap: 72.5 in the paper against 61.1 on the leaderboard. CodeFeedbackMT (85.6 against 88.2) and CodeSearchNetCC (93.8 against 96.6) go the other way.
- **Why the parameter count is not raised (measured, leaderboard cache pulled 2026-12-11):**
  - Size alone gives little above 4B: Qwen3-Embedding 4B to 8B adds +0.62; F2LLM-v2 4B to 14B adds +0.60. No model of any size reaches 81.5.
  - The recipe gives more than size: embeddinggemma-300m to embeddinggemma-2 adds +9.12 at about the same size (68.76 to 77.88).
  - Our base already beats every 0.6B model on the leaderboard (best 77.43).
  - Training on the CoIR train splits added +2.01 at 0.6B (Qwen3-Embedding-0.6B 75.42 to papr-0.6b 77.43) and +1.06 at 4B (80.07 to 81.13).
- **Vocabulary trimming has two possible uses:**
  1. Size only (T8 gate). Trimming to English and code tokens, for example 64k of 262k, would bring the model to about 170M (estimate from the measured table size). Allowed only if the trimmed model loses at most 0.2 points of the MTEB validation proxy and of FocusBench dev-large before fine-tuning.
  2. Funding extra layers (section 7.5, escalation only).
  - Either use changes the tokenizer the Go runtime must match (release blocker `1f193a21`).
- **Single vector, cosine similarity.**
- **Per-task query instructions** are declared in the model metadata, so MTEB applies them. Documents are embedded without an instruction.

## 3. Teachers (Runpod, within the $35 cap)

| Teacher | MTEB(Code) | Licence | Use |
| --- | ---: | --- | --- |
| papr-ai/papr-embed-code-1-4b | 81.13 | Apache-2.0 | Main teacher. Its card says it trained on 8 of the 10 CoIR train splits plus SciFact, never on test splits. |
| codefuse-ai/F2LLM-v2-4B | 80.15 | Apache-2.0 weights (lineage option B; its training data is never ingested) | Second teacher, MTEB-type data only, only if the pilot leaves room in the budget. It is stronger than papr on Apps (96.1 against 92.6) and CodeTransOceanContest (94.1 against 93.0). |
| embeddinggemma-2 (frozen copy of the base) | 77.88 | Apache-2.0 | Self-distillation to protect CosQA (51.3), CodeEditSearch (80.5) and CodeSearchNet-CC (96.6), where the base is at or above the teachers. |
| mxbai-rerank-base-v2 (run-2 scores, already on disk) | n/a | Apache-2.0 | FocusBench-domain pairs only. |

- **Teacher routing per task:** for each task family, the teacher with the best score on that task's validation slice (T5) provides the targets. Chosen once, before training, by that rule.
- **What is computed on the pod:** one embedding per text (bi-encoder), so cost grows with the number of tokens, not the number of pairs.
- **Teacher inputs (revision 3):** the teacher embeds exactly the text the student trains on.
  - Each text is cut once, before the pod job, to the student's token limit counted with the student's tokenizer (queries 512; documents at the length T8 fixes). The cut text, not the original, is what the teacher sees.
  - Queries get the teacher's own instruction for that task family, as its model card specifies; documents get no instruction. The instruction strings are recorded in the T6 manifest.
  - Because the document length is fixed in T8, T6's full pass starts only after T8's throughput test. The pilot and G1 do not wait for it.
- **What is downloaded:** fp16 vectors plus the per-pair scores. Runpod charges no ingress or egress fees.
  - Revision 2 makes the vectors a training target (embedding matching, section 5), so every query and every candidate document the student trains on must have a teacher vector, kept at the teacher's full dimension (2,560 for papr).
  - Size for the FocusBench domain: 133,104 queries plus 1,085,040 candidates, times 2,560 dimensions, times 2 bytes, is about 6.2 GB (estimate from measured counts). The MTEB train splits add to this once T2 counts them.

## 4. Data

1. **FocusBench domain (from run 2, corrected):**
   - Positives at the pin, as now.
   - Negatives re-mined at the pin with run-2 granite-final (fixes C2, D2).
   - Positive denoising by a fixed rule: drop test files and import-only, rename-only and whitespace-only changes (C3).
   - A per-repository cap and language weighting (C6).
   - Queries and documents up to 512 tokens in training (C1).
   - The pin-loss analysis is reported (C4).
2. **MTEB(Code) domain (only if E-1):**
   - The train splits of the CoIR / MTEB(Code) tasks that pass the licence check in T2.
   - Per task: 5% (at least 500 queries) held out as the **validation slice**, with its own corpus drawn from the train corpus.
   - Hard negatives mined by the teacher from each task's train corpus, with the positive-aware false-negative filter and its 0.5 guard.
3. **Generality:** CornStack in every language it covers (including Java, PHP, Ruby and Go). This also feeds the self-distillation set.
4. **Decontamination, before any training run** (T3):
   - Every training and validation text is checked against every MTEB(Code) test query and test document, and against FocusBench dev, dev-large and the hashed test split.
   - Exact SHA-256 match, plus MinHash (5-gram shingles, Jaccard of 0.8 or more).
   - FocusBench test split (corrected 2026-12-11; the revision 3 text wrongly said it exists only as hashes): its files live outside the repository at `~/.local/share/webtile-focusbench/focusbench-test/`, checked against `bench/focusbench-test.sha256`. It gets the same exact and MinHash checks, run by a script that never prints, summarises or stores test text and reports only hit counts, as `bench/README.md` requires. Training data from the four test repositories (charmbracelet/bubbletea, encode/httpx, honojs/hono, clap-rs/clap) is also removed by repository name and path where the source records them.
   - Counts are reported per task. A test hit is removed, never kept.
   - CodeEditSearch: MTEB evaluates it on the Hub split named `train` (13 language subsets), so that split is test data and is never trained on (correction 2026-12-11; this line previously said it has no train split). Its corpus comes from CommitPackFT; any commit-message data is checked against it with the same rule.
5. **Canary tasks (forgetting detector):** CosQA and CodeEditSearchRetrieval get no task-specific training data. Their validation proxies may not fall more than 1.0 below the base model; if they do, weights are blended back toward the base.

## 5. Training (local RTX 3080)

Training runs in two stages (revision 2). Loss weights are chosen in the sweep (T9). Reranker Margin-MSE is dropped (finding D1).

**Stage A, distillation:**
1. **Embedding matching** (new): `1 - cos(W_t * s, t)` for every query and document, where `s` is the student's 768-dimensional embedding, `t` the routed teacher's vector, and `W_t` a trainable linear head from 768 to the teacher's dimension (one head per teacher).
   - The student is projected up into the teacher's space and the head is trained (not frozen). The reverse, projecting the teacher down with a trained head, collapsed in jina-embeddings-v5 (arXiv 2602.15547, section 5.3.2) and is not used.
   - The heads exist only during training. They are discarded and do not count toward the shipped parameter count.
2. **Score KL:** KL divergence from the routed teacher's score distribution over the candidate list (positive plus hard negatives).
3. **Self-distillation from the frozen base:** embedding matching without a head (same 768-dimensional space) on the generality set and the canary-task-type inputs.
4. **InfoNCE at a small weight.**

**Stage B, contrastive fine-tuning** (new), after stage A:
1. InfoNCE on each task family's own data, with hard negatives.
2. **Spread-out regularizer** (EmbeddingGemma's second-moment form): `L_S = mean over i != j of (q_i . q_j)^2 + mean over i != j of (p_i . p_j)^2`, over the batch's queries `q` and positives `p`.
3. No teacher embedding loss. Self-distillation from the frozen base stays only if the sweep shows the canaries need it (cell S3b in section 5.1).
4. Lower learning rate than stage A.

**In both stages:** every loss is also applied to the first 512, 256 and 128 dimensions (MRL), so the base model's truncatable dimensions are not lost.
- For embedding matching to a teacher (revision 3), each truncation level gets its own trainable head, from that many dimensions to the teacher's dimension (for papr: 768, 512, 256 and 128 to 2,560). The truncated student vector is re-normalised before its head. All heads are discarded after training.
- Self-distillation from the frozen base needs no head at any level: the student's first `d` values are compared with the base's first `d` values, both re-normalised.

- **Batches:** each batch comes from one task family, or one repository for FocusBench data, so in-batch negatives are hard.
  - Stage B and every InfoNCE term: effective batch of 512 or more through GradCache.
  - Stage A embedding matching does not need large batches: LEAF (arXiv 2509.12539) trained with batch 32 and found more steps better than larger batches for its embedding loss. The stage A batch size is set by the T8 throughput test.
- **Lengths:** queries up to 512 tokens; documents up to 1,024 to 2,048 tokens (fixed after the throughput test in T8). Evaluation at each model's maximum, capped at 8,192.
- **Hardware:**
  - bf16 autocast with fp32 master weights; gradient checkpointing.
  - Checkpoint every 30 minutes and resume on restart.
  - One GPU job at a time.
- **Not planned:** model growth (adding layers). It is listed in section 7 only as an escalation behind a gate.

### 5.1 Sweep cells (pre-registered, T9)

Each revision-2 change is tested against the run-3 recipe without it, on validation data only. A change is kept only if it wins under the selection rule in section 6 (proxy-predicted mean, FocusBench dev-large floor, canaries).

| Cell | Recipe |
| --- | --- |
| S1 (control) | The recipe before revision 2: stage A with score KL from the routed teacher, score KL from the frozen base (instead of embedding-matching self-distillation) and InfoNCE; no stage B |
| S2 | Full stage A as written above: S1 plus embedding matching to the routed teacher, with self-distillation done by embedding matching (score KL kept) |
| S3 | S2 followed by stage B, without self-distillation in stage B |
| S3b | S3 with self-distillation kept in stage B |
| S4 | The best of S1 to S3b, plus checkpoint averaging: the unweighted average of the final checkpoint and an earlier checkpoint from the same run (EmbeddingGemma 2's method), and the average of seeds |

- S1 and S2 are compared at the same step count, and not before 50% of the full schedule: in jina-embeddings-v5 (section 5.3.1), embedding distillation rose more slowly at first but finished highest, while score distillation plateaued early.
- Which earlier checkpoint enters the average is chosen on the validation proxy, never on test results.

## 6. Measurement and selection rules (pre-registered)

1. **The MTEB(Code) test splits are evaluated on our own models exactly twice:** once at gate G4 (go or stop only) and once at the final gate G6.
   - Every test run is logged in `embed/results/run3/TEST-LEDGER.md` with the time, the weights SHA-256 and the reason.
   - A third test run needs the owner's written approval and is disclosed on the model card.
   - Test results never choose a checkpoint, a hyperparameter or a data mix.
   - Public reference models (reproduction runs in G0, G1) do not count against this budget.
2. **Selection uses only:**
   - the validation proxy (T5);
   - per-task validation slices;
   - FocusBench dev and dev-large.
3. **Selection rule:** maximise the proxy-predicted MTEB mean, subject to FocusBench dev-large macro NDCG@10 with BM25 being at least run-2 granite-final's value, and to the canary condition in section 4.5.
   - FocusBench is a co-objective (revision 3), because the owner asked for a very high FocusBench, not only a floor. Among candidates whose proxy prediction is within 0.3 of the best candidate's, the one with the highest FocusBench dev-large macro NDCG@10 is chosen. FocusBench dev-large is reported for every sweep cell.
   - No numeric FocusBench target is set. The owner may set one; until then the plan does not claim one.
   - Averaged (merged) checkpoints are candidates under the same rule. They get no exemption from the canary condition or the FocusBench floor.
4. **FocusBench test:** `--final`, once, on the single chosen model.
5. **Reproducibility:**
   - The final weights are re-scored on a second machine: a rented RTX A5000 (about $1 to $3, estimate) or the MacBook Air. The overall mean must agree within 0.3.
   - SyntheticText2SQL is run at three batch sizes and the spread is reported.
   - The mean is reported with and without SyntheticText2SQL.
6. **Claim rule:**
   - "First place" is claimed only if our mean beats 81.13 both in our harness and on the leaderboard after upload, and the second-machine reproduction agrees.
   - "85" is claimed only if both sources show it.

### Gates

| Gate | When | Passes if | If it fails |
| --- | --- | --- | --- |
| G0 harness parity | T1 | granite-small-r2 and embeddinggemma-2 at 8,192 tokens: every task within 1.0 of one of that model's leaderboard result sets, and the mean within 0.5. For embeddinggemma-2, the paper's Table 7 counts as a second result set, and the leaderboard's revision (`914f7f89`) is compared with our pinned `f9972ac2` | No MTEB claim and no MTEB-based selection until fixed |
| G1 teacher parity | T6 pilot | papr on AppsRetrieval, StackOverflowQA and CosQA within 1.5 of its card (92.55, 96.72, 40.29) | Fix the teacher setup before the full pass; no money spent on the full pass |
| G2 proxy calibration | T5 | The proxy predicts public models' 12-task test means with a mean absolute error of 1.0 or less, **and** (revision 3) predicts the test gain from training on the train splits within 1.0, on the public pairs that differ only in that: Qwen3-Embedding-0.6B against papr-embed-code-1-0.6b (+2.01 on test) and Qwen3-Embedding-4B against papr-embed-code-1-4b (+1.06). Reason: our validation slices come from the same train splits we train on, so a proxy calibrated only on models that never saw them may score our student too high | Selection falls back to per-task validation scores; G4 becomes the only check |
| G3 first student | after the first full sweep cell | Proxy prediction of 79.0 or more, and FocusBench dev-large floor held | Below 78.0: stop and report (85 is out of reach and 81.5 doubtful). 78.0 to 79.0: one recovery round, then re-gate |
| G4 mid test (test run 1 of 2) | after the T9 sweep | Test mean of 81.5 or more: escalate toward 85 (section 7) | 79.0 to 81.5: one improvement round, then final. Below 79.0: final now, report |
| G5 escalation steps | section 7 | Each step must add at least 0.5 to the proxy prediction, or it is reverted | n/a |
| G6 final (test run 2 of 2) | T10 | Report the number as measured | n/a |

## 7. Escalation toward 85 (only after G4 passes; each step behind G5)

1. Second teacher routed per task (F2LLM-v2-4B), if its pass is still within the budget.
2. A third round of hard negatives, mined by the current student.
3. Longer training on the task families where the proxy is still rising.
4. Merging seeds and specialists by weight interpolation. Variant: train several students on different random subsets of the training data and merge them (BOOM, arXiv 2602.05787). Costs one training run per subset, so it is sized against the remaining GPU-hours first.
5. Model growth under 0.3B. Only with a separate owner approval after G4.
   - Trimming the vocabulary to 64k tokens frees about 100.7M parameters: the 512-wide table falls from 134.2M to 33.6M (arithmetic on measured shapes).
   - At the measured 5.42M per layer, that pays for about 18 to 21 extra layers, keeping the model between about 268M and 284M (estimate).
   - Evidence is weak:
     - Vocabulary trimming kept performance with about half the vocabulary in Ushio et al. (EMNLP Findings 2023), for multilingual models adapted to one language. Not tested on embedders or code.
     - Repeating existing layers after pretraining lost 0.46 points against a trained control in a 2B multimodal embedder (arXiv 2611.19827). Only a model pretrained with recurrence gained.
     - Depth up-scaling needed long continued pretraining in the LLM work that introduced it (SOLAR, NAACL 2024), which a single 3080 cannot provide.
   - Gate: G5 (+0.5 on the proxy), plus the T8 tokenizer checks.

## 8. Budget

**Runpod (hard cap $35, prepaid):**

| Item | Limit | Estimate |
| --- | ---: | ---: |
| Pilot: RTX A5000 and L40S, about 15 minutes each, throughput measurement | $1.50 | $0.10 to $0.40 |
| G1 teacher parity: papr on 3 small MTEB tasks | $1.50 | about $0.50 |
| papr full pass: FocusBench data plus MTEB-type data | $15 | $10 to $12 |
| F2LLM-v2-4B pass on MTEB-type data only (optional) | $8 | $4 to $6 |
| Final reproduction on a second machine | $3 | $1 to $3 |
| Reserve (Runpod requires one hour's worth of credit to deploy a pod) | $6 | n/a |

- Cumulative spend stops at $32: no new pod is created above it.
- **Cost check on the MTEB train data (revision 3):** the papr full-pass estimate above was measured on FocusBench data only. Before the full pass, T6 recomputes it from T2's token counts and the pilot's measured tokens per second. If the estimate is above the $15 line, the MTEB train splits are sampled down, proportionally per task, until it fits; the line is never raised without the owner.
- Ledger: `embed/runs/runpod/SPEND.md`, written after every pod with the pod id, GPU, seconds and cost from `list-pod-billing`.
- Cost-control rules from `AUDIT-RUN3.md` section 8.9 apply:
  - candidates only;
  - vLLM embedding mode;
  - a script tested locally first;
  - a stock image;
  - container disk only;
  - a watchdog that terminates the pod after 20 minutes without a new shard;
  - termination as soon as the last shard is home.

**Local 3080:** roughly 200 to 350 GPU-hours for T8 and T9 (estimate), raised from 150 to 300 in revision 2 for stage B and the cells in section 5.1. Measured in T8 before the sweep is sized.

**Disk:** about 6.2 GB of teacher vectors for the FocusBench domain plus the MTEB train splits (section 3). Measured `/home` free space: 1.2 TB.

**Wall time:** about 2.5 to 3.5 weeks (estimate). For scale: 200 to 350 GPU-hours is 8 to 15 days of the 3080 running without a break, before T1, T4 and T5 also use it, so the low end needs the sweep to stay near 200 GPU-hours.

## 9. Tasks (Joxo, created unclaimed, repository webtile-oss/focus)

| Task | Depends on | Machine |
| --- | --- | --- |
| T1 MTEB harness parity (G0) | none. The granite run was started by the orchestrator at 11:00 UTC: unit `webtile-phase0-mteb-granite`, output `runs/phase0/mteb-ctx8192` | this PC (GPU) |
| T2 Train-split inventory and licences | none | any (CPU, web) |
| T3 Decontamination index and validation slices | T2 | this PC (CPU, disk) |
| T4 FocusBench bar re-measure (B1, B4, B5) | none | this PC (GPU) |
| T5 Validation proxy and calibration (G2) | T3 | this PC (GPU) |
| T6 Runpod teacher job: dry run, pilot, G1, full pass | T3 for the MTEB part; owner loads $35; T8 throughput test for the full pass only (revision 3, section 3) | this PC (orchestrates the pod) |
| T7 Training data build v3 | T2, T3, T6 | this PC |
| T8 Student trainer (stages A and B, embedding matching with teacher heads, spread-out regularizer, MRL on all losses), throughput, vocabulary-pruning gate | none (smoke on run-2 data) | this PC (GPU) |
| T9 Sweep cells S1 to S4 (section 5.1), seeds, checkpoint averaging, selection, G3 to G5 | T5, T7, T8 | this PC (GPU) |
| T10 Final evaluation, reproduction, model card (G6) | T9 | this PC, plus Runpod or the MacBook |

Joxo task IDs: T1 `af5a6ed8`, T2 `461a08ab`, T3 `06b4a539`, T4 `e0faaa12`, T5 `83bf599f`, T6 `8e81ae22`, T7 `4aa6312d`, T8 `97f25aa7`, T9 `4d00697c`, T10 `6a65213d`. T6 to T10 were created after revision 2 and include it; T1 to T5 are unaffected by it, except that G0 now also compares embeddinggemma-2 with the paper's Table 7 (section 6).

**GPU contention:** T1, T4, T5, T8 and T9 all need the single 3080. Whoever claims one checks `systemctl --user list-units 'webtile-*'` and `nvidia-smi` first, and never starts a second GPU job.

## 10. Map from audit findings to steps

| Finding | Fixed in |
| --- | --- |
| A1 one benchmark trained | Sections 4 and 5 (multi-task), and the selection rule in section 6 |
| A2 truncated harness | `eval/mteb_run.py` (done 2026-12-11), gate G0 |
| A3 train splits | E-1, section 4.2 |
| A4 size cap | Owner: under 0.3B |
| B1 baseline prompts | T4 |
| B2 FocusBench size | D-5 (owner), T4 step 5 |
| B3 shared generator | Reported as a limitation; independent set not tasked until the owner decides (D-6) |
| B4 test overlap | T4 |
| B5 missing baselines | T4 |
| B6 macro mean | Selection rule in section 6 |
| B7 paired tests | T4, T10 |
| C1 to C6 | T7 |
| D1 to D5 | Sections 3 and 5, T8, T9 |
| E1 MTEB last | T5 proxy, gates G3 and G4 |
| E2 slow iteration | T5 proxy, the T8 throughput test |
| E3 tokenizer | Release blocker `1f193a21` (separate task) |
| Research review, revision 2 | Sections 2, 3, 5, 5.1, 7 and 12 |

## 11. Gate ledger

| Gate | Date | Result | Evidence |
| --- | --- | --- | --- |
| G0, granite-small-r2 half | 2026-12-11, finished 11:42 UTC (2,680 s) | **Pass.** 12-task mean 55.81 against leaderboard 55.84 (difference -0.04; limit 0.5). Every task within 1.0 of the leaderboard (revision `2ab6fa8e` ours, leaderboard result set `54a8d261`): AppsRetrieval 13.56 (13.54), COIRCodeSearchNet 60.46 (60.46), CodeEditSearch 57.44 (57.16), CodeFeedbackMT 52.18 (52.19), CodeFeedbackST 76.85 (76.85), CodeSearchNetCC 48.42 (48.42), CodeSearchNet 78.33 (78.28), CodeTransOceanContest 77.78 (77.63), CodeTransOceanDL 33.63 (33.63), CosQA 35.48 (35.58), StackOverflowQA 90.12 (90.04), SyntheticText2SQL 45.44 (46.33; largest gap, 0.89). The 60.94 for CodeEditSearch recorded earlier was a partial reading taken during the run, not the task aggregate | `runs/phase0/mteb-ctx8192/ibm-granite__granite-embedding-small-english-r2.json` |
| G0, embeddinggemma-2 half | 2026-12-11; re-gated after the owner's "fix first" | **Pass (owner decision, 2026-12-11), with SyntheticText2SQL handled by section 6.5.** Each leaderboard task score is the mean of its subsets (an earlier draft compared only the first subset and is withdrawn). 12-task mean 77.81 against leaderboard 77.88 (-0.07; limit 0.5). Eleven tasks within 1.0 of the leaderboard result set for revision `914f7f89` (our pin `f9972ac2`; `model.safetensors` SHA-256 identical on both commits), CodeSearchNetCCRetrieval only through the paper (93.85 against paper 93.8; leaderboard 96.64). **SyntheticText2SQL** is decided by near-tied SQL answers. bf16: 68.42 / 62.98 / 63.21 at batch 32 / 128 / 512; fp32: 69.44 / 69.94 / 67.25. Fix applied (owner, 2026-12-11): the harness now scores it in fp32 at batch 32 (`eval/mteb_run.py` `TEXT2SQL_PIN`), giving **69.44**: leaderboard 61.10 (also batch 32, bf16, unknown GPU) -8.34, paper 72.5 -3.06, so it is still outside 1.0 of both. mteb's own `EmbeddingGemma2Wrapper` uses the same instruction (`code retrieval`), document template and pooling as our harness; it could not be run here because its video processor needs torchvision and no torchvision build exists for torch 2.15.0+cu132. Ruled out on CodeSearchNet: prompt (90.82 / 90.69 / 90.13), document prefix (90.43), padding (cosine 0.9999), loader (no missing or unexpected keys). Raw: `runs/phase0/mteb-ctx8192/google__embeddinggemma-2.json`, diagnostics `runs/diag-gemma2/`. Owner decision (2026-12-11): G0 passes. SyntheticText2SQL is scored pinned (fp32, batch 32) for our own comparisons, weighted normally in the selection proxy, and every claim reports it at three batch sizes plus the mean with and without it (section 6.5) | `4a00334` (harness pin) |

## 12. Evidence for revision 2 (sources read 2026-12-11)

Each row says what the source measured, on what, and how far it transfers. None of these results was measured on our model. Section 5.1 tests each change before it is kept.

| Change | Source | What the source measured | Transfer to us |
| --- | --- | --- | --- |
| Keep the 0.3B cap | Our leaderboard cache (`mteb-lb/code_v1.json`, 64 complete models with parameter counts) | MTEB(Code) means by size, section 2 | Direct: same benchmark |
| Embedding matching | F2LLM-v2 (arXiv 2603.19223, Table 4) | MSE embedding distillation against no distillation, 350-task average: +4.67 at 80M, +4.26 at 160M, +1.78 at 330M, +0.85 at 0.6B, +0.55 at 1.7B | General multilingual tasks, students pruned from the teacher's family. Our teacher is a different family |
| Embedding matching | jina-embeddings-v5 (arXiv 2602.15547, sections 4.1 and 5.3) | Cosine embedding distillation through a student-side projection beat score distillation and InfoNCE at the end of training on MTEB(English, v2) retrieval; teacher-side projection with a trained head collapsed | English retrieval, Qwen3-4B teacher. Same mechanism as ours |
| Small batches for embedding matching | LEAF (arXiv 2509.12539, ACL 2026) | Batch 32 sufficed; more steps beat larger batches for its L2 loss | One paper, BERT-size students |
| Stage B and spread-out regularizer | EmbeddingGemma 2 (arXiv 2610.37364, section 2 and Table 3) | Continued distillation 52.27 to 52.28; contrastive fine-tune with spread-out and MRL 55.46 (MMEB-v2, multimodal) | Same base model and recipe family, but the ablation is multimodal. Code effect unknown |
| Checkpoint averaging | EmbeddingGemma 2 (section 2); Self Positioning (arXiv 2410.15035) | Average of the final and an earlier checkpoint reduced degradation on overfit tasks (no number given); task-vector merging gave +0.7 on MTEB | General MTEB, T5-large in the second paper |
| Data-subset merging | BOOM (arXiv 2602.05787) | Merged subset models beat one model trained on all data, in and out of domain | MTEB(English, v2), Qwen3 backbones |
| Vocabulary trimming | Ushio et al. (arXiv 2305.15020, EMNLP Findings 2023) | About 50% of the vocabulary kept performance | Multilingual to one language; not embedders, not code |
| Against added depth | arXiv 2611.19827 | Loops added after pretraining: -0.46 against a trained control on MMEB-v2 | 2B multimodal model; weak transfer |
| Embedding dimension stays 768 | arXiv 2602.05062 | Gains shrink past about 1,024 dimensions; a larger dimension does not make up for a smaller model | BERT and Ettin on MS MARCO and TREC DL |

Rejected after the review:
- **Mixture of experts:** the leaderboard counts total parameters, so it breaks the cap.
- **Cross-attention pooling (C2LLM, arXiv 2512.21332):** C2LLM-0.5B scores 75.46 on the leaderboard, below our base.
