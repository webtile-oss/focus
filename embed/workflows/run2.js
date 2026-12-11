// guardd embedding run 2, as a pi-subagents async workflow (owner request, 2026-12-10).
// Launch from the repo root: subagent({ workflow: "./embed/workflows/run2.js", async: true })
const M = "anthropic/claude-haiku-5-5:high";
const R = "/home/bokroxy/Documents/GitHub/webtile-focus";
const COMMON = [
  "PROJECT CONTEXT (you start cold; read carefully):",
  `- Repo ${R}. Work ONLY inside ${R}/embed/, and only in the files your task assigns to you; other sessions build Go code elsewhere in the repo. Never touch files outside embed/, nor AGENTS.md, CLAUDE.md, GEMINI.md or the repo-root .gitignore. Do not commit or push.`,
  "- Product: guardd / Webtile Focus, an open-source Go daemon that keeps language-server diagnostics fresh and shared between coding agents, light enough for a Raspberry Pi. The embedding model serves ONE feature: natural-language search over LSP symbols (unit text = '<path> <kind> <name>\\n<signature>\\n<doc>\\n<first 40 body lines>'), always combined with BM25 (identifier splitting) via RRF; every hit is re-verified by the language server. Exported students must stay simple for pure-Go inference: safetensors + tokenizer.json + documented mean/CLS pooling, no custom code.",
  `- Read first: ${R}/embed/PLAN.md (Revision 8 is this run's plan), ${R}/embed/RESULTS-run1.md, ${R}/embed/BUILD.md, ${R}/embed/audit/PRELAUNCH-REVIEW.md.`,
  "- OWNER RULE: nothing ships unless our model beats EVERY measured model. Student budget <= 65M parameters. FocusBench dev NDCG@10 bar: granite-embedding-small-english-r2 27.70 alone and 31.07 with BM25; embeddinggemma-2 26.38/28.29; BM25-ident 26.20; every screened teacher. MTEB(Code, v1): beat granite-small-r2 54.43; F2LLM-v2-80M 61.69 is a stretch.",
  "- Licence rule (owner decision B): Apache-2.0/MIT/BSD weights allowed even with mixed training data; NEVER non-commercial or research-only weights; NEVER trust_remote_code=True; never ingest the dataset codefuse-ai/F2LLM-v2.",
  `- FocusBench dev: ${R}/embed/bench/focusbench-dev/ (334 queries; repos spf13/cobra, pallets/click, colinhacks/zod, BurntSushi/ripgrep). Test is LOCKED: /home/bokroxy/.local/share/webtile-focusbench/focusbench-test/ (repos charmbracelet/bubbletea, encode/httpx, honojs/hono, clap-rs/clap); read it only for dedup hashing, never evaluate or print it. Builder to reuse: ${R}/embed/bench/build_focusbench.py.`,
  `- Python: ${R}/embed/.venv-ml (isolated; torch 2.15 cu132, transformers 5.27, mteb 2.28.2, sentence-transformers 6.3, tree-sitter, datasketch). Extra packages only via: UV_HTTP_TIMEOUT=300 uv pip install --python ${R}/embed/.venv-ml/bin/python <pkgs>. Never pylate.`,
  `- Hardening for every python run: USE_HUB_KERNELS=0 HF_HUB_DISABLE_TELEMETRY=1 TOKENIZERS_PARALLELISM=false PYTHONUNBUFFERED=1; use_kernels=False; trust_remote_code=False; pin every model/dataset by 40-char SHA in ${R}/embed/models.lock.json. bf16 only on GPU (never fp16). MTEB runs need dataset access: prefix with WEBTILE_MTEB_ONLINE_DATA=1 HF_HUB_OFFLINE=0 HF_DATASETS_OFFLINE=0 (see pipeline.sh); training runs offline.`,
  "- TMPDIR=/home/bokroxy/.local/state/pi/tmp/embed-pipeline and TORCHINDUCTOR_CACHE_DIR=$TMPDIR/torchinductor. Never /tmp. Never rm -r or any recursive delete.",
  "- GPU: RTX 3080 10 GB shared with gitnexus-llama-embed.service (2.4 GB; keep it running), about 6 GB free. ONE GPU job at a time.",
  `- Long jobs run detached: systemd-run --user --collect --unit=<name> ... with logs under ${R}/embed/runs/; poll with short commands (sleep <= 150 s per call).`,
  "- RESUME: an earlier attempt (pi workflow wf_81a4f61f3dbe) may have started this same work and been cancelled. Before starting, look for its files and for running units (systemctl --user list-units --all 'webtile-*' 'issue*' 'screen*' 'mine*'); reuse and resume them, never duplicate a running job.",
  "- pi-lens lints your Python: keep it clean. Be honest: separate measured from estimated; never claim a stage passed unless you ran it.",
].join("\n");

const STATUS = {
  type: "object",
  properties: {
    ok: { type: "boolean" },
    summary: { type: "string" },
    artifacts: { type: "array", items: { type: "string" } },
    numbers: { type: "object", additionalProperties: true },
    blockers: { type: "array", items: { type: "string" } },
  },
  required: ["ok", "summary", "artifacts", "blockers"],
};

