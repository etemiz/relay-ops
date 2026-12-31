# relay conformance tests

Isolated protocol and policy conformance suite for strfry-compatible nostr
relays. The suite starts its own relay processes with fresh temporary LMDB
databases, temporary config files, and dynamic loopback ports. It never touches
a running relay, production database, production config, or real client data.

## Coverage

| Group | What it checks |
|---|---|
| `core` | NIP-01 EVENT/REQ/COUNT/CLOSE/OK/EOSE/CLOSED behavior, filters, live subscriptions, replaceable and parameterized replaceable events, kind boundaries, NIP-02 kind 3, NIP-09 deletion and tombstones, NIP-28 channel events, NIP-40 expiration, NIP-45 COUNT, malformed transport messages, persistence across restart. |
| `auth` | NIP-42 challenge, valid and invalid AUTH, every-AUTH-gets-OK, multi-pubkey AUTH on one connection, per-connection AUTH attempt cap, kind 22242 rejection, high-WoT bucket behavior, high-WoT connection-limit refusal, NIP-70 protected events and repost blocking. |
| `negentropy` | NIP-77 relay-to-relay sync using `strfry sync`, disabled negentropy returning `NEG-ERR`, malformed NEG payloads, unknown session handling. |
| `http` | NIP-11 `Accept` negotiation, CORS and OPTIONS preflight, info fields, `supported_nips` and `limitation` values for enabled and disabled features. |
| `limits` | Configured policy limits: max filter limit, COUNT cap and disable, max REQ filters, low-WoT vs high-WoT subscription caps, matching-subscription cap and metric, REQ/EVENT rate limits, connection limits, payload and event size limits, write-policy plugin responses, fanout limiter observe and enforce modes. |

NIP-01 live/RAM-store edge cases (handoff races, eviction order, delayed
deletion, capture budgets, restart behavior) are additionally covered by
`ram_ws_suite.py` in the relay source tree.

## Install dependencies

```
python3 -m venv ~/.venv
~/.venv/bin/pip install -r requirements.txt
```

## Run

From this directory or any directory:

```
~/.venv/bin/python run_conformance.py --binary /path/to/strfry
```

Useful options:

```
--keep-temp              keep temp databases, configs, and relay logs
--work-dir DIR           put the temporary run directory under DIR
--seed N                 deterministic event/signing seed (default 17001)
--group NAME             run only one group (repeatable)
--filter TEXT            run only tests whose name contains TEXT
--list                   list tests and exit
--json-report PATH       write a machine-readable result report
```

Examples:

```
# only NIP-42/NIP-70 tests
~/.venv/bin/python run_conformance.py --binary ./strfry --group auth

# only tests with "matching" in the name, keeping artifacts
~/.venv/bin/python run_conformance.py --binary ./strfry \
    --filter matching --keep-temp --json-report /tmp/report.json
```

The runner prints one `PASS`/`FAIL` line per test and exits non-zero if any test
fails. Temporary artifacts are removed after a clean run unless `--keep-temp`
is set; on failure the artifact directory is kept and printed.

## Known issues

See [`KNOWN_ISSUES.md`](KNOWN_ISSUES.md) for confirmed bugs and upstream NIP
gaps found during the independent review of strfry `0207350`.

## Notes and known strfry behavior

- Tests use the relay binary's build-time `software`, `version`, and NIP-11
  fields only as values to validate shape, not hard-coded project versions.
- The `limits` group exercises fork/policy-specific configuration keys
  (`maxSubsPerConnectionLowWot`, `maxMatchingSubsPerConnection`,
  `fanoutLimit`, etc.). Run `core`/`auth`/`negentropy`/`http` against an
  upstream strfry binary if desired; run `limits` only against a binary that
  supports those policy settings.
- Strfry rejects multi-letter tag filters such as `#client`; NIP-01 only
  defines single-letter tag filters, so the suite tests single-letter tags.
- Strfry's expiration cron skips deleting the newest stored event to avoid
  LMDB levId reuse. The fork hides expired events at read time and deletes
  them on the next cron pass after a newer event arrives; an upstream build
  may still serve the newest expired event until then.
- Event rate shedding at the websocket layer can return a `NOTICE` rather than
  an `OK false` for an EVENT frame dropped before parsing; the suite accepts
  either clean refusal form and verifies the event is not stored.
