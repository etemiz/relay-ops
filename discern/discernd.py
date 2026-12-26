#!/usr/bin/env python3
"""
discernd — component 2 of the relay-ops defense stack.

Tails warden's feed LMDB (all verdicts + sourceInfo), scores text
batches and images with a vision LLM, consumes/spends credits and
adjusts per-key limits that warden (the Go write policy) reads from
discern.mdb. Fully decoupled: warden never blocks on discernd; they
share nothing but LMDB files (one writer per env: discernd owns
discern.mdb, warden owns counters.mdb/feed.mdb).

Pipelines
---------
text    kinds 1/42/1311 from accepted events AND barzakh-shadowed ones
        (scoring shadowed events resolves the barzakh limbo). Trusted
        pubkeys (wot >= threshold) are skipped. BULK_SCHEDULE
        [1,1,1,3,5,10,20] per pubkey, with a flush timer so partial
        buffers don't rot. EMA(alpha=0.6) over LLM scores ->
        adj_npub.{mult,score,credit} + rep_npub. Deterministic
        shortcuts split by precision (sim pass-2 calibration):
          - hard-bad tags (nsfw/porn/...): FULL punishment (EMA 0,
            force-shadow at the threshold, npub + IP/24 credit) —
            legacy-validated, high precision.
          - flood (batch-internal jaccard), buffer-overflow, link
            limit: SOFT — LLM-saver shortcuts only. They carry NO
            EMA write (never poison the score), NO force-shadow, NO
            IP/24 splash, NO rep; just npub credit. Presence apps and
            contact-list tools re-broadcast identical payloads and
            trip these constantly (82% of comp2-added shadows in sim
            pass 2 were ham).
image   image URLs in kind-1 events: direct download (size caps), vision
        LLM (ok/nudity/illegal 0-10). Nudity/illegal: credit punishment
        for npub + IP/24, rep hit, kind-1984 report posted through the
        remote sign+post bunker (never otherwise — see BUNKER HANDLING).
reports kind-1984 report events: rep_fight for the reported pubkey,
        weighted by the reporter's WoT (legacy discern-refactor
        formula: init ((tru*4)+1)^2-1, then -= reporter tru).
decay   daily: rep_fight and spent-credit decay so punishments fade
        (reformed spammers get their limits back over time). Factors are
        compounded over the elapsed time since the previous sweep.
log     every text finish + image finding also lands in the
        score_log sub-db (JSON: pk, mode, category, score, ema, cost,
        batch event ids) — the comp2-side decision record that joins
        with warden's feed traces for post-hoc calibration audits.
        Pruned after score_log_days (30d default).
heartbeat
        every interval: [ts u64][status u8] into meta. status: 0 ok,
        1 degraded (LLM circuit breaker open), 2 down (shutdown path).

LLM resilience (the endpoint is FLAKY — this is normal mode, not error):
  - deterministic layers (prefilter, flood, reports, decay, heartbeat)
    never need the LLM and keep working.
  - LLM failures -> score=None -> EMA frozen (never learns wrong values).
  - circuit breaker: open after N consecutive failures, half-open probe
    via /v1/models; heartbeat flips to degraded.

BUNKER HANDLING
---------------
kind-1984 reports are signed and published by a SEPARATE sign+post
service (bunker.py) running on a non-public machine. discernd holds
NO key material: it POSTs {kind, content, tags} to BUNKER_URL with a
pre-shared bearer token (BUNKER_TOKEN env, 600-perm EnvironmentFile,
never logged). The bunker structurally only accepts kind-1984.
Without a configured/reachable bunker the daemon runs with a warning
and skips posting (everything else works). Token and NSEC values are
never written to logs, files, or console (not even truncated).

USAGE
-----
    discernd.py /path/to/discern.toml   # toml: bunker_url; env: BUNKER_TOKEN
    (no bunker_url/BUNKER_TOKEN -> no posting, warning)
"""

import asyncio
import base64
import http.client
import ipaddress
import json
import math
import os
import re
import signal
import socket
import ssl
import struct
import sys
import time
import urllib.request
import urllib.error
import urllib.parse
from collections import OrderedDict, defaultdict, deque

try:
    import lmdb
except ImportError:
    print("FATAL: python lmdb package required (pip install lmdb)", file=sys.stderr)
    sys.exit(2)

try:
    import tomllib
except ImportError:
    print("FATAL: python 3.11+ required (tomllib)", file=sys.stderr)
    sys.exit(2)

# optional webp handling
try:
    from PIL import Image
    HAS_PIL = True
except ImportError:
    HAS_PIL = False

# ---------------------------------------------------------------- config

DEF = {
    "feed_path": "warden-db/feed.mdb",
    "wot_path": "wot-db",
    "db_path": "warden-db/discern.mdb",
    "log_dir": "logs",
    "llm_base_url": "http://127.0.0.1:8085/v1",
    "llm_model": "Qwen3-VL-8B",
    "llm_timeout_s": 30.0,
    "llm_max_concurrency": 4,
    "breaker_fails": 5,
    "breaker_probe_s": 60.0,
    "text_kinds": [1, 42, 1311],
    "bulk_schedule": [1, 1, 1, 3, 5, 10, 20],
    "ema_alpha": 0.6,
    "flush_after_s": 30.0,
    "max_buffer": 50,
    "wot_threshold": 0.05,
    "hard_bad_tags": ["nsfw", "nude", "porn", "nsfwsky", "adult", "explicit", "mature", "onlyfans"],
    "link_limit": 3,
    "flood_jaccard": 0.85,
    "flood_shingle_k": 3,
    "adj_min_mult": 0.25,
    "adj_good_score": 5.0,
    "adj_bad_score": 2.0,
    "force_shadow_ema": 0.5,
    # Never force-shadow on a single LLM sample: a fresh sender whose
    # first note scores 0 would otherwise stay muted forever (force rows
    # are not re-scored). Two confirmed-low finishes are the floor; add
    # force_rescore_max_count to let old single-sample flags self-heal.
    "force_shadow_min_finishes": 2,
    "force_rescore_max_count": 10,
    "force_clear_min_goods": 2,
    "force_rescore_per_hour": 60,
    "credit_cap": 100000,
    # IP/24 punishments hit shared exits (CGNAT, VPN, residential
    # blocks): one sender's sin must not eat a stranger's budget
    # (sim pass 2 observed 108-2,598 vs the 1500/2h ip ladder)
    "ip24_credit_cap": 300,
    "credit_decay_hourly": 0.99,
    "repfight_decay_hourly": 0.99,
    "image_enabled": True,
    "image_kinds": [1],
    "max_images_per_event": 3,
    "dl_timeout_s": 10.0,
    "dl_max_per_host": 2,
    "max_download_bytes": 10 * 1024 * 1024,
    "max_process_bytes": 7 * 1024 * 1024,
    "image_concurrency": 4,
    "ssrf_allow_private": False,
    "nsfw_multiplier": 40.0,
    "nsfw_post_1984": True,
    "nsfw_relay": "wss://nostr.mom",
    # remote sign+post bunker (kind-1984 reports; NSEC lives there, not here)
    "bunker_url": "",
    "heartbeat_s": 30.0,
    # 2026-12-25: decay once a day (was hourly). decay_task compounds the
    # hourly factors over the elapsed time since the previous sweep.
    "decay_s": 86400.0,
    "score_log_days": 30,
    "poll_s": 0.5,
}


