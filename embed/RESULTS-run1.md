# Results: run-20261209-full (2026-12-10)

All numbers below are measured on FocusBench dev: 334 queries over 4 repositories, NDCG@10 × 100. The 95% confidence intervals are about ±3.5 points. The FocusBench test split was not touched.

Raw files: `runs/run-20261209-full/results/` and `runs/run-20261209-full/SUMMARY.md`.

## FocusBench dev

| Model | Parameters | Alone | + BM25 (RRF) | Symbols with doc | Symbols without doc |
| --- | --- | ---: | ---: | ---: | ---: |
| granite-embedding-small-english-r2 (Apache-2.0) | 47.7M | **27.70** | **31.07** | 25.96 | 29.28 |
| embeddinggemma-2 (teacher) | about 300M | 26.38 | 28.29 | n/a | 31.46 |
| BM25 with identifier splitting | n/a | 26.20 | n/a | 33.34 | 19.71 |
| LateOn-Code-pretrain (teacher, MaxSim) | 149M | 21.71 | not run | not run | not run |
| F2LLM-v2-330M (teacher) | 334M | 21.08 | 26.75 | n/a | 25.00 |
| F2LLM-v2-80M | 80M | 18.98 | 25.66 | 16.49 | 21.25 |
| potion-code-16M-v2 (static) | 16M | 16.98 | 23.75 | 20.41 | 13.86 |
| our static tier, 256 dims | 12.9M | 16.91 | 23.92 | 21.16 | 13.04 |
| our ettin-17m student | 17M | 15.45 | 23.61 | 11.63 | 18.92 |

Ablations with ettin-17m on 250k rows:
- all three teachers: 14.08
- without F2LLM: 11.77
- without embeddinggemma-2: 15.04
- without LateOn: 12.87

All four overlap within their confidence intervals.

MTEB(Code, v1) 12-task means:

| Model | Mean |
| --- | ---: |
| granite-small-r2 | 54.43 |
| ettin-17m | 48.82 |
| potion-code-16M-v2 | 41.87 |
| static-256d | 39.57 |
| F2LLM-v2-80M | 61.69 |

The 32m gate did not pass: the 17m hybrid scored 23.61, below the 29.20 required.

## Findings

1. **The teachers' ceiling on guardd's task is low.** On issue-style queries the teachers score 21 to 26. None of them beats granite-small-r2 (27.70) or granite plus BM25 (31.07).
2. **Distillation lost a further 6 to 11 points** relative to the teachers. The student learned the training task well: its Stage 2 validation loss was 0.18 and its MTEB score is 48.82. The training data, CornStack docstring-to-code pairs, does not resemble issue-style queries over repository symbols.
3. **Leaderboard scores do not predict FocusBench.** F2LLM-v2-80M scores 61.69 on MTEB in our run (67.97 published) but 18.98 on FocusBench.
4. **BM25 and embeddings are complementary.** BM25 is strongest on symbols that have doc comments (33.34). The embedding models are stronger on symbols without one: granite 29.28, embeddinggemma-2 31.46.

## Pi cost reference (arithmetic from config.json, not measured)

| Model | Hidden size | Layers | Transformer body | Vocabulary table | Compute per token |
| --- | ---: | ---: | ---: | ---: | --- |
| granite-small-r2 | 384 | 12 | about 28.3M | 19.3M | about 7 times ettin-17m, about 2.3 times ettin-32m |
| ettin-17m | 256 | 7 | about 3.9M | 12.9M | baseline |
