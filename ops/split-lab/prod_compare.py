#!/usr/bin/env python3
"""Read-only production differential for the mom two-shard mux.

Extracts REQ filters from a strfry dumpInReq capture, queries the production
mux, and builds an independent reference by querying the recent and historical
shards directly with the boundary rewrite and exact-cap fan-out. Only
non-replaceable, non-ephemeral kinds are used, and queued tombstones are
applied to both sides.

This sends read-only REQs over loopback. Keep --qps low; the shards enforce
per-IP REQ limits and localhost is an infra IP but still rate-limited.
"""
import argparse
import json
import random
import re
import sys
import time

import websocket

LINE = re.compile(r"^(\S+ \S+) \((\d+\.\d+)s\) \[([^\]]+)\]INFO\| \[(\d+)\] dumpInReq: (.*)$")


def valid_hex64(v):
    return isinstance(v, str) and len(v) == 64 and all(c in "0123456789abcdef" for c in v)


def connect(url, timeout):
    return websocket.create_connection(url, timeout=timeout)


def close_quiet(ws):
    try:
        ws.close()
    except Exception:
        pass


def req(ws, filters, sub, timeout):
    ws.send(json.dumps(["REQ", sub] + filters, separators=(",", ":")))
    events = []
    status = "timeout"
    deadline = time.time() + timeout
    while time.time() < deadline:
        ws.settimeout(max(0.05, deadline - time.time()))
        try:
            m = json.loads(ws.recv())
        except Exception as e:
            status = "error:" + str(e)
            break
        if not isinstance(m, list) or len(m) < 2 or m[1] != sub:
            continue
        if m[0] == "EVENT":
            events.append(m[2])
        elif m[0] == "EOSE":
            status = "eose"
            break
        elif m[0] == "CLOSED":
            status = "closed:" + (str(m[2]) if len(m) > 2 else "")
            break
    try:
        ws.send(json.dumps(["CLOSE", sub], separators=(",", ":")))
    except Exception:
        pass
    return status, events


def load_queries(path, limit, seed, max_bytes):
    qs = []
    seen = set()
    with open(path, "rb") as f:
        for raw in f:
            m = LINE.match(raw.decode("utf-8", "replace").rstrip("\n"))
            if not m:
                continue
            try:
                arr = json.loads(m.group(5))
            except Exception:
                continue
            if not isinstance(arr, list) or not arr or arr[0] != "REQ":
                continue
            filters = arr[2:]
            if not filters or not all(isinstance(x, dict) for x in filters):
                continue
            key = json.dumps(filters, sort_keys=True, separators=(",", ":"))
            if key in seen:
                continue
            seen.add(key)
            qs.append(filters)
    random.Random(seed).shuffle(qs)
    out = []
    for filters in qs:
        if len(json.dumps(filters, separators=(",", ":"))) > max_bytes:
            continue
        ok = True
        for f in filters:
            kinds = f.get("kinds")
            if not isinstance(kinds, list) or not kinds:
                ok = False
                break
            if any(k in (0, 3) or 10000 <= k < 20000 or 20000 <= k < 40000 for k in kinds):
                ok = False
                break
            if not any(k in f for k in ("ids", "authors", "kinds")):
                ok = False
                break
            if "search" in f:
                ok = False
                break
        if ok:
            out.append(filters)
            if len(out) >= limit:
                break
    return out


def load_tombstones(path):
    ids = {}
    addrs = set()
    try:
        f = open(path, "r", encoding="utf-8", errors="replace")
    except OSError:
        return ids, addrs
    with f:
        for line in f:
            try:
                e = json.loads(line)
            except Exception:
                continue
            author = e.get("author")
            if not valid_hex64(author):
                continue
            for i in e.get("ids") or []:
                if valid_hex64(i):
                    ids[i] = author
            for a in e.get("addrs") or []:
                if isinstance(a, dict) and a.get("pubkey") == author:
                    addrs.add((a.get("kind"), author, a.get("d", "")))
    return ids, addrs


def dtag(ev):
    for t in ev.get("tags") or []:
        if isinstance(t, list) and len(t) > 1 and t[0] == "d" and isinstance(t[1], str):
            return t[1]
    return ""


def tombstoned(ev, ids, addrs):
    a = ids.get(ev.get("id"))
    if a and a == ev.get("pubkey"):
        return True
    k = ev.get("kind")
    pk = ev.get("pubkey")
    if 30000 <= k < 40000:
        return (k, pk, dtag(ev)) in addrs
    if k in (0, 3) or 10000 <= k < 20000:
        return (k, pk, "") in addrs
    return False


