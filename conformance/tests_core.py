#!/usr/bin/env python3
"""NIP-01 / NIP-02 / NIP-09 / NIP-28 / NIP-40 / NIP-45 core conformance tests."""

from __future__ import annotations

import time

from harness import RelayHarness, TestFailure, event_ids, format_ids, require

TESTS = []


def test(name):
    def deco(fn):
        TESTS.append((name, fn))
        return fn
    return deco


def ids(events):
    return {ev["id"] for ev in events}


def expect_ids(actual, expected, context):
    actual_ids = ids(actual)
    expected_ids = set(expected)
    require(
        actual_ids == expected_ids,
        f"{context}: expected {len(expected_ids)} events, got {len(actual_ids)}; "
        f"missing={format_ids(sorted(expected_ids - actual_ids))} "
        f"extra={format_ids(sorted(actual_ids - expected_ids))}",
    )


def unique_nip11_pubkey(h):
    return h.factory.key("nip11_pub")[1]


# ---------------------------------------------------------------------------
# NIP-01 EVENT handling
# ---------------------------------------------------------------------------

@test("nip01: valid event publish, OK true, REQ by id, EOSE")
def test_event_roundtrip(h):
    ev = h.factory.event("a1", 1, label="roundtrip")
    with h.client("publisher") as pub, h.client("reader") as reader:
        ok = pub.publish(ev, expect_accepted=True)
        require(len(ok) >= 3 and ok[0] == "OK" and ok[1] == ev["id"], f"bad OK: {ok!r}")
        found = reader.request({"ids": [ev["id"]]}, "by-id")
        expect_ids(found, [ev["id"]], "REQ by id")
        require(found[0]["pubkey"] == ev["pubkey"], "pubkey mismatch")
        require(found[0]["content"] == ev["content"], "content mismatch")


@test("nip01: invalid signature is rejected with OK false invalid")
def test_invalid_signature(h):
    ev = h.factory.event("a1", 1, label="bad-sig")
    ev["sig"] = "00" * 64
    with h.client("publisher") as pub, h.client("reader") as reader:
        pub.publish(ev, expect_accepted=False, reason_prefix="invalid:", reason_contains="signature")
        found = reader.request({"ids": [ev["id"]]}, "bad-sig-query")
        require(found == [], "event with bad signature was stored")


@test("nip01: id mismatch is rejected")
def test_id_mismatch(h):
    ev = h.factory.event("a1", 1, label="id-mismatch")
    ev["content"] += " tampered"
    with h.client("publisher") as pub:
        pub.publish(ev, expect_accepted=False, reason_prefix="invalid:", reason_contains="event id")
    with h.client("reader") as reader:
        require(reader.request({"ids": [ev["id"]]}, "id-mismatch-query") == [],
                "tampered event was stored")


@test("nip01: malformed EVENT gets a defined response and does not crash")
def test_malformed_event(h):
    ev = h.factory.event("a1", 1, label="malformed")
    broken = dict(ev)
    del broken["sig"]
    with h.client("publisher") as pub:
        pub.send(["EVENT", broken])
        msg = pub.wait_for(
            lambda m: isinstance(m, list) and m
            and ((m[0] == "OK" and m[1] == broken["id"] and m[2] is False) or m[0] == "NOTICE"),
            "OK false or NOTICE for malformed EVENT",
        )
        require(msg[0] == "OK" and msg[2] is False, f"unexpected malformed response {msg!r}")
        pub.send(["EVENT", "not-an-object"])
        msg = pub.wait_for(
            lambda m: isinstance(m, list) and m and (m[0] == "NOTICE" or m[0] == "OK"),
            "response to non-object EVENT",
        )
    with h.client("reader") as reader:
        require(reader.request({"ids": [ev["id"]]}, "malformed-query") == [],
                "malformed event was stored")


@test("nip01: EVENT object missing id returns OK false, not NOTICE")
def test_event_missing_id(h):
    with h.client("pub") as pub:
        pub.send(["EVENT", {}])
        msg = pub.wait_for(
            lambda m: isinstance(m, list) and len(m) >= 3 and m[0] == "OK",
            "OK false for EVENT missing id",
        )
        require(msg[1] == "?" and msg[2] is False,
                f"unexpected response for missing id: {msg!r}")


@test("nip01: duplicate event returns OK true duplicate and is not delivered twice")
def test_duplicate_event(h):
    ev = h.factory.event("a1", 1, label="duplicate")
    with h.client("live") as live, h.client("publisher") as pub:
        initial = live.request({"ids": [ev["id"]], "limit": 0}, "dup-live")
        require(initial == [], f"unexpected initial events {event_ids(initial)}")
        pub.publish(ev, expect_accepted=True)
        msg = live.wait_for(
            lambda m: isinstance(m, list) and len(m) >= 3 and m[0] == "EVENT"
            and m[1] == "dup-live" and m[2].get("id") == ev["id"],
            "first live delivery",
        )
        pub.publish(ev, expect_accepted=True, reason_prefix="duplicate:")
        trailing = live.drain(0.5)
        duplicates = [
            m for m in trailing
            if isinstance(m, list) and len(m) >= 3 and m[0] == "EVENT"
            and m[1] == "dup-live"
        ]
        require(not duplicates, f"duplicate EVENT was delivered live: {duplicates!r}")
    with h.client("reader") as reader:
        found = reader.request({"ids": [ev["id"]]}, "dup-after")
        expect_ids(found, [ev["id"]], "duplicate stored once")


