# MTEB(Code, v1) train splits: decontamination and validation slices (T3)

Generated 2026-12-11T17:04:47+00:00 by `embed/data/mteb_train/decontam.py` (Joxo task 06b4a539), mteb 2.28.2, seed 20261211. Every number below comes from that run. Wall time 131.7 s; peak resident memory: main process 5.81 GB, largest worker 0.34 GB.

Large outputs (gitignored, main checkout): `embed/runs/run3/mteb_train/train/<task>/{queries,corpus,qrels}.jsonl`, `val/<task>/{queries,corpus,qrels}.jsonl`, `removed/<task>.jsonl` (removed train ids and the test source hit; FocusBench test hits are counted only, never listed) and `decontam_stats.json` (every count). Committed here: this file, `decontam.py`, and `val/<task>/{stats.json,query_ids.txt}`.

## Method

- **Train sources** (owner decision E-1): the train splits of the six tasks below at the revisions mteb pins, checked against `inventory.json`. Pairs are the `default` config's train qrels with score > 0; texts come from the `queries` and `corpus` configs. Every train corpus document is the positive of exactly one train query (1:1 in all six). CosQA is excluded (canary). CodeEditSearchRetrieval's Hub split named `train` is its evaluation split and is treated as test data.
- **Test side**: the evaluation queries (those with evaluation qrels) and the evaluation-qrels positive documents of all 12 MTEB(Code, v1) tasks; every FocusBench dev, run-2 dev-large and FocusBench test query and corpus text (corpus texts also as the two header-stripped variants run 2 used). FocusBench test was first verified with `sha256sum -c embed/bench/focusbench-test.sha256` (3 files, OK) and again inside the script.
- **Checks**: exact SHA-256 (first 128 bits) of the normalised text (whitespace collapsed, lower case), and MinHash with 128 permutations over 5-gram token shingles (character 5-grams for texts under 5 tokens), LSH with 18 bands of 7 rows, a hit when the estimated Jaccard over all 128 permutations is 0.8 or more. Hash functions are imported from run 2's `build_data.py`. Every train query and every train positive is checked, and every validation query and positive.
- **Removal rule**: a train pair is removed when its query or its positive document hits any test-side text, or when a record names one of the FocusBench test repositories (charmbracelet/bubbletea, encode/httpx, honojs/hono, clap-rs/clap). None of the six sources has a repository field; the filter scans every `meta_information` value (Apps: problem URL; CodeFeedbackST and CodeTransOceanContest: resource; CodeTransOceanDL: framework).
- **Shared-corpus distractors**: matches against non-positive documents of the MTEB test corpora are counted, never removed (owner decision). A training document's own entry in its task's corpus (same task, same row) is not counted as a match, because it is there by construction; that structural count is reported separately.
- **Validation slices** (seed 20261211): CodeTransOcean Contest and DL use the upstream `valid` split, checked against the test side like train data. The others hold out max(5%, 500) of the decontaminated train queries; those queries and their positives leave the training set. Slice corpus = positives plus distractors sampled from the remaining training positives (owner decision, option A): the student trains on these documents as positives of other queries, exactly as the MTEB test corpus contains every train document as a distractor. Validation-side removal (owner decision): every remaining train pair whose query or positive matches a validation query or validation positive, exact or MinHash >= 0.8, is removed from training before the distractors are drawn. Distractor count = round(target ratio x slice queries) - slice positives, capped by the available pool. Target ratio = MTEB test corpus size (the whole shared corpus, as mteb loads it) / number of test queries.

## Per task: decontamination of the train split

Query and doc columns count unique texts; `exact` = an exact hit, `MinHash` = a MinHash hit without an exact hit. Removed counts are pairs.

| Task (source) | Train rows in | Query exact | Query MinHash | Doc exact | Doc MinHash | Repo filter | Removed (test side) | After decontam | Moved to val | Removed (validation side) | Train final |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| AppsRetrieval (`CoIR-Retrieval/apps` @ `f22508f9`) | 5,000 | 0 | 4 | 0 | 2 | 0 | 5 | 4,995 | 500 | 6 | 4,489 |
| CodeFeedbackMT (`CoIR-Retrieval/codefeedback-mt` @ `b0f12fa0`) | 53,106 | 0 | 339 | 2,847 | 16 | 0 | 3,139 | 49,967 | 2,499 | 1 | 47,467 |
| CodeFeedbackST (`CoIR-Retrieval/codefeedback-st` @ `d213819e`) | 125,220 | 4,499 | 981 | 7,328 | 413 | 0 | 8,728 | 116,492 | 5,825 | 934 | 109,733 |
| CodeTransOceanContest (`CoIR-Retrieval/codetrans-contest` @ `20da4eb2`) | 561 | 0 | 0 | 0 | 0 | 0 | 0 | 561 | 0 | 0 | 561 |
| CodeTransOceanDL (`CoIR-Retrieval/codetrans-dl` @ `281562cb`) | 564 | 0 | 0 | 0 | 0 | 0 | 0 | 564 | 0 | 0 | 564 |
| SyntheticText2SQL (`CoIR-Retrieval/synthetic-text2sql` @ `686b8729`) | 100,000 | 5,520 | 133 | 5,643 | 65 | 0 | 5,835 | 94,165 | 4,709 | 249 | 89,207 |
| **Total** | 284,451 | | | | | | 17,707 | 266,744 | 13,533 | 1,190 | 252,021 |

