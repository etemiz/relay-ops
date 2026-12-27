#!/usr/bin/env bash
set -euo pipefail

usage() {
  cat <<'EOF'
usage: compact-relay-db.sh <relay-dir> [options]

Compact and replace a strfry relay LMDB (offline, or --live).

Options:
  --unit <unit>       systemd --user unit (default: <basename>-strfry.service)
  --config <path>     strfry config (default: from unit ExecStart, else
                      <relay-dir>/strfry.conf)
  --db <path>         LMDB directory (default: parsed from the config `db =`;
                      must match the configured DB when the unit is active)
  --binary <path>     strfry binary (default: from unit ExecStart)
  --python <path>     python with lmdb + zstandard (default: $PYTHON or python3)
  --logs <path>       log directory (default: <relay-dir>/logs)
  --relay-log <path>  relay log for failure output (default: <logs>/relay.log)
  --poll-seconds <n>  progress/monitor interval (default: 15)
  --dry-run           show what would happen; do not stop or modify
  --yes, -y           do not prompt
  --delete-old        delete db.old-<ts> after a successful start
  --allow-stopped     compact even if the user unit is not active
  --live              compact from a live snapshot while the relay runs,
                      pre-sync the tail, then stop briefly for final tail
                      sync, event-index reconciliation and swap
  -h, --help          show this help

Without --live the relay unit is stopped for the whole copy. With --live the
copy and pre-sync run against the live DB and the relay is stopped only for
the final tail sync, event-index reconciliation, swap and restart. The old DB
is kept as db.old-<ts> unless --delete-old is given. Run as the same user
that owns the relay dir/unit.
EOF
}

KEEP_OLD=1
ASSUME_YES=0
DRY_RUN=0
ALLOW_STOPPED=0
LIVE=0
RELAY_DIR=
PY=${PYTHON:-python3}
log_dir_set=${LOGS:-}
relay_log_set=${RELAY_LOG:-}

while [ $# -gt 0 ]; do
  case "$1" in
    --unit) UNIT=${2:?missing value for --unit}; shift 2 ;;
    --unit=*) UNIT=${1#*=}; shift ;;
    --config) CONFIG=${2:?missing value for --config}; shift 2 ;;
    --config=*) CONFIG=${1#*=}; shift ;;
    --db) DB=${2:?missing value for --db}; shift 2 ;;
    --db=*) DB=${1#*=}; shift ;;
    --binary) BIN=${2:?missing value for --binary}; shift 2 ;;
    --binary=*) BIN=${1#*=}; shift ;;
    --python) PY=${2:?missing value for --python}; shift 2 ;;
    --python=*) PY=${1#*=}; shift ;;
    --logs) log_dir_set=${2:?missing value for --logs}; shift 2 ;;
    --logs=*) log_dir_set=${1#*=}; shift ;;
    --relay-log) relay_log_set=${2:?missing value for --relay-log}; shift 2 ;;
    --relay-log=*) relay_log_set=${1#*=}; shift ;;
    --poll-seconds) POLL_SECONDS=${2:?missing value for --poll-seconds}; shift 2 ;;
    --poll-seconds=*) POLL_SECONDS=${1#*=}; shift ;;
    --dry-run) DRY_RUN=1; shift ;;
    --yes|-y) ASSUME_YES=1; shift ;;
    --delete-old) KEEP_OLD=0; shift ;;
    --allow-stopped) ALLOW_STOPPED=1; shift ;;
    --live) LIVE=1; shift ;;
    -h|--help) usage; exit 0 ;;
    -*) echo "unknown option: $1" >&2; usage; exit 2 ;;
    *)
      if [ -n "$RELAY_DIR" ]; then
        echo "unexpected argument: $1" >&2; usage; exit 2
      fi
      RELAY_DIR=$1
      shift
      ;;
  esac
done

