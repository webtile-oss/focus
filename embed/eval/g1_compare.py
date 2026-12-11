"""Gate G1: compare our MTEB(Code, v1) runs with the published 12-task results.

Reads results/mteb/<slug>.json written by eval/mteb_run.py and
results/mteb/published_mteb_code_v1.json (fetched from embeddings-benchmark/results),
then writes results/g1.json with per-task scores, means, deltas, pass/fail and the
local dataset inventory (paths and sizes, for decontamination).

Pass rule: for each gated model, our 12-task mean is within 0.3 points of the published mean.

Gated runs:
- minishlab/potion-code-16M-v2 (revision pinned in models.lock.json).
- BM25 at revision 0_1_10 (vendored loader, eval/bm25_0110.py): the revision behind the published numbers.
The mteb 2.28.2 default BM25 (revision 0_5_0) is reported as information only, not gated.
"""

from __future__ import annotations

import json
import os
import sys
from pathlib import Path
from typing import Any

from huggingface_hub.constants import HF_HUB_CACHE

sys.path.insert(0, str(Path(__file__).resolve().parent.parent))

from common import MTEB_RESULTS_DIR, RESULTS_DIR, model_slug  # noqa: E402

TOLERANCE = 0.3
# (local run key, published model key, published mean quoted in the task brief)
GATED = [
    ("minishlab/potion-code-16M-v2", "minishlab/potion-code-16M-v2", 41.89),
    ("mteb/baseline-bm25s@0_1_10", "mteb/baseline-bm25s", 44.41),
]
INFO_RUNS = [("mteb/baseline-bm25s", "mteb/baseline-bm25s", 44.41)]
NOTES = [
    "Published BM25 numbers come from mteb/baseline-bm25s revision 0_1_10 (mteb 2.10.8 wheel). "
    "mteb 2.28.2 ships only revision 0_5_0; the gated BM25 run uses the vendored 0_1_10 loader in eval/bm25_0110.py "
    "on the same 2.28.2 harness. The 0_5_0 run is reported under info_runs.",
    "Published and local dataset revisions differ for CodeEditSearchRetrieval (published 4e51c66, local 73c19e), "
    "COIRCodeSearchNetRetrieval (published 4adc7bc, local 667a2e) and CodeSearchNetCCRetrieval "
    "(published 6e1effa, local c700824). Only the local revisions are downloaded; the published revisions were not "
    "fetched. The gated potion run agrees with the published value on these tasks to within 0.002 points.",
]


def read_json(path: Path) -> dict[str, Any]:
    try:
        with path.open(encoding="utf-8") as f:
            return json.load(f)
    except (OSError, json.JSONDecodeError) as exc:
        raise SystemExit(f"cannot read {path}: {exc}") from exc


def compare(key: str, ours: dict[str, Any], published: dict[str, Any], published_mean_quoted: float) -> dict[str, Any]:
    per_task = {}
    for task, pub in sorted(published["per_task"].items()):
        mine = ours["per_task"].get(task)
        local = mine["main_score"] if mine else None
        per_task[task] = {
            "local": round(local, 3) if local is not None else None,
            "published": round(pub["main_score"], 3),
            "delta": round(local - pub["main_score"], 3) if local is not None else None,
            "local_split": mine["splits"] if mine else None,
            "published_split": pub["split"],
            "local_dataset_revision": mine["dataset_revision"] if mine else None,
            "published_dataset_revision": pub["dataset_revision"],
            "published_mteb_version": pub["mteb_version"],
        }
    complete = all(v["local"] is not None for v in per_task.values())
    local_mean = sum(v["local"] for v in per_task.values()) / len(per_task) if complete else None
    published_mean = published["mean"]
    delta = local_mean - published_mean if local_mean is not None else None
    return {
        "local_run": key,
        "local_revision": ours.get("revision"),
        "published_path": published["path"],
        "n_tasks_local": sum(v["local"] is not None for v in per_task.values()),
        "local_mean": round(local_mean, 3) if local_mean is not None else None,
        "published_mean_recomputed": round(published_mean, 3),
        "published_mean_quoted": published_mean_quoted,
        "delta_mean": round(delta, 3) if delta is not None else None,
        "tolerance": TOLERANCE,
        "pass": delta is not None and abs(delta) <= TOLERANCE,
        "per_task": per_task,
        "local_wallclock_s": ours.get("wallclock_s"),
        "local_packages": ours.get("packages"),
    }


def dataset_inventory(ours_runs: list[dict[str, Any]]) -> list[dict[str, Any]]:
    """Local HF hub snapshot path and size of every dataset used by the gated runs."""
    seen: dict[tuple[str, str], dict[str, Any]] = {}
    for run in ours_runs:
        for task, info in run["per_task"].items():
            seen.setdefault((info["dataset"], info["dataset_revision"]), {"tasks": []})["tasks"].append(task)
    inventory = []
    for (repo, revision), meta in sorted(seen.items()):
        snap = Path(HF_HUB_CACHE) / f"datasets--{repo.replace('/', '--')}" / "snapshots" / revision
        size = 0
        files = 0
        if snap.is_dir():
            real_seen: set[str] = set()
            for root, _dirs, names in os.walk(snap):
                for name in names:
                    real = os.path.realpath(os.path.join(root, name))
                    if real in real_seen:
                        continue
                    real_seen.add(real)
                    size += os.path.getsize(real)
                    files += 1
        inventory.append({
            "repo": f"datasets/{repo}",
            "revision": revision,
            "tasks": sorted(meta["tasks"]),
            "local_path": str(snap),
            "exists": snap.is_dir(),
            "files": files,
            "bytes": size,
            "mib": round(size / 2**20, 2),
        })
    return inventory


def main() -> None:
    published = read_json(MTEB_RESULTS_DIR / "published_mteb_code_v1.json")
    gated: dict[str, Any] = {}
    ours_runs: list[dict[str, Any]] = []
    for key, pub_key, quoted in GATED:
        ours = read_json(MTEB_RESULTS_DIR / f"{model_slug(key)}.json")
        ours_runs.append(ours)
        gated[key] = compare(key, ours, published["models"][pub_key], quoted)
    info: dict[str, Any] = {}
    for key, pub_key, quoted in INFO_RUNS:
        ours = read_json(MTEB_RESULTS_DIR / f"{model_slug(key)}.json")
        info[key] = compare(key, ours, published["models"][pub_key], quoted)
    out = {
        "gate": "G1 harness check",
        "benchmark": "MTEB(Code, v1), 12 tasks, NDCG@10 x100",
        "published_source": published["source"],
        "rule": f"each gated model's 12-task mean within {TOLERANCE} points of the published mean",
        "pass": all(m["pass"] for m in gated.values()),
        "models": gated,
        "info_runs": info,
        "datasets_local": dataset_inventory(ours_runs),
        "notes": NOTES,
    }
    with (RESULTS_DIR / "g1.json").open("w", encoding="utf-8") as f:
        json.dump(out, f, indent=2)
        f.write("\n")
    for key, res in {**gated, **{f"info:{k}": v for k, v in info.items()}}.items():
        print(f"{key}: local {res['local_mean']} published {res['published_mean_recomputed']} "
              f"delta {res['delta_mean']} pass={res['pass']}")
    print(f"G1 pass={out['pass']}")


if __name__ == "__main__":
    main()
