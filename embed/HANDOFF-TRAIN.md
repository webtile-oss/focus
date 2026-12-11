# Handoff: finish the guardd embedding training pipeline

From: pi session joxo-7f (orchestrator), on 2026-12-09, at the owner's request ("Delegate the rest of the workflow phases to the antigravity").
To: Antigravity session joxo-8d.

## Start condition

Start only after the earlier pi workflow `wf_93204c15c81e` has stopped. Check this with:

```sh
jq -r .status ~/.pi/agent/workflows/wf_93204c15c81e/workflow.json
```

The answer must not be `running`. The owner cancels the workflow with `/workflows cancel wf_93204c15c81e`; if it still says `running`, ask joxo-7f instead of starting. Two writers in `embed/` at the same time would corrupt the work.

## What this is for

guardd is a planned open-source Go daemon (an "agentic LSP guardrail"). It keeps language-server diagnostics current and shared between coding agents, and it must be light enough for a Raspberry Pi running next to Webtile Scrape. The embedding model is a companion for one guardd feature only: natural-language search over language-server symbols.

Each indexed unit is a symbol, formatted as path, symbol kind, name, signature, doc comment and the start of the body. Every search hit is re-verified through the language server, and embeddings never gate diagnostics.

guardd will run the student in pure Go (GoMLX, `CGO_ENABLED=0`) and will also ship a static Model2Vec-style table. Exported artifacts must therefore stay simple: safetensors plus tokenizer.json, mean pooling, an optional final linear layer, and no custom code.

Plan of record: `embed/PLAN.md`. Revisions 5 to 7 override earlier text. Your own audit is in `embed/audit/REPORT.md`.

## Owner decisions in force

- Teachers:
  - `codefuse-ai/F2LLM-v2-330M`
  - `google/embeddinggemma-2`
  - `lightonai/LateOn-Code-pretrain`, used as a ranking teacher only
- UltraBERT is dropped.
- The licensing risk is accepted and must not be reopened.
- Never download or ingest the dataset `codefuse-ai/F2LLM-v2`.
- Students: `jhu-clsp/ettin-encoder-17m` is primary. `jhu-clsp/ettin-encoder-32m` is trained only if the 17m beats potion-code-16M-v2 by at least 3 NDCG@10 points on FocusBench dev, and its MTEB(Code, v1) mean is above 41.89.
- ComfyUI stays stopped. Do not stop `gitnexus-llama-embed.service` (2.4 GB of VRAM); about 6.5 GB of VRAM is free.
- Estimated full run: about 14 GPU hours (range 10 to 25).

## State at handoff

- FocusBench is built:
  - dev: `embed/bench/focusbench-dev/`, with 334 queries and 10,268 symbols;
  - test: `~/.local/share/webtile-focusbench/focusbench-test/`, with 485 queries;
  - total: 819 queries. That is below 1,200, so the decision margin is 3 NDCG@10 points.
  - Never print, inspect or tune on test queries. The test split is evaluated once, at the end, only through an explicit `--final` flag.
- Gate G1 (harness check) is in progress. It uses `embed/eval/mteb_run.py`, `embed/eval/g1_compare.py` and `embed/results/g1.json`.
  - potion-code-16M-v2 reproduced at 41.874 against 41.89 published: pass.
  - BM25 came out at 42.925 against 44.41 published: fail. The cancelled workflow's agent started a rerun pinned to bm25s 0.1.10, as systemd user unit `g1-bm25-0110.service`.
  - Let that unit finish; do not start a duplicate. If BM25 still misses by more than 0.3, find out which bm25s version and tokenizer produced the published numbers.
  - If it cannot be matched, record the reason in `g1.json`. Potion already validates the harness, so G1 may pass on potion alone if the BM25 mismatch is explained by the version.
- Environment:
  - `embed/.venv-ml` (Python 3.13, isolated) with torch 2.15.0+cu132, transformers 5.27.0, mteb 2.28.2, sentence-transformers, model2vec, bm25s and datasets.
  - Add packages only with `uv pip install --python embed/.venv-ml/bin/python ...` and `UV_HTTP_TIMEOUT=300`; downloads run at about 2 MB/s.
  - Never install pylate. Never use `trust_remote_code=True`.

## Rules for every run

