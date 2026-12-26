#!/usr/bin/env python3
"""relay-bunkerprobe.py - remote sign+post bunker health probe.

The bunker holds the relay-identity NSEC and publishes kind-1984 reports for
discernd. It is off the decision path, but a dead bunker silently stops
public 1984 reports from being posted.

Checks, in order:
  1. GET <bunker>/health  (no auth) -> must be 200 {"ok": true}
  2. GET <bunker>/npub    (bearer)  -> must be 200 with a non-empty npub,
                                       proving BUNKER_TOKEN is accepted and the
                                       signer identity is loaded

It deliberately does NOT call POST /sign: that publishes a real event to the
target relay, so a periodic probe must never do it. /health + /npub proves the
service is up and the token/identity are valid; actual publish failures are
only visible in discernd/bunker logs.

Output (stdout, one line):
  ok health=<ms>ms auth=<ok|skipped>
  fail health <reason>
  fail auth <reason>       (health OK but /npub rejected/failed)

Exit 0 when health is OK (and auth OK when a token was supplied), 1 otherwise.
The token is read from the BUNKER_TOKEN environment variable, never from argv
and never printed. Diagnostics go to stderr. No secrets are stored.
"""

import argparse
import json
import os
import sys
import time
import urllib.request


def errstr(e):
    reason = getattr(e, "reason", None)
    if reason:
        return str(reason)
    code = getattr(e, "code", None)
    if code:
        return "HTTP %s" % code
    return type(e).__name__


def get(url, timeout, token=None):
    headers = {}
    if token:
        headers["Authorization"] = "Bearer " + token
    req = urllib.request.Request(url, headers=headers, method="GET")
    t0 = time.perf_counter()
    with urllib.request.urlopen(req, timeout=timeout) as resp:
        raw = resp.read().decode()
        code = resp.status
    return code, raw, (time.perf_counter() - t0) * 1000.0


def main():
    ap = argparse.ArgumentParser(
        description=__doc__,
        formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--url", required=True, help="bunker base URL, e.g. http://host:port")
    ap.add_argument("--timeout", type=float, default=4.0,
                    help="seconds per request (default 4)")
    args = ap.parse_args()

    base = args.url.rstrip("/")
    token = os.environ.get("BUNKER_TOKEN", "")

    try:
        code, raw, ms = get(base + "/health", args.timeout)
        body = json.loads(raw)
    except Exception as e:
        print("fail health %s" % errstr(e))
        return 1
    if code != 200:
        print("fail health HTTP %s" % code)
        return 1
    if not isinstance(body, dict) or not body.get("ok"):
        print("fail health bad response")
        return 1

    if not token:
        print("ok health=%.0fms auth=skipped" % ms)
        return 0

    try:
        code, raw, _ = get(base + "/npub", args.timeout, token=token)
        body = json.loads(raw)
    except Exception as e:
        print("fail auth %s" % errstr(e))
        return 1
    if code != 200:
        print("fail auth HTTP %s" % code)
        return 1
    npub = body.get("npub") if isinstance(body, dict) else None
    if not isinstance(npub, str) or not npub.startswith("npub1"):
        print("fail auth bad response")
        return 1

    print("ok health=%.0fms auth=ok" % ms)
    return 0


if __name__ == "__main__":
    sys.exit(main())