[ -n "$RELAY_DIR" ] || { usage; exit 2; }
[ -d "$RELAY_DIR" ] || { echo "missing relay dir: $RELAY_DIR" >&2; exit 1; }
DIR=$(cd "$RELAY_DIR" && pwd)
relay=$(basename "$DIR")
UNIT=${UNIT:-$relay-strfry.service}
BIN=${BIN:-}
POLL_SECONDS=${POLL_SECONDS:-15}
LOG_DIR=${log_dir_set:-$DIR/logs}
RELAY_LOG=${relay_log_set:-$LOG_DIR/relay.log}
TS=$(date +%Y%m%d-%H%M%S)
LOCK=$DIR/.relay-compact.lock
was_active=0
ROLLBACK=0
COMPACT_PID=
COMPACT_KILLED=0
SYNC_PID=
WORK_TMP=
SCRIPT_DIR=$(cd "$(dirname "$0")" && pwd)

exec_start=$(systemctl --user show "$UNIT" -p ExecStart --value 2>/dev/null || true)
WORKDIR=${WORKDIR:-$(systemctl --user show "$UNIT" -p WorkingDirectory --value 2>/dev/null || true)}
[ -n "$WORKDIR" ] || WORKDIR=$DIR
if [ -z "${CONFIG:-}" ]; then
  config_arg=$(printf '%s\n' "$exec_start" | awk '{
    for (i = 1; i <= NF; i++) {
      if ($i == "--config" && i < NF) { print $(i + 1); exit }
      if ($i ~ /^--config=/) { sub(/^--config=/, "", $i); print $i; exit }
    }
  }')
  if [ -n "$config_arg" ]; then
    case "$config_arg" in
      /*) CONFIG=$config_arg ;;
      *) CONFIG=$WORKDIR/$config_arg ;;
    esac
  else
    CONFIG=$WORKDIR/strfry.conf
  fi
elif [ "${CONFIG#/}" = "$CONFIG" ]; then
  CONFIG=$(pwd)/$CONFIG
fi
if [ -d "$(dirname "$CONFIG")" ]; then
  CONFIG=$(cd "$(dirname "$CONFIG")" && pwd)/$(basename "$CONFIG")
fi
if [ -z "${BIN:-}" ] || [ ! -x "$BIN" ]; then
  BIN=$(printf '%s\n' "$exec_start" | awk '{
    for (i = 1; i <= NF; i++) {
      if ($i ~ /^path=/) { sub(/^path=/, "", $i); sub(/;.*/, "", $i); print $i; exit }
    }
  }')
fi
if [ -z "$BIN" ] && [ -n "$exec_start" ]; then
  BIN=$(printf '%s\n' "$exec_start" | grep -oE '/[^ ;]+' | head -1 || true)
fi
case "$BIN" in
  ""|/*) ;;
  */*) BIN=$(pwd)/$BIN ;;
