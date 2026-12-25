#!/bin/bash
# ban-history-backfill.sh (bansuite) - seed the permanent ban-history ledger
# from an existing flood-ban log (one-time; safe to preview with --dry-run).
#
# usage: BANSUITE_CONFIG=/path/bansuite.conf ./ban-history-backfill.sh [--append] [--dry-run] [LOG...]
#
# Default sources (chronological): $BAN_LOG.1 (if present) then $BAN_LOG.
# Explicit LOG arguments override the default source list. Only lifecycle
# events are extracted: BANNED, EXPIRED, UNBANNED (matches the live writer).
# Output target is $BAN_HISTORY (default $BASE/logs/ban-history.tsv).
# Refuses to overwrite a non-empty ledger unless --append is given.

set -u
SCRIPT_DIR="$(cd "$(dirname "$(readlink -f "$0")")" && pwd)"
source "$SCRIPT_DIR/ufwlib.sh" || exit 1
bs_config_init "$0" || exit 1

log() { echo "$(date '+%F %T') $*"; }

APPEND=0; DRY=0; FILES=()
while [ $# -gt 0 ]; do
  case "$1" in
    --append)  APPEND=1 ;;
    --dry-run) DRY=1 ;;
    -h|--help) echo "usage: $0 [--append] [--dry-run] [LOG...]"; exit 0 ;;
    *) FILES+=("$1") ;;
  esac
  shift
done

if [ "${#FILES[@]}" -eq 0 ]; then
  [ -f "$BAN_LOG.1" ] && FILES+=("$BAN_LOG.1")
  [ -f "$BAN_LOG" ] && FILES+=("$BAN_LOG")
fi
[ "${#FILES[@]}" -gt 0 ] || { echo "ERROR: no source ban log found (checked $BAN_LOG.1 and $BAN_LOG)" >&2; exit 1; }
for f in "${FILES[@]}"; do
  [ -f "$f" ] || { echo "ERROR: source log not found: $f" >&2; exit 1; }
done

[ -n "${BAN_HISTORY:-}" ] || { echo "ERROR: BAN_HISTORY is empty" >&2; exit 1; }
mkdir -p "$(dirname "$BAN_HISTORY")" 2>/dev/null
if [ "$APPEND" = "0" ] && [ -s "$BAN_HISTORY" ]; then
  echo "ERROR: ban history already exists and is non-empty: $BAN_HISTORY (use --append to add)" >&2
  exit 1
fi

TMP=$(mktemp "$(dirname "$BAN_HISTORY")/.ban-history.XXXXXX")
trap 'rm -f "$TMP"' EXIT
for f in "${FILES[@]}"; do
  log "extracting from $f"
  grep -aE '^[0-9]{4}-[0-9]{2}-[0-9]{2} [0-9]{2}:[0-9]{2}:[0-9]{2} (BANNED|EXPIRED|UNBANNED) [0-9]+\.[0-9]+\.[0-9]+\.[0-9]+( |$)' "$f" | \
  awk '{
    ts = $1 " " $2; action = $3; ip = $4;
    $1 = $2 = $3 = $4 = "";
    sub(/^[ \t]+/, "");
    printf "%s\t%s\t%s\t%s\n", ts, action, ip, $0
  }' >> "$TMP"
done

N=$(wc -l < "$TMP")
if [ "$DRY" = "1" ]; then
  log "DRY-RUN would write $N event(s) to $BAN_HISTORY"
  head -3 "$TMP"
  exit 0
fi
if [ "$APPEND" = "1" ]; then
  cat "$TMP" >> "$BAN_HISTORY" || exit 1
else
  mv "$TMP" "$BAN_HISTORY" || exit 1
  trap - EXIT
  chmod 0644 "$BAN_HISTORY" 2>/dev/null || true
fi
log "wrote $N event(s) to $BAN_HISTORY"
exit 0
