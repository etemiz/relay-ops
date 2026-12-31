#!/usr/bin/env python3
"""NIP-42 authentication and NIP-70 protected-event conformance tests."""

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


def challenge_for(client):
    msg = client.wait_for(
        lambda m: isinstance(m, list) and len(m) >= 2 and m[0] == "AUTH"
        and isinstance(m[1], str),
        "AUTH challenge",
        timeout=4,
        ignore_auth=False,
    )
    require(len(msg[1]) >= 16, f"short AUTH challenge: {msg!r}")
    return msg[1]


def auth_event(h, key_name, relay_url, challenge, created_at=None, kind=22242, tags=None):
    auth_tags = [["relay", relay_url], ["challenge", challenge]]
    if tags is not None:
        auth_tags = tags
    return h.factory.event(
        key_name, kind, created_at=created_at, tags=auth_tags, label="auth-event"
    )


def send_auth(client, ev):
    client.send(["AUTH", ev])
    return client.expect_ok(ev["id"])


def authenticate(h, client, key_name, relay_url, challenge, expect_ok=True, reason_contains=None):
    ev = auth_event(h, key_name, relay_url, challenge)
    msg = send_auth(client, ev)
    require(msg[2] is expect_ok,
            f"AUTH {key_name}: accepted={msg[2]!r}, expected {expect_ok!r}; msg={msg!r}")
    if reason_contains is not None:
        reason = str(msg[3]) if len(msg) >= 4 else ""
        require(reason_contains in reason,
                f"AUTH {key_name}: reason {reason!r} does not contain {reason_contains!r}")
    return ev


@test("nip42: relay sends a challenge on connect when AUTH is enabled")
def test_auth_challenge(h):
    with h.client("auth-challenge") as c:
        ch1 = challenge_for(c)
        require(len(ch1) >= 16, f"challenge too short: {ch1!r}")
    with h.client("auth-challenge-2") as c:
        ch2 = challenge_for(c)
        require(ch1 != ch2, "AUTH challenge repeated across connections")


@test("nip42: valid AUTH gets OK true, duplicate is idempotent")
def test_auth_valid_duplicate(h):
    relay_url = h.url
    with h.client("auth-valid") as c:
        challenge = challenge_for(c)
        ev = authenticate(h, c, "auth_a", relay_url, challenge, expect_ok=True)
        msg = send_auth(c, ev)
        require(msg[2] is True, f"duplicate AUTH not OK true: {msg!r}")
        reason = str(msg[3]) if len(msg) >= 4 else ""
        require("already authenticated" in reason or "successfully authenticated" in reason,
                f"duplicate AUTH reason unexpected: {msg!r}")


@test("nip42: wrong challenge, relay tag, kind, and time window are rejected with OK false")
def test_auth_failures(h):
    relay_url = h.url
    with h.client("auth-fail-1") as c:
        challenge = challenge_for(c)
        bad_challenge = auth_event(h, "auth_b", relay_url, "wrong-challenge")
        msg = send_auth(c, bad_challenge)
        require(msg[2] is False and "auth failed" in str(msg[3]),
                f"wrong challenge response: {msg!r}")

        bad_relay = auth_event(h, "auth_b", "wss://wrong.example.org", challenge)
        msg = send_auth(c, bad_relay)
        require(msg[2] is False and "relay tag" in str(msg[3]),
                f"wrong relay tag response: {msg!r}")

        bad_kind = auth_event(h, "auth_b", relay_url, challenge, kind=1)
        msg = send_auth(c, bad_kind)
        require(msg[2] is False and "kind" in str(msg[3]),
                f"wrong AUTH kind response: {msg!r}")

        old = auth_event(h, "auth_b", relay_url, challenge,
                         created_at=int(time.time()) - 3600)
        msg = send_auth(c, old)
        require(msg[2] is False and "created_at" in str(msg[3]),
                f"old AUTH timestamp response: {msg!r}")

        future = auth_event(h, "auth_b", relay_url, challenge,
                            created_at=int(time.time()) + 3600)
        msg = send_auth(c, future)
        require(msg[2] is False and "created_at" in str(msg[3]),
                f"future AUTH timestamp response: {msg!r}")


@test("nip42: relay tag with trailing slash is accepted")
def test_auth_relay_slash(h):
    with h.client("auth-slash") as c:
        challenge = challenge_for(c)
        ev = auth_event(h, "auth_c", h.url + "/", challenge)
        msg = send_auth(c, ev)
        require(msg[2] is True, f"AUTH with trailing slash rejected: {msg!r}")


