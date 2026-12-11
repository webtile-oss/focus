"""Training shard format (webtile-train3-shards-v1), loader, validator and batch builder.

The format is documented in README.md ("Shard format"). In short, a data directory holds:

- manifest.json: families (routed teacher, score teacher, self-distillation flag), teachers
  (dimension, vector shards, score shards) and the text and pair shard lists;
- texts/*.jsonl: one text per line {"id", "text", "role", "family", "repo"};
- pairs/*.jsonl: one query per line {"query_id", "family", "group", "positive_ids", "negative_ids"};
- per teacher: vector shards (float16 .npy of shape (n, dim) plus an .ids.txt with one text id
  per row) and score shards ({"query_id", "candidate_ids", "scores"} per line).
"""

from __future__ import annotations

import json
from dataclasses import dataclass
from pathlib import Path
from typing import Any

import numpy as np

FORMAT = "webtile-train3-shards-v1"
ROLES = ("query", "document")


@dataclass(frozen=True)
class FamilySpec:
    teacher: str | None  # teacher whose vectors are the embedding-matching target
    score_teacher: str | None  # teacher whose score lists are the score-KL target
    self_distill: bool  # self-distillation from the frozen base applies to this family
    query_prompt: str | None  # student query prompt; None uses the config default


@dataclass(frozen=True)
class PairRecord:
    query_id: str
    family: str
    group: str
    positive_ids: tuple[str, ...]
    negative_ids: tuple[str, ...]


class TextStore:
    """Text records indexed by id; text bodies are read from disk on demand."""

    def __init__(self, paths: list[Path]) -> None:
        self.paths = paths
        self.index: dict[str, tuple[int, int]] = {}
        self.role: dict[str, str] = {}
        self._handles: list[Any] = []
        for si, path in enumerate(paths):
            with path.open("rb") as fh:
                offset = 0
                for line in fh:
                    if line.strip():
                        rec = json.loads(line)
                        tid = rec["id"]
                        if tid in self.index:
                            raise ValueError(f"duplicate text id {tid!r} in {path}")
                        if rec.get("role") not in ROLES:
                            raise ValueError(
                                f"text {tid!r}: role must be one of {ROLES}"
                            )
                        if not isinstance(rec.get("text"), str) or not isinstance(
                            rec.get("family"), str
                        ):
                            raise ValueError(
                                f"text {tid!r}: text and family must be strings"
                            )
                        self.index[tid] = (si, offset)
                        self.role[tid] = rec["role"]
                    offset += len(line)

    def get(self, ids: list[str]) -> list[str]:
        if not self._handles:
            self._handles = [p.open("rb") for p in self.paths]
        out = []
        for tid in ids:
            si, off = self.index[tid]
            fh = self._handles[si]
            fh.seek(off)
            out.append(json.loads(fh.readline())["text"])
        return out

    def close(self) -> None:
        for fh in self._handles:
            fh.close()
        self._handles = []


class TeacherVectors:
    """fp16 teacher vectors at the teacher's full dimension, keyed by text id."""

    def __init__(self, name: str, dim: int, shards: list[tuple[Path, Path]]) -> None:
        self.name = name
        self.dim = dim
        self.arrays: list[np.ndarray] = []
        self.index: dict[str, tuple[int, int]] = {}
        for ai, (ids_path, vec_path) in enumerate(shards):
            arr = np.load(vec_path, mmap_mode="r")
            if arr.dtype != np.float16 or arr.ndim != 2 or arr.shape[1] != dim:
                raise ValueError(
                    f"{vec_path}: expected float16 (n, {dim}), got {arr.dtype} {arr.shape}"
                )
            ids = [x for x in ids_path.read_text(encoding="utf-8").splitlines() if x]
            if len(ids) != arr.shape[0]:
                raise ValueError(
                    f"{ids_path}: {len(ids)} ids for {arr.shape[0]} vectors"
                )
            for row, tid in enumerate(ids):
                if tid in self.index:
                    raise ValueError(
                        f"teacher {name}: duplicate vector for text {tid!r}"
                    )
                self.index[tid] = (ai, row)
            self.arrays.append(arr)

    def get(self, ids: list[str]) -> np.ndarray:
        out = np.empty((len(ids), self.dim), dtype=np.float32)
        for i, tid in enumerate(ids):
            ai, row = self.index[tid]
            out[i] = self.arrays[ai][row]
        return out


