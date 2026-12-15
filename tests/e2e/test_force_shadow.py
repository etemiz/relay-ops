#!/usr/bin/env python3
"""Focused regression tests for force-shadow evidence + migration.

Run: python3 tests/e2e/test_force_shadow.py
Needs: python3.11+ with lmdb.
"""

import asyncio
import importlib.util
import json
import os
import sys
import tempfile

ROOT = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
DISCERND = os.path.join(ROOT, "discern", "discernd.py")


def load_discernd():
    spec = importlib.util.spec_from_file_location("discernd", DISCERND)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


class WotStub:
    def get(self, pk):
        return 0.0


class Unused:
    async def post(self, *a, **k):
        return False


def batch():
    return [{"id": "a" * 64, "kind": 1, "content": "probe", "tags": [], "ip": "1.2.3.4"}]


def flags(db, pk):
    row = db.get_adj(db.adj_npub, pk.encode())
    return row[3] if row else 0


def main():
    d = load_discernd()
    tmp = tempfile.mkdtemp(prefix="relayops-force-shadow-")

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
    text = d.TextPipeline(cfg, db, WotStub(), None, "sys", Unused().post)

    pk = "11" * 32
    text.finish(pk, batch(), 0.0, "llm")
    assert not (flags(db, pk) & 1), "one low sample must NOT force-shadow"

    text.finish(pk, batch(), 0.0, "llm")
    assert flags(db, pk) & 1, "two low samples must force-shadow"
    assert db.force_flagged(pk)

    text.finish(pk, batch(), 8.0, "llm")
    assert flags(db, pk) & 1, "one good finish must NOT clear force-shadow"
    text.finish(pk, batch(), 8.0, "llm")
    assert not (flags(db, pk) & 1), "two consecutive good finishes must clear"
    assert not db.force_flagged(pk)

    # interleaved ham must not shake the flag (ban-evasion regression)
    pkE = "66" * 32
    text.finish(pkE, batch(), 0.0, "llm")
    text.finish(pkE, batch(), 0.0, "llm")
    assert flags(db, pkE) & 1
    text.finish(pkE, batch(), 10.0, "llm")
    text.finish(pkE, batch(), 0.0, "llm")
    assert flags(db, pkE) & 1, "good streak reset by a bad finish must keep the flag"

    pk2 = "22" * 32
    text.finish(pk2, batch(), 0.0, "flood", category="soft")
    text.finish(pk2, batch(), 0.0, "llm")
    assert not (flags(db, pk2) & 1), "soft finish must not count as evidence"
    text.finish(pk2, batch(), 0.0, "llm")
    assert flags(db, pk2) & 1, "two hard samples must force-shadow"

    pk3 = "33" * 32
    text.state[pk3] = {"count": 1, "hard": 1}
    assert text.rescore_allowed(pk3)
    text.state[pk3] = {"count": 10, "hard": 10}
    assert not text.rescore_allowed(pk3)
    text.state[pk3] = {"count": 50, "ema": 0.0}
    assert text.rescore_allowed(pk3), "legacy count-only rows have no confirmed evidence"

    # legacy rows: soft-heavy count must not become force-shadow evidence
    pkL = "77" * 32
    text.state[pkL] = {"count": 9, "ema": 0.0}
    text.finish(pkL, batch(), 0.0, "llm")
    assert not (flags(db, pkL) & 1), "legacy count must not count as hard evidence"
    text.finish(pkL, batch(), 0.0, "llm")
    assert flags(db, pkL) & 1, "two confirmed finishes on a legacy row must force"

    # LLM score validation: NaN/Infinity rejected, out-of-range clamped
    class LlmStub:
        def __init__(self, reply):
            self.reply = reply

        async def chat(self, messages):
            return self.reply

    async def score_with(reply):
        t = d.TextPipeline(cfg, db, WotStub(), LlmStub(reply), "sys", Unused().post)
        return await t.score_batch(pk, batch(), "single")

    assert asyncio.run(score_with('{"score": NaN}')) is None
    assert asyncio.run(score_with('{"score": Infinity}')) is None
    assert asyncio.run(score_with('{"score": -Infinity}')) is None
    assert asyncio.run(score_with('{"score": 1000000}')) == 10.0
    assert asyncio.run(score_with('{"score": -5}')) == 0.0
    assert asyncio.run(score_with('{"score": 7}')) == 7.0
    assert asyncio.run(score_with('not json')) is None
    assert asyncio.run(score_with('[1,2]')) is None

    # global rescore budget
    cfgB = dict(cfg)
    cfgB["force_rescore_per_hour"] = 2
    textB = d.TextPipeline(cfgB, db, WotStub(), None, "sys", Unused().post)
    assert textB.rescore_budget_ok()
    assert textB.rescore_budget_ok()
    assert not textB.rescore_budget_ok()

    # migration: clear only below-min flags, and only once
    db2 = d.Db(os.path.join(tmp, "migrate.mdb"))
    db2.cap = cfg["credit_cap"]
    db2.ip24_cap = cfg["credit_cap"]
    low = "44" * 32
    high = "55" * 32
    db2.save_text_state(low, {"count": 1, "hard": 1, "ema": 0.0})
    db2.save_text_state(high, {"count": 2, "hard": 2, "ema": 0.0})
    for key in (low, high):
        db2.add_adj(db2.adj_npub, key.encode(), set_mult=0.25, set_score=0.0,
                    force_shadow=True)
    n = db2.migrate_force_shadow(2)
    assert n == 1, f"migration cleared {n}, expected 1"
    assert not (flags(db2, low) & 1), "single-sample flag must be cleared"
    assert flags(db2, high) & 1, "confirmed flag must remain"
    assert db2.migrate_force_shadow(2) == 0, "migration must be guarded/idempotent"

    # migration v2: legacy count-only rows lose their flags; non-dict
    # JSON rows must not abort the repair
    db3 = d.Db(os.path.join(tmp, "migrate2.mdb"))
    db3.cap = cfg["credit_cap"]
    db3.ip24_cap = cfg["credit_cap"]
    legacy = "88" * 32
    confirmed = "99" * 32
    db3.save_text_state(legacy, {"count": 5, "ema": 0.0})
    db3.save_text_state(confirmed, {"count": 2, "hard": 2, "ema": 0.0})
    db3._mutate(db3.text_state, b"junk", b"[1, 2]")
    for key in (legacy, confirmed):
        db3.add_adj(db3.adj_npub, key.encode(), set_mult=0.25, set_score=0.0,
                    force_shadow=True)
    assert db3.migrate_force_shadow(2) == 1, "v1 with fixed fallback clears the legacy flag"
    db3.add_adj(db3.adj_npub, legacy.encode(), force_shadow=True)
    assert db3.migrate_force_shadow_v2() == 1, "v2 clears re-flagged legacy rows"
    assert not (flags(db3, legacy) & 1)
    assert flags(db3, confirmed) & 1
    assert db3.migrate_force_shadow_v2() == 0, "v2 must be guarded/idempotent"

    print("force-shadow tests OK")


if __name__ == "__main__":
    main()
