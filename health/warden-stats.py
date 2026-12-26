#!/usr/bin/env python3
"""warden-stats.py - read-only LMDB health peek for warden/discernd/wot engines.

Prints key=value tokens on one stdout line; whatever is missing or unreadable
is simply omitted, so the caller can render pre-cutover states without error
handling. Errors go to stderr (the panel suppresses them; run manually to debug).

  hb_age=<s>     discern.mdb meta/heartbeat age in seconds (u64 LE ts, 30s write cadence)
  hb_status=<n>   0 ok, 1 degraded (LLM breaker open), 2 down (SIGTERM)
  feed_seq=<n>   feed.mdb max seq (last 8-byte big-endian key in sub-db 'feed')
  feed_entries=<n> feed.mdb entry count (for growth-vs-flat-entries checks)
  reader_cleared=<n> stale strfry LMDB reader slots cleared (optional --strfry-db)
  reader_cleared_hist=<n> stale readers cleared in the historical strfry DB
                 (optional --strfry-db-hist)
  wot_entries=<n> wot-db sub-db 'tru' entry count (optional --wot-db)
  wot_reader_cleared=<n> stale wot LMDB reader slots cleared (same flag)

Byte layouts per docs/architecture.md. Envs are LMDB subdir-mode (the *.mdb
paths are directories), opened read-only WITH the lock table (reader slot:
required for safe concurrent reads while the writer is active; lock=False
would be MDB_NOLOCK and can corrupt the reader's view mid-rebalance).
"""
import argparse
import os
import struct
import sys
import time



def read_heartbeat(path):
    import lmdb
    env = lmdb.open(path, readonly=True, max_dbs=8, create=False)
    try:
        with env.begin() as txn:
            meta = env.open_db(b"meta", txn=txn, create=False)
            val = txn.get(b"heartbeat", db=meta)
    finally:
        env.close()
    if val is None or len(val) < 9:
        return None
    ts, status = struct.unpack("<QB", val[:9])
    return max(0, int(time.time() - ts)), status


def read_feed(path):
    import lmdb
    env = lmdb.open(path, readonly=True, max_dbs=4, create=False)
    try:
        with env.begin() as txn:
            feed = env.open_db(b"feed", txn=txn, create=False)
            entries = txn.stat(feed)["entries"]
            cur = txn.cursor(db=feed)
            if cur.last() and len(cur.key()) == 8:
                return int.from_bytes(bytes(cur.key()), "big"), entries
            return None, entries
    finally:
        env.close()


def check_readers(path):
    import lmdb
    env = lmdb.open(
        path,
        readonly=True,
        create=False,
        readahead=False,
        max_readers=256,
        map_size=10995116277760,
    )
    try:
        return env.reader_check()
    finally:
        env.close()


def read_wot(path):
    import lmdb
    env = lmdb.open(path, readonly=True, max_dbs=4, create=False)
    try:
        with env.begin() as txn:
            db = env.open_db(b"tru", txn=txn, create=False)
            return txn.stat(db)["entries"]
    finally:
        env.close()


def main():
    ap = argparse.ArgumentParser(
        description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter
    )
    ap.add_argument("--discern", default="./warden-db/discern.mdb",
                    help="discern.mdb env dir (default: %(default)s)")
    ap.add_argument("--feed", default="./warden-db/feed.mdb",
                    help="feed.mdb env dir (default: %(default)s)")
    ap.add_argument("--strfry-db", default=None,
                    help="strfry LMDB env dir; enables stale-reader check")
    ap.add_argument("--strfry-db-hist", default=None,
                    help="historical strfry LMDB env dir; enables a second "
                         "stale-reader check (reader_cleared_hist)")
    ap.add_argument("--wot-db", default=None,
                    help="wot LMDB env dir; reports wot_entries and "
                         "wot_reader_cleared")
    args = ap.parse_args()

    out = []
    if os.path.isdir(args.discern):
        try:
            hb = read_heartbeat(args.discern)
            if hb is not None:
                out.append(f"hb_age={hb[0]}")
                out.append(f"hb_status={hb[1]}")
        except Exception as e:
            print(f"warden-stats: discern read failed: {e}", file=sys.stderr)
    if os.path.isdir(args.feed):
        try:
            seq, entries = read_feed(args.feed)
            if seq is not None:
                out.append(f"feed_seq={seq}")
            out.append(f"feed_entries={entries}")
        except Exception as e:
            print(f"warden-stats: feed read failed: {e}", file=sys.stderr)
    if args.strfry_db and os.path.isdir(args.strfry_db):
        try:
            out.append(f"reader_cleared={check_readers(args.strfry_db)}")
        except Exception as e:
            print(f"warden-stats: strfry reader check failed: {e}", file=sys.stderr)
    if args.strfry_db_hist and os.path.isdir(args.strfry_db_hist):
        try:
            out.append(f"reader_cleared_hist={check_readers(args.strfry_db_hist)}")
        except Exception as e:
            print(f"warden-stats: strfry hist reader check failed: {e}", file=sys.stderr)
    if args.wot_db and os.path.isdir(args.wot_db):
        try:
            out.append(f"wot_entries={read_wot(args.wot_db)}")
        except Exception as e:
            print(f"warden-stats: wot entries read failed: {e}", file=sys.stderr)
        try:
            out.append(f"wot_reader_cleared={check_readers(args.wot_db)}")
        except Exception as e:
            print(f"warden-stats: wot reader check failed: {e}", file=sys.stderr)
    if out:
        print(" ".join(out))
    return 0


if __name__ == "__main__":
    sys.exit(main())
