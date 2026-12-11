"""Run the MTEB(Code, v1) benchmark (12 retrieval tasks) for one model and write JSON results.

Usage (from embed/):
    .venv-ml/bin/python eval/mteb_run.py --model minishlab/potion-code-16M-v2
    .venv-ml/bin/python eval/mteb_run.py --model mteb/baseline-bm25s@0_1_10
    .venv-ml/bin/python eval/mteb_run.py --model ibm-granite/granite-embedding-small-english-r2 --device cuda --offline
    .venv-ml/bin/python eval/mteb_run.py --model codefuse-ai/F2LLM-v2-80M --device cuda --offline
    .venv-ml/bin/python eval/mteb_run.py --model student-17m --local-model runs/run1/exports/ettin-17m --model-kind student --device cuda --offline
    .venv-ml/bin/python eval/mteb_run.py --model static-tier --local-model runs/run1/exports/static --model-kind static --device cpu --offline

Hub models must be pinned in models.lock.json (see common.py); the pinned SHA is passed as
the model revision. Hardened Hub dense baselines (granite-embedding-small-english-r2,
F2LLM-v2-80M, etc.) run through our explicit transformers wrapper with bf16, use_kernels=False,
and trust_remote_code=False. Local exported students and static models run via AbsEncoder.
"""

from __future__ import annotations

import argparse
import datetime as dt
import hashlib
import importlib.metadata as md
import inspect
import json
import os
import sys
import time
from pathlib import Path
from typing import Any

import numpy as np

sys.path.insert(0, str(Path(__file__).resolve().parent.parent))
sys.path.insert(0, str(Path(__file__).resolve().parent))

from bm25_0110 import bm25_0110_meta  # noqa: E402
from common import MTEB_RESULTS_DIR, harden_env, locked_sha, model_slug  # noqa: E402

BENCHMARK = "MTEB(Code, v1)"
EXPECTED_TASKS = 12
NON_HUB_MODELS = {"mteb/baseline-bm25s"}
BM25_0110_KEY = "mteb/baseline-bm25s@0_1_10"
HARDENED_HUB_DENSE = {
    "ibm-granite/granite-embedding-small-english-r2",
    "codefuse-ai/F2LLM-v2-80M",
    "codefuse-ai/F2LLM-v2-330M",
    "google/embeddinggemma-2",
}
PACKAGES = ("mteb", "torch", "transformers", "sentence-transformers", "model2vec", "bm25s", "PyStemmer", "datasets")
# SyntheticText2SQL is decided by near-tied SQL answers: in bf16 its score moved from 68.42 to 62.98 between
# batch 32 and 128 for embeddinggemma-2 (G0 diagnostic, PLAN-RUN3 section 11). Dense encoders score it in a
# separate pass in fp32 at the leaderboard's batch size (32), with its own result cache.
TEXT2SQL_PIN = {"SyntheticText2SQL": {"dtype": "fp32", "batch_size": 32}}


def _to_fp32(enc: Any) -> None:
    """Switch a torch-backed dense encoder (HubDenseEncoder, LocalStudentEncoder) to fp32 in place."""
    import torch

    enc.model = enc.model.to(torch.float32)
    enc.dtype = torch.float32
    if getattr(enc, "proj_w", None) is not None:
        enc.proj_w = enc.proj_w.to(torch.float32)
    if getattr(enc, "proj_b", None) is not None:
        enc.proj_b = enc.proj_b.to(torch.float32)


def package_versions() -> dict[str, str | None]:
    out: dict[str, str | None] = {}
    for pkg in PACKAGES:
        try:
            out[pkg] = md.version(pkg)
        except md.PackageNotFoundError:
            out[pkg] = None
    return out


def _local_dir_revision(model_dir: Path, truncate_dim: int | None) -> str:
    h = hashlib.sha256()
    for fname in ("export_meta.json", "config.json", "model.safetensors", "embeddings.safetensors"):
        p = model_dir / fname
        if p.exists():
            h.update(fname.encode("utf-8"))
            h.update(str(p.stat().st_size).encode("utf-8"))
            h.update(str(int(p.stat().st_mtime)).encode("utf-8"))
    if truncate_dim is not None:
        h.update(f"d={truncate_dim}".encode("utf-8"))
    return f"local_{h.hexdigest()[:16]}"


