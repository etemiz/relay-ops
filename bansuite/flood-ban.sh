#!/bin/bash
# flood-ban.sh (bansuite v2) - producer/consumer flood-ban automation for the
# relays - opencode 2026-10-08. Open-source rewrite of flood-ban.sh v1
# (2026-09-29..10-08): conn/req/warden detectors plus warden quota signals,
# radically simpler state.
#
# DESIGN - one idea carries everything: ufw is the single source of truth
# for "who is banned". No record files, no parallel bookkeeping.
#
#   PRODUCERS (evidence -> queue)         CONSUMER (this script, every 1 min)
#     conn:  ss :443 >= CONN_THRESHOLD          1. parse `ufw status` ONCE ->
#     req:   rate-limit hits >= REQ_MIN_HITS       BANNED set (all v4 DENY IN)
#     warden: valve trips >= WMIN_HITS          2. hourly: expiry sweep (delete
#            (last 24h only)                       oc-* rules older than TTL;
#     daily:  daily_quota_ip lines >=               their comment IS the timestamp;
#            DAILY_MIN_HITS (last 24h only)        capped at EXPIRY_MAX_PER_RUN)
#     fanout: READFANOUT ban lines >=             3. hourly: slip sweep - one
#            FANOUT_MIN_HITS (last 24h only)
#     weekly: weekly_quota_ip lines >=
#            WEEKLY_MIN_SIGNALS (last 7d,           conntrack -L dump; any
#            WEEKLY_ENABLED=1)                      banned IP still holding
#              |                                    entries of any state/port
#              v                                    gets conntrack -D + ss -K
#     logs/banq.txt (ip TAB type TAB detail)    4. drain queue, capped at
#              |                                    MAX_BANS_PER_RUN (rest
#              v                                    deferred to next run):
#     drain queue -> ufw insert 1                    skip protected / already
#     deny ... comment "oc-ban <date> <type>"        banned -> ban the rest
#                                               5. kill: live :443 conns of
#                                                   every ufw-banned IP +
#                                                   conntrack -D zombie purge
#
# Why the kill/slip sweeps exist: ufw deny does NOT kill established conns
# (conntrack ESTABLISHED accept runs before user rules), and killed conns
# leave ESTABLISHED conntrack zombies (5d timeout) that wave the flooder's
# re-SYNs past the deny. Needs CONFIG_INET_DIAG_DESTROY + conntrack(8).
#
# Modes: root = APPLY; non-root or --dry-run = DRY-RUN (zero writes:
# producers do not append, queue is not drained, ufw/ss -K/conntrack
# untouched). A user-mode dry-run still parses the live ss snapshot and
# reports real kill targets.
#
# Config: BANSUITE_CONFIG env or bansuite.conf next to this script (works
# through deploy symlinks). Real config is server-side, never committed;
# keys documented in configs/bansuite.example.conf.
#
# Protected sets (never banned, never killed, never auto-unbanned):
#   admin-ip.txt + no-auto-ban.txt (incl. /24s) + INFRA_IPS. Checked at
#   produce-time AND consume-time.
#
# ufw comment = the timestamp: "oc-ban YYYY-MM-DD conn|req|warden".
# Legacy tags (oc-auto / oc-reqflood / oc-warden <date>) keep parsing for
# expiry/kill/unban. Undated legacy rules (oc-*-260928, bare "flood") are
# manual territory: never expired, never auto-unbanned - but still kill
# targets, like every deny rule in ufw.
#
# Unban: sudo ./unban.sh N [--dry-run]   (oldest-first; serialized against
#          this script via .flood-ban.lock - ticks skip while unban runs)
# Loop:  flood-ban-loop.sh every 5 min (systemd unit flood-ban-loop)
# Log:   $BAN_LOG (BANNED / KILLED / SLIP-KILL / EXPIRED lines + run ends)

set -u

# ---- init ----
SCRIPT_DIR="$(cd "$(dirname "$(readlink -f "$0")")" && pwd)"
source "$SCRIPT_DIR/ufwlib.sh" || exit 1
bs_config_init "$0" || exit 1
mkdir -p "$(dirname "$BAN_LOG")" "$(dirname "$QUEUE")" "$(dirname "$EXPIRY_STATE")" 2>/dev/null