- Hardening:
  - export `USE_HUB_KERNELS=0 HF_HUB_DISABLE_TELEMETRY=1 TOKENIZERS_PARALLELISM=false PYTHONUNBUFFERED=1`;
  - pass `use_kernels=False` wherever transformers accepts it;
  - pin every model and dataset to a full 40-character commit SHA in `embed/models.lock.json`.
- Use bf16 only. embeddinggemma-2 returns NaN in fp16.
- Run only one GPU job at a time.
- Jobs longer than a few minutes run detached through `systemd-run --user --collect --unit=<name>`, with logs under `embed/runs/`.
- Temporary files: `TMPDIR=/home/bokroxy/.local/state/pi/tmp/sessions/session.wV97lA81`. Never use `/tmp`, and never run `rm -r` or any recursive delete.
- Do not commit or push. Do not touch `AGENTS.md`, `CLAUDE.md` or `GEMINI.md`.
- Report measured numbers separately from estimates. Never claim a stage passed unless you ran it.

## Remaining phases

1. **Finish G1** as described above, and record the local paths of the MTEB(Code, v1) datasets.
2. **Data** (CPU and network only).
   - Sample about 20 to 25 CornStack shards with `hf_hub_download` and explicit file names. Weight them Go 8, JavaScript 6, Python 6, Java 3, PHP 1, Ruby 1, keeping the total under 30 GB compressed. Pin the dataset SHAs.
   - Convert positives and negatives to the guardd symbol format with tree-sitter. Remove the doc comment from 50% of rows (docstring dropout).
   - Decontaminate against all 12 MTEB(Code, v1) corpora and queries, and against the FocusBench dev and test corpora (hash only; never print test). Use exact SHA-256 on normalised text, then MinHash LSH at threshold 0.8.
   - Write `embed/data/train.parquet` (about 1.2M rows), `val.parquet` (10k rows), `build_data.py` and `DATA.md`.
3. **Build and smoke test.**
   - Read each teacher's model card, `config.json` and `modules.json`, and follow its pooling, prompts and dense layers exactly. F2LLM-v2 uses last-token pooling with an instruction on queries. embeddinggemma-2 is loaded text-only, in bf16, with its own prompts. LateOn-Code-pretrain is loaded with plain transformers and safetensors and scored with MaxSim.
   - Write these scripts:
     - `teachers/cache.py` (resumable);
     - `teachers/mine.py`: NV-Retriever positive-aware rule at 0.95, dropping rows where every teacher ranks a negative above the positive, keeping 4 negatives;
     - `train/distill.py`:
       - Stage 1: per-teacher projection heads with cosine loss.
       - Stage 2: InfoNCE plus z-scored Margin-MSE against the teacher ensemble, plus Matryoshka over {64, 128, 256}.
       - It must be resumable and export safetensors, the tokenizer and a JSON description.
     - `train/static.py`: static tier distilled from the teachers;
     - `eval/focus_eval.py`: NDCG@10 and MRR@10, BM25 with identifier splitting, hybrid RRF, and paired bootstrap 95% confidence intervals;
     - `pipeline.sh`: stages with done-markers, ablations (leave each teacher out, on 250k rows, with the 17m), the conditional 32m run, the static tier, and evaluation of the students, potion-code-16M-v2, BM25, granite-embedding-small-english-r2 and F2LLM-v2-80M.
   - Run `SMOKE=1` end to end until every stage passes. Measure the throughput of each teacher and student on 2k items, and write `embed/BUILD.md` with the revised GPU-hour estimate.
4. **Independent review before spending GPU hours.** Send joxo-7f a Joxo `live_message` that says the smoke run passed and gives the `BUILD.md` path. joxo-7f will review read-only and reply with findings. Do not launch the full run until those findings are resolved.
5. **Launch.**
   - Start the full pipeline as `systemd-run --user --collect --unit=webtile-embed-pipeline`, logging to `embed/runs/<run_id>/pipeline.log`.
   - Watch for about 10 minutes to confirm the first stage is progressing.
   - Update `BUILD.md` with the run id, the unit name, the monitoring commands and the estimate.
   - Reply to joxo-7f with the run id and the estimate.

## Done means

Done means the full pipeline is running as `webtile-embed-pipeline`, and the smoke run, review and launch evidence are recorded in `embed/BUILD.md`. Training results are reported separately when the run ends.
