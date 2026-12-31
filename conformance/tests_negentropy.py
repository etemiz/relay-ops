#!/usr/bin/env python3
"""NIP-77 negentropy conformance tests (isolated relay-to-relay sync)."""

from __future__ import annotations

import json
import time

from harness import RelayHarness, TestFailure, event_ids, require

TESTS = []


def test(name):
    def deco(fn):
        TESTS.append((name, fn))
        return fn
    return deco


def expect_ids(actual, expected, context):
    actual_ids = {ev["id"] for ev in actual}
    expected_ids = set(expected)
    require(actual_ids == expected_ids, f"{context}: expected {expected_ids}, got {actual_ids}")


@test("nip77: negentropy sync downloads matching missing events")
def test_negentropy_sync(h):
    now = int(time.time())
    events = [
        h.factory.event("neg_sync", 49001, created_at=now + i, label="neg-sync")
        for i in range(3)
    ]
    with h.client("pub") as pub:
        for ev in events:
            pub.publish(ev, expect_accepted=True)
    filter_expr = json.dumps({
        "kinds": [49001],
        "authors": [events[0]["pubkey"]],
        "#t": ["neg-sync"],
    }, separators=(",", ":"))
    target = h.sync_from(h.url, filter_expr=filter_expr)
    try:
        with target.client("target-reader") as reader:
            found = reader.request(
                {"kinds": [49001], "authors": [events[0]["pubkey"]],
                 "#t": ["neg-sync"]}, "sync-query"
            )
            expect_ids(found, [ev["id"] for ev in events], "synced events on target")
        _, info = target.nip11()
        require(77 in info.get("supported_nips", []),
                f"target relay does not advertise NIP-77: {info.get('supported_nips')!r}")
        require(info.get("negentropy") == 1,
                f"target negentropy field wrong: {info.get('negentropy')!r}")
    finally:
        target.close()


@test("nip77: disabled negentropy returns NEG-ERR and is not advertised")
def test_negentropy_disabled(h):
    nested = RelayHarness(h.binary, h.root / "neg-disabled", seed=h.factory.seed)
    try:
        nested.start(negentropy_enabled=False)
        with nested.client("neg") as c:
            c.send(["NEG-OPEN", "neg-off", {"kinds": [1]}, "00"])
            msg = c.wait_for(
                lambda m: isinstance(m, list) and len(m) >= 3
                and m[0] == "NEG-ERR" and m[1] == "neg-off",
                "NEG-ERR for disabled negentropy",
            )
            require("negentropy" in str(msg[2]).lower(),
                    f"unexpected NEG-ERR reason: {msg!r}")
        _, info = nested.nip11()
        require(77 not in info["supported_nips"],
                f"NIP-77 advertised while disabled: {info['supported_nips']!r}")
        require("negentropy" not in info,
                f"negentropy field present while disabled: {info!r}")
    finally:
        nested.close()


@test("nip77: failed memory-backed sessions release subscription slots")
def test_negentropy_failed_sessions_release_slots(h):
    nested = RelayHarness(h.binary, h.root / "neg-slots", seed=h.factory.seed)
    try:
        nested.start(auth_enabled=False, max_subs=2, max_subs_low=2, negentropy_enabled=True)
        with nested.client("neg-slots") as c:
            for i in range(2):
                c.send(["NEG-OPEN", f"bad{i}", {"kinds": [49009]}, "00"])
                msg = c.wait_for(
                    lambda m, sid=f"bad{i}": isinstance(m, list) and len(m) >= 3
                    and m[0] == "NEG-ERR" and m[1] == sid,
                    f"NEG-ERR for bad{i}",
                )
                require(msg[0] == "NEG-ERR", f"unexpected: {msg!r}")
            c.send(["NEG-OPEN", "good", {"kinds": [49009]}, "6100000200"])
            msg = c.wait_for(
                lambda m: isinstance(m, list) and len(m) >= 3 and m[0] in ("NEG-MSG", "NEG-ERR")
                and m[1] == "good",
                "NEG-MSG after failed sessions",
            )
            require(msg[0] == "NEG-MSG", f"failed NEG sessions leaked slots: {msg!r}")
    finally:
        nested.close()


@test("nip77: malformed NEG payloads get NEG-ERR, not silence or crash")
def test_negentropy_malformed(h):
    with h.client("neg-bad") as c:
        c.send(["NEG-OPEN", "bad-hex", {"kinds": [1]}, "zzzz"])
        msg = c.wait_for(
            lambda m: isinstance(m, list) and len(m) >= 3
            and m[0] == "NEG-ERR" and m[1] == "bad-hex",
            "NEG-ERR for invalid hex",
        )
        require(msg[0] == "NEG-ERR", f"unexpected response: {msg!r}")

        c.send(["NEG-OPEN", "bad-proto", {"kinds": [1]}, "00"])
        msg = c.wait_for(
            lambda m: isinstance(m, list) and len(m) >= 3
            and m[0] == "NEG-ERR" and m[1] == "bad-proto",
            "NEG-ERR for invalid protocol payload",
        )
        require(msg[0] == "NEG-ERR", f"unexpected response: {msg!r}")

        c.send(["NEG-MSG", "no-session", "00"])
        msg = c.wait_for(
            lambda m: isinstance(m, list) and len(m) >= 3
            and m[0] == "NEG-ERR" and m[1] == "no-session",
            "NEG-ERR for unknown session",
        )
        require(msg[0] == "NEG-ERR", f"unexpected response: {msg!r}")
        # A normal REQ still works after malformed NEG messages.
        c.request({"ids": ["0" * 64]}, "after-bad-neg")
    h.assert_alive()
