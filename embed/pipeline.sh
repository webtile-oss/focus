#!/usr/bin/env bash
# End-to-end resumable training, ablation, and evaluation pipeline for guardd embeddings.
#
# Usage (from embed/):
#   SMOKE=1 ./pipeline.sh
#   RUN_ID=run-20261209 ./pipeline.sh
#
# Never evaluates the locked FocusBench test split (requires explicit manual --final run
# after reviewing dev and MTEB(Code, v1) results).

set -euo pipefail

EMBED_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "$EMBED_DIR"

export TMPDIR="${TMPDIR:-/home/bokroxy/.local/state/pi/tmp/embed-pipeline}"
mkdir -p "$TMPDIR"
export TORCHINDUCTOR_CACHE_DIR="${TORCHINDUCTOR_CACHE_DIR:-$TMPDIR/torchinductor}"
export USE_HUB_KERNELS=0
export HF_HUB_DISABLE_TELEMETRY=1
export TOKENIZERS_PARALLELISM=false
export PYTHONUNBUFFERED=1
export HF_HUB_OFFLINE=1
export HF_DATASETS_OFFLINE=1

PY="${EMBED_DIR}/.venv-ml/bin/python"
SMOKE="${SMOKE:-0}"
DEVICE="${DEVICE:-cuda}"

if [[ "$SMOKE" == "1" ]]; then
  RUN_ID="${RUN_ID:-smoke}"
  RUN_DIR="${RUN_DIR:-${EMBED_DIR}/runs/smoke}"
  DATA_DIR="${DATA_DIR:-${RUN_DIR}/data}"
  S1_EPOCHS=1
  S2_EPOCHS=1
  S1_BS=32
  S2_BS=32
  S2_MICRO_Q=32
  S2_MICRO_D=16
  ABL_ROWS=512
  STATIC_A_EPOCHS=1
  STATIC_B_EPOCHS=1
  TEACHER_BS=32
  TEACHER_BS_GEMMA=32
  MTEB_BATCH=64
  MTEB_TASKS_ARGS=(--tasks CosQA CodeTransOceanDL)
  SAVE_STEPS=100
  LOG_STEPS=10
else
  RUN_ID="${RUN_ID:-run-$(date -u +%Y%m%dT%H%M%SZ)}"
  RUN_DIR="${RUN_DIR:-${EMBED_DIR}/runs/${RUN_ID}}"
  DATA_DIR="${DATA_DIR:-${EMBED_DIR}/data}"
  S1_EPOCHS=2
  S2_EPOCHS=1
  S1_BS=64
  S2_BS=128
  S2_MICRO_Q=64
  S2_MICRO_D=32
  ABL_ROWS=250000
  STATIC_A_EPOCHS=3
  STATIC_B_EPOCHS=2
  TEACHER_BS=64
  TEACHER_BS_GEMMA=32
  MTEB_BATCH=128
  MTEB_TASKS_ARGS=()
  SAVE_STEPS=1000
  LOG_STEPS=100
fi

CACHE_DIR="${RUN_DIR}/teacher_cache"
MINED_DIR="${RUN_DIR}/mined"
MODELS_DIR="${RUN_DIR}/models"
FB_OUT_DIR="${RUN_DIR}/results/focusbench"
MTEB_OUT_DIR="${RUN_DIR}/results/mteb"
MARKERS_DIR="${RUN_DIR}/markers"

mkdir -p "$RUN_DIR" "$CACHE_DIR" "$MINED_DIR" "$MODELS_DIR" "$FB_OUT_DIR" "$MTEB_OUT_DIR" "$MARKERS_DIR"

log() {
  printf '[%s] [pipeline:%s] %s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "$RUN_ID" "$*"
}

run_stage() {
  local name="$1"
  shift
  local marker="${MARKERS_DIR}/${name}.done"
  if [[ -f "$marker" ]]; then
    log "SKIP ${name} (marker exists: ${marker})"
    return 0
  fi
  log "START ${name}"
  local t0
  t0="$(date +%s)"
  "$@"
  local t1
  t1="$(date +%s)"
  printf '{"stage":"%s","elapsed_s":%d,"finished_at":"%s"}\n' \
    "$name" "$((t1 - t0))" "$(date -u +%Y-%m-%dT%H:%M:%SZ)" > "${marker}.tmp"
  mv "${marker}.tmp" "$marker"
  log "DONE ${name} ($((t1 - t0))s)"
}

