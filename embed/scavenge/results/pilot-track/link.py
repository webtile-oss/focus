import json
import os
import re
import subprocess
import sys
import time

LANE = os.environ["LANE"]
OUT = os.path.join(LANE, "out")
MAX_CARDS = 150

# (name, owner/name, repository directory under $LANE/repos)
REPOS = [
    ("chi", "go-chi/chi"),
    ("typer", "fastapi/typer"),
    ("date-fns", "date-fns/date-fns"),
    ("just", "casey/just"),
]


def gh_env():
    env = dict(os.environ)
    tok = subprocess.run(
        ["env", "-u", "XDG_CONFIG_HOME", "-u", "XDG_DATA_HOME", "-u", "XDG_CACHE_HOME", "-u", "XDG_RUNTIME_DIR", "gh", "auth", "token"],
        capture_output=True,
        text=True,
    ).stdout.strip()
    env["GH_TOKEN"] = tok
    return env


ENV = gh_env()


def record_error(step, command, code, lines):
    with open(os.path.join(LANE, "out", "errors.jsonl"), "a", encoding="utf-8") as fh:
        fh.write(json.dumps({"step": step, "command": command, "exit_code": code, "last_40_lines": lines[-40:]}) + "\n")


def gh(args, step):
    """Run gh with the 0.3 s spacing. On a rate limit, wait until the reset time gh reports, then retry once."""
    time.sleep(0.3)
    p = subprocess.run(["gh"] + args, capture_output=True, text=True, env=ENV)
    text = (p.stdout + p.stderr)
    if p.returncode != 0 and "rate limit" in text.lower():
        reset = subprocess.run(
            ["gh", "api", "rate_limit", "--jq", ".resources.core.reset"], capture_output=True, text=True, env=ENV
        ).stdout.strip()
        record_error(step, "gh " + " ".join(args), p.returncode, text.splitlines())
        if reset.isdigit():
            wait = int(reset) - int(time.time()) + 2
            if wait > 0:
                time.sleep(wait)
        time.sleep(0.3)
        p = subprocess.run(["gh"] + args, capture_output=True, text=True, env=ENV)
        text = (p.stdout + p.stderr)
    if p.returncode != 0:
        record_error(step, "gh " + " ".join(args), p.returncode, text.splitlines())
        return None
    return p.stdout


def first_sentence(body):
    body = body or ""
    cut = len(body)
    for marker in (". ", "\n"):
        idx = body.find(marker)
        if idx != -1 and idx < cut:
            cut = idx
    collapsed = " ".join(body[:cut].split())
    return collapsed[:200]


def commit_time(name, sha):
    p = subprocess.run(
        ["git", "-C", os.path.join(LANE, "repos", name), "show", "-s", "--format=%ct", sha],
        capture_output=True,
        text=True,
    )
    if p.returncode != 0:
        record_error("6 git show", f"git -C repos/{name} show -s --format=%ct {sha}", p.returncode, (p.stdout + p.stderr).splitlines())
        return None
    return int(p.stdout.strip())


def load_cards(name):
    rows = []
    with open(os.path.join(OUT, f"{name}-cards.jsonl"), encoding="utf-8") as fh:
        for line in fh:
            line = line.strip()
            if line:
                rows.append(json.loads(line))
    return rows


def main():
    counts = {}
    for name, full in REPOS:
        rows = load_cards(name)
        with_fix = []
        for row in rows:
            card = row["card"]
            sha = (card.get("provenance") or {}).get("fix_commit") or ""
            if sha.strip():
                with_fix.append((card["id"], sha.strip()))
        timed = []
        for card_id, sha in with_fix:
            ts = commit_time(name, sha)
            if ts is not None:
                timed.append((ts, card_id, sha))
        timed.sort(key=lambda t: -t[0])
        selected = timed[:MAX_CARDS]
        owner = full.split("/")[0]
        links = []
        with_pr = 0
        with_issue = 0
        for ts, card_id, sha in selected:
            pr_out = gh(["api", f"repos/{full}/commits/{sha}/pulls", "--jq", ".[0].number"], "6 gh api pulls")
            pr = (pr_out or "").strip()
            if not pr or pr == "null":
                continue
            with_pr += 1
            pr_view = gh(["pr", "view", pr, "-R", full, "--json", "number,title,closingIssuesReferences"], "6 gh pr view")
            if pr_view is None:
                continue
            pr_obj = json.loads(pr_view)
            closing = pr_obj.get("closingIssuesReferences") or []
            if not closing:
                continue
            issue_no = str(closing[0]["number"])
            issue_view = gh(["issue", "view", issue_no, "-R", full, "--json", "number,title,body,labels,createdAt"], "6 gh issue view")
            if issue_view is None:
                continue
            issue = json.loads(issue_view)
            with_issue += 1
            links.append(
                {
                    "card_id": card_id,
                    "fix_commit": sha,
                    "pr": pr_obj["number"],
                    "pr_title": pr_obj["title"],
                    "issue": issue["number"],
                    "issue_title": issue["title"],
                    "issue_first_sentence": first_sentence(issue.get("body")),
                    "labels": [label["name"] for label in issue.get("labels") or []],
                }
            )
        with open(os.path.join(OUT, f"{name}-links.jsonl"), "w", encoding="utf-8") as fh:
            for link in links:
                fh.write(json.dumps(link, ensure_ascii=False) + "\n")
        with open(os.path.join(OUT, f"{name}-link-counts.json"), "w", encoding="utf-8") as fh:
            json.dump({"cards_considered": len(selected), "cards_with_pr": with_pr, "cards_with_closing_issue": with_issue}, fh, indent=2)
            fh.write("\n")
        counts[name] = {"considered": len(selected), "with_pr": with_pr, "with_issue": with_issue, "cards_with_fix_commit": len(with_fix)}
        print(name, counts[name], flush=True)
    return 0


if __name__ == "__main__":
    sys.exit(main())
