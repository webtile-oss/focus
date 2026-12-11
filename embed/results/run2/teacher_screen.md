# Teacher screen, run 2 (FocusBench dev)

All numbers: FocusBench dev (334 queries, 4 repositories), pooled NDCG@10 x100. The locked test split was not loaded.
Embeddings: full-corpus ranking. Cross-encoders: reranking of a pool of 100 symbols per query (RRF of granite-small-r2 and BM25-ident); their scores are not directly comparable with full-corpus scores.
+BM25 = RRF with BM25-ident (cross-encoders: over the same pool). No-doc and with-doc columns are the alone scores split by whether the target symbol has a doc comment.
Wallclock: focus_eval.py total (model load, encoding, ranking) or rerank_focus.py scorer time (load and scoring, not the pool). Peak VRAM: torch max allocated during the run, RTX 3080, bf16.

## Candidates

| Model | Kind | Licence | Params (M) | Alone | +BM25 | No-doc alone | With-doc alone | Pool recall@100 | Wallclock (s) | Peak VRAM (MiB) | Status |
| --- | --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| `mixedbread-ai/mxbai-rerank-base-v2` | cross-encoder | apache-2.0 | 494.0 | 37.61 | 34.77 | 34.55 | 40.97 | 76.60 | 199.21 | 1536.40 | measured in run 2 |
| `Alibaba-NLP/gte-reranker-modernbert-base` | cross-encoder | apache-2.0 | 149.6 | 34.65 | 34.23 | 34.22 | 35.13 | 76.60 | 82.64 | 672.10 | measured in run 2 |
| `ibm-granite/granite-embedding-reranker-english-r2` | cross-encoder | apache-2.0 | 149.6 | 36.23 | 33.97 | 35.92 | 36.56 | 76.60 | 81.73 | 672.10 | measured in run 2 |
| `BAAI/bge-reranker-v2-m3` | cross-encoder | apache-2.0 | 567.8 | 34.28 | 33.73 | 30.58 | 38.36 | 76.60 | 130.60 | 1443.70 | measured in run 2 |
| `Qwen/Qwen3-Reranker-0.6B` | cross-encoder | apache-2.0 | 595.8 | 34.04 | 33.15 | 30.43 | 38.02 | 76.60 | 314.13 | 1587.10 | measured in run 2 |
| `Kwaipilot/OASIS-code-embedding-1.5B` | embedding | mit | 1543.7 | 29.00 | 31.47 | 33.57 | 23.97 | n/a | 161.04 | 3516.70 | measured in run 2 |
| `ibm-granite/granite-embedding-small-english-r2` | embedding | apache-2.0 | 47.7 | 27.70 | 31.07 | 29.28 | 25.96 | n/a | 17.34 | n/a | measured in run 1 (reused) |
| `ibm-granite/granite-embedding-english-r2` | embedding | apache-2.0 | 149.0 | 27.21 | 29.69 | 29.98 | 24.17 | n/a | 45.82 | 1095.00 | measured in run 2 |
| `lightonai/LateOn-Code` | late-interaction (MaxSim) | apache-2.0 | 149.0 | 23.37 | 28.78 | 25.99 | 20.48 | n/a | 44.62 | 835.40 | measured in run 2 |
| `google/embeddinggemma-2` | embedding | apache-2.0 | 300.0 (approximate, from RESULTS-run1) | 26.38 | 28.29 | 31.46 | 20.79 | n/a | 80.84 | n/a | measured in run 1 (reused) |
| `Qwen/Qwen3-Embedding-0.6B` | embedding | apache-2.0 | 595.8 | 23.34 | 28.17 | 24.39 | 22.19 | n/a | 104.27 | 2146.70 | measured in run 2 |
| `codefuse-ai/F2LLM-v2-1.7B` | embedding | apache-2.0 | 1720.6 | 22.56 | 27.62 | 26.31 | 18.43 | n/a | 239.15 | 3734.80 | measured in run 2 |
| `codefuse-ai/F2LLM-v2-0.6B` | embedding | apache-2.0 | 596.0 | 21.14 | 26.91 | 23.01 | 19.09 | n/a | 128.69 | 1610.00 | measured in run 2 |
| `Alibaba-NLP/gte-modernbert-base` | embedding | apache-2.0 | 149.0 | 20.99 | 26.83 | 24.45 | 17.18 | n/a | 45.85 | 1095.00 | measured in run 2 |
| `codefuse-ai/F2LLM-v2-330M` | embedding | apache-2.0 | 334.0 | 21.08 | 26.75 | 25.00 | 16.77 | n/a | 65.53 | n/a | measured in run 1 (reused) |
| `codefuse-ai/F2LLM-v2-80M` | embedding | apache-2.0 | 80.0 | 18.98 | 25.66 | 21.25 | 16.49 | n/a | 26.82 | n/a | measured in run 1 (reused) |
| `Shuu12121/CodeSearch-ModernBERT-Crow-Plus` | embedding | apache-2.0 | 151.7 | 16.03 | 23.55 | 16.69 | 15.30 | n/a | 37.28 | 1384.20 | measured in run 2 |
| `BAAI/bge-code-v1` | embedding | apache-2.0 | 1543.3 | 3.80 | 18.18 | 1.74 | 6.06 | n/a | 201.62 | 3488.10 | measured in run 2 |
| `lightonai/LateOn-Code-pretrain` | maxsim | apache-2.0 | 149.0 | 21.71 | n/a | n/a | n/a | n/a | n/a | n/a | measured in run 1 (reused) |
| `bm25-ident` | bm25 | n/a | n/a | 26.20 | n/a | 19.71 | 33.34 | n/a | 0.67 | n/a | measured in run 1 (reused) |