log "Starting pipeline (SMOKE=${SMOKE}, RUN_DIR=${RUN_DIR}, DATA_DIR=${DATA_DIR}, DEVICE=${DEVICE})"
nvidia-smi --query-gpu=name,memory.used,memory.free --format=csv,noheader || true

# Ensure data exists.
if [[ "$SMOKE" == "1" ]]; then
  if [[ ! -f "${DATA_DIR}/train.parquet" || ! -f "${DATA_DIR}/val.parquet" || ! -f "${DATA_DIR}/docs.parquet" ]]; then
    run_stage "00_smoke_data" \
      "$PY" data/build_data.py --smoke --out-dir "$DATA_DIR"
  else
    log "Using existing smoke data in ${DATA_DIR}"
  fi
else
  for f in train.parquet val.parquet docs.parquet; do
    if [[ ! -f "${DATA_DIR}/${f}" ]]; then
      log "ERROR: missing ${DATA_DIR}/${f}. Run data/build_data.py first."
      exit 1
    fi
  done
fi

# ---------------------------------------------------------------------------
# Stage 01: Baselines on FocusBench dev & MTEB(Code, v1)
# ---------------------------------------------------------------------------
stage_baselines_focusbench() {
  "$PY" eval/focus_eval.py --model-kind bm25 --model bm25-ident --split dev --out-dir "$FB_OUT_DIR" --offline
  "$PY" eval/focus_eval.py --model-kind static --model minishlab/potion-code-16M-v2 --split dev \
    --hybrid-rrf --compare-to "${FB_OUT_DIR}/dev/bm25-ident.json" --out-dir "$FB_OUT_DIR" --offline
  "$PY" eval/focus_eval.py --model-kind hf --model ibm-granite/granite-embedding-small-english-r2 \
    --split dev --device "$DEVICE" --batch-size 64 --hybrid-rrf \
    --compare-to "${FB_OUT_DIR}/dev/minishlab__potion-code-16M-v2.json" --out-dir "$FB_OUT_DIR" --offline
  "$PY" eval/focus_eval.py --model-kind hf --model codefuse-ai/F2LLM-v2-80M \
    --split dev --device "$DEVICE" --batch-size 64 --hybrid-rrf \
    --compare-to "${FB_OUT_DIR}/dev/minishlab__potion-code-16M-v2.json" --out-dir "$FB_OUT_DIR" --offline
}
run_stage "01_baselines_focusbench_dev" stage_baselines_focusbench

stage_baselines_mteb() {
  # Note: potion-code-16M-v2 and bm25s@0_1_10 are already verified in embed/results/mteb/ (Gate G1).
  WEBTILE_MTEB_ONLINE_DATA=1 HF_HUB_OFFLINE=0 HF_DATASETS_OFFLINE=0 "$PY" eval/mteb_run.py --model ibm-granite/granite-embedding-small-english-r2 --model-kind hf \
    --device "$DEVICE" --batch-size "$MTEB_BATCH" --out-dir "$MTEB_OUT_DIR" --offline "${MTEB_TASKS_ARGS[@]}"
  WEBTILE_MTEB_ONLINE_DATA=1 HF_HUB_OFFLINE=0 HF_DATASETS_OFFLINE=0 "$PY" eval/mteb_run.py --model codefuse-ai/F2LLM-v2-80M --model-kind hf \
    --device "$DEVICE" --batch-size "$MTEB_BATCH" --out-dir "$MTEB_OUT_DIR" --offline "${MTEB_TASKS_ARGS[@]}"
}
run_stage "02_baselines_mteb" stage_baselines_mteb

# ---------------------------------------------------------------------------
# Stage 03-05: Teacher caching (one teacher at a time on RTX 3080, bf16, resumable)
# ---------------------------------------------------------------------------
run_stage "03_cache_f2llm" \
  "$PY" teachers/cache.py --teacher f2llm --data-dir "$DATA_DIR" --cache-dir "$CACHE_DIR" \
    --batch-size "$TEACHER_BS" --device "$DEVICE" --offline

