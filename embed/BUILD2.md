# Build report, run 2 (in-domain issue-to-symbol training)

Scope of this document: the completed teacher screen, the finished issue mining and decontamination, the `pipeline2.sh` architecture, the smoke run `runs/smoke2` (all 16 markers), measured throughput and peak VRAM, and a full-run GPU-hour and disk estimate. The full training run has not been launched. The FocusBench test split was never loaded as text.

Every number below is either measured (with the file it came from) or labelled as an estimate with its basis.

## 1. Teacher screen (FocusBench dev, 334 queries)

Source: `results/run2/teacher_screen.md` and `.json`. NDCG@10 x 100, pooled. Embedding models rank the full corpus. Cross-encoders rerank a pool of 100 symbols per query (RRF of granite-small-r2 and BM25-ident; pool recall@100 76.60).

| Model | Kind | Params (M) | Alone | +BM25 | Peak VRAM (MiB) |
| --- | --- | ---: | ---: | ---: | ---: |
| mixedbread-ai/mxbai-rerank-base-v2 | cross-encoder | 494 | 37.61 | 34.77 | 1536 |
| Alibaba-NLP/gte-reranker-modernbert-base | cross-encoder | 150 | 34.65 | 34.23 | 672 |
| BAAI/bge-reranker-v2-m3 | cross-encoder | 568 | 34.28 | 33.73 | 1444 |
| Kwaipilot/OASIS-code-embedding-1.5B | embedding | 1544 | 29.00 | 31.47 | 3517 |
| ibm-granite/granite-embedding-small-english-r2 (run-1 reference) | embedding | 47.7 | 27.70 | 31.07 | n/a |
| bm25-ident (run-1 reference) | BM25 | n/a | 26.20 | n/a | n/a |

Bar for run 2: granite-small-r2 at 27.70 alone and 31.07 with BM25. The three cross-encoders above are the teachers. Paired difference to granite (candidate minus granite, 95% bootstrap CI) for the top three: mxbai +9.91 [+6.66, +13.33] alone and +3.70 [+1.54, +5.84] with BM25; gte +6.95 [+3.54, +10.53] and +3.16 [+0.84, +5.53]; bge-m3 +6.58 [+3.12, +10.39] and +2.66 [+0.42, +5.01]. OASIS is not significantly above granite (+0.40 [-1.92, +2.71] with BM25), so it is not a teacher.

Caveat: cross-encoder numbers are reranking numbers over a granite+BM25 pool, not full-corpus retrieval. A student built from them cannot exceed the pool recall of 76.6% at rank 100.

## 2. Mining (issue-to-symbol pairs)

Superseded where noted: the counts in this section are run 3 (before decontamination source 4). Run 4 counts are in `data/issues/ISSUES.md` section 2d and in section 9 below.

Full detail: `data/issues/ISSUES.md`.

- 750 repositories selected and mined: 675 train (135 per language) and 75 dev-large (15 per language). All 750 `status: done`.
- Train raw to decontaminated: 154,761 pairs to 154,751 (10 dropped rows, 497 negatives removed by MinHash matches); 97,503 queries to 97,502.
- Dev-large: 9,119 queries, 13,856 qrels, 328,017 corpus symbols to 328,013 after decontamination.
- Decontamination matched only 0.02% of negatives (MTEB 472, FocusBench dev 16, FocusBench test hash-only 9). No query matched anything. No exact SHA-256 match occurred.
- Decontamination run time: 215 s wall (index build 70.7 s), 6 workers, peak system RAM use about 22 to 23 GB during the pair pass.
- Two bugs in the mining script were found and fixed before the final run (holdout queries read `query` instead of `text`; `negatives` as `list<string>` exceeded the Arrow 2 GiB chunk limit so `train.parquet` could not be read). Details in `ISSUES.md` section 6.

## 3. Pipeline architecture (`pipeline2.sh`)

Entry: `RUN_ID=<id> ./pipeline2.sh` from `embed/` (run with `bash pipeline2.sh` if the file mode is not executable). `SMOKE=1` gives the small run. Each stage writes `runs/<RUN_ID>/markers/<stage>.done` and is skipped when the marker exists, so a failed stage resumes by rerunning the same command. No stage passes `--final`; `prepare_data.py` reads only the FocusBench test hashes.

