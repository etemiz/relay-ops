#!/usr/bin/env python3
"""relay-selftest.py - end-to-end write probe for a strfry relay.

Publishes a fresh event to a local strfry port, requires `OK true`, then
verifies that a REQ by event ID returns it before EOSE. This works with
both legacy LMDB storage and the relay-local RAM ephemeral store, and catches
silent write-path wedges that a process/HTTP check cannot see.

The default event is kind 20001 (ephemeral band); `--kind 1` makes the same
probe a normal persistent insert. Both carry an expiration tag. A fresh key
is generated per run, so no strike/quota state builds up. The source is
loopback, which warden exempts from the valve and per-IP quotas. Content is
fully random (no fixed phrase) so repeated kind-1 probes do not cluster in
warden's alg3 similarity index and trip similar-band rejects.

Output (stdout, one line): `ok <ms>` or `fail <reason>`.
Exit 0 on ok, 1 on fail. Diagnostics go to stderr.

No secrets are stored: the key exists only in memory for this run.
"""

import argparse
import hashlib
import json
import os
import sys
import time

import coincurve
import websocket

KIND_EPHEMERAL = 20001


def build_event(now, kind=KIND_EPHEMERAL):
    sk = coincurve.PrivateKey(os.urandom(32))
    pubkey = sk.public_key.format(compressed=True)[1:].hex()
    ev = {
        "kind": kind,
        "created_at": now,
        "tags": [
            ["t", "relay-selftest"],
            ["expiration", str(now + 120)],
        ],
        "content": os.urandom(24).hex(),
        "pubkey": pubkey,
    }
    serialized = json.dumps(
        [0, ev["pubkey"], ev["created_at"], ev["kind"], ev["tags"], ev["content"]],
        separators=(",", ":"),
        ensure_ascii=False,
    ).encode()
    evid = hashlib.sha256(serialized).hexdigest()
    ev["id"] = evid
    ev["sig"] = sk.sign_schnorr(bytes.fromhex(evid)).hex()
    return ev, evid


def main():
    ap = argparse.ArgumentParser(description=__doc__,
                                 formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--url", required=True, help="ws://127.0.0.1:<port>")
    ap.add_argument("--log", default=None, help="optional relay.log path (unused; accepted for compatibility)")
    ap.add_argument("--timeout", type=float, default=3.0,
                    help="seconds from publish to required REQ retrieval (default 3)")
    ap.add_argument("--kind", type=int, default=KIND_EPHEMERAL,
                    help="event kind (default 20001 ephemeral; use 1 for persistent)")
    args = ap.parse_args()

    now = int(time.time())
    ev, evid = build_event(now, args.kind)

    try:
        ws = websocket.create_connection(args.url, timeout=args.timeout,
                                         header=["X-Real-IP: 127.0.0.1"])
    except Exception as e:
        print(f"fail connect: {e}")
        return 1

    t0 = time.time()
    deadline = t0 + args.timeout
    ok_resp = None
    reason = ""
    state = "no_ok"
    try:
        ws.send(json.dumps(["EVENT", ev], separators=(",", ":")))
        while time.time() < deadline:
            ws.settimeout(deadline - time.time())
            msg = json.loads(ws.recv())
            if isinstance(msg, list) and len(msg) >= 3 and msg[0] == "OK" and msg[1] == evid:
                ok_resp = bool(msg[2])
                if len(msg) >= 4 and msg[3]:
                    reason = str(msg[3])
                break

        if ok_resp is not True:
            state = "ok_rejected" if ok_resp is False else "no_ok"
        else:
            sub_id = "selftest-" + evid[:16]
            ws.send(json.dumps(["REQ", sub_id, {"ids": [evid], "limit": 1}], separators=(",", ":")))
            state = "ok_no_event"
            while time.time() < deadline:
                ws.settimeout(deadline - time.time())
                msg = json.loads(ws.recv())
                if not isinstance(msg, list) or len(msg) < 2:
                    continue
                if msg[0] == "EVENT" and len(msg) >= 3 and msg[1] == sub_id \
                        and isinstance(msg[2], dict) and msg[2].get("id") == evid:
                    print(f"ok {int((time.time() - t0) * 1000)}")
                    return 0
                if msg[0] == "EOSE" and msg[1] == sub_id:
                    break
                if msg[0] == "CLOSED" and msg[1] == sub_id:
                    reason = str(msg[2]) if len(msg) >= 3 else "subscription closed"
                    break
    except Exception as e:
        state = "protocol_error"
        reason = str(e)
    finally:
        try:
            ws.close()
        except Exception:
            pass

    suffix = f": {reason}" if reason else ""
    print(f"fail {state}: event {evid[:16]} not retrieved within {args.timeout:g}s{suffix}")
    return 1


if __name__ == "__main__":
    sys.exit(main())