esac
db_conf=$(awk '
  /^[[:space:]]*db[[:space:]]*=/ {
    v = $0
    sub(/^[^=]*=/, "", v)
    sub(/#.*/, "", v)
    gsub(/^[[:space:]]+|[[:space:]]+$/, "", v)
    gsub(/^"|"$/, "", v)
    print v
    exit
  }
' "$CONFIG" 2>/dev/null || true)
[ -n "$db_conf" ] || db_conf=./strfry-db/
case "$db_conf" in
  /*) CONFIG_DB=$db_conf ;;
  *) CONFIG_DB=$WORKDIR/$db_conf ;;
esac
if [ -d "$CONFIG_DB" ]; then
  CONFIG_DB=$(cd "$CONFIG_DB" && pwd -P)
else
  CONFIG_DB=${CONFIG_DB%/}
fi
if [ -z "${DB:-}" ]; then
  case "$db_conf" in
    /*) DB=$db_conf ;;
    *) DB=$WORKDIR/$db_conf ;;
  esac
elif [ "${DB#/}" = "$DB" ]; then
  DB=$(pwd)/$DB
fi
if [ -d "$DB" ]; then
  DB=$(cd "$DB" && pwd -P)
else
  DB=${DB%/}
fi
DB_PARENT=$(dirname "$DB")
NEW=$DB.compact-$TS
OLD=$DB.old-$TS
COMPACT_LOG=$LOG_DIR/compact-$TS.log
SCRIPT_LOG=$LOG_DIR/compact-script-$TS.log
LIVE_SYNC_STATE=$LOG_DIR/compact-sync-$TS.watermark
LIVE_DELTA_DEL=$LOG_DIR/compact-deleted-$TS.txt
LIVE_DELTA_ADD=$LOG_DIR/compact-added-$TS.txt
LIVE_DELTA_DEL_CHECK=$LOG_DIR/compact-deleted-$TS.check.txt
LIVE_DELTA_ADD_CHECK=$LOG_DIR/compact-added-$TS.check.txt

gib() { awk -v b="$1" 'BEGIN { printf "%.2f", b/1073741824 }'; }

run_tail_sync() {
  local label=$1 rc=0
  shift
  echo "=== $TS $label"
  "$PY" "$SCRIPT_DIR/relay-tail-sync.py" \
    --bin "$BIN" \
    --config "$WORK_TMP/strfry-new.conf" \
    --source-db "$DB" \
    --new-db "$NEW" \
    --state "$LIVE_SYNC_STATE" \
    --mapsize "$mapsize" \
    --maxreaders "$maxreaders" \
    --batch-size "${TAIL_BATCH_SIZE:-5000}" "$@" &
  SYNC_PID=$!
  wait "$SYNC_PID" || rc=$?
  SYNC_PID=
  return "$rc"
}

count_events() {
  "$PY" - "$1" "$mapsize" <<'PY'
import sys, lmdb
path, mapsize = sys.argv[1], int(sys.argv[2])
e = lmdb.open(path, readonly=True, lock=False, max_dbs=64, map_size=mapsize, create=False)
try:
    with e.begin() as txn:
        db = e.open_db(b"rasgueadb_defaultDb__Event", txn=txn)
        print(txn.stat(db)["entries"])
finally:
    e.close()
PY
}

reader_check() {
  "$PY" - "$1" "$mapsize" "$maxreaders" <<'PY'
import sys, lmdb
path, mapsize, maxreaders = sys.argv[1], int(sys.argv[2]), int(sys.argv[3])
e = lmdb.open(path, readonly=True, lock=True, create=False, readahead=False,
              max_readers=maxreaders, map_size=mapsize)
try:
    print(e.reader_check())
finally:
    e.close()
PY
}

[ -d "$DIR" ] || { echo "missing relay dir: $DIR" >&2; exit 1; }
[ -f "$CONFIG" ] || { echo "missing config: $CONFIG" >&2; exit 1; }
[ -d "$DB" ] || { echo "missing db dir: $DB" >&2; exit 1; }
[ -f "$DB/data.mdb" ] || { echo "missing data.mdb: $DB/data.mdb" >&2; exit 1; }
if [ ! -x "$PY" ] && ! command -v "$PY" >/dev/null 2>&1; then
  echo "missing python: $PY" >&2; exit 1
fi
"$PY" -c 'import lmdb' 2>/dev/null || { echo "python lmdb module missing: $PY" >&2; exit 1; }
for c in systemctl lsof flock curl df stat awk grep seq; do
  command -v "$c" >/dev/null 2>&1 || { echo "missing command: $c" >&2; exit 1; }
done
[ "$(id -u)" = "$(stat -c %u "$DIR")" ] || { echo "run as uid $(stat -c %u "$DIR") (owner of $DIR)" >&2; exit 1; }

[ -x "$BIN" ] || { echo "missing binary: $BIN" >&2; exit 1; }

mapsize=$(awk -F= '/^[[:space:]]*mapsize[[:space:]]*=/{gsub(/[^0-9]/,"",$2); print $2; exit}' "$CONFIG")
mapsize=${mapsize:-10995116277760}
maxreaders=$(awk -F= '/^[[:space:]]*maxreaders[[:space:]]*=/{gsub(/[^0-9]/,"",$2); print $2; exit}' "$CONFIG")
maxreaders=${maxreaders:-256}
port=$(awk -F= '/^[[:space:]]*port[[:space:]]*=/{gsub(/[^0-9]/,"",$2); print $2; exit}' "$CONFIG")
port=${port:-7777}

status=$(systemctl --user is-active "$UNIT" 2>/dev/null || true)
if [ "$status" = "active" ]; then
  was_active=1
  if [ "$DB" != "$CONFIG_DB" ]; then
    echo "selected DB differs from the active unit's configured DB: $DB != $CONFIG_DB" >&2
    exit 1
  fi
  unit_pid=$(systemctl --user show "$UNIT" -p MainPID --value 2>/dev/null || true)
  case "$unit_pid" in ''|0|*[!0-9]*) echo "cannot identify active unit PID" >&2; exit 1;; esac
  db_pids=$(lsof -t "$DB/data.mdb" 2>/dev/null || true)
  if ! grep -Fxq "$unit_pid" <<< "$db_pids"; then
    echo "active unit PID does not have the selected database open: $DB" >&2
    exit 1
  fi
else
  was_active=0
  if [ "$ALLOW_STOPPED" != 1 ]; then
    echo "$UNIT is not active; use --allow-stopped to continue" >&2
    exit 1
  fi
fi

for c in gcc mktemp; do
  command -v "$c" >/dev/null 2>&1 || { echo "missing command: $c" >&2; exit 1; }
done
if [ "$LIVE" = 1 ]; then
  if [ "$was_active" != 1 ]; then
    echo "--live requires $UNIT to be active" >&2
    exit 1
  fi
  "$PY" -c 'import lmdb, zstandard' 2>/dev/null || { echo "python lmdb/zstandard module missing: $PY" >&2; exit 1; }
  [ -f "$SCRIPT_DIR/relay-tail-sync.py" ] || { echo "missing helper: $SCRIPT_DIR/relay-tail-sync.py" >&2; exit 1; }
  [ -f "$SCRIPT_DIR/relay-event-diff.c" ] || { echo "missing helper: $SCRIPT_DIR/relay-event-diff.c" >&2; exit 1; }
fi

if [ -e "$NEW" ]; then
  echo "already exists: $NEW" >&2
  exit 1
fi
if [ -e "$OLD" ]; then
  echo "already exists: $OLD" >&2
  exit 1
fi

src_bytes=$(stat -c %s "$DB/data.mdb")
free_bytes=$(df -B1 --output=avail "$DB_PARENT" | tail -1 | tr -d ' ')
if [ "$LIVE" = 1 ]; then
  src_events="not counted (live)"
else
  src_events=$(count_events "$DB" 2>/dev/null || true)
fi

echo "relay:      $relay"
echo "unit:       $UNIT (active=$was_active)"
echo "mode:       $([ "$LIVE" = 1 ] && echo 'live (live pre-sync; short stop for final tail sync + event-index reconcile + swap)' || echo 'offline')"
echo "binary:     $BIN"
echo "config:     $CONFIG"
echo "workingdir: $WORKDIR"
echo "db:         $DB"
echo "source:     $(gib "$src_bytes") GiB, events=$src_events"
echo "free:       $(gib "$free_bytes") GiB"
echo "new:        $NEW"
echo "old:        $OLD"
echo "log:        $COMPACT_LOG"

if [ "$DRY_RUN" = 1 ]; then
  echo "dry-run: no changes made"
  exit 0
fi

if [ "$LIVE" = 1 ]; then
  live_reserve=$(( src_bytes / 5 ))
  live_need=$(( src_bytes + live_reserve ))
  if [ "$free_bytes" -lt "$live_need" ]; then
    echo "not enough free space for live compaction: need at least $(gib "$live_need") GiB (source + 20% live-growth reserve), have $(gib "$free_bytes") GiB" >&2
    exit 1
  fi
  LIVE_FLOOR=$(( src_bytes / 20 ))
  [ "$LIVE_FLOOR" -lt 5368709120 ] && LIVE_FLOOR=5368709120
else
  if [ "$free_bytes" -lt "$src_bytes" ]; then
    echo "not enough free space: need at least $(gib "$src_bytes") GiB, have $(gib "$free_bytes") GiB" >&2
    exit 1
  fi
fi

if [ "$ASSUME_YES" != 1 ]; then
  if [ "$LIVE" = 1 ]; then
    printf 'Compact %s from a live snapshot, then stop briefly for final tail sync + event-index reconcile + swap? [y/N] ' "$relay"
  else
    printf 'Stop %s and compact %s? [y/N] ' "$UNIT" "$relay"
  fi
  read -r answer
  case "$answer" in
    y|Y|yes|YES) ;;
    *) echo "aborted"; exit 1 ;;
  esac
fi

mkdir -p "$LOG_DIR"
exec 9>"$LOCK"
if ! flock -n 9; then
  echo "another compaction holds $LOCK" >&2
  exit 1
fi

exec > >(tee -a "$SCRIPT_LOG") 2>&1

on_exit() {
  rc=$?
  trap - EXIT INT TERM HUP
  if [ -n "${COMPACT_PID:-}" ] && kill -0 "$COMPACT_PID" 2>/dev/null; then
    kill "$COMPACT_PID" 2>/dev/null || true
    wait "$COMPACT_PID" 2>/dev/null || true
    COMPACT_KILLED=1
  fi
  if [ -n "${SYNC_PID:-}" ] && kill -0 "$SYNC_PID" 2>/dev/null; then
    kill "$SYNC_PID" 2>/dev/null || true
    wait "$SYNC_PID" 2>/dev/null || true
  fi
  if [ "$rc" -ne 0 ]; then
    if [ "$ROLLBACK" = 1 ]; then
      echo "rolling back $relay"
      systemctl --user stop "$UNIT" 2>/dev/null || true
      if [ -d "$OLD" ]; then
        if [ -d "$DB" ]; then
          mv "$DB" "${DB}.failed-$TS" 2>/dev/null || true
        fi
        mv "$OLD" "$DB" 2>/dev/null || true
      fi
    fi
    if [ "$was_active" = 1 ] && ! systemctl --user is-active --quiet "$UNIT"; then
      systemctl --user start "$UNIT" 2>/dev/null || true
    fi
  fi
  if [ "$LIVE" = 1 ] && [ -d "$DB" ] && [ -f "$DB/lock.mdb" ]; then
    if cleared=$(reader_check "$DB" 2>/dev/null); then
      if [ "$cleared" -gt 0 ] 2>/dev/null; then
        echo "cleared $cleared stale reader(s) on $DB after exit"
      fi
    fi
  fi
  if [ -n "${WORK_TMP:-}" ] && [ -d "$WORK_TMP" ]; then
    rm -rf "$WORK_TMP"
  fi
  exit "$rc"
}
trap on_exit EXIT
trap 'exit 130' INT TERM HUP

WORK_TMP=$(mktemp -d "${TMPDIR:-/tmp}/relay-compact.XXXXXX")
"$PY" - "$CONFIG" "$WORK_TMP/strfry-source.conf" "$DB" "$WORK_TMP/strfry-new.conf" "$NEW" <<'PY'
import json, sys
config, source_conf, source_db, new_conf, new_db = sys.argv[1:]
with open(config, encoding="utf-8") as f:
    content = f.read()
for path, db in ((source_conf, source_db), (new_conf, new_db)):
    with open(path, "w", encoding="utf-8") as f:
        f.write(content + "\ndb = " + json.dumps(db + "/") + "\n")
PY

if [ "$LIVE" = 1 ]; then

  mkdir -p "$NEW"
  chmod 775 "$NEW"
  echo "=== $TS live compacting from running $UNIT to $NEW"
  ( cd "$WORKDIR" && exec "$BIN" --config="$WORK_TMP/strfry-source.conf" compact "$NEW/data.mdb" ) >"$COMPACT_LOG" 2>&1 &
  COMPACT_PID=$!
  while kill -0 "$COMPACT_PID" 2>/dev/null; do
    sleep "$POLL_SECONDS"
    if [ -f "$NEW/data.mdb" ]; then
      src_now_bytes=$(stat -c %s "$DB/data.mdb" 2>/dev/null || echo "$src_bytes")
      free_now=$(df -B1 --output=avail "$DB_PARENT" | tail -1 | tr -d ' ')
      echo "  $(date +%T) compact $(gib "$(stat -c %s "$NEW/data.mdb")") GiB, live source $(gib "$src_now_bytes") GiB (growth $(gib $((src_now_bytes - src_bytes))) GiB), free $(gib "$free_now") GiB"
    fi
    free_now=$(df -B1 --output=avail "$DB_PARENT" | tail -1 | tr -d ' ')
    if [ "$free_now" -lt "$LIVE_FLOOR" ]; then
      echo "free space dropped below $(gib "$LIVE_FLOOR") GiB during live compaction; aborting" >&2
      kill "$COMPACT_PID" 2>/dev/null || true
      wait "$COMPACT_PID" 2>/dev/null || true
      COMPACT_KILLED=1
      COMPACT_PID=
      exit 1
    fi
  done
  if ! wait "$COMPACT_PID"; then
    echo "strfry compact failed; see $COMPACT_LOG" >&2
    COMPACT_PID=
    exit 1
  fi
  COMPACT_PID=
  chmod 664 "$NEW/data.mdb"
  live_cleared=$(reader_check "$DB")
  echo "live source stale readers cleared: $live_cleared"
  echo "live snapshot: $(gib "$(stat -c %s "$NEW/data.mdb")") GiB"

  run_tail_sync "live pre-syncing delta into compacted snapshot"
  live_cleared=$(reader_check "$DB")
  echo "live source stale readers cleared after pre-sync: $live_cleared"
  gcc -O2 -o "$WORK_TMP/relay-event-diff" "$SCRIPT_DIR/relay-event-diff.c" -llmdb

  echo "=== $TS stopping $UNIT for final tail sync + swap"
  systemctl --user stop "$UNIT"
  for _ in $(seq 1 60); do
    if ! lsof "$DB/data.mdb" >/dev/null 2>&1; then break; fi
    sleep 1
  done
  if lsof "$DB/data.mdb" >/dev/null 2>&1; then
    echo "readers still open on $DB/data.mdb" >&2
    exit 1
  fi
  src_bytes=$(stat -c %s "$DB/data.mdb")
  echo "source stopped: $(gib "$src_bytes") GiB"
  free_now=$(df -B1 --output=avail "$DB_PARENT" | tail -1 | tr -d ' ')
  if [ "$free_now" -lt "$LIVE_FLOOR" ]; then
    echo "not enough free space after stop: have $(gib "$free_now") GiB, want at least $(gib "$LIVE_FLOOR") GiB" >&2
    exit 1
  fi

  run_tail_sync "final tail sync into compacted snapshot"
  "$WORK_TMP/relay-event-diff" "$NEW" "$DB" \
    --deleted="$LIVE_DELTA_DEL" --added="$LIVE_DELTA_ADD" --mapsize="$mapsize"
  if [ -s "$LIVE_DELTA_DEL" ] || [ -s "$LIVE_DELTA_ADD" ]; then
    run_tail_sync "reconciling stopped source (event indices)" \
      --apply-diff --deleted-file "$LIVE_DELTA_DEL" --added-file "$LIVE_DELTA_ADD"
    "$WORK_TMP/relay-event-diff" "$NEW" "$DB" \
      --deleted="$LIVE_DELTA_DEL_CHECK" --added="$LIVE_DELTA_ADD_CHECK" --mapsize="$mapsize"
    if [ -s "$LIVE_DELTA_DEL_CHECK" ] || [ -s "$LIVE_DELTA_ADD_CHECK" ]; then
      echo "event reconciliation did not converge: see $LIVE_DELTA_DEL_CHECK and $LIVE_DELTA_ADD_CHECK" >&2
      exit 1
    fi
  else
    echo "no event-index differences after final tail sync"
  fi
  if [ -f "$NEW/lock.mdb" ]; then
    new_cleared=$(reader_check "$NEW")
    echo "new db stale readers cleared: $new_cleared"
  else
    echo "new db stale readers cleared: 0 (no lock.mdb)"
  fi
  echo "compacted: $(gib "$(stat -c %s "$NEW/data.mdb")") GiB"
else
  echo "=== $TS stopping $UNIT"
  if [ "$was_active" = 1 ]; then
    systemctl --user stop "$UNIT"
  fi

  for _ in $(seq 1 60); do
    if ! lsof "$DB/data.mdb" >/dev/null 2>&1; then break; fi
    sleep 1
  done
  if lsof "$DB/data.mdb" >/dev/null 2>&1; then
    echo "readers still open on $DB/data.mdb" >&2
    exit 1
  fi

  src_bytes=$(stat -c %s "$DB/data.mdb")
  src_events=$(count_events "$DB")
  echo "source stopped: $(gib "$src_bytes") GiB, events=$src_events"

  free_bytes=$(df -B1 --output=avail "$DB_PARENT" | tail -1 | tr -d ' ')
  if [ "$free_bytes" -lt "$src_bytes" ]; then
    echo "not enough free space after stop: need $(gib "$src_bytes") GiB, have $(gib "$free_bytes") GiB" >&2
    exit 1
  fi

  mkdir -p "$NEW"
  chmod 775 "$NEW"
  echo "=== $TS compacting to $NEW"
  ( cd "$WORKDIR" && exec "$BIN" --config="$WORK_TMP/strfry-source.conf" compact "$NEW/data.mdb" ) >"$COMPACT_LOG" 2>&1 &
  COMPACT_PID=$!
  while kill -0 "$COMPACT_PID" 2>/dev/null; do
    sleep "$POLL_SECONDS"
    if [ -f "$NEW/data.mdb" ]; then
      echo "  $(date +%T) $(gib "$(stat -c %s "$NEW/data.mdb")") GiB"
    fi
  done
  if ! wait "$COMPACT_PID"; then
    echo "strfry compact failed; see $COMPACT_LOG" >&2
    COMPACT_PID=
    exit 1
  fi
  COMPACT_PID=
  chmod 664 "$NEW/data.mdb"

  new_events=$(count_events "$NEW")
  echo "compacted: $(gib "$(stat -c %s "$NEW/data.mdb")") GiB, events=$new_events"
  if [ "$new_events" != "$src_events" ]; then
    echo "event count mismatch: source=$src_events compacted=$new_events" >&2
    exit 1
  fi
fi

echo "=== $TS swapping"
sync
ROLLBACK=1
mv "$DB" "$OLD"
if ! mv "$NEW" "$DB"; then
  echo "swap failed; restoring old db" >&2
  mv "$OLD" "$DB"
  ROLLBACK=0
  exit 1
fi

if [ "$was_active" = 1 ]; then
  echo "=== $TS starting $UNIT"
  # Once startup is attempted, the new DB may accept writes. Preserve both
  # DBs on failure rather than silently discarding those writes on rollback.
  ROLLBACK=0
  systemctl --user start "$UNIT"
  for _ in $(seq 1 30); do
    if systemctl --user is-active --quiet "$UNIT"; then break; fi
    sleep 1
  done
  if ! systemctl --user is-active --quiet "$UNIT"; then
    echo "$UNIT failed to start" >&2
    exit 1
  fi
  ok=0
  for _ in $(seq 1 10); do
    if systemctl --user is-active --quiet "$UNIT" && curl -fsS --max-time 3 -H 'Accept: application/nostr+json' "http://127.0.0.1:$port/" >/dev/null 2>&1; then
      ok=1
      break
    fi
    sleep 1
  done
  if [ "$ok" != 1 ]; then
    echo "health check failed for $UNIT on 127.0.0.1:$port; preserving both databases" >&2
    tail -n 20 "$RELAY_LOG" >&2 || true
    exit 1
  fi
else
  ROLLBACK=0
fi
echo "=== $TS done"
echo "old db kept: $OLD"
if [ "$KEEP_OLD" = 0 ]; then
  echo "=== deleting old db"
  rm -rf "$OLD"
else
  echo "rollback: systemctl --user stop $UNIT; mv \"$DB\" \"${DB}.new-$TS\"; mv \"$OLD\" \"$DB\"; systemctl --user start $UNIT"
fi
