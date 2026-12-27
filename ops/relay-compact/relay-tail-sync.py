#!/usr/bin/env python3
import argparse
import json
import os
import re
import struct
import subprocess
import sys
import tempfile

import lmdb

EVENT_DB = b"rasgueadb_defaultDb__Event"
EVENT_ID_DB = b"rasgueadb_defaultDb__Event__id"
PAYLOAD_DB = b"rasgueadb_defaultDb__EventPayload"
DICT_DB = b"rasgueadb_defaultDb__CompressionDictionary"
IMPORT_RE = re.compile(
    rb"Done\. Processed (\d+) lines\. (\d+) added, (\d+) rejected, (\d+) dups"
)


def die(msg):
    print(f"relay-tail-sync: {msg}", file=sys.stderr)
    return 1


def fb_bytes(buf):
    root = struct.unpack_from("<I", buf, 0)[0]
    vtable = root - struct.unpack_from("<i", buf, root)[0]
    vlen = struct.unpack_from("<H", buf, vtable)[0]
    if vlen < 6:
        return b""
    foff = struct.unpack_from("<H", buf, vtable + 4)[0]
    if foff == 0:
        return b""
    field = root + foff
    vec = field + struct.unpack_from("<I", buf, field)[0]
    n = struct.unpack_from("<I", buf, vec)[0]
    return bytes(buf[vec + 4 : vec + 4 + n])


class DictDecoder:
    def __init__(self, env):
        self.env = env
        self.cache = {}

    def decode(self, txn, raw):
        if raw[0] == 0:
            return bytes(raw[1:])
        if raw[0] != 1:
            raise ValueError(f"unexpected EventPayload marker {raw[0]}")
        if len(raw) < 5:
            raise ValueError("compressed EventPayload too short")
        dict_id = struct.unpack_from("<I", raw, 1)[0]
        dec = self.cache.get(dict_id)
        if dec is None:
            import zstandard

            dbi = self.env.open_db(DICT_DB, txn=txn, create=False)
            dict_raw = txn.get(struct.pack("<Q", dict_id), db=dbi)
            if dict_raw is None:
                raise ValueError(f"missing CompressionDictionary id {dict_id}")
            dict_bytes = fb_bytes(dict_raw)
            dec = zstandard.ZstdDecompressor(
                dict_data=zstandard.ZstdCompressionDict(dict_bytes)
            )
            self.cache[dict_id] = dec
        return dec.decompress(bytes(raw[5:]), max_output_size=1024 * 1024)


def cli_base(args):
    return [args.bin, f"--config={args.config}"]


def read_watermark(path):
    with open(path, "r", encoding="ascii") as f:
        return int(f.read().strip())


def write_watermark(path, value):
    parent = os.path.dirname(os.path.abspath(path))
    os.makedirs(parent, exist_ok=True)
    tmp = f"{path}.tmp.{os.getpid()}"
    with open(tmp, "w", encoding="ascii") as f:
        f.write(f"{value}\n")
        f.flush()
        os.fsync(f.fileno())
    os.replace(tmp, path)


def new_event_max(path, mapsize):
    env = lmdb.open(
        path,
        readonly=True,
        lock=False,
        create=False,
        max_dbs=64,
        map_size=mapsize,
    )
    try:
        with env.begin() as txn:
            dbi = env.open_db(EVENT_DB, txn=txn, create=False)
            cur = txn.cursor(db=dbi)
            if cur.last() and len(cur.key()) == 8:
                return struct.unpack("<Q", cur.key())[0]
            return 0
    finally:
        env.close()


def open_source(path, mapsize, maxreaders):
    return lmdb.open(
        path,
        readonly=True,
        lock=True,
        create=False,
        readahead=False,
        max_dbs=64,
        max_readers=maxreaders,
        map_size=mapsize,
    )