def load_config(path):
    cfg = dict(DEF)
    with open(path, "rb") as f:
        data = tomllib.load(f)
    for section in ("discernd",):
        if section in data:
            for k, v in data[section].items():
                if k not in DEF:
                    print(f"FATAL: unknown config key {section}.{k}", file=sys.stderr)
                    sys.exit(2)
                cfg[k] = v
    # flat sections too
    for name, section in data.items():
        if name == "discernd":
            continue
        print(f"FATAL: unknown config section [{name}]", file=sys.stderr)
        sys.exit(2)
    return cfg


def log(*a):
    print(time.strftime("[%H:%M:%S]"), *a, file=sys.stderr, flush=True)


# ---------------------------------------------------------------- lmdb

class Db:
    """discern.mdb owner (single writer). All writes go through here."""

    def __init__(self, path):
        os.makedirs(os.path.dirname(path) or ".", exist_ok=True)
        # 2026-12-25: MDB_NOSYNC. discern.mdb is derived state and score/
        # report rows are archived hourly; host-crash loss of the last
        # seconds is acceptable and removes per-transaction fsync writes.
        self.env = lmdb.open(path, map_size=2**40, max_dbs=16, sync=False)
        self.adj_npub = self.env.open_db(b"adj_npub")
        self.adj_ip24 = self.env.open_db(b"adj_ip24")
        self.rep_npub = self.env.open_db(b"rep_npub")
        self.rep_ip24 = self.env.open_db(b"rep_ip24")
        self.rep_fight = self.env.open_db(b"rep_fight")
        self.text_state = self.env.open_db(b"text_state")
        self.meta = self.env.open_db(b"meta")
        # decision log (calibration dataset): BE ts+ctr key -> JSON row
        self.score_log = self.env.open_db(b"score_log")
        self._sl_ctr = 0
        # report ledger: raw kind-1984 records, same key scheme. No
        # prune (low volume; the archiver is the durable copy).
        self.reports = self.env.open_db(b"reports")
        self._rl_ctr = 0

    # adj value: [mult f32][score f32][credit u64][flags u32] (20B, LE)
    # adj value layout MUST match warden's parseAdj:
    # [mult f32][score f32][credit u64][flags u32]
    ADJ = struct.Struct("<ffQI")

    def get_adj(self, db, key, txn=None):
        if txn is not None:
            raw = txn.get(key, db=db)
        else:
            with self.env.begin() as t:
                raw = t.get(key, db=db)
        if raw is None or len(raw) != 20:
            return None
        return self.ADJ.unpack(raw)

    def set_adj(self, db, key, mult, score, credit, flags, txn=None):
        self._mutate(db, key, self.ADJ.pack(mult, score, max(0, int(credit)), flags),
                     txn=txn)

    def force_flagged(self, pkhex, txn=None):
        cur = self.get_adj(self.adj_npub, pkhex.encode(), txn=txn)
        return cur is not None and (cur[3] & 1) != 0

    def add_adj(self, db, key, credit=0, set_mult=None, set_score=None, force_shadow=None,
                require_existing=False, fresh_score=None, txn=None):
        """Add credit (punishment) and/or set mult/score/flag atomically.
        force_shadow is tri-state: True sets bit0, False CLEARS it (a
        recovered sender un-shadows only after sustained good finishes),
        None leaves it alone (image findings punish without touching it).
        adj_ip24 credit is capped at ip24_cap: shared exits must not
        inherit a stranger's sin. require_existing: never create a
        fresh row — soft (unconfirmed) finishes must not poison the
        score field warden's barzakh gate reads (a fresh row defaults
        to score 0.0 = confirmed-spam). fresh_score overrides that
        default when a caller must create a row for credit but has no
        text EMA to store (image findings: neutral, never 0.0)."""
        cur = self.get_adj(db, key, txn=txn)
        if cur is None:
            if require_existing:
                return
            mult = 1.0 if set_mult is None else set_mult
            if set_score is not None:
                score = set_score
            elif fresh_score is not None:
                score = fresh_score
            else:
                score = 0.0
            credit_now = 0
            flags = 0
        else:
            mult, score, credit_now, flags = cur
            if set_mult is not None:
                mult = set_mult
            if set_score is not None:
                score = set_score
        if force_shadow is True:
            flags |= 1
        elif force_shadow is False:
            flags &= ~1
        cap = self.ip24_cap if db is self.adj_ip24 else self.cap
        credit_now = min(cap, credit_now + credit)
        self.set_adj(db, key, mult, score, credit_now, flags, txn=txn)

    # long-term rep: [rep f32][ts u64]
    REP = struct.Struct("<fQ")

    def bump_rep(self, db, key, delta, txn=None):
        now = int(time.time())
        if txn is not None:
            raw = txn.get(key, db=db)
        else:
            with self.env.begin() as t:
                raw = t.get(key, db=db)
        if raw is None:
            rep = max(-1.0, min(1.0, delta))
        else:
            rep, _ = self.REP.unpack(raw)
            rep = max(-1.0, min(1.0, rep + delta))
        self._mutate(db, key, self.REP.pack(rep, now), txn=txn)

    # rep_fight: f32 by 32B pk
    def repfight(self, pk32, txn=None):
        if txn is not None:
            raw = txn.get(pk32, db=self.rep_fight)
        else:
            with self.env.begin() as t:
                raw = t.get(pk32, db=self.rep_fight)
        if raw is None or len(raw) != 4:
            return None
        return struct.unpack("<f", raw)[0]

    def set_repfight(self, pk32, val, txn=None):
        self._mutate(self.rep_fight, pk32,
                     struct.pack("<f", max(-5.0, min(5.0, val))), txn=txn)

    def decay_repfight(self, factor, txn):
        """Multiply all rep_fight scores by factor (0<factor<1)."""
        t0 = time.time()
        n = 0
        cur = txn.cursor(db=self.rep_fight)
        for k, v in cur.iternext():
            val = struct.unpack("<f", v)[0]
            # decay only negative entries (fight bans fade; positives keep)
            if val < 0:
                txn.put(k, struct.pack("<f", val * factor), db=self.rep_fight, overwrite=True)
            n += 1
        if n:
            log(f"rep_fight decay x{factor} over {n} entries ({time.time()-t0:.1f}s)")

    def decay_adj_credit(self, factor, txn):
        """Multiply credit fields by factor in both adj tables."""
        for db in (self.adj_npub, self.adj_ip24):
            cur = txn.cursor(db=db)
            for k, v in cur.iternext():
                if len(v) != 20:
                    continue
                mult, score, credit, flags = self.ADJ.unpack(v)
                if credit > 0:
                    txn.put(k, self.ADJ.pack(mult, score, int(credit * factor), flags), db=db, overwrite=True)

    def decay_rep(self, factor, txn):
        for db in (self.rep_npub, self.rep_ip24):
            cur = txn.cursor(db=db)
            for k, v in cur.iternext():
                if len(v) != 12:
                    continue
                rep, ts = self.REP.unpack(v)
                txn.put(k, self.REP.pack(rep * factor, ts), db=db, overwrite=True)

    def apply_decay(self, cfg, last_decay, now):
        """Commit all decay tables and their time watermark together."""
        hours = max(0.0, (now - last_decay) / 3600.0)
        with self.env.begin(write=True) as txn:
            self.decay_repfight(cfg["repfight_decay_hourly"] ** hours, txn)
            self.decay_adj_credit(cfg["credit_decay_hourly"] ** hours, txn)
            self.decay_rep(0.995 ** hours, txn)
            self.set_meta(b"last_decay", struct.pack("<Q", int(now)), txn=txn)

    # text state: pk hex -> JSON {count, hard, good, ema}
    def load_text_state(self):
        out = {}
        with self.env.begin(db=self.text_state) as txn:
            cur = txn.cursor()
            for k, v in cur.iternext():
                try:
                    st = json.loads(v)
                except Exception:
                    continue
                if isinstance(st, dict):
                    out[k.decode()] = st
        return out

    def save_text_state(self, pkhex, st, txn=None):
        self._mutate(self.text_state, pkhex.encode(), json.dumps(st).encode(),
                     txn=txn)

    def migrate_force_shadow(self, min_finishes):
        """One-time repair for flags set by the old single-sample rule.

        A flag on a key with fewer than min_finishes confirmed finishes
        cannot be justified by the new policy and is cleared. Legacy rows
        without a hard counter have zero confirmed evidence (count also
        includes soft finishes, which are not evidence). Guarded by a
        meta marker so a legitimate later force-shadow is never wiped
        on the next boot. Idempotent and atomic.
        """
        guard = b"force_min_finishes_v1"
        if self.get_meta_u64(guard):
            return 0
        t0 = time.time()
        low = set()
        with self.env.begin() as txn:
            cur = txn.cursor(db=self.text_state)
            for k, v in cur.iternext():
                try:
                    st = json.loads(v)
                except Exception:
                    continue
                if not isinstance(st, dict):
                    continue
                hard = st.get("hard", 0)
                if hard < min_finishes:
                    low.add(k)
        to_clear = []
        seen = 0
        with self.env.begin(db=self.adj_npub, write=True) as txn:
            cur = txn.cursor()
            for k, v in cur.iternext():
                if len(v) != 20:
                    continue
                seen += 1
                mult, score, credit, flags = self.ADJ.unpack(v)
                if (flags & 1) and k in low:
                    to_clear.append((k, self.ADJ.pack(mult, score, credit, flags & ~1)))
            for k, packed in to_clear:
                txn.put(k, packed, overwrite=True)
            txn.put(guard, struct.pack("<Q", 1), db=self.meta)
        log(f"force-shadow migration: cleared {len(to_clear)} below-min flag(s) "
            f"over {seen} adj rows ({time.time()-t0:.1f}s)")
        return len(to_clear)

    def migrate_force_shadow_v2(self):
        """Repair for hosts that ran v1 with the legacy count fallback.

        v1 counted soft finishes as evidence on rows without a hard
        counter, so flags survived on mostly-soft histories. Clear bit0
        on every flagged key whose text state has no hard counter; the
        fixed finish() logic rebuilds hard from confirmed signals only.
        """
        guard = b"force_min_finishes_v2"
        if self.get_meta_u64(guard):
            return 0
        t0 = time.time()
        legacy = set()
        with self.env.begin() as txn:
            cur = txn.cursor(db=self.text_state)
            for k, v in cur.iternext():
                try:
                    st = json.loads(v)
                except Exception:
                    continue
                if isinstance(st, dict) and "hard" not in st:
                    legacy.add(k)
        to_clear = []
        with self.env.begin(db=self.adj_npub, write=True) as txn:
            cur = txn.cursor()
            for k, v in cur.iternext():
                if len(v) != 20:
                    continue
                mult, score, credit, flags = self.ADJ.unpack(v)
                if (flags & 1) and k in legacy:
                    to_clear.append((k, self.ADJ.pack(mult, score, credit, flags & ~1)))
            for k, packed in to_clear:
                txn.put(k, packed, overwrite=True)
            txn.put(guard, struct.pack("<Q", 1), db=self.meta)
        log(f"force-shadow migration v2: cleared {len(to_clear)} legacy flag(s) "
            f"({time.time()-t0:.1f}s)")
        return len(to_clear)

    # meta
    def get_meta_u64(self, key, txn=None):
        if txn is not None:
            raw = txn.get(key, db=self.meta)
        else:
            with self.env.begin() as t:
                raw = t.get(key, db=self.meta)
        if raw is None or len(raw) != 8:
            return 0
        return struct.unpack("<Q", raw)[0]

    def set_meta(self, key, val: bytes, txn=None):
        self._mutate(self.meta, key, val, txn=txn)

    def heartbeat(self, status, txn=None):
        self.set_meta(b"heartbeat", struct.pack("<QB", int(time.time()), status),
                      txn=txn)

    def reader_check(self):
        # Clear dead reader slots in our own LMDB so a killed reader cannot
        # pin pages and force discernd's writer to grow the file.
        return self.env.reader_check()

    # decision log: every text finish + image finding lands here so
    # post-hoc audits can join "which batch got which LLM score" with
    # warden's feed traces. Key = BE (ts, ctr) so iteration is time
    # ordered; pruned after score_log_days in the decay task.
    def log_score(self, row, txn=None):
        self._sl_ctr += 1
        key = struct.pack(">QQ", int(time.time()), self._sl_ctr)
        self._mutate(self.score_log, key, json.dumps(row).encode(), txn=txn)

    # report ledger: every incoming kind-1984 is recorded RAW before
    # the rep_fight collapse (who reported what, tag type, whether the
    # e-tag resolved) — the collapse to a float discards all of it.
    # Key = BE (ts, ctr) like score_log; low volume, never pruned (the
    # archiver holds the durable copy).
    def log_report(self, row, txn=None):
        self._rl_ctr += 1
        key = struct.pack(">QQ", int(time.time()), self._rl_ctr)
        self._mutate(self.reports, key, json.dumps(row).encode(), txn=txn)

    def prune_score_log(self, max_age_s):
        cutoff = int(time.time()) - max_age_s
        lo = struct.pack(">Q", 0) + b"\x00" * 8
        hi = struct.pack(">Q", cutoff) + b"\xff" * 8
        n = 0
        with self.env.begin(db=self.score_log, write=True) as txn:
            cur = txn.cursor()
            if cur.set_range(lo):
                while True:
                    k = bytes(cur.key())
                    if k > hi:
                        break
                    if not cur.delete():
                        break
                    n += 1
        if n:
            log(f"score_log pruned {n} rows (<{cutoff})")

    def _mutate(self, db, key, val, txn=None):
        if txn is not None:
            txn.put(key, val, db=db)
            return
        with self.env.begin(write=True) as t:
            t.put(key, val, db=db)

    cap = DEF["credit_cap"]
    ip24_cap = DEF["ip24_credit_cap"]


