#!/usr/bin/env python3
"""Generate small random training shards in the webtile-train3-shards-v1 format (README.md).

Teacher vectors do not exist yet (T6), so tests and smoke runs use these fixtures. Texts are drawn
from the tiny tokenizer's word list, so the tiny test model tokenizes them without unknown words.

Families written:
- focusbench: grouped by repository (two repositories), routed teacher "papr" (vectors and
  scores), score teacher "mxbai" (scores only, like the run-2 reranker scores);
- apps: one group, teacher "papr" for vectors and scores;
- cornstack: generality set, no teacher, self-distillation from the frozen base.

Usage (from embed/): .venv-ml/bin/python train3/fixtures.py --out <dir> [--teacher-dim 2560]
"""

from __future__ import annotations

import argparse
import json
import sys
from pathlib import Path

import numpy as np

sys.path.insert(0, str(Path(__file__).resolve().parent.parent))
from train3 import shards, tiny

FAMILIES = {
    "focusbench": {"teacher": "papr", "score_teacher": "mxbai", "self_distill": False},
    "apps": {"teacher": "papr", "score_teacher": "papr", "self_distill": False},
    "cornstack": {"teacher": None, "score_teacher": None, "self_distill": True},
}
GROUPS = {
    "focusbench": ["repo:acme/alpha", "repo:acme/beta"],
    "apps": ["apps"],
    "cornstack": ["cornstack"],
}


def _text(rng: np.random.Generator, n_words: int) -> str:
    words = tiny.WORDS[:50]
    return " ".join(words[int(i)] for i in rng.integers(0, len(words), size=n_words))


def write_fixture(
    out_dir: Path,
    queries_per_group: int = 6,
    negatives_per_query: int = 4,
    teacher_dim: int = 24,
    seed: int = 0,
) -> Path:
    rng = np.random.default_rng(seed)
    for sub in ("texts", "pairs", "teachers/papr", "teachers/mxbai"):
        (out_dir / sub).mkdir(parents=True, exist_ok=True)
    text_rows: list[dict] = []
    pair_rows: list[dict] = []
    papr_ids: list[str] = []
    papr_scores: list[dict] = []
    mxbai_scores: list[dict] = []
    for family, groups in GROUPS.items():
        for g in groups:
            repo = g.removeprefix("repo:") if g.startswith("repo:") else None
            # Each group has its own document pool; queries draw positives and negatives from it.
            pool = [
                f"{family}-{g}-d{i}".replace("/", "_").replace(":", "_")
                for i in range(queries_per_group * 3)
            ]
            for did in pool:
                text_rows.append(
                    {
                        "id": did,
                        "text": _text(rng, 12),
                        "role": "document",
                        "family": family,
                        "repo": repo,
                    }
                )
            for qi in range(queries_per_group):
                qid = f"{family}-{g}-q{qi}".replace("/", "_").replace(":", "_")
                text_rows.append(
                    {
                        "id": qid,
                        "text": _text(rng, 5),
                        "role": "query",
                        "family": family,
                        "repo": repo,
                    }
                )
                n_pos = 1 + int(qi % 3 == 0)
                picks = rng.choice(
                    len(pool), size=n_pos + negatives_per_query, replace=False
                )
                pos = [pool[int(i)] for i in picks[:n_pos]]
                neg = [pool[int(i)] for i in picks[n_pos:]]
                pair_rows.append(
                    {
                        "query_id": qid,
                        "family": family,
                        "group": g,
                        "positive_ids": pos,
                        "negative_ids": neg,
                    }
                )
                cands = pos + neg
                if FAMILIES[family]["teacher"] == "papr":
                    papr_ids.append(qid)
                    papr_scores.append(
                        {
                            "query_id": qid,
                            "candidate_ids": cands,
                            "scores": rng.normal(size=len(cands)).tolist(),
                        }
                    )
                if FAMILIES[family]["score_teacher"] == "mxbai":
                    mxbai_scores.append(
                        {
                            "query_id": qid,
                            "candidate_ids": cands,
                            "scores": (3 * rng.normal(size=len(cands))).tolist(),
                        }
                    )
            if FAMILIES[family]["teacher"] == "papr":
                papr_ids.extend(pool)

    def write_jsonl(path: Path, rows: list[dict]) -> None:
        path.write_text("".join(json.dumps(r) + "\n" for r in rows), encoding="utf-8")

    half = len(text_rows) // 2
    write_jsonl(out_dir / "texts/00000.jsonl", text_rows[:half])
    write_jsonl(out_dir / "texts/00001.jsonl", text_rows[half:])
    write_jsonl(out_dir / "pairs/00000.jsonl", pair_rows)
    vecs = rng.normal(size=(len(papr_ids), teacher_dim)).astype(np.float16)
    np.save(out_dir / "teachers/papr/vectors-00000.npy", vecs)
    (out_dir / "teachers/papr/vectors-00000.ids.txt").write_text(
        "\n".join(papr_ids) + "\n", encoding="utf-8"
    )
    write_jsonl(out_dir / "teachers/papr/scores-00000.jsonl", papr_scores)
    write_jsonl(out_dir / "teachers/mxbai/scores-00000.jsonl", mxbai_scores)
    manifest = {
        "format": shards.FORMAT,
        "families": FAMILIES,
        "teachers": {
            "papr": {
                "repo": "papr-ai/papr-embed-code-1-4b",
                "dim": teacher_dim,
                "vector_shards": [
                    {
                        "ids": "teachers/papr/vectors-00000.ids.txt",
                        "vectors": "teachers/papr/vectors-00000.npy",
                    }
                ],
                "score_shards": ["teachers/papr/scores-00000.jsonl"],
            },
            "mxbai": {
                "repo": "mixedbread-ai/mxbai-rerank-base-v2",
                "dim": 0,
                "score_shards": ["teachers/mxbai/scores-00000.jsonl"],
            },
        },
        "text_shards": ["texts/00000.jsonl", "texts/00001.jsonl"],
        "pair_shards": ["pairs/00000.jsonl"],
        "fixture": {"seed": seed, "note": "random fixture data, not training data"},
    }
    (out_dir / "manifest.json").write_text(
        json.dumps(manifest, indent=2) + "\n", encoding="utf-8"
    )
    return out_dir


def main() -> None:
    ap = argparse.ArgumentParser(
        description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter
    )
    ap.add_argument("--out", type=Path, required=True)
    ap.add_argument("--queries-per-group", type=int, default=6)
    ap.add_argument("--negatives-per-query", type=int, default=4)
    ap.add_argument("--teacher-dim", type=int, default=24)
    ap.add_argument("--seed", type=int, default=0)
    args = ap.parse_args()
    write_fixture(
        args.out,
        args.queries_per_group,
        args.negatives_per_query,
        args.teacher_dim,
        args.seed,
    )
    shards.ShardSet(args.out)  # validates
    print(f"wrote fixture shards to {args.out}")


if __name__ == "__main__":
    main()
