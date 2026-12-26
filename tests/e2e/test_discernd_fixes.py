import asyncio
import importlib.util
import json
import os
import shutil
import struct
import sys
import tempfile
import threading
import time
from contextlib import nullcontext
from http.server import BaseHTTPRequestHandler, HTTPServer

ROOT = os.path.abspath(os.path.join(os.path.dirname(__file__), "..", ".."))
DISCERND = os.path.join(ROOT, "discern", "discernd.py")


def load_discernd():
    spec = importlib.util.spec_from_file_location("discernd", DISCERND)
    d = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(d)
    return d


def check(name, cond):
    if not cond:
        raise AssertionError(name)
    print("PASS:", name)


class FakeEnv:
    def begin(self, write=False):
        return nullcontext(None)


class FakeDb:
    adj_npub = "npub"
    adj_ip24 = "ip24"
    adj_npub_db = "npub"
    adj_ip24_db = "ip24"
    rep_npub = "rep_npub"
    rep_ip24 = "rep_ip24"

    def __init__(self):
        self.adj = []
        self.reps = []
        self.logs = []
        self.env = FakeEnv()

    def log_score(self, row, txn=None):
        self.logs.append(row)

    def add_adj(self, db, key, **kw):
        self.adj.append((key, kw))

    def bump_rep(self, db, key, delta, txn=None):
        self.reps.append((key, delta))


class FakeLLM:
    def __init__(self, content):
        self.content = content

    async def chat(self, *a, **kw):
        return self.content


def test_ssrf():
    d = load_discernd()
    check("public ip allowed", d.ssrf_ip_allowed("8.8.8.8"))
    check("loopback blocked", not d.ssrf_ip_allowed("127.0.0.1"))
    check("metadata blocked", not d.ssrf_ip_allowed("169.254.169.254"))
    check("tailnet blocked", not d.ssrf_ip_allowed("100.64.1.2"))
    check("mapped loopback blocked", not d.ssrf_ip_allowed("::ffff:127.0.0.1"))
    check("multicast blocked", not d.ssrf_ip_allowed("224.0.0.1"))
    check("doc range blocked", not d.ssrf_ip_allowed("192.0.2.1"))

    cfg = dict(d.DEF)
    cfg["ssrf_allow_private"] = False
    cfg["max_download_bytes"] = 1024
    pipe = d.ImagePipeline(cfg, FakeDb(), FakeLLM(""), None)
    data, mime = pipe.download("http://127.0.0.1:1/x.jpg")
    check("direct private download blocked", data is None)

    # Pinned resolution: one DNS answer is used for the connection even if
    # a second lookup would return a different (private) address.
    class H(BaseHTTPRequestHandler):
        def do_GET(self):
            body = b"img-bytes"
            self.send_response(200)
            self.send_header("Content-Type", "image/jpeg")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        def log_message(self, *a):
            pass

    srv = HTTPServer(("127.0.0.1", 0), H)
    port = srv.server_address[1]
    t = threading.Thread(target=srv.serve_forever, daemon=True)
    t.start()
    calls = []
    orig_gai = d.socket.getaddrinfo

    def fake_gai(host, p, *a, **kw):
        calls.append(host)
        # Return a public-looking first answer? For allow_private=True we
        # can still verify the connection goes to the returned address.
        return [(2, 1, 6, "", ("127.0.0.1", p))]

    d.socket.getaddrinfo = fake_gai
    try:
        cfg2 = dict(d.DEF)
        cfg2["ssrf_allow_private"] = True
        cfg2["max_download_bytes"] = 1024
        pipe2 = d.ImagePipeline(cfg2, FakeDb(), FakeLLM(""), None)
        data, mime = pipe2.download(f"http://rebind.test:{port}/x.jpg")
        check("pinned download succeeds", data == b"img-bytes" and mime == "image/jpeg")
        check("resolution used once per request", calls.count("rebind.test") == 1)
    finally:
        d.socket.getaddrinfo = orig_gai
        srv.shutdown()


def test_image_score_clamp():
    d = load_discernd()
    cfg = dict(d.DEF)
    cfg["nsfw_multiplier"] = 40.0
    cfg["nsfw_post_1984"] = False
    for content, want_logs in (
        ('{"score": 999, "classification": "nudity", "explanation": "x"}', 1),
        ('{"score": NaN, "classification": "nudity", "explanation": "x"}', 0),
        ('{"score": Infinity, "classification": "nudity", "explanation": "x"}', 0),
        ('{"score": -5, "classification": "nudity", "explanation": "x"}', 0),
    ):
        db = FakeDb()
        pipe = d.ImagePipeline(cfg, db, FakeLLM(content), None)
        pipe.download = lambda url: (b"img", "image/jpeg")
        item = {"url": "http://example.com/a.jpg", "ev_id": "a" * 64,
                "pk": "b" * 64, "ip": "8.8.8.8", "ts": 0}
        asyncio.run(pipe.check(item))
        check(f"image score {content.split(',')[0]} logs={len(db.logs)} want={want_logs}",
              len(db.logs) == want_logs)
        if want_logs:
            check("image score clamped to 10", db.logs[0]["score"] == 10.0)
            check("image cost clamped", db.logs[0]["cost"] == 400)


