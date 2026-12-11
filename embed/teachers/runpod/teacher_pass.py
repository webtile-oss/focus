"""Run 3 teacher pass (Joxo T6, embed/PLAN-RUN3.md sections 3 and 8): papr vectors for every training text.

Reads text records in the train3 shard format (`texts/*.jsonl`: id, text, role, family, repo) and writes,
for every text whose family is routed to this teacher, its embedding as float16 at the teacher's full
dimension, in numbered shards (`vectors-NNNNN.npy` + `vectors-NNNNN.ids.txt`) with SHA-256 sums in
`progress.jsonl`. Shards are written atomically and skipped when already present with a matching sum, so
a restarted pod resumes. Score lists are not computed here: they are cosines of these vectors, computed
after download.

Query texts get the teacher's own instruction for their family ("Instruct: {instruction}\\nQuery:" followed
directly by the text, the template mteb 2.28.2 registers for papr); documents get no instruction. Texts
arrive already cut to the student's token limits (plan section 3), so the teacher sees what the student
trains on.

--parity N first embeds N texts with sentence-transformers in fp32 (the G1 reference path) and with vLLM
in the chosen dtype, and writes parity.json (cosine per text, and agreement of each query's top-1 among
the sample's documents). Run it on the dry run before the full pass.

Usage (on the pod; locally for the script test with papr-0.6b):
    python teacher_pass.py --data DIR --out DIR --model papr-ai/papr-embed-code-1-4b --revision SHA \\
        --instructions instructions.json [--families a,b] [--limit N] [--parity N]
"""

from __future__ import annotations

import argparse
import gc
import hashlib
import json
import os
import time
from pathlib import Path
from typing import Any

import numpy as np

TEMPLATE = "Instruct: {instruction}\nQuery:"


