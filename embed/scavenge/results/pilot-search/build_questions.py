"""Build SearchBench pilot questions and linked positives from Stack Exchange dumps.

Reads q-<tag>.json (question search results) and answers-<k>.json (answer bodies)
from $LANE/out and writes questions.jsonl.
"""

import glob
import html
import json
import os
from html.parser import HTMLParser
from urllib.parse import urlsplit

LANE = os.environ["LANE"]
OUT = os.path.join(LANE, "out")
TAGS = ["go", "python", "typescript", "rust"]
POSITIVE_HOSTS = {
    "pkg.go.dev",
    "go.dev",
    "golang.org",
    "docs.python.org",
    "peps.python.org",
    "pypi.org",
    "typescriptlang.org",
    "developer.mozilla.org",
    "doc.rust-lang.org",
    "docs.rs",
    "crates.io",
    "github.com",
    "npmjs.com",
    "nodejs.org",
}


class HrefCollector(HTMLParser):
    def __init__(self):
        super().__init__(convert_charrefs=True)
        self.hrefs = []

    def handle_starttag(self, tag, attrs):
        if tag != "a":
            return
        for name, value in attrs:
            if name == "href" and value:
                self.hrefs.append(value)


def canonical(url):
    parts = urlsplit(url.strip())
    host = parts.hostname or ""
    if host.startswith("www."):
        host = host[len("www."):]
    path = parts.path
    if path.endswith("/"):
        path = path.rstrip("/")
    return {"url": f"https://{host}{path}" if host else "", "host": host}


def load_answers():
    bodies = {}
    for path in sorted(glob.glob(os.path.join(OUT, "answers-*.json"))):
        with open(path, encoding="utf-8") as f:
            data = json.load(f)
        for item in data.get("items", []):
            bodies[item["answer_id"]] = item["body"]
    return bodies


def main():
    bodies = load_answers()
    rows = []
    for tag in TAGS:
        with open(os.path.join(OUT, f"q-{tag}.json"), encoding="utf-8") as f:
            data = json.load(f)
        for item in data.get("items", []):
            body = bodies.get(item["accepted_answer_id"], "")
            collector = HrefCollector()
            collector.feed(body)
            positives = []
            all_hosts = []
            for href in collector.hrefs:
                c = canonical(href)
                if c["host"] and c["host"] not in all_hosts:
                    all_hosts.append(c["host"])
                if c["host"] in POSITIVE_HOSTS and c["url"] not in positives:
                    positives.append(c["url"])
            rows.append(
                {
                    "question_id": item["question_id"],
                    "tag": tag,
                    "title": html.unescape(item["title"]),
                    "link": item["link"],
                    "score": item["score"],
                    "positives": positives,
                    "n_positive": len(positives),
                    "all_link_hosts": all_hosts,
                }
            )
    with open(os.path.join(OUT, "questions.jsonl"), "w", encoding="utf-8") as f:
        for row in rows:
            f.write(json.dumps(row, ensure_ascii=False) + "\n")
    print(f"questions={len(rows)} with_positive={sum(1 for r in rows if r['n_positive'] >= 1)}")


if __name__ == "__main__":
    main()