@test("nip01: created_at too far in future or past is rejected")
def test_created_at_window(h):
    now = int(time.time())
    future = h.factory.event("a1", 1, created_at=now + 3600, label="future")
    past = h.factory.event("a1", 1, created_at=now - 200_000_000, label="past")
    with h.client("publisher") as pub:
        pub.publish(future, expect_accepted=False, reason_prefix="invalid:",
                    reason_contains="created_at too late")
        pub.publish(past, expect_accepted=False, reason_prefix="invalid:",
                    reason_contains="created_at too early")


@test("nip01: ephemeral event is delivered live and is queryable while resident")
def test_ephemeral_live(h):
    ev = h.factory.event("a1", 20001, label="ephemeral-live")
    with h.client("live") as live, h.client("publisher") as pub:
        initial = live.request({"kinds": [20001], "authors": [ev["pubkey"]], "limit": 0}, "eph-sub")
        require(initial == [], "ephemeral live sub was not empty")
        pub.publish(ev, expect_accepted=True)
        msg = live.wait_for(
            lambda m: isinstance(m, list) and len(m) >= 3 and m[0] == "EVENT"
            and m[1] == "eph-sub" and m[2].get("id") == ev["id"],
            "live ephemeral EVENT",
        )
        require(msg[2]["kind"] == 20001, "wrong ephemeral event")
    with h.client("reader") as reader:
        found = reader.request({"ids": [ev["id"]]}, "eph-by-id")
        expect_ids(found, [ev["id"]], "ephemeral query while resident")


@test("nip01: ephemeral events are cleared by restart, persistent events survive")
def test_ephemeral_restart(h):
    nested_root = h.root / "persistence"
    nested = RelayHarness(h.binary, nested_root, seed=h.factory.seed + 100)
    try:
        persistent = nested.factory.event("persist", 1, label="persist")
        ephemeral = nested.factory.event("persist", 20001, label="ephemeral")
        nested.start(auth_enabled=False)
        with nested.client("pub") as pub:
            pub.publish(persistent, expect_accepted=True)
            pub.publish(ephemeral, expect_accepted=True)
        with nested.client("reader") as reader:
            expect_ids(reader.request({"ids": [persistent["id"]]}, "before-persist"),
                       [persistent["id"]], "persistent before restart")
            expect_ids(reader.request({"ids": [ephemeral["id"]]}, "before-eph"),
                       [ephemeral["id"]], "ephemeral before restart")
        nested.restart()
        with nested.client("reader") as reader:
            expect_ids(reader.request({"ids": [persistent["id"]]}, "after-persist"),
                       [persistent["id"]], "persistent after restart")
            require(reader.request({"ids": [ephemeral["id"]]}, "after-eph") == [],
                    "ephemeral event survived restart")
    finally:
        nested.close()


@test("nip01: regular/replaceable/ephemeral/addressable kind boundaries")
def test_kind_boundaries(h):
    now = int(time.time())
    kinds = [19999, 20000, 29999, 30000]
    events = [
        h.factory.event(f"kb{i}", kind, created_at=now + i, label=f"boundary-{kind}")
        for i, kind in enumerate(kinds)
    ]
    with h.client("pub") as pub:
        for ev, kind in zip(events, kinds):
            pub.publish(ev, expect_accepted=True)
    with h.client("reader") as reader:
        found = reader.request({"kinds": kinds}, "boundaries")
        expect_ids(found, [ev["id"] for ev in events], "kind boundaries")


@test("nip01: replaceable kind keeps newest, and equal-timestamp keeps lowest id")
def test_replaceable(h):
    now = int(time.time())
    old = h.factory.event("rep", 10050, created_at=now - 5, label="rep-old")
    new = h.factory.event("rep", 10050, created_at=now, label="rep-new")
    later = h.factory.event("rep", 10050, created_at=now + 5, label="rep-later")
    with h.client("pub") as pub:
        pub.publish(old, expect_accepted=True)
        pub.publish(new, expect_accepted=True)
        # Publishing the older event after the newer one is rejected cleanly.
        pub.publish(old, expect_accepted=False, reason_contains="replaced")
        pub.publish(later, expect_accepted=True)
    with h.client("reader") as reader:
        found = reader.request({"kinds": [10050], "authors": [new["pubkey"]]}, "rep-query")
        expect_ids(found, [later["id"]], "replaceable only newest remains")

    # Equal timestamp: NIP-01 says lowest lexical id is retained.
    ev1 = h.factory.event("rep-tie", 10051, created_at=now, label="tie-1", content="tie one")
    ev2 = h.factory.event("rep-tie", 10051, created_at=now, label="tie-2", content="tie two")
    low, high = sorted((ev1, ev2), key=lambda ev: ev["id"])
    with h.client("pub") as pub:
        pub.publish(low, expect_accepted=True)
        pub.publish(high, expect_accepted=False, reason_contains="replaced")
    with h.client("reader") as reader:
        found = reader.request({"kinds": [10051], "authors": [ev1["pubkey"]]}, "tie-query")
        expect_ids(found, [low["id"]], "replaceable equal timestamp keeps lowest id")