## Removed train pairs by test source

A pair counts under every source its query or document hit, so a row can sum to more than the pairs removed.

| Task | mteb_test_query | mteb_test_positive | focusbench_dev | focusbench_devlarge | focusbench_test | Removed (exact) | Removed (MinHash only) |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| AppsRetrieval | 4 | 2 | 0 | 0 | 0 | 0 | 5 |
| CodeFeedbackMT | 45 | 3,097 | 0 | 1 | 0 | 2,847 | 292 |
| CodeFeedbackST | 5,770 | 7,443 | 1 | 11 | 0 | 7,417 | 1,311 |
| CodeTransOceanContest | 0 | 0 | 0 | 0 | 0 | 0 | 0 |
| CodeTransOceanDL | 0 | 0 | 0 | 0 | 0 | 0 | 0 |
| SyntheticText2SQL | 5,653 | 5,708 | 0 | 0 | 0 | 5,648 | 187 |

## Shared-corpus distractor overlap (counted, NOT removed: owner decision)

Clean training texts (after removal and the validation hold-out) that match, exactly or by MinHash, a non-positive document of an MTEB(Code, v1) test corpus. `Same task` = another document of the task's own test corpus; `Other tasks` = a document of another task's test corpus. The structural column counts training documents that are themselves documents of their own task's MTEB test corpus (CoIR shares one corpus across splits, so every one of them is a distractor in the test run).

| Task | Train docs that are own-test-corpus docs (structural) | Train queries matching | of which same task | of which other tasks | Train docs matching | of which same task | of which other tasks | Matched test corpora (queries; docs) |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| AppsRetrieval | 4,489 of 4,489 | 0 | 0 | 0 | 6 | 5 | 1 | none; AppsRetrieval 5, CodeFeedbackST 1 |
| CodeFeedbackMT | 47,467 of 47,467 | 760 | 0 | 760 | 9,643 | 2 | 9,643 | CodeFeedbackST 760; CodeFeedbackMT 2, CodeFeedbackST 9,643, SyntheticText2SQL 1 |
| CodeFeedbackST | 109,733 of 109,733 | 89 | 88 | 7 | 21,907 | 12,889 | 10,450 | CodeFeedbackMT 7, CodeFeedbackST 88; AppsRetrieval 2, CodeFeedbackMT 10,445, CodeFeedbackST 12,889, SyntheticText2SQL 6 |
| CodeTransOceanContest | 561 of 561 | 2 | 0 | 2 | 0 | 0 | 0 | AppsRetrieval 1, CodeFeedbackST 2; none |
| CodeTransOceanDL | 564 of 564 | 272 | 272 | 0 | 564 | 564 | 0 | CodeTransOceanDL 272; CodeTransOceanDL 564 |
| SyntheticText2SQL | 89,207 of 89,207 | 10 | 10 | 0 | 2,036 | 2,032 | 4 | SyntheticText2SQL 10; CodeFeedbackMT 1, CodeFeedbackST 4, SyntheticText2SQL 2,032 |

Validation slices, same check (queries; positives matching a non-positive test document other than their own entry):

- AppsRetrieval: queries 0 of 500; positives 0 of 500; positives that are own-test-corpus docs 500.
- CodeFeedbackMT: queries 41 of 2,499; positives 476 of 2,499; positives that are own-test-corpus docs 2,499.
- CodeFeedbackST: queries 5 of 5,825; positives 1,220 of 5,825; positives that are own-test-corpus docs 5,825.
- CodeTransOceanContest: queries 0 of 226; positives 0 of 226; positives that are own-test-corpus docs 226.
- CodeTransOceanDL: queries 32 of 72; positives 72 of 72; positives that are own-test-corpus docs 72.
- SyntheticText2SQL: queries 0 of 4,709; positives 123 of 4,709; positives that are own-test-corpus docs 4,709.

## Validation slices

| Task | Source | Queries | Positives | Distractors | Corpus | Target ratio (test corpus / test queries) | Ratio reached | Slice pairs removed by test-side check |
| --- | --- | ---: | ---: | ---: | ---: | --- | ---: | ---: |
| AppsRetrieval | held out max(5% of 4995 decontaminated train queries, 500) = 500 | 500 | 500 | 664 | 1,164 | 2.328 (8,765 / 3,765) | 2.328 | 0 |
| CodeFeedbackMT | held out max(5% of 49967 decontaminated train queries, 500) = 2499 | 2,499 | 2,499 | 9,996 | 12,495 | 4.9998 (66,383 / 13,277) | 5.0 | 0 |
| CodeFeedbackST | held out max(5% of 116492 decontaminated train queries, 500) = 5825 | 5,825 | 5,825 | 23,299 | 29,124 | 4.9999 (156,526 / 31,306) | 4.9998 | 0 |
| CodeTransOceanContest | upstream 'valid' split | 226 | 226 | 561 | 787 | 4.5611 (1,008 / 221) | 3.4823 | 0 |
| CodeTransOceanDL | upstream 'valid' split | 72 | 72 | 254 | 326 | 4.5333 (816 / 180) | 4.5278 | 0 |
| SyntheticText2SQL | held out max(5% of 94165 decontaminated train queries, 500) = 4709 | 4,709 | 4,709 | 80,482 | 85,191 | 18.0911 (105,851 / 5,851) | 18.0911 | 0 |

