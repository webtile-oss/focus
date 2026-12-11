#!/usr/bin/env python3
"""Run-3 student trainer: stage A (distillation) and stage B (contrastive fine-tuning), with MRL on
every loss, GradCache, one task family or repository per batch, time-based checkpoints with exact
resume, and export in the run-2 format. See README.md and PLAN-RUN3.md sections 5 and 5.1.

Usage (from embed/):
    .venv-ml/bin/python train3/train.py --cell S2 --data-dir <shards> --out-dir <run dir> [--config cfg.json]

Restarting the same command resumes from <out-dir>/checkpoint/state.pt and continues the same
schedule (optimizer, scheduler, RNG and data position). SIGTERM or SIGINT saves a checkpoint after
the current step and exits with status 130.
"""

from __future__ import annotations

import argparse
import copy
import json
import math
import random
import signal
import sys
import time
from pathlib import Path
from typing import Any

import numpy as np
import torch

sys.path.insert(0, str(Path(__file__).resolve().parent.parent))
from train3 import config as cfgmod
from train3 import export, gradcache, losses, modeling, shards

INTERRUPTED_EXIT = 130
PLAN_MIN_INFONCE_BATCH = 512


def log(msg: str) -> None:
    print(f"[train3 {time.strftime('%H:%M:%S')}] {msg}", flush=True)


def lr_factor(step: int, total: int, warmup_ratio: float, min_ratio: float) -> float:
    """Linear warmup, then cosine decay to `min_ratio` of the peak learning rate."""
    warmup = max(1, int(warmup_ratio * total))
    if step < warmup:
        return (step + 1) / warmup
    prog = min(1.0, (step - warmup) / max(1, total - warmup))
    return max(min_ratio, 0.5 * (1.0 + math.cos(math.pi * prog)))


def rng_state(device: torch.device) -> dict[str, Any]:
    return {
        "python": random.getstate(),
        "numpy": np.random.get_state(),
        "torch": torch.get_rng_state(),
        "cuda": torch.cuda.get_rng_state_all() if device.type == "cuda" else None,
    }


def set_rng_state(state: dict[str, Any]) -> None:
    random.setstate(state["python"])
    np.random.set_state(state["numpy"])
    torch.set_rng_state(state["torch"])
    if state.get("cuda") is not None:
        torch.cuda.set_rng_state_all(state["cuda"])


def atomic_save(obj: Any, path: Path) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    tmp = path.with_suffix(path.suffix + ".tmp")
    torch.save(obj, tmp)
    tmp.replace(path)


