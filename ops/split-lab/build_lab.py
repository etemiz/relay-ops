#!/usr/bin/env python3
"""Build the private two-shard mux lab from an IP-free replay corpus.

Input corpus: one JSON object per line with op=event|req|count|close.
Event created_at values, IDs, and signatures are preserved for the corpus
events. A synthetic historical slice is moved out of the recent pool so the
historical shard is exercised without touching production DBs. The corpus is
not committed; output paths are operator-supplied.
"""
import argparse
import datetime
import json
import os
import random
import re
import sys
import time

DAY = 86400
DEFAULT_CAPTURE = "corpus.ndjson"


def capture_epoch(path):
    m = re.search(r"(\d{8}T\d{6})Z", path)
    if not m:
        return None
    dt = datetime.datetime.strptime(m.group(1), "%Y%m%dT%H%M%S")
    return int(dt.replace(tzinfo=datetime.timezone.utc).timestamp())


def hex64(v):
    return isinstance(v, str) and len(v) == 64 and all(c in "0123456789abcdef" for c in v)


def ephemeral(kind):
    return 20000 <= kind < 30000


def replaceable(kind):
    return kind in (0, 3) or 10000 <= kind < 20000 or 30000 <= kind < 40000


def query_refs(queries):
    ids = set()
    authors = set()
    kinds = set()
    for q in queries:
        for f in q["filters"]:
            for v in f.get("ids") or []:
                if isinstance(v, str):
                    ids.add(v)
            for v in f.get("authors") or []:
                if isinstance(v, str):
                    authors.add(v)
            for v in f.get("kinds") or []:
                if isinstance(v, int):
                    kinds.add(v)
    return ids, authors, kinds


def select_events(pool, limit, ids, authors, kinds, extra_ids):
    if limit <= 0 or limit >= len(pool):
        return list(pool)
    tier1 = []
    tier2 = []
    tier3 = []
    for e in pool:
        if e["id"] in ids or e["id"] in extra_ids or e["pubkey"] in authors:
            tier1.append(e)
        elif e["kind"] in kinds:
            tier2.append(e)
        else:
            tier3.append(e)
    out = tier1[:limit]
    if len(out) < limit:
        out.extend(tier2[: limit - len(out)])
    if len(out) < limit:
        out.extend(tier3[: limit - len(out)])
    return out


def addrs_of(e):
    out = []
    for tag in e.get("tags") or []:
        if isinstance(tag, list) and len(tag) > 1 and tag[0] == "a" and isinstance(tag[1], str):
            parts = tag[1].split(":", 2)
            if len(parts) == 3 and parts[0].isdigit() and hex64(parts[1]):
                out.append((int(parts[0]), parts[1], parts[2]))
    return out


def dtag_of(e):
    for tag in e.get("tags") or []:
        if isinstance(tag, list) and len(tag) > 1 and tag[0] == "d" and isinstance(tag[1], str):
            return tag[1]
    return ""


def tag_values(e):
    out = []
    for tag in e.get("tags") or []:
        if isinstance(tag, list) and len(tag) > 1 and isinstance(tag[0], str) and isinstance(tag[1], str):
            if tag[0] in ("e", "p", "a", "d", "t") and 0 < len(tag[1]) <= 256:
                out.append((tag[0], tag[1]))
    return out


