#!/usr/bin/env python3
"""
E2E: warden (Go) + discernd (python) + mock LLM, in a temp dir.

Verifies the full comp1<->comp2 loop:
  1. warden round 1: spam text from pkA, good text from pkB, nsfw image
     note from pkC, 60 identical presence notes from pkD (the sim
     pass-2 FP cohort shape: flood/buffer-overflow shortcuts), one
     note with 2 nsfw images from pkE (all low WoT) -> accepted under
     limits, feed rows written.
  2. discernd: tails the feed, scores via the mock LLM (pkA -> 1, pkB
     -> 8, pkD -> 8, pkC/pkE images -> nudity 7), consumes credit for
     npub AND ip/24, writes adj tables + heartbeat. Deterministic
     shortcuts (pkD's flood/buffer-overflow) must stay SOFT: no
     force-shadow, no IP/24 splash, no score poison.
  3. warden round 2 (fresh process, same DBs): pkA/pkC now over their
     limits thanks to comp2's spent credit -> ladder-reject/shadow;
     pkB/pkD still accepted (presence sender unharmed). pkE's /24
     credit is capped at ip24_credit_cap (2x280 -> 300).
  4. posting: the main run gets a MOCK BUNKER (in-process HTTP
     /npub + /sign, kind-1984-only like the real bunker.py) and
     BUNKER_TOKEN set -> NSFW findings must produce kind-1984
     POSTs through it; a pre-boot WITHOUT bunker config must run
     with a warning and skip posting (no crash).

Run:  python3 tests/e2e/run_e2e.py
Needs: go (builds warden), python3.11+ with lmdb.
"""

import json
import os
import shutil
import struct
import subprocess
import sys
import tempfile
import threading
import time
import urllib.request
from http.server import BaseHTTPRequestHandler, HTTPServer

ROOT = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
WARDEN_SRC = os.path.join(ROOT, "warden")
DISCERND = os.path.join(ROOT, "discern", "discernd.py")

PK_TRUSTED = "aa" * 32   # wot 0.5 -> high-wot path
PK_SPAM = "bb" * 32      # text score 1 -> punished
PK_GOOD = "cc" * 32      # text score 8 -> fine
PK_NSFW = "dd" * 32      # image nudity 7 -> punished
PK_PRESENCE = "ee" * 32  # 60 identical notes -> soft shortcuts only
PK_NSFW2 = "ff" * 32     # 2 nsfw images -> ip24 credit capped at 300

ADJ = struct.Struct("<ffQI")


class MockLLM(BaseHTTPRequestHandler):
    def log_message(self, *a):
        pass

    def do_GET(self):
        if self.path == "/v1/models":
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.end_headers()
            self.wfile.write(b'{"data":[]}')
        elif self.path.startswith("/img/"):
            # 1x1 jpeg for any image path
            jpg = bytes.fromhex(
                "ffd8ffe000104a46494600010100000100010000ffdb00430008"
                "0606070605080707070909080a0c140d0c0b0b0c1912130f141d1a"
                "1f1e1d1a1d1b1f1e1b1b2024242022(...)ffd9".replace("(...)", ""))
            self.send_response(200)
            self.send_header("Content-Type", "image/jpeg")
            self.end_headers()
            self.wfile.write(jpg)
        else:
            self.send_response(404)
            self.end_headers()

    def do_POST(self):
        if not self.path.startswith("/v1/chat/completions"):
            self.send_response(404)
            self.end_headers()
            return
        n = int(self.headers.get("Content-Length", 0))
        body = json.loads(self.rfile.read(n))
        user = body["messages"][-1]
        content = ""
        if isinstance(user["content"], list):
            # vision request
            verdict = {"score": 7, "classification": "nudity", "explanation": "test nudity"}
            content = json.dumps(verdict)
        else:
            txt = user["content"]
            if "SPAM" in txt:
                score = 1
            elif "gm" in txt:
                score = 8
            else:
                score = 5
            content = json.dumps({"score": score, "reason": "test"})
        resp = json.dumps({
            "choices": [{"message": {"role": "assistant", "content": content}}]
        }).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        self.wfile.write(resp)


# NEVER inherit NSEC (or anything else) from a dev shell: e2e runs the
# no-bunker path deliberately, and stray credentials could sign test events.
CLEAN_ENV = {k: v for k, v in os.environ.items() if k not in ("NSEC", "BUNKER_TOKEN")}