Bar (from run 1): granite-small-r2 27.70 alone, 31.07 with BM25; embeddinggemma-2 26.38 / 28.29; BM25-ident 26.20.

Owner bar check. Embedding models measured on the full corpus that beat both granite-small-r2 numbers (alone above 27.70 and +BM25 above 31.07): Kwaipilot/OASIS-code-embedding-1.5B.
Cross-encoders are scored on the 100-symbol pool that granite-small-r2 and BM25-ident produce, so their numbers are a reranking stage on top of that first stage, not a full-corpus replacement. Reranker rows above both bars (pool basis): Alibaba-NLP/gte-reranker-modernbert-base, BAAI/bge-reranker-v2-m3, Qwen/Qwen3-Reranker-0.6B, ibm-granite/granite-embedding-reranker-english-r2, mixedbread-ai/mxbai-rerank-base-v2.

Paired difference to granite-small-r2 (candidate minus granite; 95% bootstrap CI over the 334 queries):

| Model | Alone diff [CI] | +BM25 diff [CI] |
| --- | ---: | ---: |
| `mixedbread-ai/mxbai-rerank-base-v2` | +9.91 [+6.66, +13.33] | +3.70 [+1.54, +5.84] |
| `Alibaba-NLP/gte-reranker-modernbert-base` | +6.95 [+3.54, +10.53] | +3.16 [+0.84, +5.53] |
| `ibm-granite/granite-embedding-reranker-english-r2` | +8.53 [+5.38, +11.74] | +2.90 [+0.84, +5.05] |
| `BAAI/bge-reranker-v2-m3` | +6.58 [+3.12, +10.39] | +2.66 [+0.42, +5.01] |
| `Qwen/Qwen3-Reranker-0.6B` | +6.34 [+3.18, +9.48] | +2.08 [-0.13, +4.33] |
| `Kwaipilot/OASIS-code-embedding-1.5B` | +1.30 [-1.64, +4.36] | +0.40 [-1.92, +2.71] |
| `ibm-granite/granite-embedding-english-r2` | -0.49 [-2.88, +1.96] | -1.38 [-3.02, +0.28] |
| `lightonai/LateOn-Code` | -4.33 [-7.38, -1.50] | -2.29 [-4.48, -0.12] |
| `google/embeddinggemma-2` | -1.32 [-4.46, +1.94] | -2.78 [-5.07, -0.51] |
| `Qwen/Qwen3-Embedding-0.6B` | -4.36 [-7.28, -1.59] | -2.90 [-5.29, -0.59] |
| `codefuse-ai/F2LLM-v2-1.7B` | -5.14 [-8.18, -2.14] | -3.44 [-5.65, -1.34] |
| `codefuse-ai/F2LLM-v2-0.6B` | -6.56 [-9.42, -3.69] | -4.16 [-6.28, -2.09] |
| `Alibaba-NLP/gte-modernbert-base` | -6.71 [-9.95, -3.64] | -4.24 [-6.24, -2.11] |
| `codefuse-ai/F2LLM-v2-330M` | -6.62 [-9.30, -4.01] | -4.32 [-6.30, -2.38] |
| `codefuse-ai/F2LLM-v2-80M` | -8.72 [-11.74, -5.76] | -5.41 [-7.69, -3.09] |
| `Shuu12121/CodeSearch-ModernBERT-Crow-Plus` | -11.67 [-15.05, -8.20] | -7.52 [-10.12, -4.99] |
| `BAAI/bge-code-v1` | -23.90 [-27.84, -19.85] | -12.89 [-16.46, -9.22] |

