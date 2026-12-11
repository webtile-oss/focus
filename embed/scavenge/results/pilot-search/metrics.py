"""SearchBench pilot metrics (step 5): webtile-search results vs Stack Overflow linked positives.

Reads questions.jsonl and search/<question_id>.json from $LANE/out.
Writes per-query.jsonl and metrics.json.
"""

import json
import math
import os
from collections import Counter, defaultdict

from build_questions import canonical

LANE = os.environ["LANE"]
OUT = os.path.join(LANE, "out")


def percentile(values, p):
    if not values:
        return None
    ordered = sorted(values)
    if len(ordered) == 1:
        return ordered[0]
    position = (len(ordered) - 1) * p
    low = math.floor(position)
    high = math.ceil(position)
    return ordered[low] + (ordered[high] - ordered[low]) * (position - low)


def mean(values):
    if not values:
        return None
    return sum(values) / len(values)


def evaluate(question, search):
    qid = str(question["question_id"])
    positives = set(question["positives"])
    results = search.get("results") or []
    same_question_prefix = f"https://stackoverflow.com/questions/{qid}"

    pool = []
    for item in results:
        url = canonical(item.get("url") or "")["url"]
        if url.startswith(same_question_prefix):
            continue
        pool.append({"item": item, "url": url})

    relevance = [entry["url"] in positives for entry in pool]
    pool_size = len(pool)

    first_rel_rank = 0
    for index, is_relevant in enumerate(relevance, start=1):
        if is_relevant:
            first_rel_rank = index
            break

    dcg = 0.0
    for index, is_relevant in enumerate(relevance[:10], start=1):
        if is_relevant:
            dcg += 1 / math.log2(index + 1)
    idcg = sum(1 / math.log2(i + 1) for i in range(1, min(question["n_positive"], 10) + 1))
    ndcg_at_10 = dcg / idcg if idcg > 0 else 0.0

    mrr_at_10 = 1 / first_rel_rank if 1 <= first_rel_rank <= 10 else 0.0
    recall_pool = 1 if any(relevance) else 0

    lengths = []
    source_engines = Counter()
    for entry in pool:
        item = entry["item"]
        text = f"{item.get('title') or ''} {item.get('snippet') or ''}"
        lengths.append(len(text))
        engines_for_candidate = {source.get("engine") for source in item.get("sources") or []}
        for engine in engines_for_candidate:
            source_engines[engine] += 1

    engine_statuses = [
        {"engine": engine.get("engine"), "status": engine.get("status")}
        for engine in search.get("engines") or []
    ]

    return {
        "question_id": question["question_id"],
        "tag": question["tag"],
        "n_positive": question["n_positive"],
        "result_status": search.get("status"),
        "engine_statuses": engine_statuses,
        "pool_size": pool_size,
        "first_rel_rank": first_rel_rank,
        "ndcg_at_10": ndcg_at_10,
        "mrr_at_10": mrr_at_10,
        "recall_pool": recall_pool,
        "candidate_text_lengths": lengths,
        "candidates_per_engine": dict(source_engines),
    }


def aggregate(rows):
    if not rows:
        return {"queries": 0}
    result_status = Counter(row["result_status"] for row in rows)
    engine_status = defaultdict(Counter)
    per_engine_candidates = Counter()
    lengths = []
    for row in rows:
        for entry in row["engine_statuses"]:
            engine_status[entry["engine"]][entry["status"]] += 1
        for engine, count in row["candidates_per_engine"].items():
            per_engine_candidates[engine] += count
        lengths.extend(row["candidate_text_lengths"])
    pools = [row["pool_size"] for row in rows]
    return {
        "queries": len(rows),
        "mean_ndcg_at_10": mean([row["ndcg_at_10"] for row in rows]),
        "mean_mrr_at_10": mean([row["mrr_at_10"] for row in rows]),
        "mean_recall_pool": mean([row["recall_pool"] for row in rows]),
        "pool_size_p50": percentile(pools, 0.5),
        "pool_size_p90": percentile(pools, 0.9),
        "pool_size_max": max(pools),
        "candidate_text_length_p50": percentile(lengths, 0.5),
        "candidate_text_length_p90": percentile(lengths, 0.9),
        "result_status_counts": dict(result_status),
        "engine_status_counts": {engine: dict(counts) for engine, counts in sorted(engine_status.items(), key=lambda kv: str(kv[0]))},
        "candidates_per_engine": dict(per_engine_candidates),
    }


def main():
    questions = []
    with open(os.path.join(OUT, "questions.jsonl"), encoding="utf-8") as f:
        for line in f:
            row = json.loads(line)
            if row["n_positive"] >= 1:
                questions.append(row)

    rows = []
    for question in questions:
        path = os.path.join(OUT, "search", f"{question['question_id']}.json")
        with open(path, encoding="utf-8") as f:
            search = json.load(f)
        rows.append(evaluate(question, search))

    with open(os.path.join(OUT, "per-query.jsonl"), "w", encoding="utf-8") as f:
        for row in rows:
            f.write(json.dumps(row, ensure_ascii=False) + "\n")

    by_tag = defaultdict(list)
    for row in rows:
        by_tag[row["tag"]].append(row)

    metrics = {
        "fields": {
            "result_list": "results (list of result items, returned order)",
            "result_status": "status",
            "engine_status_list": "engines",
            "engine_status_fields": "engines[].engine, engines[].status",
            "candidate_url": "results[].url",
            "candidate_title": "results[].title",
            "candidate_snippet": "results[].snippet",
            "candidate_engines": "results[].sources[].engine (each candidate counted once per engine)",
            "pool": "results after removing candidates whose canonical URL starts with https://stackoverflow.com/questions/<question_id>",
            "rank_definition": "1-based position within the pool",
            "candidate_text_length": "len(title + ' ' + snippet) over pool candidates",
            "percentile_method": "linear interpolation over sorted values",
        },
        "overall": aggregate(rows),
        "per_tag": {tag: aggregate(by_tag[tag]) for tag in sorted(by_tag)},
    }
    with open(os.path.join(OUT, "metrics.json"), "w", encoding="utf-8") as f:
        json.dump(metrics, f, indent=2, ensure_ascii=False)
        f.write("\n")
    print(f"queries={len(rows)}")


if __name__ == "__main__":
    main()