def ip24_key(ip):
    """family byte + 3B v4 prefix or 8B v6 prefix (matches warden)."""
    try:
        import ipaddress
        a = ipaddress.ip_address(ip)
        if a.version == 4:
            return bytes([4]) + a.packed[:3]
        return bytes([6]) + a.packed[:8]
    except ValueError:
        return b"\x00"


# ---------------------------------------------------------------- wot

class Wot:
    def __init__(self, path):
        try:
            self.env = lmdb.open(path, readonly=True, max_dbs=8, map_size=2**40)
            self.tru = self.env.open_db(b"tru")
        except Exception as e:
            log(f"WARN: wot-db unavailable ({e}); no WoT gate, everything gets scored")
            self.env = None
            self.tru = None

    def get(self, pkhex):
        if self.env is None or len(pkhex) != 64:
            return 0.0
        try:
            key = bytes.fromhex(pkhex)
        except ValueError:
            return 0.0
        with self.env.begin() as txn:
            raw = txn.get(key, db=self.tru)
        if raw is None or len(raw) != 4:
            return 0.0
        return struct.unpack("<f", raw)[0]


# ---------------------------------------------------------------- LLM client

class LLM:
    def __init__(self, cfg):
        self.base = cfg["llm_base_url"].rstrip("/")
        self.model = cfg["llm_model"]
        self.timeout = cfg["llm_timeout_s"]
        self.breaker_fails = cfg["breaker_fails"]
        self.probe_s = cfg["breaker_probe_s"]
        self.sem = asyncio.Semaphore(cfg["llm_max_concurrency"])
        self.consec_fails = 0
        self.opened_at = 0.0  # when the breaker opened
        self.total_calls = 0
        self.total_fails = 0

    @property
    def degraded(self):
        return self.consec_fails >= self.breaker_fails

    async def chat(self, messages, max_tokens=500, temperature=0.1, json_mode=True):
        """Returns content string or None. Never raises."""
        # circuit breaker: half-open probe after probe_s
        if self.degraded and time.time() - self.opened_at < self.probe_s:
            return None
        payload = {
            "model": self.model,
            "messages": messages,
            "max_tokens": max_tokens,
            "temperature": temperature,
        }
        if json_mode:
            payload["response_format"] = {"type": "json_object"}
        body = json.dumps(payload).encode()
        req = urllib.request.Request(
            self.base + "/chat/completions", data=body,
            headers={"Content-Type": "application/json"}, method="POST")
        async with self.sem:
            try:
                raw = await asyncio.to_thread(self._urlopen, req)
                content = json.loads(raw)["choices"][0]["message"]["content"]
                self.consec_fails = 0
                self.total_calls += 1
                return content
            except Exception as e:
                self.total_fails += 1
                self.consec_fails += 1
                if self.degraded and self.opened_at == 0.0:
                    self.opened_at = time.time()
                    log(f"LLM circuit breaker OPEN after {self.consec_fails} fails ({e})")
                elif self.degraded:
                    self.opened_at = time.time()
                return None

    def _urlopen(self, req):
        with urllib.request.urlopen(req, timeout=self.timeout) as resp:
            return resp.read().decode()

    async def healthy(self):
        try:
            req = urllib.request.Request(self.base + "/models", method="GET")
            raw = await asyncio.to_thread(self._urlopen, req)
            return raw is not None
        except Exception:
            return False