run_stage "04_cache_gemma2" \
  "$PY" teachers/cache.py --teacher gemma2 --data-dir "$DATA_DIR" --cache-dir "$CACHE_DIR" \
    --batch-size "$TEACHER_BS_GEMMA" --device "$DEVICE" --offline

run_stage "05_cache_lateon" \
  "$PY" teachers/cache.py --teacher lateon --data-dir "$DATA_DIR" --cache-dir "$CACHE_DIR" \
    --batch-size "$TEACHER_BS" --device "$DEVICE" --offline

# ---------------------------------------------------------------------------
# Stage 06: NV-Retriever positive-aware hard-negative mining @ 0.95
# ---------------------------------------------------------------------------
run_stage "06_mine_hard_negs" \
  "$PY" teachers/mine.py --data-dir "$DATA_DIR" --cache-dir "$CACHE_DIR" --out-dir "$MINED_DIR" \
    --threshold 0.95 --num-negs 4 --device "$DEVICE"

# ---------------------------------------------------------------------------
# Stage 07-08: Primary student (jhu-clsp/ettin-encoder-17m) + Eval
# ---------------------------------------------------------------------------
run_stage "07_train_17m" \
  "$PY" train/distill.py \
    --student jhu-clsp/ettin-encoder-17m \
    --data-dir "$DATA_DIR" --cache-dir "$CACHE_DIR" --mined-dir "$MINED_DIR" \
    --out-dir "${MODELS_DIR}/ettin-17m" \
    --teachers f2llm,gemma2,lateon \
    --stage1-epochs "$S1_EPOCHS" --stage1-batch-size "$S1_BS" \
    --stage2-epochs "$S2_EPOCHS" --stage2-batch-size "$S2_BS" \
    --stage2-micro-q "$S2_MICRO_Q" --stage2-micro-d "$S2_MICRO_D" \
    --save-steps "$SAVE_STEPS" --log-steps "$LOG_STEPS" --device "$DEVICE"

stage_eval_17m() {
  local exp="${MODELS_DIR}/ettin-17m/export"
  "$PY" eval/focus_eval.py --model-kind student --model "$exp" --name ettin-17m --split dev \
    --device "$DEVICE" --batch-size 128 --hybrid-rrf \
    --compare-to "${FB_OUT_DIR}/dev/minishlab__potion-code-16M-v2.json" --out-dir "$FB_OUT_DIR" --offline
  for d in 128 64; do
    "$PY" eval/focus_eval.py --model-kind student --model "$exp" --name ettin-17m --truncate-dim "$d" \
      --split dev --device "$DEVICE" --batch-size 128 \
      --compare-to "${FB_OUT_DIR}/dev/minishlab__potion-code-16M-v2.json" --out-dir "$FB_OUT_DIR" --offline
  done
  WEBTILE_MTEB_ONLINE_DATA=1 HF_HUB_OFFLINE=0 HF_DATASETS_OFFLINE=0 "$PY" eval/mteb_run.py --model ettin-17m --local-model "$exp" --model-kind student \
    --device "$DEVICE" --batch-size "$MTEB_BATCH" --out-dir "$MTEB_OUT_DIR" --offline "${MTEB_TASKS_ARGS[@]}"
}
run_stage "08_eval_17m" stage_eval_17m

# ---------------------------------------------------------------------------
# Stage 09: Leave-one-teacher-out ablations (4 runs of 17m on 250k rows)
# ---------------------------------------------------------------------------
run_ablation() {
  local abl_name="$1"
  local teachers="$2"
  local out="${MODELS_DIR}/${abl_name}"
  "$PY" train/distill.py \
    --student jhu-clsp/ettin-encoder-17m \
    --data-dir "$DATA_DIR" --cache-dir "$CACHE_DIR" --mined-dir "$MINED_DIR" \
    --out-dir "$out" \
    --teachers "$teachers" --max-rows "$ABL_ROWS" \
    --stage1-epochs "$S1_EPOCHS" --stage1-batch-size "$S1_BS" \
    --stage2-epochs "$S2_EPOCHS" --stage2-batch-size "$S2_BS" \
    --stage2-micro-q "$S2_MICRO_Q" --stage2-micro-d "$S2_MICRO_D" \
    --save-steps "$SAVE_STEPS" --log-steps "$LOG_STEPS" --device "$DEVICE"
  "$PY" eval/focus_eval.py --model-kind student --model "${out}/export" --name "$abl_name" --split dev \
    --device "$DEVICE" --batch-size 128 \
    --compare-to "${FB_OUT_DIR}/dev/minishlab__potion-code-16M-v2.json" --out-dir "$FB_OUT_DIR" --offline
  WEBTILE_MTEB_ONLINE_DATA=1 HF_HUB_OFFLINE=0 HF_DATASETS_OFFLINE=0 "$PY" eval/mteb_run.py --model "$abl_name" --local-model "${out}/export" --model-kind student \
    --device "$DEVICE" --batch-size "$MTEB_BATCH" --out-dir "$MTEB_OUT_DIR" --offline "${MTEB_TASKS_ARGS[@]}"
}

