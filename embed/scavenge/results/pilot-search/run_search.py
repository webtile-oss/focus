"""Run webtile-search once per question that has at least one positive (SearchBench pilot, step 4).

Command template (see command.txt):
  $LANE/bin/webtile-search search -standalone -json -max-results 50 "<title>" > $LANE/out/search/<question_id>.json

Pacing: 6 s sleep between consecutive webtile-search queries.
Failures go to $LANE/out/errors.jsonl with the command, exit code and last 40 lines of output; the run continues.
"""

import json
import os
import subprocess
import time

LANE = os.environ["LANE"]
OUT = os.path.join(LANE, "out")
BIN = os.path.join(LANE, "bin", "webtile-search")
SEARCH_DIR = os.path.join(OUT, "search")
STDERR_DIR = os.path.join(OUT, "search-stderr")
PACE_SECONDS = 6


def last_lines(text, n=40):
    lines = text.splitlines()
    return "\n".join(lines[-n:])


def log_error(record):
    with open(os.path.join(OUT, "errors.jsonl"), "a", encoding="utf-8") as f:
        f.write(json.dumps(record, ensure_ascii=False) + "\n")


def main():
    os.makedirs(SEARCH_DIR, exist_ok=True)
    os.makedirs(STDERR_DIR, exist_ok=True)
    with open(os.path.join(OUT, "questions.jsonl"), encoding="utf-8") as f:
        rows = [json.loads(line) for line in f]
    queue = [r for r in rows if r["n_positive"] >= 1]
    runs = []
    for index, row in enumerate(queue):
        if index > 0:
            time.sleep(PACE_SECONDS)
        qid = str(row["question_id"])
        argv = [BIN, "search", "-standalone", "-json", "-max-results", "50", row["title"]]
        stdout_path = os.path.join(SEARCH_DIR, f"{qid}.json")
        stderr_path = os.path.join(STDERR_DIR, f"{qid}.txt")
        start = time.monotonic()
        with open(stdout_path, "w", encoding="utf-8") as out_f, open(stderr_path, "w", encoding="utf-8") as err_f:
            proc = subprocess.run(argv, stdout=out_f, stderr=err_f, env=os.environ.copy(), check=False)
        wall_ms = round((time.monotonic() - start) * 1000)
        with open(stdout_path, encoding="utf-8") as f:
            stdout_text = f.read()
        with open(stderr_path, encoding="utf-8") as f:
            stderr_text = f.read()
        runs.append({"question_id": row["question_id"], "exit_code": proc.returncode, "wall_ms": wall_ms})
        print(f"{index + 1}/{len(queue)} qid={qid} exit={proc.returncode} wall_ms={wall_ms}", flush=True)
        if proc.returncode != 0:
            combined = (stdout_text + "\n" + stderr_text).strip("\n")
            log_error(
                {
                    "command": " ".join(["webtile-search", "search", "-standalone", "-json", "-max-results", "50", json.dumps(row["title"])]) + f" > search/{qid}.json",
                    "question_id": row["question_id"],
                    "exit_code": proc.returncode,
                    "last_40_lines": last_lines(combined),
                }
            )
    with open(os.path.join(OUT, "search-runs.jsonl"), "w", encoding="utf-8") as f:
        for run in runs:
            f.write(json.dumps(run) + "\n")
    print(f"done queries={len(queue)} failed={sum(1 for r in runs if r['exit_code'] != 0)}", flush=True)


if __name__ == "__main__":
    main()