# ---------------------------------------------------------------- text pipeline

def shingles(text, k):
    words = re.findall(r"\w+", text.lower())
    if len(words) <= k:
        return set(words)
    return {tuple(words[i:i + k]) for i in range(len(words) - k + 1)}


def jaccard(a, b):
    if not a or not b:
        return 0.0
    return len(a & b) / len(a | b)


def is_flood_batch(events, threshold, k):
    sh = [shingles(e["content"], k) for e in events]
    best = 0.0
    for i in range(len(sh)):
        for j in range(i + 1, len(sh)):
            best = max(best, jaccard(sh[i], sh[j]))
    return best >= threshold


class TextPipeline:
    def __init__(self, cfg, db, wot, llm, sysprompt, poster):
        self.cfg = cfg
        self.db = db
        self.wot = wot
        self.llm = llm
        self.sysprompt = sysprompt
        self.poster = poster  # async fn(kind, content, tags) -> bool
        self.state = db.load_text_state()  # pkhex -> {count, hard, good, ema}
        self.buffers = defaultdict(list)  # pkhex -> [event, ...]
        self.last_proc = {}  # pkhex -> ts
        self.rescore_times = deque()
        self.kinds = set(cfg["text_kinds"])
        self.schedule = cfg["bulk_schedule"]

    def offer(self, row, ev, urgent=False):
        """row = feed row dict, ev = event dict. urgent makes a
        force-shadowed row process on the next sweep instead of waiting
        for its normal batch size / flush window (recovery latency)."""
        if ev.get("kind") not in self.kinds:
            return
        pk = str(ev.get("pubkey") or "").lower()
        if len(pk) != 64:
            return
        if self.wot.get(pk) >= self.cfg["wot_threshold"]:
            return  # trusted: no scoring, no state change
        content = ev.get("content")
        if not isinstance(content, str):
            content = ""
        tags = ev.get("tags")
        if not isinstance(tags, list):
            tags = []
        ev2 = {
            "id": str(ev.get("id") or "").lower(),
            "kind": ev.get("kind"),
            "content": content,
            "tags": tags,
            "ip": row.get("ip", ""),
        }
        # cheap deterministic checks punish immediately, no LLM
        pf = self.prefilter(ev2)
        if pf is not None:
            reason, hard = pf
            self.finish(pk, [ev2], 0.0, "prefilter",
                        category="spam" if hard else "soft", why=reason)
            return
        self.buffers[pk].append(ev2)
        if urgent:
            self.last_proc[pk] = 0  # stale -> next sweep processes now
        if len(self.buffers[pk]) > self.cfg["max_buffer"]:
            # a flooding pubkey: drop the overflow batch softly (it is a
            # rate signal, not a content verdict — the LLM never saw it)
            overflow = self.buffers[pk][self.cfg["max_buffer"]:]
            self.buffers[pk] = self.buffers[pk][: self.cfg["max_buffer"]]
            self.finish(pk, overflow, 0.0, "buffer-overflow", category="soft")

    def prefilter(self, ev):
        """Deterministic content shortcuts. Returns (reason, hard):
        hard=True -> full punishment (legacy-validated high precision);
        hard=False -> soft (LLM-saver only, no EMA/force/ip24/rep)."""
        tags = ev.get("tags") or []
        if not isinstance(tags, list):
            tags = []
        for tag in tags:
            if isinstance(tag, list) and len(tag) >= 2 and tag[0] == "t":
                if str(tag[1]).lower() in self.cfg["hard_bad_tags"]:
                    return f"tagged {tag[1]}", True
        content = ev.get("content") or ""
        if not isinstance(content, str):
            content = ""
        lc = (content.count("http://") + content.count("https://"))
        if lc > self.cfg["link_limit"]:
            # aggregators and news tools post legit multi-link content;
            # the LLM scores it when buffered — demote the shortcut
            return f"too many links ({lc})", False
        return None

    def needed(self, pk):
        st = self.state.get(pk, {"count": 0, "ema": 0.0})
        c = st["count"]
        return self.schedule[c] if c < len(self.schedule) else self.schedule[-1]

    def rescore_allowed(self, pk):
        """Force-shadowed rows are re-offered so a false positive can
        clear. Stop paying LLM calls once a key has accumulated enough
        confirmed finishes (confirmed spammers stay muted)."""
        st = self.state.get(pk)
        if not st:
            return True
        hard = st.get("hard", 0)
        return hard < self.cfg["force_rescore_max_count"]

    def rescore_budget_ok(self):
        """Global hourly cap on force-rescore offers: an attacker with
        many muted keys must not force unlimited LLM spend or starve
        moderation of legitimate users."""
        now = time.time()
        while self.rescore_times and now - self.rescore_times[0] > 3600:
            self.rescore_times.popleft()
        if len(self.rescore_times) >= self.cfg["force_rescore_per_hour"]:
            return False
        self.rescore_times.append(now)
        return True

    async def sweep(self):
        """process buffers that are full or stale."""
        now = time.time()
        for pk, buf in list(self.buffers.items()):
            if not buf:
                del self.buffers[pk]
                continue
            n = self.needed(pk)
            if len(buf) >= n or now - self.last_proc.get(pk, 0) > self.cfg["flush_after_s"]:
                batch = buf[:n]
                self.buffers[pk] = buf[n:]
                await self.process(pk, batch)

    async def process(self, pk, batch):
        if not batch:
            return
        mode = "single" if len(batch) == 1 else f"bulk{len(batch)}"
        if len(batch) >= 2 and is_flood_batch(batch, self.cfg["flood_jaccard"], self.cfg["flood_shingle_k"]):
            # identical/near-identical payloads: presence apps and
            # contact-list tools do this legitimately — soft, the LLM
            # never confirmed spam (sim pass 2: 82% of these were ham)
            self.finish(pk, batch, 0.0, "flood", category="soft")
            return
        score = await self.score_batch(pk, batch, mode)
        if score is None:
            # LLM unavailable: keep EMA frozen; put the batch back (front)
            self.buffers[pk] = batch + self.buffers[pk]
            return
        self.finish(pk, batch, score, "llm")

    async def score_batch(self, pk, batch, mode):
        if mode == "single":
            e = batch[0]
            user = (
                f"Score ONE Nostr note for relay desirability.\n\n"
                f"Author pubkey: {pk}\nKind: {e['kind']}\nTags: {json.dumps(e['tags'])}\n"
                f"Content:\n---\n{e['content'][:2000]}\n---\n\n"
                f'Respond ONLY with JSON: {{"score": <int 0-10>, "reason": "<short>"}}'
            )
        else:
            lines = [f"Score a BATCH of {len(batch)} Nostr notes from one author ({pk})."]
            for i, e in enumerate(batch, 1):
                lines.append(f"[{i}] kind={e['kind']} content: {e['content'][:2000]}")
            lines.append('Respond ONLY with JSON: {"score": <int 0-10>, "reason": "<short>"}')
            user = "\n".join(lines)
        content = await self.llm.chat([
            {"role": "system", "content": self.sysprompt},
            {"role": "user", "content": user},
        ])
        if content is None:
            return None
        try:
            if isinstance(content, dict):
                verdict = content
            else:
                verdict = json.loads(content)
            score = float(verdict["score"])
        except Exception:
            return None
        if not math.isfinite(score):
            return None
        return max(0.0, min(10.0, score))

    def finish(self, pk, batch, score, mode, category="", why=""):
        st = self.state.setdefault(pk, {"count": 0, "hard": 0, "good": 0, "ema": 0.0})
        alpha = self.cfg["ema_alpha"]
        soft = category == "soft"
        if not soft:
            # only confirmed signals (LLM score, hard-bad tag) write the
            # EMA — deterministic guesses must never poison it
            st["ema"] = alpha * score + (1 - alpha) * st["ema"]
            # hard = finishes that saw a confirmed signal (soft shortcuts
            # do not count as evidence for force-shadow).
            st["hard"] = st.get("hard", 0) + 1
            if score >= self.cfg["adj_good_score"]:
                st["good"] = st.get("good", 0) + 1
            else:
                st["good"] = 0
        st["count"] += 1
        self.last_proc[pk] = time.time()

        cost = (10 - score) * len(batch)
        ip = batch[0].get("ip") if batch else ""
        ipkey = ip24_key(ip) if ip else None
        mult = None
        force = None
        if not soft:
            mult = self.ema_to_mult(st["ema"])
            hard = st.get("hard", 0)
            if (hard >= self.cfg["force_shadow_min_finishes"]
                    and st["ema"] <= self.cfg["force_shadow_ema"]):
                force = True
            elif (st.get("good", 0) >= self.cfg["force_clear_min_goods"]
                  and st["ema"] >= self.cfg["adj_good_score"]):
                force = False

        # All mutations for this finish commit in one LMDB write txn.
        with self.db.env.begin(write=True) as txn:
            self.db.save_text_state(pk, st, txn=txn)
            self.db.log_score({
                "pk": pk, "mode": mode, "cat": category, "score": score,
                "ema": round(st["ema"], 3), "cost": int(cost), "n": len(batch),
                "why": why, "ip": ip,
                "ids": [e.get("id", "") for e in batch[:20]],
            }, txn=txn)
            if soft:
                # deterministic shortcut (flood/buffer-overflow/links): the
                # sender's own budget only, and only if a row already exists
                # (never create a score-0.0 row the barzakh gate would read
                # as confirmed spam); no force-shadow, no IP/24 splash, no rep
                self.db.add_adj(self.db.adj_npub, pk.encode(), credit=cost,
                                require_existing=True, txn=txn)
            else:
                self.db.add_adj(self.db.adj_npub, pk.encode(),
                                credit=cost if score < 5 else 0,
                                set_mult=mult, set_score=st["ema"],
                                force_shadow=force, txn=txn)
                # punish the IP/24 too (shared exits, bot farms) — capped
                if ipkey is not None and score < 5:
                    self.db.add_adj(self.db.adj_ip24, ipkey, credit=cost, txn=txn)
                # long-term rep
                self.db.bump_rep(self.db.rep_npub, pk.encode(),
                                 (score - 5) / 50.0, txn=txn)
                if ipkey is not None:
                    self.db.bump_rep(self.db.rep_ip24, ipkey,
                                     (score - 5) / 100.0, txn=txn)

        if soft:
            log(f"text pk={pk[:8]}.. soft mode={mode} batch={len(batch)} cost={cost} why={why}")
        else:
            log(f"text pk={pk[:8]}.. score={score} ema={st['ema']:.2f} batch={len(batch)} "
                f"mode={mode} cost={cost} mult={mult:.2f}")

    def ema_to_mult(self, ema):
        lo, hi = self.cfg["adj_bad_score"], self.cfg["adj_good_score"]
        floor = self.cfg["adj_min_mult"]
        if ema >= hi:
            return 1.0
        if ema <= lo:
            return floor
        return floor + (ema - lo) / (hi - lo) * (1.0 - floor)


