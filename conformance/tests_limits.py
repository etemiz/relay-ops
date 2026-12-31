#!/usr/bin/env python3
"""Policy-limit behavior tests (limits are configurable and isolated)."""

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


def nested(h, name, **kwargs):
    n = RelayHarness(h.binary, h.root / name, seed=h.factory.seed)
    n.start(auth_enabled=kwargs.pop("auth_enabled", True), **kwargs)
    return n


def expect_ids(actual, expected, context):
    actual_ids = {ev["id"] for ev in actual}
    expected_ids = set(expected)
    require(actual_ids == expected_ids, f"{context}: expected {expected_ids}, got {actual_ids}")


@test("limits: maxFilterLimit caps REQ results to newest N")
def test_max_filter_limit(h):
    n = nested(h, "max-filter-limit", max_filter_limit=2)
    try:
        now = int(time.time())
        events = [n.factory.event("lim", 1, created_at=now + i, label="lim") for i in range(5)]
        with n.client("pub") as pub:
            for ev in events:
                pub.publish(ev, expect_accepted=True)
        with n.client("reader") as reader:
            found = reader.request({"kinds": [1], "authors": [events[0]["pubkey"]],
                                    "#t": ["lim"], "limit": 100}, "limit-cap")
            require(len(found) == 2, f"maxFilterLimit=2 returned {len(found)} events")
            expect_ids(found, [events[-1]["id"], events[-2]["id"]], "newest two")
    finally:
        n.close()


@test("limits: COUNT cap sets limited=true and COUNT disabled returns CLOSED")
def test_count_cap_and_disabled(h):
    n = nested(h, "count-cap", max_filter_limit_count=2)
    try:
        now = int(time.time())
        events = [n.factory.event("cc", 1, created_at=now + i, label="cc") for i in range(5)]
        with n.client("pub") as pub:
            for ev in events:
                pub.publish(ev, expect_accepted=True)
        with n.client("reader") as reader:
            result = reader.count({"kinds": [1], "authors": [events[0]["pubkey"]],
                                   "#t": ["cc"]}, "count-capped")
            require(result.get("count") == 2, f"COUNT cap wrong: {result!r}")
            require(result.get("limited") is True, f"COUNT missing limited=true: {result!r}")
    finally:
        n.close()

    n2 = nested(h, "count-disabled", max_filter_limit_count=0)
    try:
        with n2.client("reader") as reader:
            reader.expect_closed("COUNT", {"kinds": [1]}, "count-off", "COUNT disabled")
        _, info = n2.nip11()
        require(45 not in info["supported_nips"],
                f"NIP-11 advertises 45 while COUNT disabled: {info['supported_nips']}")
    finally:
        n2.close()


@test("limits: maxReqFilterSize rejects too many REQ filters")
def test_max_req_filter_size(h):
    n = nested(h, "max-req-filters", max_req_filters=2)
    try:
        with n.client("reader") as reader:
            reader.expect_closed(
                "REQ", [{"ids": ["0" * 64]}, {"ids": ["1" * 64]}, {"ids": ["2" * 64]}],
                "too-many", "too big",
            )
            found = reader.request([{"ids": ["0" * 64]}, {"ids": ["1" * 64]}], "two-ok")
            require(found == [], "two empty filters returned events")
    finally:
        n.close()


