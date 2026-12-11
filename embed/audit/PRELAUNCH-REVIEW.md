# Pre-launch review: guardd embedding pipeline

Reviewer: pi session joxo-7f, read-only, 2026-12-09.
Scope: `embed/BUILD.md` sections 1 to 6, plus spot checks of `pipeline.sh` and `train/distill.py`.

Verdict: **launch after B1 and B2 are fixed.** The smoke run, G1, data build, hardening and pinning look sound. The test split is not referenced by `pipeline.sh`, which only mentions it in a comment.

## Blockers

### B1. The temporary directory points at another session's temp budget

- **Problem:** `pipeline.sh:16` defaults `TMPDIR` to `/home/bokroxy/.local/state/pi/tmp/sessions/session.wV97lA81`, which is the orchestrator's pi session directory.
  - That directory now holds `build_data_shards_full/`, `smoke/`, `torchinductor_bokroxy/`, `tmp/`, `mteb2108.BkEs/`, `mtebsrc.CkT5/`, `ts-scratch/` and `jl-*`.
  - It has exceeded the session's temp budget: the pi harness now refuses every bash command in that session ("Pi bash refused: session temp budget exceeded").
  - A 10 to 19 hour run would keep writing torch inductor caches and other scratch files there.
- **Fix:**
  1. Give the pipeline its own lane. Set `TMPDIR=/home/bokroxy/.local/state/pi/tmp/embed-pipeline` and `TORCHINDUCTOR_CACHE_DIR=$TMPDIR/torchinductor` in `pipeline.sh` and in every `systemd-run --setenv`.
  2. Move (`mv`, never delete) the scratch directories this work created out of `session.wV97lA81` into that lane: `build_data_shards_full`, `smoke`, `torchinductor_bokroxy`, `tmp`, `mteb2108.BkEs`, `mtebsrc.CkT5`, `ts-scratch` and `jl-*`.
  3. Leave `audit/` and `.retain` in place.
  4. Report the sizes before and after the move. Team rules forbid recursive deletes; the owner decides any cleanup.

### B2. The 32m gate is anchored to the wrong baseline

- **Problem:** On FocusBench dev, measured in the smoke run's baseline stage:

  | Model | NDCG@10 |
  | --- | --- |
  | BM25 with identifier splitting | 26.20 |
  | granite-embedding-small-english-r2 | 27.70 |
  | granite + BM25 (RRF) | 31.07 |
  | F2LLM-v2-80M | 18.98 |
  | potion-code-16M-v2 | 16.98 |

  The current gate (`pipeline.sh:273`: 17m at least potion + 3.0, i.e. 19.98, and MTEB above 41.89) would spend 4.75 to 6.90 more GPU hours on the 32m when the 17m still loses to plain BM25. guardd ships keyword search plus embeddings together, so the decision has to be about the combined search.
- **Fix:**
  1. Change the gate to: 17m + BM25 (RRF) NDCG@10 on dev at least BM25-ident + 3.0 (that is, at least 29.20), and 17m MTEB(Code, v1) above 41.89.
  2. Record `bm25_ident`, `granite_hybrid` (31.07) and the 17m hybrid score in `gate_32m.json`.
  3. Add both reference rows to the stage 13 summary, so the final report compares against BM25 and granite, not only against potion.
  4. Verify by re-running only the gate step against the `runs/smoke-v2` outputs. No full smoke rerun is needed.

## Notes (no change needed before launch)

- **Leaderboard scores did not carry over to our benchmark.** F2LLM-v2-80M scores 67.97 on MTEB Code but 18.98 on FocusBench dev. This confirms that FocusBench decides, and that leaderboard numbers do not transfer to guardd's task.
- **The Stage 2 margin target is not pure Margin-MSE.** It is a fixed mapping, `(0.20 + 0.10 * z_ens).clamp(0, 0.8)`. That is acceptable as the collapse fix, but `BUILD.md` section 4 should call it a deliberate deviation from Margin-MSE.
- **The ablations are underpowered.** The dev confidence intervals are about plus or minus 3.5 points, so the four leave-one-teacher-out runs (2.72 hours) can only separate large effects. Report them with their intervals, and do not drop a teacher unless its interval excludes zero.
- **The static tier may add nothing.** At smoke scale it scored 5.17. After the full run, keep it only if static + BM25 beats BM25 alone.
- **The Pi export is not proven yet.** The exported 17m is 67.2 MB in fp32. int8 quantisation and the GoMLX load test are guardd-side follow-ups, not launch blockers.
