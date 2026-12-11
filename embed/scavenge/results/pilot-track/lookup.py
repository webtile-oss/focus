import json
import os
import subprocess
import sys

LANE = os.environ["LANE"]
OUT = os.path.join(LANE, "out")
BIN = os.path.join(LANE, "bin", "webtile-track")
REPOS = ["chi", "typer", "date-fns", "just"]
FULL = {"chi": "go-chi/chi", "typer": "fastapi/typer", "date-fns": "date-fns/date-fns", "just": "casey/just"}


def record_error(step, command, code, lines):
    with open(os.path.join(OUT, "errors.jsonl"), "a", encoding="utf-8") as fh:
        fh.write(json.dumps({"step": step, "command": command, "exit_code": code, "last_40_lines": lines[-40:]}) + "\n")


def lookup(name, query, step):
    args = [BIN, "lookup", "--standalone", "--workspace", os.path.join(LANE, "repos", name), "--query", query, "--limit", "3", "--json"]
    p = subprocess.run(args, capture_output=True, text=True)
    command = " ".join(["webtile-track", "lookup", "--standalone", "--workspace", f"$LANE/repos/{name}", "--query", repr(query), "--limit", "3", "--json"])
    status = None
    card_ids = []
    if p.returncode == 0:
        data = json.loads(p.stdout)
        status = data.get("status")
        card_ids = [c["card"]["id"] for c in data.get("cards") or []]
    else:
        record_error(step, command, p.returncode, (p.stdout + p.stderr).splitlines())
    return p.returncode, status, card_ids


def rank_of(card_id, returned):
    if card_id in returned:
        return returned.index(card_id) + 1
    return 0


def issue_query(title, sentence):
    if len(title.split()) < 5:
        return title + " " + sentence
    return title


def load_links(name):
    path = os.path.join(OUT, f"{name}-links.jsonl")
    rows = []
    with open(path, encoding="utf-8") as fh:
        for line in fh:
            line = line.strip()
            if line:
                rows.append(json.loads(line))
    return rows


def step7():
    for name in REPOS:
        out_rows = []
        for link in load_links(name):
            iq = issue_query(link["issue_title"], link["issue_first_sentence"])
            for kind, query in (("issue", iq), ("pr", link["pr_title"])):
                code, status, returned = lookup(name, query, "7 lookup")
                out_rows.append(
                    {
                        "card_id": link["card_id"],
                        "kind": kind,
                        "query": query,
                        "status": status,
                        "returned": returned,
                        "rank": rank_of(link["card_id"], returned),
                        "exit_code": code,
                    }
                )
        with open(os.path.join(OUT, f"{name}-lookups.jsonl"), "w", encoding="utf-8") as fh:
            for row in out_rows:
                fh.write(json.dumps(row, ensure_ascii=False) + "\n")
        print("step7", name, len(out_rows), flush=True)


def gh_list(full, bug):
    import time

    cmd = ["gh", "issue", "list", "-R", full, "--state", "open"]
    if bug:
        cmd += ["--label", "bug"]
    cmd += ["--limit", "50", "--json", "number,title"]
    time.sleep(0.3)
    env = dict(os.environ)
    tok = subprocess.run(
        ["env", "-u", "XDG_CONFIG_HOME", "-u", "XDG_DATA_HOME", "-u", "XDG_CACHE_HOME", "-u", "XDG_RUNTIME_DIR", "gh", "auth", "token"],
        capture_output=True,
        text=True,
    ).stdout.strip()
    env["GH_TOKEN"] = tok
    p = subprocess.run(cmd, capture_output=True, text=True, env=env)
    if p.returncode != 0:
        record_error("8a gh issue list", " ".join(cmd), p.returncode, (p.stdout + p.stderr).splitlines())
        return None
    return json.loads(p.stdout)


def step8():
    for name in REPOS:
        rows_out = []
        bug_rows = gh_list(FULL[name], bug=True)
        if bug_rows is not None and len(bug_rows) >= 10:
            source = "open-bug"
            issues = bug_rows
        else:
            source = "open-any"
            issues = gh_list(FULL[name], bug=False) or []
        with open(os.path.join(OUT, f"{name}-open-source.json"), "w", encoding="utf-8") as fh:
            json.dump({"source": source, "bug_rows": len(bug_rows) if bug_rows is not None else None, "rows_used": len(issues)}, fh, indent=2)
            fh.write("\n")
        for issue in issues:
            query = issue["title"]
            code, status, returned = lookup(name, query, "8a lookup")
            rows_out.append({"set": "open", "query": query, "status": status, "returned_count": len(returned), "exit_code": code})
        # (b) cross-repository: other repositories' link rows, first 50 per source repository, in file order
        for src in REPOS:
            if src == name:
                continue
            for link in load_links(src)[:50]:
                query = issue_query(link["issue_title"], link["issue_first_sentence"])
                code, status, returned = lookup(name, query, "8b lookup")
                rows_out.append({"set": f"cross:{src}", "query": query, "status": status, "returned_count": len(returned), "exit_code": code})
        with open(os.path.join(OUT, f"{name}-unseen.jsonl"), "w", encoding="utf-8") as fh:
            for row in rows_out:
                fh.write(json.dumps(row, ensure_ascii=False) + "\n")
        print("step8", name, source, len(rows_out), flush=True)


if __name__ == "__main__":
    which = sys.argv[1]
    if which == "7":
        step7()
    elif which == "8":
        step8()
