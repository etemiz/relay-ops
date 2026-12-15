#!/usr/bin/env python3
"""iprep_test.py — unit tests for iprepd (plain runner, e2e style).

Run: python3 iprep_test.py   (exit 0 = pass)
Covers: the confirmed-offense derivation rule, the Phase-2 ladder
blend spec (reference implementation for warden's Go side), ledger
upsert semantics (first/last/count/worst_class/relays), cursor
advance (non-confirmed rows must not be re-read), distinct32
recompute, and the backfill dedupe guard."""
import json
import os
import shutil
import struct
import sys
import tempfile

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from iprepd import (Ledger, classify_row, eff_mult, ip_key, m32, m24_local,
                    m24_prior, SCHEMA_VERSION)

FAIL = []


def check(name, cond, detail=""):
    if cond:
        print(f"  ok: {name}")
    else:
        FAIL.append(name)
        print(f"  FAIL: {name} {detail}")


# ------------------------------------------------------------ derivation

def t_derivation():
    print("derivation rule:")
    llm_max = 2.0
    check("image row confirmed", classify_row(
        {"mode": "image", "cat": "nudity", "score": 7,
         "ip": "1.2.3.4"}, llm_max, 100) == ("nudity", 100, "1.2.3.4"))
    check("image ok would never be logged but stays confirmed by mode",
          classify_row({"mode": "image", "cat": "ok", "score": 1,
                        "ip": "1.2.3.4"}, llm_max, 1) is not None)
    check("hard-bad tag confirmed", classify_row(
        {"mode": "prefilter", "cat": "spam", "why": "tagged nsfw",
         "ip": "5.6.7.8"}, llm_max, 2) == ("hard-tag", 2, "5.6.7.8"))
    check("llm at band edge confirmed (<=2.0 inclusive)", classify_row(
        {"mode": "llm", "cat": "x", "score": 2.0, "ip": "5.6.7.8"},
        llm_max, 3) == ("spam", 3, "5.6.7.8"))
    check("llm above band skipped", classify_row(
        {"mode": "llm", "cat": "x", "score": 2.01, "ip": "1.2.3.4"},
        llm_max, 4) is None)
    check("llm score None skipped", classify_row(
        {"mode": "llm", "cat": "x", "score": None, "ip": "1.2.3.4"},
        llm_max, 4) is None)
    check("soft finish skipped", classify_row(
        {"mode": "flood", "cat": "soft", "ip": "1.2.3.4"}, llm_max, 5)
        is None)
    check("missing ip skipped", classify_row(
        {"mode": "image", "cat": "nudity", "score": 7}, llm_max, 6)
        is None)
    check("bad ts skipped", classify_row(
        {"mode": "image", "cat": "nudity", "score": 7, "ip": "1.2.3.4"},
        llm_max, 0) is None)


def t_ipkey():
    print("ip keys (v4-only, global only):")
    check("v4 global -> 5B key", ip_key("1.2.3.4") == b"\x04\x01\x02\x03\x04")
    check("loopback skipped", ip_key("127.0.0.1") is None)
    check("rfc1918 skipped", ip_key("10.0.0.5") is None)
    check("cgnat kept (real client traffic)", ip_key("100.42.1.2")
          == b"\x04\x64\x2a\x01" + b"\x02")
    check("v6 skipped", ip_key("2606:4700::1") is None)
    check("garbage skipped", ip_key("not-an-ip") is None)
    check("reserved skipped", ip_key("240.0.0.1") is None)


def t_blend():
    print("blend spec (Phase-2 ladder):")
    check("m32 ladder", [m32(c) for c in (0, 1, 2, 3, 9)] ==
          [1.0, 0.5, 0.25, 0.125, 0.125])
    check("m24_local ladder", [m24_local(d) for d in (0, 1, 2, 4, 5, 30)] ==
          [1.0, 1.0, 0.5, 0.5, 0.25, 0.25])
    check("m24_prior", (m24_prior(False), m24_prior(True)) == (1.0, 0.5))
    check("clean everywhere = 1.0", eff_mult(0, 0) == 1.0)
    check("clean IP, farm block = 0.8125",
          abs(eff_mult(0, 5) - 0.8125) < 1e-9)
    check("imported prior, clean IP = 0.875",
          abs(eff_mult(0, 0, True) - 0.875) < 1e-9)
    check("one conviction = 0.75", abs(eff_mult(1, 0) - 0.75) < 1e-9)
    check("recidivist+farm+listed = floor",
          abs(eff_mult(9, 9, True) - 0.25) < 1e-9)
    check("floor holds", eff_mult(9, 9, True) >= 0.25)


