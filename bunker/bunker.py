#!/usr/bin/env python3
"""bunker.py — relay-ops sign+post bunker for kind-1984 NSFW reports.

Runs on a NON-public machine (the LLM box on the tailnet). Holds the
relay-identity NSEC and posts kind-1984 reports on behalf of discernd
(nostr.mom comp2). The relay machine never holds key material
in any form.

API (HTTP, tailnet-only bind):
  GET  /health   no auth -> {"ok": true}          (liveness probe)
  GET  /npub     bearer   -> {"npub": "npub1..."} (reporting identity)
  POST /sign     bearer   body {"kind", "content", "tags"}
                          -> 200 {"ok": true, "event_id": "..."}
                          -> 403 wrong token, or kind != 1984
                             (structural scope: this service can ONLY
                             post kind-1984 reports — nothing else)
                          -> 400 bad body / caps exceeded
                          -> 502 relay publish failed

Env (chmod 600 env file; NEVER logged):
  NSEC=nsec1...            relay identity key
  NSFW_RELAY=wss://...     target relay for the reports
  BUNKER_TOKEN=...         shared secret with discernd
  BUNKER_BIND=<tailnet-ip> bind address (default 127.0.0.1)
  BUNKER_PORT=8019         port

Hard caps: kind == 1984; content <= 4000 chars; <= 16 tags; each tag
1-3 elements, each element <= 512 chars. Tokens compared with
hmac.compare_digest. The NSEC/token never appear in logs (event ids
and ok/fail only).
"""
import asyncio
import hmac
import json
import os
import sys
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

try:
    import nostr_sdk
except ImportError:
    print("FATAL: nostr-sdk not installed on the bunker machine "
          "(uv pip install 'nostr-sdk>=0.39')", file=sys.stderr)
    sys.exit(2)

MAX_BODY = 64 * 1024
MAX_CONTENT = 4000
MAX_TAGS = 16
MAX_TAG_ELEMS = 3
MAX_TAG_LEN = 512
PUBLISH_TIMEOUT_S = 15.0
REPORT_KIND = 1984


def log(msg):
    print(f"[{time.strftime('%H:%M:%S')}] {msg}", flush=True)


class Bunker:
    def __init__(self):
        self.nsec = os.environ.get("NSEC", "")
        self.relay = os.environ.get("NSFW_RELAY", "")
        self.token = os.environ.get("BUNKER_TOKEN", "")
        self.bind = os.environ.get("BUNKER_BIND", "127.0.0.1")
        self.port = int(os.environ.get("BUNKER_PORT", "8019"))
        missing = [k for k, v in (("NSEC", self.nsec), ("NSFW_RELAY", self.relay),
                                  ("BUNKER_TOKEN", self.token)) if not v]
        if missing:
            sys.exit(f"FATAL: env not set: {', '.join(missing)}")
        try:
            keys = nostr_sdk.Keys.parse(self.nsec)
            # never log the nsec; the npub is public by design
            self.npub = keys.public_key().to_bech32()
        except Exception as e:
            sys.exit(f"FATAL: NSEC could not be parsed (never logged): {type(e).__name__}")
        self.keys = keys
        self.nsec = ""  # parsed; drop the bech32 string from memory
        log(f"bunker identity {self.npub} -> {self.relay} (bind {self.bind}:{self.port})")

    def auth_ok(self, header):
        return hmac.compare_digest(header or "", "Bearer " + self.token)

    async def sign_and_publish(self, content, tags):
        tlist = [nostr_sdk.Tag.parse(list(t)) for t in tags]
        builder = nostr_sdk.EventBuilder(
            nostr_sdk.Kind(REPORT_KIND), content).tags(tlist)
        ev = builder.finalize(self.keys)
        client = nostr_sdk.Client()
        try:
            await client.add_relay(nostr_sdk.RelayUrl.parse(self.relay))
            await client.connect()
            out = await asyncio.wait_for(client.send_event(ev), PUBLISH_TIMEOUT_S)
            return ev.id(), bool(list(out.success))
        finally:
            try:
                await client.shutdown()
            except Exception:
                pass


BUNKER = Bunker()


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, fmt, *args):
        pass  # default access logs could carry request details; we log explicitly

    def _json(self, code, obj):
        body = json.dumps(obj).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def _authed(self):
        return BUNKER.auth_ok(self.headers.get("Authorization"))

    def do_GET(self):
        if self.path == "/health":
            return self._json(200, {"ok": True})
        if self.path == "/npub":
            if not self._authed():
                return self._json(403, {"error": "forbidden"})
            return self._json(200, {"npub": BUNKER.npub})
        return self._json(404, {"error": "not found"})

    def do_POST(self):
        if self.path != "/sign":
            return self._json(404, {"error": "not found"})
        if not self._authed():
            return self._json(403, {"error": "forbidden"})
        try:
            n = int(self.headers.get("Content-Length", "0"))
            if n <= 0 or n > MAX_BODY:
                return self._json(400, {"error": "bad body size"})
            req = json.loads(self.rfile.read(n))
        except Exception:
            return self._json(400, {"error": "bad json"})

        kind = req.get("kind")
        content = req.get("content")
        tags = req.get("tags")
        if kind != REPORT_KIND:
            # structural scope: this bunker posts kind-1984 reports ONLY
            return self._json(403, {"error": f"scope: kind-{REPORT_KIND} only"})
        if not isinstance(content, str) or not content or len(content) > MAX_CONTENT:
            return self._json(400, {"error": "bad content"})
        if not isinstance(tags, list) or len(tags) > MAX_TAGS:
            return self._json(400, {"error": "bad tags"})
        for t in tags:
            if (not isinstance(t, list) or not 1 <= len(t) <= MAX_TAG_ELEMS
                    or not all(isinstance(x, str) and len(x) <= MAX_TAG_LEN for x in t)):
                return self._json(400, {"error": "bad tag shape"})

        try:
            evid, ok = asyncio.run(BUNKER.sign_and_publish(content, tags))
        except Exception as e:
            log(f"publish failed: {type(e).__name__}")
            return self._json(502, {"error": "publish failed"})
        log(f"1984 report ok={ok} event={evid.to_hex()}")
        return self._json(200, {"ok": ok, "event_id": evid.to_hex()})


if __name__ == "__main__":
    srv = ThreadingHTTPServer((BUNKER.bind, BUNKER.port), Handler)
    log(f"bunker listening on {BUNKER.bind}:{BUNKER.port}")
    try:
        srv.serve_forever()
    except KeyboardInterrupt:
        pass