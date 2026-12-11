#!/usr/bin/env bash
# Run-2 pipeline: in-domain issue-to-symbol training with cross-encoder teachers (PLAN.md, Revision 8).
#
# Usage (from embed/):
#   SMOKE=1 ./pipeline2.sh                       # every stage at small size (run id smoke2)
#   RUN_ID=run2-YYYYMMDD ./pipeline2.sh          # full run (refuses unless mining is complete)
#   CORNSTACK_RATIO=0.3 LAMBDA_MMSE=1 ...        # not used by the sweep; the sweep picks the cell
#
# Every stage writes runs/<RUN_ID>/markers/<stage>.done on success and is skipped when its marker exists.
# A failed stage stops the pipeline; rerun the same command to resume at that stage.
# The FocusBench test split is never loaded: no stage passes --final, and prepare_data.py reads only its hashes.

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
DEVICE="${DEVICE:-cuda}"
SMOKE="${SMOKE:-0}"
WORKERS="${WORKERS:-4}"  # 8 workers ran out of RAM; 6 measured ~27.5 GB used at half scale (31 GB host)
GRANITE="ibm-granite/granite-embedding-small-english-r2"
ETTIN32="jhu-clsp/ettin-encoder-32m"
MTEB_BATCH=128

if [[ "$SMOKE" == "1" ]]; then
  MODE=smoke
  RUN_ID="${RUN_ID:-smoke2}"
  CS_ROWS=400
  FINAL_EPOCHS=1
  SWEEP_EPOCHS=1
  MTEB_TASKS_ARGS=(--tasks CosQA CodeTransOceanDL)
  MTEB_BATCH=64
else
  MODE=full
  RUN_ID="${RUN_ID:-run2-$(date -u +%Y%m%dT%H%M%SZ)}"
  CS_ROWS=60000
  FINAL_EPOCHS=2
  SWEEP_EPOCHS=1
  MTEB_TASKS_ARGS=()
fi

RUN_DIR="${EMBED_DIR}/runs/${RUN_ID}"
DATA_DIR="${RUN_DIR}/data"
MODELS_DIR="${RUN_DIR}/models"
RESULTS_DIR="${RUN_DIR}/results"
MARKERS_DIR="${RUN_DIR}/markers"
DEVLARGE_DIR="${DATA_DIR}/devlarge"
mkdir -p "$RUN_DIR" "$MARKERS_DIR" "$RESULTS_DIR"

log() {
  printf '[%s] [pipeline2:%s] %s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "$RUN_ID" "$*"
}

run_stage() {
  local name="$1"
  shift
  local marker="${MARKERS_DIR}/${name}.done"
  if [[ -f "$marker" ]]; then
    log "SKIP ${name} (marker ${marker})"
    return 0
  fi
  log "START ${name}"
  local t0 t1
  t0="$(date +%s)"
  "$@"
  t1="$(date +%s)"
  printf '{"stage":"%s","elapsed_s":%d,"finished_at":"%s"}\n' \
    "$name" "$((t1 - t0))" "$(date -u +%Y-%m-%dT%H:%M:%SZ)" > "${marker}.tmp"
  mv "${marker}.tmp" "$marker"
  log "DONE ${name} ($((t1 - t0))s)"
}

winner_field() {
  "$PY" -c "import json,sys; print(json.load(open(sys.argv[1]))['winner'][sys.argv[2]])" \
    "${RUN_DIR}/sweep_winner.json" "$1"
}

ettin_lr_winner() {
  "$PY" -c "import json,sys; print(json.load(open(sys.argv[1]))['winner']['lr'])" \
    "${RUN_DIR}/ettin_lr_winner.json"
}

log "start: MODE=${MODE} RUN_DIR=${RUN_DIR} DEVICE=${DEVICE} WORKERS=${WORKERS}"
nvidia-smi --query-gpu=name,memory.used,memory.total --format=csv,noheader || true

# ---------------------------------------------------------------------------
# 00: data (mined issue pairs, decontamination, dev-large, retrieved negatives, CornStack subset)
# ---------------------------------------------------------------------------
stage_data() {
  "$PY" run2/prepare_data.py --mode "$MODE" --out-dir "$DATA_DIR" --workers "$WORKERS" \
    --cornstack-rows "$CS_ROWS"
}
run_stage "00_data" stage_data

