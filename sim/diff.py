#!/usr/bin/env python3
"""
sim diff + report — compares two verdict streams (e.g. legacy.jsonl vs
warden.jsonl) and produces:
  diff.jsonl        every event where the verdicts differ
  agreement.jsonl   sample of events where they agree (for LLM audit of
                    shared blind spots)
  report.md         verdict-transition matrix + reason breakdown

GROUND TRUTH POLICY (per design): the old policy's verdicts are a
COMPARISON BASELINE, not truth. The confusion matrix here is a
verdict-transition matrix; audit.py (LLM) is what turns transitions into
labeled FP/FN. Old-was-wrong cases are the whole point of the migration
and must not count against the new policy automatically.

Usage:
  python3 diff.py out/legacy.jsonl out/warden.jsonl -o out/ [--sample 500]
"""

import argparse
import collections
import json
import os
import random


def load(path):
    out = {}
    with open(path) as f:
        for line in f:
            r = json.loads(line)
            out[r["id"]] = r.get("action", "?")
    return out


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("base")
    ap.add_argument("new")
    ap.add_argument("-o", "--out", required=True)
    ap.add_argument("--sample", type=int, default=500)
    args = ap.parse_args()
    os.makedirs(args.out, exist_ok=True)

    base = load(args.base)
    new = load(args.new)
    ids = set(base) & set(new)

    transitions = collections.Counter()
    diffs = []
    agrees = []
    for eid in ids:
        b, n = base[eid], new[eid]
        transitions[(b, n)] += 1
        if b != n:
            diffs.append(eid)
        else:
            agrees.append(eid)

    with open(os.path.join(args.out, "diff.jsonl"), "w") as f:
        for eid in diffs:
            f.write(json.dumps({"id": eid, "base": base[eid], "new": new[eid]}) + "\n")

    rng = random.Random(42)
    sample = rng.sample(agrees, min(args.sample, len(agrees)))
    with open(os.path.join(args.out, "agreement.jsonl"), "w") as f:
        for eid in sample:
            f.write(json.dumps({"id": eid, "both": base[eid]}) + "\n")

    lines = ["# sim diff report", "",
             f"- events compared: {len(ids)}",
             f"- identical verdicts: {len(ids) - len(diffs)}",
             f"- changed verdicts: {len(diffs)}", "",
             "## verdict transitions (base -> new)", "",
             "| base | new | count |", "|---|---|---|"]
    for (b, n), c in transitions.most_common():
        lines.append(f"| {b} | {n} | {c} |")
    lines += ["", "## interpretation rules", "",
              "- `accept -> shadow/reject`: candidate FALSE POSITIVES in the new",
              "  policy OR old-policy misses (spam the old policy let through).",
              "  audit.py (LLM) decides which.",
              "- `shadow/reject -> accept`: candidate false NEGATIVES fixed by the",
              "  new policy OR over-blocking removed (e.g. the legacy",
              "  too_low_tru_for_tagging rejects when discern was down).",
              "- The transition matrix alone NEVER decides go/no-go; audit +",
              "  calibration docs do.", ""]
    with open(os.path.join(args.out, "report.md"), "w") as f:
        f.write("\n".join(lines))
    print(f"diff: {len(diffs)} changed / {len(ids)} compared; report.md written")
    print(f"agreement sample for audit: {len(sample)}")


if __name__ == "__main__":
    main()