function brief(task) {
  return COMMON + "\n\nYOUR TASK:\n" + task;
}
function res(r) {
  return JSON.stringify(r.structuredOutput || { ok: r.ok, output: (r.output || "").slice(0, 4000) });
}

const SCREEN = `Teacher screening on FocusBench dev (GPU). Do not train anything. Your files: ${R}/embed/eval/focus_eval.py (extend HubDenseEncoder only), ${R}/embed/eval/rerank_focus.py (new), ${R}/embed/results/run2/teacher_screen.{md,json}.
1. Candidates. Verify each licence via https://huggingface.co/api/models/<id> (cardData.license) and that it loads natively WITHOUT trust_remote_code; skip with a reason if either check fails:
   ibm-granite/granite-embedding-english-r2, ibm-granite/granite-embedding-reranker-english-r2 (if it exists), Qwen/Qwen3-Embedding-0.6B, Qwen/Qwen3-Reranker-0.6B, codefuse-ai/F2LLM-v2-0.6B, codefuse-ai/F2LLM-v2-1.7B, Alibaba-NLP/gte-modernbert-base, lightonai/LateOn-Code (MaxSim, like ${R}/embed/eval/lateon_focus.py), mixedbread-ai/mxbai-rerank-base-v2, BAAI/bge-reranker-v2-m3.
   Add up to 4 more permissive code-retrieval embedding models or rerankers that fit about 6 GB of VRAM in bf16.
   Already measured (do not redo): granite-small-r2 27.70, embeddinggemma-2 26.38, LateOn-Code-pretrain 21.71, F2LLM-v2-330M 21.08.
2. Embedding models: run focus_eval.py --split dev --hybrid-rrf, following each model card's pooling and prompts exactly.
   Cross-encoders: rerank_focus.py reranks the top-100 candidates per query, taken per repo from the union of BM25-ident and granite-small-r2. It reports NDCG@10 and MRR@10, plus recall@100 of the candidate pool.
3. Write teacher_screen.md/.json:
   - a row per candidate: licence, parameters, NDCG@10 alone, with BM25, for symbols without doc comments and with them, wallclock and peak VRAM;
   - a ranked recommendation of 2 or 3 teachers for run 2, from different model families, including a cross-encoder if any beats the embedding models.
Put the recommended teacher ids in numbers.recommended.`;

const MINE = `Mine in-domain training data from GitHub (CPU and network only; NO GPU). Your files: everything under ${R}/embed/data/issues/ plus ${R}/embed/.gitignore (keep big outputs ignored).
1. Repo selection with gh (logged in as bokroxy).
   - Include popular repos that are not forks and not archived, with SPDX licence in {MIT, Apache-2.0, BSD-2-Clause, BSD-3-Clause, ISC, Unlicense, MPL-2.0}, primary language Go, Python, TypeScript, JavaScript or Rust (roughly balanced), and at least ~50 merged PRs linked to issues.
   - EXCLUDE the 8 FocusBench repos and their forks.
   - Target 300 to 800 repos. Record each repo's licence and pinned HEAD SHA in data/issues/repos.json.
2. Pairs: use the FocusBench method from build_focusbench.py.
   - Take merged PRs with closingIssuesReferences.
   - Query: the issue title, plus the first body sentence when the title has fewer than 5 words. Strip issue numbers, URLs and exact target identifiers.
   - Positives: the symbols the PR changed (non-test files), resolved with tree-sitter at the PR's parent commit. Keep PRs that touch 1 to 3 symbols. Write text in the guardd unit format.
   - Store up to 30 other symbols from the same file or package at that commit as same-repo hard-negative candidates.
   - Use partial clones (--filter=blob:none) under /home/bokroxy/.local/state/pi/tmp/embed-pipeline/repos/.
   - GitHub rate limits: GraphQL allows 5,000 points per hour. Cache raw responses under data/issues/cache/, make the miner resumable, and run it detached for as long as needed. Keep total disk under 150 GB.
3. Decontaminate against the FocusBench dev and test corpora and queries and all 12 MTEB(Code, v1) corpora. Reuse ${R}/embed/data/build_data.py: SHA-256 plus MinHash at 0.8.
4. Split by repository: about 90% train, about 10% "dev-large" holdout repos, balanced by language. Write data/issues/{train.parquet, devlarge_queries.jsonl, devlarge_qrels.jsonl, devlarge_corpus.jsonl}, mine_issues.py and ISSUES.md. ISSUES.md must cover the method, repos per language, pair counts, decontamination counts, and a licence note that issue text is user content under GitHub terms.
Target at least 50,000 train pairs. If about 10 hours of mining cannot reach that, stop at what you have and report it.`;