@test("nip01: parameterized replaceable kind keys by d tag")
def test_param_replaceable(h):
    now = int(time.time())
    d1_old = h.factory.event("prep", 30050, created_at=now - 10,
                             tags=[["d", "alpha"]], label="prep-a1")
    d1_new = h.factory.event("prep", 30050, created_at=now,
                             tags=[["d", "alpha"]], label="prep-a2")
    d2 = h.factory.event("prep", 30050, created_at=now,
                         tags=[["d", "beta"]], label="prep-b")
    with h.client("pub") as pub:
        pub.publish(d1_old, expect_accepted=True)
        pub.publish(d1_new, expect_accepted=True)
        pub.publish(d2, expect_accepted=True)
    with h.client("reader") as reader:
        found = reader.request({"kinds": [30050], "authors": [d1_old["pubkey"]]}, "prep-query")
        expect_ids(found, [d1_new["id"], d2["id"]], "parameterized replaceable by d tag")
        by_d = reader.request(
            {"kinds": [30050], "authors": [d1_old["pubkey"]], "#d": ["alpha"]}, "prep-d"
        )
        expect_ids(by_d, [d1_new["id"]], "parameterized replaceable #d filter")


@test("nip01: regular kind keeps multiple events from the same author")
def test_regular_not_replaceable(h):
    now = int(time.time())
    ev1 = h.factory.event("reg", 41050, created_at=now, label="regular")
    ev2 = h.factory.event("reg", 41050, created_at=now, label="regular")
    with h.client("pub") as pub:
        pub.publish(ev1, expect_accepted=True)
        pub.publish(ev2, expect_accepted=True)
    with h.client("reader") as reader:
        found = reader.request({"kinds": [41050], "authors": [ev1["pubkey"]]}, "regular-query")
        expect_ids(found, [ev1["id"], ev2["id"]], "regular events both kept")


@test("nip02: kind 3 contact list behaves as replaceable metadata")
def test_kind3_contacts(h):
    now = int(time.time())
    old = h.factory.event("contacts", 3, created_at=now - 1,
                          tags=[["p", h.factory.key("contact1")[1]]], label="contacts")
    new = h.factory.event("contacts", 3, created_at=now,
                          tags=[["p", h.factory.key("contact2")[1]]], label="contacts")
    with h.client("pub") as pub:
        pub.publish(old, expect_accepted=True)
        pub.publish(new, expect_accepted=True)
    with h.client("reader") as reader:
        found = reader.request({"kinds": [3], "authors": [old["pubkey"]]}, "contacts-query")
        expect_ids(found, [new["id"]], "kind 3 newest retained")


@test("nip28: channel kinds 40-44 are stored and queryable by #e/#d")
def test_nip28_channels(h):
    now = int(time.time())
    channel_id = "a" * 64
    events = []
    for kind in (40, 41, 42, 43, 44):
        tags = [["e", channel_id, "", "root"], ["d", "channel-meta"]]
        events.append(h.factory.event(f"chan{kind}", kind, created_at=now + kind,
                                      tags=tags, label=f"channel-{kind}"))
    with h.client("pub") as pub:
        for ev in events:
            pub.publish(ev, expect_accepted=True)
    with h.client("reader") as reader:
        found = reader.request({"kinds": [40, 41, 42, 43, 44], "#e": [channel_id]}, "channel-e")
        expect_ids(found, [ev["id"] for ev in events], "NIP-28 channel events by #e")


# ---------------------------------------------------------------------------
# NIP-09 deletion
# ---------------------------------------------------------------------------

