import json
import math
import os

LANE = os.environ["LANE"]
OUT = os.path.join(LANE, "out")
REPOS = ["chi", "typer", "date-fns", "just"]

# Exact paths inside each exported JSONL row (rows are {"card", "anchors", "doc"}; the card is under "card").
SHARE_FIELDS = {
    "signature.error_pattern": ["card", "signature", "error_pattern"],
    "signature.diag_code": ["card", "signature", "diag_code"],
    "signature.symbols": ["card", "signature", "symbols"],
    "signature.files": ["card", "signature", "files"],
    "signature.category": ["card", "signature", "category"],
    "provenance.fix_commit": ["card", "provenance", "fix_commit"],
    "root_cause": ["card", "root_cause"],
    "dead_ends": ["card", "dead_ends"],
    "fix_pattern": ["card", "fix_pattern"],
    "verify.confirm": ["card", "verify", "confirm"],
}


def lookup(obj, path):
    cur = obj
    for key in path:
        if not isinstance(cur, dict) or key not in cur:
            return None
        cur = cur[key]
    return cur


def non_empty(value):
    if value is None:
        return False
    if isinstance(value, str):
        return value.strip() != ""
    if isinstance(value, list):
        return len(value) > 0
    return True


def percentile(sorted_values, p):
    # Linear interpolation between closest ranks (numpy default).
    if not sorted_values:
        return None
    k = (len(sorted_values) - 1) * p
    lo = math.floor(k)
    hi = math.ceil(k)
    if lo == hi:
        return float(sorted_values[lo])
    return sorted_values[lo] + (sorted_values[hi] - sorted_values[lo]) * (k - lo)


def text_of(card, path):
    value = lookup(card, path)
    return value if isinstance(value, str) else ""


def stats_for(name):
    path = os.path.join(OUT, f"{name}-cards.jsonl")
    rows = []
    with open(path, encoding="utf-8") as fh:
        for line in fh:
            line = line.strip()
            if line:
                rows.append(json.loads(line))
    total = len(rows)
    tier_counts = {}
    source_counts = {}
    nonempty_counts = {field: 0 for field in SHARE_FIELDS}
    key_present_counts = {field: 0 for field in SHARE_FIELDS}
    lengths = []
    for row in rows:
        card = row["card"]
        tier = lookup(card, ["tier"])
        source = lookup(card, ["source"])
        tier_counts[str(tier)] = tier_counts.get(str(tier), 0) + 1
        source_counts[str(source)] = source_counts.get(str(source), 0) + 1
        for field, field_path in SHARE_FIELDS.items():
            if lookup(row, field_path) is not None:
                key_present_counts[field] += 1
            if non_empty(lookup(row, field_path)):
                nonempty_counts[field] += 1
        combined = (
            text_of(card, ["title"])
            + text_of(card, ["signature", "error_pattern"])
            + text_of(card, ["root_cause"])
            + text_of(card, ["fix_pattern"])
        )
        lengths.append(len(combined))
    lengths.sort()
    shares = {}
    for field in SHARE_FIELDS:
        shares[field] = {
            "key_present": key_present_counts[field],
            "non_empty": nonempty_counts[field],
            "share": (nonempty_counts[field] / total) if total else None,
        }
    return {
        "total_cards": total,
        "counts_by_tier": tier_counts,
        "counts_by_source": source_counts,
        "non_empty_share": shares,
        "combined_length_chars": {
            "expression": "len(title + signature.error_pattern + root_cause + fix_pattern)",
            "p50": percentile(lengths, 0.5),
            "p90": percentile(lengths, 0.9),
            "percentile_method": "linear interpolation between closest ranks",
        },
    }


def main():
    result = {
        "field_paths": {field: ".".join(field_path) for field, field_path in SHARE_FIELDS.items()},
        "non_empty_rule": "string: strip() non-empty; list: at least one element; missing key: empty",
        "repositories": {name: stats_for(name) for name in REPOS},
    }
    with open(os.path.join(OUT, "card-stats.json"), "w", encoding="utf-8") as fh:
        json.dump(result, fh, indent=2, ensure_ascii=False)
        fh.write("\n")


if __name__ == "__main__":
    main()