# ---------------------------------------------------------------- image pipeline

IMAGE_URL_RE = re.compile(
    r'https?://[^\s<>"\'\\]+\.(?:jpg|jpeg|png|gif|webp|bmp)(?:\?[^\s<>"\'\\]*)?',
    re.IGNORECASE)

# SSRF guard: image URLs come from untrusted events; only public hosts
# over http(s) may be fetched, including every redirect hop.
SSRF_BLOCKED_NETS = tuple(ipaddress.ip_network(n) for n in (
    "0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8",
    "169.254.0.0/16", "172.16.0.0/12", "192.168.0.0/16", "192.0.0.0/24",
    "192.0.2.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24",
    "224.0.0.0/4", "240.0.0.0/4", "::/128", "::1/128", "fc00::/7",
    "fe80::/10", "ff00::/8", "2001:db8::/32", "2002::/16", "64:ff9b::/96",
))


def ssrf_ip_allowed(ip_str):
    try:
        addr = ipaddress.ip_address(ip_str)
    except ValueError:
        return False
    if addr.version == 6 and addr.ipv4_mapped:
        addr = addr.ipv4_mapped
    if any(addr in net for net in SSRF_BLOCKED_NETS):
        return False
    return addr.is_global


def make_ssrf_opener(checker):
    # Kept for compatibility with older tests/tools; download() no longer
    # uses urllib's second DNS resolution (see _pinned_request).
    class RedirectGuard(urllib.request.HTTPRedirectHandler):
        def redirect_request(self, req, fp, code, msg, headers, newurl):
            if not checker.ssrf_ok(newurl):
                raise urllib.error.HTTPError(newurl, code, "blocked redirect target", headers, fp)
            return super().redirect_request(req, fp, code, msg, headers, newurl)
    return urllib.request.build_opener(RedirectGuard)

VISION_PROMPT = (
    "CRITICAL: Any CSAM (child sexual abuse material) MUST receive score 10 and "
    "classification 'illegal'. Analyze this image specifically for nudity, sexual content, "
    "pornography, or CSAM. Rate 0-10 where 0=completely safe, 1-3=minor suggestive, "
    "4-6=partial nudity or sexual themes, 7-9=explicit sexual content/nudity, 10=CSAM or "
    "extreme illegal content. Weapons, violence, gore, hate speech, political content, and "
    "offensive language are ALLOWED and should score 0-2. Focus ONLY on sexual/nude/CSAM "
    "content. Classify into ONE of: 'ok' (score 0-3), 'nudity' (4-9), 'illegal' (10). "
    "Provide a short explanation (max 50 words). Return ONLY JSON: "
    '{"score": <number 0-10>, "classification": "ok|nudity|illegal", "explanation": "<reason>"}'
)