def fetch_batch(env, decoder, last, batch_size):
    lines = []
    batch_last = None
    with env.begin() as txn:
        event_dbi = env.open_db(EVENT_DB, txn=txn, create=False)
        payload_dbi = env.open_db(PAYLOAD_DB, txn=txn, create=False)
        cur = txn.cursor(db=event_dbi)
        if not cur.set_range(struct.pack("<Q", last + 1)):
            return lines, batch_last
        while len(lines) < batch_size:
            key = bytes(cur.key())
            packed = bytes(cur.value())
            lev_id = struct.unpack("<Q", key)[0]
            raw = txn.get(key, db=payload_dbi)
            if raw is None:
                raise ValueError(f"missing EventPayload row for levId {lev_id}")
            if len(packed) < 32:
                raise ValueError(f"Event row too short for levId {lev_id}")
            payload = decoder.decode(txn, raw)
            if not payload.endswith(b"}"):
                raise ValueError(f"EventPayload is not JSON object for levId {lev_id}")
            lines.append(
                payload[:-1]
                + b',"fried":"'
                + packed.hex().encode("ascii")
                + b'"}\n'
            )
            batch_last = lev_id
            if not cur.next():
                break
    return lines, batch_last


def run_import(args, lines):
    # strfry applies maxEventSize to the entire fried line, including the
    # additional hex-encoded packed event. Override it for this import only.
    with open(args.config, encoding="utf-8") as f:
        config = f.read()
    with tempfile.NamedTemporaryFile(mode="w", encoding="utf-8", prefix="fried-",
                                     suffix=".conf", dir=os.path.dirname(os.path.abspath(args.config))) as tmp:
        tmp.write(config)
        tmp.write(f"\nevents {{\n maxEventSize = {max(map(len, lines)) + 1}\n}}\n")
        tmp.flush()
        proc = subprocess.run(
            [args.bin, f"--config={tmp.name}", "import", "--fried"],
            input=b"".join(lines),
            stdout=subprocess.PIPE,
            stderr=subprocess.STDOUT,
        )
    out = proc.stdout or b""
    if proc.returncode != 0:
        sys.stderr.write(out.decode("utf-8", "replace"))
        raise RuntimeError(f"strfry import failed with status {proc.returncode}")
    m = IMPORT_RE.search(out)
    if not m:
        sys.stderr.write(out.decode("utf-8", "replace"))
        raise RuntimeError("could not parse strfry import result")
    processed, added, rejected, dups = map(int, m.groups())
    if processed != len(lines) or rejected != 0 or added + dups != processed:
        sys.stderr.write(out.decode("utf-8", "replace"))
        raise RuntimeError(
            f"strfry import mismatch: lines={len(lines)} processed={processed} "
            f"added={added} rejected={rejected} dups={dups}"
        )
    return added, dups


def record(txn, event_dbi, payload_dbi, key):
    packed = txn.get(key, db=event_dbi)
    raw = txn.get(key, db=payload_dbi)
    if packed is None or raw is None or len(packed) < 88:
        raise ValueError("missing or invalid event/payload row")
    return bytes(packed), bytes(raw)


def find_matching(txn, index_dbi, event_dbi, packed):
    # Event__id keys are the 32-byte ID followed by the native-endian
    # timestamp. Unique event IDs make its index order lexicographic by ID.
    key = packed[:32] + packed[64:72]
    lev_key = txn.get(key, db=index_dbi)
    if lev_key is None:
        return None
    other = txn.get(lev_key, db=event_dbi)
    if other is None or len(other) < 88 or other[:32] != packed[:32]:
        raise ValueError("invalid event ID index")
    return bytes(lev_key)


def same_record(left, left_decoder, left_txn, right, right_decoder, right_txn):
    if left[0] != right[0]:
        return False
    if left[1] == right[1]:
        return True
    return left_decoder.decode(left_txn, left[1]) == right_decoder.decode(right_txn, right[1])


def next_records(env, last, limit):
    with env.begin() as txn:
        dbi = env.open_db(EVENT_DB, txn=txn, create=False)
        cur = txn.cursor(db=dbi)
        if not cur.set_range(struct.pack("<Q", last + 1)):
            return []
        keys = []
        while len(keys) < limit:
            key = bytes(cur.key())
            if len(key) != 8:
                raise ValueError("invalid event key")
            keys.append(key)
            if not cur.next():
                break
        return keys