@test("nip42: every AUTH, including bare and malformed, gets an OK response")
def test_auth_always_ok(h):
    with h.client("auth-malformed") as c:
        c.send_raw('["AUTH"]')
        msg = c.wait_for(
            lambda m: isinstance(m, list) and len(m) >= 3 and m[0] == "OK",
            "OK for bare AUTH",
        )
        require(msg[2] is False, f"bare AUTH should fail: {msg!r}")

        c.send(["AUTH", {"id": "0" * 64}])
        msg = c.wait_for(
            lambda m: isinstance(m, list) and len(m) >= 4 and m[0] == "OK"
            and m[1] == "0" * 64,
            "OK for malformed AUTH object",
        )
        require(msg[2] is False, f"malformed AUTH should fail: {msg!r}")

        c.send(["AUTH", "not-an-object"])
        msg = c.wait_for(
            lambda m: isinstance(m, list) and len(m) >= 3 and m[0] == "OK",
            "OK for non-object AUTH",
        )
        require(msg[2] is False, f"non-object AUTH should fail: {msg!r}")
    h.assert_alive()


@test("nip42: per-connection AUTH attempt cap answers OK false instead of silence")
def test_auth_attempt_cap(h):
    relay_url = h.url
    with h.client("auth-cap", real_ip="203.0.113.210") as c:
        challenge = challenge_for(c)
        last = None
        for i in range(257):
            ev = h.factory.event(
                "auth_cap", 22242, created_at=int(time.time()),
                tags=[["relay", relay_url], ["challenge", challenge]],
                content=f"bad content {i}",
            )
            # Corrupt the signature after building a valid event shape.
            ev["sig"] = "00" * 64
            c.send(["AUTH", ev])
            last = c.wait_for(
                lambda m, eid=ev["id"]: isinstance(m, list) and len(m) >= 3
                and m[0] == "OK" and m[1] == eid,
                f"OK for AUTH attempt {i + 1}",
            )
        require(last[2] is False and "rate-limited" in str(last[3]),
                f"257th AUTH was not rate-limited with OK false: {last!r}")
    h.assert_alive()


@test("nip42: kind 22242 submitted as EVENT is rejected, not stored or broadcast")
def test_kind_22242_event_rejected(h):
    relay_url = h.url
    with h.client("auth-ev-sub") as sub, h.client("auth-ev-pub") as pub:
        challenge = challenge_for(pub)
        ev = auth_event(h, "auth_d", relay_url, challenge)
        sub.request({"kinds": [22242], "authors": [ev["pubkey"]], "limit": 0}, "no-22242")
        pub.publish(ev, expect_accepted=False, reason_prefix="blocked:",
                    reason_contains="22242")
        extra = sub.drain(0.4)
        require(not any(m[0] == "EVENT" for m in extra if isinstance(m, list)),
                "kind 22242 EVENT was broadcast live")
    with h.client("reader") as reader:
        require(reader.request({"kinds": [22242]}, "query-22242") == [],
                "kind 22242 EVENT was stored")


@test("nip42: multiple pubkeys can authenticate on one connection")
def test_auth_multikey(h):
    with h.client("auth-multi") as c:
        challenge = challenge_for(c)
        authenticate(h, c, "auth_m1", h.url, challenge, expect_ok=True)
        authenticate(h, c, "auth_m2", h.url, challenge, expect_ok=True)
        authenticate(h, c, "auth_m3", h.url, challenge, expect_ok=True)
        # All keys remain usable for protected events.
        for name in ("auth_m1", "auth_m2", "auth_m3"):
            ev = h.factory.event(name, 1, protected=True, label="multi-protected")
            c.publish(ev, expect_accepted=True)
            with h.client("reader") as reader:
                found = reader.request({"ids": [ev["id"]]}, f"mp-{name}")
                expect_ids(found, [ev["id"]], f"protected event from {name}")


@test("nip42: high-WoT AUTH keys do not all move the connection bucket")
def test_auth_high_wot_multikey(h):
    with h.client("auth-highmulti") as c:
        challenge = challenge_for(c)
        authenticate(h, c, "high_1", h.url, challenge, expect_ok=True)
        h.wait_log(f"AUTHed as {h.factory.key('high_1')[1]} highWot=1 bucketHighWot=1")
        authenticate(h, c, "high_2", h.url, challenge, expect_ok=True)
        authenticate(h, c, "auth_m1", h.url, challenge, expect_ok=True)
        # Both high-WoT authors can publish their own protected events.
        for name in ("high_1", "high_2", "auth_m1"):
            ev = h.factory.event(name, 1, protected=True, label="highmulti-protected")
            c.publish(ev, expect_accepted=True)
    h.assert_alive()


