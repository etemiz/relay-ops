#!/usr/bin/env python3
"""NIP-11 HTTP negotiation, CORS, and limitation document tests."""

from __future__ import annotations

from harness import RelayHarness, TestFailure, require

TESTS = []


def test(name):
    def deco(fn):
        TESTS.append((name, fn))
        return fn
    return deco


@test("nip11: Accept negotiation returns JSON only for explicitly accepted media type")
def test_nip11_accept(h):
    good_accepts = [
        "application/nostr+json",
        "text/html, application/nostr+json",
        "APPLICATION/NOSTR+JSON; charset=utf-8; q=0.5, text/html",
        "application/nostr+json;q=0, application/nostr+json;q=1",
    ]
    for accept in good_accepts:
        status, headers, body = h.http_request(
            "/", headers={"Accept": accept, "Origin": "https://example.org"}
        )
        require(status == 200, f"{accept}: status {status}")
        require(headers.get("content-type") == "application/nostr+json",
                f"{accept}: content-type {headers.get('content-type')!r}")
        require(headers.get("access-control-allow-origin") == "*",
                f"{accept}: missing CORS origin")
        require("Authorization" in headers.get("access-control-allow-headers", ""),
                f"{accept}: missing Authorization CORS header")
        require("GET" in headers.get("access-control-allow-methods", ""),
                f"{accept}: missing GET CORS method")
        require("Accept" in headers.get("vary", ""), f"{accept}: missing Vary: Accept")
        data = __import__("json").loads(body)
        require(data.get("name") == "Conformance Relay", f"{accept}: wrong name")
        require(data.get("description") == "Isolated relay conformance test instance",
                f"{accept}: wrong description")
        require(data.get("contact") == "https://example.org/contact",
                f"{accept}: wrong contact")
        require(data.get("terms_of_service") == "https://example.org/terms.txt",
                f"{accept}: wrong terms")
        require(data.get("icon") == "https://example.org/icon.png",
                f"{accept}: wrong icon")
        require(data.get("pubkey") == h.factory.key("info")[1],
                f"{accept}: wrong pubkey {data.get('pubkey')!r}")

    html_accepts = [
        "*/*", "text/html", "application/nostr+json;q=0",
        "application/nostr+json-extra", "application/nostr+json;q=bad",
    ]
    for accept in html_accepts:
        status, headers, body = h.http_request("/", headers={"Accept": accept})
        require(status == 200, f"{accept}: status {status}")
        require(headers.get("content-type", "").startswith("text/html"),
                f"{accept}: expected HTML, got {headers.get('content-type')!r}")
        require(b"<html" in body.lower() or b"<!doctype html" in body.lower(),
                f"{accept}: HTML body missing")


@test("nip11: OPTIONS preflight returns CORS headers and empty body")
def test_nip11_options(h):
    status, headers, body = h.http_request(
        "/",
        method="OPTIONS",
        headers={
            "Origin": "https://example.org",
            "Access-Control-Request-Method": "GET",
            "Access-Control-Request-Headers": "authorization,x-custom-header",
        },
    )
    require(status == 200, f"OPTIONS status {status}")
    require(body == b"", f"OPTIONS body not empty: {body!r}")
    require(headers.get("access-control-allow-origin") == "*",
            "OPTIONS missing allow-origin")
    allow_headers = headers.get("access-control-allow-headers", "")
    require("*" in allow_headers and "Authorization" in allow_headers,
            f"OPTIONS allow-headers wrong: {allow_headers!r}")
    allow_methods = headers.get("access-control-allow-methods", "")
    require("GET" in allow_methods and "OPTIONS" in allow_methods,
            f"OPTIONS allow-methods wrong: {allow_methods!r}")