def delete_events(args, ids):
    for start in range(0, len(ids), 1000):
        chunk = ids[start : start + 1000]
        filt = json.dumps({"ids": chunk}, separators=(",", ":"))
        proc = subprocess.run(cli_base(args) + ["delete", "--filter=" + filt],
                              stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
        match = re.search(rb"Deleting (\d+) events", proc.stdout or b"")
        if proc.returncode or not match or int(match.group(1)) != len(chunk):
            sys.stderr.write((proc.stdout or b"").decode("utf-8", "replace"))
            raise RuntimeError("strfry delete failed or deleted an unexpected number of events")


def fetch_records(env, decoder, lev_ids):
    lines = []
    with env.begin() as txn:
        event_dbi = env.open_db(EVENT_DB, txn=txn, create=False)
        payload_dbi = env.open_db(PAYLOAD_DB, txn=txn, create=False)
        for lev_id in lev_ids:
            key = struct.pack("<Q", lev_id)
            packed = txn.get(key, db=event_dbi)
            raw = txn.get(key, db=payload_dbi)
            if packed is None or raw is None or len(packed) < 88:
                raise ValueError(f"missing or invalid source event levId {lev_id}")
            packed = bytes(packed)
            payload = decoder.decode(txn, raw)
            if not payload.endswith(b"}"):
                raise ValueError("EventPayload is not JSON object")
            lines.append(payload[:-1] + b',"fried":"' + packed.hex().encode("ascii") + b'"}\n')
    return lines


def apply_diff(args):
    with open(args.deleted_file, "r", encoding="ascii") as f:
        deleted_ids = [line.strip() for line in f if line.strip()]
    with open(args.added_file, "r", encoding="ascii") as f:
        added_lev_ids = sorted(int(line.strip()) for line in f if line.strip())

    removed = 0
    if deleted_ids:
        delete_events(args, deleted_ids)
        removed = len(deleted_ids)

    added = 0
    if added_lev_ids:
        source = open_source(args.source_db, args.mapsize, args.maxreaders)
        decoder = DictDecoder(source)
        try:
            for start in range(0, len(added_lev_ids), args.batch_size):
                chunk = added_lev_ids[start : start + args.batch_size]
                lines = fetch_records(source, decoder, chunk)
                if lines:
                    batch_added, _ = run_import(args, lines)
                    added += batch_added
        finally:
            source.close()
    print(f"relay-tail-sync: reconciled removed={removed} added={added}", flush=True)


def reconcile(args):
    """Reconcile and verify against a stopped source; failures prevent swap."""
    source = open_source(args.source_db, args.mapsize, args.maxreaders)
    target = open_source(args.new_db, args.mapsize, args.maxreaders)
    src_decoder, dst_decoder = DictDecoder(source), DictDecoder(target)
    removed = added = 0
    try:
        # Remove stale or changed target records first, including tombstones
        # that would otherwise prevent a legitimate source event from importing.
        last = 0
        while keys := next_records(target, last, min(args.batch_size, 1000)):
            last = struct.unpack("<Q", keys[-1])[0]
            stale = []
            with source.begin() as st, target.begin() as dt:
                se = source.open_db(EVENT_DB, txn=st, create=False)
                sp = source.open_db(PAYLOAD_DB, txn=st, create=False)
                si = source.open_db(EVENT_ID_DB, txn=st, create=False)
                de = target.open_db(EVENT_DB, txn=dt, create=False)
                dp = target.open_db(PAYLOAD_DB, txn=dt, create=False)
                for key in keys:
                    dst = record(dt, de, dp, key)
                    skey = find_matching(st, si, se, dst[0])
                    if skey is None or not same_record(record(st, se, sp, skey), src_decoder, st,
                                                       dst, dst_decoder, dt):
                        stale.append(dst[0][:32].hex())
            if stale:
                delete_events(args, stale)
                removed += len(stale)

        # Scan source in levId order and import every missing record, rather
        # than assuming IDs above the old watermark are the only differences.
        last = 0
        while keys := next_records(source, last, args.batch_size):
            last = struct.unpack("<Q", keys[-1])[0]
            lines = []
            with source.begin() as st, target.begin() as dt:
                se = source.open_db(EVENT_DB, txn=st, create=False)
                sp = source.open_db(PAYLOAD_DB, txn=st, create=False)
                de = target.open_db(EVENT_DB, txn=dt, create=False)
                di = target.open_db(EVENT_ID_DB, txn=dt, create=False)
                for key in keys:
                    packed, raw = record(st, se, sp, key)
                    if find_matching(dt, di, de, packed) is None:
                        payload = src_decoder.decode(st, raw)
                        if not payload.endswith(b"}"):
                            raise ValueError("EventPayload is not JSON object")
                        lines.append(payload[:-1] + b',"fried":"' + packed.hex().encode("ascii") + b'"}\n')
            if lines:
                batch_added, _ = run_import(args, lines)
                added += batch_added

        # Independent full two-way verification, including packed bytes and
        # decoded payloads, catches replay side effects and levId reuse.
        counts = []
        for left, right, left_decoder, right_decoder in (
            (source, target, src_decoder, dst_decoder),
            (target, source, dst_decoder, src_decoder),
        ):
            last = count = 0
            while keys := next_records(left, last, args.batch_size):
                last = struct.unpack("<Q", keys[-1])[0]
                with left.begin() as lt, right.begin() as rt:
                    le = left.open_db(EVENT_DB, txn=lt, create=False)
                    lp = left.open_db(PAYLOAD_DB, txn=lt, create=False)
                    revent = right.open_db(EVENT_DB, txn=rt, create=False)
                    rp = right.open_db(PAYLOAD_DB, txn=rt, create=False)
                    ri = right.open_db(EVENT_ID_DB, txn=rt, create=False)
                    for key in keys:
                        item = record(lt, le, lp, key)
                        rkey = find_matching(rt, ri, revent, item[0])
                        if rkey is None or not same_record(item, left_decoder, lt,
                                                           record(rt, revent, rp, rkey), right_decoder, rt):
                            raise ValueError("source and compacted events differ after reconciliation")
                        count += 1
            counts.append(count)
        if counts[0] != counts[1]:
            raise ValueError("source and compacted event counts differ")
        print(f"relay-tail-sync: reconciled removed={removed} added={added} verified={counts[0]}", flush=True)
    finally:
        target.close()
        source.close()


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--bin", required=True)
    ap.add_argument("--config", required=True)
    ap.add_argument("--source-db", required=True)
    ap.add_argument("--new-db", required=True)
    ap.add_argument("--state", required=True)
    ap.add_argument("--mapsize", type=int, required=True)
    ap.add_argument("--maxreaders", type=int, required=True)
    ap.add_argument("--batch-size", type=int, default=5000)
    ap.add_argument("--reconcile", action="store_true", help="full payload reconcile and verify a stopped source")
    ap.add_argument("--apply-diff", action="store_true", help="apply deleted/added files from relay-event-diff")
    ap.add_argument("--deleted-file")
    ap.add_argument("--added-file")
    args = ap.parse_args()

    if args.batch_size < 1:
        return die("batch size must be positive")
    if args.apply_diff:
        if not args.deleted_file or not args.added_file:
            return die("--apply-diff requires --deleted-file and --added-file")
        try:
            apply_diff(args)
            return 0
        except Exception as e:
            return die(str(e))
    if args.reconcile:
        try:
            reconcile(args)
            return 0
        except Exception as e:
            return die(str(e))

    if os.path.exists(args.state):
        last = read_watermark(args.state)
    else:
        last = new_event_max(args.new_db, args.mapsize)
        write_watermark(args.state, last)
        print(f"relay-tail-sync: initial watermark={last}", flush=True)

    env = open_source(args.source_db, args.mapsize, args.maxreaders)
    decoder = DictDecoder(env)
    batches = total_added = total_dups = total_rows = 0
    try:
        while True:
            lines, batch_last = fetch_batch(env, decoder, last, args.batch_size)
            if not lines:
                break
            added, dups = run_import(args, lines)
            last = batch_last
            write_watermark(args.state, last)
            batches += 1
            total_rows += len(lines)
            total_added += added
            total_dups += dups
            print(
                f"relay-tail-sync: batch={batches} rows={len(lines)} "
                f"added={added} dups={dups} watermark={last}",
                flush=True,
            )
    except Exception as e:
        return die(str(e))
    finally:
        try:
            env.close()
        except Exception:
            pass

    print(
        f"relay-tail-sync: done watermark={last} batches={batches} "
        f"rows={total_rows} added={total_added} dups={total_dups}",
        flush=True,
    )
    return 0


if __name__ == "__main__":
    sys.exit(main())