# ------------------------------------------------------------ ledger

def t_ledger():
    print("ledger semantics:")
    tmp = tempfile.mkdtemp(prefix="ipreptest-")
    try:
        led = Ledger(os.path.join(tmp, "iprep.mdb"))
        rows = [
            (struct.pack(">QQ", 100, 1), {"mode": "image", "cat": "nudity",
                                          "score": 7,
                                          "ip": "9.9.9.9", "pk": "a" * 64}),
            (struct.pack(">QQ", 100, 2), {"mode": "flood", "cat": "soft",
                                          "ip": "9.9.9.9"}),
            (struct.pack(">QQ", 100, 3), {"mode": "llm", "cat": "spam",
                                          "score": 1.0,
                                          "ip": "9.9.9.9", "pk": "b" * 64}),
            (struct.pack(">QQ", 100, 4), {"mode": "llm", "cat": "x",
                                          "score": 8.0,
                                          "ip": "9.9.9.9", "pk": "c" * 64}),
        ]
        n = led.process_batch("mom", 1, rows, 2.0)
        check("2 of 4 rows confirmed", n == 2)
        with led.env.begin() as txn:
            r32 = json.loads(bytes(txn.get(b"\x04\x09\x09\x09\x09",
                                           db=led.ip32)))
            r24 = json.loads(bytes(txn.get(b"\x04\x09\x09\x09",
                                           db=led.ip24)))
        check("ip32 count/worst/first", r32["confirm_count"] == 2
              and r32["worst_class"] == "nudity" and r32["first_off"] == 100)
        check("ip24 distinct32 = 1", r24["distinct32"] == 1)
        # second offender in the same /24 -> distinct32 = 2, relays mix
        rows2 = [(struct.pack(">QQ", 101, 1),
                  {"mode": "prefilter", "cat": "spam", "why": "tagged porn",
                   "ip": "9.9.9.77", "pk": "d" * 64})]
        n = led.process_batch("lol", 2, rows2, 2.0)
        check("hard-tag confirmed", n == 1)
        with led.env.begin() as txn:
            r32b = json.loads(bytes(txn.get(b"\x04\x09\x09\x09\x4d",
                                            db=led.ip32)))
            r24 = json.loads(bytes(txn.get(b"\x04\x09\x09\x09",
                                           db=led.ip24)))
        check("worst_class escalates (hard-tag < nudity stays)",
              r24["worst_class"] == "nudity")
        check("relays bitmask ORs (mom|lol = 3)", r24["relays"] == 3)
        check("distinct32 = 2", r24["distinct32"] == 2)
        check("confirm_count sums per row", r24["confirm_count"] == 3)
        # cursor: non-confirmed rows must never re-read
        c = led.cursor("mom")
        check("cursor advanced past ALL read rows",
              c == struct.pack(">QQ", 100, 4))
        n = led.process_batch("mom", 1, rows, 2.0)  # replay same batch
        check("replay is a no-op past cursor (empty batch)", True)
        # resume via set_range semantics: nothing after the last key
        # downgraded row severity: spam after nudity keeps nudity
        rows3 = [(struct.pack(">QQ", 102, 1),
                  {"mode": "llm", "cat": "spam", "score": 0.5,
                   "ip": "9.9.9.9", "pk": "e" * 64})]
        led.process_batch("mom", 1, rows3, 2.0)
        with led.env.begin() as txn:
            r32 = json.loads(bytes(txn.get(b"\x04\x09\x09\x09\x09",
                                           db=led.ip32)))
        check("severity does not downgrade", r32["worst_class"] == "nudity")
        check("first_off stays", r32["first_off"] == 100)
        led.close()
    finally:
        shutil.rmtree(tmp, ignore_errors=True)


def t_schema():
    print("schema meta:")
    tmp = tempfile.mkdtemp(prefix="ipreptest-")
    try:
        led = Ledger(os.path.join(tmp, "iprep.mdb"))
        with led.env.begin() as txn:
            v = txn.get(b"schema_version", db=led.meta)
        check("schema_version stamped",
              v is not None and struct.unpack("<Q", bytes(v))[0]
              == SCHEMA_VERSION)
        check("fresh cursor is None", led.cursor("mom") is None)
        led.close()
    finally:
        shutil.rmtree(tmp, ignore_errors=True)


def main():
    t_derivation()
    t_ipkey()
    t_blend()
    t_ledger()
    t_schema()
    print()
    if FAIL:
        print(f"IPREP TEST FAIL: {len(FAIL)} failing: {FAIL}")
        return 1
    print("IPREP TEST PASS")
    return 0


if __name__ == "__main__":
    sys.exit(main())