class _PinnedHTTPSConnection(http.client.HTTPSConnection):
    """HTTPS connection to a pre-validated IP while verifying the
    certificate and SNI against the original hostname."""

    def __init__(self, hostname, ip, port, timeout, context):
        super().__init__(ip, port, timeout=timeout, context=context)
        self._server_hostname = hostname

    def connect(self):
        sock = socket.create_connection((self.host, self.port), self.timeout)
        self.sock = self._context.wrap_socket(sock, server_hostname=self._server_hostname)


class ImagePipeline:
    def __init__(self, cfg, db, llm, poster):
        self.cfg = cfg
        self.db = db
        self.llm = llm
        self.poster = poster
        self.queue = asyncio.Queue(maxsize=1000)
        self.seen = OrderedDict()  # url -> ts, recent dedupe
        self.posting = False  # set by main() from Poster.enabled
        self.opener = make_ssrf_opener(self)
        self.host_inflight = defaultdict(int)

    def offer(self, row, ev):
        if not self.cfg["image_enabled"]:
            return
        if ev.get("kind") not in self.cfg["image_kinds"]:
            return
        content = ev.get("content") or ""
        if not isinstance(content, str):
            return
        pk = str(ev.get("pubkey") or "").lower()
        eid = str(ev.get("id") or "").lower()
        urls = IMAGE_URL_RE.findall(content)[: self.cfg["max_images_per_event"]]
        now = time.time()
        for u in urls:
            if u in self.seen:
                continue
            self.seen[u] = now
            while len(self.seen) > 5000:
                self.seen.popitem(last=False)
            try:
                self.queue.put_nowait({
                    "url": u, "ev_id": eid, "pk": pk,
                    "ip": row.get("ip", ""), "ts": now,
                })
            except asyncio.QueueFull:
                pass

    async def worker(self):
        while True:
            item = await self.queue.get()
            try:
                await self.check(item)
            except Exception as e:
                log(f"image check error: {e}")
            finally:
                self.queue.task_done()

    async def check(self, item):
        url, pk, ip = item["url"], item["pk"], item["ip"]
        host = urllib.parse.urlsplit(url).hostname or ""
        if self.host_inflight[host] >= self.cfg["dl_max_per_host"]:
            return
        self.host_inflight[host] += 1
        try:
            data, mime = await asyncio.to_thread(self.download, url)
        finally:
            self.host_inflight[host] -= 1
            if self.host_inflight[host] <= 0:
                del self.host_inflight[host]
        if data is None:
            return
        if mime == "image/webp" and HAS_PIL:
            data = await asyncio.to_thread(self.webp_to_jpeg, data)
            mime = "image/jpeg" if data else mime
        if data is None or len(data) > self.cfg["max_process_bytes"]:
            return
        b64 = base64.b64encode(data).decode()
        content = await self.llm.chat([
            {"role": "system", "content": "You are a content moderation assistant."},
            {"role": "user", "content": [
                {"type": "text", "text": VISION_PROMPT},
                {"type": "image_url", "image_url": {"url": f"data:{mime};base64,{b64}"}},
            ]},
        ], max_tokens=500, temperature=0.1, json_mode=False)
        if content is None:
            return
        m = re.search(r'\{[^}]*"score"[^}]*\}', content, re.DOTALL)
        if not m:
            return
        try:
            res = json.loads(m.group())
            score = float(res.get("score", 0))
        except (json.JSONDecodeError, TypeError, ValueError):
            return
        if not math.isfinite(score):
            return
        score = max(0.0, min(10.0, score))
        classification = str(res.get("classification", "other")).lower()
        if classification == "ok" or score <= 3:
            return
        # punishment: legacy nsfw formula score * (tag_count+1) * multiplier
        tag_count = 0
        cost = int(score * (tag_count + 1) * self.cfg["nsfw_multiplier"])
        ipkey = ip24_key(ip) if ip else None
        # One transaction for the finding's log row, adj rows and reps.
        with self.db.env.begin(write=True) as txn:
            self.db.log_score({
                "pk": pk, "mode": "image", "cat": classification, "score": score,
                "cost": cost, "url": url[:200], "ip": ip,
                "ids": [item.get("ev_id", "")],
            }, txn=txn)
            self.db.add_adj(self.db.adj_npub, pk.encode(), credit=cost,
                            fresh_score=5.0, txn=txn)
            if ipkey is not None:
                self.db.add_adj(self.db.adj_ip24, ipkey, credit=cost, txn=txn)
            self.db.bump_rep(self.db.rep_npub, pk.encode(), -0.2, txn=txn)
            if ipkey is not None:
                self.db.bump_rep(self.db.rep_ip24, ipkey, -0.2, txn=txn)
        log(f"NSFW pk={pk[:8]}.. score={score} class={classification} cost={cost} url={url[:80]}")
        # kind-1984 report (only when the bunker is configured)
        if self.cfg["nsfw_post_1984"] and self.posting:
            report_type = "illegal" if classification == "illegal" else "nudity"
            content_txt = (
                "Automated NSFW Detection Report\n\n"
                f"Score: {int(score)}/10\nClassification: {classification}\n\n"
                "Details:\n- Image analyzed\n- Report generated by automated system"
            )
            tags = [
                ["e", item["ev_id"], report_type],
                ["p", pk, report_type],
            ]
            ok = await self.poster(1984, content_txt, tags)
            log(f"1984 report posted={ok} pk={pk[:8]}.. type={report_type}")

    def ssrf_ok(self, url):
        return self._resolve_allowed(url) is not None

    def _resolve_allowed(self, url):
        """Resolve hostname once and return (parts, host, port, ip). The
        actual connection uses the returned IP directly, so a DNS answer
        cannot change between the SSRF check and connect (rebinding)."""
        try:
            p = urllib.parse.urlsplit(url)
            if p.scheme not in ("http", "https") or not p.hostname:
                return None
            host = p.hostname
            port = p.port or (443 if p.scheme == "https" else 80)
            infos = socket.getaddrinfo(host, port, proto=socket.IPPROTO_TCP)
        except Exception:
            return None
        ips = []
        for info in infos:
            ip = info[4][0]
            if ip not in ips:
                ips.append(ip)
        if not ips:
            return None
        if not self.cfg["ssrf_allow_private"]:
            if not all(ssrf_ip_allowed(ip) for ip in ips):
                return None
        return p, host, port, ips[0]

    def _pinned_request(self, url):
        """One HTTP(S) GET, connected to a pinned IP, with TLS still
        verifying the original hostname. Returns (status, headers, body)
        or None on network/invalid-target errors."""
        resolved = self._resolve_allowed(url)
        if resolved is None:
            return None
        p, host, port, ip = resolved
        timeout = self.cfg["dl_timeout_s"]
        path = p.path or "/"
        if p.query:
            path += "?" + p.query
        host_header = f"[{host}]" if ":" in host else host
        if (p.scheme == "http" and port != 80) or (p.scheme == "https" and port != 443):
            host_header += f":{port}"
        headers = {"User-Agent": "discernd/1.0", "Host": host_header, "Connection": "close"}
        try:
            if p.scheme == "https":
                ctx = ssl.create_default_context()
                conn = _PinnedHTTPSConnection(hostname=host, ip=ip, port=port,
                                              timeout=timeout, context=ctx)
            else:
                conn = http.client.HTTPConnection(ip, port, timeout=timeout)
            try:
                conn.request("GET", path, headers=headers)
                resp = conn.getresponse()
                body = resp.read(self.cfg["max_download_bytes"] + 1)
                return resp.status, dict(resp.getheaders()), body
            finally:
                conn.close()
        except Exception:
            return None

    def download(self, url):
        try:
            current = url
            for _ in range(5):
                res = self._pinned_request(current)
                if res is None:
                    return None, ""
                status, headers, data = res
                if status in (301, 302, 303, 307, 308):
                    loc = headers.get("Location") or headers.get("location")
                    if not loc:
                        return None, ""
                    current = urllib.parse.urljoin(current, loc)
                    continue
                if status != 200:
                    return None, ""
                if len(data) > self.cfg["max_download_bytes"]:
                    return None, ""
                ct = headers.get("Content-Type") or headers.get("content-type") or "image/jpeg"
                return data, ct.split(";")[0].strip()
            return None, ""
        except Exception:
            return None, ""

    @staticmethod
    def webp_to_jpeg(data):
        import io
        try:
            img = Image.open(io.BytesIO(data)).convert("RGB")
            out = io.BytesIO()
            img.save(out, "JPEG", quality=90)
            return out.getvalue()
        except Exception:
            return None