def reference(filters, recent_ws, hist_ws, T, tombstones, timeout, tag):
    ids = tombstones[0]
    addrs = tombstones[1]
    out = {}
    for fi, f in enumerate(filters):
        lim = f.get("limit")
        if isinstance(lim, int) and lim <= 0:
            continue
        lim = 500 if not isinstance(lim, int) else min(lim, 500)
        rec_events = []
        if not ("until" in f and f["until"] < T):
            rf = dict(f)
            if "since" in f:
                rf["since"] = max(f["since"], T)
            else:
                rf["since"] = T
            rf["limit"] = lim
            st, rec_events = req(recent_ws, [rf], "%sr%d" % (tag, fi), timeout)
            if st.startswith("error") or st.startswith("timeout"):
                return st, []
        rec_events = [e for e in rec_events if not tombstoned(e, ids, addrs)][:lim]
        for e in rec_events:
            out[e["id"]] = e
        remaining = lim - len(rec_events)
        if remaining <= 0:
            continue
        if "since" in f and f["since"] >= T:
            continue
        hf = dict(f)
        if "until" in f:
            hf["until"] = min(f["until"], T - 1)
        else:
            hf["until"] = T - 1
        hf["limit"] = remaining
        st, hist_events = req(hist_ws, [hf], "%sh%d" % (tag, fi), timeout)
        if st.startswith("error") or st.startswith("timeout"):
            return st, []
        hist_events = [e for e in hist_events if not tombstoned(e, ids, addrs)][:remaining]
        for e in hist_events:
            out[e["id"]] = e
    return "eose", list(out.values())


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--dump", required=True)
    ap.add_argument("--mux", default="ws://127.0.0.1:7789")
    ap.add_argument("--recent", default="ws://127.0.0.1:17789")
    ap.add_argument("--hist", default="ws://127.0.0.1:17788")
    ap.add_argument("--boundary-file", default="mux-boundary")
    ap.add_argument("--queue", default="mux-deletions.jsonl")
    ap.add_argument("--limit", type=int, default=300)
    ap.add_argument("--seed", type=int, default=1)
    ap.add_argument("--qps", type=float, default=5.0)
    ap.add_argument("--timeout", type=float, default=10.0)
    ap.add_argument("--max-query-bytes", type=int, default=120000)
    ap.add_argument("--max-report", type=int, default=20)
    args = ap.parse_args()

    T = json.load(open(args.boundary_file))["read"]
    tombstones = load_tombstones(args.queue)
    queries = load_queries(args.dump, args.limit, args.seed, args.max_query_bytes)
    print("loaded queries", len(queries), "boundary", T, file=sys.stderr)

    mw = connect(args.mux, args.timeout)
    rw = connect(args.recent, args.timeout)
    hw = connect(args.hist, args.timeout)
    mismatches = []
    timeouts = 0
    nonempty = 0
    total_events = 0
    interval = 1.0 / args.qps if args.qps > 0 else 0
    t0 = time.time()
    for i, filters in enumerate(queries):
        sub = "pc%d" % i
        st, events = req(mw, filters, sub, args.timeout)
        if st.startswith("error"):
            close_quiet(mw)
            mw = connect(args.mux, args.timeout)
            st, events = req(mw, filters, sub, args.timeout)
        if st.startswith("timeout"):
            timeouts += 1
            mismatches.append((filters, "timeout", st, None))
            continue
        if st.startswith("closed"):
            mismatches.append((filters, st, "ref-eose", None))
            continue
        mux_ids = {e["id"] for e in events if not tombstoned(e, tombstones[0], tombstones[1])}
        rst, ref_events = reference(filters, rw, hw, T, tombstones, args.timeout, sub)
        if rst.startswith("error"):
            close_quiet(rw)
            close_quiet(hw)
            rw = connect(args.recent, args.timeout)
            hw = connect(args.hist, args.timeout)
            rst, ref_events = reference(filters, rw, hw, T, tombstones, args.timeout, sub)
        if rst.startswith("timeout"):
            timeouts += 1
            mismatches.append((filters, "timeout", st, rst))
            continue
        ref_ids = {e["id"] for e in ref_events}
        total_events += len(mux_ids)
        if mux_ids or ref_ids:
            nonempty += 1
        if mux_ids != ref_ids:
            mismatches.append((filters, st, rst, {
                "mux": len(mux_ids), "ref": len(ref_ids),
                "missing": list(ref_ids - mux_ids)[:5],
                "extra": list(mux_ids - ref_ids)[:5],
            }))
        if (i + 1) % 50 == 0:
            print("progress", i + 1, "mismatches", len(mismatches), file=sys.stderr, flush=True)
        if interval:
            time.sleep(interval)

    elapsed = time.time() - t0
    print(json.dumps({
        "queries": len(queries),
        "mismatches": len(mismatches),
        "timeouts": timeouts,
        "nonempty_queries": nonempty,
        "mux_events": total_events,
        "elapsed_s": round(elapsed, 2),
        "qps": round(len(queries) / elapsed, 2) if elapsed else None,
    }, indent=2))
    for filters, ms, rs, detail in mismatches[: args.max_report]:
        print(json.dumps({"filters": filters, "mux": ms, "ref": rs, "detail": detail},
                         separators=(",", ":")))
    return 1 if mismatches else 0


if __name__ == "__main__":
    sys.exit(main())