# ---------------------------------------------------------------------------
# 01: baselines on FocusBench dev and dev-large (BM25-ident, untuned granite-small-r2)
# ---------------------------------------------------------------------------
stage_baselines() {
  local fb="${RESULTS_DIR}/focusbench"
  for split in dev devlarge; do
    local bench=()
    if [[ "$split" == "devlarge" ]]; then bench=(--bench-dir "$DEVLARGE_DIR"); fi
    "$PY" eval/focus_eval.py --model-kind bm25 --model bm25-ident --split "$split" "${bench[@]}" \
      --out-dir "$fb" --offline
    "$PY" eval/focus_eval.py --model-kind hf --model "$GRANITE" --name granite-untuned --split "$split" "${bench[@]}" \
      --device "$DEVICE" --batch-size 64 --hybrid-rrf --out-dir "$fb" --offline
  done
}
run_stage "01_baselines" stage_baselines

# ---------------------------------------------------------------------------
# 02: cross-encoder teacher scores for every training candidate (one teacher at a time)
# ---------------------------------------------------------------------------
for t in mxbai gte bgem3; do
  run_stage "02_teacher_${t}" \
    "$PY" run2/score_teachers.py --teacher "$t" --data-dir "$DATA_DIR" --run-dir "$RUN_DIR" \
      --batch-size 32 --device "$DEVICE"
done

# 03: ensemble z-scores, positive-aware filter at 0.95 -> targets.parquet
run_stage "03_targets" \
  "$PY" run2/build_targets.py --data-dir "$DATA_DIR" --run-dir "$RUN_DIR" --teachers mxbai,gte,bgem3

# 04: best screened teacher (mxbai, dev rank 1 by +BM25) on dev-large, for the paired comparison
run_stage "04_teacher_devlarge" \
  "$PY" eval/rerank_focus.py --kind cross --model mixedbread-ai/mxbai-rerank-base-v2 \
    --split devlarge --bench-dir "$DEVLARGE_DIR" --out "${RESULTS_DIR}/teacher/devlarge_mxbai.json" \
    --batch-size 32

# ---------------------------------------------------------------------------
# 05: CornStack ratio x lambda sweep on granite (selected on dev-large only)
# ---------------------------------------------------------------------------
stage_sweep_cell() {
  local ratio="$1" lam="$2" name="$3"
  local out="${MODELS_DIR}/sweep-${name}"
  "$PY" run2/train.py --student "$GRANITE" --data-dir "$DATA_DIR" --targets "${DATA_DIR}/../targets.parquet" \
    --out-dir "$out" --cornstack-ratio "$ratio" --lambda-mmse "$lam" --epochs "$SWEEP_EPOCHS" --device "$DEVICE"
  "$PY" eval/focus_eval.py --model-kind student --model "${out}/export" --name "$name" --split devlarge \
    --bench-dir "$DEVLARGE_DIR" --device "$DEVICE" --batch-size 64 --hybrid-rrf \
    --out-dir "${RESULTS_DIR}/sweep" --offline
}
for ratio in 0.0 0.3; do
  for lam in 0 1; do
    tag="r${ratio/./}-l${lam}"
    run_stage "05_sweep_${tag}" stage_sweep_cell "$ratio" "$lam" "$tag"
  done
done

run_stage "06_select_winner" \
  "$PY" run2/select_sweep.py --out "${RUN_DIR}/sweep_winner.json" --cells \
  "0.0:0:${RESULTS_DIR}/sweep/devlarge/r00-l0.json,0.0:1:${RESULTS_DIR}/sweep/devlarge/r00-l1.json,0.3:0:${RESULTS_DIR}/sweep/devlarge/r03-l0.json,0.3:1:${RESULTS_DIR}/sweep/devlarge/r03-l1.json"

# ---------------------------------------------------------------------------
# 07: final granite student with the winning cell; dev, dev-large
# ---------------------------------------------------------------------------
stage_final_granite() {
  local ratio lam out="${MODELS_DIR}/granite-final"
  ratio="$(winner_field cornstack_ratio)"
  lam="$(winner_field lambda_mmse)"
  "$PY" run2/train.py --student "$GRANITE" --data-dir "$DATA_DIR" --targets "${DATA_DIR}/../targets.parquet" \
    --out-dir "$out" --cornstack-ratio "$ratio" --lambda-mmse "$lam" --epochs "$FINAL_EPOCHS" --device "$DEVICE"
  for split in dev devlarge; do
    local bench=()
    if [[ "$split" == "devlarge" ]]; then bench=(--bench-dir "$DEVLARGE_DIR"); fi
    "$PY" eval/focus_eval.py --model-kind student --model "${out}/export" --name granite-final --split "$split" \
      "${bench[@]}" --device "$DEVICE" --batch-size 64 --hybrid-rrf \
      --compare-to "${RESULTS_DIR}/focusbench/${split}/granite-untuned.json" --out-dir "${RESULTS_DIR}/focusbench" --offline
  done
}
run_stage "07_final_granite" stage_final_granite

