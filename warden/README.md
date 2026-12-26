# warden — strfry writePolicy plugin

Fast Go write policy for strfry. strfry sends one JSON message per line on
stdin; warden returns one verdict line on stdout in under a millisecond.

## Run

```
warden -c ./warden.toml
```

Flags:

- `-c` — path to config file (default `./warden.toml`).
- `-replay-epoch` — replay mode for sim: policy clock comes from each
  message's `receivedAt`, boot anchored at the given unix time (`0` = live).

## Decision pipeline

Order of checks for each incoming event:

1. **RAM flood valve** — 5-minute event cap: per-npub for high-WoT
   (`tru > wot.high`), per-IP for low-WoT. High-WoT trips log
   `flood_from_pubk` and stay out of bansuite; low-WoT trips log
   `flood_from_ip`. Fails closed even if all disk dependencies are broken.
2. **Dedup replay** — replay of recently seen event IDs.
3. **Strike ban** — repeated rejects trigger temporary insta-shadow.
4. **comp2 force-shadow** — flag from `discernd`.
5. **WoT branch**:
   - high WoT: per-npub counters + penalties + ladder + algo3 + algo5
   - low WoT: per-IP counters + penalties + ladder + algo3 + barzakh
     (p-tagged low-WoT gate, score-gated and fail-closed when discernd is
     stale) + algo5
6. **algo3** — similar-text detection using MinHash/LSH with a per-query
   candidate cap and same-image dedup.
7. **algo5** — `rep_fight` report reputation check.

Verdicts: `accept` (stored), `reject` (client-visible error), `shadowReject`
(internal; event dropped, feed records it as `shadow`, and the client
receives a visible `reject` with a message). Over-limit behavior uses a
client-visible reject band, shadow-ish reject with message, and a 3-strike
1h shadow; there are no proof-of-work walls.

## LMDB ownership

- Owns read/write: `counters.mdb` (per-pubkey/per-IP/day/week budgets) and
  `feed.mdb` (all verdicts + source info + optional decision trace). Feed
  rows carry the full raw event only when a consumer needs it: accepted
  persistent events, kind-1984 reports, `barzakh*` rows, and force-rescore
  rows (`strike` / `adj-force-shadow`); accepted ephemeral kinds and plain
  reject/shadow rows keep metadata + trace only (`event` omitted).
- Reads only: `wot-db` from the WoT builder and `discern.mdb` from discernd.
- One writer per environment is mandatory; warden never writes discernd's or
  the WoT builder's databases.

## Config

See `../configs/warden.mom.example.toml` and
`../configs/warden.lol.example.toml`. Paths are relative to the strfry
working directory unless absolute. Defaults correspond to the mom branch;
unknown TOML keys are hard errors.

Important groups: `[limits]`, `[kinds]`, `[wot]`, `[penalties]`, `[ladder]`,
`[algo3]`, `[algo5]`, `[barzakh]`, `[feed]`.

Warden also appends evidence lines to the configured flood log
(`flood_from_ip`, `daily_quota_ip`, `weekly_quota_ip`) for bansuite.

## Build and test

```
go build -o ../dist/warden .
go test ./...
```

Requires Go 1.22+, gcc (cgo), and liblmdb headers.

## Operational notes

- strfry hot-reloads the plugin when the plugin file changes. Do not
  overwrite a running binary in place; copy to a new file, swap atomically,
  and expect old/new process overlap during reload.
- Edit `strfry.conf` with one atomic write; it is also hot-reloaded.
- Design and calibration details: `../docs/architecture.md` and
  `../docs/calibration.md`.