DRY=0
for a in "$@"; do [ "$a" = "--dry-run" ] && DRY=1; done
ROOT=0; [ "$(id -u)" = "0" ] && ROOT=1
if [ "$ROOT" = "1" ] && [ "$DRY" = "0" ]; then MODE=APPLY; else MODE=DRY-RUN; fi
TODAY=$(date '+%F') || TODAY=""
[[ "$TODAY" =~ ^[0-9]{4}-[0-9]{2}-[0-9]{2}$ ]] || { log "FATAL: date(1) did not return a valid YYYY-MM-DD (got '$TODAY') - refusing to create undated bans"; exit 1; }
NOW=$(date +%s)
CONNTRACK_BIN=$(command -v conntrack 2>/dev/null || true)

log() { echo "$(date '+%F %T') $*"; }

# Lifecycle event: log to $BAN_LOG (rotating) AND append to the permanent
# $BAN_HISTORY ledger (never rotated) when applying. Keep both timestamps equal.
ban_event() {
  local action="$1" ip="$2" rest="${3:-}" ts
  ts=$(date '+%F %T')
  echo "$ts $action $ip${rest:+ $rest}"
  if [ "$MODE" = "APPLY" ]; then
    bs_history_append "$action" "$ip" "$rest" "$ts" || \
      log "WARN: ban-history append failed for $action $ip"
  fi
}

# single instance guard (also blocks manual runs from overlapping the loop)
# NOTE: no 2>/dev/null here - a persistent exec redirect to /dev/null would
# swallow ALL stderr for the rest of the run and hide fatal errors
# (2026-10-21: hid a set -u death in ban_date for ~3h).
exec 9>"$BASE/logs/.flood-ban.lock" || true
flock -n 9 2>/dev/null || { log "previous run still active - skipping"; exit 0; }

# Keep the root-owned ban log bounded. The loop redirects our stdout into
# BAN_LOG (not a tty); rotate while holding the suite lock, then reopen
# stdout/stderr on the fresh file so subsequent log lines go to the new one.
# Manual/interactive runs (tty) are untouched.
if [ ! -t 1 ] && [ -n "${BAN_LOG:-}" ] && [ -w "$BAN_LOG" ]; then
  BAN_LOG_MAX_BYTES="${BAN_LOG_MAX_BYTES:-104857600}"
  if [[ "$BAN_LOG_MAX_BYTES" =~ ^[1-9][0-9]*$ ]]; then
    BAN_LOG_SIZE=$(stat -c %s "$BAN_LOG" 2>/dev/null || echo 0)
    if [ "$BAN_LOG_SIZE" -ge "$BAN_LOG_MAX_BYTES" ] 2>/dev/null; then
      mv -f "$BAN_LOG" "$BAN_LOG.1" 2>/dev/null
      : > "$BAN_LOG" 2>/dev/null
      exec >>"$BAN_LOG" 2>&1
      log "rotated ban log (old ${BAN_LOG_SIZE}B -> ${BAN_LOG}.1)"
    fi
  fi
fi

bs_protect_load

log "--- run start (mode: $MODE) ---"

# ---- one ufw status parse: BANNED + BANCMT ----
# Test hook (user-mode dry-run only): feed a captured ufw status instead of
# the live one, so the full pipeline is testable without root.
STF=$(mktemp /tmp/bansuite-status.XXXXXX)
trap 'rm -f "$STF"' EXIT
if [ -n "${BANSUITE_UFW_FIXTURE:-}" ] && [ "$ROOT" = "0" ]; then
  cp "$BANSUITE_UFW_FIXTURE" "$STF"
else
  ufw status > "$STF" 2>&1
  grep -q "^ERROR" "$STF" && { log "ufw status failed: $(head -1 "$STF")"; exit 1; }
fi
parse_ufw_status "$STF"
bs_corrupt_scan "$STF"
log "ufw parse: $DENY_N v4 deny rule IPs"
if [ "$DENY_N" = "0" ]; then
  cp "$STF" "$BASE/logs/ufw-parse-empty-debug.txt" 2>/dev/null
  log "WARN: empty ufw parse - status saved to logs/ufw-parse-empty-debug.txt (head: $(head -c 200 "$STF" | tr '\n' '|'))"
fi

# ---- hourly chores: expiry + slip sweep ----
LAST=$(cat "$EXPIRY_STATE" 2>/dev/null); LAST=${LAST:-0}
HOURLY=0; [ "$NOW" -ge "$((LAST + EXPIRY_INTERVAL))" ] && HOURLY=1
EXPIRED=0; EXPIRY_TRIED=0; EXPIRY_DEFERRED=0; SLIPC=0; SLIPI=0

