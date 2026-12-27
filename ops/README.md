# ops — operational tools and runbook pieces

Scripts and sketches used to run, migrate, and test the relay stack. Real
server paths, endpoints, and service files live server-side; examples here
use placeholders.

## scan-secrets.sh

Pre-push secret scan: blocks `nsec1…` keys, generic credential patterns,
private tailnet hostnames, and raw IP endpoints in committed files. Install
once per clone:

```
git config --local core.hooksPath .githooks
```

Run manually:

```
bash ops/scan-secrets.sh
```

If a real key ever reaches git history: do not push, rotate the key, and
rewrite history.

## flood-ban integration

warden writes `flood_from_ip <ip> <count> <unixts>`, `daily_quota_ip ...`,
and `weekly_quota_ip ...` lines to `txt/warden-flood.log`. bansuite's
`flood-ban.sh` consumes them through the `WARDEN_LOGS` config key (only
trips in the relevant recent window count). Ban comments and expiry rules
are managed by bansuite — see `../bansuite/README.md`.

## split/migrate.py

Moves one time window from the recent shard into the historical shard for a
two-shard mux deployment. Ordering is crash-safe:

1. raise `write_floor` to the new boundary (new writes in the window are rejected)
2. export recent `[oldT, newT)` with `--fried`
3. import into historical with `--fried`
4. atomically advance `read_boundary` to `newT`
5. delete recent events below the previous boundary (one-run grace)

Re-running is safe: import and deletion are idempotent.
Deletion uses a cursor for bounded time chunks. On the first run without a
cursor or `--delete-since`, it deletes all events below the previous boundary
in one transaction; provide `--delete-since` when a known lower bound should be
processed in chunks. The deletion cutoff cannot exceed the previous boundary.

## split-lab/

Private two-shard mux lab built from an IP-free replay corpus.

- `build_lab.py` — turn a captured corpus into recent/historical/query
  datasets.
- `start_lab.sh` — start shard relays and the mux on loopback ports.
- `compare.py` — replay queries against the mux and an all-in-one
  reference; compare IDs/counts.
- `prod_compare.py` — read-only differential against a production mux and
  its shards, applying boundary rewrite, fan-out, and tombstones.
- `mux_chaos_probe.py` — single-session chaos probe: spanning query vs
  historical-only query across shard restarts, checks metrics and
  degradation to recent-only.

Lab inputs, outputs, and captures are not committed. Pass paths explicitly
or via environment variables (`LAB`, `REPO`, `BIN`).

## relay-compact/

`compact-relay-db.sh <relay-dir>` compacts a strfry relay LMDB with
`strfry compact`, verifies/swap it, and restarts the unit. `--live` copies
from a live snapshot, pre-syncs the source tail into the snapshot while the
relay runs, then stops briefly for final tail sync, Event__id index
reconciliation, swap and restart.
Helpers: `relay-tail-sync.py`, `relay-event-diff.c`.
See `relay-compact/README.md`.

## Service sketches (server-side)

Example systemd unit for the discernd daemon:

```
[Unit]
Description=discernd (relay-ops component 2)
After=network-online.target relay.service

[Service]
User=<user>
WorkingDirectory=<relay-dir>
ExecStart=<venv-python> <repo-dir>/discern/discernd.py <relay-dir>/discern.toml
Restart=on-failure
RestartSec=5
# BUNKER_TOKEN via drop-in only, never in the unit file (discernd holds
# no NSEC — only the separate bunker machine does):
#   systemctl edit discernd
#     [Service]
#     EnvironmentFile=<relay-dir>/discernd.env   # chmod 600
#     # containing: BUNKER_TOKEN=...

[Install]
WantedBy=multi-user.target
```

The bunker service template lives in `../bunker/bunker.service`. The relay
machine must never hold the NSEC; only the separate bunker machine does.

Deployment order and soak gates are in `../docs/deployment.md`; design notes
are in `../docs/architecture.md`.
