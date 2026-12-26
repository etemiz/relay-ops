# mux — two-shard relay front

Optional Go WebSocket/HTTP mux that sits in front of two strfry shards:
a **recent** shard (live writes + recent reads) and a **historical** shard
(older events). It enforces client/filter bounds, splits REQ/COUNT queries
by time boundary and shard, dedupes results, and keeps the two shards
consistent for deletes.

## Run

```
relaymux \
  --listen 127.0.0.1:7777 \
  --recent ws://127.0.0.1:7778 \
  --hist ws://127.0.0.1:7779 \
  --boundary ./mux-boundary \
  --deletion-queue ./mux-deletions.jsonl
```

If `--hist` is empty, the mux runs recent-only. Main flags:

- `--listen` — listen address (default `127.0.0.1:7777`).
- `--recent`, `--hist` — upstream strfry WebSocket endpoints.
- `--boundary` — JSON file `{"read": unix, "write": unix}`; reloaded when
  changed. `read` is the shard split point, `write` is the write floor.
  Invalid boundaries keep the last good values.
- `--deletion-queue` — durable kind-5 deletion target queue.
- `--max-filter-limit` (500), `--max-filters` (200), message/filter/event
  buffer caps, `--hist-retry`.
- `--janitor` — run the deletion janitor loop instead of the mux; plus
  `--hist-dir`, `--strfry`, `--janitor-interval`, `--janitor-dry-run`,
  `--queue-compact-bytes`.

## Behavior

- **Writes** (EVENT/CLOSE/AUTH/etc.) go to the recent shard; static
  relay info/HTTP is proxied to recent.
- **Reads** (REQ/COUNT): filters are parsed and clamped; time ranges are
  rewritten for each shard, results are merged/deduped, limits and COUNT
  totals are reconciled, and ephemeral-only filters skip the historical
  shard. Historical outage degrades to recent-only instead of breaking the
  session.
- **Deletions**: kind-5 events are recorded as tombstones/queue entries so
  both shards stop serving deleted events; the janitor replays queued
  deletes against the historical shard using the strfry binary. Address
  deletions apply through the deletion event's timestamp, so newer versions
  remain visible. Older queue entries without that timestamp cannot be
  applied safely to addresses; replay their original kind-5 events to
  restore those tombstones. An unterminated final queue line must be
  repaired before new entries can be appended. Janitor dry runs do not
  advance the acknowledgement or compact the queue.
- **Control endpoints**: `/_mux/metrics` and `/_mux/debug/goroutines` are
  served only to direct loopback requests; requests proxied through nginx
  (detected by `X-Real-IP`) and public `/metrics` get 404.
- **Security bounds**: caps on filters, filter bytes, message size,
  buffered events/bytes, seen ID caches, and COUNT states.

## Shard migration

Moving a time window from recent to historical is handled by
`../ops/split/migrate.py`; it updates the boundary safely and is
idempotent. Testing/chaos tools are in `../ops/split-lab/`.

## Build and test

```
go build -o ../dist/relaymux .
go test ./...
```

Requires Go 1.22+; uses `github.com/coder/websocket`.