class Run:
    """State of one training run across both stages."""

    def __init__(self, cfg: cfgmod.TrainConfig) -> None:
        self.cfg = cfg
        self.out = Path(cfg.out_dir)
        self.ckpt_path = self.out / "checkpoint" / "state.pt"
        self.log_path = self.out / "train_log.jsonl"
        self.device = torch.device(cfg.device)
        self.stop_requested = False
        self.steps_this_process = 0
        self.global_step = 0
        self.completed: list[str] = []
        self.summaries: dict[str, Any] = {}

        self.data = shards.ShardSet(Path(cfg.data_dir))
        model_dir = modeling.resolve_student_dir(cfg.model_path)
        self.model, self.tokenizer = modeling.load_student(model_dir, self.device)
        dim = modeling.embedding_dim(self.model)
        if cfg.mrl_dims[0] != dim or cfg.mrl_dims[-1] < 1:
            raise ValueError(
                f"mrl_dims {cfg.mrl_dims} must start at the embedding dimension {dim}"
            )
        self.base = self._frozen_base() if self._needs_base() else None
        if cfg.gradient_checkpointing:
            modeling.enable_gradient_checkpointing(self.model)
        self.model.train()
        self.prompt_tokens: dict[str, int] = {}

    def _needs_base(self) -> bool:
        uses_self = any(
            self.cfg.stage(s).weights.get("self_embed")
            or self.cfg.stage(s).weights.get("self_kl")
            for s in self.cfg.stages()
        )
        return bool(
            uses_self and any(f.self_distill for f in self.data.families.values())
        )

    def _frozen_base(self) -> Any:
        base = copy.deepcopy(self.model)
        if self.device.type == "cuda":
            base = base.to(torch.bfloat16)  # inference only; bf16 halves its memory
        base.eval()
        for p in base.parameters():
            p.requires_grad_(False)
        return base

    def _log(self, rec: dict[str, Any]) -> None:
        self.out.mkdir(parents=True, exist_ok=True)
        with self.log_path.open("a", encoding="utf-8") as fh:
            fh.write(json.dumps(rec, sort_keys=True) + "\n")

    def _prompt_len(self, prompt: str) -> int:
        if prompt not in self.prompt_tokens:
            self.prompt_tokens[prompt] = modeling.prompt_token_count(
                self.tokenizer, prompt
            )
        return self.prompt_tokens[prompt]

    def _make_heads(
        self, stage_index: int, weights: dict[str, float]
    ) -> torch.nn.ModuleDict:
        heads = torch.nn.ModuleDict()
        if not weights.get("teacher_embed"):
            return heads
        torch.manual_seed(self.cfg.seed + 1000 * (stage_index + 1))
        for teacher in sorted(
            {f.teacher for f in self.data.families.values() if f.teacher}
        ):
            for d in self.cfg.mrl_dims:
                heads[f"{teacher}__{d}"] = torch.nn.Linear(
                    d, self.data.teacher_dims[teacher], bias=False
                )
        return heads.to(self.device)

    # ------------------------------------------------------------------ checkpointing

    def save_checkpoint(self, stage: str | None, extra: dict[str, Any]) -> None:
        state = {
            "schedule_hash": self.cfg.schedule_hash(),
            "stage": stage,
            "completed_stages": list(self.completed),
            "global_step": self.global_step,
            "summaries": self.summaries,
            "model": self.model.state_dict(),
            "rng": rng_state(self.device),
            "saved_at": time.time(),
            **extra,
        }
        atomic_save(state, self.ckpt_path)
        self._log(
            {"event": "checkpoint", "stage": stage, "global_step": self.global_step}
        )

    def load_checkpoint(self) -> dict[str, Any] | None:
        if not self.ckpt_path.exists():
            return None
        state = torch.load(self.ckpt_path, map_location="cpu", weights_only=False)
        if state["schedule_hash"] != self.cfg.schedule_hash():
            raise RuntimeError(
                f"{self.ckpt_path} was written with a different schedule; use a new --out-dir"
            )
        self.model.load_state_dict(state["model"])
        self.completed = list(state["completed_stages"])
        self.global_step = int(state["global_step"])
        self.summaries = dict(state["summaries"])
        log(
            f"resumed from {self.ckpt_path}: stage={state['stage']} completed={self.completed} step={self.global_step}"
        )
        return state

    def save_snapshot(self, stage: str, stage_step: int) -> None:
        path = self.out / "snapshots" / f"stage{stage}-step{stage_step:07d}.safetensors"
        path.parent.mkdir(parents=True, exist_ok=True)
        export.save_weights(self.model.state_dict(), path)

    # ------------------------------------------------------------------ one step

    def train_step(
        self,
        plan: dict[str, Any],
        st: cfgmod.StageConfig,
        heads: torch.nn.ModuleDict,
        optimizer: Any,
    ) -> tuple[float, dict[str, float], int]:
        cfg, dev = self.cfg, self.device
        spec = self.data.families[plan["family"]]
        q_prompt = (
            spec.query_prompt if spec.query_prompt is not None else cfg.query_prompt
        )
        q_texts = [q_prompt + t for t in self.data.texts.get(plan["query_ids"])]
        d_texts = [
            cfg.document_prompt + t for t in self.data.texts.get(plan["doc_ids"])
        ]
        q_max = cfg.max_query_tokens + self._prompt_len(q_prompt)
        d_max = cfg.max_doc_tokens + self._prompt_len(cfg.document_prompt)
        mq, md = cfg.micro_batch_queries, cfg.micro_batch_docs
        q_chunks = [
            modeling.tokenize(self.tokenizer, q_texts[i : i + mq], q_max)
            for i in range(0, len(q_texts), mq)
        ]
        d_chunks = [
            modeling.tokenize(self.tokenizer, d_texts[i : i + md], d_max)
            for i in range(0, len(d_texts), md)
        ]
        n_tokens = sum(int(c["attention_mask"].sum()) for c in q_chunks + d_chunks)

        batch: dict[str, Any] = {
            "cand_cols": torch.from_numpy(plan["cand_cols"]).to(dev),
            "cand_mask": torch.from_numpy(plan["cand_mask"]).to(dev),
            "pos_col": torch.from_numpy(plan["pos_col"]).to(dev),
            "posmask": torch.from_numpy(plan["posmask"]).to(dev),
        }
        for key in ("teacher_q", "teacher_docs", "teacher_scores"):
            batch[key] = (
                torch.from_numpy(plan[key]).to(dev) if plan[key] is not None else None
            )

        base_q = base_d = None
        if (
            self.base is not None
            and plan["self_distill"]
            and (st.weights.get("self_embed") or st.weights.get("self_kl"))
        ):
            with torch.no_grad():
                base_q = torch.cat(
                    [
                        modeling.encode_pooled(self.base, c, dev, cfg.bf16)
                        for c in q_chunks
                    ]
                )
                base_d = torch.cat(
                    [
                        modeling.encode_pooled(self.base, c, dev, cfg.bf16)
                        for c in d_chunks
                    ]
                )

        head_map = None
        if plan["teacher"] is not None and len(heads):
            head_map = {d: heads[f"{plan['teacher']}__{d}"] for d in cfg.mrl_dims}
        t_temp = cfg.teacher_temperature(plan["score_teacher"] or "default")

        def loss_fn(
            leaves: list[torch.Tensor],
        ) -> tuple[torch.Tensor, dict[str, float]]:
            return losses.combined_loss(
                leaves[0], leaves[1], batch, st.weights, cfg.mrl_dims, cfg.tau_infonce,
                cfg.kl_student_temperature, t_temp, head_map, base_q, base_d,
            )  # fmt: skip

        optimizer.zero_grad(set_to_none=True)
        loss, parts = gradcache.gradcache_step(
            lambda enc: modeling.encode_pooled(self.model, enc, dev, cfg.bf16),
            [q_chunks, d_chunks],
            loss_fn,
            dev,
        )
        params = [p for g in optimizer.param_groups for p in g["params"]]
        torch.nn.utils.clip_grad_norm_(params, cfg.grad_clip)
        optimizer.step()
        return float(loss), parts, n_tokens

    # ------------------------------------------------------------------ one stage

    def run_stage(
        self, stage: str, stage_index: int, resume: dict[str, Any] | None
    ) -> bool:
        """Train one stage. Returns False if this process stopped early (stop_after_steps)."""
        cfg = self.cfg
        st = cfg.stage(stage)
        groups = self.data.groups()
        per_epoch = len(
            shards.epoch_batches(
                groups, st.batch_size, cfg.min_batch_size, cfg.seed, stage_index, 0
            )
        )
        total = per_epoch * st.epochs
        if st.max_steps:
            total = min(total, st.max_steps)
        if st.weights.get("infonce") and st.batch_size < PLAN_MIN_INFONCE_BATCH:
            log(
                f"warning: stage {stage} InfoNCE batch {st.batch_size} < {PLAN_MIN_INFONCE_BATCH} (plan section 5)"
            )

        heads = self._make_heads(stage_index, st.weights)
        groups_opt = [
            {
                "params": [p for p in self.model.parameters() if p.requires_grad],
                "lr": st.lr,
            }
        ]
        if len(heads):
            groups_opt.append({"params": list(heads.parameters()), "lr": st.head_lr})
        optimizer = torch.optim.AdamW(groups_opt, weight_decay=st.weight_decay)
        scheduler = torch.optim.lr_scheduler.LambdaLR(
            optimizer, lambda s: lr_factor(s, total, st.warmup_ratio, st.min_lr_ratio)
        )
        epoch0, batch0, stage_step = 0, 0, 0
        elapsed0 = 0.0
        if resume is not None and resume.get("stage") == stage:
            heads.load_state_dict(resume["heads"])
            optimizer.load_state_dict(resume["optimizer"])
            scheduler.load_state_dict(resume["scheduler"])
            epoch0, batch0, stage_step = (
                int(resume["epoch"]),
                int(resume["batch_index"]),
                int(resume["stage_step"]),
            )
            elapsed0 = float(resume["stage_elapsed_s"])
            set_rng_state(resume["rng"])
        else:
            random.seed(cfg.seed + stage_index)
            np.random.seed(cfg.seed + stage_index)
        log(
            f"stage {stage}: {total} steps ({per_epoch} batches/epoch), start step {stage_step}, weights {st.weights}"
        )

        t0 = time.monotonic()
        last_ckpt = t0
        last_parts: dict[str, float] = {}
        tokens = 0
        epoch, next_batch = epoch0, batch0
        for epoch in range(epoch0, st.epochs):
            batches = shards.epoch_batches(
                groups, st.batch_size, cfg.min_batch_size, cfg.seed, stage_index, epoch
            )
            for bi in range(batch0 if epoch == epoch0 else 0, len(batches)):
                if stage_step >= total:
                    break
                rng = np.random.default_rng([cfg.seed, stage_index, epoch, bi])
                plan = shards.build_batch(
                    self.data, batches[bi], rng, cfg.negatives_per_query
                )
                loss, last_parts, n_tok = self.train_step(plan, st, heads, optimizer)
                scheduler.step()
                tokens += n_tok
                stage_step += 1
                self.global_step += 1
                self.steps_this_process += 1
                next_batch = bi + 1
                if stage_step % cfg.log_every_steps == 0 or stage_step == total:
                    el = time.monotonic() - t0
                    rec = {
                        "event": "step", "stage": stage, "stage_step": stage_step, "total": total,
                        "global_step": self.global_step, "loss": loss, "parts": last_parts,
                        "family": plan["family"], "lr": scheduler.get_last_lr()[0],
                        "tokens_per_s": tokens / max(el, 1e-6),
                    }  # fmt: skip
                    self._log(rec)
                    log(
                        f"stage {stage} step {stage_step}/{total} loss={loss:.4f} parts={last_parts}"
                    )
                if (
                    cfg.snapshot_every_steps
                    and stage_step % cfg.snapshot_every_steps == 0
                ):
                    self.save_snapshot(stage, stage_step)
                due_time = time.monotonic() - last_ckpt >= cfg.checkpoint_minutes * 60.0
                due_steps = (
                    cfg.checkpoint_every_steps
                    and stage_step % cfg.checkpoint_every_steps == 0
                )
                if due_time or due_steps or self.stop_requested:
                    self.save_checkpoint(
                        stage,
                        {
                            "heads": heads.state_dict(),
                            "optimizer": optimizer.state_dict(),
                            "scheduler": scheduler.state_dict(),
                            "epoch": epoch,
                            "batch_index": next_batch,
                            "stage_step": stage_step,
                            "stage_elapsed_s": elapsed0 + time.monotonic() - t0,
                        },
                    )
                    last_ckpt = time.monotonic()
                if self.stop_requested:
                    log("stop requested: checkpoint saved, exiting")
                    raise SystemExit(INTERRUPTED_EXIT)
                if (
                    cfg.stop_after_steps
                    and self.steps_this_process >= cfg.stop_after_steps
                ):
                    log(
                        f"stop_after_steps={cfg.stop_after_steps} reached; exiting without a checkpoint"
                    )
                    return False
            if stage_step >= total:
                break

        self.save_snapshot(stage, stage_step)
        self.summaries[stage] = {
            "steps": stage_step,
            "batches_per_epoch": per_epoch,
            "batch_size": st.batch_size,
            "lr": st.lr,
            "head_lr": st.head_lr if len(heads) else None,
            "weights": st.weights,
            "final_parts": last_parts,
            "wallclock_s": round(elapsed0 + time.monotonic() - t0, 2),
        }
        return True

    # ------------------------------------------------------------------ whole run

    def export_meta(self) -> dict[str, Any]:
        cfg = self.cfg
        teachers = {
            name: {k: v for k, v in spec.items() if k in ("repo", "revision", "dim")}
            for name, spec in self.data.manifest["teachers"].items()
        }
        return {
            "train3": {
                "cell": cfg.cell,
                "config": cfg.to_dict(),
                "schedule_hash": cfg.schedule_hash(),
                "stages": self.summaries,
                "global_step": self.global_step,
            },
            "max_query_tokens": cfg.max_query_tokens,
            "max_doc_tokens": cfg.max_doc_tokens,
            "prompts": {
                "query": cfg.query_prompt,
                "document": cfg.document_prompt,
                "query_by_family": {
                    f: s.query_prompt
                    for f, s in self.data.families.items()
                    if s.query_prompt is not None
                },
            },
            "teachers": teachers,
        }

    def run(self) -> dict[str, Any]:
        resume = self.load_checkpoint()
        stages = self.cfg.stages()
        for si, stage in enumerate(stages):
            if stage in self.completed:
                continue
            if not self.run_stage(stage, si, resume):
                return {"stopped_early": True, "global_step": self.global_step}
            resume = None
            self.completed.append(stage)
            if si + 1 < len(stages):
                export.export_student(
                    self.model,
                    self.tokenizer,
                    self.out / f"export-stage{stage}",
                    self.cfg.mrl_dims,
                    self.export_meta(),
                )
            self.save_checkpoint(None, {})
        meta = export.export_student(
            self.model,
            self.tokenizer,
            self.out / "export",
            self.cfg.mrl_dims,
            self.export_meta(),
        )
        done = {
            "ok": True,
            "global_step": self.global_step,
            "export_reload_max_abs_diff": meta["export_reload_max_abs_diff"],
        }
        (self.out / "train.done.json").write_text(
            json.dumps(done, indent=2) + "\n", encoding="utf-8"
        )
        self.data.texts.close()
        return done


