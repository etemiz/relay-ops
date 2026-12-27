# relay-compact — strfry LMDB compaction (offline or live)

Compacts a strfry relay database with `strfry compact` and swaps it in with
verification and rollback. Two modes:

- **offline** (default): stop the relay, compact, verify, swap, start.
- **live** (`--live`): run the compact copy against the live DB, pre-sync the
  source tail while the relay runs, then stop briefly for final tail sync,
  event-index reconciliation, swap and restart.

The live mode needs `gcc` + liblmdb, python with `lmdb` and `zstandard`, and
free disk space >= source size + 20% (LMDB MVCC keeps freed pages pinned while
the long copy read snapshot is open).

## Usage

```sh
./compact-relay-db.sh /path/to/relay --dry-run
./compact-relay-db.sh /path/to/relay --live --yes
./compact-relay-db.sh /path/to/relay --live --yes --delete-old
```

The relay directory is expected to contain `strfry.conf` and `db/`. The script
can also derive them from the systemd `--user` unit:

```sh
./compact-relay-db.sh /path/to/relay --unit myrelay-strfry.service
```

Config/binary are taken from the unit's `WorkingDirectory` and `ExecStart`
(including `--config <file>`), or can be overridden:

- `--config <path>` — strfry config (`db = ...` is resolved relative to the
  unit working directory)
- `--db <path>` — LMDB directory. When the unit is active, it must match the
  configured DB and the unit's main process must have its data file open.
  With a stopped unit, an explicit override is compacted using a temporary
  config pointing at that directory.
- `--binary <path>` — strfry binary
- `--python <path>` — python with `lmdb` + `zstandard`
- `--logs <path>` / `--relay-log <path>`
- `--poll-seconds <n>` — progress/monitor interval (default 15)

Other options: `--dry-run`, `--yes`, `--delete-old`, `--allow-stopped`,
`--live`, `--help`.

## What it does

1. Creates `db.compact-<ts>/data.mdb` with `strfry compact` (offline: relay
   stopped; live: against the live DB).
2. In live mode, while the relay is still running, `relay-tail-sync.py`
   catches the compacted snapshot up with the source tail:
   - The snapshot carries source levIds up to its copy point. The helper
     reads source Event rows above that watermark in short read transactions
     and appends them to the snapshot through `strfry import --fried` (in
     batches). Replaying surviving tail events also applies kind-5 deletions
     and replaceable-event supersession, and updates negentropy trees. The
     source watermark is persisted after every batch, so re-running is
     idempotent (duplicates are tolerated after an interrupted batch).
   - Then the relay is stopped. `relay-tail-sync.py` applies the small final
     tail, and `relay-event-diff` (C + liblmdb, compiled while the relay is
     still up) merge-scans both Event__id indexes in order to find target-only
     event IDs (stale/deletion-chain/reused-levId rows) and source-only event
     levIds (missed events). Those are deleted/imported through the real
     strfry CLI; a second Event__id merge verifies convergence if changes were
     applied. This keeps the stopped phase to index scans + a small delta,
     typically seconds for a large relay.
3. Runs `sync`, moves the old DB to `db.old-<ts>`, moves the new DB into place,
   restarts the unit (if it was active), and checks NIP-11 on the configured
   port.

Live source and the new DB are also checked with LMDB `reader_check()` so
stale dead reader slots from helper processes or an aborted copy are cleared.
Stale readers in a normally running relay can also be checked periodically by
a health/status tool; `reader_check()` only clears dead PIDs, not active slow
readers.

Default live reconciliation compares Event IDs/packed event identity through
Event__id, not every EventPayload byte. A deeper `relay-tail-sync.py
--reconcile` mode does full Event + decoded payload reconciliation and
two-way verification, but that is a long stopped full scan; use it only when
the extra downtime is acceptable. The initial tail sync is an optimization,
not the correctness check for ID-level differences.

Reconciliation covers Event data and strfry-maintained event indices.
Out-of-band payload edits that keep the same event ID, or changes to other
tables such as NegentropyFilter or CompressionDictionary, are not merged by
the default fast path and must not be made during the copy.

## Rollback

The old DB is kept as `db.old-<ts>` unless `--delete-old` is given and the
restart and HTTP check succeed. Before a start is attempted, a failed swap is
rolled back automatically. After a start is attempted, an error preserves both
databases and returns failure; it does not automatically swap back, because the
new DB may already have accepted writes. Before a manual rollback, account
for any writes accepted by the new DB. Manual rollback:

```sh
systemctl --user stop <unit>
mv <db> <db>.new-<ts>
mv <db>.old-<ts> <db>
systemctl --user start <unit>
```

Do not run a live compaction during peak traffic. The live copy can make the
source `data.mdb` grow while it holds one read snapshot; the script monitors
free space and aborts the copy if it gets too low.

## Files

- `compact-relay-db.sh` — main tool.
- `relay-tail-sync.py` — live/stopped source tail catch-up, fast diff apply,
  and optional full payload reconcile via strfry import/delete.
- `relay-event-diff.c` — LMDB Event__id index merge helper (C + liblmdb).

## Isolated regression tests

With `lmdb`, `zstandard`, and `coincurve` installed, run from the repository
root with a locally built strfry binary:

```sh
STRFRY_TEST_BIN=/path/to/strfry python3 -m unittest discover -s tests -p test_relay_compact.py -v
```

Tests use temporary databases and mocked service commands, never real units.