def sha256_file(path: Path) -> str:
    h = hashlib.sha256()
    with path.open("rb") as f:
        for chunk in iter(lambda: f.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def parse_json(raw: str, where: str) -> Any:
    """json.loads that names the file and line of malformed input instead of a bare traceback."""
    try:
        return json.loads(raw)
    except json.JSONDecodeError as exc:
        raise SystemExit(
            f"{where}: malformed JSON ({exc.msg} at column {exc.colno})"
        ) from exc


def load_texts(data: Path, families: set[str] | None) -> list[dict[str, Any]]:
    rows: list[dict[str, Any]] = []
    for shard in sorted((data / "texts").glob("*.jsonl")):
        with shard.open(encoding="utf-8") as f:
            for lineno, line in enumerate(f, 1):
                rec = parse_json(line, f"{shard}:{lineno}")
                if families is None or rec["family"] in families:
                    rows.append(rec)
    seen: set[str] = set()
    for rec in rows:
        if rec["id"] in seen:
            raise SystemExit(f"duplicate text id {rec['id']}")
        seen.add(rec["id"])
    return rows


def model_input(rec: dict[str, Any], instructions: dict[str, str]) -> str:
    if rec["role"] == "query":
        instruction = instructions.get(rec["family"])
        if not instruction:
            raise SystemExit(f"no teacher instruction for family {rec['family']!r}")
        return TEMPLATE.format(instruction=instruction) + rec["text"]
    return rec["text"]


def make_llm(args: argparse.Namespace) -> Any:
    from vllm import LLM  # pyright: ignore[reportMissingImports]  (installed in embed/.venv-vllm only)

    return LLM(
        model=args.model,
        revision=args.revision,
        tokenizer_revision=args.revision,
        runner="pooling",
        dtype=args.dtype,
        max_model_len=args.max_model_len,
        gpu_memory_utilization=args.gpu_mem,
        trust_remote_code=False,
        enforce_eager=args.eager,
        seed=0,
    )


def vllm_embed(llm: Any, inputs: list[str]) -> np.ndarray:
    outs = llm.embed(inputs, use_tqdm=False)
    vecs = np.asarray([o.outputs.embedding for o in outs], dtype=np.float32)
    norms = np.linalg.norm(vecs, axis=1, keepdims=True)
    return vecs / np.clip(norms, 1e-12, None)


def parity(
    args: argparse.Namespace, rows: list[dict[str, Any]], instructions: dict[str, str]
) -> None:
    import torch
    from sentence_transformers import SentenceTransformer

    sample = rows[: args.parity]
    inputs = [model_input(r, instructions) for r in sample]
    st = SentenceTransformer(
        args.model,
        revision=args.revision,
        device="cuda",
        model_kwargs={"torch_dtype": torch.float32},
    )
    st.max_seq_length = args.max_model_len
    ref = st.encode(
        inputs, batch_size=8, normalize_embeddings=True, convert_to_numpy=True
    )
    del st
    gc.collect()
    torch.cuda.empty_cache()
    llm = make_llm(args)
    got = vllm_embed(llm, inputs)
    cos = (ref * got).sum(axis=1)
    q = [i for i, r in enumerate(sample) if r["role"] == "query"]
    d = [i for i, r in enumerate(sample) if r["role"] == "document"]
    agree = None
    if q and d:
        top_ref = (ref[q] @ ref[d].T).argmax(axis=1)
        top_got = (got[q] @ got[d].T).argmax(axis=1)
        agree = float((top_ref == top_got).mean())
    report = {
        "n": len(sample),
        "dtype": args.dtype,
        "cos_min": float(cos.min()),
        "cos_mean": float(cos.mean()),
        "cos_p01": float(np.quantile(cos, 0.01)),
        "top1_agreement": agree,
        "n_queries": len(q),
        "n_documents": len(d),
    }
    (args.out / "parity.json").write_text(
        json.dumps(report, indent=1), encoding="utf-8"
    )
    print("PARITY " + json.dumps(report), flush=True)


def full_pass(
    args: argparse.Namespace, rows: list[dict[str, Any]], instructions: dict[str, str]
) -> None:
    progress_path = args.out / "progress.jsonl"
    done: dict[str, str] = {}
    if progress_path.exists():
        for lineno, line in enumerate(
            progress_path.read_text(encoding="utf-8").splitlines(), 1
        ):
            rec = parse_json(line, f"{progress_path}:{lineno}")
            done[rec["shard"]] = rec["sha256"]
    llm = None
    total = 0
    started = time.monotonic()
    for start in range(0, len(rows), args.shard_size):
        shard_rows = rows[start : start + args.shard_size]
        name = f"vectors-{start // args.shard_size:05d}"
        npy, ids_path = args.out / f"{name}.npy", args.out / f"{name}.ids.txt"
        if name in done and npy.exists() and sha256_file(npy) == done[name]:
            continue
        if llm is None:
            llm = make_llm(args)
        t0 = time.monotonic()
        vecs = vllm_embed(
            llm, [model_input(r, instructions) for r in shard_rows]
        ).astype(np.float16)
        tmp = args.out / f".{name}.tmp.npy"
        np.save(tmp, vecs)
        os.replace(tmp, npy)
        ids_path.write_text(
            "".join(r["id"] + "\n" for r in shard_rows), encoding="utf-8"
        )
        chars = sum(len(r["text"]) for r in shard_rows)
        rec = {
            "shard": name,
            "n": len(shard_rows),
            "dim": int(vecs.shape[1]),
            "sha256": sha256_file(npy),
            "ids_sha256": sha256_file(ids_path),
            "seconds": round(time.monotonic() - t0, 1),
            "chars": chars,
        }
        with progress_path.open("a", encoding="utf-8") as f:
            f.write(json.dumps(rec) + "\n")
        total += len(shard_rows)
        print("SHARD " + json.dumps(rec), flush=True)
    (args.out / "DONE").write_text(
        json.dumps(
            {
                "texts": len(rows),
                "new_this_run": total,
                "seconds": round(time.monotonic() - started),
            }
        ),
        encoding="utf-8",
    )


def main() -> None:
    ap = argparse.ArgumentParser(description=(__doc__ or "").split("\n")[0])
    ap.add_argument("--data", type=Path, required=True)
    ap.add_argument("--out", type=Path, required=True)
    ap.add_argument("--model", default="papr-ai/papr-embed-code-1-4b")
    ap.add_argument("--revision", required=True)
    ap.add_argument(
        "--instructions",
        type=Path,
        required=True,
        help="JSON: family -> query instruction",
    )
    ap.add_argument(
        "--families",
        help="comma-separated families to embed (default: every family in the file)",
    )
    ap.add_argument("--dtype", default="bfloat16", choices=["bfloat16", "float32"])
    ap.add_argument("--max-model-len", type=int, default=8192)
    ap.add_argument("--gpu-mem", type=float, default=0.90)
    ap.add_argument("--shard-size", type=int, default=50_000)
    ap.add_argument(
        "--limit", type=int, default=0, help="only the first N texts (dry run)"
    )
    ap.add_argument(
        "--parity",
        type=int,
        default=0,
        help="compare N texts against sentence-transformers fp32",
    )
    ap.add_argument(
        "--eager",
        action="store_true",
        help="disable CUDA graphs (faster start for small runs)",
    )
    args = ap.parse_args()

    raw = parse_json(
        args.instructions.read_text(encoding="utf-8"), str(args.instructions)
    )
    instructions = {k: v for k, v in raw.items() if not k.startswith("_")}
    families = set(args.families.split(",")) if args.families else set(instructions)
    rows = load_texts(args.data, families)
    if args.limit:
        rows = rows[: args.limit]
    args.out.mkdir(parents=True, exist_ok=True)
    print(f"TEXTS {len(rows)} families={sorted(families)}", flush=True)
    if args.parity:
        parity(args, rows, instructions)
    else:
        full_pass(args, rows, instructions)


if __name__ == "__main__":
    main()
