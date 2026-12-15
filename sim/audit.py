#!/usr/bin/env python3
"""
sim audit — LLM-audits verdict changes (diff.jsonl) and a sample of
agreements, producing LABELED data for the confusion matrix.

For each audited event the LLM sees the event content + both verdicts and
labels it:
  {"id":..., "label": "spam"|"ham"|"unclear",
   "new_policy_right": true|false|null,
   "comment": "..."}

This is the layer that makes "old wp was wrong" cases count FOR the new
policy instead of against it. The audit endpoint is the same
OpenAI-compatible LLM comp2 uses (configurable). LLM failures skip the
event (audited events stay in the queue file, rerun cheaply).

Usage:
  python3 audit.py --events events.jsonl --diff out/diff.jsonl \
      --agreement out/agreement.jsonl -o out/ --llm http://host:8085/v1 \
      --model Qwen3-VL-8B [--max 200] [--feed-dump]
"""

import argparse
import json
import os
import urllib.request

PROMPT = """You are auditing a nostr relay spam-policy migration. For each
event you get the note content and two policy verdicts: the OLD policy
and the NEW policy. Label the EVENT itself (not the policies):
- "spam": the event is spam, nsfw spam, flooding, bot output, or unwanted
  machine-generated content that a quality relay would not want to store.
- "ham": legitimate human content (opinions, chatter, news, greetings,
  even offensive speech are HAM; only spam/machines/floods are "spam").
- "unclear": cannot tell from the content.

Then say which policy was right given your label. Verdicts: "accept"
means stored, "shadowReject" means silently dropped (client told OK),
"reject" means client-visible refusal.

Respond ONLY with JSON:
{"label": "spam|ham|unclear", "new_policy_right": true|false|null, "comment": "<=<200 chars"}"""


def call_llm(base, model, user_msg, timeout=30.0):
    payload = json.dumps({
        "model": model,
        "messages": [
            {"role": "system", "content": PROMPT},
            {"role": "user", "content": user_msg},
        ],
        "response_format": {"type": "json_object"},
        "max_tokens": 300,
        "temperature": 0.0,
    }).encode()
    req = urllib.request.Request(base.rstrip("/") + "/chat/completions", data=payload,
                                  headers={"Content-Type": "application/json"})
    with urllib.request.urlopen(req, timeout=timeout) as resp:
        out = json.loads(resp.read().decode())
    return out["choices"][0]["message"]["content"]


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--events", required=True, help="event dump (raw jsonl or feed rows)")
    ap.add_argument("--diff")
    ap.add_argument("--agreement")
    ap.add_argument("-o", "--out", required=True)
    ap.add_argument("--llm", required=True)
    ap.add_argument("--model", default="Qwen3-VL-8B")
    ap.add_argument("--max", type=int, default=200, help="cap audited events")
    ap.add_argument("--feed-dump", action="store_true")
    args = ap.parse_args()

    evs = {}
    with open(args.events) as f:
        for line in f:
            line = line.strip()
            if not line:
                continue
            row = json.loads(line)
            ev = row["event"] if args.feed_dump else row
            evs[ev["id"]] = ev

    todo = []
    if args.diff:
        with open(args.diff) as f:
            for line in f:
                d = json.loads(line)
                todo.append(("diff", d["id"], d["base"], d["new"]))
    if args.agreement:
        with open(args.agreement) as f:
            for line in f:
                d = json.loads(line)
                todo.append(("agreement", d["id"], d["both"], d["both"]))
    todo = todo[: args.max]

    out_path = os.path.join(args.out, "audit.jsonl")
    done = 0
    with open(out_path, "w") as out:
        for kind, eid, base_v, new_v in todo:
            ev = evs.get(eid)
            if ev is None:
                continue
            user = (f"Event kind={ev.get('kind')} pubkey={ev.get('pubkey','')[:12]}..\n"
                    f"content: {(ev.get('content') or '')[:1000]}\n\n"
                    f"OLD policy verdict: {base_v}\nNEW policy verdict: {new_v}")
            try:
                content = call_llm(args.llm, args.model, user)
                verdict = json.loads(content)
            except Exception as e:
                print(f"LLM audit failed on {eid[:8]}: {e} (skipping, rerun to retry)")
                continue
            out.write(json.dumps({
                "kind": kind, "id": eid, "label": verdict.get("label"),
                "new_policy_right": verdict.get("new_policy_right"),
                "comment": verdict.get("comment", ""), "old": base_v, "new": new_v,
            }) + "\n")
            done += 1
    print(f"audited {done}/{len(todo)} events -> {out_path}")


if __name__ == "__main__":
    main()
