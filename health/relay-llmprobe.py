#!/usr/bin/env python3
"""relay-llmprobe.py - health probe for an OpenAI-compatible LLM endpoint.

Checks the OpenAI-compatible endpoint that discernd uses, in two stages:

  1. GET  <base>/models          -- reachability, model list, loaded state
  2. POST <base>/chat/completions -- actually run a tiny inference and require
                                     a non-empty assistant reply

Stage 2 is what distinguishes "port is listening" from "the model answers".
The request is deliberately minimal (one short prompt, 8 tokens, temperature
0) so it costs almost nothing; it does not touch discernd, the feed DB, or any
key material.

Output (stdout, one line):
  ok models=<ms>ms n=<count> model=<loaded|unloaded|unknown> chat=<ms>ms reply=<yes>
  fail models <reason>      -- endpoint unreachable / bad response
  fail nomodel <model>      -- configured model not offered by the endpoint
  fail chat <reason>        -- models OK but inference did not answer

Exit 0 only when the model answers; 1 otherwise. Diagnostics go to stderr.
No URL, IP, key, or prompt content is written to disk or logs.
"""

import argparse
import json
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


def get_json(url, timeout):
    t0 = time.perf_counter()
    req = urllib.request.Request(url, method="GET")
    with urllib.request.urlopen(req, timeout=timeout) as resp:
        raw = resp.read().decode()
    return json.loads(raw), (time.perf_counter() - t0) * 1000.0


def post_json(url, payload, timeout):
    t0 = time.perf_counter()
    req = urllib.request.Request(
        url, data=json.dumps(payload).encode(),
        headers={"Content-Type": "application/json"}, method="POST")
    with urllib.request.urlopen(req, timeout=timeout) as resp:
        raw = resp.read().decode()
    return json.loads(raw), (time.perf_counter() - t0) * 1000.0


def main():
    ap = argparse.ArgumentParser(
        description=__doc__,
        formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--base-url", required=True,
                    help="OpenAI-compatible base URL, e.g. http://host:port/v1")
    ap.add_argument("--model", required=True, help="configured model id")
    ap.add_argument("--models-timeout", type=float, default=4.0,
                    help="seconds for GET /models (default 4)")
    ap.add_argument("--chat-timeout", type=float, default=10.0,
                    help="seconds for the inference probe (default 10)")
    args = ap.parse_args()

    base = args.base_url.rstrip("/")

    try:
        meta, models_ms = get_json(base + "/models", args.models_timeout)
    except Exception as e:
        print("fail models %s" % errstr(e))
        return 1

    if not isinstance(meta, dict):
        print("fail models bad response")
        return 1
    models = meta.get("data") or []
    if not isinstance(models, list):
        print("fail models bad response")
        return 1
    n = len(models)
    found = False
    status = "unknown"
    for m in models:
        if isinstance(m, dict) and m.get("id") == args.model:
            found = True
            st = m.get("status") or {}
            if isinstance(st, dict) and st.get("value"):
                status = st["value"]
            break
    if not found:
        print("fail nomodel %s (n=%d)" % (args.model, n))
        return 1

    payload = {
        "model": args.model,
        "messages": [{"role": "user", "content": "Reply with the single word ok"}],
        "max_tokens": 8,
        "temperature": 0,
    }
    try:
        res, chat_ms = post_json(base + "/chat/completions", payload, args.chat_timeout)
        content = res["choices"][0]["message"]["content"]
    except Exception as e:
        print("fail chat %s" % errstr(e))
        return 1

    reply = content.strip() if isinstance(content, str) else ""
    if not reply:
        print("fail chat empty reply")
        return 1

    print("ok models=%.0fms n=%d model=%s chat=%.0fms reply=yes"
          % (models_ms, n, status, chat_ms))
    return 0


if __name__ == "__main__":
    sys.exit(main())