run_stage "09a_ablation_all3"      run_ablation "abl-17m-all3"      "f2llm,gemma2,lateon"
run_stage "09b_ablation_no_f2llm"  run_ablation "abl-17m-no-f2llm"  "gemma2,lateon"
run_stage "09c_ablation_no_gemma2" run_ablation "abl-17m-no-gemma2" "f2llm,lateon"
run_stage "09d_ablation_no_lateon" run_ablation "abl-17m-no-lateon" "f2llm,gemma2"

# ---------------------------------------------------------------------------
# Stage 10: Static tier distilled directly from the teachers + Eval
# ---------------------------------------------------------------------------
run_stage "10_train_static" \
  "$PY" train/static.py \
    --data-dir "$DATA_DIR" --cache-dir "$CACHE_DIR" --mined-dir "$MINED_DIR" \
    --out-dir "${MODELS_DIR}/static-256d" \
    --stage-a-epochs "$STATIC_A_EPOCHS" --stage-b-epochs "$STATIC_B_EPOCHS" \
    --device "$DEVICE"

stage_eval_static() {
  local exp="${MODELS_DIR}/static-256d/export"
  "$PY" eval/focus_eval.py --model-kind static --model "$exp" --name static-256d --split dev \
    --hybrid-rrf --compare-to "${FB_OUT_DIR}/dev/minishlab__potion-code-16M-v2.json" \
    --out-dir "$FB_OUT_DIR" --offline
  WEBTILE_MTEB_ONLINE_DATA=1 HF_HUB_OFFLINE=0 HF_DATASETS_OFFLINE=0 "$PY" eval/mteb_run.py --model static-256d --local-model "$exp" --model-kind static \
    --device cpu --batch-size 256 --out-dir "$MTEB_OUT_DIR" --offline "${MTEB_TASKS_ARGS[@]}"
}
run_stage "11_eval_static" stage_eval_static

