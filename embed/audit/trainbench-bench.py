"""Throughput probe used on 2026-12-09 for the numbers in trainbench-results.jsonl.

Measures teacher inference (texts/s) and student contrastive training steps
(pairs/s) on the local GPU. Inputs are chunks of Go files from a local
checkout, padded to a fixed length. Evidence artifact only, not a pipeline.
"""

import json
import time
from pathlib import Path

import torch
import torch.nn.functional as F
from transformers import AutoModel, AutoTokenizer

DEV = "cuda"
SRC = Path.home() / "Documents" / "GitHub" / "webtile-scrape"
TEACHERS = ["codefuse-ai/F2LLM-v2-330M", "codefuse-ai/F2LLM-v2-0.6B"]
STUDENTS = [
    "jhu-clsp/ettin-encoder-17m",
    "jhu-clsp/ettin-encoder-32m",
    "jhu-clsp/ettin-encoder-68m",
]


def load_texts(limit_files=400, limit_texts=1024, chunk=1500):
    texts = []
    for path in sorted(SRC.rglob("*.go"))[:limit_files]:
        try:
            src = path.read_text(errors="ignore")
        except OSError:
            continue
        texts += [src[i : i + chunk] for i in range(0, min(len(src), 4 * chunk), chunk)]
    return texts[:limit_texts]


def encode(tok, batch, seq):
    return tok(
        batch,
        max_length=seq,
        truncation=True,
        padding="max_length",
        return_tensors="pt",
    ).to(DEV)


def bench_teacher(texts, name, seq, bs):
    tok = AutoTokenizer.from_pretrained(name)
    model = AutoModel.from_pretrained(name, dtype=torch.float16, attn_implementation="sdpa")
    model = model.to(DEV).eval()
    torch.cuda.reset_peak_memory_stats()
    batches = [texts[i : i + bs] for i in range(0, len(texts), bs)]
    with torch.inference_mode():
        for batch in batches[:2]:
            model(**encode(tok, batch, seq))
        torch.cuda.synchronize()
        start = time.time()
        done = 0
        for batch in batches[2:12]:
            model(**encode(tok, batch, seq))
            done += len(batch)
        torch.cuda.synchronize()
        elapsed = time.time() - start
    peak = torch.cuda.max_memory_allocated() / 2**30
    print(json.dumps({"role": "teacher", "model": name, "seq": seq,
                      "texts_per_s": round(done / elapsed, 1), "peak_gib": round(peak, 2)}), flush=True)
    del model
    torch.cuda.empty_cache()


def train_step(model, opt, queries, docs, labels):
    with torch.autocast("cuda", dtype=torch.bfloat16):
        q = F.normalize(model(**queries).last_hidden_state.mean(1), dim=-1)
        d = F.normalize(model(**docs).last_hidden_state.mean(1), dim=-1)
        loss = F.cross_entropy(q @ d.T * 20, labels)
    loss.backward()
    opt.step()
    opt.zero_grad(set_to_none=True)


def bench_student(texts, name, seq, bs, steps=12):
    tok = AutoTokenizer.from_pretrained(name)
    model = AutoModel.from_pretrained(name, attn_implementation="sdpa").to(DEV).train()
    opt = torch.optim.AdamW(model.parameters(), lr=1e-5)
    queries = encode(tok, ["find the function that parses config"] * bs, 32)
    docs = encode(tok, (texts * 2)[:bs], seq)
    labels = torch.arange(bs, device=DEV)
    torch.cuda.reset_peak_memory_stats()
    for _ in range(2):
        train_step(model, opt, queries, docs, labels)
    torch.cuda.synchronize()
    start = time.time()
    for _ in range(steps):
        train_step(model, opt, queries, docs, labels)
    torch.cuda.synchronize()
    elapsed = time.time() - start
    peak = torch.cuda.max_memory_allocated() / 2**30
    print(json.dumps({"role": "student", "model": name, "seq": seq, "bs": bs,
                      "pairs_per_s": round(steps * bs / elapsed, 1), "peak_gib": round(peak, 2)}), flush=True)
    del model, opt
    torch.cuda.empty_cache()


def main():
    torch.backends.cuda.matmul.allow_tf32 = True
    texts = load_texts()
    print(json.dumps({"texts": len(texts)}), flush=True)
    for name in TEACHERS:
        bench_teacher(texts, name, 256, 16)
    for name in STUDENTS:
        bench_student(texts, name, 256, 32)


if __name__ == "__main__":
    main()