def start_mock_llm():
    srv = HTTPServer(("127.0.0.1", 0), MockLLM)
    port = srv.server_address[1]
    threading.Thread(target=srv.serve_forever, daemon=True).start()
    return srv, port


class MockBunker(BaseHTTPRequestHandler):
    """Stand-in for bunker.py: /npub + /sign, kind-1984-only scope."""

    protocol_version = "HTTP/1.1"
    bearer = "e2e-bunker-auth-cred"
    npub = "npub1e2emockbunkeridentity00000000000000000000000000000000"
    calls = {"signs": 0, "wrong_kind": 0}

    def log_message(self, *a):
        pass

    def _j(self, code, obj):
        b = json.dumps(obj).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(b)))
        self.end_headers()
        self.wfile.write(b)

    def _auth(self):
        return self.headers.get("Authorization") == "Bearer " + self.bearer

    def do_GET(self):
        if self.path == "/npub" and self._auth():
            return self._j(200, {"npub": self.npub})
        self._j(403, {"error": "forbidden"})

    def do_POST(self):
        if self.path != "/sign" or not self._auth():
            return self._j(403, {"error": "forbidden"})
        n = int(self.headers.get("Content-Length", "0"))
        req = json.loads(self.rfile.read(n)) if n else {}
        if req.get("kind") != 1984:
            self.calls["wrong_kind"] += 1
            return self._j(403, {"error": "kind-1984 only"})
        self.calls["signs"] += 1
        self._j(200, {"ok": True, "event_id": "ab" * 32})


def start_mock_bunker():
    srv = HTTPServer(("127.0.0.1", 0), MockBunker)
    port = srv.server_address[1]
    threading.Thread(target=srv.serve_forever, daemon=True).start()
    return srv, port


def build_warden(tmp):
    binary = os.path.join(tmp, "warden")
    subprocess.run([os.path.expanduser("~/.local/go/bin/go"), "build", "-o", binary, "./warden/"],
                   cwd=ROOT, check=True, capture_output=True)
    return binary


def write_configs(tmp, port, bport):
    dbdir = os.path.join(tmp, "warden-db")
    os.makedirs(dbdir, exist_ok=True)
    os.makedirs(os.path.join(tmp, "txt"), exist_ok=True)

    wcfg = f"""
[relay]
name = "e2e"

[db]
dir = "{dbdir}"
wot_path = "{tmp}/wot-db"
discern_path = "{dbdir}/discern.mdb"

[limits]
valve_5min = 100000
ip_hour = 80
pubk_week = 5000
reject_band = 1.0
shadow_mult = 2.0
flood_log = "{tmp}/txt/flood.log"
flood_log_every = 500

[ladder]
strike_log = "{tmp}/txt/strikes.log"

[algo3]
spamz_file = "{tmp}/txt/spamz.txt"

[barzakh]
heartbeat_stale_s = 600

[feed]
enabled = true
prune_h = 48
reject_rows_per_key = 100
"""
    wpath = os.path.join(tmp, "warden.toml")
    with open(wpath, "w") as f:
        f.write(wcfg)

    dcfg = f"""
[discernd]
feed_path = "{dbdir}/feed.mdb"
wot_path = "{tmp}/wot-db"
db_path = "{dbdir}/discern.mdb"
log_dir = "{tmp}/logs"
llm_base_url = "http://127.0.0.1:{port}/v1"
llm_model = "mock"
llm_timeout_s = 5.0
llm_max_concurrency = 4
breaker_fails = 5
breaker_probe_s = 5.0
image_enabled = true
image_kinds = [1]
ssrf_allow_private = true
dl_max_per_host = 4
dl_timeout_s = 5.0
nsfw_multiplier = 40.0
nsfw_post_1984 = true
nsfw_relay = "wss://nowhere.invalid"
bunker_url = "http://127.0.0.1:{bport}"
heartbeat_s = 2.0
poll_s = 0.2
"""
    dpath = os.path.join(tmp, "discern.toml")
    with open(dpath, "w") as f:
        f.write(dcfg)
    return wpath, dpath


def write_preboot_cfg(tmp, llm_port):
    """Minimal cfg for the no-bunker warning pre-boot (own tmp dir, no bunker)."""
    os.makedirs(os.path.join(tmp, "logs"), exist_ok=True)
    dcfg = f"""
[discernd]
feed_path = "{tmp}/warden-db/feed.mdb"
wot_path = "{tmp}/wot-db"
db_path = "{tmp}/warden-db/discern.mdb"
log_dir = "{tmp}/logs"
llm_base_url = "http://127.0.0.1:{llm_port}/v1"
llm_model = "mock"
llm_timeout_s = 5.0
"""
    p = os.path.join(tmp, "discern.toml")
    with open(p, "w") as f:
        f.write(dcfg)
    return p