@test("limits: low-WoT subscription cap differs from high-WoT cap")
def test_subscription_caps(h):
    n = nested(h, "sub-caps", max_subs=4, max_subs_low=2)
    try:
        with n.client("low", real_ip="203.0.113.101") as low, \
                n.client("high", real_ip="203.0.113.102") as high:
            for i in range(2):
                low.request({"kinds": [1], "limit": 0}, f"lo{i}")
            low.send(["REQ", "lo2", {"kinds": [1], "limit": 0}])
            msg = low.wait_for(
                lambda m: isinstance(m, list) and len(m) >= 3
                and m[0] == "CLOSED" and m[1] == "lo2",
                "low-WoT third REQ CLOSED",
            )
            require("too many concurrent REQs" in str(msg[2]),
                    f"unexpected low-WoT CLOSED: {msg!r}")

            challenge = high.wait_for(
                lambda m: isinstance(m, list) and len(m) >= 2 and m[0] == "AUTH",
                "high-WoT AUTH challenge", ignore_auth=False,
            )[1]
            auth_ev = n.factory.event(
                "high_1", 22242,
                tags=[["relay", n.url], ["challenge", challenge]],
                label="subcap-auth",
            )
            high.send(["AUTH", auth_ev])
            ok = high.expect_ok(auth_ev["id"])
            require(ok[2] is True, f"high-WoT AUTH failed: {ok!r}")
            for i in range(4):
                high.request({"kinds": [1], "limit": 0}, f"hi{i}")
            high.send(["REQ", "hi4", {"kinds": [1], "limit": 0}])
            msg = high.wait_for(
                lambda m: isinstance(m, list) and len(m) >= 3
                and m[0] == "CLOSED" and m[1] == "hi4",
                "high-WoT fifth REQ CLOSED",
            )
            require("too many concurrent REQs" in str(msg[2]),
                    f"unexpected high-WoT CLOSED: {msg!r}")
    finally:
        n.close()


@test("limits: low-WoT subscription cap rejects before scanning history")
def test_low_wot_sub_cap_before_scan(h):
    n = nested(h, "sub-cap-before-scan", max_subs=5, max_subs_low=2)
    try:
        ev = n.factory.event("scan", 46001, label="scan")
        with n.client("pub") as pub:
            pub.publish(ev, expect_accepted=True)
        with n.client("low", real_ip="203.0.113.105") as low:
            low.request({"kinds": [1], "limit": 0}, "lo0")
            low.request({"kinds": [1], "limit": 0}, "lo1")
            low.send(["REQ", "lo2", {"ids": [ev["id"]]}])
            seen = []
            deadline = time.monotonic() + 5
            while time.monotonic() < deadline:
                msg = low.recv_non_auth(deadline - time.monotonic())
                if msg is None:
                    continue
                if isinstance(msg, list) and len(msg) >= 3 and msg[0] == "CLOSED" and msg[1] == "lo2":
                    require(not any(isinstance(m, list) and m and m[0] in ("EVENT", "EOSE")
                                    for m in seen),
                            f"low-WoT cap sent history/EOSE before CLOSED: {seen!r}")
                    require("too many concurrent REQs" in str(msg[2]),
                            f"unexpected CLOSED reason: {msg!r}")
                    break
                seen.append(msg)
            else:
                raise TestFailure(f"no CLOSED for low-WoT third REQ; seen={seen!r}")
    finally:
        n.close()


@test("limits: matching cap 0 is unlimited for low-WoT and high-WoT")
def test_matching_cap_zero_unlimited(h):
    n = nested(
        h, "matching-zero",
        max_subs=20, max_subs_low=20,
        max_matching=0, max_matching_high=2,
    )
    try:
        with n.client("low", real_ip="203.0.113.112") as low,                 n.client("high") as high, n.client("pub") as pub:
            for i in range(4):
                low.request({"kinds": [1], "limit": 0}, f"lo{i}")
                high.request({"kinds": [1], "limit": 0}, f"hi{i}")
            ev = n.factory.event("mzero", 1, label="mzero")
            pub.publish(ev, expect_accepted=True)
            low_events = [m for m in low.drain(0.6) if isinstance(m, list) and len(m) >= 3
                          and m[0] == "EVENT" and m[2].get("id") == ev["id"]]
            high_events = [m for m in high.drain(0.6) if isinstance(m, list) and len(m) >= 3
                           and m[0] == "EVENT" and m[2].get("id") == ev["id"]]
            require(len(low_events) == 4, f"low-WoT got {len(low_events)} copies, expected 4")
            require(len(high_events) == 4, f"high-WoT got {len(high_events)} copies, expected 4")
    finally:
        n.close()