| Stage | What it does | Device |
| --- | --- | --- |
| 00_data | `run2/prepare_data.py`: decontaminate mined pairs and dev-large (SHA-256 plus MinHash), group queries, retrieve same-repository BM25 negatives (top 8), build `docs.parquet`, `queries.parquet`, `devlarge/`; add the CornStack subset (60,000 rows in full mode) | CPU |
| 01_baselines | `eval/focus_eval.py`: BM25-ident and untuned granite on dev and dev-large | GPU (granite) |
| 02_teacher_{mxbai,gte,bgem3} | `run2/score_teachers.py`: scores every (query, candidate) pair, one teacher at a time, bf16, resumable chunks | GPU |
| 03_targets | `run2/build_targets.py`: per-query z-scores of the three teachers, positive-aware negative filter at 0.95, writes `targets.parquet` | CPU |
| 04_teacher_devlarge | `eval/rerank_focus.py`: mxbai reranking of dev-large (pool of 100 per query) | GPU |
| 05_sweep_* | `run2/train.py`: granite student, CornStack ratio {0, 0.3} x MMSE weight {0, 1}, 1 epoch each, scored on dev-large | GPU |
| 06_select_winner | `run2/select_sweep.py`: picks the cell with the highest +BM25 pooled NDCG@10 on dev-large | CPU |
| 07_final_granite | granite student with the winning cell, 2 epochs; dev and dev-large | GPU |
| 08_ettin32m | ettin-encoder-32m student, same recipe; dev and dev-large | GPU |
| 09_mteb | `eval/mteb_run.py` for both students (smoke: 2 tasks; full: MTEB(Code, v1), 12 tasks) | GPU |
| 10_summary | `run2/summarize2.py`: paired bootstrap against untuned granite and the teacher | CPU |

Training objective (`run2/train.py`): GradCache-style InfoNCE over in-batch and mined negatives (tau 0.05), bf16 autocast with fp32 master weights, Matryoshka dims, and optional Margin-MSE on the z-scored teacher targets (weight lambda). Batch 128 queries, 4 sampled negatives per query, query length 128, document length 384.

## 4. Smoke run `runs/smoke2` (all 16 markers present)

Smoke scale: 10 train repositories, 10 dev-large repositories, 1,118 mined rows, 400 CornStack rows, 1,060 training queries (660 issue, 400 CornStack), 15,008 teacher pairs, 1,011 dev-large queries. Smoke numbers are wiring checks. The student trainings ran 5 to 7 steps. They are not evidence of quality.

Markers (from `runs/smoke2/markers/*.done`), with elapsed seconds:

| # | Marker | Elapsed (s) |
| ---: | --- | ---: |
| 1 | 00_data | 77 |
| 2 | 01_baselines | 85 |
| 3 | 02_teacher_mxbai | 89 |
| 4 | 02_teacher_gte | 39 |
| 5 | 02_teacher_bgem3 | 57 |
| 6 | 03_targets | 1 |
| 7 | 04_teacher_devlarge | 692 |
| 8 | 05_sweep_r00-l0 | 79 |
| 9 | 05_sweep_r00-l1 | 79 |
| 10 | 05_sweep_r03-l0 | 85 |
| 11 | 05_sweep_r03-l1 | 85 |
| 12 | 06_select_winner | 0 |
| 13 | 07_final_granite | 99 |
| 14 | 08_ettin32m | 69 |
| 15 | 09_mteb | 67 |
| 16 | 10_summary | 0 |

Total stage time 1,603 s (about 27 minutes), matching the pipeline log (13:58 to 14:25 UTC).

Results (`SUMMARY2.md`, NDCG@10 x 100):

| Model | Dev alone | Dev +BM25 | Dev-large alone | Dev-large +BM25 |
| --- | ---: | ---: | ---: | ---: |
| bm25-ident | 26.20 | n/a | 27.86 | n/a |
| granite-untuned | 27.70 | 31.07 | 27.27 | 31.95 |
| granite-final (smoke, 1 epoch, 5 steps) | 28.43 | 31.32 | 28.81 | 32.39 |
| ettin-32m (smoke) | 14.53 | 24.30 | 10.70 | 22.73 |
| mxbai reranker over pool | 37.61 | 34.77 | 38.82 | 35.16 |

