#!/usr/bin/env python3
"""iprepd.py — long-term IP reputation ledger built from confirmed findings.

Tails the relays' discern.mdb score_log sub-dbs READ-ONLY and keeps a
per-/32 and per-/24 ledger of every CONFIRMED offense:

  confirmed = mode == "image"                        (image rows exist
              only past the ok/score<=3 filter, so every logged row
              is a nudity/illegal finding)
            | mode == "prefilter" and cat == "spam"  (hard-bad tag,
              legacy-validated precision)
            | mode == "llm" and score <= confirm_llm_score_max
              (default 2.0 = the barzakh band)

Soft/deterministic finishes (cat == "soft") and llm rows above the
band are skipped — those are the FP-prone paths. Non-global IPs
(loopback/RFC1918/reserved) are skipped too. Counting is per
score_log row (per finding), consistent with how adj credit counts.

No decay, no sweep: rows accumulate forever (operator doctrine
2026-10-03; Phase 2 may add a review policy). Cursors live INSIDE
the ledger (meta sub-db) and each poll batch commits upserts +
cursor advance in ONE write txn -> crash-safe, no double counting.

Schema (JSON values, binary keys, warden-compatible family byte):
  ip32   key = 04 + 4B v4      -> {first_off, last_off, confirm_count,
                                    worst_class, relays}
  ip24   key = 04 + 3B v4      -> {first_off, last_off, confirm_count,
                                    distinct32, worst_class, relays}
  meta   cursor:<relay>:score_log = 16B BE last-processed key
         schema_version = u64

relays bitmask comes from config order (first relay = bit 0x01).

Backfill (--backfill): replays the mltrain score archives (jsonl.gz
in name order, same row schema with the added "_k" key hex) through
the identical code path, then hands off to the live tail. Idempotent
via the same in-DB cursors.

Ladder spec for Phase 2 (warden consumption; reference impl in
iprep_test.py, doc in docs/iprep.md):
  eff_mult = 0.5*m32(confirm_count) + 0.25*m24_local(distinct32)
           + 0.25*m24_prior(listed), floor 0.25
  m32: 0->1.0, 1->0.5, 2->0.25, 3+->0.125
  m24_local (distinct offenders in the /24): 0-1 -> 1.0, 2-4 -> 0.5,
      5+ -> 0.25
  m24_prior (imported-list flag, parked): listed -> 0.5 else 1.0
"""
import argparse
import gzip
import ipaddress
import json
import os
import signal
import struct
import sys
import time
import tomllib

import lmdb

SCHEMA_VERSION = 1

CLASS_RANK = {"spam": 1, "hard-tag": 2, "nudity": 3, "illegal": 4}

IVP4 = b"\x04"


def log(*a):
    print(time.strftime("[%H:%M:%S]"), *a, flush=True)


# ------------------------------------------------------------ derivation

def classify_row(row, llm_max, ts):
    """Derive (class, ts, ip) from a score_log row, or None if not a
    confirmed offense. ts comes from the 16B BE key (first 8 bytes) —
    score_log rows carry no ts field."""
    mode = row.get("mode")
    cat = row.get("cat")
    score = row.get("score")
    if mode == "image":
        cls = cat if cat in CLASS_RANK else "nudity"
    elif mode == "prefilter" and cat == "spam":
        cls = "hard-tag"
    elif mode == "llm" and isinstance(score, (int, float)) and score <= llm_max:
        cls = "spam"
    else:
        return None
    ip = row.get("ip")
    if ts <= 0 or not ip:
        return None
    return cls, ts, ip


def ip_key(ip):
    """04 + 4B for a global v4 address, else None (v6/loopback/private/
    reserved never ledgered — v4-only by operator decision)."""
    try:
        a = ipaddress.ip_address(ip)
    except ValueError:
        return None
    if a.version != 4 or not a.is_global:
        return None
    return IVP4 + a.packed


# ------------------------------------------------------------ blend spec

def m32(count):
    if count <= 0:
        return 1.0
    if count == 1:
        return 0.5
    if count == 2:
        return 0.25
    return 0.125


def m24_local(distinct):
    if distinct <= 1:
        return 1.0
    if distinct <= 4:
        return 0.5
    return 0.25


def m24_prior(listed):
    return 0.5 if listed else 1.0


def eff_mult(confirm_count, distinct32, listed=False):
    v = 0.5 * m32(confirm_count) + 0.25 * m24_local(distinct32) \
        + 0.25 * m24_prior(listed)
    return max(0.25, round(v, 6))


# ------------------------------------------------------------ ledger