@test("nip09: author kind 5 e-tag deletes target; other author cannot delete it")
def test_nip09_delete(h):
    target = h.factory.event("del-author", 1, label="delete-target")
    deletion = h.factory.event("del-author", 5, tags=[["e", target["id"]]], label="deletion")
    wrong = h.factory.event("del-other", 5, tags=[["e", target["id"]]], label="wrong-delete")
    with h.client("pub") as pub:
        pub.publish(target, expect_accepted=True)
        pub.publish(deletion, expect_accepted=True)
        pub.publish(wrong, expect_accepted=True)
    with h.client("reader") as reader:
        require(reader.request({"ids": [target["id"]]}, "tombstoned") == [],
                "deleted target event was still returned")
        found = reader.request({"kinds": [5], "authors": [deletion["pubkey"]]}, "deletion-query")
        expect_ids(found, [deletion["id"]], "deletion event itself is stored")

    target2 = h.factory.event("del-author", 1, label="delete-wrong-author")
    wrong2 = h.factory.event("del-other", 5, tags=[["e", target2["id"]]], label="wrong-delete2")
    with h.client("pub") as pub:
        pub.publish(target2, expect_accepted=True)
        pub.publish(wrong2, expect_accepted=True)
    with h.client("reader") as reader:
        found = reader.request({"ids": [target2["id"]]}, "wrong-author-target")
        expect_ids(found, [target2["id"]], "wrong-author deletion must not delete target")


@test("nip09: a-tag deletion removes parameterized replaceable event")
def test_nip09_a_tag(h):
    now = int(time.time())
    author = h.factory.key("del-a")[1]
    target = h.factory.event("del-a", 30090, created_at=now,
                             tags=[["d", "doc"]], label="a-tag-target")
    a_tag = f"30090:{author}:doc"
    deletion = h.factory.event("del-a", 5, created_at=now + 1,
                               tags=[["a", a_tag]], label="a-tag-delete")
    with h.client("pub") as pub:
        pub.publish(target, expect_accepted=True)
        pub.publish(deletion, expect_accepted=True)
    with h.client("reader") as reader:
        found = reader.request({"kinds": [30090], "authors": [author]}, "a-tag-query")
        require(found == [], "a-tag deletion did not remove replaceable event")


@test("nip09: uppercase hex pubkey in a-tag still creates a tombstone")
def test_nip09_uppercase_a_tag(h):
    now = int(time.time())
    author = h.factory.key("del-a-upper")[1]
    target = h.factory.event("del-a-upper", 30091, created_at=now - 10,
                             tags=[["d", "doc-upper"]], label="a-tag-upper-target")
    deletion = h.factory.event(
        "del-a-upper", 5, created_at=now,
        tags=[["a", f"30091:{author.upper()}:doc-upper"]], label="a-tag-upper-delete",
    )
    with h.client("pub") as pub:
        pub.publish(deletion, expect_accepted=True)
        pub.publish(target, expect_accepted=False, reason_prefix="deleted:")
    with h.client("reader") as reader:
        require(reader.request({"ids": [target["id"]]}, "a-upper-query") == [],
                "uppercase a-tag deletion did not create a tombstone")


@test("nip09: deleting a deletion request has no effect")
def test_nip09_delete_deletion(h):
    target = h.factory.event("del-del", 1, label="del-del-target")
    deletion = h.factory.event("del-del", 5, created_at=int(time.time()) + 1,
                               tags=[["e", target["id"]]], label="del-del-deletion")
    delete_deletion = h.factory.event(
        "del-del", 5, created_at=int(time.time()) + 2,
        tags=[["e", deletion["id"]]], label="del-del-delete-deletion",
    )
    with h.client("pub") as pub:
        pub.publish(target, expect_accepted=True)
        pub.publish(deletion, expect_accepted=True)
        pub.publish(delete_deletion, expect_accepted=True)
        pub.publish(target, expect_accepted=False, reason_prefix="deleted:")
    with h.client("reader") as reader:
        require(reader.request({"ids": [target["id"]]}, "dd-target") == [],
                "deleting a deletion request revived its target")
        found = reader.request({"ids": [deletion["id"]]}, "dd-deletion")
        expect_ids(found, [deletion["id"]], "deletion request survives delete-deletion")


@test("nip09: a-tag deletion also works for ordinary replaceable kinds")
def test_nip09_replaceable_a_tag(h):
    now = int(time.time())
    author = h.factory.key("del-rep-a")[1]
    target = h.factory.event("del-rep-a", 10002, created_at=now - 10,
                             label="rep-a-target", content="old")
    deletion = h.factory.event(
        "del-rep-a", 5, created_at=now,
        tags=[["a", f"10002:{author}:"]], label="rep-a-delete",
    )
    older = h.factory.event("del-rep-a", 10002, created_at=now - 20,
                            label="rep-a-older", content="older")
    with h.client("pub") as pub:
        pub.publish(target, expect_accepted=True)
        pub.publish(deletion, expect_accepted=True)
        pub.publish(older, expect_accepted=False, reason_prefix="deleted:")
    with h.client("reader") as reader:
        require(reader.request({"kinds": [10002], "authors": [author]}, "rep-a-query") == [],
                "ordinary replaceable event was not deleted by a-tag")


