"""G1 teacher parity (embed/PLAN-RUN3.md section 6): papr-embed-code through mteb's own registered loader.

Runs on a Runpod pod (or locally for the script test). Scores the tasks in G1_TASKS with the model and
revision given, using the loader, instructions and settings that mteb 2.28.2 registers for the model,
so the result is comparable with the model card. Prints one JSON line prefixed with "G1_RESULT " at the
end and writes the same JSON to G1_OUT/result.json.

Environment:
    G1_MODEL     model id (default papr-ai/papr-embed-code-1-4b)
    G1_REVISION  pinned revision (required)
    G1_TASKS     comma-separated MTEB task names (default AppsRetrieval,StackOverflowQA,CosQA)
    G1_BATCH     encode batch size (default 16)
    G1_OUT       output directory (default ./g1-out)
"""

from __future__ import annotations

import importlib.metadata as md
import json
import os
import platform
import time
from pathlib import Path

import mteb
import torch

CARD = {
    "AppsRetrieval": 92.55,
    "StackOverflowQA": 96.72,
    "CosQA": 40.29,
}  # papr-embed-code-1-4b card
LIMIT = 1.5  # G1 tolerance, PLAN-RUN3 section 6


def main() -> None:
    model_id = os.environ.get("G1_MODEL", "papr-ai/papr-embed-code-1-4b")
    revision = os.environ["G1_REVISION"]
    task_names = os.environ.get(
        "G1_TASKS", "AppsRetrieval,StackOverflowQA,CosQA"
    ).split(",")
    batch = int(os.environ.get("G1_BATCH", "16"))
    out_dir = Path(os.environ.get("G1_OUT", "g1-out"))
    out_dir.mkdir(parents=True, exist_ok=True)

    tasks = [
        t
        for t in mteb.get_benchmark("MTEB(Code, v1)").tasks
        if t.metadata.name in task_names
    ]
    if len(tasks) != len(task_names):
        raise SystemExit(f"unknown task in {task_names}")
    model = mteb.get_model(model_id, revision=revision, device="cuda")

    started = time.monotonic()
    res = mteb.evaluate(
        model,
        tasks,
        cache=mteb.ResultCache(cache_path=out_dir / "cache"),
        overwrite_strategy="always",
        encode_kwargs={"batch_size": batch},
        show_progress_bar=False,
    )
    scores = {
        tr.task_name: round(100 * float(tr.get_score()), 2) for tr in res.task_results
    }
    card = CARD if model_id.endswith("-4b") else {}
    verdict = {
        k: {
            "ours": v,
            "card": card.get(k),
            "within": (abs(v - card[k]) <= LIMIT) if k in card else None,
        }
        for k, v in scores.items()
    }
    result = {
        "model": model_id,
        "revision": revision,
        "batch_size": batch,
        "scores": scores,
        "g1": verdict,
        "g1_pass": bool(card) and all(x["within"] for x in verdict.values()),
        "seconds": round(time.monotonic() - started),
        "gpu": torch.cuda.get_device_name(0) if torch.cuda.is_available() else None,
        "dtype": str(
            next(
                iter(getattr(model, "model", torch.nn.Linear(1, 1)).parameters())
            ).dtype
        ),
        "versions": {
            p: md.version(p)
            for p in (
                "mteb",
                "torch",
                "transformers",
                "sentence-transformers",
                "datasets",
            )
        },
        "python": platform.python_version(),
    }
    (out_dir / "result.json").write_text(json.dumps(result, indent=1), encoding="utf-8")
    print("G1_RESULT " + json.dumps(result), flush=True)


if __name__ == "__main__":
    main()
