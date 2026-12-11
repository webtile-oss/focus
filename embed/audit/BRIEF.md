# Audit brief: guardd code-search embedding model, before any training

Requested by: Salman (owner), through the pi session joxo-7f, on 2026-12-09.
Auditor: the Antigravity session joxo-8d.
Mode: adversarial and read-only. The owner wants this audit finished before any model training or other ML work starts.

## What is being audited

guardd is a proposed open-source Go daemon. It keeps language-server diagnostics fresh and shares them between coding agents, and it must run on a Raspberry Pi next to Webtile Scrape. Embeddings play only one role in it: natural-language search over language-server symbols. Every search hit is re-checked through the language server. Embeddings never decide pass or fail and never hide a diagnostic.

The plan is to train a small single-vector code embedding student, about 17M to 32M parameters, by distilling several larger teachers on the local RTX 3080 (10 GB). The student, plus a static (Model2Vec-style) model distilled from it, would ship in guardd.

Read these first:
- `embed/PLAN.md`: the full plan, with revisions 1 to 4 appended in order. Later revisions override earlier ones.
- `embed/audit/trainbench-results.jsonl`: measured GPU throughput.
- `embed/audit/trainbench-bench.py`: the script that produced those numbers.

Decisions the owner has already made:
- The work lives in this repository (webtile-focus).
- There are four teachers, one per model family:
  - codefuse-ai/F2LLM-v2-330M (Qwen3)
  - google/embeddinggemma-2 (Gemma)
  - dmis-lab/UltraBERT-Embed-150M (UltraBERT)
  - lightonai/LateOn-Code (ModernBERT, multi-vector, used as a ranking teacher)
- Student candidates: jhu-clsp/ettin-encoder-17m and -32m, with -68m optional.
- The private benchmark (FocusBench) uses TypeScript, Python and Go repositories. The orchestrator may add one more language cloned from GitHub if the benchmark is too small.

## Questions to answer

For each item, give a verdict: confirmed, contradicted or unverified. Attach evidence for every verdict: a URL you actually read, or a command and its output. Do not use search snippets or your own memory as evidence.

1. **Licences.**
   - Check the licence of each of the four teachers, the Ettin students, CornStack (nomic-ai/cornstack-*-v1) and the F2LLM-v2 training dataset (codefuse-ai/F2LLM-v2).
   - Check whether any model card or terms forbid using a model's outputs to train another model.
   - Check whether embeddinggemma-2 really is Apache-2.0. Its predecessor, embeddinggemma-300m, is under the Gemma terms.
   - Check whether any dataset inside F2LLM-v2 carries a non-commercial licence.
2. **Benchmark contamination.**
   - Find which teachers trained on CoIR or MTEB(Code, v1) training or test splits. LateOn-Code says it fine-tuned on CoIR train splits.
   - Check whether CornStack overlaps the MTEB(Code, v1) test corpora. CodeSearchNet-derived tasks are the main risk.
   - Propose a concrete deduplication method (exact hashes and near-duplicate hashes) and estimate its cost.
3. **Numbers in PLAN.md.** Re-derive each of these independently:
   - MTEB(Code, v1) has 12 tasks.
   - The 11-task averages from github.com/embeddings-benchmark/results: potion-code-16M-v2 41.47, LateOn-Code-edge 67.04, F2LLM-v2-330M 77.26. CodeEditSearchRetrieval was missing from all three.
   - The potion-code-16M-v2 CoIR table.
   - The Ettin and F2LLM-v2 splits between vocabulary parameters and transformer parameters.
   - The roughly 45-hour training estimate in the orchestrator's last chat answer:
     - teachers over 1.2M pairs: about 6 to 7 hours
     - 17m student: about 2.3 hours
     - 32m student: about 4.5 hours
     - 68m student: about 16 hours
     - leave-one-teacher-out ablations: about 7 hours
     - MTEB evaluation of 5 models: about 5 hours
4. **Method.** Is the distillation design sound? Look at:
   - Multi-teacher distillation (Jasper and Stella, arXiv 2412.19048), including how to align teachers whose output dimensions differ.
   - Margin-MSE (arXiv 2010.02666).
   - Using teacher agreement to filter false negatives.
   - NV-Retriever positive-aware hard-negative mining (arXiv 2407.15831).
   - GradCache, for large contrastive batches in little VRAM (arXiv 2101.06983).
   - Matryoshka representation learning (arXiv 2205.13147).
   - MobileLLM's deep-and-thin finding for small models (arXiv 2402.14905).
   - Whether Ettin is the right student base, or whether a better one exists below 40M parameters with a permissive licence.
   - Anything important the plan misses.
5. **Pi deployment.**
   - Can a ModernBERT-style encoder run in pure Go with `CGO_ENABLED=0` at usable speed on a Raspberry Pi 4 or 5? Name concrete libraries and their state.
   - If it cannot, does the static-model tier alone justify the project?
   - Is the ready-made codefuse-ai/F2LLM-v2-80M (Apache-2.0, 67.97 on MTEB Code) good enough that training is unnecessary?
6. **FocusBench design.**
   - Is TypeScript, Python and Go enough? Which fourth language and repository would you add, and why?
   - How should queries be written so they do not leak the training distribution? Docstring-derived queries look exactly like CornStack's training data.
   - How large must the benchmark be to separate models that differ by 1 point (statistical power)?
   - How should the never-looked-at final test split be held back?
7. **Security of the training environment.**
   - In the throughput run, transformers 5.27 downloaded and executed a Hub kernel without being asked: `~/.cache/huggingface/hub/kernels--kernels-community--rotary/.../layers.py`. Explain why this happened and how to pin or disable it.
   - Determine whether UltraBERT-Embed-150M, embeddinggemma-2 or LateOn-Code (through pylate) need `trust_remote_code`. If any does, read that code and report what it does.
   - Review the planned Python dependencies: transformers, sentence-transformers, mteb, model2vec, datasets, tree-sitter, tree-sitter-language-pack, bm25s and pylate.
8. **Resources.**
   - The GPU is shared with ComfyUI (pid 224169, 3.4 GB VRAM, 16.8 GB RAM) and gitnexus-llama-embed.service (2.4 GB VRAM).
   - Disk: CornStack shards are about 1.3 GB each, with 242 files for Python alone.
   - Is the plan feasible on this machine without disturbing other work? What should be sampled instead of downloaded in full?

## Rules

- Read only. Do not train, run GPU jobs, install packages, start services or download datasets larger than 100 MB. Reading model configs, cards and code from Hugging Face or GitHub is fine.
- Write only `embed/audit/REPORT.md`. Do not edit any other file. Do not touch `AGENTS.md`, `CLAUDE.md` or `GEMINI.md`.
- Use `TMPDIR=~/.local/state/pi/tmp/<your lane>` for scratch files. Never use `/tmp`, and never run recursive deletes.
- Do not commit or push.

## Deliverable

Write `embed/audit/REPORT.md` containing:
1. A one-line overall verdict: go, go with changes, or no-go.
2. Findings, each marked blocker, major, minor or nit, each with its evidence.
3. Your verdict and evidence for every question 1 to 8 above.
4. A list of the exact changes to PLAN.md you recommend.

Then reply to joxo-7f through Joxo `live_message` with the verdict and the file path.