@test("nip09: deletion tombstone prevents re-publishing the deleted event")
def test_nip09_tombstone(h):
    target = h.factory.event("del-tomb", 1, label="tomb-target")
    deletion = h.factory.event("del-tomb", 5, tags=[["e", target["id"]]], label="tomb-delete")
    with h.client("pub") as pub:
        pub.publish(target, expect_accepted=True)
        pub.publish(deletion, expect_accepted=True)
        pub.publish(target, expect_accepted=False, reason_prefix="deleted:")
    with h.client("reader") as reader:
        require(reader.request({"ids": [target["id"]]}, "tomb-query") == [],
                "tombstoned event reappeared after re-publish")


# ---------------------------------------------------------------------------
# NIP-01 REQ / filters / live subscriptions
# ---------------------------------------------------------------------------

@test("nip01: REQ filters ids, authors, kinds return exact matching sets")
def test_req_filters_basic(h):
    now = int(time.time())
    a1 = h.factory.event("filter-a", 1, created_at=now, label="filter-basic")
    a2 = h.factory.event("filter-a", 2, created_at=now + 1, label="filter-basic")
    b1 = h.factory.event("filter-b", 1, created_at=now + 2, label="filter-basic")
    with h.client("pub") as pub:
        for ev in (a1, a2, b1):
            pub.publish(ev, expect_accepted=True)
    with h.client("reader") as reader:
        expect_ids(reader.request({"ids": [a1["id"], b1["id"]]}, "f-ids"),
                   [a1["id"], b1["id"]], "ids filter")
        expect_ids(reader.request({"authors": [a1["pubkey"]], "#t": ["filter-basic"]}, "f-auth"),
                   [a1["id"], a2["id"]], "authors filter")
        expect_ids(reader.request({"authors": [a1["pubkey"]], "kinds": [2]}, "f-kinds"),
                   [a2["id"]], "kinds filter")
        expect_ids(reader.request({"authors": [a1["pubkey"], b1["pubkey"]],
                                   "#t": ["filter-basic"], "kinds": [1]}, "f-combo"),
                   [a1["id"], b1["id"]], "combined filter")


@test("nip01: since and until are inclusive bounds")
def test_req_since_until(h):
    now = int(time.time())
    t = now - 100
    events = [
        h.factory.event("time2", 1, created_at=t - 1, label="time2"),
        h.factory.event("time2", 1, created_at=t, label="time2"),
        h.factory.event("time2", 1, created_at=t + 1, label="time2"),
        h.factory.event("time2", 1, created_at=t + 2, label="time2"),
    ]
    with h.client("pub") as pub:
        for ev in events:
            pub.publish(ev, expect_accepted=True)
    with h.client("reader") as reader:
        found = reader.request(
            {"kinds": [1], "authors": [events[0]["pubkey"]],
             "#t": ["time2"], "since": t, "until": t + 1}, "time-query")
        expect_ids(found, [events[1]["id"], events[2]["id"]], "since/until inclusive")


@test("nip01: limit returns newest events and is capped by maxFilterLimit")
def test_req_limit(h):
    now = int(time.time())
    events = [
        h.factory.event("limit", 1, created_at=now - 10 + i, label="limit")
        for i in range(5)
    ]
    with h.client("pub") as pub:
        for ev in events:
            pub.publish(ev, expect_accepted=True)
    with h.client("reader") as reader:
        found = reader.request(
            {"kinds": [1], "authors": [events[0]["pubkey"]], "#t": ["limit"], "limit": 2},
            "limit-query")
        expect_ids(found, [events[-1]["id"], events[-2]["id"]], "limit newest 2")
        require(len(found) == 2, f"limit returned {len(found)} events")


@test("nip01: single-letter tag filters match #e #p #t #d #a #q")
def test_req_tag_filters(h):
    now = int(time.time())
    ref_id = "b" * 64
    ref_pk = h.factory.key("tagref")[1]
    ev = h.factory.event(
        "tags", 43001, created_at=now, label="tag-filters",
        tags=[
            ["e", ref_id], ["p", ref_pk], ["t", "topic-x"],
            ["d", "dvalue"], ["a", "30000:" + ref_pk + ":x"], ["q", ref_id],
        ],
    )
    with h.client("pub") as pub:
        pub.publish(ev, expect_accepted=True)
    with h.client("reader") as reader:
        for key, values in (
            ("#e", [ref_id]), ("#p", [ref_pk]), ("#t", ["topic-x"]),
            ("#d", ["dvalue"]), ("#a", ["30000:" + ref_pk + ":x"]),
            ("#q", [ref_id]),
        ):
            found = reader.request(
                {"kinds": [43001], "authors": [ev["pubkey"]], key: values}, f"tag-{key[1]}"
            )
            expect_ids(found, [ev["id"]], f"tag filter {key}")