@test("nip11: supported_nips and limitations match enabled features")
def test_nip11_fields(h):
    headers, data = h.nip11()
    nips = data.get("supported_nips")
    require(isinstance(nips, list) and nips == sorted(nips),
            f"supported_nips not sorted list: {nips!r}")
    for required in (1, 9, 11, 28, 40, 42, 45, 70, 77):
        require(required in nips, f"NIP-{required} missing from {nips!r}")
    require(data.get("negentropy") == 1, f"negentropy field wrong: {data.get('negentropy')!r}")
    require("strfry" in str(data.get("software", "")).lower(),
            f"software field wrong: {data.get('software')!r}")
    require(isinstance(data.get("version"), str) and data["version"],
            f"version field missing: {data.get('version')!r}")

    limitation = data.get("limitation")
    require(isinstance(limitation, dict), f"limitation missing: {limitation!r}")
    expected_limitation = {
        "max_message_length": 131072,
        "max_subscriptions": 200,
        "max_subscriptions_low_wot": 200,
        "max_matching_subscriptions_per_connection": 16,
        "max_matching_subscriptions_per_connection_high_wot": 64,
        "max_limit": 500,
        "max_connections_per_ip": 0,
        "max_connections_per_high_wot": 0,
        "max_req_per_10s_per_ip": 0,
        "max_req_per_10s_per_high_wot": 0,
        "max_req_per_10s_global": 0,
        "max_event_per_10s_per_ip": 0,
        "max_event_per_10s_per_high_wot": 0,
        "max_event_per_10s_global": 0,
        "max_neg_per_10s_per_ip": 0,
        "max_neg_per_10s_per_high_wot": 0,
        "max_neg_per_10s_global": 0,
    }
    for key, value in expected_limitation.items():
        require(key in limitation, f"limitation missing {key}")
        require(limitation[key] == value,
                f"limitation {key}={limitation[key]!r}, expected {value!r}")


@test("nip11: disabled auth/COUNT/negentropy are not advertised")
def test_nip11_disabled_features(h):
    nested = RelayHarness(h.binary, h.root / "nip11-disabled", seed=h.factory.seed)
    try:
        nested.start(
            auth_enabled=False,
            negentropy_enabled=False,
            max_filter_limit_count=0,
            max_conns_ip=7,
            max_conns_high=3,
            max_req_ip=11,
            max_req_high=22,
            max_req_global=33,
            max_event_ip=44,
            max_event_high=55,
            max_event_global=66,
            max_subs=9,
            max_subs_low=5,
            max_matching=2,
            max_matching_high=3,
            max_filter_limit=12,
            max_ws_payload=4096,
        )
        _, data = nested.nip11()
        nips = data["supported_nips"]
        require(42 not in nips, f"AUTH disabled but 42 advertised: {nips!r}")
        require(45 not in nips, f"COUNT disabled but 45 advertised: {nips!r}")
        require(77 not in nips, f"negentropy disabled but 77 advertised: {nips!r}")
        require("negentropy" not in data,
                f"negentropy field present while disabled: {data!r}")
        limitation = data["limitation"]
        require(limitation["max_connections_per_ip"] == 7,
                f"limitation value mismatch: {limitation!r}")
        require(limitation["max_connections_per_high_wot"] == 3,
                f"high-wot limitation mismatch: {limitation!r}")
        require(limitation["max_req_per_10s_per_ip"] == 11,
                f"req limitation mismatch: {limitation!r}")
        require(limitation["max_req_per_10s_per_high_wot"] == 22,
                f"high-wot req limitation mismatch: {limitation!r}")
        require(limitation["max_req_per_10s_global"] == 33,
                f"global req limitation mismatch: {limitation!r}")
        require(limitation["max_event_per_10s_per_ip"] == 44,
                f"event limitation mismatch: {limitation!r}")
        require(limitation["max_event_per_10s_per_high_wot"] == 55,
                f"high-wot event limitation mismatch: {limitation!r}")
        require(limitation["max_event_per_10s_global"] == 66,
                f"global event limitation mismatch: {limitation!r}")
        require(limitation["max_subscriptions"] == 9,
                f"subs limitation mismatch: {limitation!r}")
        require(limitation["max_subscriptions_low_wot"] == 5,
                f"low-wot subs limitation mismatch: {limitation!r}")
        require(limitation["max_matching_subscriptions_per_connection"] == 2,
                f"matching limitation mismatch: {limitation!r}")
        require(limitation["max_matching_subscriptions_per_connection_high_wot"] == 3,
                f"high matching limitation mismatch: {limitation!r}")
        require(limitation["max_limit"] == 12,
                f"max_limit limitation mismatch: {limitation!r}")
        require(limitation["max_message_length"] == 4096,
                f"max_message_length limitation mismatch: {limitation!r}")
        for key in ("max_neg_per_10s_per_ip", "max_neg_per_10s_per_high_wot",
                    "max_neg_per_10s_global"):
            require(key not in limitation,
                    f"negentropy limitation {key} present while disabled: {limitation!r}")
    finally:
        nested.close()