def test_offer_normalizes_keys():
    d = load_discernd()
    cfg = dict(d.DEF)
    pipe = d.ImagePipeline(cfg, FakeDb(), FakeLLM(""), None)
    ev = {"id": "A" * 64, "pubkey": "B" * 64, "kind": 1,
          "content": "look http://example.com/x.jpg", "tags": []}
    pipe.offer({"ip": "8.8.8.8"}, ev)
    item = pipe.queue.get_nowait()
    check("offer lowercases pubkey", item["pk"] == "b" * 64)
    check("offer lowercases event id", item["ev_id"] == "a" * 64)


class CountingEnv:
    def __init__(self, env):
        self._env = env
        self.writes = 0

    def begin(self, *a, **kw):
        if kw.get("write") or (a and a[0]):
            self.writes += 1
        return self._env.begin(*a, **kw)

    def __getattr__(self, name):
        return getattr(self._env, name)


class WotStub:
    def get(self, pk):
        return 0.0


class UnusedPoster:
    async def post(self, *a, **k):
        return False


def test_single_transaction_writes_and_daily_decay():
    d = load_discernd()
    check("decay default is daily", d.DEF["decay_s"] == 86400.0)
    tmp = tempfile.mkdtemp(prefix="relayops-discernd-txn-")
    try:
        cfg = dict(d.DEF)
        cfg.update({
            "db_path": os.path.join(tmp, "discern.mdb"),
            "feed_path": os.path.join(tmp, "feed.mdb"),
            "wot_path": os.path.join(tmp, "wot-db"),
            "log_dir": os.path.join(tmp, "logs"),
        })
        os.makedirs(cfg["log_dir"], exist_ok=True)
        db = d.Db(cfg["db_path"])
        db.cap = cfg["credit_cap"]
        db.ip24_cap = cfg["ip24_credit_cap"]
        db.env = CountingEnv(db.env)
        text = d.TextPipeline(cfg, db, WotStub(), None, "sys", UnusedPoster().post)
        pk = "11" * 32
        batch = [{"id": "a" * 64, "kind": 1, "content": "probe",
                  "tags": [], "ip": "1.2.3.4"}]
        text.finish(pk, batch, 1.0, "llm")
        check("text finish uses one write transaction", db.env.writes == 1)
        adj = db.get_adj(db.adj_npub, pk.encode())
        check("text finish wrote adj row", adj is not None and adj[1] < 5.0)
        check("text finish wrote text_state", pk in db.load_text_state())
        with db.env._env.begin() as txn:
            check("text finish wrote score_log",
                  txn.stat(db.score_log)["entries"] == 1)

        cfg["nsfw_post_1984"] = False
        pipe = d.ImagePipeline(cfg, db, FakeLLM(
            '{"score": 8, "classification": "nudity", "explanation": "x"}'), None)
        pipe.download = lambda url: (b"img", "image/jpeg")
        item = {"url": "http://example.com/a.jpg", "ev_id": "a" * 64,
                "pk": "22" * 32, "ip": "5.6.7.8", "ts": 0}
        db.env.writes = 0
        asyncio.run(pipe.check(item))
        check("image finding uses one write transaction", db.env.writes == 1)
        check("image finding wrote adj row",
              db.get_adj(db.adj_npub, ("22" * 32).encode()) is not None)

        # A failure after some tables have been updated must roll them all
        # back along with the watermark, so retry does not double-decay.
        before = db.get_adj(db.adj_npub, pk.encode())
        db.set_repfight(bytes.fromhex(pk), -1.0)
        original_decay_rep = db.decay_rep
        def fail_decay_rep(factor, txn):
            raise RuntimeError("injected decay failure")
        db.decay_rep = fail_decay_rep
        try:
            db.apply_decay(cfg, 1000, 4600)
            raise AssertionError("injected failure did not propagate")
        except RuntimeError:
            pass
        check("failed decay rolls back credit", db.get_adj(db.adj_npub, pk.encode()) == before)
        check("failed decay rolls back repfight", db.repfight(bytes.fromhex(pk)) == -1.0)
        check("failed decay leaves watermark unchanged", db.get_meta_u64(b"last_decay") == 0)
        db.decay_rep = original_decay_rep
        db.apply_decay(cfg, 1000, 4600)
        check("successful decay advances watermark", db.get_meta_u64(b"last_decay") == 4600)
        check("successful decay applies credit once",
              db.get_adj(db.adj_npub, pk.encode())[2] == int(before[2] * cfg["credit_decay_hourly"]))
        db.env._env.close()
    finally:
        shutil.rmtree(tmp, ignore_errors=True)


if __name__ == "__main__":
    test_ssrf()
    test_image_score_clamp()
    test_offer_normalizes_keys()
    test_single_transaction_writes_and_daily_decay()
    print("discernd fixes: ALL PASS")
