# iprep — long-term IP reputation ledger

Design doc for the IP reputation component (public-safe; real paths,
tuned values, and ledger data live server-side only).

## Purpose

Keep a durable per-IP record of **confirmed** bad behavior so that
punishment policy can consider history beyond the short-lived decay
windows (adj credit fades ~days, hourly counters roll hourly). The
ledger accumulates forever — no decay, no sweep — and policy layers
opt in later (Phase 2).

## Sources of truth

The only input is the relay stack's own `score_log` (comp2 decision
log). A row is a **confirmed offense** when it is one of:

| row shape | meaning |
|---|---|
| `mode == "image"` | image finding — rows only exist past the ok/score<=3 filter, so every logged row is nudity/illegal |
| `mode == "prefilter" and cat == "spam"` | hard-bad tag (nsfw/porn/...), legacy-validated precision |
| `mode == "llm" and score <= 2.0` | LLM-confirmed spam (the barzakh band edge) |

Everything else is excluded by design: `cat == "soft"` deterministic
finishes and `llm` scores above the band are the FP-prone paths.
Counting is per score_log row (per finding), matching how adj credit
counts. Non-global addresses (loopback, RFC1918, reserved) are never
ledgered; IPv6 is out of scope (v4-only deployment) but the key
format leaves room (family byte).

## Schema (iprep.mdb)

JSON values, binary keys, warden-compatible family-byte prefix:

- `ip32` — key `04 + 4B` (full v4 address) ->
  `{first_off, last_off, confirm_count, worst_class, relays}`
- `ip24` — key `04 + 3B` (v4 /24 prefix) ->
  `{first_off, last_off, confirm_count, distinct32, worst_class, relays}`
- `meta` — per-relay cursors (`cursor:<relay>:score_log` = 16B BE
  last-processed key) + `schema_version`

`distinct32` = number of distinct offending /32s under the /24 (the
bot-farm signal: one bad host is circumstantial, 5+ is a pattern).
`worst_class` escalates by rank spam < hard-tag < nudity < illegal
and never downgrades. `relays` is a bitmask so one shared ledger
serves multiple relays (reputation is a property of the internet;
evidence is tagged per relay).

Delivery: cursors live INSIDE the ledger; each poll batch commits
upserts + cursor advance in one write txn — crash-safe, exactly-once
per row. Single writer per env (the daemon); readers attach
read-only.

## Policy spec (Phase 2 — warden consumption)

The ledger does not punish by itself. The IP ladder multiplier:

    eff_mult = 0.5*m32(confirm_count) + 0.25*m24_local(distinct32)
             + 0.25*m24_prior(listed),  floor 0.25

    m32:       0 -> 1.0 | 1 -> 0.5 | 2 -> 0.25 | 3+ -> 0.125
    m24_local: 0-1 -> 1.0 | 2-4 -> 0.5 | 5+ -> 0.25
    m24_prior: listed -> 0.5 | else 1.0   (external imports: parked)

Evidence-graded weights: own confirmed record (direct evidence)
counts double the pool signal; imported priors would count even less
than pool observations. The multiplier only TIGHTENS the IP ladder
limit — hard punishment stays reserved for the separate ladder/strike
rules, so every false positive remains recoverable.

## Files

- `iprep/iprepd.py` — daemon (`--once` for one poll cycle) + one-shot
  backfill (`--backfill`)
- `iprep/iprep_test.py` — derivation/blend/ledger tests (executable spec)
