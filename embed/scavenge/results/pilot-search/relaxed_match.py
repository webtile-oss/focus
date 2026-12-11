"""Relaxed label matching for the SearchBench pilot (orchestrator analysis, standard library only).

Reads questions.jsonl and the raw search JSON files of lane S, and counts, per question with at least one positive,
whether the pool contains a candidate on the same host as a positive, a candidate whose path is a prefix of (or
extends) a positive's path on the same host, or a candidate in the same GitHub repository as a GitHub positive.

Usage: python3 relaxed_match.py <questions.jsonl> <search dir> > relaxed-match.json
"""

import collections
import json
import sys
from pathlib import Path
from urllib.parse import urlsplit


def canon(url):
    parts = urlsplit(url.strip())
    host = parts.netloc.lower()
    if host.startswith("www."):
        host = host[4:]
    return host, parts.path.rstrip("/")


def gh_repo(c):
    host, path = c
    seg = path.strip("/").split("/")
    if host == "github.com" and len(seg) >= 2:
        return host, "/".join(seg[:2]).lower()
    return None


def main():
    questions = [json.loads(line) for line in open(sys.argv[1])]
    search_dir = Path(sys.argv[2])
    counts = collections.Counter()
    pos_hosts = collections.Counter()
    cand_hosts = collections.Counter()
    for q in questions:
        if q["n_positive"] < 1:
            continue
        f = search_dir / f"{q['question_id']}.json"
        if not f.exists():
            counts["missing_result_file"] += 1
            continue
        results = json.loads(f.read_text()).get("results", [])
        P = [canon(p) for p in q["positives"]]
        C = [canon(r["url"]) for r in results]
        pos_hosts.update(h for h, _ in P)
        cand_hosts.update(h for h, _ in C)
        counts["questions"] += 1
        counts["exact"] += any(c in P for c in C)
        counts["same_host"] += any(c[0] == p[0] for c in C for p in P)
        counts["path_prefix"] += any(
            c[0] == p[0] and c[1] and p[1] and (c[1].startswith(p[1]) or p[1].startswith(c[1])) for c in C for p in P
        )
        counts["same_github_repo"] += any(gh_repo(c) is not None and gh_repo(c) == gh_repo(p) for c in C for p in P)
    json.dump(
        {
            "counts": dict(counts),
            "positive_hosts": pos_hosts.most_common(),
            "candidate_hosts_top20": cand_hosts.most_common(20),
        },
        sys.stdout,
        indent=2,
    )
    print()


if __name__ == "__main__":
    main()