const [screen, mine] = await runs.all([
  { key: "screen", label: "Screen teachers on FocusBench dev", agent: "worker", model: M, cwd: R + "/embed", task: brief(SCREEN), outputSchema: STATUS },
  { key: "mine", label: "Mine GitHub issue-symbol pairs", agent: "worker", model: M, cwd: R + "/embed/data", task: brief(MINE), outputSchema: STATUS },
]);

const BUILD = `Build the run-2 pipeline and smoke-test it. Do NOT launch the full run.
Inputs:
- Screening: ${res(screen)}
- Mining: ${res(mine)}
Reuse the run-1 code (teachers/cache.py, teachers/mine.py, train/distill.py, eval/*, pipeline.sh) and create ${R}/embed/pipeline2.sh with done-markers in runs/<run_id>/.
- Teachers: the 2 or 3 recommended by screening.
  - Cross-encoders give scores for the ranking loss only. Embedding teachers may also give vector targets.
  - Cache teacher scores for each training query's positives and its candidate negatives: the same-repo hard negatives from mining, plus teacher-retrieved negatives from the same repo corpus, filtered positive-aware at 0.95.
- Data: mined issue pairs are the primary source, mixed with a CornStack subset from data/train.parquet with docstring dropout. Start at 30% CornStack; make the ratio a flag.
- Loss:
  - InfoNCE on the real issue-to-symbol labels (handle multiple positives), with mined hard negatives and in-batch negatives;
  - plus z-scored Margin-MSE to the teacher ensemble as an auxiliary term (lambda flag);
  - plus Matryoshka where the student's native dimension allows.
  - Use GradCache or accumulation for an effective batch of at least 128.
- Students (at most 65M parameters):
  1. ibm-granite/granite-embedding-small-english-r2, fine-tuned; keep and export its documented pooling.
  2. jhu-clsp/ettin-encoder-32m.
- Evaluation:
  - FocusBench dev and dev-large, alone and with BM25, with paired bootstrap CIs against untuned granite-small-r2 and against the best teacher;
  - MTEB(Code, v1).
- Sweep: on the granite student, CornStack ratio {0.0, 0.3} by lambda {0, 1}, selected on dev-large only, never on FocusBench. Then train the final model with the winner.
- SMOKE=1 runs every stage at small size. Run it detached until every stage passes, then measure throughput.
Write ${R}/embed/BUILD2.md: how to run, smoke results, throughput, and the full-run GPU-hour estimate. Return ok=true only if every smoke stage passed.`;

const build = await runs.run("build", { label: "Build and smoke run-2 pipeline", agent: "worker", model: M, cwd: R + "/embed", task: brief(BUILD), outputSchema: STATUS });

const REVIEW = `Adversarial READ-ONLY review of the run-2 work in ${R}/embed: pipeline2.sh, new or changed scripts, BUILD2.md, data/issues/ISSUES.md and results/run2/teacher_screen.md, checked against PLAN.md Revision 8. Do not edit files or run GPU jobs; brief CPU checks are fine.
Build result: ${res(build)}
Check at least:
- no FocusBench test leakage anywhere: training data, negatives, teacher selection or sweeps;
- the FocusBench dev repos are absent from the training data;
- dev-large is split by repository;
- the licences of the teachers and of the mined repos;
- each teacher's pooling and prompts match its model card;
- cross-encoder scores are used correctly;
- InfoNCE labels are right when a query has several positives;
- the granite student keeps its pooling at export;
- selection happens on dev-large only;
- the pipeline is resumable;
- the GPU-hour estimate is realistic;
- anything that would waste GPU hours or invalidate the "beats every model" claim.
Write each blocker or major finding as "severity | file:line | fix" in blockers.`;

const review = await runs.run("review", { label: "Review run-2 pipeline", agent: "reviewer", model: M, cwd: R + "/embed", task: brief(REVIEW), outputSchema: STATUS });

const LAUNCH = `Fix every blocker and major finding from the review, or explain precisely why one is wrong. Re-run SMOKE=1 until it passes.
Then launch the FULL run detached:
systemd-run --user --collect --unit=webtile-embed-run2 --working-directory=${R}/embed
Pass the hardening environment, TMPDIR and TORCHINDUCTOR_CACHE_DIR as --setenv. Run ${R}/embed/pipeline2.sh, appending stdout and stderr to ${R}/embed/runs/<run_id>/pipeline.log.
Do not launch if the smoke run fails; return ok=false with the reason instead.
After launch, poll for up to 10 minutes to confirm the run is progressing. Update BUILD2.md with the run_id, the unit name, the monitoring commands and the estimate.
Build result: ${res(build)}
Review result: ${res(review)}
Return numbers: run_id, unit, estimate_gpu_hours.`;

const launch = await runs.run("launch", { label: "Fix findings and launch run 2", agent: "worker", model: M, cwd: R + "/embed", task: brief(LAUNCH), outputSchema: STATUS });

return {
  screen: screen.structuredOutput || screen.ok,
  mine: mine.structuredOutput || mine.ok,
  build: build.structuredOutput || build.ok,
  review: review.structuredOutput || review.ok,
  launch: launch.structuredOutput || launch.ok,
};