Note on granite-final: `FINAL_EPOCHS` is 1 in smoke mode (not 2 as in full mode), and the run used 5 steps. Its change against untuned granite is +0.72 [-0.34, +1.72] on dev and +1.54 [+0.84, +2.26] on dev-large alone (CI on dev spans zero).

Sweep on dev-large (hybrid +BM25): r00-l0 32.49 (winner by rule), r00-l1 32.45, r03-l0 32.06, r03-l1 32.07. Differences are within noise at this scale.

MTEB(Code, v1) smoke (2 tasks: CosQA and CodeTransOceanDL): granite-final 34.25, ettin-32m 21.79. Two tasks only; not comparable with the 12-task means in run 1.

Wiring checks that passed: decontamination index built; every stage wrote its marker; exported students reload with max absolute difference 0.00081 (granite) and 0.00137 (ettin) against the training model (`train_summary` / `export verified` lines).

## 5. Measured throughput and peak VRAM

All on the RTX 3080 10 GB, one GPU job at a time. Sources are the named JSON files or logs.

| Measurement | Rate | Peak VRAM | Source |
| --- | ---: | ---: | --- |
| mxbai teacher scoring (15,008 pairs, bf16, batch 32) | 178.4 pairs/s | 1536 MiB | `runs/smoke2/teacher/mxbai/scores.done.json` |
| gte teacher scoring | 438.0 pairs/s | 672 MiB | `runs/smoke2/teacher/gte/scores.done.json` |
| bge-m3 teacher scoring | 287.7 pairs/s | 1444 MiB | `runs/smoke2/teacher/bgem3/scores.done.json` |
| mxbai dev-large reranking (1,011 queries, pool 100, wall incl. load) | 1.60 queries/s (about 160 pairs/s) | 1538 MiB | `runs/smoke2/results/teacher/devlarge_mxbai.json` |
| granite-small-r2 student training (steady, 30 steps, batch 128 queries + 4 negatives) | 40.4 queries/s | 4.37 GiB | probe, `runs/probe-throughput/granite/train_summary.json` |
| ettin-encoder-32m student training (steady, 30 steps) | 67.4 queries/s (window steps 5 to 30); 66.8 cumulative | 2.28 GiB | probe, `runs/probe-throughput/ettin-32m/train_summary.json` |

Probe details: `run2/train.py` on the smoke2 targets, 6 epochs (30 steps), `--cornstack-ratio 0 --lambda-mmse 0`, timeout 150 s, one GPU job at a time. The granite probe ran 95 s and the ettin probe 57 s. The smoke2 values (granite 40.3 queries/s, ettin 65.6) match the probe values, so the smoke measurements were not warm-up dominated. The probe exports (311 MB) are left in `runs/probe-throughput/`.

Memory of the full trainings: GPU peak is the same batch shape as the probe (128 queries, 4 negatives, length 384). The CPU and RAM side of stage 00 is the main host-memory cost: the decontamination pass held about 22 to 23 GB of system RAM with 6 workers in the final run.

## 6. Full-run GPU-hour estimate

**Superseded.** The table below is the pre-review basis (97,502 issue queries, 2.23 million teacher pairs, 16.3 GPU-hours). The revised estimate for the launched run is in section 9.4.

Dataset size for the full run (measured where stated, estimated otherwise):
- Issue queries after decontamination: 97,502 (measured).
- CornStack rows: 60,000 (configured, `CS_ROWS`).
- Teacher pairs: estimated at about 2.23 million. Basis: smoke2 had 15,008 pairs for 660 issue and 400 CornStack queries. Assuming about 9 pairs per CornStack row (one positive plus 8 mined negatives) gives about 17.3 pairs per issue query. Estimate: 97,502 x 17.3 + 60,000 x 9 = 2.23 million. Not measured on the full data.
- Full-run training epochs per cell: a step draws 128 queries (90 issue + 38 CornStack at ratio 0.3, or 128 issue at ratio 0), so steps per epoch are 762 (ratio 0) or 1,084 (ratio 0.3).