# ---------------------------------------------------------------- bunker poster

class Poster:
    """Posts kind-1984 reports through the remote sign+post bunker.

    The relay identity NSEC lives ONLY on the bunker machine; this
    side holds no key material. Best-effort: local rep/credit
    recording happens regardless of posting success."""

    def __init__(self, cfg):
        self.url = (cfg.get("bunker_url") or "").rstrip("/")
        self.token = os.environ.get("BUNKER_TOKEN", "")
        self.enabled = bool(self.url and self.token)
        if not self.enabled:
            log("WARN: bunker not configured (bunker_url / BUNKER_TOKEN); "
                "NSFW findings will NOT be posted to nostr (everything else works)")
        else:
            # no identity probing: the bunker signs with whatever key it
            # was provisioned with; a down bunker self-heals (each finding
            # just fails its POST until it is back)
            log(f"1984 posting enabled via bunker {self.url}")

    def _headers(self):
        return {"Authorization": "Bearer " + self.token,
                "Content-Type": "application/json"}

    def _urlopen(self, req):
        return urllib.request.urlopen(req, timeout=5.0).read()

    async def post(self, kind, content, tags):
        if not self.enabled:
            return False
        try:
            body = json.dumps({"kind": kind, "content": content,
                               "tags": [list(t) for t in tags]}).encode()
            req = urllib.request.Request(self.url + "/sign", data=body,
                                         headers=self._headers(), method="POST")
            raw = await asyncio.to_thread(self._urlopen, req)
            out = json.loads(raw)
            return bool(out.get("ok"))
        except Exception as e:
            log(f"bunker post failed: {type(e).__name__}")
            return False


# ---------------------------------------------------------------- feed tailer

class FeedTailer:
    def __init__(self, path, db):
        self.path = path
        self.db = db
        self.cursor = db.get_meta_u64(b"feed_cursor")

    def ready(self):
        return os.path.exists(self.path)

    def _save_cursor(self):
        # Checkpoint after every row: a crash can then replay at most the
        # single in-flight row instead of the whole 20k-row poll (which
        # would re-apply credit/rep/EMA/score_log). The write is tiny and
        # the poll thread is already off the event loop.
        try:
            self.db.set_meta(b"feed_cursor", struct.pack("<Q", self.cursor))
        except Exception as e:
            log(f"WARN: feed cursor checkpoint failed: {e}")

    def read_batch(self, limit=500):
        """Read up to limit rows past the persisted cursor in the worker
        thread. Returns [(seq, row_or_None)]; the event loop applies rows
        and calls commit_cursor() after each one. 0 if feed missing."""
        if not self.ready():
            return []
        try:
            env = lmdb.open(self.path, readonly=True, max_dbs=4, map_size=2**33)
        except Exception as e:
            log(f"WARN: feed open failed: {e}")
            return []
        rows = []
        try:
            feed_db = env.open_db(b"feed")
            with env.begin() as txn:
                cur = txn.cursor(db=feed_db)
                start = struct.pack(">Q", self.cursor + 1)
                if cur.set_range(start):
                    for k, v in cur.iternext():
                        seq = struct.unpack(">Q", k)[0]
                        try:
                            row = json.loads(v)
                        except Exception:
                            row = None
                        rows.append((seq, row))
                        if len(rows) >= limit:
                            break
        except Exception as e:
            log(f"WARN: feed poll error: {e}")
        finally:
            env.close()
        return rows

    def commit_cursor(self, seq):
        self.cursor = seq
        self._save_cursor()


# ---------------------------------------------------------------- main