if [ "$HOURLY" = "1" ]; then
  if [ "$ROOT" = "0" ]; then
    log "hourly chores skipped (not root)"
  else
    # expiry: dated oc-* rules older than TTL leave the ban set (and ufw)
    # CUTOFF_DATE computed once (YYYY-MM-DD; string comparison in the loop
    # is equivalent to epoch comparison and avoids ~1 date(1) spawn per IP)
    # Capped at EXPIRY_MAX_PER_RUN ufw deletes per run: each delete rewrites
    # the whole ruleset (~1.4s at 12k rules), so a day-change cohort would
    # otherwise block producers/kills for minutes. Deferred bans keep the
    # hourly gate open (EXPIRY_STATE is not advanced) and drain next run.
    CUTOFF_DATE=$(date -d "@$((NOW - BAN_TTL_DAYS * 86400))" +%F 2>/dev/null) || CUTOFF_DATE=""
    for ip in "${!BANCMT[@]}"; do
      cmt=${BANCMT[$ip]}
      is_dated_ban "$cmt" || continue
      d=$(ban_date "$cmt") || continue
      [ -n "$CUTOFF_DATE" ] || continue
      [[ "$d" < "$CUTOFF_DATE" ]] || continue
      if [ "$MODE" = "APPLY" ]; then
        if [ "$EXPIRY_TRIED" -ge "$EXPIRY_MAX_PER_RUN" ]; then
          EXPIRY_DEFERRED=$((EXPIRY_DEFERRED + 1))
          continue
        fi
        EXPIRY_TRIED=$((EXPIRY_TRIED + 1))
        out=$(ufw --force delete deny from "$ip" to any comment "$cmt" 2>&1 </dev/null)
        echo "$out" | grep -q "Rule deleted" || \
          out=$(ufw --force delete deny from "$ip" to any 2>&1 </dev/null)
        if echo "$out" | grep -q "Rule deleted"; then
          ban_event EXPIRED "$ip" "(banned $d, >${BAN_TTL_DAYS}d)"
          unset "BANNED[$ip]"; EXPIRED=$((EXPIRED + 1))
        else
          log "ERROR expiring $ip: $(echo "$out" | head -1)"
        fi
      else
        log "DRY-RUN would expire $ip (banned $d)"
        EXPIRED=$((EXPIRED + 1))
      fi
    done
    [ "$EXPIRED" = "0" ] && [ "$EXPIRY_DEFERRED" = "0" ] && log "expiry sweep: nothing older than ${BAN_TTL_DAYS}d"
    if [ "$EXPIRY_DEFERRED" -gt 0 ]; then
      log "expiry cap EXPIRY_MAX_PER_RUN=$EXPIRY_MAX_PER_RUN reached, deferred $EXPIRY_DEFERRED ban(s) to next run"
    fi
    [ "$MODE" = "APPLY" ] && [ "$EXPIRY_DEFERRED" = "0" ] && echo "$NOW" > "$EXPIRY_STATE"

    # slip sweep: banned IPs must hold ZERO conntrack entries of any
    # state/port; the :443-only fast path below can miss zombies
    if [ -n "$CONNTRACK_BIN" ]; then
      CTF=$(mktemp /tmp/bansuite-ct.XXXXXX)
      "$CONNTRACK_BIN" -L > "$CTF" 2>/dev/null
      mapfile -t SLIPS < <(awk '{for (i = 1; i <= NF; i++) if ($i ~ /^src=/) { print substr($i, 5); break }}' "$CTF" | sort | uniq -c | sort -rn)
      rm -f "$CTF"
      for s in "${SLIPS[@]}"; do
        n=${s%% *}; ip=${s##* }
        [ -n "${BANNED[$ip]:-}" ] || continue
        if is_protected "$ip"; then log "WARN: protected $ip holds conntrack entries - NOT purging"; continue; fi
        if [ "$MODE" = "APPLY" ]; then
          cout=$("$CONNTRACK_BIN" -D -s "$ip" 2>&1 </dev/null)
          kout=$(ss -K -H dst "$ip" 2>&1 </dev/null)
          log "SLIP-KILL $ip (${n} ct entries, killed $(echo "$kout" | grep -c .) conns, ct: ${cout%%$'\n'*})"
        else
          log "DRY-RUN would slip-purge $ip (${n} ct entries)"
        fi
        SLIPC=$((SLIPC + n)); SLIPI=$((SLIPI + 1))
      done
      [ "$SLIPI" = "0" ] && log "slip sweep: banned IPs hold no conntrack entries"
    fi
  fi
fi

# ---- producer: conn flood (ss snapshot; also the kill-phase baseline) ----
declare -A CONNS=() QSEEN=() KILL=() KILLBAN=()
mapfile -t CANDS < <(ss -tn state established '( sport = :443 )' 2>/dev/null | awk 'NR>1{split($4,a,":"); c[a[1]]++} END{for(i in c) print c[i], i}' | sort -rn)
for cand in "${CANDS[@]}"; do CONNS[${cand##* }]=${cand%% *}; done

CCOUNT=0
for cand in "${CANDS[@]}"; do
  n=${cand%% *}; ip=${cand##* }
  [ -z "$ip" ] && continue
  [ "$n" -lt "$CONN_THRESHOLD" ] && continue
  if is_protected "$ip"; then log "PRODUCE skip $ip (protected, ${n} conns)"; continue; fi
  [ -n "${BANNED[$ip]:-}" ] && continue
  if [ "$MODE" = "APPLY" ]; then
    printf '%s\tconn\t%s conns\n' "$ip" "$n" >> "$QUEUE"
  else
    log "DRY-RUN would produce conn-flood $ip (${n} conns)"
  fi
  CCOUNT=$((CCOUNT + 1))
done
[ "$CCOUNT" = "0" ] && log "no conn-flood candidates at threshold $CONN_THRESHOLD"

# ---- producer: req flood (rate-limit hits; archives scanned once each) ----
declare -A HITS=()
if [ "$MODE" = "APPLY" ]; then touch "$REQ_ARCHIVE_CACHE" 2>/dev/null || true; fi
for glob in $REQ_ARCHIVE_GLOBS; do
  for gz in $glob; do
    [ -f "$gz" ] || continue
    grep -qxF "$gz" "$REQ_ARCHIVE_CACHE" 2>/dev/null && continue
    log "scanning archive $(basename "$gz") ..."
    while read -r ip; do
      [ -n "$ip" ] && HITS[$ip]=$(( ${HITS[$ip]:-0} + 1 ))
    done < <(zcat "$gz" 2>/dev/null | grep -a "REQ per-IP rate-limit" | grep -oa "ip=[0-9]*\.[0-9]*\.[0-9]*\.[0-9]*" | cut -d= -f2)
    [ "$MODE" = "APPLY" ] && echo "$gz" >> "$REQ_ARCHIVE_CACHE"
  done
done
if [ -n "$REQ_LIVE_LOGS" ]; then
  while read -r ip; do
    [ -n "$ip" ] && HITS[$ip]=$(( ${HITS[$ip]:-0} + 1 ))
  done < <(grep -a "REQ per-IP rate-limit" $REQ_LIVE_LOGS 2>/dev/null | grep -oa "ip=[0-9]*\.[0-9]*\.[0-9]*\.[0-9]*" | cut -d= -f2)
fi

RCOUNT=0
for ip in "${!HITS[@]}"; do
  [ "${HITS[$ip]}" -lt "$REQ_MIN_HITS" ] && continue
  if is_protected "$ip"; then log "PRODUCE skip $ip (protected, ${HITS[$ip]} req hits)"; continue; fi
  [ -n "${BANNED[$ip]:-}" ] && continue
  if [ "$MODE" = "APPLY" ]; then
    printf '%s\treq\t%s req hits\n' "$ip" "${HITS[$ip]}" >> "$QUEUE"
  else
    log "DRY-RUN would produce req-flood $ip (${HITS[$ip]} req hits)"
  fi
  RCOUNT=$((RCOUNT + 1))
done
[ "$RCOUNT" = "0" ] && log "no req-flood candidates at threshold $REQ_MIN_HITS"

# ---- producer: warden flood (per-IP valve trips, last 24h only) ----
# warden appends "flood_from_ip <ip> <count> <unixts>" to its flood logs;
# the 24h cutoff keeps never-rotating logs from re-banning stale evidence.
declare -A WHITS=()
CUTOFF=$((NOW - 86400))
if [ "$MODE" = "APPLY" ]; then touch "$WARDEN_ARCHIVE_CACHE" 2>/dev/null || true; fi
for glob in $WARDEN_ARCHIVE_GLOBS; do
  for gz in $glob; do
    [ -f "$gz" ] || continue
    grep -qxF "$gz" "$WARDEN_ARCHIVE_CACHE" 2>/dev/null && continue
    log "scanning archive $(basename "$gz") ..."
    while read -r ip; do
      [ -n "$ip" ] && WHITS[$ip]=$(( ${WHITS[$ip]:-0} + 1 ))
    done < <(zcat "$gz" 2>/dev/null | grep -a "flood_from_ip" | awk -v cutoff="$CUTOFF" '$4 >= cutoff {print $2}' | grep -oaE '^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$')
    [ "$MODE" = "APPLY" ] && echo "$gz" >> "$WARDEN_ARCHIVE_CACHE"
  done
done
for w in $WARDEN_LOGS; do
  [ -f "$w" ] || continue
  while read -r ip; do
    [ -n "$ip" ] && WHITS[$ip]=$(( ${WHITS[$ip]:-0} + 1 ))
  done < <(grep -a "flood_from_ip" "$w" 2>/dev/null | awk -v cutoff="$CUTOFF" '$4 >= cutoff {print $2}' | grep -oaE '^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$')
done

WCOUNT=0
for ip in "${!WHITS[@]}"; do
  [ "${WHITS[$ip]}" -lt "$WARDEN_MIN_HITS" ] && continue
  if is_protected "$ip"; then log "PRODUCE skip $ip (protected, ${WHITS[$ip]} valve trips)"; continue; fi
  [ -n "${BANNED[$ip]:-}" ] && continue
  if [ "$MODE" = "APPLY" ]; then
    printf '%s\twarden\t%s valve trips\n' "$ip" "${WHITS[$ip]}" >> "$QUEUE"
  else
    log "DRY-RUN would produce warden-flood $ip (${WHITS[$ip]} valve trips)"
  fi
  WCOUNT=$((WCOUNT + 1))
done
[ "$WCOUNT" = "0" ] && log "no warden-flood candidates at threshold $WARDEN_MIN_HITS"

# ---- producer: warden daily quota (low-and-slow writers) ----
# warden appends "daily_quota_ip <ip> <spent> <unixts>" at most once per
# IP per 24h when a low-WoT sender passes ip_day. This is the escalation
# companion to the hourly ladder: IPs that stay under the 5-min valve but
# grind through the daily budget get queued for a dated ufw ban.
declare -A DHITS=()
for w in $WARDEN_LOGS; do
  [ -f "$w" ] || continue
  while read -r ip; do
    [ -n "$ip" ] && DHITS[$ip]=$(( ${DHITS[$ip]:-0} + 1 ))
  done < <(grep -a "daily_quota_ip" "$w" 2>/dev/null | awk -v cutoff="$CUTOFF" '$4 >= cutoff {print $2}' | grep -oaE '^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$')
done
DCOUNT=0
for ip in "${!DHITS[@]}"; do
  [ "${DHITS[$ip]}" -lt "$DAILY_MIN_HITS" ] && continue
  if is_protected "$ip"; then log "PRODUCE skip $ip (protected, ${DHITS[$ip]} daily-quota)" ; continue; fi
  [ -n "${BANNED[$ip]:-}" ] && continue
  if [ "$MODE" = "APPLY" ]; then
    printf '%s\tdaily\t%s daily-quota\n' "$ip" "${DHITS[$ip]}" >> "$QUEUE"
  else
    log "DRY-RUN would produce daily-quota $ip (${DHITS[$ip]} line(s))"
  fi
  DCOUNT=$((DCOUNT + 1))
done
[ "$DCOUNT" = "0" ] && log "no daily-quota candidates at threshold $DAILY_MIN_HITS"

# ---- producer: warden weekly quota (long-run low-and-slow writers) ----
# warden appends "weekly_quota_ip <ip> <spent> <unixts>" at most once per
# IP per 24h when a low-WoT sender exceeds ip_week (rolling 7-day weighted
# units). This catches senders that stay under the valve/hourly/daily
# windows but grind all week. Gated by WEEKLY_ENABLED so the code can be
# deployed inert, previewed with --dry-run, then switched on.
declare -A WKHITS=()
WKCOUNT=0
if [ "${WEEKLY_ENABLED:-0}" = "1" ]; then
  WCUTOFF=$((NOW - WEEKLY_WINDOW_DAYS * 86400))
  for w in $WARDEN_LOGS; do
    [ -f "$w" ] || continue
    while read -r ip; do
      [ -n "$ip" ] && WKHITS[$ip]=$(( ${WKHITS[$ip]:-0} + 1 ))
    done < <(grep -a "weekly_quota_ip" "$w" 2>/dev/null | awk -v cutoff="$WCUTOFF" '$4 >= cutoff {print $2}' | grep -oaE '^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$')
  done
  for ip in "${!WKHITS[@]}"; do
    [ "${WKHITS[$ip]}" -lt "$WEEKLY_MIN_SIGNALS" ] && continue
    if is_protected "$ip"; then log "PRODUCE skip $ip (protected, ${WKHITS[$ip]} weekly)"; continue; fi
    [ -n "${BANNED[$ip]:-}" ] && continue
    if [ "$MODE" = "APPLY" ]; then
      printf '%s\tweekly\t%s weekly signals\n' "$ip" "${WKHITS[$ip]}" >> "$QUEUE"
    else
      log "DRY-RUN would produce weekly-quota $ip (${WKHITS[$ip]} line(s))"
    fi
    WKCOUNT=$((WKCOUNT + 1))
  done
  [ "$WKCOUNT" = "0" ] && log "no weekly-quota candidates at threshold $WEEKLY_MIN_SIGNALS"
else
  log "weekly producer disabled (WEEKLY_ENABLED=0)"
fi

# ---- producer: read fanout limiter ban requests (last 24h only) ----
# relay logs append "READFANOUT ban ip=<ip>" after the configured number of
# per-IP live-fanout pause trips (default 5 in 24h). Only lines within the
# last 24h count so rotated/stale evidence does not re-ban after unban.
declare -A FHITS=()
FCOUNT=0
if [ -n "${FANOUT_LOGS:-}" ]; then
  FCUTOFF=$((NOW - 86400))
  FTHRESH=${FANOUT_MIN_HITS:-1}
  for w in $FANOUT_LOGS; do
    [ -f "$w" ] || continue
    while read -r d t ip; do
      [ -n "$ip" ] || continue
      ts=$(date -d "$d $t" +%s 2>/dev/null) || continue
      [ "$ts" -lt "$FCUTOFF" ] && continue
      FHITS[$ip]=$(( ${FHITS[$ip]:-0} + 1 ))
    done < <(grep -aE 'READFANOUT ban ip=' "$w" 2>/dev/null | sed -nE 's/^([0-9]{4}-[0-9]{2}-[0-9]{2}) ([0-9:]{8}).*READFANOUT ban ip=([0-9]+\.[0-9]+\.[0-9]+\.[0-9]+).*/\1 \2 \3/p')
  done
  for ip in "${!FHITS[@]}"; do
    [ "${FHITS[$ip]}" -lt "$FTHRESH" ] && continue
    if is_protected "$ip"; then log "PRODUCE skip $ip (protected, ${FHITS[$ip]} fanout bans)"; continue; fi
    [ -n "${BANNED[$ip]:-}" ] && continue
    if [ "$MODE" = "APPLY" ]; then
      printf '%s\tfanout\t%s fanout ban request(s)\n' "$ip" "${FHITS[$ip]}" >> "$QUEUE"
    else
      log "DRY-RUN would produce fanout-ban $ip (${FHITS[$ip]} request(s))"
    fi
    FCOUNT=$((FCOUNT + 1))
  done
  [ "$FCOUNT" = "0" ] && log "no fanout-ban candidates at threshold $FTHRESH"
else
  log "fanout ban producer disabled (FANOUT_LOGS empty)"
fi

# ---- consumer: drain queue -> ban ----
BCOUNT=0; RCOUNTB=0; WCOUNTB=0; DCOUNTB=0; WKCOUNTB=0; FCOUNTB=0
BANSN=0; DEFER=0
if [ "$MODE" = "APPLY" ]; then
  if [ -s "$QUEUE" ]; then
    QT=$(mktemp /tmp/bansuite-queue.XXXXXX)
    mv "$QUEUE" "$QT"
    : > "$QUEUE"
    while IFS=$'\t' read -r ip qtype qdetail; do
      [ -n "$ip" ] || continue
      [[ "$ip" =~ ^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$ ]] || continue
      case "$qtype" in conn|req|warden|daily|weekly|fanout) ;; *) qtype=conn ;; esac
      [ -n "${QSEEN[$ip]:-}" ] && continue
      QSEEN[$ip]=1
      if is_protected "$ip"; then log "CONSUME skip $ip (protected!)"; continue; fi
      [ -n "${BANNED[$ip]:-}" ] && continue
      if [ "$BANSN" -ge "$MAX_BANS_PER_RUN" ]; then
        printf '%s\t%s\t%s\n' "$ip" "$qtype" "$qdetail" >> "$QUEUE"
        DEFER=$((DEFER + 1))
        continue
      fi
      out=$(ufw insert 1 deny from "$ip" to any comment "$TAG $TODAY $qtype" 2>&1 </dev/null)
      if echo "$out" | grep -q "Skipping"; then
        log "skip $ip (banned between parse and insert)"
        BANNED[$ip]=1; KILL[$ip]=1
      elif echo "$out" | grep -qi "error\|exception"; then
        log "ERROR banning $ip: $out"
      else
        ban_event BANNED "$ip" "${qdetail:+($qdetail) }[$TAG $TODAY $qtype]"
        BANNED[$ip]=1; KILL[$ip]=1; KILLBAN[$ip]=1
        BANSN=$((BANSN + 1))
        case "$qtype" in
          conn)   BCOUNT=$((BCOUNT + 1)) ;;
          req)    RCOUNTB=$((RCOUNTB + 1)) ;;
          warden) WCOUNTB=$((WCOUNTB + 1)) ;;
          daily)  DCOUNTB=$((DCOUNTB + 1)) ;;
          weekly) WKCOUNTB=$((WKCOUNTB + 1)) ;;
          fanout) FCOUNTB=$((FCOUNTB + 1)) ;;
        esac
      fi
    done < "$QT"
    rm -f "$QT"
    [ "$DEFER" -gt 0 ] && log "cap MAX_BANS_PER_RUN=$MAX_BANS_PER_RUN reached, deferred $DEFER candidate(s) to next run"
  else
    log "queue empty"
  fi