@test("nip42: high-WoT per-pubkey connection limit refusal gets OK false and keeps conn open")
def test_auth_high_wot_limit(h):
    nested = RelayHarness(h.binary, h.root / "auth-high-limit", seed=h.factory.seed)
    try:
        nested.start(auth_enabled=True, max_conns_high=1, max_conns_ip=10)
        with nested.client("hw1", real_ip="203.0.113.31") as c1:
            ch1 = challenge_for(c1)
            authenticate(nested, c1, "high_1", nested.url, ch1, expect_ok=True)
            with nested.client("hw2", real_ip="203.0.113.32") as c2:
                ch2 = challenge_for(c2)
                authenticate(nested, c2, "high_1", nested.url, ch2, expect_ok=False,
                             reason_contains="restricted: too many connections for this pubkey")
                # Connection stays open and usable after the refusal.
                c2.request({"ids": ["0" * 64]}, "still-open")
                with nested.client("hw3", real_ip="203.0.113.33") as c3:
                    ch3 = challenge_for(c3)
                    authenticate(nested, c3, "high_2", nested.url, ch3, expect_ok=True)
    finally:
        nested.close()


@test("nip70: protected event requires an authenticated author pubkey")
def test_nip70_protected(h):
    author_ev = h.factory.event("p70_author", 1, protected=True, label="p70")
    other_ev = h.factory.event("p70_other", 1, protected=True, label="p70-other")
    with h.client("unauth", real_ip="203.0.113.41") as unauth:
        ch = challenge_for(unauth)
        unauth.publish(author_ev, expect_accepted=False, reason_prefix="auth-required:",
                       reason_contains="protected")
        authenticate(h, unauth, "p70_other", h.url, ch, expect_ok=True)
        unauth.publish(author_ev, expect_accepted=False, reason_prefix="restricted:",
                       reason_contains="must be published by the author")
        unauth.publish(other_ev, expect_accepted=True)
    with h.client("reader") as reader:
        require(reader.request({"ids": [author_ev["id"]]}, "p70-not-stored") == [],
                "unauthenticated protected event was stored")


@test("nip70: repost embedding a protected event is blocked")
def test_nip70_repost(h):
    embedded_plain = json.dumps({
        "kind": 1, "content": "protected", "tags": [["-"]],
    }, separators=(",", ":"))
    embedded_reason = json.dumps({
        "kind": 1, "content": "protected", "tags": [["-", "reason"]],
    }, separators=(",", ":"))
    false_positive = h.factory.event(
        "p70_repost", 6, content='text mentioning ["-"] inline', label="repost"
    )
    not_event = h.factory.event(
        "p70_repost", 6,
        content=json.dumps({"tags": [["-", "reason"]]}, separators=(",", ":")),
        label="repost",
    )
    deep_json = "[" * 40 + "]" * 40
    with h.client("pub") as pub:
        pub.publish(h.factory.event("p70_repost", 6, content=embedded_plain, label="repost"),
                    expect_accepted=False, reason_prefix="blocked:",
                    reason_contains="protected")
        pub.publish(h.factory.event("p70_repost", 6, content=embedded_reason, label="repost"),
                    expect_accepted=False, reason_prefix="blocked:",
                    reason_contains="protected")
        # Literal text, non-event JSON, and over-deep JSON must not false-positive
        # or crash the parser.
        pub.publish(false_positive, expect_accepted=True)
        pub.publish(not_event, expect_accepted=True)
        pub.publish(h.factory.event("p70_repost", 6, content=deep_json, label="repost"),
                    expect_accepted=True)
    h.assert_alive()


@test("nip42/nip70: AUTH disabled means no challenge and protected events are blocked")
def test_auth_disabled_protected(h):
    nested = RelayHarness(h.binary, h.root / "auth-disabled", seed=h.factory.seed)
    try:
        nested.start(auth_enabled=False)
        with nested.client("noauth") as c:
            first = c.recv(timeout=0.5)
            require(first is None or not (isinstance(first, list) and first
                                          and first[0] == "AUTH"),
                    f"AUTH challenge sent while AUTH disabled: {first!r}")
            ev = nested.factory.event("disabled70", 1, protected=True, label="disabled70")
            c.publish(ev, expect_accepted=False, reason_prefix="blocked:",
                      reason_contains="protected")
        with nested.client("reader") as reader:
            require(reader.request({"ids": [ev["id"]]}, "disabled-query") == [],
                    "protected event stored with AUTH disabled")
        _, info = nested.nip11()
        require(42 not in info["supported_nips"],
                f"NIP-11 advertises 42 while AUTH disabled: {info['supported_nips']}")
    finally:
        nested.close()
