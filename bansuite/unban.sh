#!/bin/bash
# unban.sh (bansuite) - operator batch unban of the OLDEST dated ban rules
# in ufw - opencode 2026-10-08.
#
# usage: sudo ./unban.sh N [--dry-run] [--before YYYY-MM-DD]
#   N           unban the N oldest dated bans (earliest comment date first)
#   --dry-run   preview, zero writes (also the default when not root)
#   --before D  only rules whose ban date is before D (ISO)
#
# Selection: v4 DENY IN rules whose comment is a suite-managed tag
# (oc-ban / oc-auto / oc-reqflood / oc-warden - legacy accepted) with a
# parseable date (ISO or legacy -YYMMDD). Undated rules (bare "flood",
# oc-*-260928) and other manual tags (oc-audit) are NEVER touched - raw
# `ufw delete` is the tool for those.
#
# Protection: admin-ip.txt / no-auto-ban.txt (+/24) / INFRA IPs are skipped
# even if tagged - the loop never bans them, so a ban there is manual, and
# manual removal stays manual (raw ufw).
#
# No record files exist in bansuite, so this does NOT require stopping
# flood-ban-loop: the loop re-parses ufw every cycle, so unbanned IPs just
# stop being kill targets. Lockfiles prevent concurrent unban runs AND
# serialize against the loop (both make ufw rewrite user.rules, and ufw
# has no cross-process file locking - a racing rewrite corrupted a stored
# comment on 2026-10-21; see STATUS.md).
# Delete is by rule content (comment form first, spec-only fallback) -
# never by rule number (the loop inserts at position 1, shifting numbers).

set -u
SCRIPT_DIR="$(cd "$(dirname "$(readlink -f "$0")")" && pwd)"
source "$SCRIPT_DIR/ufwlib.sh" || exit 1
bs_config_init "$0" || exit 1

log() { echo "$(date '+%F %T') $*"; }

DRY=0; BEFORE=""; N=""
while [ $# -gt 0 ]; do
  case "$1" in
    --dry-run) DRY=1 ;;
    --before)  [ $# -ge 2 ] || { echo "ERROR: --before needs an ISO date" >&2; exit 1; }
               BEFORE="$2"; shift ;;
    --before=*) BEFORE="${1#--before=}" ;;
    *) [ -z "$N" ] && N="$1" ;;
  esac
  shift
done
[ -n "$N" ] || { echo "usage: sudo $0 N [--dry-run] [--before YYYY-MM-DD]" >&2; exit 1; }
[[ "$N" =~ ^[1-9][0-9]*$ ]] || { echo "ERROR: N must be a positive integer, got '$N'" >&2; exit 1; }
bepoch=""
if [ -n "$BEFORE" ]; then
  bepoch=$(date -d "$BEFORE" +%s 2>/dev/null) || { echo "ERROR: bad --before date '$BEFORE'" >&2; exit 1; }
  BEFORE=$(date -d "@$bepoch" +%F) # normalize to YYYY-MM-DD for string comparison below
fi

ROOT=0; [ "$(id -u)" = "0" ] && ROOT=1
[ "$ROOT" = "1" ] || DRY=1
MODE=$([ "$DRY" = "0" ] && echo APPLY || echo DRY-RUN)
mkdir -p "$(dirname "$BAN_LOG")" 2>/dev/null
# NOTE: no 2>/dev/null here - a persistent exec redirect to /dev/null would
# swallow ALL stderr for the rest of the run and hide fatal errors
# (2026-10-21: hid a set -u death in ban_date mid-selection).
exec 9>"$BASE/logs/.unban.lock" || true
flock -n 9 || { log "another unban run is active"; exit 1; }

# Serialize with the flood-ban loop: unban and the loop both make ufw
# rewrite user.rules wholesale, and ufw has no cross-process locking.
# Holding the loop's lock makes ticks skip ("previous run still active")
# until this run finishes. Only APPLY runs mutate, so only they lock.
if [ "$ROOT" = "1" ] && [ "$DRY" = "0" ]; then
  exec 8>"$BASE/logs/.flood-ban.lock" || true
  log "APPLY run: waiting (up to 15min) for the flood-ban loop lock..."
  flock -w 900 8 || { log "flood-ban loop still busy after 15min - try again later"; exit 1; }