| Stage | Basis | GPU hours |
| --- | --- | ---: |
| 00_data | CPU only (decontamination measured 215 s; BM25 retrieval over 670 repositories not measured) | 0 (CPU about 0.5 h, estimate) |
| 01_baselines | granite on 9,119 dev-large queries over 328k symbols; smoke granite run was 57 s for 1,011 queries and 32.7k symbols, scaled by corpus size | 0.2 |
| 02_teacher_mxbai | 2.23M pairs / 178.4 pairs/s | 3.47 |
| 02_teacher_gte | 2.23M pairs / 438.0 pairs/s | 1.41 |
| 02_teacher_bgem3 | 2.23M pairs / 287.7 pairs/s | 2.15 |
| 03_targets | CPU only (estimate, a few minutes) | 0 |
| 04_teacher_devlarge | 9,119 queries / 1.60 queries/s (measured wall per query, includes pool build) | 1.58 |
| 05_sweep (4 cells) | ratio 0: 97,502 / 40.4 q/s = 0.67 h per epoch (2 cells); ratio 0.3: 1,084 steps x 3.17 s = 0.95 h per epoch (2 cells); plus about 9 minutes devlarge scoring per cell (scaled from smoke) | 3.24 train + 0.6 eval = 3.8 |
| 06_select_winner | CPU | 0 |
| 07_final_granite | 2 epochs: 1.34 h (ratio 0) to 1.90 h (ratio 0.3), plus dev and dev-large scoring | 1.5 to 2.1 |
| 08_ettin32m | 2 epochs at 67.4 q/s: 0.80 h (ratio 0) to 1.14 h (ratio 0.3), plus scoring | 0.95 to 1.3 |
| 09_mteb | run-1 measured per-task times: ettin-17m 1,397 s, granite-small-r2 1,679 s (12 tasks, sum of `evaluation_time_s`); the two students here are granite (fine-tuned) and ettin-32m | 0.7 to 0.9 |
| 10_summary | CPU | 0 |

Total: about 16 GPU-hours (sum of the central values: 0.2 + 7.04 + 1.58 + 3.8 + 1.8 + 1.1 + 0.8 = 16.3). Range from the stated bounds: 15.8 to 16.9 hours. Unmeasured items (the teacher pair count, the sweep evaluation time, the MTEB time for a 32M student) could add 10 to 20%, so a planning figure is 17 to 20 GPU-hours. This is above the 14-hour figure in PLAN.md Revision 7 because the teacher pair count is larger (2.23 million) and the dev-large reranking covers all 9,119 queries.

Wall-clock: the GPU stages run one after another, so wall time is at least the GPU total (about 16 hours measured-rate, 17 to 20 with overheads) plus the CPU stages.

## 7. Full-run disk estimate

| Item | Size | Basis |
| --- | ---: | --- |
| `runs/<id>/data/docs.parquet` | 0.2 to 0.3 GB | estimate: 1.40 million unique mined texts (positives and negatives, 1.08 GB raw text, measured; CornStack documents not included), compressed at the smoke ratio of 160 bytes per document |
| `runs/<id>/data/devlarge/` (corpus, queries, qrels JSONL) | 0.30 GB | measured in `data/issues` (298 MB + 2 MB + 2 MB), same files |
| `runs/<id>/data/queries.parquet` | about 0.01 GB | estimate from smoke (98 KB for 1,060 queries) |
| `runs/<id>/targets.parquet` | 0.02 to 0.05 GB | estimate |
| `runs/<id>/teacher/` (pairs, scores, chunks, 3 teachers) | 0.09 GB | 2.23M pairs x 16 bytes, plus 3 x (score file + chunk file) of about 9 MB each |
| `runs/<id>/models/` (4 sweep exports, final granite, ettin-32m) | 1.07 GB | measured export sizes: granite 190.7 MB each (5 exports), ettin-32m 127.5 MB |
| `runs/<id>/results/` | below 0.05 GB | JSON only |
| Run directory total | about 1.8 to 1.9 GB | sum of the rows above |

Inputs outside the run directory (already on disk, measured): `data/issues/train.parquet` 0.42 GB; `data/issues/cache/` 1.4 GB; `data/issues/devlarge_*` 0.30 GB; mined bare clones in the pipeline TMPDIR (`~/.local/state/pi/tmp/embed-pipeline/repos`) 49 GB. The clones are required by stage 00 (retrieval at the pinned commit) and are no longer in the TMPDIR; they were moved (a rename, same filesystem) to `/home/bokroxy/.local/state/pi/embed-repos` (49 GB). `prepare_data.py` and `mine_issues.py` default to that path; full mode refuses to run with a missing clone. The HuggingFace model and dataset caches were not measured.