def _build_mteb_wrapper(encoder: Any, name: str, revision: str, batch_size: int) -> Any:
    from mteb.models.abs_encoder import AbsEncoder
    from mteb.models.model_meta import ModelMeta, ScoringFunction
    from mteb.types import PromptType

    encode_params = inspect.signature(encoder.encode).parameters

    class _WrappedEncoder(AbsEncoder):
        def __init__(self) -> None:
            self.mteb_model_meta = ModelMeta(
                loader=None,
                name=name,
                model_type=["dense"],
                languages=["eng-Latn"],
                open_weights=True,
                revision=revision,
                release_date=dt.date.today().isoformat(),
                n_parameters=None,
                n_embedding_parameters=None,
                memory_usage_mb=None,
                embed_dim=None,
                license="mit",
                max_tokens=int(getattr(encoder, "max_length", None) or 512),
                reference=None,
                similarity_fn_name=ScoringFunction.COSINE,
                framework=["PyTorch"],
                use_instructions=False,
                public_training_code=None,
                public_training_data=None,
                training_datasets=None,
            )

        def encode(
            self,
            inputs: Any,
            *,
            task_metadata: Any,
            hf_split: str,
            hf_subset: str,
            prompt_type: Any = None,
            **kwargs: Any,
        ) -> np.ndarray:
            sentences = [text for batch in inputs for text in batch["text"]]
            if not sentences:
                return np.zeros((0, 1), dtype=np.float32)
            is_query = prompt_type == PromptType.query
            bs = int(kwargs.get("batch_size", batch_size))
            # Length-sort for fast dynamic padding, then restore original order.
            order = sorted(range(len(sentences)), key=lambda i: len(sentences[i]))
            ordered_texts = [sentences[i] for i in order]
            # Encoders that take a task name (LocalStudentEncoder) apply their per-task query prompt.
            task_kw = {"task_name": task_metadata.name} if "task_name" in encode_params else {}
            embs = encoder.encode(ordered_texts, batch_size=bs, is_query=is_query, **task_kw)
            out = np.empty_like(embs)
            out[order] = embs
            return out

    return _WrappedEncoder()


def parse_args() -> argparse.Namespace:
    parser = argparse.ArgumentParser(description=f"Run {BENCHMARK} for one model")
    parser.add_argument("--model", required=True, help="Model name/slug (e.g. minishlab/potion-code-16M-v2)")
    parser.add_argument("--local-model", type=Path, help="Path to local exported student or static directory")
    parser.add_argument("--model-kind", choices=["auto", "student", "static", "hf"], default="auto")
    parser.add_argument("--truncate-dim", type=int, default=None, help="Optional MRL dimension truncation")
    parser.add_argument(
        "--max-length",
        type=int,
        default=0,
        help="input token limit; 0 (default) = the model's own maximum, capped at 8192 (AUDIT-RUN3 finding A2)",
    )
    parser.add_argument(
        "--token-budget",
        type=int,
        default=32768,
        help="max padded tokens per encode batch (0 = fixed --batch-size batches)",
    )
    parser.add_argument(
        "--no-text2sql-pin",
        dest="text2sql_pin",
        action="store_false",
        help="score SyntheticText2SQL like every other task (default: fp32 at batch 32, see TEXT2SQL_PIN)",
    )
    parser.add_argument("--revision", help="override the revision (default: SHA from models.lock.json)")
    parser.add_argument("--tasks", nargs="*", help="optional subset of task names (default: all 12)")
    parser.add_argument("--device", default="cpu", help="device for dense models (default: cpu)")
    parser.add_argument("--batch-size", type=int, default=128)
    parser.add_argument("--out-dir", type=Path, default=MTEB_RESULTS_DIR)
    parser.add_argument("--overwrite", action="store_true", help="rerun tasks even if cached")
    parser.add_argument("--offline", action="store_true", help="set HF_HUB_OFFLINE=1 (data already cached)")
    return parser.parse_args()


