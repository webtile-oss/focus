import json
import os
import re

LANE = os.environ["LANE"]
OUT = os.path.join(LANE, "out")
REPOS = ["chi", "typer", "date-fns", "just"]


def read_jsonl(path):
    rows = []
    with open(path, encoding="utf-8") as fh:
        for line in fh:
            line = line.strip()
            if line:
                rows.append(json.loads(line))
    return rows


def share(part, whole):
    return (part / whole) if whole else None


def kind_metrics(rows):
    n = len(rows)
    rank_one = sum(1 for r in rows if r["rank"] == 1)
    rank_top3 = sum(1 for r in rows if 1 <= r["rank"] <= 3)
    reciprocal = [(1 / r["rank"]) if r["rank"] > 0 else 0.0 for r in rows]
    found = sum(1 for r in rows if r["status"] == "found")
    return {
        "rows": n,
        "recall_at_1": share(rank_one, n),
        "recall_at_3": share(rank_top3, n),
        "mrr": (sum(reciprocal) / n) if n else None,
        "found_rate": share(found, n),
    }


def silence(rows):
    n = len(rows)
    count = sum(1 for r in rows if r["status"] == "none" and r["returned_count"] == 0)
    return {"rows": n, "count": count, "share": share(count, n)}


def mine_metrics(name):
    wall = None
    with open(os.path.join(OUT, f"{name}-mine.time.txt"), encoding="utf-8") as fh:
        for line in fh:
            m = re.match(r"^real\s+([0-9.]+)\s*$", line.strip())
            if m:
                wall = float(m.group(1))
    with open(os.path.join(OUT, f"{name}-mine.json"), encoding="utf-8") as fh:
        response = json.load(fh)
    return wall, response


def main():
    per_repo = {}
    pooled_issue = []
    pooled_pr = []
    pooled_open = []
    pooled_cross = []
    pooled_links = 0
    for name in REPOS:
        lookups = read_jsonl(os.path.join(OUT, f"{name}-lookups.jsonl"))
        links = read_jsonl(os.path.join(OUT, f"{name}-links.jsonl"))
        unseen = read_jsonl(os.path.join(OUT, f"{name}-unseen.jsonl"))
        issue_rows = [r for r in lookups if r["kind"] == "issue"]
        pr_rows = [r for r in lookups if r["kind"] == "pr"]
        open_rows = [r for r in unseen if r["set"] == "open"]
        cross_rows = [r for r in unseen if r["set"].startswith("cross:")]
        wall, response = mine_metrics(name)
        per_repo[name] = {
            "n_links": len(links),
            "issue": kind_metrics(issue_rows),
            "pr": kind_metrics(pr_rows),
            "silence_open": silence(open_rows),
            "silence_cross": silence(cross_rows),
            "mine_wall_seconds": wall,
            "mine_response": response,
        }
        pooled_links += len(links)
        pooled_issue += issue_rows
        pooled_pr += pr_rows
        pooled_open += open_rows
        pooled_cross += cross_rows
    pooled = {
        "n_links": pooled_links,
        "issue": kind_metrics(pooled_issue),
        "pr": kind_metrics(pooled_pr),
        "silence_open": silence(pooled_open),
        "silence_cross": silence(pooled_cross),
    }
    with open(os.path.join(OUT, "metrics.json"), "w", encoding="utf-8") as fh:
        json.dump({"repositories": per_repo, "pooled": pooled}, fh, indent=2, ensure_ascii=False)
        fh.write("\n")


if __name__ == "__main__":
    main()