class TeacherScores:
    """Teacher score lists: query id -> candidate id -> score."""

    def __init__(self, name: str, paths: list[Path]) -> None:
        self.name = name
        self.scores: dict[str, dict[str, float]] = {}
        for path in paths:
            with path.open(encoding="utf-8") as fh:
                for line in fh:
                    if not line.strip():
                        continue
                    rec = json.loads(line)
                    cands, vals = rec["candidate_ids"], rec["scores"]
                    if len(cands) != len(vals):
                        raise ValueError(
                            f"{path}: query {rec['query_id']!r} has {len(cands)} ids, {len(vals)} scores"
                        )
                    self.scores.setdefault(rec["query_id"], {}).update(
                        zip(cands, map(float, vals), strict=True)
                    )


class ShardSet:
    def __init__(self, data_dir: Path) -> None:
        self.data_dir = data_dir
        manifest = json.loads((data_dir / "manifest.json").read_text(encoding="utf-8"))
        if manifest.get("format") != FORMAT:
            raise ValueError(f"{data_dir}/manifest.json: format must be {FORMAT!r}")
        self.manifest = manifest
        self.families = {
            name: FamilySpec(
                teacher=spec.get("teacher"),
                score_teacher=spec.get("score_teacher"),
                self_distill=bool(spec.get("self_distill", False)),
                query_prompt=spec.get("query_prompt"),
            )
            for name, spec in manifest["families"].items()
        }
        self.teacher_dims: dict[str, int] = {}
        self.vectors: dict[str, TeacherVectors] = {}
        self.scores: dict[str, TeacherScores] = {}
        for name, spec in manifest["teachers"].items():
            self.teacher_dims[name] = int(spec["dim"])
            vshards = [
                (data_dir / s["ids"], data_dir / s["vectors"])
                for s in spec.get("vector_shards", [])
            ]
            if vshards:
                self.vectors[name] = TeacherVectors(name, int(spec["dim"]), vshards)
            sshards = [data_dir / s for s in spec.get("score_shards", [])]
            if sshards:
                self.scores[name] = TeacherScores(name, sshards)
        self.texts = TextStore([data_dir / p for p in manifest["text_shards"]])
        self.pairs: list[PairRecord] = []
        for p in manifest["pair_shards"]:
            with (data_dir / p).open(encoding="utf-8") as fh:
                for line in fh:
                    if line.strip():
                        r = json.loads(line)
                        self.pairs.append(
                            PairRecord(
                                query_id=r["query_id"],
                                family=r["family"],
                                group=r["group"],
                                positive_ids=tuple(r["positive_ids"]),
                                negative_ids=tuple(r["negative_ids"]),
                            )
                        )
        self.validate()

    def validate(self) -> None:
        """Every reference resolves: texts exist with the right role, routed teachers have a
        vector for every query and candidate, score teachers have a score for every candidate,
        and every group belongs to one family."""
        problems: list[str] = []
        group_family: dict[str, str] = {}
        for fam, spec in self.families.items():
            if spec.teacher is not None and spec.teacher not in self.vectors:
                problems.append(
                    f"family {fam}: teacher {spec.teacher!r} has no vector shards"
                )
            if spec.score_teacher is not None and spec.score_teacher not in self.scores:
                problems.append(
                    f"family {fam}: score_teacher {spec.score_teacher!r} has no score shards"
                )
        for rec in self.pairs:
            if len(problems) > 20:
                break
            spec = self.families.get(rec.family)
            if spec is None:
                problems.append(f"query {rec.query_id}: unknown family {rec.family!r}")
                continue
            if group_family.setdefault(rec.group, rec.family) != rec.family:
                problems.append(
                    f"group {rec.group!r} spans families {group_family[rec.group]!r} and {rec.family!r}"
                )
            if not rec.positive_ids:
                problems.append(f"query {rec.query_id}: no positive")
            if self.texts.role.get(rec.query_id) != "query":
                problems.append(
                    f"query {rec.query_id}: missing or not role=query in texts"
                )
            cands = rec.positive_ids + rec.negative_ids
            for cid in cands:
                if self.texts.role.get(cid) != "document":
                    problems.append(
                        f"query {rec.query_id}: candidate {cid} missing or not role=document"
                    )
            if spec.teacher is not None and spec.teacher in self.vectors:
                index = self.vectors[spec.teacher].index
                missing = [t for t in (rec.query_id, *cands) if t not in index]
                if missing:
                    problems.append(
                        f"query {rec.query_id}: no {spec.teacher} vector for {missing[:3]}"
                    )
            if spec.score_teacher is not None and spec.score_teacher in self.scores:
                qs = self.scores[spec.score_teacher].scores.get(rec.query_id, {})
                missing = [c for c in cands if c not in qs]
                if missing:
                    problems.append(
                        f"query {rec.query_id}: no {spec.score_teacher} score for {missing[:3]}"
                    )
        if problems:
            raise ValueError(
                "invalid training shards:\n  " + "\n  ".join(problems[:20])
            )

    def groups(self) -> dict[str, list[int]]:
        out: dict[str, list[int]] = {}
        for i, rec in enumerate(self.pairs):
            out.setdefault(rec.group, []).append(i)
        return out