@test("limits: matching subscription cap drops copies and increments metric")
def test_matching_cap(h):
    n = nested(
        h, "matching-cap",
        max_subs=20, max_subs_low=20,
        max_matching=2, max_matching_high=4,
    )
    try:
        with n.client("low", real_ip="203.0.113.111") as low, \
                n.client("high") as high, n.client("pub") as pub:
            for i in range(4):
                low.request({"kinds": [1], "limit": 0}, f"lo{i}")
            for i in range(5):
                high.request({"kinds": [1], "limit": 0}, f"hi{i}")
            before = n.metric("nostr_fanout_subs_capped_total")
            ev = n.factory.event("mcap", 1, label="mcap")
            pub.publish(ev, expect_accepted=True)
            low_events = [
                m for m in low.drain(0.6)
                if isinstance(m, list) and len(m) >= 3 and m[0] == "EVENT"
                and m[2].get("id") == ev["id"]
            ]
            high_events = [
                m for m in high.drain(0.6)
                if isinstance(m, list) and len(m) >= 3 and m[0] == "EVENT"
                and m[2].get("id") == ev["id"]
            ]
            require(len(low_events) == 2, f"low-WoT got {len(low_events)} copies, expected 2")
            require(len(high_events) == 4, f"high-WoT got {len(high_events)} copies, expected 4")
            after = n.metric("nostr_fanout_subs_capped_total")
            require(after - before == 3,
                    f"matching cap metric delta {after - before}, expected 3 "
                    "(2 low + 1 high skipped)")
    finally:
        n.close()


@test("limits: COUNT requests release subscription slots after responding")
def test_count_releases_slots(h):
    n = nested(h, "count-slots", max_subs=2, max_subs_low=2)
    try:
        with n.client("counter", real_ip="203.0.113.115") as c:
            for i in range(6):
                result = c.count({"ids": ["0" * 64]}, f"count-{i}")
                require(result.get("count") == 0,
                        f"COUNT {i} failed or returned wrong count: {result!r}")
    finally:
        n.close()


@test("limits: zero subscription cap rejects the first REQ cleanly")
def test_zero_subscription_cap(h):
    n = nested(h, "zero-sub-cap", max_subs=0, max_subs_low=0)
    try:
        ev = n.factory.event("zero", 1, label="zero")
        with n.client("pub") as pub:
            pub.publish(ev, expect_accepted=True)
        with n.client("zero", real_ip="203.0.113.116") as c:
            c.send(["REQ", "zero", {"ids": [ev["id"]]}])
            seen = []
            deadline = time.monotonic() + 5
            while time.monotonic() < deadline:
                msg = c.recv_non_auth(deadline - time.monotonic())
                if msg is None:
                    continue
                if isinstance(msg, list) and len(msg) >= 3 and msg[0] == "CLOSED":
                    require(msg[1] == "zero" and "too many concurrent REQs" in str(msg[2]),
                            f"unexpected CLOSED: {msg!r}")
                    require(not any(isinstance(m, list) and m and m[0] in ("EVENT", "EOSE")
                                    for m in seen),
                            f"zero cap sent history/EOSE before CLOSED: {seen!r}")
                    break
                seen.append(msg)
            else:
                raise TestFailure(f"no CLOSED for zero cap; seen={seen!r}")
    finally:
        n.close()


@test("limits: REQ rate limit is enforced per IP and does not affect other IPs")
def test_req_rate_limit(h):
    n = nested(h, "req-rate", max_req_ip=2)
    try:
        with n.client("limited", real_ip="203.0.113.120") as limited:
            limited.request({"ids": ["0" * 64]}, "r1")
            limited.request({"ids": ["0" * 64]}, "r2")
            limited.expect_closed("REQ", {"ids": ["0" * 64]}, "r3", "rate-limited")
        with n.client("other", real_ip="203.0.113.121") as other:
            other.request({"ids": ["0" * 64]}, "r1")
    finally:
        n.close()


@test("limits: EVENT rate limit rejects cleanly and does not store the shed event")
def test_event_rate_limit(h):
    n = nested(h, "event-rate", max_event_ip=2)
    try:
        now = int(time.time())
        with n.client("limited", real_ip="203.0.113.130") as limited:
            ev1 = n.factory.event("erate", 1, created_at=now, label="erate")
            ev2 = n.factory.event("erate", 1, created_at=now + 1, label="erate")
            ev3 = n.factory.event("erate", 1, created_at=now + 2, label="erate")
            limited.publish(ev1, expect_accepted=True)
            limited.publish(ev2, expect_accepted=True)
            limited.send(["EVENT", ev3])
            msg = limited.wait_for(
                lambda m: isinstance(m, list) and (
                    (m and m[0] == "NOTICE" and "rate-limited" in str(m[1:]))
                    or (len(m) >= 4 and m[0] == "OK" and m[1] == ev3["id"]
                        and m[2] is False and "rate-limited" in str(m[3]))
                ),
                "rate-limited response for shed EVENT",
            )
            require(msg[0] in ("NOTICE", "OK"), f"unexpected response: {msg!r}")
        with n.client("reader", real_ip="203.0.113.131") as reader:
            require(reader.request({"ids": [ev3["id"]]}, "shed-not-stored") == [],
                    "rate-limited EVENT was stored")
    finally:
        n.close()


