# discern — async LLM discernment daemon

Component 2 of the defense stack. `discernd` tails warden's feed LMDB,
scores text and images with an OpenAI-compatible vision LLM, and writes
adjustment tables that warden reads on the next event. It never blocks the
write path: warden and discernd share only LMDB files.

## Run

```
python3 discernd.py /path/to/discern.toml
```

Environment:

- `BUNKER_TOKEN` — bearer token for the remote kind-1984 signer (optional;
  without `bunker_url` + token, posting is skipped with a warning).
- `NSEC` is **not** used here. Key material lives only on the bunker machine.

Config defaults live in `DEF` in `discernd.py`; a documented template is
`discern.example.toml`. Real configs are server-side only.

## Pipelines

- **text** — tails accepted, barzakh-shadowed, and force-shadowed/strike
  kind 1/42/1311 events (the latter re-scored within
  `force_rescore_max_count` / `force_rescore_per_hour`), skips trusted-keys
  above `wot_threshold`, batches per pubkey (`bulk_schedule`), runs the
  LLM, updates EMA and writes `adj_npub`, `rep_npub`, and credit. Hard-bad
  tags (nsfw/porn/...) get full punishment; flood/buffer-overflow/link-limit
  shortcuts are SOFT (no EMA poison, no force-shadow, no IP/24 splash).
- **image** — extracts image URLs from kind-1 events, downloads with size
  caps and SSRF protection, runs a vision LLM (ok/nudity/illegal), applies
  npub + IP/24 credit/reputation, and optionally posts kind-1984 reports
  through the bunker.
- **reports** — processes incoming kind-1984 events into `rep_fight`,
  weighted by reporter WoT, and logs every raw report in `reports`.
- **decay** — daily decay of reputations and punishment credits so
  reformed senders regain limits over time. The configured hourly factors
  are compounded over the time since the last sweep. A sweep applies the
  entire interval to every balance, including credit added just before it;
  therefore daily sweeps can decay new credit more than hourly sweeps.
- **heartbeat** — writes `[ts u64][status u8]` into `meta` (0 ok,
  1 degraded when LLM circuit breaker is open, 2 down). warden uses this
  to fail closed on barzakh when discernd is unavailable.
- **score_log** — per-decision record (text finishes and image findings)
  used by sim audits and the iprep ledger; pruned after `score_log_days`.

LLM failures are treated as weather: deterministic layers keep working,
score failures freeze the EMA, and the circuit breaker degrades the
heartbeat instead of wedging warden.

## LMDB ownership

- Owns read/write: `discern.mdb` (`adj_npub`, `adj_ip24`, `rep_fight`,
  `rep_npub`, `rep_ip24`, `text_state`, `score_log`, `reports`, `meta`).
- Reads only: warden's `feed.mdb` and the WoT builder's `wot-db`.
- Stale-reader checks run periodically on its own env.
- `discern.mdb` is opened with `sync=False` (MDB_NOSYNC): it holds derived
  state and score/report rows are archived hourly, so losing the last
  seconds on a host crash is acceptable in exchange for much lower write
  I/O. A finish/finding/report commits all its mutations in one LMDB
  transaction, and the feed cursor is checkpointed once per poll batch.

## Bunker posting

`discernd` holds no keys. It POSTs `{kind, content, tags}` to `bunker_url`
with `BUNKER_TOKEN`; the remote bunker signs and publishes kind-1984 only.
If the bunker is unreachable at startup or later, posting is disabled with
a warning and everything else continues.

## Tests

```
python3 ../tests/e2e/run_e2e.py
python3 ../tests/e2e/test_discernd_fixes.py
python3 ../tests/e2e/test_force_shadow.py
```

Requires python3.11+ and `lmdb` (`Pillow` optional for WebP conversion).
E2E test builds warden with Go and uses a local mock LLM and mock bunker.
