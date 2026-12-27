#!/usr/bin/env python3
"""relay-readprobe.py - REQ read-path probe for a strfry relay.

Opens a websocket to a relay's local strfry port, issues one broad REQ
(most recent kind-1 events, capped by the relay's maxFilterLimit), and
measures:
  * time to the first EVENT message (REQ response latency)
  * total events received and elapsed time to EOSE (read throughput)
  * EVENT payload bytes and bytes/s (size-aware read throughput)

Output (stdout, one line):
  ok first=<ms> n=<count> total=<ms> rate=<events/s> bytes=<count> bps=<bytes/s>
  fail <reason>

Exit 0 on a completed REQ (even if it returned zero events), 1 otherwise.
Diagnostics go to stderr. No keys, no writes, no persistent state.
"""

import argparse
import json
import sys
import time

import websocket

SUB_ID = "readprobe"


def main():
    ap = argparse.ArgumentParser(description=__doc__,
                                 formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--url", required=True, help="ws://127.0.0.1:<port>")
    ap.add_argument("--limit", type=int, default=500,
                    help="events requested per REQ (default 500)")
    ap.add_argument("--timeout", type=float, default=3.0,
                    help="seconds from REQ to EOSE (default 3)")
    args = ap.parse_args()

    try:
        ws = websocket.create_connection(args.url, timeout=args.timeout,
                                         header=["X-Real-IP: 127.0.0.1"])
    except Exception as e:
        print(f"fail connect: {e}")
        return 1

    limit = max(1, args.limit)
    t0 = time.perf_counter()
    first = None
    n = 0
    nbytes = 0
    try:
        ws.send(json.dumps(["REQ", SUB_ID, {"kinds": [1], "limit": limit}],
                           separators=(",", ":")))
        while True:
            left = args.timeout - (time.perf_counter() - t0)
            if left <= 0:
                print(f"fail timeout after {n} events")
                return 1
            ws.settimeout(left)
            raw = ws.recv()
            msg = json.loads(raw)
            if not isinstance(msg, list) or len(msg) < 2:
                continue
            if msg[0] == "EVENT" and msg[1] == SUB_ID:
                if first is None:
                    first = time.perf_counter()
                n += 1
                nbytes += len(raw.encode("utf-8"))
            elif msg[0] == "EOSE" and msg[1] == SUB_ID:
                end = time.perf_counter()
                break
            elif msg[0] == "CLOSED" and msg[1] == SUB_ID:
                reason = str(msg[2]) if len(msg) >= 3 else "subscription closed"
                print(f"fail closed: {reason}")
                return 1
    except Exception as e:
        print(f"fail protocol: {e}")
        return 1
    finally:
        try:
            ws.close()
        except Exception:
            pass

    total_ms = (end - t0) * 1000.0
    first_ms = (first - t0) * 1000.0 if first is not None else -1.0
    elapsed = end - t0
    rate = int(n / elapsed) if elapsed > 0 else 0
    bps = int(nbytes / elapsed) if elapsed > 0 else 0
    print(f"ok first={first_ms:.0f} n={n} total={total_ms:.0f} "
          f"rate={rate} bytes={nbytes} bps={bps}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