@test("limits: per-IP connection cap closes excess connections")
def test_conn_limit(h):
    n = nested(h, "conn-limit", max_conns_ip=2)
    try:
        c1 = n.client("c1", real_ip="203.0.113.140")
        c2 = n.client("c2", real_ip="203.0.113.140")
        try:
            c3 = n.client("c3", real_ip="203.0.113.140")
            try:
                require(c3.expect_disconnect(timeout=3),
                        "third connection from same IP was not closed")
            finally:
                c3.close()
            # Existing connections still work.
            c1.request({"ids": ["0" * 64]}, "c1-ok")
            c2.request({"ids": ["0" * 64]}, "c2-ok")
        finally:
            c1.close()
            c2.close()
        # A different IP is unaffected.
        with n.client("other", real_ip="203.0.113.141") as other:
            other.request({"ids": ["0" * 64]}, "other-ok")
    finally:
        n.close()


@test("limits: oversized websocket frame closes that connection, relay survives")
def test_ws_payload_limit(h):
    n = nested(h, "ws-size", max_ws_payload=1024)
    try:
        with n.client("oversize") as c:
            c.send_raw("x" * 3000)
            require(c.expect_disconnect(timeout=3),
                    "oversized websocket frame did not close connection")
        with n.client("after") as c:
            c.request({"ids": ["0" * 64]}, "after-oversize")
        n.assert_alive()
    finally:
        n.close()


@test("limits: maxEventSize rejects oversized EVENT with OK false")
def test_event_size_limit(h):
    n = nested(h, "event-size", max_event_size=1024)
    try:
        big = n.factory.event("big", 1, content="x" * 2000, label="big")
        with n.client("pub") as pub:
            pub.publish(big, expect_accepted=False, reason_prefix="invalid:",
                        reason_contains="too large")
        with n.client("reader") as reader:
            require(reader.request({"ids": [big["id"]]}, "big-not-stored") == [],
                    "oversized event was stored")
    finally:
        n.close()


@test("policy: write policy plugin accept + warning and reject are surfaced")
def test_write_plugin(h):
    root = h.root / "plugin"
    root.mkdir(parents=True, exist_ok=True)
    plugin = root / "policy.py"
    plugin.write_text(
        """#!/usr/bin/env python3
import json, sys
for line in sys.stdin:
    req = json.loads(line)
    ev = req["event"]
    if ev["content"].startswith("reject:"):
        out = {"id": ev["id"], "action": "reject", "msg": "blocked: test policy"}
    elif ev["content"].startswith("warn:"):
        out = {"id": ev["id"], "action": "accept", "msg": "warning: test policy"}
    else:
        out = {"id": ev["id"], "action": "accept", "msg": ""}
    print(json.dumps(out), flush=True)
""",
        encoding="utf-8",
    )
    plugin.chmod(0o755)
    n = RelayHarness(h.binary, root / "relay", seed=h.factory.seed)
    try:
        n.start(plugin=str(plugin), auth_enabled=False)
        with n.client("pub") as pub, n.client("reader") as reader:
            accepted = n.factory.event("plugin", 1, content="ok", label="plugin")
            warned = n.factory.event("plugin", 1, content="warn: hello", label="plugin")
            rejected = n.factory.event("plugin", 1, content="reject: hello", label="plugin")
            pub.publish(accepted, expect_accepted=True)
            pub.publish(warned, expect_accepted=True, reason_contains="warning: test policy")
            pub.publish(rejected, expect_accepted=False, reason_prefix="blocked:")
            found = reader.request({"authors": [accepted["pubkey"]], "kinds": [1],
                                    "#t": ["plugin"]}, "plugin-query")
            expect_ids(found, [accepted["id"], warned["id"]], "plugin accepted set")
    finally:
        n.close()