class Ledger:
    """Single writer of iprep.mdb."""

    def __init__(self, db_path):
        os.makedirs(os.path.dirname(db_path) or ".", exist_ok=True)
        self.env = lmdb.open(db_path, map_size=2**40, max_dbs=8)
        self.ip32 = self.env.open_db(b"ip32")
        self.ip24 = self.env.open_db(b"ip24")
        self.meta = self.env.open_db(b"meta")
        self._ensure_schema()

    def _ensure_schema(self):
        with self.env.begin(write=True) as txn:
            raw = txn.get(b"schema_version", db=self.meta)
            if raw is None:
                txn.put(b"schema_version", struct.pack("<Q", SCHEMA_VERSION),
                        db=self.meta)

    def cursor(self, relay):
        with self.env.begin() as txn:
            raw = txn.get(f"cursor:{relay}:score_log".encode(), db=self.meta)
        if raw is None or len(raw) != 16:
            return None
        return bytes(raw)

    def _put_row(self, txn, db, key, row):
        txn.put(key, json.dumps(row, separators=(",", ":")).encode(), db=db,
                overwrite=True)

    def _apply(self, txn, bits, cls, ts, k32):
        """Upsert ip32 + ip24 for one confirmed offense. Returns False
        if the row is older than the stored cursor already handled
        (not possible here; cursors gate outside)."""
        p24 = IVP4 + k32[1:4]
        # ip32
        k32row = txn.get(k32, db=self.ip32)
        if k32row is None:
            row32 = {"first_off": ts, "last_off": ts, "confirm_count": 1,
                     "worst_class": cls, "relays": bits}
        else:
            row32 = json.loads(bytes(k32row))
            row32["confirm_count"] += 1
            row32["last_off"] = max(row32.get("last_off", 0), ts)
            row32["first_off"] = min(row32.get("first_off", ts), ts)
            if CLASS_RANK.get(cls, 0) > CLASS_RANK.get(row32.get("worst_class"), 0):
                row32["worst_class"] = cls
            row32["relays"] = row32.get("relays", 0) | bits
        self._put_row(txn, self.ip32, k32, row32)
        # ip24 (recompute distinct32 by /32 prefix scan)
        k24row = txn.get(p24, db=self.ip24)
        if k24row is None:
            row24 = {"first_off": ts, "last_off": ts, "confirm_count": 1,
                     "distinct32": 0, "worst_class": cls, "relays": bits}
        else:
            row24 = json.loads(bytes(k24row))
            row24["confirm_count"] += 1
            row24["last_off"] = max(row24.get("last_off", 0), ts)
            row24["first_off"] = min(row24.get("first_off", ts), ts)
            if CLASS_RANK.get(cls, 0) > CLASS_RANK.get(row24.get("worst_class"), 0):
                row24["worst_class"] = cls
            row24["relays"] = row24.get("relays", 0) | bits
        d = 0
        cur = txn.cursor(db=self.ip32)
        if cur.set_range(p24):
            for k, _ in cur.iternext():
                k = bytes(k)
                if not k.startswith(p24) or len(k) != 5:
                    break
                d += 1
        row24["distinct32"] = d
        self._put_row(txn, self.ip24, p24, row24)

    def process_batch(self, relay, bits, rows, llm_max):
        """rows: iterable of (key_bytes, row_dict). One write txn per
        batch: upserts + cursor advance atomic. The cursor advances to
        the last READ row (confirmed or not) — non-confirmed rows must
        never be re-read. Returns confirmed n."""
        confirmed = []
        for key, row in rows:
            ts = int.from_bytes(key[:8], "big")
            hit = classify_row(row, llm_max, ts)
            if hit is None:
                continue
            cls, ts, ip = hit
            k32 = ip_key(ip)
            if k32 is None:
                continue
            confirmed.append((key, cls, ts, k32))
        if not rows:
            return 0
        with self.env.begin(write=True) as txn:
            for key, cls, ts, k32 in confirmed:
                self._apply(txn, bits, cls, ts, k32)
            txn.put(f"cursor:{relay}:score_log".encode(), rows[-1][0],
                    db=self.meta)
        return len(confirmed)

    def close(self):
        self.env.close()


# ------------------------------------------------------------ sources