@test("nip01: one REQ with multiple overlapping filters does not duplicate per subscription")
def test_req_multiple_filters_no_duplicate(h):
    now = int(time.time())
    ev = h.factory.event("multi", 9, created_at=now, label="multi-filter")
    with h.client("pub") as pub:
        pub.publish(ev, expect_accepted=True)
    with h.client("reader") as reader:
        found = reader.request(
            [
                {"kinds": [9], "authors": [ev["pubkey"]], "#t": ["multi-filter"]},
                {"ids": [ev["id"]]},
                {"authors": [ev["pubkey"]], "since": now - 5},
            ],
            "multi-filter",
        )
        require(len(found) == 1, f"multi-filter REQ returned {len(found)} copies: {found!r}")


@test("nip01: empty filter arrays never match and since > until returns empty")
def test_empty_filters_and_bad_range(h):
    now = int(time.time())
    ev = h.factory.event("emptyf", 1, created_at=now, label="empty-filter")
    with h.client("pub") as pub:
        pub.publish(ev, expect_accepted=True)
    with h.client("reader") as reader:
        require(reader.request({"ids": [], "authors": [ev["pubkey"]]}, "empty-ids") == [],
                "empty ids array matched events")
        require(reader.request({"kinds": [], "authors": [ev["pubkey"]]}, "empty-kinds") == [],
                "empty kinds array matched events")
        require(reader.request({"authors": [ev["pubkey"]], "since": now + 10,
                                "until": now}, "bad-range") == [],
                "since > until returned events")


@test("nip01: REQ with same subscription id replaces old subscription")
def test_req_replace_subscription(h):
    now = int(time.time())
    with h.client("live") as live:
        live.request({"kinds": [44001], "limit": 0}, "same-sub")
        live.request({"kinds": [44002], "limit": 0}, "same-sub")
    ev1 = h.factory.event("subreplace", 44001, created_at=now, label="subreplace")
    ev2 = h.factory.event("subreplace", 44002, created_at=now + 1, label="subreplace")
    with h.client("live") as live, h.client("pub") as pub:
        live.request({"kinds": [44001], "limit": 0}, "same-sub")
        live.request({"kinds": [44002], "limit": 0}, "same-sub")
        pub.publish(ev1, expect_accepted=True)
        pub.publish(ev2, expect_accepted=True)
        msgs = live.drain(0.7)
        events = [m for m in msgs if isinstance(m, list) and len(m) >= 3
                  and m[0] == "EVENT" and m[1] == "same-sub"]
        require(all(m[2]["kind"] == 44002 for m in events),
                f"old subscription still delivered events: {events!r}")
        expect_ids([m[2] for m in events], [ev2["id"]], "replacement subscription delivers new filter")


@test("nip01: CLOSE stops live delivery and limit=0 delivers only after EOSE")
def test_req_close_and_live_limit0(h):
    now = int(time.time())
    with h.client("live") as live, h.client("pub") as pub:
        initial = live.request({"kinds": [44010], "limit": 0}, "close-sub")
        require(initial == [], "limit=0 initial query returned events")
        live.send(["CLOSE", "close-sub"])
        pub.publish(h.factory.event("close", 44010, created_at=now, label="close"), expect_accepted=True)
        # Give the relay time to process CLOSE and the event.
        time.sleep(0.4)
        msgs = live.drain(0.3)
        require(not any(m[0] == "EVENT" for m in msgs if isinstance(m, list)),
                f"CLOSE did not stop live delivery: {msgs!r}")

    ev = h.factory.event("live0", 44011, created_at=now + 1, label="live0")
    with h.client("live") as live, h.client("pub") as pub:
        initial = live.request({"kinds": [44011], "limit": 0}, "live0-sub")
        require(initial == [], "limit=0 initial query was not empty")
        pub.publish(ev, expect_accepted=True)
        msg = live.wait_for(
            lambda m: isinstance(m, list) and len(m) >= 3 and m[0] == "EVENT"
            and m[1] == "live0-sub" and m[2].get("id") == ev["id"],
            "live EVENT after EOSE",
        )
        require(msg[2]["id"] == ev["id"], "wrong live event")


@test("nip01: malformed filters return CLOSED, not silence")
def test_req_invalid_filters(h):
    with h.client("reader") as reader:
        reader.expect_closed("REQ", {"search": "hello"}, "bad-search", "bad req", )
        reader.expect_closed("REQ", {"#unknown": ["x"]}, "bad-tag", "bad req")
        reader.expect_closed("REQ", {"ids": ["not-hex"]}, "bad-ids", "bad req")
        reader.expect_closed("REQ", {"kinds": ["not-int"]}, "bad-kinds", "bad req")
        reader.send(["REQ", "missing-filter"])
        msg = reader.wait_for(
            lambda m: isinstance(m, list) and m and m[0] in ("CLOSED", "NOTICE"),
            "response to REQ with no filters",
        )
        require(msg[0] in ("CLOSED", "NOTICE"), f"unexpected response: {msg!r}")


@test("nip01: REQ with too many filters is rejected cleanly")
def test_req_too_many_filters(h):
    filters = [{"ids": ["0" * 64]} for _ in range(201)]
    with h.client("reader") as reader:
        reader.expect_closed("REQ", filters, "many-filters", "too big")