def build_wot(tmp):
    import lmdb
    env = lmdb.open(os.path.join(tmp, "wot-db"), map_size=2**30, max_dbs=4)
    tru = env.open_db(b"tru")
    with env.begin(write=True) as txn:
        txn.put(bytes.fromhex(PK_TRUSTED), struct.pack("<f", 0.5), db=tru)
        txn.put(bytes.fromhex(PK_SPAM), struct.pack("<f", 0.0), db=tru)
        txn.put(bytes.fromhex(PK_GOOD), struct.pack("<f", 0.0), db=tru)
        txn.put(bytes.fromhex(PK_NSFW), struct.pack("<f", 0.0), db=tru)
        txn.put(bytes.fromhex(PK_PRESENCE), struct.pack("<f", 0.0), db=tru)
        txn.put(bytes.fromhex(PK_NSFW2), struct.pack("<f", 0.0), db=tru)
    env.close()


def event(eid, pk, kind, content, tags=None):
    return {"id": eid, "pubkey": pk, "kind": kind, "content": content,
            "tags": tags or [], "created_at": int(time.time()), "sig": "00"}


def warden_run(binary, cfg, events, src):
    lines = [json.dumps({
        "type": "new", "event": ev, "receivedAt": int(time.time()),
        "sourceType": "IP4", "sourceInfo": src,
    }) for ev in events]
    p = subprocess.run([binary, "-c", cfg], input="\n".join(lines) + "\n",
                      capture_output=True, text=True, timeout=60,
                      env=CLEAN_ENV)
    if p.returncode != 0:
        raise RuntimeError(f"warden failed: {p.stderr}")
    out = []
    for line in p.stdout.strip().splitlines():
        out.append(json.loads(line))
    return out


def read_adj(db_path, subdb, key):
    import lmdb
    env = lmdb.open(db_path, readonly=True, max_dbs=16)
    db = env.open_db(subdb)
    with env.begin() as txn:
        raw = txn.get(key, db=db)
    env.close()
    if raw is None:
        return None
    return ADJ.unpack(raw)


def read_score_log(db_path):
    """All score_log rows (comp2 decision log: text finishes + images)."""
    import lmdb
    env = lmdb.open(db_path, readonly=True, max_dbs=16)
    db = env.open_db(b"score_log")
    out = []
    with env.begin() as txn:
        cur = txn.cursor(db=db)
        if cur.first():
            while True:
                try:
                    out.append(json.loads(bytes(cur.value())))
                except Exception:
                    pass
                if not cur.next():
                    break
    env.close()
    return out


def read_feed(db_path):
    """All warden feed rows (verdict + reason, plus trace when enabled)."""
    import lmdb
    env = lmdb.open(db_path, readonly=True, max_dbs=8)
    db = env.open_db(b"feed")
    out = []
    with env.begin() as txn:
        cur = txn.cursor(db=db)
        if cur.first():
            while True:
                try:
                    out.append(json.loads(bytes(cur.value())))
                except Exception:
                    pass
                if not cur.next():
                    break
    env.close()
    return out


def read_reports(db_path):
    """All report-ledger rows (raw kind-1984 records, pre-collapse)."""
    import lmdb
    env = lmdb.open(db_path, readonly=True, max_dbs=16)
    db = env.open_db(b"reports")
    out = []
    with env.begin() as txn:
        cur = txn.cursor(db=db)
        if cur.first():
            while True:
                try:
                    out.append(json.loads(bytes(cur.value())))
                except Exception:
                    pass
                if not cur.next():
                    break
    env.close()
    return out


def read_repfight(db_path, pk32):
    import struct
    import lmdb
    env = lmdb.open(db_path, readonly=True, max_dbs=16)
    db = env.open_db(b"rep_fight")
    with env.begin() as txn:
        raw = txn.get(pk32, db=db)
    env.close()
    if raw is None:
        return None
    return struct.unpack("<f", raw)[0]


