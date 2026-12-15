#!/usr/bin/env python3
"""Replay lab queries against the mux and the all-in-one reference relay.

Compares the stored-event ID set for REQ and the count for COUNT. Reads are
sequential; each query gets a fresh subscription id and is closed afterwards.
Connections are re-established on transport errors and oversized queries are
skipped because the lab relays enforce the production frame limit.
"""
import argparse
import collections
import json
import sys
import time

import websocket


def connect(url, timeout):
    return websocket.create_connection(url, timeout=timeout)


def close_quiet(ws):
    try:
        ws.close()
    except Exception:
        pass


def one(ws, query, sub, timeout):
    filters = query["filters"]
    if query["kind"] == "REQ":
        msg = ["REQ", sub] + filters
    else:
        msg = ["COUNT", sub] + filters
    ws.send(json.dumps(msg, separators=(",", ":")))
    ids = []
    count = None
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
        if query["kind"] == "REQ":
            if m[0] == "EVENT":
                ids.append(m[2].get("id"))
            elif m[0] == "EOSE":
                status = "eose"
                break
            elif m[0] == "CLOSED":
                status = "closed:" + (str(m[2]) if len(m) > 2 else "")
                break
        else:
            if m[0] == "COUNT":
                count = (m[2] or {}).get("count")
                status = "count"
                break
            elif m[0] == "CLOSED":
                status = "closed:" + (str(m[2]) if len(m) > 2 else "")
                break
    try:
        ws.send(json.dumps(["CLOSE", sub], separators=(",", ":")))
    except Exception:
        pass
    return status, ids, count


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--mux", default="ws://127.0.0.1:17790")
    ap.add_argument("--ref", default="ws://127.0.0.1:17779")
    ap.add_argument("--queries", default="queries.jsonl")
    ap.add_argument("--start", type=int, default=0)
    ap.add_argument("--limit", type=int, default=0)
    ap.add_argument("--verbose", action="store_true")
    ap.add_argument("--timeout", type=float, default=5.0)
    ap.add_argument("--max-report", type=int, default=20)
    ap.add_argument("--max-query-bytes", type=int, default=120000)
    ap.add_argument("--retries", type=int, default=2)
    args = ap.parse_args()

    queries = []
    with open(args.queries, encoding="utf-8") as f:
        for line in f:
            try:
                queries.append(json.loads(line))
            except Exception:
                pass
    if args.start:
        queries = queries[args.start :]
    if args.limit:
        queries = queries[: args.limit]

    mw = connect(args.mux, args.timeout)
    rw = connect(args.ref, args.timeout)
    total = 0
    skipped_large = 0
    reconnects = 0
    closed_both = 0
    mismatches = []
    reasons = collections.Counter()
    timeouts = 0
    dup = 0
    nonempty = 0
    mux_events = 0
    ref_events = 0
    t0 = time.time()
    for i, q in enumerate(queries):
        qbytes = len(json.dumps(q, separators=(",", ":")))
        if qbytes > args.max_query_bytes:
            skipped_large += 1
            continue
        total += 1
        if args.verbose:
            print("query", args.start + i, json.dumps(q, separators=(",", ":")), file=sys.stderr, flush=True)
        sub = "cmp%d" % i
        attempt = 0
        while True:
            try:
                ms, mids, mc = one(mw, q, sub, args.timeout)
                rs, rids, rc = one(rw, q, "r" + sub, args.timeout)
            except Exception as e:
                ms = rs = "error:" + str(e)
                mids = rids = []
                mc = rc = None
            conn_err = ms.startswith("error:") or rs.startswith("error:")
            if conn_err and attempt < args.retries:
                attempt += 1
                reconnects += 1
                close_quiet(mw)
                close_quiet(rw)
                mw = connect(args.mux, args.timeout)
                rw = connect(args.ref, args.timeout)
                continue
            break
        if ms.startswith("timeout") or rs.startswith("timeout"):
            timeouts += 1
            reasons["timeout"] += 1
            mismatches.append((q, "timeout", ms, rs))
            continue
        if conn_err:
            reasons["transport"] += 1
            mismatches.append((q, "exception", ms, rs))
            continue
        if ms.startswith("closed") and rs.startswith("closed"):
            closed_both += 1
            continue
        if q["kind"] == "REQ":
            dup += (len(mids) - len(set(mids))) + (len(rids) - len(set(rids)))
            mux_events += len(mids)
            ref_events += len(rids)
            if mids or rids:
                nonempty += 1
            if set(mids) != set(rids):
                reasons["req_set"] += 1
                mismatches.append((q, ms, rs, {"mux": len(mids), "ref": len(rids),
                                               "missing": list(set(rids) - set(mids))[:5],
                                               "extra": list(set(mids) - set(rids))[:5]}))
        else:
            if mc != rc:
                reasons["count"] += 1
                mismatches.append((q, ms, rs, {"mux": mc, "ref": rc}))
        if (i + 1) % 50 == 0:
            print("progress", i + 1, "mismatches", len(mismatches), file=sys.stderr, flush=True)

    elapsed = time.time() - t0
    print(json.dumps({
        "queries": total,
        "skipped_large": skipped_large,
        "mismatches": len(mismatches),
        "mismatch_reasons": dict(reasons),
        "timeouts": timeouts,
        "duplicate_ids": dup,
        "closed_both": closed_both,
        "reconnects": reconnects,
        "nonempty_queries": nonempty,
        "empty_queries": total - nonempty,
        "mux_events": mux_events,
        "ref_events": ref_events,
        "elapsed_s": round(elapsed, 2),
        "rate_qps": round(total / elapsed, 1) if elapsed else None,
    }, indent=2))
    for q, ms, rs, detail in mismatches[: args.max_report]:
        print(json.dumps({"query": q, "mux": ms, "ref": rs, "detail": detail},
                         separators=(",", ":")))
    return 1 if mismatches else 0


if __name__ == "__main__":
    sys.exit(main())