@test("policy: fanout observe mode delivers all frames and logs shadow summary")
def test_fanout_observe(h):
    n = nested(
        h, "fanout-observe",
        max_matching=64,
        fanout_mode="observe",
        fanout_extra=(
            'perIpFactor = "0.0" perIpFloor = 2 globalFactor = "0.0" '
            'globalFloor = 1000 burstSeconds = "1.0" pauseSeconds = 2 '
            'violationsForBan = 2 summarySeconds = 1'
        ),
    )
    try:
        with n.client("reader", real_ip="203.0.113.160") as reader, \
                n.client("pub") as pub:
            for i in range(3):
                reader.request({"kinds": [1], "limit": 0}, f"o{i}")
            ev = n.factory.event("obs", 1, label="obs")
            pub.publish(ev, expect_accepted=True)
            msgs = reader.drain(0.7)
            events = [m for m in msgs if isinstance(m, list) and len(m) >= 3
                      and m[0] == "EVENT" and m[2].get("id") == ev["id"]]
            notices = [m for m in msgs if isinstance(m, list) and m and m[0] == "NOTICE"]
            require(len(events) == 3, f"observe mode dropped events: {len(events)}")
            require(not notices, f"observe mode sent NOTICE: {notices!r}")
            # Summary lines are emitted while processing a later fanout event.
            time.sleep(1.2)
            pub.publish(n.factory.event("obs", 1, label="obs"), expect_accepted=True)
            reader.drain(0.4)
            n.wait_log("READFANOUT summary mode=observe", timeout=5)
            log = n.read_log()
            require("READFANOUT pause " not in log, "observe mode logged a live pause")
            require("READFANOUT ban " not in log, "observe mode logged a live ban")
    finally:
        n.close()


@test("policy: fanout enforce mode pauses, notifies, keeps conn open, and requests ban")
def test_fanout_enforce(h):
    n = nested(
        h, "fanout-enforce",
        max_matching=64,
        fanout_mode="enforce",
        fanout_extra=(
            'perIpFactor = "0.0" perIpFloor = 2 globalFactor = "0.0" '
            'globalFloor = 1000 burstSeconds = "1.0" pauseSeconds = 1 '
            'violationsForBan = 2 summarySeconds = 1'
        ),
    )
    try:
        with n.client("reader", real_ip="203.0.113.161") as reader, \
                n.client("pub") as pub:
            for i in range(3):
                reader.request({"kinds": [1], "limit": 0}, f"e{i}")
            ev1 = n.factory.event("enf", 1, label="enf")
            pub.publish(ev1, expect_accepted=True)
            msgs = reader.drain(0.7)
            events = [m for m in msgs if isinstance(m, list) and len(m) >= 3
                      and m[0] == "EVENT" and m[2].get("id") == ev1["id"]]
            notices = [m for m in msgs if isinstance(m, list) and m and m[0] == "NOTICE"]
            require(len(events) == 0, "enforce pause still delivered EVENT frames")
            require(any("paused" in str(m) and "violation 1/2" in str(m) for m in notices),
                    f"missing pause NOTICE: {notices!r}")
            n.wait_log("READFANOUT pause ip=203.0.113.161 trips=1 max=2 reason=per-ip")
            reader.request({"ids": ["0" * 64]}, "still-open-after-pause")

            time.sleep(1.2)
            ev2 = n.factory.event("enf", 1, label="enf")
            pub.publish(ev2, expect_accepted=True)
            msgs2 = reader.drain(0.7)
            notices2 = [m for m in msgs2 if isinstance(m, list) and m and m[0] == "NOTICE"]
            require(any("ban requested" in str(m) for m in notices2),
                    f"missing ban-request NOTICE: {notices2!r}")
            n.wait_log("READFANOUT ban ip=203.0.113.161 trips=2 max=2 reason=per-ip")
            require(not any(m and m[0] == "EVENT" for m in msgs2
                            if isinstance(m, list)),
                    "enforce pause delivered EVENT frames after ban")
    finally:
        n.close()