def main():
    tmp = tempfile.mkdtemp(prefix="relayops-e2e-")
    print(f"workdir: {tmp}")
    srv, port = start_mock_llm()
    bsrv, bport = start_mock_bunker()
    binary = build_warden(tmp)
    build_wot(tmp)
    wcfg, dcfg = write_configs(tmp, port, bport)

    # ---- pre-boot WITHOUT bunker config: must warn and skip posting
    pre_tmp = os.path.join(tmp, "preboot")
    os.makedirs(pre_tmp, exist_ok=True)
    ppath = write_preboot_cfg(pre_tmp, port)
    pproc = subprocess.Popen([sys.executable, DISCERND, ppath],
                             stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True,
                             env=CLEAN_ENV, cwd=pre_tmp)
    time.sleep(1.5)
    pproc.send_signal(15)
    try:
        pproc.wait(timeout=10)
    except subprocess.TimeoutExpired:
        pproc.kill()
    pout = pproc.stdout.read() + pproc.stderr.read()
    if "bunker not configured" not in pout:
        raise RuntimeError(f"expected bunker-absent warning, got: {pout[-400:]}")
    print("discernd pre-boot: no-bunker warning path OK")

    # ---- main run with the mock bunker (posting enabled)
    dproc = subprocess.Popen([sys.executable, DISCERND, dcfg],
                             stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True,
                             env={**CLEAN_ENV, "BUNKER_TOKEN": MockBunker.bearer})
    time.sleep(1.5)
    if dproc.poll() is not None:
        print(dproc.stderr.read())
        raise RuntimeError("discernd died immediately")
    print("discernd: running (mock bunker)")

    # ---- round 1: 21 spam notes from pkA (6 LLM batches -> credit 189),
    # 3 gm notes from pkB, 1 nsfw image note from pkC (URL cost 72),
    # 50 presence notes from pkD (3 unique singles -> LLM, 47 identical
    # -> flood/buffer-overflow soft), 1 note with 2 nsfw images from pkE
    # (ip24 cap; URLs distinct from pkC's — the image pipeline dedupes).
    # Separate source IPs so IP-side credit stays per-pubkey.
    r1_events = (
        [event(f"a{i:03d}" + "0" * 60, PK_SPAM, 1, f"SPAM buy now discount {i}") for i in range(21)] +
        [event(f"b{i:03d}" + "0" * 60, PK_GOOD, 1, f"gm friends, nice day {i}") for i in range(3)] +
        [event(f"c000" + "0" * 60, PK_NSFW, 1, f"http://127.0.0.1:{port}/img/pic.jpg")]
    )
    presence = "gm presence online ping status payload"
    r1_events += [event(f"d{i:03d}" + "0" * 60, PK_PRESENCE, 1,
                        f"gm presence ping unique number {i}") for i in range(3)]
    r1_events += [event(f"d{i:03d}" + "0" * 60, PK_PRESENCE, 1, presence) for i in range(3, 50)]
    r1_events += [event(f"e000" + "0" * 60, PK_NSFW2, 1,
                        f"http://127.0.0.1:{port}/img/pic3.jpg http://127.0.0.1:{port}/img/pic4.jpg")]
    all_events = (r1_events, "1.2.3.4")
    out1 = warden_run(binary, wcfg, r1_events[:21], "1.2.3.4")
    out1 += warden_run(binary, wcfg, r1_events[21:24], "5.6.7.8")
    out1 += warden_run(binary, wcfg, r1_events[24:25], "9.10.11.12")
    out1 += warden_run(binary, wcfg, r1_events[25:75], "11.12.13.14")
    out1 += warden_run(binary, wcfg, r1_events[75:], "12.13.14.15")
    accept1 = [r for r in out1 if r["action"] == "accept"]
    if len(accept1) != 76:
        raise RuntimeError(f"round 1: expected 76 accepts, got {[r['action'] for r in out1]}")
    print(f"round 1: 76/76 accepted")

    # ---- wait for discernd to score everything (6 batches x 5s sweeps)
    # discernd processes one batch per pubkey per 5s sweep: pkA has 6
    # batches (21 events over schedule [1,1,1,3,5,10]), so the full credit
    # (6 x 9 = 189... schedule cost = (10-1)*batch per batch => 189) takes
    # ~30s. Wait for pkA's ip/24 credit to settle.
    dbp = os.path.join(tmp, "warden-db", "discern.mdb")
    deadline = time.time() + 70
    ok = False
    while time.time() < deadline:
        a_ip = read_adj(dbp, b"adj_ip24", bytes([4, 1, 2, 3]))
        e_ip = read_adj(dbp, b"adj_ip24", bytes([4, 12, 13, 14]))
        # pkA: all 6 batches done (189); pkE: both nsfw findings (capped
        # at 300, so == 300 means the second finding landed too)
        if a_ip and a_ip[2] >= 180 and e_ip and e_ip[2] >= 300:
            ok = True
            break
        time.sleep(2)
    if not ok:
        dproc.kill()
        err = dproc.stderr.read()
        print("--- discernd stderr tail ---")
        print("\n".join(err.splitlines()[-60:]))
        print("---------------------------")
        dbg = {
            "a_ip": read_adj(dbp, b"adj_ip24", bytes([4, 1, 2, 3])),
            "e_ip": read_adj(dbp, b"adj_ip24", bytes([4, 12, 13, 14])),
            "a_spam": read_adj(dbp, b"adj_npub", PK_SPAM.encode()),
            "a_d": read_adj(dbp, b"adj_npub", PK_PRESENCE.encode()),
            "a_e": read_adj(dbp, b"adj_npub", PK_NSFW2.encode()),
        }
        print(f"debug adj state: {dbg}")
        raise RuntimeError("discernd did not finish pkA/pkE scoring in 70s")
    a_spam = read_adj(dbp, b"adj_npub", PK_SPAM.encode())
    a_good = read_adj(dbp, b"adj_npub", PK_GOOD.encode())
    a_nsfw = read_adj(dbp, b"adj_npub", PK_NSFW.encode())
    if not (a_spam and a_good and a_nsfw):
        raise RuntimeError("missing adj rows")

    print(f"adj pkA(spam): mult={a_spam[0]:.2f} score={a_spam[1]:.2f} credit={a_spam[2]}")
    print(f"adj pkB(good): mult={a_good[0]:.2f} score={a_good[1]:.2f} credit={a_good[2]}")
    print(f"adj pkC(nsfw): mult={a_nsfw[0]:.2f} score={a_nsfw[1]:.2f} credit={a_nsfw[2]}")

    # spammer: ema 0.6 <= bad 2.0 -> min mult; score low
    if not (a_spam[0] <= 0.26 and a_spam[1] <= 1.0):
        raise RuntimeError(f"pkA adjustment wrong: {a_spam}")
    # good: ema 4.8 -> mult ~0.95
    if not (a_good[0] > 0.8 and a_good[2] == 0):
        raise RuntimeError(f"pkB adjustment wrong: {a_good}")
    # nsfw: credit = 7 * 1 * 40 = 280
    if a_nsfw[2] < 280:
        raise RuntimeError(f"pkC credit wrong: {a_nsfw}")

    # ip/24 credit: pkA spam batches (10-1)*1 per event over 21 events =
    # 189 on 1.2.3.0/24; pkC nsfw 280 on 9.10.11.0/24
    a_ip = read_adj(os.path.join(tmp, "warden-db", "discern.mdb"), b"adj_ip24", bytes([4, 1, 2, 3]))
    if not a_ip or a_ip[2] < 150:
        raise RuntimeError(f"pkA ip/24 credit wrong: {a_ip}")
    a_ip_c = read_adj(os.path.join(tmp, "warden-db", "discern.mdb"), b"adj_ip24", bytes([4, 9, 10, 11]))
    if not a_ip_c or a_ip_c[2] < 280:
        raise RuntimeError(f"pkC ip/24 credit wrong: {a_ip_c}")
    print(f"adj ip/24: pkA={a_ip[2]} pkC={a_ip_c[2]}")

    # pkD presence sender: soft shortcuts must NOT have punished it —
    # no force-shadow flag, no IP/24 row at all, EMA from LLM scores only
    a_d = read_adj(dbp, b"adj_npub", PK_PRESENCE.encode())
    if not a_d or a_d[1] < 4.0 or (a_d[3] & 1):
        raise RuntimeError(f"pkD soft finish poisoned its adj row: {a_d}")
    d_ip = read_adj(dbp, b"adj_ip24", bytes([4, 11, 12, 13]))
    if d_ip is not None:
        raise RuntimeError(f"pkD must never splash /24 credit: {d_ip}")
    print(f"adj pkD(presence): score={a_d[1]:.2f} flags={a_d[3]} credit={a_d[2]} (soft path ok)")
    # pkE: 2 nsfw image findings (280 each) on one /24 -> capped at 300
    e_ip = read_adj(dbp, b"adj_ip24", bytes([4, 12, 13, 14]))
    if not e_ip or not (280 <= e_ip[2] <= 300):
        raise RuntimeError(f"pkE ip/24 credit must be capped at 300, got: {e_ip}")
    a_e = read_adj(dbp, b"adj_npub", PK_NSFW2.encode())
    if not a_e or a_e[2] < 560:
        raise RuntimeError(f"pkE npub credit must be 2x280, got: {a_e}")
    print(f"adj ip/24: pkE={e_ip[2]} (capped) pkE_npub={a_e[2]}")

    # score_log: comp2 decision records (LLM finishes, soft shortcuts,
    # image findings) — the calibration dataset joined with warden's
    # feed traces
    sl = read_score_log(dbp)
    sl_llm = [r for r in sl if r.get("mode") == "llm"]
    sl_img = [r for r in sl if r.get("mode") == "image"]
    sl_soft = [r for r in sl if r.get("cat") == "soft"]
    if not sl_llm or not any(r["pk"] == PK_SPAM and r["score"] == 1 for r in sl_llm):
        raise RuntimeError(f"score_log missing pkA llm row: {sl_llm[:3]}")
    if not any(r["pk"] == PK_NSFW and r.get("cat") == "nudity" for r in sl_img):
        raise RuntimeError(f"score_log missing pkC image row: {sl_img[:3]}")
    if not sl_soft:
        raise RuntimeError("score_log missing pkD soft rows (flood/buffer-overflow)")
    print(f"score_log: {len(sl)} rows (llm={len(sl_llm)} soft={len(sl_soft)} image={len(sl_img)})")

    # warden feed traces: accept rows carry the decision record
    # (tru, penalty breakdown, ladder spent/lim)
    import lmdb
    env = lmdb.open(os.path.join(tmp, "warden-db", "feed.mdb"), readonly=True, max_dbs=8)
    fdb = env.open_db(b"feed")
    n_tr, n_rows, saw_pen = 0, 0, 0
    with env.begin() as txn:
        cur = txn.cursor(db=fdb)
        if cur.first():
            while True:
                n_rows += 1
                try:
                    row = json.loads(bytes(cur.value()))
                    if row.get("trace"):
                        n_tr += 1
                        if row["trace"].get("pen"):
                            saw_pen += 1
                except Exception:
                    pass
                if not cur.next():
                    break
    env.close()
    if n_tr < 70 or saw_pen < 50:
        raise RuntimeError(f"feed traces thin: {n_tr}/{n_rows} traced, {saw_pen} with pen")
    print(f"feed rows: {n_rows}, with trace: {n_tr}, with penalty breakdown: {saw_pen}")

    # heartbeat exists and fresh
    import lmdb
    env = lmdb.open(os.path.join(tmp, "warden-db", "discern.mdb"), readonly=True, max_dbs=16)
    meta = env.open_db(b"meta")
    with env.begin() as txn:
        hb = txn.get(b"heartbeat", db=meta)
    env.close()
    if hb is None or len(hb) != 9 or time.time() - struct.unpack("<Q", hb[:8])[0] > 10:
        raise RuntimeError(f"heartbeat bad: {hb}")
    print("heartbeat: fresh")

    # ---- round 2: fresh warden, same DBs. ip_hour=80:
    #   pkA: 189 credit (over 2x80=160) -> ladder-shadow
    #   pkC: 280 credit + 72 url cost from round 1 -> ladder-shadow
    #   pkD: soft path left it unharmed -> accepts
    #   pkB: no credit -> accepts
    out2 = warden_run(binary, wcfg,
        [event(f"a2{i:02d}" + "0" * 60, PK_SPAM, 1, f"SPAM more discount {i}") for i in range(2)], "1.2.3.4")
    out2 += warden_run(binary, wcfg,
        [event(f"c2{i:02d}" + "0" * 60, PK_NSFW, 1, "hello again") for i in range(2)], "9.10.11.12")
    out2 += warden_run(binary, wcfg,
        [event(f"d2{i:02d}" + "0" * 60, PK_PRESENCE, 1, f"{presence} v2 {i}") for i in range(2)], "11.12.13.14")
    out2 += warden_run(binary, wcfg,
        [event(f"b2{i:02d}" + "0" * 60, PK_GOOD, 1, f"gm again {i}") for i in range(2)], "5.6.7.8")
    actions = {e["id"][0]: e["action"] for e in out2}
    r2a = [r["action"] for r in out2]
    print(f"round 2: {r2a}")
    # shadowReject is client-visible as action "reject" now, so read the
    # feed reason to distinguish ladder-shadow from ladder-reject.
    r2_rows = read_feed(os.path.join(tmp, "warden-db", "feed.mdb"))
    r2_shadow = {r.get("id", "")[:1] for r in r2_rows if r.get("reason") == "ladder-shadow"}
    if actions.get("a") == "accept":
        raise RuntimeError(f"pkA must be limited in round 2 (credit consumed): {out2}")
    if "c" not in r2_shadow:
        raise RuntimeError(f"pkC must be shadowed in round 2 (nsfw credit): {out2}")
    if actions.get("d") != "accept":
        raise RuntimeError(f"pkD presence sender must still accept in round 2: {out2}")
    if actions.get("b") != "accept":
        raise RuntimeError(f"pkB must still accept in round 2: {out2}")

    # ---- incoming kind-1984 report: PK_TRUSTED reports pkA (p-tag).
    # discernd's tailer processes it -> report ledger row + rep_fight
    # (init ((0*4)+1)^2-1 = 0.0, minus reporter tru 0.5 -> -0.5)
    rep_ev = event("f000" + "0" * 60, PK_TRUSTED, 1984, "spam report",
                   tags=[["p", PK_SPAM, "spam"]])
    out3 = warden_run(binary, wcfg, [rep_ev], "5.6.7.8")
    if out3[0]["action"] != "accept":
        raise RuntimeError(f"1984 report from trusted must accept: {out3}")
    deadline = time.time() + 15
    led = []
    while time.time() < deadline:
        led = read_reports(dbp)
        if any(r.get("report_id") == rep_ev["id"] for r in led):
            break
        time.sleep(0.5)
    rows = [r for r in led if r.get("report_id") == rep_ev["id"]]
    if not rows:
        raise RuntimeError(f"report ledger row missing for the 1984: {led[:2]}")
    row = rows[0]
    if row["reporter"] != PK_TRUSTED or row["target"] != PK_SPAM \
            or row["tag_type"] != "p" or row["resolved"] is not True \
            or abs(row["reporter_tru"] - 0.5) > 1e-6:
        raise RuntimeError(f"report ledger row wrong: {row}")
    rf = read_repfight(dbp, bytes.fromhex(PK_SPAM))
    if rf is None or abs(rf - (-0.5)) > 1e-5:
        raise RuntimeError(f"rep_fight after 1984 report wrong: {rf}")
    print(f"report ledger: row ok (reporter tru {row['reporter_tru']}, "
          f"rep_fight pkA -> {rf})")

    # ---- shutdown discernd, verify down-heartbeat + bunker path
    for _ in range(20):
        if MockBunker.calls["signs"] >= 1:
            break
        time.sleep(0.5)
    if MockBunker.calls["signs"] < 1:
        raise RuntimeError(f"expected kind-1984 posts via mock bunker: {MockBunker.calls}")
    if MockBunker.calls["wrong_kind"]:
        raise RuntimeError(f"mock bunker saw non-1984 kinds: {MockBunker.calls}")
    print(f"bunker: {MockBunker.calls['signs']} kind-1984 report(s) posted via mock")
    dproc.send_signal(15)
    try:
        dproc.wait(timeout=10)
    except subprocess.TimeoutExpired:
        dproc.kill()
    err = dproc.stderr.read()
    if "1984 posting enabled via bunker" not in err or "posted=True" not in err:
        raise RuntimeError(f"expected bunker-enabled startup + posted=True, got: {err[-500:]}")
    env = lmdb.open(os.path.join(tmp, "warden-db", "discern.mdb"), readonly=True, max_dbs=16)
    meta = env.open_db(b"meta")
    with env.begin() as txn:
        hb = txn.get(b"heartbeat", db=meta)
    env.close()
    if hb is None or hb[8] != 2:
        raise RuntimeError(f"down-heartbeat not written: {hb}")
    print("discernd: clean shutdown, down-heartbeat written")

    srv.shutdown()
    bsrv.shutdown()
    print("\nE2E PASS: comp1<->comp2 credit loop, adj application, heartbeat, "
          "no-bunker warning, kind-1984 posting via the bunker API all verified.")
    shutil.rmtree(tmp, ignore_errors=True)


if __name__ == "__main__":
    main()
