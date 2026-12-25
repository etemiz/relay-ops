#!/bin/bash
# ufwlib.sh - shared ufw-status parsing + helpers for bansuite - opencode 2026-10-08
# Sourced by flood-ban.sh and unban.sh. Standalone `bash ufwlib.sh --selftest`
# runs an embedded fixture through the parser and asserts the results, so the
# single most fragile piece of the suite is testable without touching ufw.
#
# Ban-state invariant of the whole suite: ufw IS the source of truth.
# Every v4 `DENY IN` rule with a source IP = a banned IP. The comment is
# only metadata (tag + date for expiry/unban); rules without a parseable
# date are treated as manual bans and never auto-touched.

# parse_ufw_status FILE
#   Fills globals:
#     BANNED[ip]=1     every v4 DENY IN rule's IP (kill targets; any comment)
#     BANCMT[ip]=cmt   the rule's ufw comment, trimmed ("" if none; first wins)
#   DENY_N = number of distinct banned IPs.
#
# Line shapes handled (`ufw status` plain AND `ufw status verbose`):
#   Anywhere                   DENY        1.2.3.4             # oc-ban 2026-10-08 conn   (plain: IN is implied)
#   Anywhere                   DENY IN     1.2.3.4             # oc-ban 2026-10-08 conn   (verbose)
#   Anywhere                   DENY        1.2.3.4                             (no comment)
#   22/tcp                     DENY IN     Anywhere                            (no IP: skipped)
#   Anywhere (v6)              DENY IN     ... (v6)                            (v6: skipped)
#   Anywhere                   DENY OUT    1.2.3.4                             (outbound: skipped)
# The banned IP is the FIRST IPv4 on the line: To-column IP for from-any
# rules; From is always Anywhere for our rules. Lines with 2+ IPs (ip-to-ip)
# are skipped defensively. Only inbound denies count as bans (plain status
# marks the IN direction implicitly; OUT carries an explicit "OUT" suffix).
#
# Implementation: ONE awk pass over the status file (~0.1s at 350 rules,
# <0.5s at 1800 - the old grep-per-line version took ~13s at 1800, which
# mattered once the loop cadence dropped to 60s). IPv4 regex uses explicit
# repetitions instead of {n} intervals for mawk compatibility; octet ranges
# are validated in awk.
parse_ufw_status() {
  local file="$1" ip cmt
  unset BANNED BANCMT
  declare -gA BANNED=() BANCMT=()
  while IFS=$'\t' read -r ip cmt; do
    [ -n "$ip" ] || continue
    BANNED[$ip]=1
    BANCMT[$ip]="$cmt"
  done < <(awk '
    /\(v6\)/    { next }
    /DENY OUT/  { next }
    /DENY/ {
      line = $0
      if (!match(line, /[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+/)) next
      ip = substr(line, RSTART, RLENGTH)
      rest = substr(line, RSTART + RLENGTH)
      if (match(rest, /[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+/)) next   # ip-to-ip rule
      n = split(ip, o, ".")
      ok = 1
      for (i = 1; i <= n; i++) if (o[i] + 0 > 255) ok = 0
      if (!ok) next
      if (ip in seen) next
      seen[ip] = 1
      cmt = ""
      p = index(line, "#")
      if (p > 0) {
        cmt = substr(line, p + 1)
        gsub(/^[[:space:]]+/, "", cmt)
        gsub(/[[:space:]]+$/, "", cmt)
      }
      printf "%s\t%s\n", ip, cmt
    }
  ' "$file")
  DENY_N=${#BANNED[@]}
}

# ban_date COMMENT -> prints YYYY-MM-DD or "".
# Accepts ISO dates (oc-ban 2026-10-08) and legacy -YYMMDD suffixes
# (oc-ban-260928). Anything else = undated (manual territory).
# d must be initialized: under set -u an unset local read at the
# [ -n "$d" ] test is FATAL when reached via is_dated_ban in the main
# shell (2026-10-21 outage: every tick died silently on the first
# tagged-but-undated comment; stderr was swallowed by the exec-9 lock
# redirect in both callers).
ban_date() {
  local cmt="$1" d=""
  if [[ "$cmt" =~ [0-9]{4}-[0-9]{2}-[0-9]{2} ]]; then
    d="${BASH_REMATCH[0]}"
  elif [[ "$cmt" =~ -[0-9]{6}$ ]]; then
    d="20${cmt: -6:2}-${cmt: -4:2}-${cmt: -2:2}"
  fi
  [ -n "$d" ] || { echo ""; return 1; }
  echo "$d"
}

# is_dated_ban COMMENT -> 0 if the comment is a suite-managed tag
# (configured TAG, or legacy oc-ban / oc-auto / oc-reqflood / oc-warden)
# WITH a date.
is_dated_ban() {
  local cmt="$1"
  # The configured TAG is authoritative when it is not one of the legacy
  # names; without this a custom TAG produced permanent, unexpirable,
  # un-unbannable rules (ban_date still did the actual date parsing).
  if [ -n "${TAG:-}" ] && { [[ "$cmt" == "$TAG "* ]] || [[ "$cmt" == "$TAG"-* ]]; }; then
    ban_date "$cmt" >/dev/null 2>&1
    return $?
  fi
  [[ "$cmt" =~ ^oc-(ban|auto|reqflood|warden)([[:space:]]|-) ]] || return 1
  ban_date "$cmt" >/dev/null 2>&1
}

# bs_config_validate - fail closed on config that would silently disable
# or invert enforcement. The critical case: a non-numeric threshold makes
# `[ "$n" -lt "$THRESHOLD" ] && continue` return rc=2, skip the `continue`,
# and fall through to banning EVERY candidate. Refuse to run instead.
bs_config_validate() {
  local name v
  for name in CONN_THRESHOLD REQ_MIN_HITS WARDEN_MIN_HITS DAILY_MIN_HITS BAN_TTL_DAYS EXPIRY_INTERVAL EXPIRY_MAX_PER_RUN; do
    v="${!name:-}"
    if ! [[ "$v" =~ ^[1-9][0-9]*$ ]]; then
      log "FATAL: $name must be a positive integer (got '$v') - refusing to run"
      return 1
    fi
  done
  for name in WEEKLY_ENABLED WEEKLY_MIN_SIGNALS MAX_BANS_PER_RUN WEEKLY_WINDOW_DAYS; do
    v="${!name:-}"
    if [ "$name" = "WEEKLY_ENABLED" ]; then
      [[ "$v" =~ ^[01]$ ]] || { log "FATAL: $name must be 0 or 1 (got '$v')"; return 1; }
    else
      [[ "$v" =~ ^[1-9][0-9]*$ ]] || { log "FATAL: $name must be a positive integer (got '$v')"; return 1; }
    fi
  done
  if [ -n "${LOOP_INTERVAL:-}" ] && ! [[ "$LOOP_INTERVAL" =~ ^[1-9][0-9]*$ ]]; then
    log "FATAL: LOOP_INTERVAL must be a positive integer (got '$LOOP_INTERVAL') - refusing to run"
    return 1
  fi
  if [ -z "${TAG:-}" ] || [[ "$TAG" =~ [[:space:]] ]]; then
    log "FATAL: TAG must be non-empty and contain no whitespace (got '$TAG')"
    return 1
  fi
  return 0
}

# bs_config_init INVOKED_AS
#   Resolves + sources the site config (BANSUITE_CONFIG env wins; default:
#   bansuite.conf next to the invoked script - works through the deploy
#   symlinks into the private runtime dir), then applies defaults.
bs_config_init() {
  CONF="${BANSUITE_CONFIG:-}"
  [ -n "$CONF" ] || CONF="$(cd "$(dirname "$1")" && pwd)/bansuite.conf"
  [ -f "$CONF" ] || { echo "ERROR: bansuite config not found: $CONF" >&2
                      echo "       copy configs/bansuite.example.conf, fill it in, place it next to the script" >&2; return 1; }
  # shellcheck disable=SC1090
  source "$CONF"
  : "${BASE:?bansuite config: BASE required}"
  BAN_LOG="${BAN_LOG:-$BASE/logs/flood-ban.log}"
  BAN_HISTORY="${BAN_HISTORY:-$BASE/logs/ban-history.tsv}"
  QUEUE="${QUEUE:-$BASE/logs/banq.txt}"
  ADMIN_IPS_FILE="${ADMIN_IPS_FILE:-}"
  NO_AUTO_BAN_FILE="${NO_AUTO_BAN_FILE:-}"
  INFRA_IPS="${INFRA_IPS:-}"
  CONN_THRESHOLD="${CONN_THRESHOLD:-45}"
  REQ_MIN_HITS="${REQ_MIN_HITS:-100}"
  WARDEN_MIN_HITS="${WARDEN_MIN_HITS:-10}"
  DAILY_MIN_HITS="${DAILY_MIN_HITS:-1}"
  WEEKLY_ENABLED="${WEEKLY_ENABLED:-0}"
  WEEKLY_MIN_SIGNALS="${WEEKLY_MIN_SIGNALS:-1}"
  WEEKLY_WINDOW_DAYS="${WEEKLY_WINDOW_DAYS:-7}"
  MAX_BANS_PER_RUN="${MAX_BANS_PER_RUN:-50}"
  BAN_TTL_DAYS="${BAN_TTL_DAYS:-30}"
  EXPIRY_INTERVAL="${EXPIRY_INTERVAL:-3600}"
  EXPIRY_MAX_PER_RUN="${EXPIRY_MAX_PER_RUN:-50}"
  TAG="${TAG:-oc-ban}"
  REQ_LIVE_LOGS="${REQ_LIVE_LOGS:-}"
  REQ_ARCHIVE_GLOBS="${REQ_ARCHIVE_GLOBS:-}"
  REQ_ARCHIVE_CACHE="${REQ_ARCHIVE_CACHE:-$BASE/logs/.reqflood-processed-archives.txt}"
  WARDEN_LOGS="${WARDEN_LOGS:-}"
  WARDEN_ARCHIVE_GLOBS="${WARDEN_ARCHIVE_GLOBS:-}"
  WARDEN_ARCHIVE_CACHE="${WARDEN_ARCHIVE_CACHE:-$BASE/logs/.wardenflood-processed-archives.txt}"
  EXPIRY_STATE="${EXPIRY_STATE:-$BASE/logs/.bansuite-last-hourly}"
  bs_config_validate || return 1
  return 0
}

# bs_protect_load - fill PROTECT from admin-ip.txt + no-auto-ban.txt (+/24s)
# + INFRA_IPS. One protection concept: never banned, never killed, never
# auto-unbanned. File lines allow trailing "# reason" comments.
bs_protect_load() {
  unset PROTECT
  declare -gA PROTECT=()
  local f raw ip
  for f in "$ADMIN_IPS_FILE" "$NO_AUTO_BAN_FILE"; do
    [ -f "$f" ] || continue
    while read -r raw; do
      ip=$(awk '{print $1}' <<< "${raw%%#*}")
      [[ "$ip" =~ ^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+(/[0-9]+)?$ ]] || continue
      PROTECT[$ip]=1
      [[ "$ip" == */* ]] || PROTECT[${ip%.*}.0/24]=1
    done < "$f"
  done
  for ip in $INFRA_IPS; do PROTECT[$ip]=1; done
}

is_protected() {
  local ip="$1"
  [ -n "${PROTECT[$ip]:-}" ] && return 0
  [ -n "${PROTECT[${ip%.*}.0/24]:-}" ] && return 0
  return 1
}

# bs_history_append ACTION IP DETAIL [TS]
#   Append one ban-lifecycle event to the permanent, never-rotated ledger.
#   Format: TS<TAB>ACTION<TAB>IP<TAB>DETAIL (ACTION = BANNED|EXPIRED|UNBANNED).
#   Callers decide APPLY vs DRY-RUN; a write failure is non-fatal and the
#   caller can warn. The ledger is separate from $BAN_LOG (which rotates).
bs_history_append() {
  local action="$1" ip="$2" detail="${3:-}" ts="${4:-}"
  [ -n "${BAN_HISTORY:-}" ] || return 0
  [ -n "$ts" ] || ts=$(date '+%F %T')
  mkdir -p "$(dirname "$BAN_HISTORY")" 2>/dev/null || return 1
  printf '%s\t%s\t%s\t%s\n' "$ts" "$action" "$ip" "$detail" >> "$BAN_HISTORY"
}

# default logger for ufwlib's own reporting; callers define their own log()
# AFTER sourcing, which overrides this (same output shape).
log() { echo "$(date '+%F %T') $*"; }

# bs_corrupt_scan FILE
#   WARNs on any status line whose comment renders raw "\xNN" escapes.
#   ufw stores comments hex-encoded in user.rules and renders undecodable
#   bytes via utf-8 backslashreplace, so "\xNN" in `ufw status` output
#   almost always means the stored hex is corrupted (2026-10-21: a single
#   lost nibble turned "oc-ban 2026-10-17 conn" into an undated garbage
#   tag). Corrupt comments parse as undated - never expired, never
#   unbanned - so they linger invisibly until flagged here.
bs_corrupt_scan() {
  local file="$1" line ip
  while IFS= read -r line; do
    ip=$(awk '{for (i = 1; i <= NF; i++) if ($i ~ /^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$/) { print $i; exit }}' <<< "$line")
    log "WARN corrupt comment (raw \\x bytes) for IP ${ip:-unknown} - manual cleanup needed: $line"
  done < <(grep -E '#.*\\x[0-9a-fA-F]{2}' "$file" 2>/dev/null)
}

# ---- selftest ----
if [ "${1:-}" = "--selftest" ]; then
  FIX=$(mktemp /tmp/ufwlib-test.XXXXXX)
  cat > "$FIX" <<'EOF'
Status: active

To                         Action      From
--                         ------      ----
Anywhere                   DENY IN     1.2.3.4              # oc-ban 2026-10-08 conn
Anywhere                   DENY IN     5.6.7.8              # oc-auto 2026-09-29
Anywhere                   DENY IN     9.9.9.9              # oc-ban-260928
Anywhere                   DENY IN     8.8.8.8              # flood
Anywhere                   DENY IN     7.7.7.7
Anywhere                   ALLOW IN    203.0.113.10
22/tcp (OpenSSH)           ALLOW IN    Anywhere
Anywhere (v6)              DENY IN     dead:beef::1 (v6)
Anywhere                   DENY IN     300.1.1.1            # invalid octet
Anywhere                   DENY        4.4.4.4              # plain-status format
Anywhere                   DENY IN     4.4.4.4              # verbose format, same ip
Anywhere                   DENY OUT    6.6.6.6              # outbound: not a ban
Anywhere                   DENY IN     6.6.6.6              # but inbound is
EOF
  parse_ufw_status "$FIX"; rc=0; rm -f "$FIX"
  for want_ip in 1.2.3.4 5.6.7.8 9.9.9.9 8.8.8.8 7.7.7.7 4.4.4.4 6.6.6.6; do
    [ -n "${BANNED[$want_ip]:-}" ] || { echo "FAIL: missing $want_ip"; rc=1; }
  done
  [ "$DENY_N" = "7" ] || { echo "FAIL: DENY_N=$DENY_N want 7"; rc=1; }
  [ "${BANCMT[4.4.4.4]}" = "plain-status format" ] || { echo "FAIL: dup first-wins"; rc=1; }
  [ "${BANCMT[6.6.6.6]}" = "but inbound is" ] || { echo "FAIL: OUT exclusion"; rc=1; }
  [ "${BANCMT[1.2.3.4]}" = "oc-ban 2026-10-08 conn" ] || { echo "FAIL: cmt1='${BANCMT[1.2.3.4]}'"; rc=1; }
  [ -z "${BANCMT[7.7.7.7]}" ] || { echo "FAIL: cmt7 not empty"; rc=1; }
  [ "$(ban_date "${BANCMT[5.6.7.8]}")" = "2026-09-29" ] || { echo "FAIL: legacy date"; rc=1; }
  ban_date "oc-ban-260928" >/dev/null || { echo "FAIL: -YYMMDD date"; rc=1; }
  ban_date "flood" >/dev/null 2>&1 && { echo "FAIL: flood should be undated"; rc=1; }
  is_dated_ban "oc-ban 2026-10-08 conn" || { echo "FAIL: dated_ban oc-ban"; rc=1; }
  is_dated_ban "oc-reqflood 2026-10-05" || { echo "FAIL: dated_ban legacy"; rc=1; }
  is_dated_ban "oc-ban-260928" || { echo "FAIL: dated_ban yymmdd"; rc=1; }
  is_dated_ban "flood" && { echo "FAIL: flood is dated_ban"; rc=1; }
  is_dated_ban "oc-audit 2026-10-03" && { echo "FAIL: oc-audit is dated_ban"; rc=1; }
  # regression 2026-10-21: tagged-but-undated comments must be skipped,
  # not kill the shell (unset local under set -u via is_dated_ban path)
  is_dated_ban "oc-ban conn" && { echo "FAIL: undated tag oc-ban conn is dated_ban"; rc=1; }
  is_dated_ban "oc-warden manual" && { echo "FAIL: undated tag oc-warden manual is dated_ban"; rc=1; }
  is_dated_ban "oc-auto " && { echo "FAIL: undated tag oc-auto+space is dated_ban"; rc=1; }
  ban_date "oc-ban conn" >/dev/null 2>&1 && { echo "FAIL: undated tag should not parse"; rc=1; }
  [ "$(ban_date "oc-ban conn")" = "" ] || { echo "FAIL: undated tag should print empty"; rc=1; }
  # regression 2026-10-21: bs_corrupt_scan must flag raw \xNN comment bytes
  # (corrupted user.rules hex) and extract the right IP
  FIX2=$(mktemp /tmp/ufwlib-test.XXXXXX)
  printf 'Anywhere                   DENY IN     9.9.9.8              # oc-ban 2022\\xd3 bad\n' > "$FIX2"
  scan_out=$(bs_corrupt_scan "$FIX2"); rm -f "$FIX2"
  [[ "$scan_out" == *"corrupt comment"*"9.9.9.8"* ]] || { echo "FAIL: corrupt scan missed \\x comment: '$scan_out'"; rc=1; }
  FIX3=$(mktemp /tmp/ufwlib-test.XXXXXX)
  printf 'Anywhere                   DENY IN     9.9.9.7              # oc-ban 2026-10-17 req\n' > "$FIX3"
  scan_out=$(bs_corrupt_scan "$FIX3"); rm -f "$FIX3"
  [ -z "$scan_out" ] || { echo "FAIL: corrupt scan false-positive on clean comment: '$scan_out'"; rc=1; }
  HIST=$(mktemp /tmp/ufwlib-hist.XXXXXX)
  BAN_HISTORY="$HIST" bs_history_append BANNED 1.2.3.4 "(9 conns) [oc-ban 2026-10-08 conn]" "2026-10-08 12:00:00" || { echo "FAIL: history append rc"; rc=1; }
  BAN_HISTORY="$HIST" bs_history_append EXPIRED 1.2.3.4 "(banned 2026-10-08, >30d)" "2026-11-07 12:00:00" || { echo "FAIL: history append rc2"; rc=1; }
  [ "$(wc -l < "$HIST")" = "2" ] || { echo "FAIL: history line count"; rc=1; }
  IFS=$'\t' read -r hts hact hip hdet < <(head -1 "$HIST")
  [ "$hts" = "2026-10-08 12:00:00" ] && [ "$hact" = "BANNED" ] && [ "$hip" = "1.2.3.4" ] || { echo "FAIL: history fields"; rc=1; }
  [ "$hdet" = "(9 conns) [oc-ban 2026-10-08 conn]" ] || { echo "FAIL: history detail"; rc=1; }
  rm -f "$HIST"
  [ $rc = 0 ] && echo "ufwlib selftest: OK ($DENY_N banned parsed)"
  exit $rc
fi
