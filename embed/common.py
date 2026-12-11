"""Shared helpers for the guardd embedding work: hardened environment, paths and the model lock.

Import this module before torch, transformers, datasets or mteb, and call harden_env()
first, so that every run uses the same safety settings:

- USE_HUB_KERNELS=0: transformers never downloads kernels from the Hub.
- HF_HUB_DISABLE_TELEMETRY=1, TOKENIZERS_PARALLELISM=false, PYTHONUNBUFFERED=1.
- TMPDIR points at the per-session disk-backed directory, never /tmp.

Every model and dataset is pinned to a full 40-character commit SHA in models.lock.json.
Use `python common.py pin model <repo_id>` (or `dataset`) to resolve and record one.
"""

from __future__ import annotations

import argparse
import datetime as dt
import json
import os
import re
import urllib.request
from pathlib import Path
from typing import Any

EMBED_DIR = Path(__file__).resolve().parent
RESULTS_DIR = EMBED_DIR / "results"
MTEB_RESULTS_DIR = RESULTS_DIR / "mteb"
RUNS_DIR = EMBED_DIR / "runs"
LOCK_PATH = EMBED_DIR / "models.lock.json"
PI_TMP_ROOT = Path.home() / ".local/state/pi/tmp"
SESSION_TMPDIR = PI_TMP_ROOT / "sessions/session.wV97lA81"
HF_API = "https://huggingface.co/api/"

SHA_RE = re.compile(r"^[0-9a-f]{40}$")
LOCK_KINDS = ("models", "datasets")

HARDENED_ENV = {
    "USE_HUB_KERNELS": "0",
    "HF_HUB_DISABLE_TELEMETRY": "1",
    "TOKENIZERS_PARALLELISM": "false",
    "PYTHONUNBUFFERED": "1",
}


def harden_env(*, offline: bool = False, cpu_only: bool = False) -> None:
    """Apply the hardened environment. Call before importing any ML library."""
    os.environ.update(HARDENED_ENV)
    tmpdir = os.environ.get("TMPDIR", "")
    if not tmpdir or not Path(tmpdir).resolve().is_relative_to(PI_TMP_ROOT):
        SESSION_TMPDIR.mkdir(parents=True, exist_ok=True)
        os.environ["TMPDIR"] = str(SESSION_TMPDIR)
    if offline:
        os.environ["HF_HUB_OFFLINE"] = "1"
        os.environ["HF_DATASETS_OFFLINE"] = "1"
    if cpu_only:
        os.environ["CUDA_VISIBLE_DEVICES"] = ""


def is_sha(value: str) -> bool:
    return bool(SHA_RE.match(value))


def load_lock() -> dict[str, Any]:
    if not LOCK_PATH.exists():
        return {"models": {}, "datasets": {}, "baselines": {}}
    try:
        with LOCK_PATH.open(encoding="utf-8") as f:
            return json.load(f)
    except (OSError, json.JSONDecodeError) as exc:
        raise RuntimeError(f"cannot read lock file {LOCK_PATH}: {exc}") from exc


def save_lock(lock: dict[str, Any]) -> None:
    for kind in LOCK_KINDS:
        for repo_id, entry in lock.get(kind, {}).items():
            if not is_sha(entry["sha"]):
                raise ValueError(f"{kind}/{repo_id}: sha {entry['sha']!r} is not a 40-char commit SHA")
    tmp = LOCK_PATH.with_suffix(".json.tmp")
    with tmp.open("w", encoding="utf-8") as f:
        json.dump(lock, f, indent=2, sort_keys=True)
        f.write("\n")
    tmp.replace(LOCK_PATH)


def locked_sha(kind: str, repo_id: str) -> str:
    """Return the pinned commit SHA for a model or dataset; raise if it is not pinned."""
    entry = load_lock().get(kind, {}).get(repo_id)
    if entry is None:
        raise KeyError(f"{repo_id} is not pinned under {kind!r} in {LOCK_PATH}")
    sha = entry["sha"]
    if not is_sha(sha):
        raise ValueError(f"{kind}/{repo_id}: invalid pinned sha {sha!r}")
    return sha


def resolve_hf_sha(kind: str, repo_id: str, revision: str | None = None) -> str:
    """Resolve a Hub repo (optionally at a revision) to its full commit SHA via the public API."""
    api_kind = {"models": "models", "datasets": "datasets"}[kind]
    url = f"{HF_API}{api_kind}/{repo_id}"
    if revision:
        url += f"/revision/{revision}"
    if not url.startswith(HF_API):
        raise ValueError(f"refusing non-Hub URL {url!r}")
    try:
        with urllib.request.urlopen(url, timeout=60) as resp:  # noqa: S310 (https Hub API only)
            data = json.load(resp)
    except (OSError, json.JSONDecodeError) as exc:
        raise RuntimeError(f"cannot resolve {repo_id} via {url}: {exc}") from exc
    sha = data["sha"]
    if not is_sha(sha):
        raise ValueError(f"API returned a non-SHA for {repo_id}: {sha!r}")
    return sha


def pin(kind: str, repo_id: str, revision: str | None = None, note: str | None = None) -> str:
    """Resolve repo_id to a commit SHA and record it in the lock file."""
    sha = resolve_hf_sha(kind, repo_id, revision)
    lock = load_lock()
    entry: dict[str, Any] = {
        "sha": sha,
        "resolved_at": dt.datetime.now(dt.UTC).isoformat(timespec="seconds"),
        "source": f"{HF_API}{kind}/{repo_id}" + (f"/revision/{revision}" if revision else ""),
    }
    if note:
        entry["note"] = note
    lock.setdefault(kind, {})[repo_id] = entry
    save_lock(lock)
    return sha


def model_slug(name: str) -> str:
    return name.replace("/", "__")


def local_model_snapshot(repo_id: str, revision: str | None = None, *, offline: bool = True) -> Path:
    """Resolve a pinned model repo to its local HF cache snapshot directory.

    Avoids huggingface_hub 2.x IncompleteSnapshotError when optional non-weight files
    (such as onnx/ or img/) were excluded from the cache, while still enforcing the exact
    pinned 40-char commit SHA and verifying config + weight files exist.
    """
    from huggingface_hub import snapshot_download
    from huggingface_hub.constants import HF_HUB_CACHE

    sha = revision or locked_sha("models", repo_id)
    snap = Path(HF_HUB_CACHE) / f"models--{repo_id.replace('/', '--')}" / "snapshots" / sha
    has_weights = any(
        (snap / f).exists()
        for f in ("model.safetensors", "pytorch_model.bin", "model.safetensors.index.json")
    )
    if snap.is_dir() and (snap / "config.json").exists() and has_weights:
        return snap
    if offline:
        raise FileNotFoundError(
            f"Pinned snapshot missing or lacks weights for {repo_id}@{sha} at {snap}"
        )
    return Path(snapshot_download(repo_id, revision=sha))


def main() -> None:
    parser = argparse.ArgumentParser(description="Pin a Hub model or dataset in models.lock.json")
    sub = parser.add_subparsers(dest="cmd", required=True)
    p_pin = sub.add_parser("pin")
    p_pin.add_argument("kind", choices=["model", "dataset"])
    p_pin.add_argument("repo_id")
    p_pin.add_argument("--revision", help="branch, tag or SHA to resolve (default: main)")
    p_pin.add_argument("--note")
    args = parser.parse_args()
    if args.cmd == "pin":
        sha = pin(args.kind + "s", args.repo_id, args.revision, args.note)
        print(f"{args.repo_id} {sha}")


if __name__ == "__main__":
    main()