Smoke run check: `runs/smoke2` is 1.1 GB on disk, consistent with the export sizes above.

## 8. Anomalies found in the smoke run and the code

1. **[RESOLVED in section 9.1, B1]** **Double sigmoid in the positive-aware filter (affected the full run).** `run2/score_teachers.py` stores the output of `CrossEncoder.predict` with the default activation. In the installed sentence-transformers, the default activation for one-label cross-encoders is `nn.Sigmoid()` (`cross_encoder/model.py`, `get_default_activation_fn`, and `predict` uses `self.activation_fn`). The stored scores are therefore probabilities in [0, 1] (measured: mxbai min 0.0000, max 1.0000; gte 0.0489 to 0.9917; bge-m3 0.0000 to 0.9979). `run2/build_targets.py` then applies `sigmoid` again, which squeezes the ensemble probability into about [0.5, 0.73]. The positive-aware rule (drop a negative when its ensemble probability exceeds 0.95 times the best positive's) then removes a large share of negatives. Counterfactual check on the smoke2 data, recomputed from `teacher_pairs.npy` and `teacher/*/scores.npy`: as coded, 6,815 of 13,490 negatives removed (50.5%) and 204 of 1,060 queries left with no negative (19.2%). This reproduces `targets_stats.json` exactly. Without the second sigmoid, 4,013 negatives (29.7%) and 54 queries (5.1%) are removed. The `score_teachers.py` docstring also calls the stored values "logits", which is wrong. Not changed in this step; decision needed (options: keep probabilities and drop the second sigmoid, or request raw logits with `activation_fn=nn.Identity()`). The ratio rule is also unstable when the best positive has a very small probability, so the threshold should be revisited as part of the same decision.
2. **Why 19.2% of queries and 50.5% of negatives were dropped in `03_targets`:** the measured counterfactual in item 1 reproduces both figures exactly, so the drop comes from the double sigmoid, not from the data. Of the 204 dropped queries, 86 are issue queries (13.0% of 660) and 118 are CornStack queries (29.5% of 400). The reason for the higher CornStack rate was not analysed.
3. **First invocation of `pipeline2.sh` failed with "Permission denied"** (first line of `runs/smoke2/pipeline.log`). The file is now `-rwx------`; the smoke was run afterwards. Not reproduced.
4. **Smoke granite-final barely moved** (5 steps, +0.72 on dev with CI spanning zero). Expected for 5 steps; not a signal.
5. **Smoke ettin-32m scored far below granite** (14.53 dev alone) after 5 steps. The loader reported unused MLM-head keys (`decoder.*`, `head.*`), which are ignored by design. The number reflects 5 steps only.
6. **Teacher ceiling on dev-large:** the mxbai row is a rerank over a granite+BM25 pool with recall@100 of 76.43% on smoke dev-large. It is bounded by that pool and is not a full-corpus number. This should be part of the §Review discussion.
7. **Mining script bugs** (holdout `query`/`text` KeyError; `list<string>` beyond 2 GiB): found while preparing decontamination. Fixed in `mine_issues.py`; `ISSUES.md` section 6.
8. **[Measured again in section 9.1, B3]** **Memory during decontamination:** with 8 workers the pass reached about 23 GB used and 8 GB available out of 31 GB. Final run used 6 workers. The full `prepare_data.py` loads all 154,751 pairs into Python objects. Measured: 4,072,057 negatives plus positives, about 4.2 million text occurrences averaging about 685 bytes each, so several GB of Python strings. Expect high RAM in stage 00; monitor it.
9. **Smoke-scale numbers are not full-scale numbers.** The smoke dev-large is 1,011 queries over 10 repositories; the full dev-large is 9,119 queries over 75 repositories (328,013 symbols).

## 9. Review resolutions and launch (2026-12-10)

Review verdict (run-2 review, CHANGES REQUESTED): blockers B1 to B5, majors M1 to M6, decisions D1 to D3. This section records the status of each with its evidence. Smoke numbers are not full-scale numbers.

### 9.1 Blockers and majors

| Finding | Status | Evidence |
| --- | --- | --- |
| B1 double sigmoid in `build_targets.py` | Fixed | Stored teacher scores are probabilities. `build_targets.py` recovers the logit, log(p/(1-p)) with p clipped to [1e-7, 1-1e-7], and z-scores it. The positive-aware ensemble probability is the mean of the stored probabilities. The filter applies only when the best positive's ensemble probability is at least 0.5 (`REF_GUARD`), the review's exact fix. Smoke postreview stage 03: 2,321 of 13,599 negatives removed (17.1%), 34 of 1,073 queries dropped (3.2%), guard off for 208 queries. The review's counterfactual on the old smoke2 data gave 16.7% and 2.5%. |
| B2 positive text skew (pre-PR text in training, HEAD text in eval) | Fixed (decision D3 adopted: pinned HEAD) | `prepare_data.py` resolves each positive with `bf.resolve_at_pin` at the pinned commit, the same rule as the dev-large qrels. Unresolved positives are dropped; a query with no resolved positive is dropped. Full run (`runs/run2-20261210-full/data/stats.json`): 154,691 positive keys; 109,134 resolved (97,303 of them with text different from the mined text; 26 more removed by pinned-text decontamination); 45,531 unresolved (29.4%); 24,366 candidate issue queries (25%) lost all positives and were dropped; 73,104 issue queries kept. |
| B3 RAM with 8 workers; full stage 00 peak not measured | Fixed (WORKERS default 4) | 10% probe (68 train repos, `runs/prepare-probe10/`): main process peak RSS 8.73 GB, exit 0, 169 s. 50% probe (338 repos, `runs/prepare-probe50/`): main process peak RSS 10.09 GB, exit 0, 348 s; host used memory sampled at 26 to 27.5 GB with six decontam workers, above the review's 22 to 23 GB, so the default is four. Full stage 00 with four workers: 867 s, completed; host used memory sampled 13 to 26 GB; no OOM. The full stage 00 peak was sampled, not logged (residual). |
| B4 stale-artifact trap (pairs.npy and teacher scores reused without a fingerprint) | Fixed | SHA-256 of `queries.parquet` and `docs.parquet` is written to `teacher_pairs.meta.json`, to each teacher's `inputs.json` and `scores.done.json`. `build_targets.py` refuses mismatched inputs and checks qid uniqueness and that pair row indices lie inside the tables. The refusal path was not exercised by a deliberate mismatch test (residual). |
| B5 train/dev-large content overlap | Fixed | Source 4 (dev-large corpus with the FocusBench-dev variants, and dev-large queries) is in `build_data.build_decontam_index` (exact and MinHash). Dev-large itself is checked against sources 1 to 3 only (`DecontamIndex.check(text, ignore_source=4)`); without this, each dev-large text matched itself. A first attempt showed the bug (337,136 false drops, zero dev-large kept); it was fixed and re-run before any output was used. Run-4 decontam (`runs/issues-mine/decontam-run4.log`): 3,231 train negatives removed by source 4 (784 exact, 2,447 MinHash), 33 positives and 37 queries dropped. |
| M1 silent clone skip; clones in TMPDIR; BUILD2 wrong about clones | Fixed | Clones moved to `/home/bokroxy/.local/state/pi/embed-repos` (rename). Full mode raises before stage work if any train clone is missing (0 missing; `retrieval_no_clone_repos` 0). Section 7 corrected. |
| M2 pool-reranker rows mixed with full-corpus rows | Fixed | `summarize2.py` writes two tables. The full-corpus table has no deltas against the teacher; the pool-reranker table has no deltas. |
| M3 MTEB(Code, v1) bar never evaluated | Mechanism fixed; numbers pending | `SUMMARY2` has an MTEB section: granite-final and ettin-32m against 54.43 (granite-small-r2, `RESULTS-run1.md`). A result with fewer than 12 tasks is labelled not comparable (the smoke run has 2 tasks). |
| M4 bf16 teacher logits (ties, quantisation) | Measured; bf16 kept (accepted) | 1,000 smoke2 pairs, `runs/probe-fp32/result.json`. fp32 is slower: mxbai 172.6 to 58.0 pairs/s (3.0x), gte 421.8 to 179.8 (2.3x), bge-m3 269.6 to 83.8 (3.2x). Max abs probability difference bf16 vs fp32: mxbai 0.054 (mean 0.0046), gte 0.026 (0.0028), bge-m3 0.013 (0.0006). The fp32 full-run cost is about 14 GPU-hours more (estimate: 1.80M pairs at the fp32 rates). The owner allows bf16 on GPU (fp16 is forbidden), so bf16 is kept and the quantisation is an accepted, documented residual. `rerank_focus.py` now raises on any non-finite score. |
| M5 ettin pin ships `pytorch_model.bin` only | Resolved by record | Transformers 5.27 loads `.bin` with `weights_only=True` by default (`transformers/modeling_utils.py:188`, `utils/hub.py:321`). The `models.lock.json` note records the decision. `train_summary.json` records `weights_format` and `lr`. |
| M6 ettin trained with the granite winner recipe at 1 epoch and applied at 2 epochs | Fixed (check added) | New stages 08a (learning rates 1e-4, 1e-5, 5e-5 at sweep length, granite winner recipe, dev-large only) and 08b (`select_ettin_lr.py`, same rule as the CornStack sweep). Stage 08 trains at the selected rate for `FINAL_EPOCHS`. The 1-to-2 epoch change is kept (as for granite) and is a residual. |
| Nits | Fixed | `score_teachers.py` and `build_targets.py` docstrings say probabilities. Licence field stored for the five pins. |

Found while fixing (not in the review):
- Retrieved negatives were never decontamination-checked; they are now (`ret_negative_decontam_removed`: 109 smoke, 1,252 full).
- Pinned positive text is decontamination-checked (`pos_pinned_decontam_hit`: 26 full).
- The dev-large self-match bug above.
- `build_data.build_decontam_index` return type widened to `dict[str, float]` (a float timing was typed as int).

### 9.2 Decisions

| Decision | Status | Consequence |
| --- | --- | --- |
| D1 comparator (which numbers decide pass or fail) | Open (owner) | Not needed for training. `SUMMARY2` prints the bar (best other full-corpus row) and no verdict. No release claim until decided. |
| D2 issue text in a published model; MPL-2.0 repositories (15) | Open (owner); release gate | Not needed to train. A PII and secret scan (emails, tokens, URLs) has not been run and is required before any release. |
| D3 positive text: pinned HEAD or pre-PR text | Adopted: pinned HEAD (review recommendation) | Matches the dev-large qrels and the LSP index. If the owner vetoes it, stage 00 and all three teacher stages must be re-run (about 6 GPU-hours). |

### 9.3 Smoke gate and launch

Smoke gate, run `smoke2-postreview` (`SMOKE=1`, unit `webtile-embed-run2-smoke-check`, 2026-12-10 19:35 to 20:07 UTC): 20 of 20 markers (`runs/smoke2-postreview/markers/`), `PIPELINE2 COMPLETE`. The ettin lr selection picked 1e-4 at smoke size (dev-large hybrid 23.28; 1e-5 gave 11.06; 5e-5 gave 17.49). That is a smoke result only. Smoke SUMMARY2, dev, for orientation: granite-untuned 27.70 / 31.07 (run-1 bar), granite-final 28.41 / 31.92, ettin-32m 16.73 / 26.78 (5 steps, not evidence), mxbai pool 37.61 / 34.77. Smoke MTEB ran 2 tasks and is labelled not comparable.

Full run, launched 2026-12-10 20:09:54 UTC:
- `RUN_ID=run2-20261210-full`, `SMOKE=0`, `WORKERS=4`, unit `webtile-embed-run2` (systemd-run --user), log `runs/run2-20261210-full/pipeline.log`, run directory `runs/run2-20261210-full/`.
- Stage 00 done in 867 s: 675 train repos, 75 dev-large repos, 670 retrieval repos with clones, 0 missing clones, decontam kept 154,691 of 154,761 train pairs, 73,104 issue queries, 60,000 CornStack rows, 1,937,496 docs. Dev-large: 9,119 queries, 13,856 qrels, 328,013 corpus symbols.
- Stage 01 (baselines) was running at the time of writing.

Monitoring:
- `systemctl --user is-active webtile-embed-run2.service`
- `grep -E "\] (START|DONE)|Traceback|Error" runs/run2-20261210-full/pipeline.log | tail`
- `tail -f runs/run2-20261210-full/pipeline.log` (Ctrl-C stops only the tail)
- `nvidia-smi --query-gpu=memory.used,utilization.gpu --format=csv`
- `free -m`
- Stop, only if needed: `systemctl --user stop webtile-embed-run2.service`. Rerunning the same command resumes at the first missing marker.

### 9.4 Revised full-run GPU-hour estimate

Basis: 73,104 issue queries and 60,000 CornStack rows (measured). Teacher pairs: 1,775,395 (measured at stage 02 start, `runs/run2-20261210-full/teacher_pairs.meta.json`; the pre-run estimate was 1.80 million). Rates are the measured ones in section 5.

| Stage | Basis | GPU hours |
| --- | --- | ---: |
| 01_baselines | 9,119 dev-large queries, granite plus BM25 (measured: 718 s wall) | 0.2 |
| 02_teacher_mxbai | 1.775M / 178.4 pairs/s | 2.77 |
| 02_teacher_gte | 1.775M / 438.0 pairs/s | 1.13 |
| 02_teacher_bgem3 | 1.775M / 287.7 pairs/s | 1.72 |
| 04_teacher_devlarge | 9,119 / 1.60 queries/s (measured) | 1.58 |
| 05_sweep (4 cells) | ratio 0: 73,104 / 40.4 q/s = 0.50 h per epoch (2 cells); ratio 0.3: 812 steps x 3.17 s = 0.72 h per epoch (2 cells); about 0.15 h dev-large eval per cell | 3.0 |
| 07_final_granite (2 epochs) | 1.0 to 1.44 h training plus eval | 1.5 (range 1.3 to 1.7) |
| 08a_ettin lr check (3 cells, 1 epoch) | 73,104 / 67.4 q/s = 0.30 h per cell, plus eval | 1.2 |
| 08_ettin32m (2 epochs) | 0.60 h plus eval | 0.8 |
| 09_mteb (2 students, 12 tasks) | not measured (run-1 granite wallclock 86.9 s; the per-task sum disagrees, see BUILD2 section 6 history) | 1.0 (range 0.5 to 2) |
| 00, 03, 06, 10 | CPU only | 0 |
| **Total** | | **about 15 (range 14 to 19)** |

The previous central estimate was 16.3 hours (the pre-review basis, see section 6). The drop comes from the 25% fewer issue queries after B2; the addition is the 1.2-hour ettin lr check. Not measured: the teacher pair count (measured at stage 02), full-scale MTEB wallclock, full-scale stage 00 peak RAM.

Disk (estimate): run directory about 2.2 GB (docs 0.36 GB, teacher and targets about 0.1 GB, nine student exports about 1.5 GB, dev-large 0.30 GB).

### 9.5 Residual risks (not fixed)

- Training data shrank: 25% of issue queries and 29% of positives have no symbol at the pin. Dropped rows are not analysed by language or repository.
- Mined negatives still come from the parent or merge snapshots; only their texts are stored, so they cannot be resolved at the pin. Negative text skew remains (the review did not require it fixed).
- The stale-input refusal (B4) is implemented but not exercised by a deliberate mismatch.
- The full-scale stage 00 peak RAM was sampled (about 26 GB host used), not logged with `/usr/bin/time -v`.
- Teachers run in bf16 (M4 accepted; quantisation measured above).
- The ettin lr check runs one epoch; the final ettin model trains two.
- FocusBench test repo-name overlap with train has not been checked (test is read only by hash; a repo-name check needs an owner decision).
- Full MTEB wallclock and the teacher pair count are unmeasured.
- pi-lens ast-grep `unchecked-throwing-call` errors on file and JSON reads (`build_targets.py`, `score_teachers.py`, `build_data.py`) were judged fail-fast by design (a missing input should stop the run) and were not wrapped. Pyright 1.1.402 (bunx) reports 0 errors and 0 warnings on all changed Python files.

### §Launch

Launched by the worker on 2026-12-10 20:09:54 UTC under unit `webtile-embed-run2`, after the smoke gate `smoke2-postreview` passed. The orchestrator should confirm decisions D1 and D2 before any release claim; D3 was adopted as the review recommended and can still be vetoed (see 9.2).