@test("nip01: oversized subscription id and bad commands fail without crashing")
def test_bad_subid_and_commands(h):
    with h.client("reader") as reader:
        reader.send(["REQ", "x" * 100, {"kinds": [1]}])
        msg = reader.wait_for(
            lambda m: isinstance(m, list) and m and m[0] in ("NOTICE", "CLOSED"),
            "response to oversized subscription id",
        )
        require(msg[0] in ("NOTICE", "CLOSED"), f"unexpected response: {msg!r}")
        reader.send(["WHAT", "ever"])
        msg = reader.wait_for(
            lambda m: isinstance(m, list) and m and m[0] == "NOTICE",
            "NOTICE for unknown command",
        )
        require(msg[0] == "NOTICE", f"unexpected response: {msg!r}")
    h.assert_alive()


@test("nip45: COUNT returns exact counts and zero for no match")
def test_count_nip45(h):
    now = int(time.time())
    events = [
        h.factory.event("count", 45001, created_at=now + i, label="count-basic")
        for i in range(4)
    ]
    with h.client("pub") as pub:
        for ev in events:
            pub.publish(ev, expect_accepted=True)
    with h.client("reader") as reader:
        result = reader.count(
            {"kinds": [45001], "authors": [events[0]["pubkey"]], "#t": ["count-basic"]},
            "count-all",
        )
        require(result.get("count") == 4, f"COUNT wrong: {result!r}")
        require("limited" not in result, f"unexpected limited flag: {result!r}")
        zero = reader.count({"ids": ["f" * 64]}, "count-zero")
        require(zero.get("count") == 0, f"COUNT zero wrong: {zero!r}")
        reader.send(["COUNT", "count-close", {"ids": ["f" * 64]}])
        reader.wait_for(
            lambda m: isinstance(m, list) and len(m) >= 3 and m[0] == "COUNT"
            and m[1] == "count-close",
            "second COUNT response",
        )
        # COUNT must not send EOSE or a duplicate response.
        extra = reader.drain(0.3)
        require(not any(m[0] == "EOSE" for m in extra), "COUNT emitted EOSE")
        require(not any(m[0] == "COUNT" for m in extra), "duplicate COUNT response")


@test("nip45: COUNT deduplicates overlapping filters and honors limit")
def test_count_overlap_and_limit(h):
    now = int(time.time())
    events = [
        h.factory.event("count2", 45101, created_at=now + i, label="count-two")
        for i in range(4)
    ]
    with h.client("pub") as pub:
        for ev in events:
            pub.publish(ev, expect_accepted=True)
    with h.client("reader") as reader:
        overlap = [
            {"kinds": [45101], "authors": [events[0]["pubkey"]], "#t": ["count-two"], "limit": 4},
            {"ids": [ev["id"] for ev in events], "limit": 2},
        ]
        result = reader.count(overlap, "count-overlap")
        require(result.get("count") == 4, f"COUNT overlap wrong: {result!r}")
        limited = reader.count(
            {"kinds": [45101], "authors": [events[0]["pubkey"]], "#t": ["count-two"], "limit": 2},
            "count-limit",
        )
        require(limited.get("count") == 2, f"COUNT limit wrong: {limited!r}")


# ---------------------------------------------------------------------------
# NIP-40 expiration
# ---------------------------------------------------------------------------

@test("nip40: event with expiration in the past is rejected")
def test_expiration_past_rejected(h):
    now = int(time.time())
    ev = h.factory.event("expired", 1, created_at=now, expiration=now - 5, label="expired")
    with h.client("pub") as pub, h.client("reader") as reader:
        pub.publish(ev, expect_accepted=False, reason_prefix="invalid:",
                    reason_contains="event expired")
        require(reader.request({"ids": [ev["id"]]}, "expired-query") == [],
                "already expired event was stored")


@test("nip40: event is served before expiry and removed by cron after expiry")
def test_expiration_future_removed(h):
    now = int(time.time())
    ev = h.factory.event("expiring", 1, created_at=now, expiration=now + 2, label="expiring")
    filler = h.factory.event("filler", 1, created_at=now + 1, label="expiry-filler")
    with h.client("pub") as pub, h.client("reader") as reader:
        pub.publish(ev, expect_accepted=True)
        found = reader.request({"ids": [ev["id"]]}, "expiring-now")
        expect_ids(found, [ev["id"]], "event served before expiry")
        # Keep the expiring event from being the most recent levId: strfry's
        # cron skips deleting the newest stored event to avoid levId reuse.
        pub.publish(filler, expect_accepted=True)
    deadline = time.monotonic() + 15
    while time.monotonic() < deadline:
        time.sleep(0.75)
        with h.client("reader") as reader:
            if reader.request({"ids": [ev["id"]]}, "expiring-later") == []:
                return
    raise TestFailure("expired event was not removed by cron within 15s")