fi

bs_protect_load
log "--- unban run start (N=$N, mode: $MODE) ---"

# ---- snapshot + parse ----
STF=$(mktemp /tmp/bansuite-unban.XXXXXX)
LIST=$(mktemp /tmp/bansuite-unban-list.XXXXXX)
trap 'rm -f "$STF" "$LIST"' EXIT
if [ -n "${BANSUITE_UFW_FIXTURE:-}" ] && [ "$ROOT" = "0" ]; then
  cp "$BANSUITE_UFW_FIXTURE" "$STF"
else
  ufw status > "$STF" 2>&1
fi
grep -q "^ERROR" "$STF" && { log "ufw status failed: $(head -1 "$STF")"; exit 1; }
parse_ufw_status "$STF"
bs_corrupt_scan "$STF"

# ---- select: dated suite tags, sorted oldest-first ----
for ip in "${!BANCMT[@]}"; do
  cmt=${BANCMT[$ip]}
  is_dated_ban "$cmt" || continue
  d=$(ban_date "$cmt") || continue
  if is_protected "$ip"; then log "SKIP $ip: protected set (despite tag)"; continue; fi
  if [ -n "$BEFORE" ]; then
    [[ "$d" < "$BEFORE" ]] || continue
  fi
  printf '%s\t%s\t%s\n' "$d" "$ip" "$cmt" >> "$LIST"
done
sort -t$'\t' -k1,1 -k2,2 "$LIST" -o "$LIST"
TOTAL=$(wc -l < "$LIST")
mapfile -t SEL < <(head -n "$N" "$LIST")
log "eligible dated bans: $TOTAL; selected: ${#SEL[@]}${BEFORE:+ (before $BEFORE)}"

if [ "$MODE" = "DRY-RUN" ]; then
  echo "--- DRY-RUN (nothing will be changed) ---"
  i=0
  for s in "${SEL[@]}"; do
    IFS=$'\t' read -r d ip cmt <<< "$s"
    i=$((i + 1)); printf '  %3d. %s  %-15s [%s]\n' "$i" "$d" "$ip" "$cmt"
  done
  echo "--- end DRY-RUN (N=$N of $TOTAL eligible) ---"
  exit 0
fi

# ---- apply: delete by content + conntrack purge + audit line ----
UB=0
for s in "${SEL[@]}"; do
  IFS=$'\t' read -r d ip cmt <<< "$s"
  out=$(ufw --force delete deny from "$ip" to any comment "$cmt" 2>&1 </dev/null)
  echo "$out" | grep -q "Rule deleted" || \
    out=$(ufw --force delete deny from "$ip" to any 2>&1 </dev/null)
  if echo "$out" | grep -q "Rule deleted"; then
    command -v conntrack >/dev/null 2>&1 && conntrack -D -s "$ip" >/dev/null 2>&1
    ts=$(date '+%F %T')
    log "UNBANNED $ip [$cmt] (unban.sh)"
    echo "$ts UNBANNED $ip [$cmt] (unban.sh)" >> "$BAN_LOG"
    bs_history_append UNBANNED "$ip" "[$cmt] (unban.sh)" "$ts" || \
      log "WARN: ban-history append failed for UNBANNED $ip"
    UB=$((UB + 1))
  else
    log "WARN $ip delete failed: $(echo "$out" | head -1)"
  fi
done

# ---- verify pass over a FRESH status ----
ufw status > "$STF" 2>&1
parse_ufw_status "$STF"
bs_corrupt_scan "$STF"
LEFT=0
for s in "${SEL[@]}"; do
  IFS=$'\t' read -r _d ip _cmt <<< "$s"
  if [ -n "${BANNED[$ip]:-}" ]; then log "VERIFY-FAIL: $ip still banned"; LEFT=$((LEFT + 1)); fi
done
log "--- unban run end (unbanned: $UB, verify-fails: $LEFT) ---"
exit 0
