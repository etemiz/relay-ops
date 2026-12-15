#!/usr/bin/env python3
"""Single-session chaos probe for the mom mux.

Keeps one client WebSocket open and alternates a spanning query with a
historical-only query, recording whether the session survives shard restarts
and whether spanning reads degrade to recent-only. Read-only and low-rate.
"""
import argparse
import json
import sys
import time
import urllib.request

import websocket

OLD_SINCE = 1609372800
OLD_UNTIL = 1609459200


def metrics(url):
    try:
        with urllib.request.urlopen(url, timeout=2) as r:
            body = r.read().decode()
    except Exception:
        return {}
    out = {}
    for line in body.splitlines():
        if line.startswith("#") or not line.strip():
            continue
        parts = line.split()
        if len(parts) == 2:
            try:
                out[parts[0]] = float(parts[1])
            except ValueError:
                pass
    return out


def run(ws, filters, sub, timeout):
    ws.send(json.dumps(["REQ", sub] + filters, separators=(",", ":")))
    n = 0
    status = "timeout"
    t0 = time.time()
    deadline = t0 + timeout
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
            n += 1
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
    return status, n, round((time.time() - t0) * 1000, 1)


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--url", default="ws://127.0.0.1:7789")
    ap.add_argument("--metrics", default="http://127.0.0.1:7789/_mux/metrics")
    ap.add_argument("--duration", type=float, default=90)
    ap.add_argument("--interval", type=float, default=0.5)
    ap.add_argument("--timeout", type=float, default=8)
    args = ap.parse_args()

    before = metrics(args.metrics)
    now = int(time.time())
    span = {"kinds": [1], "limit": 5}
    old = {"kinds": [1], "since": OLD_SINCE, "until": OLD_UNTIL, "limit": 1}
    rows = []
    reconnects = 0
    try:
        ws = websocket.create_connection(args.url, timeout=args.timeout)
    except Exception as e:
        print(json.dumps({"error": "connect: " + str(e)}))
        return 1
    t_end = time.time() + args.duration
    i = 0
    while time.time() < t_end:
        kind = "span" if i % 2 == 0 else "old"
        filters = [span] if kind == "span" else [old]
        ts = round(time.time(), 3)
        try:
            st, n, ms = run(ws, filters, "ch%d" % i, args.timeout)
        except Exception as e:
            st, n, ms = "exception:" + str(e), 0, 0
        if st.startswith("error") or st.startswith("exception") or st.startswith("closed"):
            reconnects += 1
            try:
                ws.close()
            except Exception:
                pass
            try:
                ws = websocket.create_connection(args.url, timeout=args.timeout)
            except Exception as e:
                rows.append({"ts": ts, "kind": kind, "status": "reconnect-failed:" + str(e), "n": n, "ms": ms})
                break
        rows.append({"ts": ts, "kind": kind, "status": st, "n": n, "ms": ms})
        i += 1
        time.sleep(args.interval)
    try:
        ws.close()
    except Exception:
        pass
    after = metrics(args.metrics)
    span_rows = [r for r in rows if r["kind"] == "span"]
    old_rows = [r for r in rows if r["kind"] == "old"]
    def summarize(rs):
        st = {}
        for r in rs:
            key = r["status"].split(":")[0]
            st[key] = st.get(key, 0) + 1
        return {
            "count": len(rs),
            "status": st,
            "zero": sum(1 for r in rs if r["n"] == 0),
            "max_ms": max([r["ms"] for r in rs], default=0),
        }
    print(json.dumps({
        "rows": len(rows),
        "reconnects": reconnects,
        "span": summarize(span_rows),
        "old": summarize(old_rows),
        "hist_unavailable_delta": after.get("relaymux_hist_unavailable_total", 0) - before.get("relaymux_hist_unavailable_total", 0),
        "upstream_errors_delta": after.get("relaymux_upstream_errors_total", 0) - before.get("relaymux_upstream_errors_total", 0),
    }, indent=2))
    return 0


if __name__ == "__main__":
    sys.exit(main())