# ---------------------------------------------------------------------------
# 08a: ettin-encoder-32m learning-rate check on dev-large (the granite winner recipe, SWEEP_EPOCHS each)
# 08b: select the learning rate on dev-large only
# ---------------------------------------------------------------------------
stage_ettin_lr_cell() {
  local lr="$1" tag="$2"
  local out="${MODELS_DIR}/ettin-${tag}"
  local ratio lam
  ratio="$(winner_field cornstack_ratio)"
  lam="$(winner_field lambda_mmse)"
  "$PY" run2/train.py --student "$ETTIN32" --data-dir "$DATA_DIR" --targets "${DATA_DIR}/../targets.parquet" \
    --out-dir "$out" --cornstack-ratio "$ratio" --lambda-mmse "$lam" --lr "$lr" --epochs "$SWEEP_EPOCHS" --device "$DEVICE"
  "$PY" eval/focus_eval.py --model-kind student --model "${out}/export" --name "ettin-${tag}" --split devlarge \
    --bench-dir "$DEVLARGE_DIR" --device "$DEVICE" --batch-size 64 --hybrid-rrf \
    --out-dir "${RESULTS_DIR}/ettin-lr" --offline
}
for lr_tag in "1e-4:lr1e4" "1e-5:lr1e5" "5e-5:lr5e5"; do
  lr="${lr_tag%%:*}"
  tag="${lr_tag##*:}"
  run_stage "08a_ettin_${tag}" stage_ettin_lr_cell "$lr" "$tag"
done
run_stage "08b_select_ettin_lr" \
  "$PY" run2/select_ettin_lr.py --out "${RUN_DIR}/ettin_lr_winner.json" --cells \
  "1e-4:${RESULTS_DIR}/ettin-lr/devlarge/ettin-lr1e4.json,1e-5:${RESULTS_DIR}/ettin-lr/devlarge/ettin-lr1e5.json,5e-5:${RESULTS_DIR}/ettin-lr/devlarge/ettin-lr5e5.json"

# ---------------------------------------------------------------------------
# 08: ettin-encoder-32m student with the winning recipe and the selected learning rate; dev, dev-large
# ---------------------------------------------------------------------------
stage_ettin32() {
  local ratio lam lr out="${MODELS_DIR}/ettin-32m"
  ratio="$(winner_field cornstack_ratio)"
  lam="$(winner_field lambda_mmse)"
  lr="$(ettin_lr_winner)"
  "$PY" run2/train.py --student "$ETTIN32" --data-dir "$DATA_DIR" --targets "${DATA_DIR}/../targets.parquet" \
    --out-dir "$out" --cornstack-ratio "$ratio" --lambda-mmse "$lam" --lr "$lr" --epochs "$FINAL_EPOCHS" --device "$DEVICE"
  for split in dev devlarge; do
    local bench=()
    if [[ "$split" == "devlarge" ]]; then bench=(--bench-dir "$DEVLARGE_DIR"); fi
    "$PY" eval/focus_eval.py --model-kind student --model "${out}/export" --name ettin-32m --split "$split" \
      "${bench[@]}" --device "$DEVICE" --batch-size 64 --hybrid-rrf --out-dir "${RESULTS_DIR}/focusbench" --offline
  done
}
run_stage "08_ettin32m" stage_ettin32

# ---------------------------------------------------------------------------
# 09: MTEB(Code, v1) for both students (smoke: two tasks)
# ---------------------------------------------------------------------------
stage_mteb() {
  for m in granite-final ettin-32m; do
    WEBTILE_MTEB_ONLINE_DATA=1 HF_HUB_OFFLINE=0 HF_DATASETS_OFFLINE=0 "$PY" eval/mteb_run.py \
      --model "$m" --local-model "${MODELS_DIR}/${m}/export" --model-kind student \
      --device "$DEVICE" --batch-size "$MTEB_BATCH" --out-dir "${RESULTS_DIR}/mteb" --offline "${MTEB_TASKS_ARGS[@]}"
  done
}
run_stage "09_mteb" stage_mteb

# 10: summary (paired bootstrap against untuned granite-small-r2 and the best screened teacher)
run_stage "10_summary" "$PY" run2/summarize2.py --run-dir "$RUN_DIR" --embed-dir "$EMBED_DIR"

log "PIPELINE2 COMPLETE (${RUN_DIR})"