class TailSource:
    """Read-only tail of one relay's score_log (per-txn db opens —
    readonly env DBI trap; lock table ON like warden-stats)."""

    def __init__(self, relay, bits, env_path, ledger, llm_max, archive_dir):
        self.relay = relay
        self.bits = bits
        self.env_path = env_path
        self.ledger = ledger
        self.llm_max = llm_max
        self.archive_dir = archive_dir
        self.env = None
        self.waited = 0.0

    def _env(self):
        if self.env is None:
            self.env = lmdb.open(self.env_path, readonly=True, max_dbs=16,
                                 map_size=2**40, create=False)
        return self.env

    def read_batch(self, batch=5000):
        """Rows past the persisted cursor, or None if env/db absent."""
        cur0 = self.ledger.cursor(self.relay)
        try:
            env = self._env()
        except Exception as e:
            self.env = None
            if time.time() - self.waited > 600:
                self.waited = time.time()
                log(f"{self.relay}: source not ready ({e}); waiting")
            return None
        try:
            with env.begin() as txn:
                db = env.open_db(b"score_log", txn=txn, create=False)
                cur = txn.cursor(db=db)
                if cur0:
                    if not cur.set_range(cur0):
                        return []
                    if bytes(cur.key()) == cur0 and not cur.next():
                        return []
                elif not cur.first():
                    return []
                rows = []
                while len(rows) < batch:
                    rows.append((bytes(cur.key()), json.loads(bytes(cur.value()))))
                    if not cur.next():
                        break
                return rows
        except lmdb.MapResizedError:
            self.env = None
            return []
        except lmdb.NotFoundError:
            return None
        except Exception as e:
            log(f"{self.relay}: read error: {e}")
            return []

    def backfill_archives(self):
        """Replay mltrain score archives (name order) through the same
        path; cursor ends at the last archived key."""
        if not self.archive_dir or not os.path.isdir(self.archive_dir):
            log(f"{self.relay}: no archive dir, starting from live db")
            return 0
        files = sorted(f for f in os.listdir(self.archive_dir)
                       if f.startswith("score-") and f.endswith(".jsonl.gz"))
        total = 0
        cur0 = self.ledger.cursor(self.relay)
        last_key = cur0  # global monotone guard: archives are key-ordered,
        # rotation races can duplicate rows across files — keys <= last
        # processed key are skipped
        for fname in files:
            with gzip.open(os.path.join(self.archive_dir, fname), "rt") as f:
                rows = []
                for line in f:
                    row = json.loads(line)
                    key = bytes.fromhex(row.pop("_k"))
                    if last_key and key <= last_key:
                        continue
                    rows.append((key, row))
                    if len(rows) >= 5000:
                        n = self.ledger.process_batch(
                            self.relay, self.bits, rows, self.llm_max)
                        total += n
                        last_key = rows[-1][0]
                        rows = []
                if rows:
                    n = self.ledger.process_batch(
                        self.relay, self.bits, rows, self.llm_max)
                    total += n
                    last_key = rows[-1][0]
            log(f"{self.relay}: backfilled {fname}")
        log(f"{self.relay}: backfill done ({total} confirmed from {len(files)} files)")
        return total


# ------------------------------------------------------------ main

def load_config(path):
    with open(path, "rb") as f:
        return tomllib.load(f)


def main():
    ap = argparse.ArgumentParser(description=__doc__,
                                 formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("-c", "--config", required=True)
    ap.add_argument("--backfill", action="store_true",
                    help="replay mltrain score archives, then exit")
    ap.add_argument("--once", action="store_true", help="one poll cycle")
    args = ap.parse_args()

    cfg = load_config(args.config)
    icfg = cfg["iprep"]
    llm_max = float(icfg.get("confirm_llm_score_max", 2.0))
    poll_s = float(icfg.get("poll_s", 5.0))
    db_path = icfg["db_path"]

    ledger = Ledger(db_path)
    sources = []
    for i, (relay, rc) in enumerate(cfg.get("relay", {}).items()):
        archive_dir = os.path.join(icfg.get("archive_root",
                                            os.path.expanduser("~/mltrain")),
                                   relay)
        sources.append(TailSource(relay, 1 << i, rc["score_log"], ledger,
                                  llm_max, archive_dir))
    if not sources:
        print("no [relay.*] sections in config", file=sys.stderr)
        return 1

    if args.backfill:
        for s in sources:
            s.backfill_archives()
        ledger.close()
        return 0

    stop = {"flag": False}
    for sig in (signal.SIGTERM, signal.SIGINT):
        signal.signal(sig, lambda *_: stop.__setitem__("flag", True))

    log(f"iprepd: db={db_path} relays="
        + ",".join(f"{s.relay}(bit {s.bits})" for s in sources))
    last_idle = 0.0
    try:
        while not stop["flag"]:
            t0 = time.time()
            counts = {}
            for s in sources:
                rows = s.read_batch()
                if rows:
                    counts[s.relay] = ledger.process_batch(
                        s.relay, s.bits, rows, llm_max)
            if counts:
                log("confirmed: " + " ".join(f"{k}={v}" for k, v in counts.items()))
            elif time.time() - last_idle > 600:
                last_idle = time.time()
                log("idle")
            if args.once:
                break
            time.sleep(max(0.1, poll_s - (time.time() - t0)))
    finally:
        ledger.close()
        log("iprepd: stopped")
    return 0


if __name__ == "__main__":
    sys.exit(main())
