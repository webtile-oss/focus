"""One test per loss term with values checked by hand on tiny tensors, plus MRL truncation."""

from __future__ import annotations

import math

import pytest
import torch

from train3 import losses


def linear(weight: list[list[float]]) -> torch.nn.Linear:
    w = torch.tensor(weight)
    lin = torch.nn.Linear(w.shape[1], w.shape[0], bias=False)
    with torch.no_grad():
        lin.weight.copy_(w)
    return lin


def test_truncate_normalize_takes_prefix_and_renormalises():
    x = torch.tensor([[3.0, 4.0, 12.0]])
    out = losses.truncate_normalize(x, 2)
    assert torch.allclose(out, torch.tensor([[0.6, 0.8]]))
    full = losses.truncate_normalize(x, 3)
    assert torch.allclose(full, torch.tensor([[3.0, 4.0, 12.0]]) / 13.0)
    assert torch.allclose(full.norm(dim=-1), torch.ones(1))


def test_teacher_embedding_loss_projects_each_mrl_level_with_its_own_head():
    # s = [3, 4, 0, 5]. Level 2: normalize([3, 4]) = [0.6, 0.8], identity head, teacher [1, 0]:
    # cos 0.6, loss 0.4. Level 4: normalize(s) = s / sqrt(50); the head keeps components 3 and 4,
    # giving [0, 5] / sqrt(50), orthogonal to the teacher: loss 1. Mean over levels: 0.7.
    s = torch.tensor([[3.0, 4.0, 0.0, 5.0]])
    t = torch.tensor([[1.0, 0.0]])
    heads = {2: linear([[1, 0], [0, 1]]), 4: linear([[0, 0, 1, 0], [0, 0, 0, 1]])}
    loss = losses.teacher_embedding_loss(s, t, heads, [4, 2])
    assert float(loss.detach()) == pytest.approx(0.7, abs=1e-6)


def test_self_embedding_loss_compares_renormalised_prefixes_without_head():
    # Level 4: cos([1,0,1,0], [1,0,0,1]) = 1/2, loss 0.5. Level 2: [1,0] vs [1,0], loss 0. Mean 0.25.
    s = torch.tensor([[1.0, 0.0, 1.0, 0.0]])
    b = torch.tensor([[1.0, 0.0, 0.0, 1.0]])
    assert float(losses.self_embedding_loss(s, b, [4, 2])) == pytest.approx(
        0.25, abs=1e-6
    )


def test_score_kl_matches_hand_value_and_ignores_masked_candidates():
    # Student uniform over two candidates; teacher softmax([ln 3, 0]) = [0.75, 0.25].
    # KL = 0.75 ln(0.75 / 0.5) + 0.25 ln(0.25 / 0.5). The third candidate is masked out.
    expected = 0.75 * math.log(1.5) + 0.25 * math.log(0.5)
    student = torch.tensor([[0.0, 0.0, 9.0]])
    teacher = torch.tensor([[math.log(3.0), 0.0, -9.0]])
    mask = torch.tensor([[True, True, False]])
    assert float(losses.score_kl(student, teacher, mask, 1.0, 1.0)) == pytest.approx(
        expected, abs=1e-6
    )
    # Temperatures divide the scores: teacher scores doubled with teacher temperature 2 give the same KL.
    assert float(
        losses.score_kl(student, 2 * teacher, mask, 1.0, 2.0)
    ) == pytest.approx(expected, abs=1e-6)
    assert float(losses.score_kl(teacher, teacher, mask, 1.0, 1.0)) == pytest.approx(
        0.0, abs=1e-7
    )


def test_info_nce_matches_hand_value_and_masks_other_positives():
    # logits [1, 0] at tau 1: loss = -log(e / (e + 1)) = log(1 + e^-1). The third column is another
    # positive of the same query and must not act as a negative.
    q = torch.tensor([[1.0, 0.0]])
    docs = torch.tensor([[1.0, 0.0], [0.0, 1.0], [1.0, 0.0]])
    posmask = torch.tensor([[True, False, True]])
    loss = losses.info_nce(q, docs, torch.tensor([0]), posmask, tau=1.0)
    assert float(loss) == pytest.approx(math.log(1 + math.exp(-1)), abs=1e-6)
    # tau 0.5 doubles the logits: log(1 + e^-2).
    loss_half = losses.info_nce(q, docs, torch.tensor([0]), posmask, tau=0.5)
    assert float(loss_half) == pytest.approx(math.log(1 + math.exp(-2)), abs=1e-6)


def test_spread_out_is_mean_squared_offdiagonal_dot_of_queries_plus_positives():
    # Queries: dots 0, 0.6, 0.8 -> squares 0, 0.36, 0.64; mean over the 6 ordered pairs i != j = 1/3.
    # Positives: two identical unit vectors -> mean of (1, 1) = 1. Total 4/3.
    q = torch.tensor([[1.0, 0.0], [0.0, 1.0], [0.6, 0.8]])
    p = torch.tensor([[1.0, 0.0], [1.0, 0.0]])
    assert float(losses.spread_out(q, p)) == pytest.approx(4.0 / 3.0, abs=1e-6)
    assert float(losses.spread_out(q[:1], p[:1])) == 0.0


def test_combined_loss_averages_each_term_over_mrl_levels():
    torch.manual_seed(0)
    q = torch.randn(3, 8)
    docs = torch.randn(6, 8)
    cand_cols = torch.tensor([[0, 1], [2, 3], [4, 5]])
    batch = {
        "cand_cols": cand_cols,
        "cand_mask": torch.ones(3, 2, dtype=torch.bool),
        "pos_col": cand_cols[:, 0],
        "posmask": torch.zeros(3, 6, dtype=torch.bool).scatter_(
            1, cand_cols[:, :1], True
        ),
    }
    dims = [8, 4]
    total, parts = losses.combined_loss(
        q, docs, batch, {"infonce": 2.0, "spread": 0.5}, dims, 0.05, 0.05, 0.05
    )
    nce = sum(
        losses.info_nce(losses.truncate_normalize(q, d), losses.truncate_normalize(docs, d), batch["pos_col"],
                        batch["posmask"], 0.05)
        for d in dims
    ) / 2  # fmt: skip
    spread = (
        sum(
            losses.spread_out(
                losses.truncate_normalize(q, d),
                losses.truncate_normalize(docs, d)[batch["pos_col"]],
            )
            for d in dims
        )
        / 2
    )
    assert parts["infonce"] == pytest.approx(float(nce), rel=1e-6)
    assert parts["spread"] == pytest.approx(float(spread), rel=1e-6)
    assert float(total) == pytest.approx(
        2.0 * float(nce) + 0.5 * float(spread), rel=1e-6
    )
    assert set(parts) == {"infonce", "spread"}