- CodeTransOceanContest: target ratio not reachable: only 561 remaining training positives for 226 validation queries.

Validation-side removal (removed from training): unique train texts that match a validation query or validation positive. The CoIR train splits contain internal duplicates, so a held-out query or positive can also exist under another id in training; those pairs are removed here.

- AppsRetrieval: train queries 0 exact + 6 MinHash only; train docs 0 exact + 0 MinHash only; pairs removed 6.
- CodeFeedbackMT: train queries 0 exact + 0 MinHash only; train docs 1 exact + 0 MinHash only; pairs removed 1.
- CodeFeedbackST: train queries 768 exact + 155 MinHash only; train docs 762 exact + 11 MinHash only; pairs removed 934.
- CodeTransOceanContest: train queries 0 exact + 0 MinHash only; train docs 0 exact + 0 MinHash only; pairs removed 0.
- CodeTransOceanDL: train queries 0 exact + 0 MinHash only; train docs 0 exact + 0 MinHash only; pairs removed 0.
- SyntheticText2SQL: train queries 2 exact + 102 MinHash only; train docs 89 exact + 63 MinHash only; pairs removed 249.

Internal duplicates of the CoIR train splits (reported, not deduplicated beyond the rules above; T7 decides): distinct normalised texts among the final train queries and documents.

- AppsRetrieval: queries 4,489 distinct of 4,489; documents 4,488 distinct of 4,489.
- CodeFeedbackMT: queries 47,467 distinct of 47,467; documents 47,467 distinct of 47,467.
- CodeFeedbackST: queries 103,223 distinct of 109,733; documents 103,216 distinct of 109,733.
- CodeTransOceanContest: queries 561 distinct of 561; documents 561 distinct of 561.
- CodeTransOceanDL: queries 161 distinct of 564; documents 187 distinct of 564.
- SyntheticText2SQL: queries 89,164 distinct of 89,207; documents 88,571 distinct of 89,207.

## Test side indexed

| MTEB task | Subsets | Test queries | Test positives | Corpus docs | Non-positive docs (distractor index) |
| --- | ---: | ---: | ---: | ---: | ---: |
| AppsRetrieval | 1 | 3,765 | 3,765 | 8,765 | 5,000 |
| CodeEditSearchRetrieval | 13 | 13,000 | 13,000 | 13,000 | 0 |
| CodeFeedbackMT | 1 | 13,277 | 13,277 | 66,383 | 53,106 |
| CodeFeedbackST | 1 | 31,306 | 31,306 | 156,526 | 125,220 |
| CodeSearchNetCCRetrieval | 6 | 52,561 | 52,561 | 1,005,474 | 952,913 |
| CodeSearchNetRetrieval | 6 | 6,000 | 6,000 | 6,000 | 0 |
| CodeTransOceanContest | 1 | 221 | 221 | 1,008 | 787 |
| CodeTransOceanDL | 1 | 180 | 180 | 816 | 636 |
| CosQA | 1 | 500 | 500 | 20,604 | 20,104 |
| COIRCodeSearchNetRetrieval | 6 | 52,561 | 52,561 | 1,003,765 | 951,204 |
| StackOverflowQA | 1 | 1,994 | 1,994 | 19,931 | 17,937 |
| SyntheticText2SQL | 1 | 5,851 | 5,851 | 105,851 | 100,000 |

FocusBench dev: 10,602 rows, 29,725 hashed texts. Dev-large: 337,132 rows, 970,749 hashed texts. Removal index: 1,388,213 exact entries, 1,372,794 MinHash signatures. Distractor index: 2,226,906 exact entries, 2,216,002 MinHash signatures.

## FocusBench test check (counts only)

Files verified against `embed/bench/focusbench-test.sha256`. Rows hashed: 8,940; texts hashed: 25,307. Train queries hitting it: 0; train positives hitting it: 0; train pairs removed for it: 0; validation pairs removed for it: 0. Train pairs removed by the repository filter: 0. No FocusBench test text, id or snippet was printed, logged or stored.

## Not done in this task

- Run-2 training data, CornStack and commit-message data were not re-checked against this test side (out of scope for T3 run 3).
- Shared-corpus distractor matches are counted, not removed: owner decision.
- Near-duplicates inside a training split (for example SyntheticText2SQL's similar SQL answers) are not deduplicated here; that is T7's build step.
- SyntheticText2SQL's `context` column and the `meta_information` fields are not copied to the outputs (MTEB embeds only `text`); T7 can join them back by id.