## Recommendation for run 2

Ranked by +BM25 NDCG@10, one per architecture family:

1. `mixedbread-ai/mxbai-rerank-base-v2` (cross-encoder, Qwen2): alone 37.61, +BM25 34.77.
2. `Alibaba-NLP/gte-reranker-modernbert-base` (cross-encoder, ModernBERT): alone 34.65, +BM25 34.23.
3. `BAAI/bge-reranker-v2-m3` (cross-encoder, XLM-RoBERTa): alone 34.28, +BM25 33.73.

Best embedding teacher: `Kwaipilot/OASIS-code-embedding-1.5B` (1544M params, Qwen2), alone 29.00, +BM25 31.47. Its +BM25 difference to granite-small-r2 is +0.40 [-1.92, +2.71], which is not significant. It is not in the list above because its family (Qwen2 architecture) is shared with the top reranker. Use it in place of the third entry if an embedding teacher is required.

## Skipped before download

| Model | Licence | Native load (trust_remote_code=False) | Reason |
| --- | --- | --- | --- |
| `Qodo/Qodo-Embed-1-1.5B` | other | yes | licence tag 'other' cannot be verified as Apache-2.0, MIT or BSD |
| `Salesforce/SFR-Embedding-Code-400M_R` | cc-by-nc-4.0 | no | CC-BY-NC-4.0 (non-commercial) |
| `Salesforce/codet5p-110m-embedding` | bsd-3-clause | no | BSD-3-Clause, but CodeT5p_Embedding needs trust_remote_code |
| `jinaai/jina-code-embeddings-0.5b` | cc-by-nc-4.0 | yes | CC-BY-NC-4.0 (non-commercial) |
| `jinaai/jina-code-embeddings-1.5b` | cc-by-nc-4.0 | yes | CC-BY-NC-4.0 (non-commercial) |
| `jinaai/jina-embeddings-v2-base-code` | apache-2.0 | yes | Apache-2.0, but JinaBert needs trust_remote_code |
| `nomic-ai/CodeRankEmbed` | mit | yes | MIT, but NomicBert needs trust_remote_code (not a native transformers architecture) |
Sanity checks on the embedding path (run once, on bge-code-v1): our HubDenseEncoder matches sentence-transformers' own loader (cosine at least 0.998 for documents and queries), and batch size 16 versus 1 changes embeddings by at most 0.0012 cosine. Its low dense score is therefore the model under the card's prompt, not a loading fault.

Licences and native loading were checked against the Hub API and the config and tokenizer files (fetch.py, preflight.json).