def main() -> None:
    args = parse_args()
    # mteb 2.28 + datasets 5.2 cannot resolve some cached MTEB datasets in offline mode
    # (mteb/StackOverflowQA asks for config 'default' while the cache holds only
    # corpus/qrels/queries). pipeline.sh sets WEBTILE_MTEB_ONLINE_DATA=1 so MTEB data
    # resolves against the Hub at each task's pinned revision. Models still load from
    # local snapshots pinned by SHA (args.offline is passed to the encoders unchanged).
    online_data = os.environ.get("WEBTILE_MTEB_ONLINE_DATA") == "1"
    if online_data:
        os.environ["HF_HUB_OFFLINE"] = "0"
        os.environ["HF_DATASETS_OFFLINE"] = "0"
    harden_env(offline=args.offline and not online_data, cpu_only=args.device == "cpu")

    import mteb  # noqa: PLC0415 (import after harden_env on purpose)

    benchmark = mteb.get_benchmark(BENCHMARK)
    tasks = list(benchmark.tasks)
    if len(tasks) != EXPECTED_TASKS:
        raise SystemExit(f"{BENCHMARK} has {len(tasks)} tasks, expected {EXPECTED_TASKS}")
    if args.tasks:
        wanted = set(args.tasks)
        tasks = [t for t in tasks if t.metadata.name in wanted]
        missing = wanted - {t.metadata.name for t in tasks}
        if missing:
            raise SystemExit(f"unknown tasks: {sorted(missing)}")

    enc: Any = None
    if args.local_model is not None:
        from focus_eval import LocalStudentEncoder, StaticEncoder  # noqa: PLC0415

        kind = args.model_kind if args.model_kind != "auto" else "student"
        used_revision = args.revision or _local_dir_revision(args.local_model, args.truncate_dim)
        if kind == "static":
            enc = StaticEncoder(str(args.local_model), local_only=True)
        else:
            enc = LocalStudentEncoder(
                args.local_model,
                device=args.device,
                max_length=args.max_length or None,
                truncate_dim=args.truncate_dim,
                token_budget=args.token_budget or None,
            )
        mteb_name = f"local/{args.model}" if "/" not in args.model else args.model
        model: Any = _build_mteb_wrapper(enc, name=mteb_name, revision=used_revision, batch_size=args.batch_size)
    elif args.model == BM25_0110_KEY:
        model = bm25_0110_meta()
        used_revision = model.revision
    elif args.model in NON_HUB_MODELS:
        revision = args.revision
        model = mteb.get_model(args.model, revision=revision)
        used_revision = revision or mteb.get_model_meta(args.model).revision
    elif args.model_kind == "hf" or args.model in HARDENED_HUB_DENSE:
        from focus_eval import HubDenseEncoder  # noqa: PLC0415

        used_revision = args.revision or locked_sha("models", args.model)
        enc = HubDenseEncoder(
            args.model,
            device=args.device,
            revision=used_revision,
            max_length=args.max_length or None,
            offline=args.offline,
            token_budget=args.token_budget or None,
        )
        model = _build_mteb_wrapper(enc, name=args.model, revision=used_revision, batch_size=args.batch_size)
    else:
        revision = args.revision or locked_sha("models", args.model)
        model = mteb.get_model(args.model, revision=revision, device=args.device)
        used_revision = revision

    args.out_dir.mkdir(parents=True, exist_ok=True)
    cache = mteb.ResultCache(cache_path=args.out_dir / "cache")
    import torch

    torch_dense = enc is not None and isinstance(getattr(enc, "model", None), torch.nn.Module)
    pinned_tasks = [t for t in tasks if args.text2sql_pin and torch_dense and t.metadata.name in TEXT2SQL_PIN]
    main_tasks = [t for t in tasks if t not in pinned_tasks]
    overwrite = "always" if args.overwrite else "only-missing"
    started = time.monotonic()
    task_results: list[Any] = []
    if main_tasks:
        result = mteb.evaluate(
            model,
            main_tasks,
            cache=cache,
            overwrite_strategy=overwrite,
            encode_kwargs={"batch_size": args.batch_size},
            show_progress_bar=False,
        )
        task_results.extend(result.task_results)
    pins: dict[str, dict] = {}
    if pinned_tasks:
        _to_fp32(enc)
        for t in pinned_tasks:
            pin = TEXT2SQL_PIN[t.metadata.name]
            pinned = mteb.evaluate(
                model,
                [t],
                cache=mteb.ResultCache(cache_path=args.out_dir / "cache-pinned"),
                overwrite_strategy=overwrite,
                encode_kwargs={"batch_size": pin["batch_size"]},
                show_progress_bar=False,
            )
            task_results.extend(pinned.task_results)
            pins[t.metadata.name] = pin
    elapsed = time.monotonic() - started

    task_meta = {t.metadata.name: t.metadata for t in tasks}
    per_task: dict[str, dict] = {}
    for tr in task_results:
        md_ = task_meta[tr.task_name]
        per_task[tr.task_name] = {
            "main_score": 100 * float(tr.get_score()),
            "main_metric": md_.main_score,
            "splits": tr.eval_splits,
            "n_subsets": sum(len(rows) for rows in tr.scores.values()),
            "dataset": md_.dataset["path"],
            "dataset_revision": md_.dataset["revision"],
            "evaluation_time_s": tr.evaluation_time,
        }
    scores = [v["main_score"] for v in per_task.values()]
    summary = {
        "benchmark": BENCHMARK,
        "model": args.model,
        "local_model": str(args.local_model) if args.local_model else None,
        "truncate_dim": args.truncate_dim,
        "max_length_arg": args.max_length,
        "max_tokens_used": getattr(getattr(model, "mteb_model_meta", None), "max_tokens", None),
        "token_budget": args.token_budget,
        "pinned_tasks": pins,
        "revision": used_revision,
        "device": args.device,
        "n_tasks": len(per_task),
        "mean": sum(scores) / len(scores) if scores else None,
        "per_task": dict(sorted(per_task.items())),
        "wallclock_s": round(elapsed, 1),
        "finished_at": dt.datetime.now(dt.UTC).isoformat(timespec="seconds"),
        "packages": package_versions(),
        "python": sys.version.split()[0],
    }
    dim_tag = f"__d{args.truncate_dim}" if args.truncate_dim is not None else ""
    suffix = "" if not args.tasks else "__subset"
    out_path = args.out_dir / f"{model_slug(args.model)}{dim_tag}{suffix}.json"
    with out_path.open("w", encoding="utf-8") as f:
        json.dump(summary, f, indent=2)
        f.write("\n")
    mean = summary["mean"]
    print(f"{args.model}{dim_tag}: {len(per_task)} tasks, mean {mean:.3f}" if mean is not None else "no scores")
    print(f"wrote {out_path}")


if __name__ == "__main__":
    main()
