"""Loss terms of the run-3 trainer (PLAN-RUN3.md section 5). All functions work on fp32 tensors.

MRL: every term is evaluated on the first d dimensions for each d in `dims`, re-normalised, and
averaged over the levels with equal weight.
"""

from __future__ import annotations

from collections.abc import Mapping
from typing import Any

import torch
import torch.nn.functional as F

MASK_FILL = -1e9


def truncate_normalize(x: torch.Tensor, d: int) -> torch.Tensor:
    """First d values of each vector, re-normalised to unit length."""
    return F.normalize(x[..., :d].float(), p=2, dim=-1)


def cosine_distance(a: torch.Tensor, b: torch.Tensor) -> torch.Tensor:
    """Mean over rows of 1 - cos(a, b)."""
    return (1.0 - F.cosine_similarity(a.float(), b.float(), dim=-1)).mean()


def teacher_embedding_loss(
    student: torch.Tensor,
    teacher: torch.Tensor,
    heads: Mapping[int, torch.nn.Module],
    dims: list[int],
) -> torch.Tensor:
    """Mean over d of 1 - cos(W_{t,d} normalize(s[:d]), t). The student is projected up into the
    teacher's space (heads[d]: d -> teacher dim); the teacher vector is never projected down."""
    total = student.new_zeros((), dtype=torch.float32)
    for d in dims:
        total = total + cosine_distance(
            heads[d](truncate_normalize(student, d)), teacher
        )
    return total / len(dims)


def self_embedding_loss(
    student: torch.Tensor, base: torch.Tensor, dims: list[int]
) -> torch.Tensor:
    """Mean over d of 1 - cos(normalize(s[:d]), normalize(b[:d])) against the frozen base, no head."""
    total = student.new_zeros((), dtype=torch.float32)
    for d in dims:
        total = total + cosine_distance(
            truncate_normalize(student, d), truncate_normalize(base, d)
        )
    return total / len(dims)


def candidate_scores(
    q: torch.Tensor, docs: torch.Tensor, cand_cols: torch.Tensor
) -> torch.Tensor:
    """Cosine scores (B, K) of each query against its candidate columns; inputs are unit vectors."""
    return torch.einsum("bh,bkh->bk", q, docs[cand_cols])


def score_kl(
    student_scores: torch.Tensor,
    target_scores: torch.Tensor,
    mask: torch.Tensor,
    student_temperature: float,
    target_temperature: float,
) -> torch.Tensor:
    """Mean over queries of KL(p_target || p_student), each a softmax over the valid candidates
    (mask True) of score / temperature."""
    log_s = F.log_softmax(
        (student_scores / student_temperature).masked_fill(~mask, MASK_FILL), dim=-1
    )
    log_t = F.log_softmax(
        (target_scores.float() / target_temperature).masked_fill(~mask, MASK_FILL),
        dim=-1,
    )
    per = torch.where(mask, log_t.exp() * (log_t - log_s), torch.zeros_like(log_s))
    return per.sum(dim=-1).mean()


def info_nce(
    q: torch.Tensor,
    docs: torch.Tensor,
    pos_col: torch.Tensor,
    posmask: torch.Tensor,
    tau: float,
) -> torch.Tensor:
    """InfoNCE of each query against every document column in the batch (its hard negatives plus
    in-batch negatives). Columns that are other positives of the same query are masked out."""
    logits = (q @ docs.T) / tau
    rows = torch.arange(q.size(0), device=q.device)
    other_pos = posmask.clone()
    other_pos[rows, pos_col] = False
    logits = logits.masked_fill(other_pos, MASK_FILL)
    return F.cross_entropy(logits, pos_col)


def _mean_sq_offdiag(x: torch.Tensor) -> torch.Tensor:
    n = x.size(0)
    if n < 2:
        return x.new_zeros(())
    gram = x @ x.T
    off = ~torch.eye(n, dtype=torch.bool, device=x.device)
    return (gram[off] ** 2).mean()


def spread_out(q: torch.Tensor, p: torch.Tensor) -> torch.Tensor:
    """L_S = mean_{i!=j}(q_i.q_j)^2 + mean_{i!=j}(p_i.p_j)^2 over the batch's queries and positives."""
    return _mean_sq_offdiag(q) + _mean_sq_offdiag(p)


def combined_loss(
    q: torch.Tensor,
    docs: torch.Tensor,
    batch: dict[str, Any],
    weights: dict[str, float],
    dims: list[int],
    tau: float,
    kl_student_temperature: float,
    kl_teacher_temperature: float,
    heads: Mapping[int, torch.nn.Module] | None = None,
    base_q: torch.Tensor | None = None,
    base_docs: torch.Tensor | None = None,
) -> tuple[torch.Tensor, dict[str, float]]:
    """Weighted sum of the active terms for one batch.

    q (B, H) and docs (D, H) are raw pooled student embeddings. `batch` carries cand_cols (B, K),
    cand_mask (B, K), pos_col (B,), posmask (B, D), and, when its family has them, teacher_q
    (B, T), teacher_docs (D, T) and teacher_scores (B, K). Terms whose inputs are absent (no
    routed teacher, or a family without self-distillation) contribute nothing.
    """
    parts: dict[str, torch.Tensor] = {}
    w = {k: v for k, v in weights.items() if v != 0.0}
    cand_cols, cand_mask = batch["cand_cols"], batch["cand_mask"]

    if w.get("teacher_embed") and batch.get("teacher_q") is not None:
        if heads is None:
            raise ValueError("teacher_embed needs the teacher heads")
        parts["teacher_embed"] = 0.5 * (
            teacher_embedding_loss(q, batch["teacher_q"], heads, dims)
            + teacher_embedding_loss(docs, batch["teacher_docs"], heads, dims)
        )
    if w.get("self_embed") and base_q is not None and base_docs is not None:
        parts["self_embed"] = 0.5 * (
            self_embedding_loss(q, base_q, dims)
            + self_embedding_loss(docs, base_docs, dims)
        )

    level_terms: dict[str, torch.Tensor] = {}
    for d in dims:
        qd = truncate_normalize(q, d)
        dd = truncate_normalize(docs, d)
        terms: dict[str, torch.Tensor] = {}
        if w.get("teacher_kl") or w.get("self_kl"):
            s_scores = candidate_scores(qd, dd, cand_cols)
            if w.get("teacher_kl") and batch.get("teacher_scores") is not None:
                terms["teacher_kl"] = score_kl(
                    s_scores,
                    batch["teacher_scores"],
                    cand_mask,
                    kl_student_temperature,
                    kl_teacher_temperature,
                )
            if w.get("self_kl") and base_q is not None and base_docs is not None:
                b_scores = candidate_scores(
                    truncate_normalize(base_q, d),
                    truncate_normalize(base_docs, d),
                    cand_cols,
                )
                terms["self_kl"] = score_kl(
                    s_scores,
                    b_scores,
                    cand_mask,
                    kl_student_temperature,
                    kl_student_temperature,
                )
        if w.get("infonce"):
            terms["infonce"] = info_nce(qd, dd, batch["pos_col"], batch["posmask"], tau)
        if w.get("spread"):
            terms["spread"] = spread_out(qd, dd[batch["pos_col"]])
        for k, v in terms.items():
            level_terms[k] = level_terms.get(
                k, q.new_zeros((), dtype=torch.float32)
            ) + v / len(dims)
    parts.update(level_terms)

    total = q.new_zeros((), dtype=torch.float32)
    for k, v in parts.items():
        total = total + w[k] * v
    return total, {k: float(v.detach()) for k, v in parts.items()}
