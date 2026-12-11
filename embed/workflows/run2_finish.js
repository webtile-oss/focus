// Resume guardd embedding run 2 after HTTP 429 during build (pi-subagents async workflow).
// Completed and NOT rerun: teacher screening (results/run2/teacher_screen.{md,json}),
// GitHub mining (750/750 repos done in data/issues/cache/ and repos.json),
// and initial smoke run (runs/smoke2, all 16 markers passed).
// Launch from repo root: subagent({ workflow: "./embed/workflows/run2_finish.js", async: true })

const M = "anthropic/claude-haiku-5-5:high";
const R = "/home/bokroxy/Documents/GitHub/webtile-focus";
const COMMON = [
  "PROJECT CONTEXT (you start cold; read carefully):",
  `- Repo ${R}. Work ONLY inside ${R}/embed/. Other sessions build Go code elsewhere in the repo; never touch files outside embed/, nor AGENTS.md, CLAUDE.md, GEMINI.md or the repo-root .gitignore. Do not commit or push.`,
  "- Product: guardd / Webtile Focus, an open-source Go daemon keeping language-server diagnostics current and shared across coding agents, light enough for a Raspberry Pi. The embedding model serves ONE feature: natural-language search over LSP symbols ('<path> <kind> <name>\\n<signature>\\n<doc>\\n<first 40 body lines>'), combined with BM25 (identifier splitting) via RRF; every hit is re-verified by the LSP. Exported students must stay simple for pure-Go GoMLX inference: safetensors + tokenizer.json + documented pooling, no custom code.",
  `- Read first: ${R}/embed/PLAN.md (Revision 8), ${R}/embed/RESULTS-run1.md, ${R}/embed/results/run2/teacher_screen.md, ${R}/embed/pipeline2.sh.`,
  "- OWNER RULE: nothing ships unless our model (<= 65M params) beats EVERY measured model on FocusBench dev (and later once on locked test). Run-1 bar: granite-small-r2 27.70 alone / 31.07 +BM25; BM25-ident 26.20. Run-2 screen: OASIS-1.5B (embedding) 29.00 / 31.47; top 3 cross-encoders (100-symbol pool reranking) mxbai-rerank-base-v2 37.61 / 34.77, gte-reranker-modernbert-base 34.65 / 34.23, bge-reranker-v2-m3 34.28 / 33.73. MTEB(Code, v1) must beat granite-small-r2 (54.43).",
  "- Completed work to REUSE (never redo):",
  "  1. Teacher screen done: results/run2/teacher_screen.{md,json}; recommended teachers mxbai, gte, bgem3.",
  "  2. GitHub mining 750/750 done: data/issues/repos.json (675 train, 75 devlarge; ~154,761 raw train pairs, ~97,503 train queries, ~9,119 dev-large queries in data/issues/cache/). issues-mine.service exited cleanly.",
  "  3. Run-2 scripts exist under run2/ and pipeline2.sh; initial smoke run runs/smoke2 PASSED all 16 markers (00_data..10_summary, SUMMARY2.md).",
  "- FocusBench dev: embed/bench/focusbench-dev/ (334 queries). Test is LOCKED: /home/bokroxy/.local/share/webtile-focusbench/focusbench-test/ (read ONLY for dedup hashing; never print, inspect, tune on, or evaluate).",
  `- Python: ${R}/embed/.venv-ml (isolated; torch 2.15 cu132, transformers 5.27, mteb 2.28.2, sentence-transformers 6.3, tree-sitter, datasketch). Never install pylate. Never use trust_remote_code=True.`,
  "- Hardening for EVERY python run: USE_HUB_KERNELS=0 HF_HUB_DISABLE_TELEMETRY=1 TOKENIZERS_PARALLELISM=false PYTHONUNBUFFERED=1; use_kernels=False; trust_remote_code=False; pin all models/datasets by 40-char SHA in embed/models.lock.json. bf16 only on GPU (never fp16). MTEB evals prefix WEBTILE_MTEB_ONLINE_DATA=1 HF_HUB_OFFLINE=0 HF_DATASETS_OFFLINE=0; training runs offline.",
  "- TMPDIR=/home/bokroxy/.local/state/pi/tmp/embed-pipeline and TORCHINDUCTOR_CACHE_DIR=$TMPDIR/torchinductor. Never /tmp. Never rm -r or any recursive delete.",
  "- GPU: RTX 3080 10 GB shared with gitnexus-llama-embed.service (2.4 GB; keep running), ~6 GB free. ONE GPU job at a time.",
  `- Long jobs (>2 min) run detached: systemd-run --user --collect --unit=<name> --working-directory=${R}/embed ... logging under ${R}/embed/runs/, polled in short commands (sleep <= 150 s).`,
  "- pi-lens lints Python: keep edits clean. Report measured vs estimated honestly.",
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

const FINISH_BUILD = `Finish the interrupted mining & build documentation/throughput step. Do NOT launch the full training run yet, and do NOT re-run smoke2.
1. Verify data/issues/repos.json has 675 train and 75 devlarge repos with status=done.
2. Run data/issues/mine_issues.py decontam (CPU only; detached via systemd-run if >2 min, log to runs/issues-mine/decontam.log) so standalone decontaminated files exist: data/issues/{train.parquet, devlarge_queries.jsonl, devlarge_qrels.jsonl, devlarge_corpus.jsonl, stats.json}. Write ${R}/embed/data/issues/ISSUES.md with:
   - repo counts per language and split,
   - raw vs post-decontamination pair and query counts (by source: MTEB, FocusBench dev, FocusBench test hash-only),
   - method note: modified symbols resolved at PR parent commit and newly introduced symbols at merge commit (matching bench/build_focusbench.py),
   - licence note: code is from permissive repos (list SPDX counts); issue text is user content under GitHub terms.
3. Inspect runs/smoke2/{pipeline.log,SUMMARY2.md,SUMMARY2.json,targets_stats.json,sweep_winner.json,markers/*.done} and runs/smoke2/data/stats.json.
   - Extract real measured throughputs from runs/smoke2 (teacher scoring pairs/s for mxbai, gte, bgem3; dev-large reranking queries/s; granite and ettin-32m training rows/s and peak VRAM; if any throughput or peak VRAM is missing from smoke2 logs, run a brief <=2-minute probe on GPU, one at a time).
   - Compute a realistic full-run GPU-hour and disk estimate for the actual post-decontam dataset size (+ 60k CornStack rows), broken down by stage (00_data through 10_summary, including 04_teacher_devlarge on all ~9k dev-large queries!).
   - Note any anomalies seen in smoke2 (e.g., why 19.2% of queries and 50.5% of negatives were dropped in 03_targets).
4. Write ${R}/embed/BUILD2.md covering: teacher screen summary, mining summary, pipeline2 architecture, smoke2 results (all 16 markers), measured throughput & VRAM, full-run GPU-hour & disk estimate, and placeholders for §Review and §Launch.
Return ok=true only if ISSUES.md and BUILD2.md exist with measured numbers.`;

const finishBuild = await runs.run("finish_build", {
  label: "Finish ISSUES.md, decontam and BUILD2.md",
  agent: "worker",
  model: M,
  cwd: R + "/embed",
  task: brief(FINISH_BUILD),
  outputSchema: STATUS,
});

const REVIEW = `Adversarial READ-ONLY review of run 2 in ${R}/embed before spending GPU hours.
Inspect: pipeline2.sh, run2/*.py, eval/rerank_focus.py, eval/focus_eval.py (new hub models), data/issues/mine_issues.py, data/issues/ISSUES.md, results/run2/teacher_screen.md, BUILD2.md, models.lock.json.
Previous step: ${res(finishBuild)}
Do NOT edit files or run GPU jobs; brief CPU checks are fine (inspect parquet/json shapes, run small unit checks).
Check EVERY ONE of these carefully:
1. Positive-aware filter math in run2/build_targets.py: smoke2 removed 50.5% of negatives and dropped 19.2% of queries! Check whether raw cross-encoder logits (which can be negative or have arbitrary offsets) break \`score < 0.95 * pos_score\`! Propose an exact fix if broken (e.g. sigmoid probabilities or per-teacher z-score margin threshold).
2. Cross-encoder inputs/prompts/logit extraction in run2/score_teachers.py and eval/rerank_focus.py vs each model card (mxbai-rerank-base-v2, gte-reranker-modernbert-base, bge-reranker-v2-m3). Check bf16 safety and finiteness checks.
3. Training loss & architecture in run2/train.py: multi-positive InfoNCE correctness; Margin-MSE scaling/normalization; granite-small-r2 pooling (CLS vs mean) preserved identically at export and reload; MRL dimensions; why ettin-32m scored 14.53 on smoke2 (cold-start lr/epochs/pooling check); whether CornStack rows get teacher scores and how ratio mixing works.
4. Data & leakage: zero FocusBench test leakage anywhere; FocusBench dev 4 repos & forks absent from data/issues/repos.json; dev-large split strictly by repo; sweep selection strictly on dev-large; whether resolving newly introduced symbols at merge commit creates any train/eval skew.
5. Licences & security: check all 4 pins screen added to models.lock.json (all permissive + 40-char SHA, no trust_remote_code); hardening env vars in every script and pipeline2.sh; MTEB online-data vs offline training separation.
6. Runtime, VRAM & disk feasibility: verify BUILD2.md GPU-hour estimate against smoke2 rates (especially 02_teacher_* on full pairs and 04_teacher_devlarge on ~9k queries — should candidate cap or dev-large teacher subset be bounded if >20h?); check disk usage (note 49 GB in /home/bokroxy/.local/state/pi/tmp/embed-pipeline/repos).
7. Bar & honesty: full-corpus bi-encoder scores vs 100-symbol pool reranker scores must stay clearly separated in SUMMARY2.md.
List every blocker and major finding in blockers as "severity | file:line | issue -> exact fix". Put minor nits in summary.`;

const review = await runs.run("review", {
  label: "Adversarial review of run-2 pipeline",
  agent: "reviewer",
  model: M,
  cwd: R + "/embed",
  task: brief(REVIEW),
  outputSchema: STATUS,
});

const LAUNCH = `Resolve every blocker and major finding from the review (or explain precisely with evidence why a finding is wrong), verify with smoke if any code changed, then launch the FULL run-2 training pipeline detached.
Inputs:
- Finish-build result: ${res(finishBuild)}
- Review result: ${res(review)}
Steps:
1. Apply fixes for every valid blocker and major finding in ${R}/embed/ (never touch files outside embed/). Keep code lint-clean (pyright/ruff/shellcheck).
2. If you edited any code in run2/, eval/, data/issues/, or pipeline2.sh, run a clean smoke verification detached (SMOKE=1 RUN_ID=smoke2-postreview, systemd-run --user --collect --unit=webtile-embed-run2-smoke-check) and poll until ALL stages pass (do NOT launch full run if smoke fails; return ok=false with exact error).
3. Launch the FULL run detached:
   systemd-run --user --collect --unit=webtile-embed-run2 --working-directory=${R}/embed \\
     --setenv=RUN_ID=run2-20261210-full --setenv=SMOKE=0 \\
     --setenv=TMPDIR=/home/bokroxy/.local/state/pi/tmp/embed-pipeline \\
     --setenv=TORCHINDUCTOR_CACHE_DIR=/home/bokroxy/.local/state/pi/tmp/embed-pipeline/torchinductor \\
     --setenv=USE_HUB_KERNELS=0 --setenv=HF_HUB_DISABLE_TELEMETRY=1 \\
     --setenv=TOKENIZERS_PARALLELISM=false --setenv=PYTHONUNBUFFERED=1 \\
     --setenv=HF_HUB_OFFLINE=1 --setenv=HF_DATASETS_OFFLINE=1 \\
     /bin/sh -c "exec ./pipeline2.sh >> runs/run2-20261210-full/pipeline.log 2>&1"
   (Make sure runs/run2-20261210-full exists first, and confirm no existing webtile-embed-run2 unit is active.)
4. Poll for up to 10 minutes (short sleeps) to verify the unit stays active, GPU/CPU is working cleanly, and stage 00_data (and 01_baselines if reached) progresses without errors.
5. Update ${R}/embed/BUILD2.md with: review finding resolutions, smoke-postreview results (if rerun), run_id (run2-20261210-full), unit name (webtile-embed-run2), monitoring commands, and the revised full-run GPU-hour estimate.
Return numbers: { run_id, unit, estimate_gpu_hours, smoke_passed, blockers_fixed }.`;

const launch = await runs.run("launch", {
  label: "Fix review findings and launch run 2",
  agent: "worker",
  model: M,
  cwd: R + "/embed",
  task: brief(LAUNCH),
  outputSchema: STATUS,
});

return {
  finish_build: finishBuild.structuredOutput || finishBuild.ok,
  review: review.structuredOutput || review.ok,
  launch: launch.structuredOutput || launch.ok,
};