# ---------------------------------------------------------------------------
# Stage 12: Conditional stretch student (jhu-clsp/ettin-encoder-32m)
# Gate: 17m beats potion-code-16M-v2 by >= 3.0 NDCG@10 on FocusBench dev
#       AND 17m MTEB(Code, v1) mean > 41.89.
# (In SMOKE=1, gate decision is recorded and 32m is run anyway to verify code path.)
# ---------------------------------------------------------------------------
stage_conditional_32m() {
  local gate_json="${RUN_DIR}/gate_32m.json"
  local mteb_file="${MTEB_OUT_DIR}/ettin-17m.json"
  if [[ "$SMOKE" == "1" ]]; then
    mteb_file="${MTEB_OUT_DIR}/ettin-17m__subset.json"
  fi

  local should_run
  # Gate (pre-launch review B2, 2026-12-09): guardd ships BM25 + embeddings together, so the
  # 32m only trains if the 17m hybrid (BM25 RRF) beats plain BM25-ident by >= 3.0 NDCG@10 on dev.
  should_run="$("$PY" - "$FB_OUT_DIR/dev/ettin-17m.json" "$FB_OUT_DIR/dev/minishlab__potion-code-16M-v2.json" "$mteb_file" "$gate_json" "$SMOKE" "$FB_OUT_DIR/dev/bm25-ident.json" "$FB_OUT_DIR/dev/ibm-granite__granite-embedding-small-english-r2.json" <<'PY'
import json, sys
from pathlib import Path
fb17 = json.loads(Path(sys.argv[1]).read_text())
fbpo = json.loads(Path(sys.argv[2]).read_text())
mt17 = json.loads(Path(sys.argv[3]).read_text())
out_p = Path(sys.argv[4])
smoke = sys.argv[5] == "1"
fbbm = json.loads(Path(sys.argv[6]).read_text())
gran_p = Path(sys.argv[7])

def pooled(rec):
    return float(rec["metrics"]["pooled_ndcg_at_10"]["mean"])

ndcg_17 = pooled(fb17)
ndcg_po = pooled(fbpo)
hyb_17 = pooled(fb17["hybrid_rrf"])
ndcg_bm = pooled(fbbm)
gran_hyb = None
if gran_p.exists():
    gran = json.loads(gran_p.read_text())
    if gran.get("hybrid_rrf"):
        gran_hyb = pooled(gran["hybrid_rrf"])
delta_fb = round(hyb_17 - ndcg_bm, 3)
mteb_17 = float(mt17["mean"])
gate_pass = (delta_fb >= 3.0) and (mteb_17 > 41.89)
run_32m = gate_pass or smoke

rec = {
    "smoke": smoke,
    "gate_rule": "ettin-17m + BM25 RRF >= bm25-ident + 3.0 NDCG@10 (dev) AND ettin-17m MTEB(Code, v1) > 41.89",
    "ettin_17m_focusbench_dev_ndcg10": ndcg_17,
    "ettin_17m_hybrid_focusbench_dev_ndcg10": hyb_17,
    "bm25_ident_focusbench_dev_ndcg10": ndcg_bm,
    "granite_small_r2_hybrid_focusbench_dev_ndcg10": gran_hyb,
    "potion_focusbench_dev_ndcg10": ndcg_po,
    "focusbench_dev_delta_hybrid_vs_bm25": delta_fb,
    "focusbench_threshold": 3.0,
    "ettin_17m_mteb_mean": round(mteb_17, 3),
    "mteb_threshold": 41.89,
    "gate_passed": gate_pass,
    "trigger_32m": run_32m,
}
out_p.write_text(json.dumps(rec, indent=2, sort_keys=True) + "\n")
print("1" if run_32m else "0")
PY
)"

  log "32m gate check -> trigger_32m=${should_run} (see ${gate_json})"
  if [[ "$should_run" == "1" ]]; then
    "$PY" train/distill.py \
      --student jhu-clsp/ettin-encoder-32m \
      --data-dir "$DATA_DIR" --cache-dir "$CACHE_DIR" --mined-dir "$MINED_DIR" \
      --out-dir "${MODELS_DIR}/ettin-32m" \
      --teachers f2llm,gemma2,lateon \
      --stage1-epochs "$S1_EPOCHS" --stage1-batch-size "$((S1_BS / 2 > 0 ? S1_BS / 2 : 16))" \
      --stage2-epochs "$S2_EPOCHS" --stage2-batch-size "$S2_BS" \
      --stage2-micro-q "$((S2_MICRO_Q / 2 > 0 ? S2_MICRO_Q / 2 : 16))" \
      --stage2-micro-d "$((S2_MICRO_D / 2 > 0 ? S2_MICRO_D / 2 : 16))" \
      --save-steps "$SAVE_STEPS" --log-steps "$LOG_STEPS" --device "$DEVICE"

    local exp="${MODELS_DIR}/ettin-32m/export"
    "$PY" eval/focus_eval.py --model-kind student --model "$exp" --name ettin-32m --split dev \
      --device "$DEVICE" --batch-size 64 --hybrid-rrf \
      --compare-to "${FB_OUT_DIR}/dev/ettin-17m.json" --out-dir "$FB_OUT_DIR" --offline
    for d in 256 128 64; do
      "$PY" eval/focus_eval.py --model-kind student --model "$exp" --name ettin-32m --truncate-dim "$d" \
        --split dev --device "$DEVICE" --batch-size 64 \
        --compare-to "${FB_OUT_DIR}/dev/minishlab__potion-code-16M-v2.json" --out-dir "$FB_OUT_DIR" --offline
    done
    WEBTILE_MTEB_ONLINE_DATA=1 HF_HUB_OFFLINE=0 HF_DATASETS_OFFLINE=0 "$PY" eval/mteb_run.py --model ettin-32m --local-model "$exp" --model-kind student \
      --device "$DEVICE" --batch-size "$((MTEB_BATCH / 2 > 0 ? MTEB_BATCH / 2 : 32))" \
      --out-dir "$MTEB_OUT_DIR" --offline "${MTEB_TASKS_ARGS[@]}"
  else
    log "32m gate NOT met; skipping ettin-encoder-32m per owner rule."
  fi
}
run_stage "12_conditional_32m" stage_conditional_32m

