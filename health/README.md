# health — relay health probes and terminal panel

Small, dependency-light checks for a [strfry](https://github.com/hoytech/strfry)
relay running with the warden/discernd stack. Each probe is a standalone
script that prints one line and exits 0 on success / 1 on failure, so it can
be called from cron, systemd timers, monitoring agents, or the panel.

## Components

| File | What it checks | Needs |
|---|---|---|
| `warden-stats.py` | Read-only LMDB peek: discernd heartbeat age/status, warden feed sequence + row count, stale LMDB reader slots in strfry/WoT envs, WoT `tru` entry count. | `lmdb` |
| `relay-selftest.py` | End-to-end write probe: publishes a fresh ephemeral (kind 20001) or persistent (`--kind 1`) event, requires `OK true`, then retrieves it by ID with a REQ before EOSE. Catches silent write-path wedges. | `coincurve`, `websocket-client` |
| `relay-readprobe.py` | Read-path probe: one broad kind-1 REQ, reports time to first EVENT, count, total time, events/s, bytes/s. | `websocket-client` |
| `relay-llmprobe.py` | OpenAI-compatible LLM endpoint: `GET /models` (reachability + configured model) and a tiny `POST /chat/completions` inference. | stdlib only |
| `relay-bunkerprobe.py` | Remote signer service: `GET /health` and optionally `GET /npub` with `BUNKER_TOKEN` from the environment. Never POSTs `/sign`. | stdlib only |
| `relay-status.sh` | One-shot colored panel for `watch -c -n 30 ./relay-status.sh`: spawns the probes above, parses strfry metrics, warden state, logs, sockets, host checks, and appends one JSON record per run. | `bash`, `flock`, probes above |

## Install dependencies

```
python3 -m venv ~/.venv
~/.venv/bin/pip install lmdb websocket-client coincurve
```

Point the panel at that interpreter with `PY="$HOME/.venv/bin/python"` in the
config. The probes have generic defaults or take paths/URLs as flags.

## Probes

```
# LMDB stats for a relay working directory
./warden-stats.py --discern ./warden-db/discern.mdb --feed ./warden-db/feed.mdb \
    --strfry-db ./db

# write self-test (loopback source is exempted by warden's flood valve);
# use a local strfry port, not a public endpoint
./relay-selftest.py --url ws://127.0.0.1:7000
./relay-selftest.py --url ws://127.0.0.1:7000 --kind 1

# read latency/throughput
./relay-readprobe.py --url ws://127.0.0.1:7000 --limit 500 --timeout 3

# LLM endpoint
./relay-llmprobe.py --base-url http://127.0.0.1:8080/v1 --model your-model

# bunker (BUNKER_TOKEN is read from the environment, never argv)
BUNKER_TOKEN=... ./relay-bunkerprobe.py --url http://bunker-host:8019
```

Output contracts:

- `warden-stats.py`: `hb_age=.. hb_status=.. feed_seq=.. feed_entries=.. reader_cleared=.. wot_entries=.. wot_reader_cleared=..` (missing pieces omitted)
- `relay-selftest.py`: `ok <ms>` or `fail <state>: ...`
- `relay-readprobe.py`: `ok first=<ms> n=<count> total=<ms> rate=<events/s> bytes=<count> bps=<bytes/s>` or `fail ...` (bps is EVENT message bytes per second; the panel shows it as MB/s next to events/s)
- `relay-llmprobe.py`: `ok models=..ms n=.. model=.. chat=..ms reply=yes` or `fail ...`
- `relay-bunkerprobe.py`: `ok health=..ms auth=ok|skipped` or `fail ...`

Note: `relay-selftest.py` writes one short-lived signed event per run to the
local relay port. Keep it on loopback, where warden normally exempts the
source address from per-IP quotas and the flood valve. `relay-llmprobe.py`
performs a minimal real inference (a few tokens) and therefore has a small
cost.

## Panel configuration

Copy `configs/relay-status.example.conf` to `./relay-status.conf` (or
`~/.config/relay-ops/relay-status.conf`), edit it, then run:

```
watch -c -n 30 ./relay-status.sh
```

Lookup order: `--config PATH`, `$RELAY_STATUS_CONFIG`, `./relay-status.conf`,
the directory of the invoked path/symlink, the XDG config path, then the real
script directory. Required relay variables are validated at startup; optional
integrations (bans, TLS expiry, iprepd, WoT, trace archivers, LLM/bunker)
stay hidden unless enabled/configured.

The panel writes a compact state file (for per-run rate deltas and stall
timers) and appends one JSON object per run under
`$STATS_DIR/${STATS_PREFIX}-<ISO-week>.jsonl` (30-day retention). Relay
objects are keyed by `R1_ID` / `R2_ID`; the secondary relay is optional
(`R2_ENABLED=0`). Environment overrides: `RELAY_STATUS_WIDTH`,
`RELAY_STATUS_LLM_EVERY`, `RELAY_STATUS_CONFIG`.

The panel and probes never store keys or tokens. `relay-bunkerprobe.py`
receives `BUNKER_TOKEN` only through the process environment; the panel reads
it from the configured systemd env file without logging or echoing it.
Nothing in this directory contains site-specific paths, IPs or hostnames.

The panel runs every Python helper with the configured `PY` interpreter. It
locks `$STATE.lock` while reading and updating the state, so concurrent panel
instances share the same rate and stall timers safely. Leave that lock file in
place while the panel is in use.