def run_training(
    cfg: cfgmod.TrainConfig, handle_signals: bool = False
) -> dict[str, Any]:
    out = Path(cfg.out_dir)
    if (out / "train.done.json").exists():
        log(f"already done ({out / 'train.done.json'})")
        return json.loads((out / "train.done.json").read_text(encoding="utf-8"))
    out.mkdir(parents=True, exist_ok=True)
    cfg_path = out / "config.json"
    if cfg_path.exists():
        prev = json.loads(cfg_path.read_text(encoding="utf-8"))
        if prev["schedule_hash"] != cfg.schedule_hash():
            raise RuntimeError(
                f"{out} holds a run with a different schedule; use a new --out-dir"
            )
    cfg_path.write_text(
        json.dumps(
            {"schedule_hash": cfg.schedule_hash(), "config": cfg.to_dict()},
            indent=2,
            sort_keys=True,
        )
        + "\n",
        encoding="utf-8",
    )
    torch.manual_seed(cfg.seed)
    if cfg.device.startswith("cuda"):
        torch.backends.cuda.matmul.allow_tf32 = True
    run = Run(cfg)
    if handle_signals:

        def request_stop(signum: int, _frame: Any) -> None:
            log(f"signal {signum}: will checkpoint after the current step")
            run.stop_requested = True

        signal.signal(signal.SIGTERM, request_stop)
        signal.signal(signal.SIGINT, request_stop)
    return run.run()


def parse_args() -> argparse.Namespace:
    ap = argparse.ArgumentParser(
        description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter
    )
    ap.add_argument("--cell", required=True, choices=cfgmod.CELLS)
    ap.add_argument("--data-dir", required=True)
    ap.add_argument("--out-dir", required=True)
    ap.add_argument(
        "--config", type=Path, help="JSON with TrainConfig overrides (see README.md)"
    )
    ap.add_argument(
        "--model-path",
        help="student weights directory (default: pinned embeddinggemma-2 snapshot)",
    )
    ap.add_argument("--device", help="cuda (default) or cpu")
    return ap.parse_args()


def main() -> None:
    args = parse_args()
    cfg = cfgmod.load_config(
        args.cell,
        args.config,
        {
            "data_dir": args.data_dir,
            "out_dir": args.out_dir,
            "model_path": args.model_path,
            "device": args.device,
        },
    )
    import common

    common.harden_env(offline=True, cpu_only=cfg.device == "cpu")
    run_training(cfg, handle_signals=True)


if __name__ == "__main__":
    main()
