"""Parity comparison between the Go GoMLX vectors and the onnxruntime reference.

Reads the dump files from $LANE/out and writes $RES/parity.json.
"""

import json
import os

import numpy as np

HOME = os.path.expanduser("~")
LANE = os.path.join(HOME, ".local/state/pi/tmp/scavenge/laneM")
OUT = os.path.join(LANE, "out")
RES = os.path.join(HOME, "Documents/GitHub/worktrees/focus/scavenge/embed/scavenge/results")
MODELS = ["granite-small-r2", "ettin-32m", "ettin-32m-body"]
# reranker: no vector dump, reference or parity
NOT_EMBEDDING = {"ettin-32m-body": "reranker model, not an embedding model: vector dumps, reference.py and parity skipped"}


def load(path):
    if not os.path.exists(path):
        return None, f"file missing: {path}"
    with open(path, encoding="utf-8") as f:
        data = json.load(f)
    if "error" in data:
        return None, f"run error: {data['error']}"
    return data, None


def cosines(a_vectors, b_vectors):
    sims = []
    for a, b in zip(a_vectors, b_vectors):
        a = np.asarray(a, dtype=np.float64)
        b = np.asarray(b, dtype=np.float64)
        sims.append(float(a @ b / (np.linalg.norm(a) * np.linalg.norm(b))))
    return sims


def summary(sims):
    return {"per_text": sims, "min": min(sims), "mean": float(np.mean(sims))}


def dims(vectors):
    return sorted({len(v) for v in vectors})


def compare_model(model):
    if model in NOT_EMBEDDING:
        reason = NOT_EMBEDDING[model]
        return {
            "go_fp32_vs_ref_fp32": None,
            "go_fp32_vs_ref_fp32_reason": reason,
            "go_int8_vs_go_fp32": None,
            "go_int8_vs_go_fp32_reason": reason,
            "dims": None,
        }
    go32, go32_reason = load(os.path.join(OUT, f"vectors-{model}-fp32.json"))
    go8, go8_reason = load(os.path.join(OUT, f"vectors-{model}-int8.json"))
    ref, ref_reason = load(os.path.join(OUT, f"ref-{model}.json"))
    entry = {}

    if go32 is None or ref is None:
        entry["go_fp32_vs_ref_fp32"] = None
        entry["go_fp32_vs_ref_fp32_reason"] = go32_reason or ref_reason
    elif go32["texts"] != ref["texts"]:
        entry["go_fp32_vs_ref_fp32"] = None
        entry["go_fp32_vs_ref_fp32_reason"] = "text lists differ between Go dump and reference"
    else:
        entry["go_fp32_vs_ref_fp32"] = summary(cosines(go32["vectors"], ref["vectors"]))

    if go8 is None or go32 is None:
        entry["go_int8_vs_go_fp32"] = None
        entry["go_int8_vs_go_fp32_reason"] = go8_reason or go32_reason
    elif go8["texts"] != go32["texts"]:
        entry["go_int8_vs_go_fp32"] = None
        entry["go_int8_vs_go_fp32_reason"] = "text lists differ between Go int8 and fp32 dumps"
    else:
        entry["go_int8_vs_go_fp32"] = summary(cosines(go8["vectors"], go32["vectors"]))

    entry["dims"] = {
        "go_fp32": dims(go32["vectors"]) if go32 else None,
        "go_int8": dims(go8["vectors"]) if go8 else None,
        "ref_fp32": dims(ref["vectors"]) if ref else None,
    }
    return entry


def main():
    result = {model: compare_model(model) for model in MODELS}
    os.makedirs(RES, exist_ok=True)
    with open(os.path.join(RES, "parity.json"), "w", encoding="utf-8") as f:
        json.dump(result, f, indent=2)
        f.write("\n")


if __name__ == "__main__":
    main()