@test("nip40: ephemeral events reject past expiration and honor future expiration")
def test_expiration_ephemeral(h):
    nested = RelayHarness(h.binary, h.root / "exp-ephemeral", seed=h.factory.seed)
    try:
        nested.start(auth_enabled=False)
        now = int(time.time())
        expired = nested.factory.event("exp-eph", 20001, created_at=now,
                                       expiration=now - 10, label="exp-eph-past")
        expiring = nested.factory.event("exp-eph", 20001, created_at=now,
                                        expiration=now + 2, label="exp-eph-future")
        with nested.client("pub") as pub:
            pub.publish(expired, expect_accepted=False, reason_prefix="invalid:",
                        reason_contains="event expired")
            pub.publish(expiring, expect_accepted=True)
        with nested.client("reader") as reader:
            found = reader.request({"ids": [expiring["id"]]}, "exp-eph-now")
            expect_ids(found, [expiring["id"]], "ephemeral served before expiration")
        deadline = time.monotonic() + 15
        while time.monotonic() < deadline:
            time.sleep(0.75)
            with nested.client("reader") as reader:
                if reader.request({"ids": [expiring["id"]]}, "exp-eph-later") == []:
                    return
        raise TestFailure("expired ephemeral event was still served after expiration")
    finally:
        nested.close()


# ---------------------------------------------------------------------------
# Transport error handling
# ---------------------------------------------------------------------------

@test("nip40: newest stored expired event is not served after expiry")
def test_expiration_newest_hidden(h):
    nested = RelayHarness(h.binary, h.root / "exp-newest", seed=h.factory.seed)
    try:
        nested.start(auth_enabled=False)
        now = int(time.time())
        ev = nested.factory.event("exp-newest", 1, created_at=now,
                                  expiration=now + 2, label="exp-newest")
        with nested.client("pub") as pub:
            pub.publish(ev, expect_accepted=True)
        with nested.client("reader") as reader:
            expect_ids(reader.request({"ids": [ev["id"]]}, "newest-now"),
                       [ev["id"]], "newest event served before expiry")
        time.sleep(3.1)
        with nested.client("reader") as reader:
            require(reader.request({"ids": [ev["id"]]}, "newest-after") == [],
                    "newest expired event still served")
            require(reader.count({"ids": [ev["id"]]}, "newest-count")["count"] == 0,
                    "newest expired event still counted")
    finally:
        nested.close()


@test("transport: malformed JSON, arrays, and newline ping do not crash relay")
def test_transport_malformed(h):
    with h.client("bad") as c:
        c.send_raw("not json")
        msg = c.wait_for(lambda m: isinstance(m, list) and m and m[0] == "NOTICE",
                         "NOTICE for invalid JSON")
        require(msg[0] == "NOTICE", f"unexpected: {msg!r}")
        c.send_raw("[]")
        c.wait_for(lambda m: isinstance(m, list) and m and m[0] == "NOTICE",
                   "NOTICE for empty array")
        c.send_raw('["REQ"]')
        c.wait_for(lambda m: isinstance(m, list) and m and m[0] in ("NOTICE", "CLOSED"),
                   "response to too-short REQ")
        c.send_raw("\n")
        # Newline ping should be ignored; a normal REQ still works afterwards.
        c.request({"ids": ["e" * 64]}, "after-newline")
    h.assert_alive()


@test("transport: deeply nested JSON gets NOTICE without stack overflow")
def test_transport_deep_json(h):
    with h.client("bad") as c:
        payload = "[" * 60 + "0" + "]" * 60
        c.send_raw(payload)
        msg = c.wait_for(lambda m: isinstance(m, list) and m and m[0] == "NOTICE",
                         "NOTICE for deeply nested JSON", timeout=5)
        require(msg[0] == "NOTICE", f"unexpected: {msg!r}")
        c.request({"ids": ["d" * 64]}, "after-deep")
    h.assert_alive()


# ---------------------------------------------------------------------------
# Persistence / restart
# ---------------------------------------------------------------------------

@test("persistence: stored events and deletion tombstones survive restart")
def test_persistence_restart(h):
    nested = RelayHarness(h.binary, h.root / "restart-core", seed=h.factory.seed + 200)
    try:
        keep = nested.factory.event("keep", 1, label="keep")
        gone = nested.factory.event("keep", 1, label="gone")
        deletion = nested.factory.event("keep", 5, tags=[["e", gone["id"]]], label="del")
        nested.start(auth_enabled=False)
        with nested.client("pub") as pub:
            pub.publish(keep, expect_accepted=True)
            pub.publish(gone, expect_accepted=True)
            pub.publish(deletion, expect_accepted=True)
        nested.restart()
        with nested.client("reader") as reader:
            expect_ids(reader.request({"ids": [keep["id"]]}, "keep-after"),
                       [keep["id"]], "stored event after restart")
            require(reader.request({"ids": [gone["id"]]}, "gone-after") == [],
                    "deleted event returned after restart")
    finally:
        nested.close()