def gen_queries(final, recent, hist, T, target_reqs, target_counts, seed):
    rnd = random.Random(seed)
    by_author = {}
    for e in final:
        by_author.setdefault(e["pubkey"], []).append(e)
    recent_authors = {e["pubkey"] for e in recent}
    hist_authors = {e["pubkey"] for e in hist}
    spanning = sorted(recent_authors & hist_authors)
    kinds = sorted({e["kind"] for e in final})
    reqs = []
    counts = []

    def add_req(filters):
        if len(reqs) < target_reqs:
            reqs.append({"kind": "REQ", "filters": filters})

    def add_count(filters):
        if len(counts) < target_counts:
            counts.append({"kind": "COUNT", "filters": filters})

    sample = list(final)
    rnd.shuffle(sample)
    for e in sample:
        if len(reqs) >= target_reqs:
            break
        add_req([{"ids": [e["id"]]}])
        add_req([{"authors": [e["pubkey"]], "kinds": [e["kind"]], "limit": 100}])
        add_req([{"authors": [e["pubkey"]], "limit": 100}])
        add_req([{"kinds": [e["kind"]], "since": e["created_at"] - 3600,
                  "until": e["created_at"] + 3600, "limit": 200}])
        add_req([{"authors": [e["pubkey"]], "limit": 0}])
        tags = tag_values(e)
        if tags:
            k, v = rnd.choice(tags)
            add_req([{"#" + k: [v], "limit": 100}])
        add_req([{"ids": [e["id"]]},
                 {"authors": [e["pubkey"]], "kinds": [e["kind"]], "limit": 50}])
        if len(counts) < target_counts:
            add_count([{"authors": [e["pubkey"]], "kinds": [e["kind"]]}])
            add_count([{"kinds": [e["kind"]], "since": e["created_at"] - 86400,
                        "until": e["created_at"] + 86400}])

    for a in spanning:
        add_req([{"authors": [a], "limit": 500}])
        add_req([{"authors": [a], "kinds": [1], "limit": 500}])

    for k in kinds:
        add_req([{"kinds": [k], "since": T - 3600, "until": T + 3600, "limit": 500}])
        add_req([{"kinds": [k], "until": T - 1, "limit": 500}])
        add_req([{"kinds": [k], "since": T, "limit": 500}])
        add_count([{"kinds": [k]}])

    return reqs[:target_reqs], counts[:target_counts]


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--capture", default=DEFAULT_CAPTURE)
    ap.add_argument("--out", required=True)
    ap.add_argument("--recent-events", type=int, default=0)
    ap.add_argument("--hist-events", type=int, default=0)
    ap.add_argument("--reqs", type=int, default=5000)
    ap.add_argument("--counts", type=int, default=500)
    ap.add_argument("--generated-reqs", type=int, default=4000)
    ap.add_argument("--generated-counts", type=int, default=400)
    ap.add_argument("--synthetic-hist", type=int, default=20000)
    ap.add_argument("--capture-time", type=int)
    ap.add_argument("--boundary", type=int)
    ap.add_argument("--recent-days", type=int, default=30)
    ap.add_argument("--seed", type=int, default=1)
    args = ap.parse_args()

    out = os.path.abspath(args.out)
    os.makedirs(out, exist_ok=True)

    cap = args.capture_time or capture_epoch(args.capture)
    if cap is None:
        print("cannot derive capture time; pass --capture-time or --boundary", file=sys.stderr)
        return 2
    T = args.boundary if args.boundary is not None else cap - args.recent_days * DAY

    events = {}
    reqs = []
    counts = []
    with open(args.capture, "r", encoding="utf-8", errors="replace") as f:
        for line in f:
            try:
                o = json.loads(line)
            except Exception:
                continue
            op = o.get("op")
            if op == "event":
                ev = o.get("event")
                if not isinstance(ev, dict) or not hex64(ev.get("id")) or not hex64(ev.get("pubkey")):
                    continue
                if not isinstance(ev.get("created_at"), int) or not isinstance(ev.get("kind"), int):
                    continue
                if ephemeral(ev["kind"]):
                    continue
                if len(json.dumps(ev, separators=(",", ":"), ensure_ascii=False)) > 60000:
                    continue
                tags = ev.get("tags")
                if isinstance(tags, list) and any(isinstance(t, list) and t and t[0] == "expiration" for t in tags):
                    ev = dict(ev)
                    ev["tags"] = [t for t in tags if not (isinstance(t, list) and t and t[0] == "expiration")]
                events[ev["id"]] = ev
            elif op == "req" and len(reqs) < args.reqs:
                filters = o.get("filters")
                if isinstance(filters, list) and filters and all(isinstance(x, dict) for x in filters):
                    reqs.append({"kind": "REQ", "filters": filters})
            elif op == "count" and len(counts) < args.counts:
                filters = o.get("filters")
                if isinstance(filters, list) and filters and all(isinstance(x, dict) for x in filters):
                    counts.append({"kind": "COUNT", "filters": filters})

    capture_queries = reqs + counts
    q_ids, q_authors, q_kinds = query_refs(capture_queries)
    by_id = dict(events)
    recent_pool = [e for e in events.values() if e["created_at"] >= T]
    hist_pool = [e for e in events.values() if e["created_at"] < T]

    moved = 0
    if args.synthetic_hist > 0:
        rnd = random.Random(args.seed)
        candidates = [e for e in recent_pool if not ephemeral(e["kind"]) and not replaceable(e["kind"]) and e["kind"] != 5]
        by_author = {}
        for e in candidates:
            by_author.setdefault(e["pubkey"], []).append(e)
        authors = [a for a, v in by_author.items() if len(v) > 1]
        rnd.shuffle(authors)
        chosen = []
        for a in authors:
            evs = list(by_author[a])
            rnd.shuffle(evs)
            take = max(1, int(len(evs) * 0.4))
            chosen.extend(evs[:take])
            if len(chosen) >= args.synthetic_hist:
                break
        chosen = chosen[: args.synthetic_hist]
        chosen_ids = {e["id"] for e in chosen}
        recent_pool = [e for e in recent_pool if e["id"] not in chosen_ids]
        hist_base = T - 730 * DAY
        for i, e in enumerate(sorted(chosen, key=lambda x: (x["created_at"], x["id"]))):
            moved_ev = dict(e)
            moved_ev["created_at"] = hist_base + (i * 3600) % (700 * DAY)
            hist_pool.append(moved_ev)
            by_id[moved_ev["id"]] = moved_ev
        moved = len(chosen)

    del_ids = set()
    del_addrs = set()
    for e in recent_pool:
        if e.get("kind") != 5:
            continue
        for tag in e.get("tags") or []:
            if not isinstance(tag, list) or len(tag) < 2:
                continue
            if tag[0] == "e" and hex64(tag[1]):
                target = by_id.get(tag[1])
                if target and target["pubkey"] == e["pubkey"]:
                    del_ids.add(tag[1])
            elif tag[0] == "a" and isinstance(tag[1], str):
                parts = tag[1].split(":", 2)
                if len(parts) == 3 and parts[0].isdigit() and hex64(parts[1]) and parts[1] == e["pubkey"]:
                    del_addrs.add((int(parts[0]), parts[1], parts[2]))

    recent = select_events(recent_pool, args.recent_events, q_ids, q_authors, q_kinds, set())
    hist_extra = set(del_ids)
    for e in hist_pool:
        if (e["kind"], e["pubkey"], dtag_of(e)) in del_addrs:
            hist_extra.add(e["id"])
    hist = select_events(hist_pool, args.hist_events, q_ids, q_authors, q_kinds, hist_extra)

    selected = {e["id"]: e for e in recent + hist}
    deletions = []
    for e in sorted(recent, key=lambda x: (x["created_at"], x["id"])):
        if e.get("kind") != 5:
            continue
        ids = []
        addrs = []
        for tag in e.get("tags") or []:
            if not isinstance(tag, list) or len(tag) < 2:
                continue
            if tag[0] == "e" and hex64(tag[1]):
                target = by_id.get(tag[1])
                if target and target["pubkey"] == e["pubkey"]:
                    ids.append(tag[1])
            elif tag[0] == "a" and isinstance(tag[1], str):
                parts = tag[1].split(":", 2)
                if len(parts) == 3 and parts[0].isdigit() and hex64(parts[1]) and parts[1] == e["pubkey"]:
                    addrs.append({"kind": int(parts[0]), "pubkey": parts[1], "d": parts[2]})
        if ids or addrs:
            deletions.append({
                "ts": e["created_at"],
                "author": e["pubkey"],
                "ids": ids[:1000],
                "addrs": addrs[:20],
            })

    final = recent + hist
    gen_reqs, gen_counts = gen_queries(final, recent, hist, T, args.generated_reqs,
                                       args.generated_counts, args.seed + 1)
    queries = capture_queries + gen_reqs + gen_counts

    def write_jsonl(name, objects):
        path = os.path.join(out, name)
        with open(path, "w", encoding="utf-8") as f:
            for obj in objects:
                f.write(json.dumps(obj, separators=(",", ":"), ensure_ascii=False) + "\n")
        return path

    recent.sort(key=lambda e: (e["created_at"], e["id"]))
    hist.sort(key=lambda e: (e["created_at"], e["id"]))
    all_events = sorted(final, key=lambda e: (e["created_at"], e["id"]))
    recent_path = write_jsonl("recent.jsonl", recent)
    hist_path = write_jsonl("hist.jsonl", hist)
    all_path = write_jsonl("all.jsonl", all_events)
    queries_path = write_jsonl("queries.jsonl", queries)
    deletions_path = write_jsonl("deletions.jsonl", deletions)
    with open(os.path.join(out, "boundary.json"), "w", encoding="utf-8") as f:
        json.dump({"read": T, "write": T}, f)

    hist_ids = {e["id"] for e in hist}
    meta = {
        "capture": args.capture,
        "capture_time": cap,
        "boundary": T,
        "recent_days": args.recent_days,
        "corpus_events": len(events),
        "recent_available": len(recent_pool),
        "hist_available": len(hist_pool),
        "synthetic_hist_moved": moved,
        "recent_events": len(recent),
        "hist_events": len(hist),
        "reqs": len(reqs),
        "counts": len(counts),
        "generated_reqs": len(gen_reqs),
        "generated_counts": len(gen_counts),
        "deletions": len(deletions),
        "deletion_targets_in_hist": sum(1 for i in del_ids if i in hist_ids),
        "query_refs": {
            "ids": len(q_ids),
            "ids_selected": len(q_ids & set(selected)),
            "authors": len(q_authors),
            "authors_selected": len(q_authors & {e["pubkey"] for e in selected.values()}),
        },
        "paths": {
            "recent": recent_path,
            "hist": hist_path,
            "all": all_path,
            "queries": queries_path,
            "deletions": deletions_path,
        },
    }
    with open(os.path.join(out, "meta.json"), "w", encoding="utf-8") as f:
        json.dump(meta, f, indent=2)
    print(json.dumps(meta, indent=2))
    return 0


if __name__ == "__main__":
    sys.exit(main())
