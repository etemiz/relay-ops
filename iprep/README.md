# iprep — long-term IP reputation ledger

`iprepd` tails each relay's discernd `score_log` read-only and keeps a
durable per-/32 and per-/24 record of **confirmed** offenses in `iprep.mdb`.
It does not punish by itself; the policy multiplier spec for warden
consumption is in `../docs/iprep.md`.

Confirmed offenses are:

- `mode == "image"` findings (past the ok/score filter)
- `mode == "prefilter" and cat == "spam"` hard-bad tags
- `mode == "llm" and score <= confirm_llm_score_max` (default 2.0)

Soft/deterministic finishes, high LLM scores, loopback/private/reserved
addresses, and IPv6 are excluded. Rows accumulate forever (no decay); each
poll batch commits upserts plus cursor advance in one write transaction, so
restarts do not double-count.

## Run

```
python3 iprepd.py -c /path/to/iprep.toml
python3 iprepd.py -c /path/to/iprep.toml --once
python3 iprepd.py -c /path/to/iprep.toml --backfill
```

`--backfill` replays archived score jsonl.gz files and exits; `--once`
runs one poll cycle.

## Config shape

```toml
[iprep]
db_path = "iprep.mdb"
# archive_root = "<archive-root>"  # default: ~/mltrain
confirm_llm_score_max = 2.0
poll_s = 5.0

[relay.a]
score_log = "/path/to/relay-a/discern.mdb"

[relay.b]
score_log = "/path/to/relay-b/discern.mdb"
```

Relay order defines the `relays` bitmask stored in each ledger row. Real
paths live server-side; this file is read-only and can be run as a separate
service or alongside discernd.

## Schema

- `ip32` — key `04 + 4B v4` → `{first_off, last_off, confirm_count,
  worst_class, relays}`
- `ip24` — key `04 + 3B v4` → `{first_off, last_off, confirm_count,
  distinct32, worst_class, relays}`
- `meta` — per-relay `cursor:<relay>:score_log` + `schema_version`

`worst_class` escalates `spam < hard-tag < nudity < illegal` and never
downgrades. `distinct32` is the bot-farm signal for a /24.

## Test

```
python3 iprep_test.py
```

Needs python3.11+ and `lmdb`. See `../docs/iprep.md` for the design and
Phase-2 policy formula.