else
  log "DRY-RUN queue drain skipped (queue would gain $((CCOUNT + RCOUNT + WCOUNT + DCOUNT + WKCOUNT + FCOUNT)) line(s) this run)"
fi

# ---- consumer: kill sweep ----
# Targets: IPs banned this run (always attempt - they may have connected
# after the ss snapshot) + every ufw-banned IP holding live :443 conns.
for cand in "${CANDS[@]}"; do
  bip=${cand##* }
  [ -n "${BANNED[$bip]:-}" ] && KILL[$bip]=1
done
KC=0; KIPS=0
for ip in "${!KILL[@]}"; do
  [[ "$ip" =~ ^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$ ]] || continue
  if is_protected "$ip"; then log "skip kill $ip (protected!)"; continue; fi
  n=${CONNS[$ip]:-0}
  [ "$n" = "0" ] && [ -z "${KILLBAN[$ip]:-}" ] && continue
  if [ "$MODE" = "APPLY" ]; then
    kout=$(ss -K -H dst "$ip" 2>&1 </dev/null)
    kn=$(echo "$kout" | grep -c .)
    if [ -n "$CONNTRACK_BIN" ]; then
      cout=$("$CONNTRACK_BIN" -D -s "$ip" 2>&1 </dev/null)
      log "KILLED $ip (${kn} conns, ct: ${cout%%$'\n'*})"
    else
      log "KILLED $ip (${kn} conns, ct: tool missing)"
    fi
    KC=$((KC + kn)); KIPS=$((KIPS + 1))
  else
    log "DRY-RUN would kill $ip (${n} conns)"
    KC=$((KC + n)); KIPS=$((KIPS + 1))
  fi
done

log "--- run end (banned: $BCOUNT conn + $RCOUNTB req + $WCOUNTB warden + $DCOUNTB daily + $WKCOUNTB weekly + $FCOUNTB fanout, deferred: $DEFER, killed: $KC conns across $KIPS ips, slip-purged: $SLIPC entries across $SLIPI ips, expired: $EXPIRED, expiry-deferred: $EXPIRY_DEFERRED) ---"
exit 0