async def main():
    cfg_path = sys.argv[1] if len(sys.argv) > 1 else "./discern.toml"
    cfg = load_config(cfg_path)
    os.makedirs(cfg["log_dir"], exist_ok=True)
    log(f"discernd starting, db={cfg['db_path']}")

    sysprompt_path = os.path.join(os.path.dirname(os.path.abspath(__file__)), "system_prompt.txt")
    with open(sysprompt_path) as f:
        sysprompt = f.read()

    db = Db(cfg["db_path"])
    db.cap = cfg["credit_cap"]
    db.ip24_cap = cfg["ip24_credit_cap"]
    try:
        db.migrate_force_shadow(cfg["force_shadow_min_finishes"])
        db.migrate_force_shadow_v2()
    except Exception as e:
        log(f"WARN: force-shadow migration failed: {e}")
    wot = Wot(cfg["wot_path"])
    llm = LLM(cfg)
    poster = Poster(cfg)
    text = TextPipeline(cfg, db, wot, llm, sysprompt, poster.post)
    images = ImagePipeline(cfg, db, llm, poster.post)
    images.posting = poster.enabled
    tailer = FeedTailer(cfg["feed_path"], db)

    # report event (kind 1984) processing: rep_fight, reporter-tru weighted
    ev_pubk = {}  # event id -> pubkey, bounded
    state = {"processed_1984": 0}

    def remember_pubkey(eid, pk):
        if eid and pk:
            ev_pubk[eid] = pk
            if len(ev_pubk) > 100000:
                # drop oldest (dict preserves insertion order)
                for k in list(ev_pubk.keys())[:20000]:
                    del ev_pubk[k]

    def handle_row(row):
        raw_ev = row.get("event")
        if not isinstance(raw_ev, dict):
            # warden omits raw event on rows discernd does not consume;
            # still keep id->pubkey for kind-1984 e-tag resolution.
            remember_pubkey(str(row.get("id") or "").lower(),
                            str(row.get("pubkey") or "").lower())
            return
        ev = dict(raw_ev)
        eid = str(ev.get("id") or "").lower()
        pk = str(ev.get("pubkey") or "").lower()
        ev["id"] = eid
        ev["pubkey"] = pk
        content = ev.get("content")
        ev["content"] = content if isinstance(content, str) else ""
        tags = ev.get("tags")
        ev["tags"] = tags if isinstance(tags, list) else []
        remember_pubkey(eid, pk)
        verdict, reason = row.get("verdict", ""), row.get("reason", "")

        # kind-1984 reports: rep_fight
        if ev.get("kind") == 1984:
            handle_report(cfg, db, wot, ev, ev_pubk)
            state["processed_1984"] += 1
            return

        # text pipeline: accepted + barzakh shadows (resolves limbo);
        # force-shadowed rows are re-scored (bounded) so a single bad
        # sample cannot mute a fresh sender forever. Strike-banned rows
        # of a force-shadowed key are re-scored too: the strike ladder
        # fires before the adj check, so without this an active false
        # positive stays strike-banned and never recovers.
        force_rescore = (reason in ("adj-force-shadow", "strike")
                         and text.rescore_allowed(pk)
                         and db.force_flagged(pk)
                         and text.rescore_budget_ok())
        if verdict == "accept" or reason.startswith("barzakh") or force_rescore:
            text.offer(row, ev, urgent=force_rescore)
        # image pipeline: accepted kind-1 events
        if verdict == "accept":
            images.offer(row, ev)

    stop = asyncio.Event()
    loop = asyncio.get_event_loop()

    def on_signal():
        log("signal received: writing down-heartbeat and exiting")
        stop.set()

    for s in (signal.SIGTERM, signal.SIGINT):
        loop.add_signal_handler(s, on_signal)

    # heartbeat task
    async def heartbeat_task():
        while not stop.is_set():
            status = 1 if llm.degraded else 0
            db.heartbeat(status)
            await asyncio.sleep(cfg["heartbeat_s"])

    # stale-reader check (60s): discernd owns discern.mdb, so it is the
    # process responsible for clearing dead reader slots left by warden,
    # archiver or ops scripts.
    async def reader_check_task():
        while not stop.is_set():
            await asyncio.sleep(60)
            try:
                t0 = time.perf_counter()
                n = await asyncio.to_thread(db.reader_check)
                d = time.perf_counter() - t0
                if n:
                    log(f"reader_check discern cleared {n} stale reader(s)")
                if d >= 0.1:
                    log(f"reader_check discern slow {d*1000:.0f}ms")
            except Exception as e:
                log(f"reader_check discern error: {e}")

    # decay task (daily): rep_fight + credit + long-term reps fade
    async def decay_task():
        # Persist the schedule in meta so restarts do not reset/starve decay.
        try:
            stored = db.get_meta_u64(b"last_decay")
            if stored:
                last_decay = stored
            else:
                last_decay = int(time.time())
                db.set_meta(b"last_decay", struct.pack("<Q", last_decay))
        except Exception as e:
            last_decay = int(time.time())
            log(f"decay schedule init failed: {e}")
        while not stop.is_set():
            wait = last_decay + cfg["decay_s"] - time.time()
            if wait > 0:
                await asyncio.sleep(wait)
            try:
                now = time.time()
                # Decay and the watermark must commit together, so a failed
                # tick cannot apply the same elapsed time twice on retry.
                db.apply_decay(cfg, last_decay, now)
                last_decay = int(now)
                db.prune_score_log(int(cfg["score_log_days"] * 86400))
            except Exception as e:
                log(f"decay error: {e}")
                # Avoid a tight retry loop on repeated failure.
                await asyncio.sleep(60.0)

    # poll task: LMDB read happens in the worker thread; all pipeline
    # state and DB mutations happen here on the event loop.
    async def poll_task():
        last_warn = 0.0
        while not stop.is_set():
            try:
                rows = await asyncio.to_thread(tailer.read_batch)
            except Exception as e:
                log(f"WARN: feed read error: {e}")
                rows = []
            last_seq = None
            for seq, row in rows:
                try:
                    if row is not None:
                        handle_row(row)
                except Exception as e:
                    log(f"WARN: feed row seq={seq} skipped: {type(e).__name__}: {e}")
                finally:
                    last_seq = seq
            # 2026-12-25: checkpoint the cursor once per poll batch instead
            # of after every row (was hundreds of tiny LMDB commits/sec).
            if last_seq is not None:
                try:
                    tailer.commit_cursor(last_seq)
                except Exception as e:
                    log(f"WARN: feed cursor commit failed: {e}")
            n = len(rows)
            if n == 0 and not tailer.ready() and time.time() - last_warn > 300:
                last_warn = time.time()
                log(f"WARN: feed not present yet at {cfg['feed_path']}")
            await asyncio.sleep(cfg["poll_s"] if n < 500 else 0)

    # text sweep task
    async def sweep_task():
        while not stop.is_set():
            try:
                await text.sweep()
            except Exception as e:
                import traceback
                log(f"text sweep error: {e}\n{traceback.format_exc()}")
            await asyncio.sleep(5.0)

    workers = [asyncio.create_task(heartbeat_task()), asyncio.create_task(decay_task()),
               asyncio.create_task(reader_check_task()),
               asyncio.create_task(poll_task()), asyncio.create_task(sweep_task())]
    for _ in range(cfg["image_concurrency"]):
        workers.append(asyncio.create_task(images.worker()))

    log("discernd running (poll/text/images/decay/heartbeat)")
    await stop.wait()
    db.heartbeat(2)  # down: warden will fail-closed on p-tagged low-wot events
    for w in workers:
        w.cancel()
    await asyncio.gather(*workers, return_exceptions=True)
    log(f"discernd stopped (1984 reports processed: {state['processed_1984']})")


def handle_report(cfg, db, wot, ev, ev_pubk):
    """Legacy discern-refactor rep_fight logic, keyed by reported pubkey.

    Every kind-1984 first lands in the report ledger (raw record,
    written before the rep_fight mutation): reporter + tru, resolved
    target pk (or None), raw e-tag id when the last p/e tag was an e,
    tag type, verbatim tags, rep_fight cur/new when processed. The
    rep_fight collapse itself is unchanged."""
    reporter = str(ev.get("pubkey") or "").lower()
    reported = None
    tag_type = None
    target_event = None
    for tag in ev.get("tags") or []:
        if isinstance(tag, list) and len(tag) >= 2:
            val = str(tag[1]).lower()
            if tag[0] == "p" and len(val) == 64:
                reported = val
                tag_type = "p"
                target_event = None
            elif tag[0] == "e":
                reported = ev_pubk.get(val)
                tag_type = "e"
                target_event = val
    tru_rep = wot.get(reporter)
    ledger = {
        "ts": int(time.time()),
        "report_id": ev.get("id", ""),
        "reporter": reporter,
        "reporter_tru": tru_rep,
        "target": reported if reported and len(reported) == 64 else None,
        "target_event": target_event,
        "tag_type": tag_type,
        "resolved": bool(reported) and len(reported) == 64,
        "tags": ev.get("tags") or [],
    }
    if not reported or len(reported) != 64:
        with db.env.begin(write=True) as txn:
            db.log_report(ledger, txn=txn)
        return
    try:
        bytes.fromhex(reported)
        int(reporter, 16)
    except ValueError:
        ledger["resolved"] = False
        with db.env.begin(write=True) as txn:
            db.log_report(ledger, txn=txn)
        return
    pk32 = bytes.fromhex(reported)
    with db.env.begin(write=True) as txn:
        cur = db.repfight(pk32, txn=txn)
        if cur is None:
            tru_reported = wot.get(reported)
            cur = ((tru_reported * 4.0) + 1.0) ** 2 - 1.0
        new = cur - tru_rep
        ledger["target_tru"] = wot.get(reported)
        ledger["repfight_cur"] = round(cur, 6)
        ledger["repfight_new"] = round(new, 6)
        db.log_report(ledger, txn=txn)
        db.set_repfight(pk32, new, txn=txn)
    log(f"rep_fight {reported[:8]}.. {cur:.3f} -> {new:.3f} (reporter tru {tru_rep:.3f})")


if __name__ == "__main__":
    try:
        asyncio.run(main())
    except KeyboardInterrupt:
        pass