# ---------------------------------------------------------------------------
# Stage 13: Aggregate summary report (dev + MTEB only; test remains locked)
# ---------------------------------------------------------------------------
stage_summary() {
  "$PY" - "$RUN_DIR" "$FB_OUT_DIR/dev" "$MTEB_OUT_DIR" "${EMBED_DIR}/results/mteb" <<'PY'
import json, sys
from pathlib import Path

run_dir = Path(sys.argv[1])
fb_dir = Path(sys.argv[2])
mt_dir = Path(sys.argv[3])
g1_mt_dir = Path(sys.argv[4])

fb_rows = {}
for p in sorted(fb_dir.glob("*.json")):
    d = json.loads(p.read_text())
    m = d["metrics"]
    fb_rows[d["slug"]] = {
        "ndcg10": m["pooled_ndcg_at_10"]["mean"],
        "ndcg10_ci95": [m["pooled_ndcg_at_10"]["ci95_lo"], m["pooled_ndcg_at_10"]["ci95_hi"]],
        "mrr10": m["pooled_mrr_at_10"]["mean"],
        "macro_ndcg10": m["macro_ndcg_at_10"],
        "nodoc_ndcg10": m["nodoc_ndcg_at_10"]["mean"],
        "rrf_ndcg10": d["hybrid_rrf"]["metrics"]["pooled_ndcg_at_10"]["mean"] if "hybrid_rrf" in d else None,
    }

mt_rows = {}
for src in (g1_mt_dir, mt_dir):
    for p in sorted(src.glob("*.json")):
        if p.name == "published_mteb_code_v1.json":
            continue
        d = json.loads(p.read_text())
        if "mean" in d and d["mean"] is not None:
            mt_rows[p.stem] = {"mean": round(float(d["mean"]), 3), "n_tasks": d["n_tasks"]}

summary = {"focusbench_dev": fb_rows, "mteb_code_v1": mt_rows}
(run_dir / "SUMMARY.json").write_text(json.dumps(summary, indent=2, sort_keys=True) + "\n")

lines = [
    f"# Pipeline Summary (`{run_dir.name}`)",
    "",
    "## FocusBench Dev (334 queries, 10,268 symbols — Test split NOT touched)",
    "",
    "| Model | NDCG@10 | 95% CI | MRR@10 | Macro NDCG@10 | No-Doc NDCG@10 | +BM25 RRF NDCG@10 |",
    "| --- | ---: | --- | ---: | ---: | ---: | ---: |",
]
for slug, r in fb_rows.items():
    rrf = f"{r['rrf_ndcg10']:.2f}" if r["rrf_ndcg10"] is not None else "—"
    lines.append(
        f"| `{slug}` | {r['ndcg10']:.2f} | [{r['ndcg10_ci95'][0]:.2f}, {r['ndcg10_ci95'][1]:.2f}] "
        f"| {r['mrr10']:.2f} | {r['macro_ndcg10']:.2f} | {r['nodoc_ndcg10']:.2f} | {rrf} |"
    )

lines += [
    "",
    "## MTEB(Code, v1)",
    "",
    "| Model | Tasks | Mean NDCG@10 |",
    "| --- | ---: | ---: |",
]
for slug, r in mt_rows.items():
    lines.append(f"| `{slug}` | {r['n_tasks']} | {r['mean']:.3f} |")

(run_dir / "SUMMARY.md").write_text("\n".join(lines) + "\n")
print((run_dir / "SUMMARY.md").read_text())
PY
}
run_stage "13_summary" stage_summary
log "PIPELINE COMPLETE (${RUN_DIR})"