def epoch_batches(
    groups: dict[str, list[int]],
    batch_size: int,
    min_batch: int,
    seed: int,
    stage_index: int,
    epoch: int,
) -> list[list[int]]:
    """Batches of pair indices for one epoch. Each batch comes from one group (a task family, or
    one repository for FocusBench data). The order depends only on (seed, stage, epoch), so a
    resumed run rebuilds the same list and skips to its saved position. A group's last partial
    batch is kept when it has at least `min_batch` queries."""
    rng = np.random.default_rng([seed, stage_index, epoch])
    batches: list[list[int]] = []
    for g in sorted(groups):
        perm = rng.permutation(np.asarray(groups[g], dtype=np.int64)).tolist()
        for s in range(0, len(perm), batch_size):
            chunk = perm[s : s + batch_size]
            if len(chunk) >= min_batch:
                batches.append(chunk)
    order = rng.permutation(len(batches)).tolist()
    return [batches[i] for i in order]


def build_batch(
    shards: ShardSet,
    rows: list[int],
    rng: np.random.Generator,
    negatives_per_query: int,
) -> dict[str, Any]:
    """Arrays for one batch: one sampled positive and up to `negatives_per_query` sampled hard
    negatives per query, documents de-duplicated into columns, teacher targets when routed."""
    recs = [shards.pairs[r] for r in rows]
    family = recs[0].family
    if any(r.family != family for r in recs):
        raise ValueError("a batch must come from one family")
    spec = shards.families[family]
    k = 1 + negatives_per_query
    doc_col: dict[str, int] = {}
    doc_ids: list[str] = []

    def col(tid: str) -> int:
        if tid not in doc_col:
            doc_col[tid] = len(doc_ids)
            doc_ids.append(tid)
        return doc_col[tid]

    cand_ids: list[list[str]] = []
    for rec in recs:
        pos = rec.positive_ids[int(rng.integers(len(rec.positive_ids)))]
        n_neg = min(negatives_per_query, len(rec.negative_ids))
        picks = (
            rng.choice(len(rec.negative_ids), size=n_neg, replace=False)
            if n_neg
            else []
        )
        cand_ids.append([pos] + [rec.negative_ids[int(i)] for i in picks])

    b = len(recs)
    cand_cols = np.zeros((b, k), dtype=np.int64)
    cand_mask = np.zeros((b, k), dtype=bool)
    for i, cands in enumerate(cand_ids):
        for j, cid in enumerate(cands):
            cand_cols[i, j] = col(cid)
            cand_mask[i, j] = True
    posmask = np.zeros((b, len(doc_ids)), dtype=bool)
    for i, rec in enumerate(recs):
        for pid in rec.positive_ids:
            if pid in doc_col:
                posmask[i, doc_col[pid]] = True

    query_ids = [r.query_id for r in recs]
    out: dict[str, Any] = {
        "family": family,
        "query_ids": query_ids,
        "doc_ids": doc_ids,
        "cand_cols": cand_cols,
        "cand_mask": cand_mask,
        "pos_col": cand_cols[:, 0].copy(),
        "posmask": posmask,
        "teacher": spec.teacher,
        "score_teacher": spec.score_teacher,
        "self_distill": spec.self_distill,
        "teacher_q": None,
        "teacher_docs": None,
        "teacher_scores": None,
    }
    if spec.teacher is not None:
        tv = shards.vectors[spec.teacher]
        out["teacher_q"] = tv.get(query_ids)
        out["teacher_docs"] = tv.get(doc_ids)
    if spec.score_teacher is not None:
        ts = shards.scores[spec.score_teacher].scores
        scores = np.zeros((b, k), dtype=np.float32)
        for i, (qid, cands) in enumerate(zip(query_ids, cand_ids, strict=True)):
            for j, cid in enumerate(cands):
                scores[i, j] = ts[qid][cid]
        out["teacher_scores"] = scores
    return out
