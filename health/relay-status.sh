#!/bin/bash
# relay-status.sh - one-shot relay health panel for terminal watch.
#
# Reads a shell config file with one or two relay definitions plus optional
# shared services (web-of-trust, iprepd, archivers, bans, LLM/bunker probes).
# Intended for: watch -c -n 30 ./relay-status.sh
# Exit code is always 0 (watch-friendly). The state file enables per-run deltas.
#
# Config lookup order:
#   --config PATH
#   $RELAY_STATUS_CONFIG
#   ./relay-status.conf
#   directory of the invoked path (symlink or script)
#   ${XDG_CONFIG_HOME:-~/.config}/relay-ops/relay-status.conf
#   real script directory
#
# Example config: configs/relay-status.example.conf

CONFIG=""
while [ $# -gt 0 ]; do
  case "$1" in
    --config) CONFIG="${2:-}"; shift 2 ;;
    --config=*) CONFIG="${1#--config=}"; shift ;;
    -h|--help)
      cat <<'EOF'
relay-status.sh - one-shot relay health panel for terminal watch.

Usage: relay-status.sh [--config PATH]

Config lookup: --config, $RELAY_STATUS_CONFIG, ./relay-status.conf,
directory of the invoked path, ~/.config/relay-ops/relay-status.conf,
real script directory. See health/README.md and
configs/relay-status.example.conf for the configuration variables.

Output is colored for `watch -c -n 30 ./relay-status.sh`; exit code is 0.
EOF
      exit 0 ;;
    *) echo "relay-status: unknown argument: $1" >&2; exit 2 ;;
  esac
done

INVOKE_DIR=$(pwd)
INVOKE_SCRIPT_DIR=$(cd "$(dirname "$0")" 2>/dev/null && pwd)
SCRIPT_REAL=$(readlink -f "$0" 2>/dev/null || printf '%s' "$0")
SCRIPT_DIR=$(cd "$(dirname "$SCRIPT_REAL")" 2>/dev/null && pwd)

if [ -z "$CONFIG" ]; then
  CONFIG="${RELAY_STATUS_CONFIG:-}"
fi
if [ -z "$CONFIG" ]; then
  XDG_CFG="${XDG_CONFIG_HOME:-$HOME/.config}/relay-ops/relay-status.conf"
  for c in \
    "$INVOKE_DIR/relay-status.conf" \
    "$INVOKE_SCRIPT_DIR/relay-status.conf" \
    "$XDG_CFG" \
    "$SCRIPT_DIR/relay-status.conf"; do
    if [ -f "$c" ] && [ -r "$c" ]; then CONFIG="$c"; break; fi
  done
fi
if [ -z "$CONFIG" ] || [ ! -r "$CONFIG" ]; then
  echo "relay-status: no readable config found." >&2
  echo "Copy configs/relay-status.example.conf to ./relay-status.conf and edit it," >&2
  echo "or pass --config PATH / set RELAY_STATUS_CONFIG." >&2
  exit 1
fi

# ---- tunable defaults (override in the config file) ----
WIDTH=${RELAY_STATUS_WIDTH:-160}
PY="python3"
PROBE_DIR="$SCRIPT_DIR"
PROBE_TIMEOUT=3
HTTP_WARN_SEC=2
SELF_SKIP=0
READ_SKIP=0
BACKLOG_CAP=512
BACKLOG_WARN=30
BACKLOG_CRIT=300
CLOSEWAIT_WARN=300
CLOSEWAIT_CRIT=2000
LOG_WARN_MB=1024
FLOOD_LOG_WARN_MB=200
WAVE_WARN_RATE=100
WAVE_WARN_IPS=10
PLUGIN_UP_WARN=120
PLUGIN_IERR_WARN=1
PLUGIN_IERR_CRIT=3
HB_WARN=60
HB_CRIT=600
STALL_WARN=30
STALL_CRIT=300
FEED_ANON_WARN_KB=4194304
FEED_GROW_WARN_BPH=1000000000
FEED_GROW_CRIT_BPH=5000000000
FEED_GROW_FLAT_E=50000
FEED_MAP_WARN_PCT=75
FEED_MAP_CRIT_PCT=90
MUX_HIST_DOWN_WARN=10
MUX_HIST_DOWN_CRIT=100
DELQ_WARN_BYTES=1048576
DELQ_STALL_S=300
CONN_CAP_DEFAULT=70
CONN_CAP_WARN_IPS=20
NIC_WARN_PCT=80
NIC_CRIT_PCT=95
CT_WARN_PCT=80
CT_CRIT_PCT=95
MEM_WARN_PCT=85
MEM_CRIT_PCT=95
SWAP_WARN_PCT=50
SWAP_CRIT_PCT=90
DISK_WARN_PCT=80
DISK_CRIT_PCT=90
BANS_WARN_HOUR=50
BAN_LOOP_STALE_S=300
CERT_WARN_DAYS=14
CERT_CRIT_DAYS=3
ARCHIVER_STALE_S=900
WOT_STALE_WARN=900
WOT_STALE_CRIT=3600
LLM_FAIL_WARN=2
BUNKER_FAIL_WARN=2
LLM_PROBE_EVERY=${RELAY_STATUS_LLM_EVERY:-180}
FRONT_PORT=443
DISK_PATH="/"
NET_IF=""
NET_BW=1
ENABLE_BANS=0
ENABLE_TLS=0
ENABLE_IPREP=0
ENABLE_WOT=0
STATS_PREFIX="relay-status"
R1_ENABLED=0
R2_ENABLED=0

# ---- load config ----
. "$CONFIG"

# ---- derived values ----
: "${BASE:=$HOME/.local/state/relay-ops}"
LOG_DIR=${LOG_DIR:-$BASE/logs}
STATE=${STATE:-$LOG_DIR/.relay-status.state}
STATS_DIR=${STATS_DIR:-$LOG_DIR/stats}
LLM_PSTATE=${LLM_PSTATE:-$LOG_DIR/.llm-probe.state}
LLM_CACHE=${LLM_CACHE:-$LOG_DIR/.llm-probe.out}
BUNKER_PSTATE=${BUNKER_PSTATE:-$LOG_DIR/.bunker-probe.state}
BAN_LOG=${BAN_LOG:-$LOG_DIR/flood-ban.log}
BANSUITE_CONFIG=${BANSUITE_CONFIG:-$BASE/bansuite.conf}
mkdir -p "$LOG_DIR" "$STATS_DIR" 2>/dev/null
WSTATS=${WSTATS:-$PROBE_DIR/warden-stats.py}
SELFTEST=${SELFTEST:-$PROBE_DIR/relay-selftest.py}
READPROBE=${READPROBE:-$PROBE_DIR/relay-readprobe.py}
LLMPROBE=${LLMPROBE:-$PROBE_DIR/relay-llmprobe.py}
BUNKERPROBE=${BUNKERPROBE:-$PROBE_DIR/relay-bunkerprobe.py}
LLOG="${R1_LOG:-}"
MLOG="${R2_LOG:-}"
LFLD="${R1_FLOOD_LOG:-}"
LSTRK="${R1_STRIKES_LOG:-}"
WFLD="${R2_FLOOD_LOG:-}"
WSTRK="${R2_STRIKES_LOG:-}"
WOT_UNIT=${WOT_UNIT:-build_wot}
IPREP_UNIT=${IPREP_UNIT:-iprepd}

if [ "$R1_ENABLED" != "1" ]; then
  echo "relay-status: config $CONFIG must set R1_ENABLED=1" >&2
  exit 1
fi
for slot in 1 2; do
  en="R${slot}_ENABLED"
  [ "${!en}" = "1" ] || continue
  for key in ID NAME URL PORT LOG WARDEN_DB FEED_DB DISCERN_DB STRFRY_DB WARDEN_TOML CWD; do
    vn="R${slot}_${key}"
    if [ -z "${!vn:-}" ]; then echo "relay-status: missing $vn in $CONFIG" >&2; exit 1; fi
  done
  idv="R${slot}_ID"; rid="${!idv}"
  case "$rid" in
    *[!A-Za-z0-9_]*) echo "relay-status: R${slot}_ID must match [A-Za-z0-9_]+" >&2; exit 1 ;;
  esac
done

# optional component defaults per slot
for slot in 1 2; do
  en="R${slot}_ENABLED"
  [ "${!en}" = "1" ] || continue
  vn="R${slot}_RL_WARN"; [ -n "${!vn:-}" ] || eval "R${slot}_RL_WARN=100"
  vn="R${slot}_SH_WARN"; [ -n "${!vn:-}" ] || eval "R${slot}_SH_WARN=10"
  vn="R${slot}_HAS_MUX"; [ -n "${!vn:-}" ] || eval "R${slot}_HAS_MUX=0"
  vn="R${slot}_METRICS_URL"; [ -n "${!vn:-}" ] || eval "R${slot}_METRICS_URL=http://127.0.0.1:\$R${slot}_PORT/metrics"
  vn="R${slot}_RELAY_UNIT"; [ -n "${!vn:-}" ] || eval "R${slot}_RELAY_UNIT=relay.service"
  vn="R${slot}_DISCERND_UNIT"; [ -n "${!vn:-}" ] || eval "R${slot}_DISCERND_UNIT=discernd.service"
done

# optional LLM / bunker endpoints: direct config wins, else read from discern.toml
llm_base="${LLM_BASE_URL:-}"; llm_model="${LLM_MODEL:-}"; bunker_url="${BUNKER_URL:-}"
if [ -z "$llm_base" ] || [ -z "$llm_model" ] || [ -z "$bunker_url" ]; then
  for _cfg in "${DISCERN_TOMLS[@]}"; do
    [ -f "$_cfg" ] || continue
    if [ -z "$llm_base" ]; then
      llm_base=$(sed -n 's/^[[:space:]]*llm_base_url[[:space:]]*=[[:space:]]*"\([^"]*\)".*/\1/p' "$_cfg" 2>/dev/null | head -1)
    fi
    if [ -z "$llm_model" ]; then
      llm_model=$(sed -n 's/^[[:space:]]*llm_model[[:space:]]*=[[:space:]]*"\([^"]*\)".*/\1/p' "$_cfg" 2>/dev/null | head -1)
    fi
    if [ -z "$bunker_url" ]; then
      bunker_url=$(sed -n 's/^[[:space:]]*bunker_url[[:space:]]*=[[:space:]]*"\([^"]*\)".*/\1/p' "$_cfg" 2>/dev/null | head -1)
    fi
  done
fi
llm_fail_streak=0
if [ -f "$LLM_PSTATE" ]; then read -r llm_fail_streak < "$LLM_PSTATE" 2>/dev/null; fi
case "$llm_fail_streak" in ''|*[!0-9]*) llm_fail_streak=0 ;; esac
bunker_fail_streak=0
if [ -f "$BUNKER_PSTATE" ]; then read -r bunker_fail_streak < "$BUNKER_PSTATE" 2>/dev/null; fi
case "$bunker_fail_streak" in ''|*[!0-9]*) bunker_fail_streak=0 ;; esac
bunker_token="${BUNKER_TOKEN:-}"
if [ -z "$bunker_token" ]; then
  for _envf in "${BUNKER_ENV_FILES[@]}"; do
    [ -r "$_envf" ] || continue
    bunker_token=$(sed -n 's/^BUNKER_TOKEN=//p' "$_envf" 2>/dev/null | head -1 | tr -d '"'\''\r')
    [ -n "$bunker_token" ] && break
  done
fi

G=$'\e[32m'; Y=$'\e[33m'; R=$'\e[1;37;41m'; N=$'\e[0m'; D=$'\e[38;5;245m'
C=$'\e[1;38;5;208m'; B=$'\e[1;38;5;141m'; M=$'\e[1;38;5;37m'; I=$'\e[38;5;37m'; CR=$'\e[1;31m'; SEP=$'\e[38;5;240m'

crit=0; warn=0
warn_msgs=()
crit_msgs=()
if [ -t 1 ]; then
  WIDTH=${RELAY_STATUS_WIDTH:-${COLUMNS:-$WIDTH}}
fi
case "$WIDTH" in ''|*[!0-9]*) WIDTH=160 ;; esac
[ "$WIDTH" -gt 180 ] && WIDTH=180
[ "$WIDTH" -lt 80 ] && WIDTH=80
row_all=""; row_has_ok=0; cur_grp=""; cur_grp_color="$B"
grp_emit() {
  [ -n "$cur_grp" ] || return 0
  printf '  %s▸ %s%s\n' "$cur_grp_color" "$cur_grp" "$N"
  cur_grp=""
}
grp() { # grp <title> [color]
  flush_rows
  cur_grp="$1"; cur_grp_color="${2:-$B}"
}
flush_rows() {
  [ -n "$row_all" ] || return 0
  local body
  body=$(printf '%s' "$row_all" | fold -s -w "$WIDTH" | sed '2,$s/^/       /')
  body=${body// | / $SEP|$N }
  if [ "$row_has_ok" = "1" ]; then
    printf '%s[ OK ]%s %s\n' "$G" "$N" "$body"
  else
    printf '%s[INFO]%s %s%s%s\n' "$I" "$N" "$D" "$body" "$N"
  fi
  row_all=""; row_has_ok=0
}
line() { # line <status ok|warn|crit|info> <text...>
  local s="$1"; shift
  case "$s" in
    ok)   grp_emit; row_all="${row_all:+$row_all | }$*"; row_has_ok=1 ;;
    info) grp_emit; row_all="${row_all:+$row_all | }$*" ;;
    warn) flush_rows; grp_emit; printf '%s[WARN]%s %s%s%s\n' "$Y" "$N" "$Y" "$*" "$N"; warn=$((warn+1)); warn_msgs+=("$*") ;;
    crit) flush_rows; grp_emit; printf '%s[CRIT]%s %s%s%s\n' "$R" "$N" "$CR" "$*" "$N"; crit=$((crit+1)); crit_msgs+=("$*") ;;
  esac
}
sect() { flush_rows; cur_grp=""; printf '\n%s━━ %s ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━%s\n' "${2:-$C}" "$1" "$N"; }
sect_sp() { flush_rows; cur_grp=""; printf '\n%s━━ %s ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━%s\n' "${2:-$C}" "$1" "$N"; }
short_up() { local u="$1"; case "$u" in *-*) printf '%s' "${u%:*}";; *:*:*) printf '%s' "${u%:*}";; *) printf '%s' "$u";; esac; }
gb() { awk -v b="${1:-0}" 'BEGIN{printf "%.1fG", b/1e9}'; }
rss_gb() { awk -v k="${1:-0}" 'BEGIN{printf "%.1fG", k/1048576}'; }
kfmt() { awk -v n="${1:-0}" 'BEGIN{if(n>=1000) printf "%.1fk", n/1000; else printf "%d", n}'; }
ms() { awk -v s="${1:-0}" 'BEGIN{printf "%.0fms", s*1000}'; }
bwmb() { awk -v b="${1:-0}" 'BEGIN{printf "%.1fMB/s", b/1e6}'; }

# strike summary, folded into the feed-seq line when present.
strikes_info() { # $1=strikes log -> "strikes N (Xs)" (empty if absent)
  local f="$1" s24 last_age n
  [ -f "$f" ] || return 0
  n=$(date +%s)
  s24=$(awk -v n="$n" '$NF > n-86400' "$f" 2>/dev/null | wc -l)
  last_age=$(tail -1 "$f" 2>/dev/null | awk -v n="$n" '{print n-$4}')
  printf 'strikes %s' "$s24"
  [ -n "$last_age" ] && printf ' (%ss)' "$last_age"
}

# render one relay-readprobe.py result. A completed REQ is
# OK unless it returned nothing or is slow; connect/protocol failures CRIT.
read_line() { # read_line <probe-output>
  local out="$1" tag first n total rate bytes bps bps_txt
  case "$out" in
    ok\ first=*)
      read -r tag first n total rate bytes bps _ <<< "$out"
      first=${first#first=}; n=${n#n=}; total=${total#total=}; rate=${rate#rate=}
      bps=${bps#bps=}
      bps_txt=""
      case "$bps" in
        ''|*[!0-9]*) ;;
        *) if [ "$bps" -gt 0 ]; then bps_txt=" $(bwmb "$bps")"; fi ;;
      esac
      if [ "$n" -eq 0 ]; then
        line warn "read 0 events ${total}ms (empty result?)"
      elif [ "$first" -ge 1000 ] || [ "$rate" -lt 300 ]; then
        line warn "read slow ${first}ms ${n}/${total}ms ${rate}/s${bps_txt}"
      else
        line ok "read ${first}ms ${n}/${total}ms ${rate}/s${bps_txt}"
      fi
      ;;
    fail*) line crit "read FAILED: ${out#fail }" ;;
    *) line crit "read: helper produced no result (check $READPROBE)" ;;
  esac
}


# strfry /metrics histograms. p95 is the first cumulative
# bucket reaching 95% of _count; displayed in ms. Missing/empty = empty.
metric_p95_ms() { # $1=metrics text $2=metric name
  printf '%s\n' "$1" | awk -v m="$2" '
    index($1, m "_bucket{") == 1 {
      line = $0
      sub(/^.*le="/, "", line)
      sub(/".*$/, "", line)
      n++
      les[n] = line
      c[n] = $2 + 0
    }
    $1 == m "_count" { total = $2 + 0 }
    END {
      if (total <= 0) { print "n/a"; exit }
      th = total * 0.95
      p = "+Inf"
      for (i = 1; i <= n; i++) if (c[i] >= th) { p = les[i]; break }
      if (p == "+Inf") print ">5000"
      else printf "%.0f", p * 1000
    }'
}

metric_counter() { # $1=metrics text $2=exact metric key -> value
  printf '%s\n' "$1" | awk -v k="$2" '$1 == k { print $2; exit }'
}

render_writer_metrics() { # $1=metrics text
  local m="$1" p w b
  p=$(metric_p95_ms "$m" nostr_writer_plugin_seconds)
  [ "$p" = "n/a" ] && return 0
  w=$(metric_p95_ms "$m" nostr_writer_write_seconds)
  b=$(printf '%s\n' "$m" | awk '$1 == "nostr_writer_batch_msgs_last" { print $2; exit }')
  line info "writer p95 ${p}/${w}ms b${b:-?}"
}

render_fanout_stats() { # $1=mode $2=ing $3=per $4=glb $5=att $6=drop_s $7=pauses $8=bans $9=overflow $10=near $11=win_ov $12=win_drop_s $13=win_pauses $14=win_bans $15=win_near $16=top_ratio $17=top_ip
  [ -n "${1:-}" ] || return 0
  local mode="$1" ing="$2" per="$3" glb="$4" att="$5" drop_s="$6" pauses="$7" bans="$8" ov="$9" near="${10}" wov="${11}" wdrop="${12}" wpau="${13}" wban="${14}" wnear="${15}" tratio="${16}" tip="${17}"
  local warn_drop="${FANOUT_WARN_DROP_S:-1000}" warn_ov="${FANOUT_WARN_OVERFLOW:-50000}"
  if [ "$mode" = "observe" ]; then
    if [ "${wban:-0}" -gt 0 ] || [ "${wpau:-0}" -gt 0 ] || [ "${wov:-0}" -gt 0 ] || [ "${wdrop:-0}" -gt 0 ] || [ "${wnear:-0}" -gt 0 ]; then
      line info "fanout observe shadow would-drop max ${wdrop:-0}/s sum_overflow ${wov:-0} frames pauses ${wpau:-0} bans ${wban:-0} near ${wnear:-0} (no live drops)"
    else
      line ok "fanout observe att ${att:-0}/s budget ${per:-0}/${glb:-0} clean"
    fi
  elif [ "${wban:-0}" -gt 0 ]; then
    line crit "fanout enforce bans ${wban} in window (pauses ${wpau:-0})"
  elif [ "${wpau:-0}" -gt 0 ] || [ "${wov:-0}" -ge "$warn_ov" ] || [ "${wdrop:-0}" -ge "$warn_drop" ] || [ "${wnear:-0}" -gt 0 ]; then
    line warn "fanout enforce maxdrop ${wdrop:-0}/s sum_overflow ${wov:-0} frames pauses ${wpau:-0} near ${wnear:-0}"
  elif [ "${wov:-0}" -gt 0 ] || [ "${wdrop:-0}" -gt 0 ]; then
    line info "fanout enforce maxdrop ${wdrop:-0}/s sum_overflow ${wov:-0} frames (below warn threshold)"
  else
    line ok "fanout enforce att ${att:-0}/s budget ${per:-0}/${glb:-0} clean"
  fi
  if awk -v r="${tratio:-0}" 'BEGIN{exit !(r>0.8)}'; then
    line warn "fanout top IP ${tip:-?} ratio ${tratio} of per-IP budget"
  fi
}

# distributed write-flood visibility. Counts per-IP policy
# rejections in the last 60s so a wave is visible even when no single IP
# crosses the ban threshold. Display only, not an enforcement rule.
wave_stats() { # $1=log -> "rate|distinct"
  local lg="$1"
  [ -f "$lg" ] || { printf '0|0'; return; }
  tail -c 8000000 "$lg" 2>/dev/null | awk -v now="$(date +%s)" '
    /write policy blocked/ && / ip=/ {
      t = mktime(substr($1,1,4)" "substr($1,6,2)" "substr($1,9,2)" "substr($2,1,2)" "substr($2,4,2)" "substr($2,7,2))
      if (t < now-60) next
      line = $0
      sub(/^.* ip=/, "", line)
      if (line ~ /^\[/) sub(/\]: .*$/, "]", line)
      else sub(/: .*$/, "", line)
      if (line == "") next
      c[line]++; n++
    }
    END {
      d = 0
      for (ip in c) d++
      printf "%d|%d\n", int(n/60), d
    }'
}

# ========================= gather =========================

# ---- processes (cwd-filtered so strays from builds/tests never match) ----
cwd_pids() { local w="${1:-}"; [ "$w" != "/" ] && w="${w%/}"; shift; local p; for p in "$@"; do
  [ "$(readlink /proc/$p/cwd 2>/dev/null)" = "$w" ] && echo $p; done; }
pid_pattern() { # $1=pgrep -f regex -> first pid
  [ -n "$1" ] || return 0
  pgrep -f "$1" 2>/dev/null | head -1
}
pid_cwd_proc() { # $1=cwd $2=process name -> first pid matching cwd
  local w="$1" n="$2"
  [ -n "$w" ] && [ -n "$n" ] || return 0
  cwd_pids "$w" $(pgrep -x "$n" 2>/dev/null) | head -1
}

R1_PID=""; R2_PID=""; R2H_PID=""; R2MUX_PID=""; R2MUX_ENABLED=""; R2MUX_HAS_HIST=0; R2JAN_PID=""
R1WARDEN_PID=""; R2WARDEN_PID=""; R1DISC_PID=""; R2DISC_PID=""; WOT_PID=""

if [ "${R1_RELAY_PGREP:-}" ]; then
  R1_PID=$(pid_pattern "$R1_RELAY_PGREP")
else
  R1_PID=$(pid_cwd_proc "$R1_CWD" "${R1_RELAY_PROC:-strfry}")
fi
R1WARDEN_PID=$(cwd_pids "$R1_CWD" $(pgrep -x warden 2>/dev/null) | head -1)
R1DISC_PID=$(cwd_pids "$R1_CWD" $(pgrep -f 'discernd.py' 2>/dev/null) | head -1)

if [ "$R2_ENABLED" = "1" ]; then
  if [ "${R2_RELAY_PGREP:-}" ]; then
    R2_PID=$(pid_pattern "$R2_RELAY_PGREP")
  else
    R2_PID=$(pid_cwd_proc "$R2_CWD" "${R2_RELAY_PROC:-strfry}")
  fi
  R2WARDEN_PID=$(cwd_pids "$R2_CWD" $(pgrep -x warden 2>/dev/null) | head -1)
  R2DISC_PID=$(cwd_pids "$R2_CWD" $(pgrep -f 'discernd.py' 2>/dev/null) | head -1)
  if [ "${R2_HAS_MUX:-0}" = "1" ]; then
    R2H_PID=$(pid_pattern "${R2_HIST_PGREP:-}")
    R2MUX_PID=$(pid_pattern "${R2_MUX_PGREP:-}")
    R2MUX_ENABLED=$(systemctl --user is-enabled "${R2_MUX_UNIT:-relaymux.service}" 2>/dev/null)
    R2MUX_HAS_HIST=0
    if [ -n "$R2MUX_PID" ]; then
      case " $(ps -o args= -p "$R2MUX_PID" 2>/dev/null) " in
        *" --hist "*) R2MUX_HAS_HIST=1 ;;
      esac
    fi
    R2JAN_PID=$(pid_pattern "${R2_JAN_PGREP:-}")
  fi
fi

if [ "$ENABLE_WOT" = "1" ] && [ -n "${WOT_CWD:-}" ]; then
  WOT_PID=$(cwd_pids "$WOT_CWD" $(pgrep -f "${WOT_PGREP:-build_wot.py}" 2>/dev/null) | head -1)
fi

pid_up() { [ -n "$1" ] && ps -o etime= -p "$1" | tr -d ' '; }
pid_cpu() { [ -n "$1" ] && ps -o %cpu= -p "$1" | tr -d ' '; }
pid_exe() { # $1=pid -> executable basename (empty if no pid)
  local p="$1" e
  [ -n "$p" ] || return 0
  e=$(readlink "/proc/$p/exe" 2>/dev/null)
  e=${e% (deleted)}
  printf '%s' "${e##*/}"
}
R1_EXE=$(pid_exe "$R1_PID")
R2_EXE=$(pid_exe "$R2_PID")
R2H_EXE=$(pid_exe "$R2H_PID")
R1_UP=$(pid_up "$R1_PID");  R1_CPU=$(pid_cpu "$R1_PID")
R2_UP=$(pid_up "$R2_PID");  R2_CPU=$(pid_cpu "$R2_PID")
R2H_UP=$(pid_up "$R2H_PID"); R2H_CPU=$(pid_cpu "$R2H_PID")
R2MUX_UP=$(pid_up "$R2MUX_PID"); R2MUX_CPU=$(pid_cpu "$R2MUX_PID")
R2JAN_UP=$(pid_up "$R2JAN_PID")
R1W_UP=$(pid_up "$R1WARDEN_PID"); R2W_UP=$(pid_up "$R2WARDEN_PID")
R1D_UP=$(pid_up "$R1DISC_PID");  R2D_UP=$(pid_up "$R2DISC_PID")
WOT_UP=$(pid_up "$WOT_PID"); WOT_CPU=$(pid_cpu "$WOT_PID")

# ---- HTTP front checks ----
# Optional RESOLVE_IP pins the probe to the local front IP (DNS-proof).
http_probe() { # $1=url $2=optional resolve ip
  local url="$1" ip="${2:-}" host extra=()
  [ -n "$url" ] || { printf '000:0'; return; }
  if [ -n "$ip" ]; then
    host=$(printf '%s' "$url" | sed -E 's#^[a-z]+://##; s#/.*$##; s#:.*$##')
    extra=(--resolve "${host}:${FRONT_PORT}:${ip}")
  fi
  curl -s -o /dev/null -w '%{http_code}:%{time_total}' --max-time 4 "${extra[@]}" "$url" 2>/dev/null
}
http1=$(http_probe "$R1_URL" "${R1_RESOLVE_IP:-}")
if [ "$R2_ENABLED" = "1" ]; then
  http2=$(http_probe "$R2_URL" "${R2_RESOLVE_IP:-}")
else
  http2="000:0"
fi

# ---- strfry writer/ingester Prometheus metrics (local) ----
R1MET=""; R2MET=""
[ -n "$R1_PID" ] && R1MET=$(curl -s --max-time 2 "${R1_METRICS_URL}" 2>/dev/null)
[ -n "$R2_PID" ] && R2MET=$(curl -s --max-time 2 "${R2_METRICS_URL}" 2>/dev/null)
l_sent=$(metric_counter "$R1MET" 'nostr_relay_messages_total{verb="EVENT"}')
m_sent=$(metric_counter "$R2MET" 'nostr_relay_messages_total{verb="EVENT"}')
l_sent_bytes=$(metric_counter "$R1MET" 'nostr_relay_bytes_sent_total')
m_sent_bytes=$(metric_counter "$R2MET" 'nostr_relay_bytes_sent_total')
case "$l_sent" in ''|*[!0-9]*) l_sent="";; esac
case "$m_sent" in ''|*[!0-9]*) m_sent="";; esac
case "$l_sent_bytes" in ''|*[!0-9]*) l_sent_bytes="";; esac
case "$m_sent_bytes" in ''|*[!0-9]*) m_sent_bytes="";; esac

# ---- optional mux metrics / kind-5 deletion queue ----
R2MUXMET=""
if [ "${R2_HAS_MUX:-0}" = "1" ] && [ -n "$R2MUX_PID" ] && [ -n "${R2_MUX_METRICS_URL:-}" ]; then
  R2MUXMET=$(curl -s --max-time 2 "$R2_MUX_METRICS_URL" 2>/dev/null)
fi
mux_metric() { [ -n "$R2MUXMET" ] && awk -v k="$1" '$1==k{print $2; exit}' <<<"$R2MUXMET"; }
mx_hist_ev=$(mux_metric relaymux_events_hist_total); mx_hist_ev=${mx_hist_ev:-0}
mx_hist_skip=$(mux_metric relaymux_hist_skipped_total); mx_hist_skip=${mx_hist_skip:-0}
mx_hist_down=$(mux_metric relaymux_hist_unavailable_total); mx_hist_down=${mx_hist_down:-0}
mx_k5q=$(mux_metric relaymux_kind5_queued_total); mx_k5q=${mx_k5q:-0}
r2mux_rss=$(awk '/^VmRSS:/{print $2}' "/proc/$R2MUX_PID/status" 2>/dev/null); r2mux_rss=${r2mux_rss:-0}
r2mux_fds=$(ls "/proc/$R2MUX_PID/fd" 2>/dev/null | wc -l); r2mux_fds=${r2mux_fds:-0}
# relaymux_kind5_applied_total is a dead counter (janitor is a separate
# process), so the applied signal is the janitor ack offset: pending = queue
# size - ack; ack mtime is the last successful strfry delete.
DELQ_PATH="${R2_DELQ_PATH:-}"
delq_sz=0; delq_ack=0; delq_pending=0; delq_ack_mtime=0; delq_ack_age=""
if [ "${R2_HAS_MUX:-0}" = "1" ] && [ -n "$DELQ_PATH" ]; then
  delq_sz=$(stat -c %s "$DELQ_PATH" 2>/dev/null); delq_sz=${delq_sz:-0}
  delq_ack=$(cat "$DELQ_PATH.ack" 2>/dev/null); case "$delq_ack" in ''|*[!0-9]*) delq_ack=0 ;; esac
  delq_pending=$((delq_sz - delq_ack)); [ "$delq_pending" -lt 0 ] && delq_pending=0
  delq_ack_mtime=$(stat -c %Y "$DELQ_PATH.ack" 2>/dev/null); delq_ack_mtime=${delq_ack_mtime:-0}
  if [ "$delq_ack_mtime" -gt 0 ]; then
    delq_ack_age=$(( $(date +%s) - delq_ack_mtime )); [ "$delq_ack_age" -lt 0 ] && delq_ack_age=0
  fi
fi

# ---- optional web-of-trust builder ----
WOT_DB="${WOT_DB:-}"
WOT_RS=$(awk '/^VmRSS:/{print $2}' "/proc/$WOT_PID/status" 2>/dev/null); WOT_RS=${WOT_RS:-0}
wot_sz=$(stat -c %s "$WOT_DB/data.mdb" 2>/dev/null); wot_sz=${wot_sz:-0}
wot_mtime=$(stat -c %Y "$WOT_DB/data.mdb" 2>/dev/null); wot_mtime=${wot_mtime:-0}
wot_age=""
if [ "$wot_mtime" -gt 0 ]; then
  wot_age=$(( $(date +%s) - wot_mtime )); [ "$wot_age" -lt 0 ] && wot_age=0
fi
if [ -n "$wot_age" ]; then wot_age_disp="$(( wot_age / 60 ))m"; else wot_age_disp="n/a"; fi
wot_entries=""; wot_reader=0
if [ "$ENABLE_WOT" = "1" ] && [ -d "$WOT_DB" ] && [ -f "$WSTATS" ]; then
  eval "$("$PY" "$WSTATS" --discern "" --feed "" --wot-db "$WOT_DB" 2>/dev/null)"
  wot_entries=${wot_entries:-""}; wot_reader=${wot_reader_cleared:-0}
fi
case "$wot_entries" in ''|*[!0-9]*) wot_entries="" ;; esac
case "$wot_reader" in ''|*[!0-9]*) wot_reader=0 ;; esac
wot_ent_disp="n/a"; [ -n "$wot_entries" ] && wot_ent_disp=$(kfmt "$wot_entries")
wot_db_disp=$(awk -v b="$wot_sz" 'BEGIN{ if (b >= 1073741824) printf "%.1fG", b/1073741824; else printf "%.0fM", b/1048576 }')
wot_err=0
if [ -n "$WOT_PID" ]; then
  wot_err=$(journalctl --user -u "$WOT_UNIT" --since '15 min ago' -p warning --no-pager -q 2>/dev/null | wc -l)
  case "$wot_err" in ''|*[!0-9]*) wot_err=0 ;; esac
fi

# ---- sockets ----
lbl=$(ss -tln "( sport = :${R1_PORT} )" 2>/dev/null | tail -1 | awk '{print $2}')
lcw=$(ss -tan state close-wait "( sport = :${R1_PORT} )" 2>/dev/null | wc -l)
lest=$(ss -tn state established "( sport = :${R1_PORT} )" 2>/dev/null | wc -l)
est443=$(ss -tn state established "( sport = :${FRONT_PORT} )" 2>/dev/null | wc -l)
mbl=""; mcw=0; mest=0; mhest=0
if [ "$R2_ENABLED" = "1" ]; then
  mbl=$(ss -tln "( sport = :${R2_PORT} )" 2>/dev/null | tail -1 | awk '{print $2}')
  mcw=$(ss -tan state close-wait "( sport = :${R2_PORT} )" 2>/dev/null | wc -l)
  mest=$(ss -tn state established "( sport = :${R2_PORT} )" 2>/dev/null | wc -l)
  if [ "${R2_HAS_MUX:-0}" = "1" ] && [ -n "${R2_HIST_PORT:-}" ]; then
    mhest=$(ss -tn state established "( sport = :${R2_HIST_PORT} )" 2>/dev/null | wc -l)
  fi
fi
case "$lbl" in ''|*[!0-9]*) lbl=""; ;; esac   # header-only output = not listening
case "$mbl" in ''|*[!0-9]*) mbl=""; ;; esac

# ---- flood stats (log-based, state-file deltas) ----
# Serialize the whole state read/modify/write cycle across panel instances.
if ! exec {state_lock_fd}>"$STATE.lock" || ! flock -x "$state_lock_fd"; then
  echo "relay-status: cannot lock state file $STATE" >&2
  exit 1
fi
now=$(date +%s)
last_rl=0; last_sh=0; last_rlm=0; last_shm=0; last_lins=0; last_mins=0; last_lseq=0; last_fseq=0; last_ts=0
last_lsent=0; last_msent=0; last_lsent_bytes=0; last_msent_bytes=0
last_mx_hist_down=$mx_hist_down
last_lephe=""; last_mephe=""
last_lfsz=0; last_mfsz=0; last_lentries=0; last_mentries=0; l_base_ts=0; m_base_ts=0
last_ldbsz=0; last_mdbsz=0; l_db_base_ts=0; m_db_base_ts=0
l_stall_since=""; m_stall_since=""
l_ins_stall_since=""; m_ins_stall_since=""
m_delq_since=""
last_nic_rx=0; last_nic_tx=0; last_nic_ts=0
[ -f "$STATE" ] && . "$STATE"
case "$last_lsent" in ''|*[!0-9]*) last_lsent=0;; esac
case "$last_msent" in ''|*[!0-9]*) last_msent=0;; esac
case "$last_lsent_bytes" in ''|*[!0-9]*) last_lsent_bytes=0;; esac
case "$last_msent_bytes" in ''|*[!0-9]*) last_msent_bytes=0;; esac
dt=$(( now - last_ts )); [ "$dt" -lt 1 ] && dt=1
mx_hist_down_delta=$(( mx_hist_down - ${last_mx_hist_down:-$mx_hist_down} ))
[ "$mx_hist_down_delta" -lt 0 ] && mx_hist_down_delta=0

# ---- host NIC bandwidth (shared) ----
if [ "$NET_BW" = "1" ] && [ -z "$NET_IF" ]; then
  NET_IF=$(ip -o route show default 2>/dev/null | awk '{for(i=1;i<=NF;i++) if($i=="dev"){print $(i+1); exit}}')
fi
nic_rx_bytes=""; nic_tx_bytes=""
if [ -r /proc/net/dev ]; then
  read nic_rx_bytes nic_tx_bytes <<< "$(awk -v i="${NET_IF}:" '$1==i{print $2, $10; exit}' /proc/net/dev 2>/dev/null)"
fi
case "$nic_rx_bytes" in ''|*[!0-9]*) nic_rx_bytes=0 ;; esac
case "$nic_tx_bytes" in ''|*[!0-9]*) nic_tx_bytes=0 ;; esac
case "$last_nic_rx" in ''|*[!0-9]*) last_nic_rx=0 ;; esac
case "$last_nic_tx" in ''|*[!0-9]*) last_nic_tx=0 ;; esac
case "$last_nic_ts" in ''|*[!0-9]*) last_nic_ts=0 ;; esac
NET_SPEED_MBPS=$(cat "/sys/class/net/$NET_IF/speed" 2>/dev/null)
case "$NET_SPEED_MBPS" in ''|*[!0-9]*) NET_SPEED_MBPS=0 ;; esac
nic_rx_rate=0; nic_tx_rate=0; nic_rate_ok=0
if [ "$nic_rx_bytes" -gt 0 ] && [ "$last_nic_rx" -gt 0 ] && [ "$last_nic_ts" -gt 0 ] \
   && [ "$nic_rx_bytes" -ge "$last_nic_rx" ] && [ "$nic_tx_bytes" -ge "$last_nic_tx" ]; then
  nic_dt=$(( now - last_nic_ts )); [ "$nic_dt" -lt 1 ] && nic_dt=1
  nic_rx_rate=$(( (nic_rx_bytes - last_nic_rx) / nic_dt ))
  nic_tx_rate=$(( (nic_tx_bytes - last_nic_tx) / nic_dt ))
  nic_rate_ok=1
fi
nic_rx_pct=0; nic_tx_pct=0
if [ "$nic_rate_ok" = "1" ] && [ "$NET_SPEED_MBPS" -gt 0 ]; then
  nic_rx_pct=$(( nic_rx_rate * 8 * 100 / (NET_SPEED_MBPS * 1000000) ))
  nic_tx_pct=$(( nic_tx_rate * 8 * 100 / (NET_SPEED_MBPS * 1000000) ))
fi

flood_stats() { # $1=log  -> newline-separated rl= sh= ins= ephe= szmb= top= (one per line)
  local lg="$1"
  [ -f "$lg" ] || { printf 'rl=0\nsh=0\nins=0\nephe=0\nszmb=0\ntop=\n'; return; }
  local rl sh ins ephe sz top
  rl=$(grep -ac "REQ per-IP rate-limit" "$lg" 2>/dev/null)
  sh=$(grep -ac "REQ global load-shed" "$lg" 2>/dev/null)
  ins=$(grep -ac "Inserted event" "$lg" 2>/dev/null)
  ephe=$(grep -ac "Accepted ephemeral event in RAM" "$lg" 2>/dev/null)
  sz=$(stat -c %s "$lg" 2>/dev/null)
  top=$(grep -a "REQ per-IP rate-limit" "$lg" 2>/dev/null | tail -200 | grep -oa "ip=[0-9.]*" | sort | uniq -c | sort -rn | head -1)
  printf "rl='%s'\nsh='%s'\nins='%s'\nephe='%s'\nszmb='%s'\ntop='%s'\n" "${rl:-0}" "${sh:-0}" "${ins:-0}" "${ephe:-0}" $(( ${sz:-0} / 1048576 )) "$top"
}
# Read-fanout limiter summaries/top ratios from the last 5 minutes of relay
# logs. Works for both observe (shadow) and enforce modes. Outputs shell
# assignments for eval.
fanout_log_stats() { # $1=log -> mode/ing/per/glb/att/drop_s/pauses/bans/overflow/near + win_* + top_*
  local lg="$1"
  [ -f "$lg" ] || {
    printf "mode=''\ning=''\nper=''\nglb=''\natt=''\ndrop_s=''\npauses=''\nbans=''\noverflow=''\nnear=''\nwin_ov=0\nwin_drop_s=0\nwin_pauses=0\nwin_bans=0\nwin_near=0\ntop_ratio=0\ntop_ip=''\n"
    return
  }
  tail -c 24000000 "$lg" 2>/dev/null | awk -v now="$(date +%s)" '
    function line_epoch(ts, tm) {
      return mktime(substr(ts,1,4)" "substr(ts,6,2)" "substr(ts,9,2)" "substr(tm,1,2)" "substr(tm,4,2)" "int(substr(tm,7,2)))
    }
    /READFANOUT summary/ {
      t = line_epoch($1, $2)
      if (t < now-300) next
      mode=""; ing=0; per=0; glb=0; att=0; drop_s=0; pauses=0; bans=0; ov=0; near=0
      for (i=1;i<=NF;i++) {
        if ($i ~ /^mode=/) { split($i,a,"="); mode=a[2] }
        else if ($i ~ /^ingress_s=/) { split($i,a,"="); ing=a[2]+0 }
        else if ($i ~ /^per_ip_budget_s=/) { split($i,a,"="); per=a[2]+0 }
        else if ($i ~ /^global_budget_s=/) { split($i,a,"="); glb=a[2]+0 }
        else if ($i ~ /^attempted_frames_s=/) { split($i,a,"="); att=a[2]+0 }
        else if ($i ~ /^dropped_frames_s=/) { split($i,a,"="); drop_s=a[2]+0 }
        else if ($i ~ /^pauses=/) { split($i,a,"="); pauses=a[2]+0 }
        else if ($i ~ /^bans=/) { split($i,a,"="); bans=a[2]+0 }
        else if ($i ~ /^global_overflow_frames=/) { split($i,a,"="); ov=a[2]+0 }
        else if ($i ~ /^near_notices=/) { split($i,a,"="); near=a[2]+0 }
      }
      if (prev_mode != "" && mode != prev_mode) {
        win_ov=0; win_drop_s=0; win_pauses=0; win_bans=0; win_near=0; top_ratio=0; top_ip=""
      }
      prev_mode=mode
      last_mode=mode; last_ing=ing; last_per=per; last_glb=glb; last_att=att
      last_drop_s=drop_s; last_pauses=pauses; last_bans=bans; last_ov=ov; last_near=near
      win_ov += ov; if (drop_s > win_drop_s) win_drop_s=drop_s
      win_pauses += pauses; win_bans += bans; win_near += near
    }
    /READFANOUT top / {
      t = line_epoch($1, $2)
      if (t < now-300) next
      ip=""; ratio=0
      for (i=1;i<=NF;i++) {
        if ($i ~ /^ip=/) { split($i,a,"="); ip=a[2] }
        else if ($i ~ /^ratio=/) { split($i,a,"="); ratio=a[2]+0 }
      }
      if (ratio > top_ratio) { top_ratio=ratio; top_ip=ip }
    }
    END {
      printf "mode='%s'\ning=%d\nper=%d\nglb=%d\natt=%d\ndrop_s=%d\npauses=%d\nbans=%d\noverflow=%d\nnear=%d\nwin_ov=%d\nwin_drop_s=%d\nwin_pauses=%d\nwin_bans=%d\nwin_near=%d\ntop_ratio=%.3f\ntop_ip='%s'\n",
        last_mode, last_ing, last_per, last_glb, last_att, last_drop_s, last_pauses, last_bans, last_ov, last_near,
        win_ov, win_drop_s, win_pauses, win_bans, win_near, top_ratio, top_ip
    }'
}

eval $(flood_stats "$LLOG" | sed 's/^/l_/')
eval $(flood_stats "$MLOG" | sed 's/^/m_/')
l_fan_mode=""; l_fan_ing=0; l_fan_per=0; l_fan_glb=0; l_fan_att=0; l_fan_drop_s=0; l_fan_pauses=0; l_fan_bans=0; l_fan_overflow=0; l_fan_near=0; l_fan_win_ov=0; l_fan_win_drop_s=0; l_fan_win_pauses=0; l_fan_win_bans=0; l_fan_win_near=0; l_fan_top_ratio=0; l_fan_top_ip=""
m_fan_mode=""; m_fan_ing=0; m_fan_per=0; m_fan_glb=0; m_fan_att=0; m_fan_drop_s=0; m_fan_pauses=0; m_fan_bans=0; m_fan_overflow=0; m_fan_near=0; m_fan_win_ov=0; m_fan_win_drop_s=0; m_fan_win_pauses=0; m_fan_win_bans=0; m_fan_win_near=0; m_fan_top_ratio=0; m_fan_top_ip=""
eval $(fanout_log_stats "$LLOG" | sed 's/^/l_fan_/')
eval $(fanout_log_stats "$MLOG" | sed 's/^/m_fan_/')
l_rl_rate=$(( (l_rl - last_rl) / dt ));  [ "$l_rl_rate" -lt 0 ] && l_rl_rate=0
l_sh_rate=$(( (l_sh - last_sh) / dt ));  [ "$l_sh_rate" -lt 0 ] && l_sh_rate=0
m_rl_rate=$(( (m_rl - last_rlm) / dt )); [ "$m_rl_rate" -lt 0 ] && m_rl_rate=0
m_sh_rate=$(( (m_sh - last_shm) / dt )); [ "$m_sh_rate" -lt 0 ] && m_sh_rate=0
l_ins_raw=$(( l_ins - last_lins )); l_ins_rate=$(( l_ins_raw / dt )); [ "$l_ins_rate" -lt 0 ] && l_ins_rate=0
m_ins_raw=$(( m_ins - last_mins )); m_ins_rate=$(( m_ins_raw / dt )); [ "$m_ins_rate" -lt 0 ] && m_ins_rate=0
case "$last_lephe" in
  ''|*[!0-9]*) last_lephe=$l_ephe; l_ephe_rate=0 ;;
  *) l_ephe_rate=$(( (l_ephe - last_lephe) / dt )) ;;
esac
[ "$l_ephe_rate" -lt 0 ] && l_ephe_rate=0
case "$last_mephe" in
  ''|*[!0-9]*) last_mephe=$m_ephe; m_ephe_rate=0 ;;
  *) m_ephe_rate=$(( (m_ephe - last_mephe) / dt )) ;;
esac
[ "$m_ephe_rate" -lt 0 ] && m_ephe_rate=0
l_sent_rate=""; m_sent_rate=""
if [ -n "$l_sent" ]; then
  if [ "$last_lsent" -gt 0 ] && [ "$l_sent" -ge "$last_lsent" ]; then
    l_sent_rate=$(( (l_sent - last_lsent) / dt ))
  else
    l_sent_rate=0
  fi
fi
if [ -n "$m_sent" ]; then
  if [ "$last_msent" -gt 0 ] && [ "$m_sent" -ge "$last_msent" ]; then
    m_sent_rate=$(( (m_sent - last_msent) / dt ))
  else
    m_sent_rate=0
  fi
fi
l_sent_bytes_rate=""; m_sent_bytes_rate=""
if [ -n "$l_sent_bytes" ]; then
  if [ "$last_lsent_bytes" -gt 0 ] && [ "$l_sent_bytes" -ge "$last_lsent_bytes" ]; then
    l_sent_bytes_rate=$(( (l_sent_bytes - last_lsent_bytes) / dt ))
  else
    l_sent_bytes_rate=0
  fi
fi
if [ -n "$m_sent_bytes" ]; then
  if [ "$last_msent_bytes" -gt 0 ] && [ "$m_sent_bytes" -ge "$last_msent_bytes" ]; then
    m_sent_bytes_rate=$(( (m_sent_bytes - last_msent_bytes) / dt ))
  else
    m_sent_bytes_rate=0
  fi
fi

# Since-rotation average insert rate = total / (now - first log line).
# File birth time is unreliable (copytruncate keeps the inode), so the first
# timestamped line is used as the rotation point.
log_start_epoch() { # $1=log -> epoch of first line ts, empty if unknown
  local lg="$1" ts
  [ -f "$lg" ] || return
  ts=$(head -1 "$lg" 2>/dev/null | cut -c1-19)
  [ -n "$ts" ] && date -d "$ts" +%s 2>/dev/null
}
ins_avg() { # $1=total $2=start -> "avg hm" (empty if rotated <60s)
  [ -n "$2" ] && [ "$2" -gt 0 ] || return
  local win=$(( now - $2 ))
  [ "$win" -lt 60 ] && return
  printf '%s %s' "$(( $1 / win ))" "$(date -d "@$2" +%H:%M)"
}
read -r l_ins_avg l_rot_hm <<< "$(ins_avg "$l_ins" "$(log_start_epoch "$LLOG")")"
read -r m_ins_avg m_rot_hm <<< "$(ins_avg "$m_ins" "$(log_start_epoch "$MLOG")")"

# ---- write-policy health (log-window scans; 8MB tail ~ 15-40 min of log) ----
# Scans a recent log window for write-policy wedges: LMDB MAP_FULL/RESIZED,
# plugin timeouts and internal-error blocks. Non-timeout plugin errors are
# usually benign pipe breaks on restart, so they only warn.
wp_checks() { # $1=log -> newline-separated mapfull resized readto plugerr ierr
  local lg="$1"
  [ -f "$lg" ] || { printf "mapfull='0'\nresized='0'\nreadto='0'\nplugerr='0'\nierr='0'\n"; return; }
  local w
  w=$(tail -c 8000000 "$lg" 2>/dev/null)
  printf "mapfull='%s'\nresized='%s'\nreadto='%s'\nplugerr='%s'\nierr='%s'\n" \
    "$(grep -ac 'MDB_MAP_FULL' <<<"$w")" \
    "$(grep -ac 'MDB_MAP_RESIZED' <<<"$w")" \
    "$(grep -ac 'Plugin error: Failed to read response:.*timed out' <<<"$w")" \
    "$(grep -ac 'Plugin error' <<<"$w")" \
    "$(grep -ac 'write policy blocked.*error: internal error' <<<"$w")"
}
eval $(wp_checks "$LLOG" | sed 's/^/l_/')
eval $(wp_checks "$MLOG" | sed 's/^/m_/')

# ---- warden stack stats (LMDB reads via helper; missing pieces omitted) ----
stack_stats() { # $1=discern.mdb $2=feed.mdb $3=strfry db dir [$4=historical strfry db dir] -> hb/feed/reader tokens
  local extra=()
  [ -n "${4:-}" ] && extra=(--strfry-db-hist "$4")
  "$PY" "$WSTATS" --discern "$1" --feed "$2" --strfry-db "$3" "${extra[@]}" 2>/dev/null
}
stack_assign() { # $1=prefix $2="k=v k=v ..." -> <prefix>_<k>=v, feed_seq -> <prefix>_seq
  local kv
  for kv in $2; do
    case "$kv" in
      feed_seq=*) eval "${1}_seq=${kv#feed_seq=}" ;;
      *) eval "${1}_${kv}" ;;
    esac
  done
}
l_hb_age=""; l_hb_status=""; l_seq=""; l_feed_entries=0; l_reader_cleared=0
l_stack_stats=$(stack_stats "$R1_DISCERN_DB" "$R1_FEED_DB" "$R1_STRFRY_DB")
stack_assign l "$l_stack_stats"
m_hb_age=""; m_hb_status=""; m_seq=""; m_feed_entries=0; m_reader_cleared=0; m_reader_cleared_hist=0
m_stack_stats=""
if [ "$R2_ENABLED" = "1" ]; then
  m_stack_stats=$(stack_stats "$R2_DISCERN_DB" "$R2_FEED_DB" "$R2_STRFRY_DB" "${R2_STRFRY_DB_HIST:-}")
  stack_assign m "$m_stack_stats"
fi

l_dbsz=$(stat -c %s "$R1_STRFRY_DB/data.mdb" 2>/dev/null); l_dbsz=${l_dbsz:-0}
m_dbsz=0; mh_dbsz=0
if [ "$R2_ENABLED" = "1" ]; then
  m_dbsz=$(stat -c %s "$R2_STRFRY_DB/data.mdb" 2>/dev/null); m_dbsz=${m_dbsz:-0}
  if [ -n "${R2_STRFRY_DB_HIST:-}" ]; then
    mh_dbsz=$(stat -c %s "$R2_STRFRY_DB_HIST/data.mdb" 2>/dev/null); mh_dbsz=${mh_dbsz:-0}
  fi
fi

# ---- warden memory + feed high-water ----
# RSS is mostly RssFile (LMDB mmap), not Go heap: report both. The feed env
# never shrinks, so size/map_size is the MAP_FULL early warning.
warden_mem() { # $1=pid $2=feed env dir $3=warden.toml
  local pid="$1" fdir="$2" cfg="$3" rss=0 anon=0 rfile=0 fsz=0 map=""
  if [ -n "$pid" ] && [ -r "/proc/$pid/status" ]; then
    rss=$(awk '/^VmRSS:/{print $2}' "/proc/$pid/status" 2>/dev/null)
    anon=$(awk '/^RssAnon:/{print $2}' "/proc/$pid/status" 2>/dev/null)
    rfile=$(awk '/^RssFile:/{print $2}' "/proc/$pid/status" 2>/dev/null)
  fi
  fsz=$(stat -c %s "$fdir/data.mdb" 2>/dev/null)
  if [ -r "$cfg" ]; then
    map=$(awk '
      /^[[:space:]]*\[/ { in_db = ($0 ~ /^[[:space:]]*\[db\][[:space:]]*(#.*)?$/) }
      in_db && /^[[:space:]]*map_size[[:space:]]*=/ {
        v=$0; sub(/^[^=]*=/,"",v); sub(/#.*/,"",v); gsub(/[[:space:]_]/,"",v)
        if (v ~ /^[0-9]+$/) print v
        found=1; exit
      }
      END { if (!found) print "10737418240" }
    ' "$cfg" 2>/dev/null)
  fi
  printf "rss='%s'\nanon='%s'\nrfile='%s'\nfsz='%s'\nmap='%s'\n" \
    "${rss:-0}" "${anon:-0}" "${rfile:-0}" "${fsz:-0}" "$map"
}
eval $(warden_mem "$R1WARDEN_PID" "$R1_FEED_DB" "$R1_WARDEN_TOML" | sed 's/^/l_/')
if [ "$R2_ENABLED" = "1" ]; then
  eval $(warden_mem "$R2WARDEN_PID" "$R2_FEED_DB" "$R2_WARDEN_TOML" | sed 's/^/m_/')
else
  m_rss=0; m_anon=0; m_rfile=0; m_fsz=0; m_map=103079215104
fi

# growth rates over a rolling window (>=5m) so a single prune/alloc burst
# does not look like inflation; short partial windows only feed the display.
growth_calc() { # $1=now $2=fsz $3=entries $4=base_fsz $5=base_ent $6=base_ts
  local now=$1 cf=$2 ce=$3 bf=$4 be=$5 bt=$6 win frate erate
  win=$(( now - bt ))
  if [ "$bt" -le 0 ] || [ "$win" -lt 0 ]; then
    printf '0 0 0 %s %s %s\n' "$cf" "$ce" "$now"; return
  fi
  frate=0; [ "$cf" -ge "$bf" ] && [ "$win" -gt 0 ] && frate=$(( (cf - bf) * 3600 / win ))
  erate=0; [ "$ce" -ge "$be" ] && [ "$win" -gt 0 ] && erate=$(( (ce - be) * 3600 / win ))
  if [ "$cf" -lt "$bf" ]; then
    printf '0 0 0 %s %s %s\n' "$cf" "$ce" "$now"
  elif [ "$win" -ge 300 ]; then
    printf '%s %s %s %s %s %s\n' "$frate" "$erate" "$win" "$cf" "$ce" "$now"
  else
    printf '%s %s %s %s %s %s\n' "$frate" "$erate" "$win" "$bf" "$be" "$bt"
  fi
}
read l_fsz_rate l_ent_rate l_win l_base_out l_ent_out l_base_ts_out <<< "$(growth_calc "$now" "$l_fsz" "$l_feed_entries" "${last_lfsz:-0}" "${last_lentries:-0}" "${l_base_ts:-0}")"
read m_fsz_rate m_ent_rate m_win m_base_out m_ent_out m_base_ts_out <<< "$(growth_calc "$now" "$m_fsz" "$m_feed_entries" "${last_mfsz:-0}" "${last_mentries:-0}" "${m_base_ts:-0}")"

# strfry data.mdb size growth, same rolling-window rule as the warden feed.
size_growth() { # $1=now $2=size $3=base_size $4=base_ts -> rate win size_out ts_out
  local now=$1 cs=$2 bs=$3 bt=$4 win rate
  win=$(( now - bt ))
  if [ "$bt" -le 0 ] || [ "$win" -lt 0 ] || [ "$cs" -lt "$bs" ]; then
    printf '0 %s %s %s\n' "$win" "$cs" "$now"; return
  fi
  rate=0
  [ "$win" -gt 0 ] && rate=$(( (cs - bs) * 3600 / win ))
  if [ "$win" -ge 300 ]; then
    printf '%s %s %s %s\n' "$rate" "$win" "$cs" "$now"
  else
    printf '%s %s %s %s\n' "$rate" "$win" "$bs" "$bt"
  fi
}
read l_db_rate l_db_win l_db_out l_db_ts <<< "$(size_growth "$now" "$l_dbsz" "${last_ldbsz:-0}" "${l_db_base_ts:-0}")"
read m_db_rate m_db_win m_db_out m_db_ts <<< "$(size_growth "$now" "$m_dbsz" "${last_mdbsz:-0}" "${m_db_base_ts:-0}")"

warden_mem_line() { # $1=rssKB $2=anonKB $3=rfileKB $4=feedBytes $5=mapBytes $6=fszB/h $7=entries/h $8=rate_window_s $9=entries
  local rss=${1:-0} anon=${2:-0} rfile=${3:-0} fsz=${4:-0} map=${5:-}
  local frate=${6:-0} erate=${7:-0} win=${8:-0} entries=${9:-0}
  local feedg=$(( fsz / 1073741824 )) mapg pct
  local gtxt etxt rows
  gtxt=$(awk -v b="$frate" 'BEGIN{printf "+%.1fGB/h", b/1e9}')
  etxt=$(awk -v n="$erate" 'BEGIN{if(n>=1000000) printf "+%.2fM/h",n/1e6; else if(n>=1000) printf "+%.0fk/h",n/1e3; else printf "+%d/h",n}')
  rows=$(awk -v n="$entries" 'BEGIN{if(n>=1000000) printf "%.2fM",n/1e6; else if(n>=1000) printf "%.1fk",n/1e3; else printf "%d",n}')
  line info "rss $(rss_gb "$rss") (anon $(rss_gb "$anon"))"
  if [[ "$map" =~ ^[0-9]+$ ]] && [ "$map" -gt 0 ]; then
    mapg=$(( map / 1073741824 )); pct=$(( fsz * 100 / map ))
    line info "feed ${feedg}/${mapg}G ${pct}% rows ${rows}"
  else
    pct=""
    line info "feed ${feedg}G rows ${rows}"
    line warn "warden feed map_size unavailable - cannot assess MAP_FULL risk"
  fi
  [ "$anon" -ge "$FEED_ANON_WARN_KB" ] && line warn "warden anon RSS $(( anon / 1024 ))MB - Go heap growing (not LMDB mmap)"
  if [ "$frate" -ge "$FEED_GROW_CRIT_BPH" ] && [ "$win" -ge 120 ]; then
    line crit "warden feed growing ${gtxt} - stale reader / fragmentation / payload surge; reader_check + compact"
  elif [ "$frate" -ge "$FEED_GROW_WARN_BPH" ] && [ "$erate" -lt "$FEED_GROW_FLAT_E" ] && [ "$win" -ge 300 ]; then
    line warn "warden feed growing ${gtxt} with flat entries (+${erate}/h) - stale LMDB reader or fragmentation?"
  fi
  if [ -n "$pct" ] && [ "$pct" -ge "$FEED_MAP_CRIT_PCT" ]; then
    line crit "warden feed at ${pct}% of map_size - MDB_MAP_FULL risk, compact or raise map_size"
  elif [ -n "$pct" ] && [ "$pct" -ge "$FEED_MAP_WARN_PCT" ]; then
    line warn "warden feed at ${pct}% of map_size - high-water growing, plan compaction"
  fi
}


l_hb_age=${l_hb_age:-}; l_hb_status=${l_hb_status:-}; l_seq=${l_seq:-}
m_hb_age=${m_hb_age:-}; m_hb_status=${m_hb_status:-}; m_seq=${m_seq:-}
l_feed_entries=${l_feed_entries:-0}; m_feed_entries=${m_feed_entries:-0}
l_reader_cleared=${l_reader_cleared:-0}; m_reader_cleared=${m_reader_cleared:-0}
[ -z "$l_seq" ] && l_seq=0
[ -z "$m_seq" ] && m_seq=0
l_seq_rate=$(( (l_seq - last_lseq) / dt )); [ "$l_seq_rate" -lt 0 ] && l_seq_rate=0
m_seq_rate=$(( (m_seq - last_fseq) / dt )); [ "$m_seq_rate" -lt 0 ] && m_seq_rate=0

# ---- stall states, computed BEFORE the state write so timers persist ----
# Stall timers are computed once, before the state write, so they persist
# across runs; render only reads them. Insertion stalls are gated on the
# relay process being alive.
stall_start=$now
[ "$last_ts" -gt 0 ] && [ "$last_ts" -le "$now" ] && stall_start=$last_ts
l_seq_stall=0; l_seq_lstall=0; m_seq_stall=0; m_seq_lstall=0
if [ "$l_seq" -gt 0 ]; then
  if [ "$l_seq" -eq "$last_lseq" ]; then
    : "${l_stall_since:=$stall_start}"
    l_seq_lstall=$(( now - l_stall_since ))
    [ "$l_seq_lstall" -ge "$STALL_WARN" ] && l_seq_stall=1
  elif [ "$l_seq" -ne "$last_lseq" ]; then
    l_stall_since=""
  fi
fi
if [ "$m_seq" -gt 0 ]; then
  if [ "$m_seq" -eq "$last_fseq" ]; then
    : "${m_stall_since:=$stall_start}"
    m_seq_lstall=$(( now - m_stall_since ))
    [ "$m_seq_lstall" -ge "$STALL_WARN" ] && m_seq_stall=1
  elif [ "$m_seq" -ne "$last_fseq" ]; then
    m_stall_since=""
  fi
fi

# Direct event-insertion stall. l_ins_raw<0 = log rotated at the day
# boundary -> skip stall escalation this cycle (timer reset).
l_ins_rot=0; m_ins_rot=0
[ "$l_ins_raw" -lt 0 ] && l_ins_rot=1
[ "$m_ins_raw" -lt 0 ] && m_ins_rot=1
l_ins_stall=0; l_ins_lstall=0; m_ins_stall=0; m_ins_lstall=0
if [ -n "$R1_PID" ] && [ -f "$LLOG" ] && [ "$l_ins_rot" = "0" ]; then
  if [ "$l_ins_raw" -eq 0 ]; then
    : "${l_ins_stall_since:=$stall_start}"
    l_ins_lstall=$(( now - l_ins_stall_since ))
    [ "$l_ins_lstall" -ge "$STALL_WARN" ] && l_ins_stall=1
  elif [ "$l_ins_raw" -gt 0 ]; then
    l_ins_stall_since=""
  fi
else
  l_ins_stall_since=""
fi
if [ -n "$R2_PID" ] && [ -f "$MLOG" ] && [ "$m_ins_rot" = "0" ]; then
  if [ "$m_ins_raw" -eq 0 ]; then
    : "${m_ins_stall_since:=$stall_start}"
    m_ins_lstall=$(( now - m_ins_stall_since ))
    [ "$m_ins_lstall" -ge "$STALL_WARN" ] && m_ins_stall=1
  elif [ "$m_ins_raw" -gt 0 ]; then
    m_ins_stall_since=""
  fi
else
  m_ins_stall_since=""
fi

# kind-5 queue stall. Pending bytes can be nonzero transiently (a deletion
# arrived since the last janitor tick), so ack mtime alone is not a staleness
# signal. Track how long pending has stayed >0 across runs.
m_delq_stall=0; m_delq_lstall=0
if [ "$delq_pending" -gt 0 ]; then
  [ -z "$m_delq_since" ] && m_delq_since=$now
  m_delq_lstall=$(( now - m_delq_since ))
  [ "$m_delq_lstall" -ge "$DELQ_STALL_S" ] && m_delq_stall=1
else
  m_delq_since=""
fi

l_sent_state=${l_sent:-$last_lsent}; m_sent_state=${m_sent:-$last_msent}; l_sentb_state=${l_sent_bytes:-$last_lsent_bytes}; m_sentb_state=${m_sent_bytes:-$last_msent_bytes}
echo "last_ts=$now last_rl=$l_rl last_sh=$l_sh last_rlm=$m_rl last_shm=$m_sh last_lins=$l_ins last_mins=$m_ins last_lephe=$l_ephe last_mephe=$m_ephe last_lsent=$l_sent_state last_msent=$m_sent_state last_lsent_bytes=$l_sentb_state last_msent_bytes=$m_sentb_state last_lseq=$l_seq last_fseq=$m_seq last_lfsz=$l_base_out last_mfsz=$m_base_out last_lentries=$l_ent_out last_mentries=$m_ent_out l_base_ts=$l_base_ts_out m_base_ts=$m_base_ts_out last_ldbsz=$l_db_out last_mdbsz=$m_db_out l_db_base_ts=$l_db_ts m_db_base_ts=$m_db_ts l_stall_since=$l_stall_since m_stall_since=$m_stall_since l_ins_stall_since=$l_ins_stall_since m_ins_stall_since=$m_ins_stall_since m_delq_since=$m_delq_since last_mx_hist_down=$mx_hist_down last_nic_rx=$nic_rx_bytes last_nic_tx=$nic_tx_bytes last_nic_ts=$now" > "$STATE.tmp" && mv "$STATE.tmp" "$STATE"
flock -u "$state_lock_fd"
exec {state_lock_fd}>&-

# connflood tracks the real nginx/flood-ban conn cap (CONN_THRESHOLD in
# bansuite.conf) when available.
CONN_CAP=$(sed -n 's/^CONN_THRESHOLD=\([0-9][0-9]*\).*/\1/p' "${BANSUITE_CONFIG:-$BASE/bansuite.conf}" 2>/dev/null | tail -1)
case "$CONN_CAP" in ''|*[!0-9]*) CONN_CAP=$CONN_CAP_DEFAULT ;; esac

# ---- conn flood + disk (shared) ----
c_cap=$(ss -tn state established "( sport = :${FRONT_PORT} )" 2>/dev/null | awk -v cap="$CONN_CAP" 'NR>1{split($4,a,":"); c[a[1]]++} END{n=0; for(i in c) if(c[i]>=cap) n++; print n+0}')
dfout=$(df --output=pcent "$DISK_PATH" 2>/dev/null | tail -1 | tr -dc '0-9')
case "$dfout" in ''|*[!0-9]*) dfout="" ;; esac

# ---- system memory + swap (shared) ----
# MemAvailable is the real "free" signal on this host: it keeps most RAM in
# page cache, so MemFree alone looks alarmingly low while hundreds of GiB are
# reclaimable. Record both; alert on used = total - available.
meminfo_get() { awk -v k="$1:" '$1==k{print $2; exit}' /proc/meminfo 2>/dev/null; }
mem_total=$(meminfo_get MemTotal)
mem_free=$(meminfo_get MemFree)
mem_avail=$(meminfo_get MemAvailable)
swap_total=$(meminfo_get SwapTotal)
swap_free=$(meminfo_get SwapFree)
case "$mem_total" in ''|*[!0-9]*) mem_total=0 ;; esac
case "$mem_free" in ''|*[!0-9]*) mem_free=0 ;; esac
case "$mem_avail" in ''|*[!0-9]*) mem_avail=0 ;; esac
case "$swap_total" in ''|*[!0-9]*) swap_total=0 ;; esac
case "$swap_free" in ''|*[!0-9]*) swap_free=0 ;; esac
# older kernels may lack MemAvailable; fall back to MemFree rather than lie
[ "$mem_avail" -eq 0 ] && mem_avail=$mem_free
mem_used_pct=0; [ "$mem_total" -gt 0 ] && mem_used_pct=$(( (mem_total - mem_avail) * 100 / mem_total ))
swap_used_pct=0; [ "$swap_total" -gt 0 ] && swap_used_pct=$(( (swap_total - swap_free) * 100 / swap_total ))

# ---- optional system services: iprepd, archivers, failed units (shared) ----
svc_warn() { journalctl --user -u "$1" --since '15 min ago' -p warning --no-pager -q 2>/dev/null | wc -l; }
IPREP_PID=""; IPREP_UP=""; IPREP_WARN=0; iprep_bytes=0
if [ "$ENABLE_IPREP" = "1" ]; then
  IPREP_PID=$(pid_pattern "${IPREP_PGREP:-iprepd.py}")
  IPREP_UP=$(pid_up "$IPREP_PID")
  IPREP_DB=${IPREP_DB:-$BASE/iprep/iprep.mdb}
  iprep_bytes=$(stat -c %s "$IPREP_DB/data.mdb" 2>/dev/null)
  case "$iprep_bytes" in ''|*[!0-9]*) iprep_bytes=0 ;; esac
  IPREP_WARN=$(svc_warn "${IPREP_UNIT:-iprepd}")
fi

mltrain_age() { # $1=dir -> seconds since newest file mtime (empty if none)
  local d="$1" f
  [ -n "$d" ] && [ -d "$d" ] || return
  f=$(ls -t "$d" 2>/dev/null | head -1)
  [ -n "$f" ] && echo $(( $(date +%s) - $(stat -c %Y "$d/$f" 2>/dev/null || echo 0) ))
}
R1ARCH_PID=""; R1ARCH_UP=""; R1ARCH_ENABLED=""; R1ARCH_AGE=""; R1ARCH_WARN=0
if [ -n "${R1_ARCHIVER_PGREP:-}" ]; then
  R1ARCH_PID=$(pid_pattern "$R1_ARCHIVER_PGREP")
  R1ARCH_UP=$(pid_up "$R1ARCH_PID")
  if [ -n "${R1_ARCHIVER_UNIT:-}" ]; then
    R1ARCH_ENABLED=$(systemctl --user is-enabled "$R1_ARCHIVER_UNIT" 2>/dev/null)
    R1ARCH_WARN=$(svc_warn "$R1_ARCHIVER_UNIT")
  fi
  R1ARCH_AGE=$(mltrain_age "${R1_ARCHIVER_DIR:-}")
fi
R2ARCH_PID=""; R2ARCH_UP=""; R2ARCH_ENABLED=""; R2ARCH_AGE=""; R2ARCH_WARN=0
if [ "$R2_ENABLED" = "1" ] && [ -n "${R2_ARCHIVER_PGREP:-}" ]; then
  R2ARCH_PID=$(pid_pattern "$R2_ARCHIVER_PGREP")
  R2ARCH_UP=$(pid_up "$R2ARCH_PID")
  if [ -n "${R2_ARCHIVER_UNIT:-}" ]; then
    R2ARCH_ENABLED=$(systemctl --user is-enabled "$R2_ARCHIVER_UNIT" 2>/dev/null)
    R2ARCH_WARN=$(svc_warn "$R2_ARCHIVER_UNIT")
  fi
  R2ARCH_AGE=$(mltrain_age "${R2_ARCHIVER_DIR:-}")
fi
case "$IPREP_WARN" in ''|*[!0-9]*) IPREP_WARN=0 ;; esac
case "$R1ARCH_WARN" in ''|*[!0-9]*) R1ARCH_WARN=0 ;; esac
case "$R2ARCH_WARN" in ''|*[!0-9]*) R2ARCH_WARN=0 ;; esac
failed_units=$(systemctl --user --failed --no-legend --no-pager 2>/dev/null | awk '{print $1}')
failed_n=$(printf '%s\n' "$failed_units" | grep -c .)

# ---- TLS cert expiry (local front port + SNI; no sudo needed) ----
cert_days() { # $1=sni -> integer days until notAfter (empty on failure)
  local end ep
  end=$(echo | timeout 5 openssl s_client -servername "$1" -connect "127.0.0.1:${FRONT_PORT}" 2>/dev/null | openssl x509 -noout -enddate 2>/dev/null)
  end=${end#notAfter=}
  [ -n "$end" ] || return
  ep=$(date -d "$end" +%s 2>/dev/null) || return
  echo $(( (ep - $(date +%s)) / 86400 ))
}
CERT_NAMES=(); CERT_DAYS=(); CERT_MIN=""
if [ "$ENABLE_TLS" = "1" ]; then
  if [ "${#TLS_HOSTS[@]}" -eq 0 ] 2>/dev/null; then
    for slot in 1 2; do
      en="R${slot}_ENABLED"; [ "${!en}" = "1" ] || continue
      uv="R${slot}_URL"; url="${!uv:-}"
      host=$(printf '%s' "$url" | sed -E 's#^[a-z]+://##; s#/.*$##; s#:.*$##')
      [ -n "$host" ] && TLS_HOSTS+=("$host")
    done
  fi
  for h in "${TLS_HOSTS[@]}"; do
    d=$(cert_days "$h")
    CERT_NAMES+=("$h"); CERT_DAYS+=("$d")
    case "$d" in ''|*[!0-9-]*) ;; *) if [ -z "$CERT_MIN" ] || [ "$d" -lt "$CERT_MIN" ]; then CERT_MIN=$d; fi ;; esac
  done
fi

# ---- conntrack table (ufw bans consume entries; full table drops new conns) ----
ct_count=$(cat /proc/sys/net/netfilter/nf_conntrack_count 2>/dev/null)
ct_max=$(cat /proc/sys/net/netfilter/nf_conntrack_max 2>/dev/null)
case "$ct_count" in ''|*[!0-9]*) ct_count=0 ;; esac
case "$ct_max" in ''|*[!0-9]*) ct_max=0 ;; esac
ct_pct=0; [ "$ct_max" -gt 0 ] && ct_pct=$(( ct_count * 100 / ct_max ))

# ---- bans/hour + flood-ban-loop liveness (shared: one ufw, one root loop) ----
# BANNED lines carry local timestamps, so an hour-window scan needs no
# state-file delta and is rotation-safe. A 1MB tail bounds the scan. Ban
# burst WARN at BANS_WARN_HOUR and loop staleness WARN at BAN_LOOP_STALE_S
# (one root systemd unit the panel otherwise cannot see die).
b_h=0; b_c=0; b_r=0; b_w=0; b_d=0; b_k=0; b_f=0; b_le=""
if [ "$ENABLE_BANS" = "1" ] && [ -f "$BAN_LOG" ]; then
  bcut=$(date -d '1 hour ago' '+%F %T')
  eval "$(tail -c 1048576 "$BAN_LOG" 2>/dev/null | awk -v c="$bcut" '
    BEGIN{bh=0;bc=0;br=0;bw=0;bd=0;bk=0;bf=0;le=""}
    /--- run end/ {le=$1 FS $2}
    $3=="BANNED" && $1 FS $2 >= c {
      bh++
      t=$NF; sub(/\]$/,"",t)
      if(t=="conn")bc++; else if(t=="req")br++; else if(t=="warden")bw++; else if(t=="daily")bd++; else if(t=="weekly")bk++; else if(t=="fanout")bf++
    }
    END{printf "b_h=%d b_c=%d b_r=%d b_w=%d b_d=%d b_k=%d b_f=%d b_le=\"%s\"\n", bh, bc, br, bw, bd, bk, bf, le}
  ')"
fi
b_age=""
if [ -n "$b_le" ]; then
  b_ep=$(date -d "$b_le" +%s 2>/dev/null)
  if [ -n "$b_ep" ]; then
    b_age=$(( now - b_ep )); [ "$b_age" -lt 0 ] && b_age=0   # run end landed after 'now' gather
  fi
fi

# ---- write-path self-test + read probe ----
# Publish a fresh ephemeral event and a fresh persistent (kind 1) event to
# each relay's local strfry port, require OK true and a REQ-by-id hit within
# 3s. This catches a clogged/dead writer that the insert-rate delta can hide:
# a sustained flood keeps the aggregate counter moving while a fresh client's
# event sits behind the writer backlog and never lands. Failures = CRIT.
# The read probe issues one broad REQ and reports first-EVENT latency and
# events/s; it runs in the same batch so the panel adds no extra wall time.
st_dir=""; l_st=""; m_st=""; l_pst=""; m_pst=""; l_rd=""; m_rd=""; llm_rd=""; llm_fresh=0; llm_age=""; bunker_rd=""
st_lp=""; st_mp=""; st_lpp=""; st_mpp=""; st_lr=""; st_mr=""; st_llm=""; st_bunker=""
need_selftest=0
[ "$SELF_SKIP" != "1" ] && { [ -n "$R1_PID" ] || [ -n "$R2_PID" ]; } && need_selftest=1
need_read=0
[ "$READ_SKIP" != "1" ] && { [ -n "$R1_PID" ] || [ -n "$R2_PID" ]; } && need_read=1
need_llm=0
[ -n "$llm_base" ] && [ -n "$llm_model" ] && need_llm=1
need_bunker=0
[ -n "$bunker_url" ] && need_bunker=1
if [ "$need_selftest" = "1" ] || [ "$need_read" = "1" ] || [ "$need_llm" = "1" ] || [ "$need_bunker" = "1" ]; then
  st_dir=$(mktemp -d /tmp/relay-status-st.XXXXXX 2>/dev/null)
fi
if [ -n "$st_dir" ]; then
  if [ "$need_selftest" = "1" ] && [ -n "$R1_PID" ]; then
    ( "$PY" "$SELFTEST" --url "ws://127.0.0.1:${R1_PORT}" --log "$LLOG" --timeout "$PROBE_TIMEOUT" >"$st_dir/r1.out" 2>"$st_dir/r1.err" ) &
    st_lp=$!
  fi
  if [ "$need_selftest" = "1" ] && [ "$R2_ENABLED" = "1" ] && [ -n "$R2_PID" ]; then
    ( "$PY" "$SELFTEST" --url "ws://127.0.0.1:${R2_PORT}" --log "$MLOG" --timeout "$PROBE_TIMEOUT" >"$st_dir/r2.out" 2>"$st_dir/r2.err" ) &
    st_mp=$!
  fi
  if [ "$need_selftest" = "1" ] && [ -n "$R1_PID" ]; then
    ( "$PY" "$SELFTEST" --url "ws://127.0.0.1:${R1_PORT}" --log "$LLOG" --timeout "$PROBE_TIMEOUT" --kind 1 >"$st_dir/r1-persist.out" 2>"$st_dir/r1-persist.err" ) &
    st_lpp=$!
  fi
  if [ "$need_selftest" = "1" ] && [ "$R2_ENABLED" = "1" ] && [ -n "$R2_PID" ]; then
    ( "$PY" "$SELFTEST" --url "ws://127.0.0.1:${R2_PORT}" --log "$MLOG" --timeout "$PROBE_TIMEOUT" --kind 1 >"$st_dir/r2-persist.out" 2>"$st_dir/r2-persist.err" ) &
    st_mpp=$!
  fi
  if [ "$need_read" = "1" ] && [ -n "$R1_PID" ]; then
    ( "$PY" "$READPROBE" --url "ws://127.0.0.1:${R1_PORT}" --timeout "$PROBE_TIMEOUT" >"$st_dir/r1-read.out" 2>"$st_dir/r1-read.err" ) &
    st_lr=$!
  fi
  if [ "$need_read" = "1" ] && [ "$R2_ENABLED" = "1" ] && [ -n "$R2_PID" ]; then
    ( "$PY" "$READPROBE" --url "ws://127.0.0.1:${R2_PORT}" --timeout "$PROBE_TIMEOUT" >"$st_dir/r2-read.out" 2>"$st_dir/r2-read.err" ) &
    st_mr=$!
  fi
  # The chat probe warms the LLM model, so run it at most every
  # LLM_PROBE_EVERY seconds and reuse the cached result in between.
  llm_fresh=0
  if [ "$need_llm" = "1" ]; then
    if [ ! -f "$LLMPROBE" ]; then
      llm_fresh=1
      llm_rd="fail helper unavailable"
    elif [ -f "$LLM_CACHE" ]; then
      llm_age=$(( $(date +%s) - $(stat -c %Y "$LLM_CACHE" 2>/dev/null || echo 0) ))
    else
      llm_age=$LLM_PROBE_EVERY
    fi
    [ -n "$llm_age" ] && [ "$llm_age" -lt 0 ] && llm_age=$LLM_PROBE_EVERY
    if [ "$llm_fresh" = "1" ]; then
      : # Missing helper is a failure even if a cached success exists.
    elif [ "$llm_age" -ge "$LLM_PROBE_EVERY" ]; then
      ( "$PY" "$LLMPROBE" --base-url "$llm_base" --model "$llm_model" >"$st_dir/llm.out" 2>"$st_dir/llm.err" ) &
      st_llm=$!
      llm_fresh=1
    else
      llm_rd=$(cat "$LLM_CACHE" 2>/dev/null)
    fi
  fi
  # Bunker liveness: GET /health every run, plus /npub with the bearer token
  # when readable. Never POSTs /sign.
  if [ "$need_bunker" = "1" ]; then
    if [ -n "$bunker_token" ]; then
      ( BUNKER_TOKEN="$bunker_token" "$PY" "$BUNKERPROBE" --url "$bunker_url" >"$st_dir/bunker.out" 2>"$st_dir/bunker.err" ) &
    else
      ( "$PY" "$BUNKERPROBE" --url "$bunker_url" >"$st_dir/bunker.out" 2>"$st_dir/bunker.err" ) &
    fi
    st_bunker=$!
  fi
  for _p in "$st_lp" "$st_mp" "$st_lpp" "$st_mpp" "$st_lr" "$st_mr" "$st_llm" "$st_bunker"; do
    [ -n "$_p" ] && wait "$_p" 2>/dev/null
  done
  l_st=$(cat "$st_dir/r1.out" 2>/dev/null)
  m_st=$(cat "$st_dir/r2.out" 2>/dev/null)
  l_pst=$(cat "$st_dir/r1-persist.out" 2>/dev/null)
  m_pst=$(cat "$st_dir/r2-persist.out" 2>/dev/null)
  l_rd=$(cat "$st_dir/r1-read.out" 2>/dev/null)
  m_rd=$(cat "$st_dir/r2-read.out" 2>/dev/null)
  bunker_rd=$(cat "$st_dir/bunker.out" 2>/dev/null)
  if [ "$llm_fresh" = "1" ]; then
    if [ -n "$st_llm" ]; then
      llm_rd=$(cat "$st_dir/llm.out" 2>/dev/null)
      [ -n "$llm_rd" ] || llm_rd="fail helper produced no result"
    fi
    [ -n "$llm_rd" ] && printf '%s\n' "$llm_rd" > "$LLM_CACHE" 2>/dev/null
    llm_age=0
  fi
  rm -rf "$st_dir"
fi

# persist a failure streak so a single flaky-probe blip does not
# raise a WARN. Only fresh probes count, otherwise a cached failure would be
# re-counted on every run. WARN at 2 consecutive fresh failures.
if [ "$llm_fresh" = "1" ] && [ -n "$llm_rd" ]; then
  case "$llm_rd" in
    ok\ *) llm_fail_streak=0 ;;
    *) llm_fail_streak=$((llm_fail_streak + 1)) ;;
  esac
  printf '%s\n' "$llm_fail_streak" > "$LLM_PSTATE" 2>/dev/null
fi
if [ -n "$bunker_rd" ]; then
  case "$bunker_rd" in
    ok\ *) bunker_fail_streak=0 ;;
    *) bunker_fail_streak=$((bunker_fail_streak + 1)) ;;
  esac
  printf '%s\n' "$bunker_fail_streak" > "$BUNKER_PSTATE" 2>/dev/null
fi

# ========================= render =========================

# buffer the panel so a stalled/blocked terminal cannot stop the
# run before record_stats(). stdout goes to a temp file during render; the
# stats record is appended while output is still buffered, then we restore
# the real stdout (fd 3) and emit the panel in one go.
PANEL_BUF=""
if PANEL_BUF=$(mktemp /tmp/relay-status-panel.XXXXXX 2>/dev/null) && [ -n "$PANEL_BUF" ]; then
  exec 3>&1 >"$PANEL_BUF"
  trap 'rm -f "$PANEL_BUF"' EXIT
else
  PANEL_BUF=""
fi

ts=$(date '+%F %T')
title_names=""
for slot in 1 2; do
  en="R${slot}_ENABLED"; [ "${!en}" = "1" ] || continue
  nv="R${slot}_NAME"
  title_names="${title_names:+$title_names + }${!nv}"
done
printf '%s=== %s status %s ===%s\n' "$C" "$title_names" "$ts" "$N"

# ---------------- relay 1 ----------------
sect "$R1_NAME"
grp "front"
code=${http1%%:*}; lat=${http1##*:}
latint=${lat%.*}; [ -z "$latint" ] && latint=99
if [ "$code" != "200" ]; then
  line crit "HTTP $code ${lat}s"
elif [ "$latint" -ge "$HTTP_WARN_SEC" ]; then
  line warn "HTTP 200 $(ms "$lat") slow"
else
  line ok "HTTP 200 $(ms "$lat")"
fi
line info "conns $lest"
[ -f "$LLOG" ] && line info "reqflood $l_rl_rate/s ($l_rl) shed $l_sh_rate/s"
flush_rows
grp "relay"

if [ -n "$R1_PID" ]; then
  line ok "relay ${R1_EXE:+$R1_EXE }$R1_PID $(short_up "$R1_UP") ${R1_CPU}%"
else
  line crit "relay NOT RUNNING - $R1_NAME is DOWN (systemctl --user restart $R1_RELAY_UNIT)"
fi
[ "${l_reader_cleared:-0}" -gt 0 ] && line warn "stale LMDB readers cleared: ${l_reader_cleared} - a dead reader was pinning pages (data.mdb grows until cleared)"
line info "db $(gb "$l_dbsz") $(awk -v r="$l_db_rate" 'BEGIN{printf "%+.2fG/h", r/1e9}')"
flush_rows
grp "write"

if [ -n "$R1WARDEN_PID" ]; then
  line ok "warden $R1WARDEN_PID $(short_up "$R1W_UP")"
  [ -z "$l_stack_stats" ] && line warn "warden LMDB stats unavailable (check $WSTATS and $PY)"
  warden_mem_line "$l_rss" "$l_anon" "$l_rfile" "$l_fsz" "$l_map" "$l_fsz_rate" "$l_ent_rate" "$l_win" "$l_feed_entries"
  # A live plugin process is not proof writes pass: the feed env can be
  # wedged while the plugin still answers "internal error".
  [ "${l_mapfull:-0}" -gt 0 ] && line crit "warden LMDB MAP_FULL ${l_mapfull}x in recent log - feed env wedged at mapsize cap; raise [db] map_size in warden.toml"
  [ "${l_readto:-0}" -gt 0 ] && line crit "warden plugin TIMED OUT ${l_readto}x in recent log - writes rejected 'internal error' (10s respawn loop)"
  if [ "${l_ierr:-0}" -ge "$PLUGIN_IERR_CRIT" ] || { [ "${l_ierr:-0}" -ge "$PLUGIN_IERR_WARN" ] && [ "${l_readto:-0}" -gt 0 ]; }; then
    line crit "write policy blocked ${l_ierr}x 'internal error' in recent log - plugin failing to answer"
  elif [ "${l_ierr:-0}" -ge "$PLUGIN_IERR_WARN" ]; then
    line warn "write policy blocked ${l_ierr}x 'internal error' in recent log (1 lost event = in-flight during plugin restart; CRIT at 3+)"
  fi
  [ "${l_resized:-0}" -gt 0 ] && line warn "MDB_MAP_RESIZED ${l_resized}x in recent log - mapsize mismatch between warden processes/readers"
  if [ "${l_plugerr:-0}" -gt 0 ] && [ "${l_readto:-0}" -eq 0 ]; then
    line warn "Plugin error ${l_plugerr}x in recent log (non-timeout, e.g. pipe break on restart)"
  fi
  case "$R1W_UP" in
    *-*) : ;;
    *:*:*) : ;;
    *:*) lws=$(( 10#${R1W_UP%%:*} * 60 + 10#${R1W_UP##*:} ))
         [ "$lws" -lt "$PLUGIN_UP_WARN" ] && line warn "warden plugin up only ${R1W_UP} - respawn-looping? (see plugin CRIT lines / $LLOG)" ;;
  esac
  IFS='|' read -r l_wr l_wi <<< "$(wave_stats "$LLOG")"
  line info "writes rejected ${l_wr}/s ${l_wi} IPs"
  if [ "${l_wr:-0}" -ge "$WAVE_WARN_RATE" ] && [ "${l_wi:-0}" -ge "$WAVE_WARN_IPS" ]; then
    line warn "distributed write flood: ${l_wr}/s across ${l_wi} IPs"
  fi
  flush_rows
  grp "verdict"
  if [ -n "$R1DISC_PID" ]; then
    line ok "discernd $R1DISC_PID $(short_up "$R1D_UP")"
  else
    line crit "discernd NOT running - barzakh fail-closed (unknown p-tagged kind-1 REJECTED); systemctl --user restart $R1_DISCERND_UNIT"
  fi
  if [ -n "$l_hb_age" ]; then
    if [ "$l_hb_status" = "2" ]; then
      line crit "hb DOWN (status=2, age ${l_hb_age}s)"
    elif [ "$l_hb_age" -ge "$HB_CRIT" ]; then
      line crit "hb stale ${l_hb_age}s - barzakh fail-closed"
    elif [ "$l_hb_status" = "1" ]; then
      line warn "hb degraded: LLM breaker open (${l_hb_age}s)"
    elif [ "$l_hb_age" -ge "$HB_WARN" ]; then
      line warn "hb ${l_hb_age}s old (writes every 30s)"
    else
      line ok "hb ${l_hb_age}s"
    fi
  elif [ -n "$R1DISC_PID" ]; then
    line warn "no heartbeat in discern.mdb (just started?)"
  fi
  l_strike=$(strikes_info "$LSTRK")
  if [ "$l_seq" -gt 0 ]; then
    # Stall state is computed pre-state-write (see gather); render only.
    if [ "$l_seq_stall" = "1" ]; then
      if [ "$l_seq_lstall" -ge "$STALL_CRIT" ]; then
        line crit "feed seq stalled at $l_seq for ${l_seq_lstall}s - verdict writes failing (check MAP_FULL / plugin errors)${l_strike:+; $l_strike}"
      else
        line warn "feed seq stalled at $l_seq for ${l_seq_lstall}s - verdict writes failing? comp2 blind${l_strike:+; $l_strike}"
      fi
    else
      line info "seq $l_seq +$l_seq_rate/s${l_strike:+ $l_strike}"
    fi
  elif [ -n "$l_strike" ]; then
    line info "$l_strike"
  fi
  flush_rows
  if [ -f "$LFLD" ]; then
    wtop=$(tail -200 "$LFLD" 2>/dev/null | awk '{print $2}' | sort | uniq -c | sort -rn | head -1)
    wsz=$(stat -c %s "$LFLD" 2>/dev/null); [ "${wsz:-0}" -gt "$((FLOOD_LOG_WARN_MB * 1048576))" ] && line warn "warden-flood.log $((wsz/1048576))MB - rotate/truncate soon"
  fi
else
  line crit "write-policy warden NOT running (plugin spawns on first write; send a test event or check $LLOG)"
fi

grp "sockets"
if [ "$R1_PID" = "" ]; then : # relay dead already flagged
elif [ "$lbl" = "" ]; then
  line crit "port $R1_PORT not listening"
elif [ "$lbl" -gt "$BACKLOG_CRIT" ]; then
  line crit "listen backlog $lbl/$BACKLOG_CAP - relay jammed, restart $R1_RELAY_UNIT now"
elif [ "$lbl" -gt "$BACKLOG_WARN" ]; then
  line warn "listen backlog $lbl/$BACKLOG_CAP - elevated"
else
  line ok "backlog $lbl/$BACKLOG_CAP"
fi

if [ "$lcw" -gt "$CLOSEWAIT_CRIT" ]; then
  line crit "close-wait $lcw - reaping spiral (wedge signature)"
elif [ "$lcw" -gt "$CLOSEWAIT_WARN" ]; then
  line warn "close-wait $lcw - growing"
else
  line ok "close-wait $lcw"
fi
flush_rows
grp "traffic"

if [ -f "$LLOG" ]; then
  [ "$l_rl_rate" -gt "${R1_RL_WARN:-100}" ] && line warn "heavy REQ flood ongoing (${l_rl_rate}/s rejected) - caps absorbing"
  [ "$l_sh_rate" -gt "${R1_SH_WARN:-10}" ] && line warn "global cap engaged (${l_sh_rate}/s shed)"
  [ "$l_szmb" -gt "$LOG_WARN_MB" ] && line warn "relay log ${l_szmb}MB - rotate/truncate soon"
else
  line info "relay log not found at $LLOG (stats unavailable)"
fi

# Direct event-insertion check (log-delta of "Inserted event"). Catches
# silent write wedges that rejection-signature checks cannot see.
# Relay-running-only gate; rotation-safe via l_ins_rot.
if [ -n "$R1_PID" ] && [ -f "$LLOG" ]; then
  if [ "$l_ins_rot" = "1" ]; then
    line info "ins n/a (rotated)"
  elif [ "$l_ins_stall" = "1" ]; then
    if [ "$l_ins_lstall" -ge "$STALL_CRIT" ]; then
      line crit "event insertions STALLED ${l_ins_lstall}s - write path down? (check write policy / MAP_FULL / disk)"
    else
      line warn "no event insertions for ${l_ins_lstall}s - write path failing or quiet traffic?"
    fi
  else
    if [ -n "$l_ins_avg" ]; then
      line info "ins +$l_ins_rate/s (avg $l_ins_avg) eph +$l_ephe_rate/s"
    else
      line info "ins +$l_ins_rate/s (avg n/a) eph +$l_ephe_rate/s"
    fi
  fi
fi
if [ -n "$l_sent" ]; then
  if [ -n "$l_sent_bytes_rate" ]; then
    line info "sent ${l_sent_rate}/s $(bwmb "$l_sent_bytes_rate") to clients"
  else
    line info "sent ${l_sent_rate}/s to clients"
  fi
fi
render_fanout_stats "$l_fan_mode" "$l_fan_ing" "$l_fan_per" "$l_fan_glb" "$l_fan_att" "$l_fan_drop_s" "$l_fan_pauses" "$l_fan_bans" "$l_fan_overflow" "$l_fan_near" "$l_fan_win_ov" "$l_fan_win_drop_s" "$l_fan_win_pauses" "$l_fan_win_bans" "$l_fan_win_near" "$l_fan_top_ratio" "$l_fan_top_ip"
flush_rows
grp "probes"
if [ -n "$R1_PID" ]; then
  if [ "$SELF_SKIP" != "1" ]; then
    case "$l_st" in
      ok\ *) line ok "self eph ${l_st#ok }ms" ;;
      fail*) line crit "self eph FAILED (${PROBE_TIMEOUT}s): ${l_st#fail }" ;;
      *) line crit "write self-test (ephemeral): helper produced no result (check $SELFTEST)" ;;
    esac
    case "$l_pst" in
      ok\ *) line ok "self per ${l_pst#ok }ms" ;;
      fail*) line crit "self per FAILED (${PROBE_TIMEOUT}s): ${l_pst#fail }" ;;
      *) line crit "write self-test (persistent): helper produced no result (check $SELFTEST)" ;;
    esac
  fi
  [ "$READ_SKIP" != "1" ] && read_line "$l_rd"
  [ -n "$R1MET" ] && render_writer_metrics "$R1MET"
fi

# ---------------- relay 2 ----------------
if [ "$R2_ENABLED" = "1" ]; then
sect_sp "$R2_NAME"
grp "front"
mcode=${http2%%:*}; mlat=${http2##*:}
mlatint=${mlat%.*}; [ -z "$mlatint" ] && mlatint=99
if [ "$mcode" != "200" ]; then
  line crit "HTTP $mcode ${mlat}s"
elif [ "$mlatint" -ge "$HTTP_WARN_SEC" ]; then
  line warn "HTTP 200 $(ms "$mlat") slow"
else
  line ok "HTTP 200 $(ms "$mlat")"
fi
line info "conns $mest"
[ -f "$MLOG" ] && line info "reqflood $m_rl_rate/s ($m_rl) shed $m_sh_rate/s"
flush_rows
grp "relay"

if [ -n "$R2_PID" ]; then
  line ok "recent ${R2_EXE:+$R2_EXE }$R2_PID $(short_up "$R2_UP") ${R2_CPU}%"
else
  line crit "relay NOT RUNNING"
fi
[ "${m_reader_cleared:-0}" -gt 0 ] && line warn "stale LMDB readers cleared: ${m_reader_cleared} - a dead reader was pinning pages (data.mdb grows until cleared)"
line info "db $(gb "$m_dbsz") $(awk -v r="$m_db_rate" 'BEGIN{printf "%+.2fG/h", r/1e9}')"

if [ "${R2_HAS_MUX:-0}" = "1" ]; then
  if [ "$R2MUX_HAS_HIST" = "0" ]; then
    if [ -n "$R2H_PID" ]; then
      line warn "hist ${R2H_EXE:+$R2H_EXE }$R2H_PID running but mux is recent-only (unused)"
    else
      line info "recent-only (historical disabled)"
    fi
  else
    if [ -n "$R2H_PID" ]; then
      line ok "hist ${R2H_EXE:+$R2H_EXE }$R2H_PID $(short_up "$R2H_UP") ${R2H_CPU}%"
      line info "hist db $(gb "$mh_dbsz")"
    else
      line crit "historical relay NOT RUNNING - spanning queries degrade to recent-only (mux hist=${R2_HIST_PORT})"
    fi
  fi
  [ "${m_reader_cleared_hist:-0}" -gt 0 ] && line warn "stale LMDB readers cleared in hist: ${m_reader_cleared_hist} - a dead reader was pinning pages (data.mdb grows until cleared)"
fi
flush_rows
if [ "${R2_HAS_MUX:-0}" = "1" ]; then
grp "mux"

if [ -n "$R2MUX_PID" ]; then
  line ok "mux $R2MUX_PID $(short_up "$R2MUX_UP") ${R2MUX_CPU}% rss $(rss_gb "$r2mux_rss") fd $(kfmt "$r2mux_fds")"
  if [ "$R2MUX_HAS_HIST" = "1" ]; then
    line info "hist conns $mhest ev $mx_hist_ev skip $mx_hist_skip down $mx_hist_down"
    if [ "$mx_hist_down_delta" -gt "$MUX_HIST_DOWN_WARN" ] && [ -n "$R2H_PID" ]; then
      if [ "$mx_hist_down_delta" -ge "$MUX_HIST_DOWN_CRIT" ]; then
        line crit "mux hist unavailable +$mx_hist_down_delta since last sample - hist is up but queries are failing; check hist log/upstream"
      else
        line warn "mux hist unavailable +$mx_hist_down_delta since last sample (hist restart or transient)"
      fi
    fi
  else
    line info "recent-only (no hist)"
  fi
  flush_rows
  if [ "$R2MUX_HAS_HIST" = "1" ]; then
    jand=""; [ -n "$delq_ack_age" ] && jand=", last apply ${delq_ack_age}s ago"
    if [ "$delq_pending" -eq 0 ]; then
      line info "delq drained (k5 queued $mx_k5q$jand)"
    else
      line info "delq ${delq_pending}B pending apply (k5 queued $mx_k5q$jand)"
    fi
    if [ "$delq_pending" -gt "$DELQ_WARN_BYTES" ]; then
      line warn "kind-5 delq backlog ${delq_pending}B - janitor not draining (strfry delete)"
    elif [ "$m_delq_stall" = "1" ]; then
      line warn "kind-5 delq ${delq_pending}B unapplied for ${m_delq_lstall}s - janitor stale? (${R2_JAN_UNIT:-janitor})"
    fi
  else
    line info "delq disabled (recent-only)"
  fi
else
  if [ "$R2MUX_ENABLED" = "enabled" ]; then
    line crit "relaymux enabled but NOT RUNNING (port $R2_PORT down)"
  else
    line info "mux disabled (direct recent relay)"
  fi
fi
if [ -n "$R2JAN_PID" ]; then
  line ok "jan $R2JAN_PID $(short_up "$R2JAN_UP")"
elif [ "$R2MUX_HAS_HIST" = "0" ]; then
  line info "jan off (no hist)"
else
  line crit "deletion janitor NOT RUNNING - old-shard kind-5 targets will accumulate"
fi
flush_rows
fi
grp "write"

if [ -n "$R2WARDEN_PID" ]; then
  line ok "warden $R2WARDEN_PID $(short_up "$R2W_UP")"
  [ -z "$m_stack_stats" ] && line warn "warden LMDB stats unavailable (check $WSTATS and $PY)"
  warden_mem_line "$m_rss" "$m_anon" "$m_rfile" "$m_fsz" "$m_map" "$m_fsz_rate" "$m_ent_rate" "$m_win" "$m_feed_entries"
  [ "${m_mapfull:-0}" -gt 0 ] && line crit "warden LMDB MAP_FULL ${m_mapfull}x in recent log - feed env wedged at mapsize cap; raise [db] map_size in warden.toml"
  [ "${m_readto:-0}" -gt 0 ] && line crit "warden plugin TIMED OUT ${m_readto}x in recent log - writes rejected 'internal error' (10s respawn loop)"
  if [ "${m_ierr:-0}" -ge "$PLUGIN_IERR_CRIT" ] || { [ "${m_ierr:-0}" -ge "$PLUGIN_IERR_WARN" ] && [ "${m_readto:-0}" -gt 0 ]; }; then
    line crit "write policy blocked ${m_ierr}x 'internal error' in recent log - plugin failing to answer"
  elif [ "${m_ierr:-0}" -ge "$PLUGIN_IERR_WARN" ]; then
    line warn "write policy blocked ${m_ierr}x 'internal error' in recent log (1 lost event = in-flight during plugin restart; CRIT at 3+)"
  fi
  [ "${m_resized:-0}" -gt 0 ] && line warn "MDB_MAP_RESIZED ${m_resized}x in recent log - mapsize mismatch between warden processes/readers"
  if [ "${m_plugerr:-0}" -gt 0 ] && [ "${m_readto:-0}" -eq 0 ]; then
    line warn "Plugin error ${m_plugerr}x in recent log (non-timeout, e.g. pipe break on restart)"
  fi
  case "$R2W_UP" in
    *-*) : ;;
    *:*:*) : ;;
    *:*) mws=$(( 10#${R2W_UP%%:*} * 60 + 10#${R2W_UP##*:} ))
         [ "$mws" -lt "$PLUGIN_UP_WARN" ] && line warn "warden plugin up only ${R2W_UP} - respawn-looping? (see plugin CRIT lines / $MLOG)" ;;
  esac
  IFS='|' read -r m_wr m_wi <<< "$(wave_stats "$MLOG")"
  line info "writes rejected ${m_wr}/s ${m_wi} IPs"
  if [ "${m_wr:-0}" -ge "$WAVE_WARN_RATE" ] && [ "${m_wi:-0}" -ge "$WAVE_WARN_IPS" ]; then
    line warn "distributed write flood: ${m_wr}/s across ${m_wi} IPs"
  fi
  flush_rows
  grp "verdict"
  if [ -n "$R2DISC_PID" ]; then
    line ok "discernd $R2DISC_PID $(short_up "$R2D_UP")"
  else
    line crit "discernd NOT running - barzakh fail-closed (unknown p-tagged kind-1 REJECTED); systemctl --user restart $R2_DISCERND_UNIT"
  fi
  if [ -n "$m_hb_age" ]; then
    if [ "$m_hb_status" = "2" ]; then
      line crit "hb DOWN (status=2, age ${m_hb_age}s)"
    elif [ "$m_hb_age" -ge "$HB_CRIT" ]; then
      line crit "hb stale ${m_hb_age}s - barzakh fail-closed"
    elif [ "$m_hb_status" = "1" ]; then
      line warn "hb degraded: LLM breaker open (${m_hb_age}s)"
    elif [ "$m_hb_age" -ge "$HB_WARN" ]; then
      line warn "hb ${m_hb_age}s old (writes every 30s)"
    else
      line ok "hb ${m_hb_age}s"
    fi
  elif [ -n "$R2DISC_PID" ]; then
    line warn "no heartbeat in discern.mdb (just started?)"
  fi
  m_strike=$(strikes_info "$WSTRK")
  if [ "$m_seq" -gt 0 ]; then
    # Stall state is computed pre-state-write (see gather); render only.
    if [ "$m_seq_stall" = "1" ]; then
      if [ "$m_seq_lstall" -ge "$STALL_CRIT" ]; then
        line crit "feed seq stalled at $m_seq for ${m_seq_lstall}s - verdict writes failing (check MAP_FULL / plugin errors)${m_strike:+; $m_strike}"
      else
        line warn "feed seq stalled at $m_seq for ${m_seq_lstall}s - verdict writes failing? comp2 blind${m_strike:+; $m_strike}"
      fi
    else
      line info "seq $m_seq +$m_seq_rate/s${m_strike:+ $m_strike}"
    fi
  elif [ -n "$m_strike" ]; then
    line info "$m_strike"
  fi
  flush_rows
  if [ -f "$WFLD" ]; then
    wtop=$(tail -200 "$WFLD" 2>/dev/null | awk '{print $2}' | sort | uniq -c | sort -rn | head -1)
    wsz=$(stat -c %s "$WFLD" 2>/dev/null); [ "${wsz:-0}" -gt "$((FLOOD_LOG_WARN_MB * 1048576))" ] && line warn "warden-flood.log $((wsz/1048576))MB - rotate/truncate soon"
  fi
else
  line crit "write-policy warden NOT running (plugin spawns on first write; send a test event or check $MLOG)"
fi

grp "sockets"
if [ "$R2_PID" = "" ]; then : # relay dead already flagged
elif [ "$mbl" = "" ]; then
  line crit "port $R2_PORT not listening"
elif [ "$mbl" -gt "$BACKLOG_CRIT" ]; then
  line crit "listen backlog $mbl/$BACKLOG_CAP - jammed, restart $R2_RELAY_UNIT now"
elif [ "$mbl" -gt "$BACKLOG_WARN" ]; then
  line warn "listen backlog $mbl/$BACKLOG_CAP - elevated"
else
  line ok "backlog $mbl/$BACKLOG_CAP"
fi

if [ -n "$R2MUX_PID" ]; then
  if [ "$mcw" -gt "$CLOSEWAIT_CRIT" ]; then
    line crit "mux close-wait $mcw - socket reap spiral; restart relaymux (fd-leak build?)"
  elif [ "$mcw" -gt "$CLOSEWAIT_WARN" ]; then
    line warn "mux close-wait $mcw - sockets not reaped (older builds leaked fds; current build should stay low)"
  else
    line ok "mux close-wait $mcw"
  fi
else
  if [ "$mcw" -gt "$CLOSEWAIT_CRIT" ]; then
    line crit "close-wait $mcw - reaping spiral (wedge signature)"
  elif [ "$mcw" -gt "$CLOSEWAIT_WARN" ]; then
    line warn "close-wait $mcw - growing"
  else
    line ok "close-wait $mcw"
  fi
fi
flush_rows
grp "traffic"

if [ -f "$MLOG" ]; then
  [ "$m_rl_rate" -gt "${R2_RL_WARN:-100}" ] && line warn "heavy REQ flood (${m_rl_rate}/s rejected) - caps absorbing"
  [ "$m_sh_rate" -gt "${R2_SH_WARN:-10}" ] && line warn "global cap engaged (${m_sh_rate}/s shed)"
  [ "$m_szmb" -gt "$LOG_WARN_MB" ] && line warn "relay log ${m_szmb}MB - rotate/truncate soon"
fi

# Same direct event-insertion check as relay 1.
if [ -n "$R2_PID" ] && [ -f "$MLOG" ]; then
  if [ "$m_ins_rot" = "1" ]; then
    line info "ins n/a (rotated)"
  elif [ "$m_ins_stall" = "1" ]; then
    if [ "$m_ins_lstall" -ge "$STALL_CRIT" ]; then
      line crit "event insertions STALLED ${m_ins_lstall}s - write path down? (check write policy / MAP_FULL / disk)"
    else
      line warn "no event insertions for ${m_ins_lstall}s - write path failing or quiet traffic?"
    fi
  else
    if [ -n "$m_ins_avg" ]; then
      line info "ins +$m_ins_rate/s (avg $m_ins_avg) eph +$m_ephe_rate/s"
    else
      line info "ins +$m_ins_rate/s (avg n/a) eph +$m_ephe_rate/s"
    fi
  fi
fi
if [ -n "$m_sent" ]; then
  if [ -n "$m_sent_bytes_rate" ]; then
    line info "sent ${m_sent_rate}/s $(bwmb "$m_sent_bytes_rate") to clients"
  else
    line info "sent ${m_sent_rate}/s to clients"
  fi
fi
render_fanout_stats "$m_fan_mode" "$m_fan_ing" "$m_fan_per" "$m_fan_glb" "$m_fan_att" "$m_fan_drop_s" "$m_fan_pauses" "$m_fan_bans" "$m_fan_overflow" "$m_fan_near" "$m_fan_win_ov" "$m_fan_win_drop_s" "$m_fan_win_pauses" "$m_fan_win_bans" "$m_fan_win_near" "$m_fan_top_ratio" "$m_fan_top_ip"
flush_rows
grp "probes"
if [ -n "$R2_PID" ]; then
  if [ "$SELF_SKIP" != "1" ]; then
    case "$m_st" in
      ok\ *) line ok "self eph ${m_st#ok }ms" ;;
      fail*) line crit "self eph FAILED (${PROBE_TIMEOUT}s): ${m_st#fail }" ;;
      *) line crit "write self-test (ephemeral): helper produced no result (check $SELFTEST)" ;;
    esac
    case "$m_pst" in
      ok\ *) line ok "self per ${m_pst#ok }ms" ;;
      fail*) line crit "self per FAILED (${PROBE_TIMEOUT}s): ${m_pst#fail }" ;;
      *) line crit "write self-test (persistent): helper produced no result (check $SELFTEST)" ;;
    esac
  fi
  [ "$READ_SKIP" != "1" ] && read_line "$m_rd"
  [ -n "$R2MET" ] && render_writer_metrics "$R2MET"
fi

fi

# ---------------- shared ----------------
sect_sp "shared" "$M"
grp "front" "$M"
line info "conns $est443"
[ "$c_cap" -gt "$CONN_CAP_WARN_IPS" ] && line warn "connflood $c_cap IPs at cap ($CONN_CAP)" || line ok "connflood $c_cap (cap $CONN_CAP)"
if [ "$NET_BW" = "1" ] && [ -n "$NET_IF" ]; then
  if [ "$nic_rate_ok" = "1" ]; then
    if [ "$NET_SPEED_MBPS" -gt 0 ]; then
      net_disp="net $NET_IF rx $(bwmb "$nic_rx_rate") ${nic_rx_pct}% tx $(bwmb "$nic_tx_rate") ${nic_tx_pct}% (${NET_SPEED_MBPS}Mbps)"
      nic_peak=$nic_rx_pct; [ "$nic_tx_pct" -gt "$nic_peak" ] && nic_peak=$nic_tx_pct
      if [ "$nic_peak" -ge "$NIC_CRIT_PCT" ]; then line crit "$net_disp"
      elif [ "$nic_peak" -ge "$NIC_WARN_PCT" ]; then line warn "$net_disp"
      else line ok "$net_disp"; fi
    else
      line ok "net $NET_IF rx $(bwmb "$nic_rx_rate") tx $(bwmb "$nic_tx_rate")"
    fi
  else
    line info "net $NET_IF bandwidth n/a (collecting sample)"
  fi
fi
flush_rows
grp "services" "$M"

llm_ok=""; llm_models_ms=""; llm_chat_ms=""; llm_n=""; llm_model_status=""
bunker_ok=""; bunker_health_ms=""; bunker_auth=""

# Optional LLM endpoint: /models proves reachability and configured model,
# the tiny chat probe proves the model actually answers.
if [ "$need_llm" = "1" ] || [ "${#DISCERN_TOMLS[@]}" -gt 0 ] 2>/dev/null; then
  llm_note=""
  if [ "$llm_fresh" != "1" ] && [ -n "$llm_age" ]; then llm_note=" [cached ${llm_age}s]"; fi
  if [ -n "$llm_rd" ]; then
    case "$llm_rd" in
      ok\ *)
        read -r _ lm ln lmod lc lrep <<< "$llm_rd"
        llm_models_ms=${lm#models=}; llm_models_ms=${llm_models_ms%ms}
        llm_chat_ms=${lc#chat=}; llm_chat_ms=${llm_chat_ms%ms}
        llm_n=${ln#n=}; llm_model_status=${lmod#model=}
        case "$llm_models_ms" in ''|*[!0-9]*) llm_models_ms="" ;; esac
        case "$llm_chat_ms" in ''|*[!0-9]*) llm_chat_ms="" ;; esac
        if [ "$lrep" != "reply=yes" ]; then
          llm_ok=0
          line warn "llm endpoint up but returned an empty reply${llm_note}"
        else
          llm_ok=1
          line ok "llm models ${llm_models_ms}ms (${llm_n}, ${llm_model_status}) chat ${llm_chat_ms}ms reply ok${llm_note}"
        fi
        ;;
      fail\ nomodel*)
        llm_ok=0
        line warn "llm configured model missing: ${llm_rd#fail nomodel }${llm_note}"
        ;;
      fail\ helper*)
        llm_ok=0
        line crit "llm probe: ${llm_rd#fail helper } (check $LLMPROBE)${llm_note}"
        ;;
      fail\ models*)
        llm_ok=0
        if [ "$llm_fail_streak" -ge "$LLM_FAIL_WARN" ]; then
          line warn "llm endpoint UNREACHABLE (${llm_fail_streak} consecutive): ${llm_rd#fail models }${llm_note}"
        else
          line info "llm probe blip (${llm_fail_streak}/${LLM_FAIL_WARN}): ${llm_rd#fail models }${llm_note}"
        fi
        ;;
      fail\ chat*)
        llm_ok=0
        if [ "$llm_fail_streak" -ge "$LLM_FAIL_WARN" ]; then
          line warn "llm endpoint up but NOT answering (${llm_fail_streak} consecutive): ${llm_rd#fail chat }${llm_note}"
        else
          line info "llm chat probe blip (${llm_fail_streak}/${LLM_FAIL_WARN}): ${llm_rd#fail chat }${llm_note}"
        fi
        ;;
      *) line crit "llm probe: helper produced no result (check $LLMPROBE)" ;;
    esac
  else
    if [ "$need_llm" = "1" ]; then
      line crit "llm probe: helper produced no result (check $LLMPROBE)"
    else
      line info "llm not probed (no llm_base_url/llm_model configured)"
    fi
  fi
fi

# Optional remote sign+post bunker (kind-1984 reports). /health proves the
# service is up; /npub proves token + signer identity. Never POSTs /sign.
if [ "$need_bunker" = "1" ] || [ -n "${BUNKER_URL:-}" ] || [ "${#BUNKER_ENV_FILES[@]}" -gt 0 ] 2>/dev/null; then
  if [ -n "$bunker_rd" ]; then
    case "$bunker_rd" in
      ok\ *)
        read -r _ bhk bauth <<< "$bunker_rd"
        bunker_health_ms=${bhk#health=}; bunker_health_ms=${bunker_health_ms%ms}
        case "$bunker_health_ms" in ''|*[!0-9]*) bunker_health_ms="" ;; esac
        bunker_auth=${bauth#auth=}
        bunker_ok=1
        if [ "$bunker_auth" = "ok" ]; then
          line ok "bunker health ${bunker_health_ms}ms auth ok"
        else
          line ok "bunker health ${bunker_health_ms}ms auth skipped (token unreadable)"
        fi
        ;;
      fail\ health*)
        bunker_ok=0
        if [ "$bunker_fail_streak" -ge "$BUNKER_FAIL_WARN" ]; then
          line warn "bunker UNREACHABLE (${bunker_fail_streak} consecutive): ${bunker_rd#fail health } - reports will not post"
        else
          line info "bunker health blip (${bunker_fail_streak}/${BUNKER_FAIL_WARN}): ${bunker_rd#fail health }"
        fi
        ;;
      fail\ auth*)
        bunker_ok=0
        if [ "$bunker_fail_streak" -ge "$BUNKER_FAIL_WARN" ]; then
          line warn "bunker health OK but AUTH failed (${bunker_fail_streak} consecutive): ${bunker_rd#fail auth } - check BUNKER_TOKEN / signer identity"
        else
          line info "bunker auth blip (${bunker_fail_streak}/${BUNKER_FAIL_WARN}): ${bunker_rd#fail auth }"
        fi
        ;;
      *) line crit "bunker probe: helper produced no result (check $BUNKERPROBE)" ;;
    esac
  else
    if [ "$need_bunker" = "1" ]; then
      line crit "bunker probe: helper produced no result (check $BUNKERPROBE)"
    else
      line info "bunker not probed (no bunker_url configured)"
    fi
  fi
fi

if [ "$ENABLE_IPREP" = "1" ]; then
  if [ -n "$IPREP_PID" ]; then
    line ok "iprepd $IPREP_PID $(short_up "$IPREP_UP") ledger $(kfmt "$iprep_bytes")B"
  else
    line warn "iprepd NOT running - IP reputation ledger is not being updated (systemctl --user status ${IPREP_UNIT:-iprepd})"
  fi
  [ "$IPREP_WARN" -gt 0 ] && line warn "iprepd $IPREP_WARN warning log line(s) in last 15m"
fi

if [ -n "${R1_ARCHIVER_PGREP:-}" ]; then
  if [ "$R1ARCH_ENABLED" = "disabled" ] && [ -z "$R1ARCH_PID" ]; then
    line info "arch-1 disabled - trace collection off (${R1_ARCHIVER_UNIT:-unit disabled})"
  elif [ -n "$R1ARCH_PID" ]; then
    line ok "arch-1 $R1ARCH_PID $(short_up "$R1ARCH_UP") newest ${R1ARCH_AGE:-?}s"
    [ -n "$R1ARCH_AGE" ] && [ "$R1ARCH_AGE" -gt "$ARCHIVER_STALE_S" ] && line warn "$R1_NAME archiver newest file ${R1ARCH_AGE}s old - tailer stalled?"
    [ "$R1ARCH_WARN" -gt 0 ] && line warn "$R1_NAME archiver $R1ARCH_WARN warning log line(s) in last 15m"
  else
    line warn "$R1_NAME archiver NOT running - trace collection stopped (${R1_ARCHIVER_UNIT:-archiver})"
  fi
fi
if [ "$R2_ENABLED" = "1" ] && [ -n "${R2_ARCHIVER_PGREP:-}" ]; then
  if [ "$R2ARCH_ENABLED" = "disabled" ] && [ -z "$R2ARCH_PID" ]; then
    line info "arch-2 disabled - trace collection off (${R2_ARCHIVER_UNIT:-unit disabled})"
  elif [ -n "$R2ARCH_PID" ]; then
    line ok "arch-2 $R2ARCH_PID $(short_up "$R2ARCH_UP") newest ${R2ARCH_AGE:-?}s"
    [ -n "$R2ARCH_AGE" ] && [ "$R2ARCH_AGE" -gt "$ARCHIVER_STALE_S" ] && line warn "$R2_NAME archiver newest file ${R2ARCH_AGE}s old - tailer stalled?"
    [ "$R2ARCH_WARN" -gt 0 ] && line warn "$R2_NAME archiver $R2ARCH_WARN warning log line(s) in last 15m"
  else
    line warn "$R2_NAME archiver NOT running - trace collection stopped (${R2_ARCHIVER_UNIT:-archiver})"
  fi
fi

if [ "$ENABLE_WOT" = "1" ]; then
  if [ -n "$WOT_PID" ]; then
    line ok "wot $WOT_PID $(short_up "$WOT_UP") ${WOT_CPU}% rss $(rss_gb "$WOT_RS") | entries ${wot_ent_disp} | db ${wot_db_disp} age ${wot_age_disp}"
  else
    line crit "wot builder NOT running - trust scores stale (unit ${WOT_UNIT})"
  fi
  [ "$wot_err" -gt 0 ] && line warn "wot $wot_err warning/error log line(s) in last 15m (journalctl --user -u $WOT_UNIT -p warning)"
  if [ -n "$wot_age" ] && [ "$wot_age" -gt "$WOT_STALE_CRIT" ]; then
    line crit "wot db stale ${wot_age}s - no score writes (recompute every 5m)"
  elif [ -n "$wot_age" ] && [ "$wot_age" -gt "$WOT_STALE_WARN" ]; then
    line warn "wot db stale ${wot_age}s (recompute every 5m)"
  fi
  [ -n "$wot_entries" ] && [ "$wot_entries" -eq 0 ] && line crit "wot tru db empty"
  [ "$wot_reader" -gt 0 ] && line warn "wot stale LMDB readers cleared: $wot_reader"
fi
flush_rows
grp "system" "$M"

if [ "$failed_n" -gt 0 ]; then
  line warn "failed user units: $(printf '%s' "$failed_units" | tr '\n' ' ')"
else
  line ok "user units ok"
fi
if [ "$ENABLE_TLS" = "1" ]; then
  cert_bad=0; cert_disp=""
  for i in "${!CERT_NAMES[@]}"; do
    d="${CERT_DAYS[$i]}"; h="${CERT_NAMES[$i]}"
    case "$d" in ''|*[!0-9-]*) cert_bad=1 ;; *) cert_disp="${cert_disp:+$cert_disp / }$h ${d}d" ;; esac
  done
  if [ "${#CERT_NAMES[@]}" -eq 0 ] || [ "$cert_bad" = "1" ]; then
    line warn "TLS cert expiry check failed (openssl s_client to 127.0.0.1:${FRONT_PORT})"
  elif [ "$CERT_MIN" -lt "$CERT_CRIT_DAYS" ]; then
    line crit "TLS cert expires in ${CERT_MIN}d ($cert_disp) - renew now"
  elif [ "$CERT_MIN" -lt "$CERT_WARN_DAYS" ]; then
    line warn "TLS cert expires in ${CERT_MIN}d ($cert_disp) - check renewal"
  else
    line ok "certs $cert_disp"
  fi
fi
if [ "$ct_max" -gt 0 ]; then
  if [ "$ct_pct" -ge "$CT_CRIT_PCT" ]; then
    line crit "conntrack ${ct_pct}% ($(kfmt "$ct_count")/$(kfmt "$ct_max")) - table nearly full, new conns will drop"
  elif [ "$ct_pct" -ge "$CT_WARN_PCT" ]; then
    line warn "conntrack ${ct_pct}% ($(kfmt "$ct_count")/$(kfmt "$ct_max")) - high"
  else
    line ok "conntrack ${ct_pct}% ($(kfmt "$ct_count")/$(kfmt "$ct_max"))"
  fi
else
  line info "conntrack counters not available"
fi
flush_rows

if [ -z "$dfout" ]; then
  line info "disk usage n/a for $DISK_PATH"
elif [ "$dfout" -ge "$DISK_CRIT_PCT" ]; then line crit "disk ${dfout}%"
elif [ "$dfout" -ge "$DISK_WARN_PCT" ]; then line warn "disk ${dfout}%"
else line ok "disk ${dfout}%"; fi

if [ "$mem_total" -gt 0 ]; then
  mem_disp="mem ${mem_used_pct}% used (avail $(rss_gb "$mem_avail") / $(rss_gb "$mem_total"))"
  if [ "$mem_used_pct" -ge "$MEM_CRIT_PCT" ]; then line crit "$mem_disp"
  elif [ "$mem_used_pct" -ge "$MEM_WARN_PCT" ]; then line warn "$mem_disp"
  else line ok "$mem_disp"; fi
else
  line info "memory counters not available"
fi
if [ "$swap_total" -gt 0 ]; then
  swap_disp="swap ${swap_used_pct}% used ($(rss_gb "$swap_free") free / $(rss_gb "$swap_total"))"
  if [ "$swap_used_pct" -ge "$SWAP_CRIT_PCT" ]; then line crit "$swap_disp"
  elif [ "$swap_used_pct" -ge "$SWAP_WARN_PCT" ]; then line warn "$swap_disp"
  else line ok "$swap_disp"; fi
fi
flush_rows

if [ "$ENABLE_BANS" = "1" ]; then
grp "bans" "$M"
if [ -f "$BAN_LOG" ]; then
  line info "bans ${b_h}/h (c$b_c r$b_r w$b_w d$b_d k$b_k f$b_f)"
  [ "$b_h" -ge "$BANS_WARN_HOUR" ] && line warn "ban burst: $b_h bans in the last hour - attack wave or over-banning? (flood-ban.log)"
  if [ -z "$b_age" ]; then
    line warn "flood-ban-loop: no run end found in log tail - loop dead before the tail? (systemctl status flood-ban-loop)"
  elif [ "$b_age" -ge "$BAN_LOOP_STALE_S" ]; then
    line warn "flood-ban-loop STALE ${b_age}s (last run end $b_le) - loop hung/dead? (systemctl status flood-ban-loop)"
  else
    line info "ban-loop ${b_age}s"
  fi
else
  line info "flood-ban log not found at $BAN_LOG (ban stats unavailable)"
fi
flush_rows
fi

json_escape() {
  local s="$1"
  if [ -z "$s" ]; then printf 'null'; return; fi
  s=${s//\\/\\\\}
  s=${s//\"/\\\"}
  s=${s//$'\n'/\\n}
  s=${s//$'\r'/\\r}
  s=${s//$'\t'/\\t}
  printf '"%s"' "$s"
}

json_num() {
  local s="$1"
  if [[ "$s" =~ ^(-?)0+([0-9]+)([.][0-9]+)?$ ]]; then
    s="${BASH_REMATCH[1]}${BASH_REMATCH[2]}${BASH_REMATCH[3]}"
  elif [[ ! "$s" =~ ^-?[0-9]+([.][0-9]+)?$ ]]; then
    printf 'null'; return
  fi
  printf '%s' "$s"
}

json_add() {
  local -n out="$1"
  if [ "$4" = "str" ]; then
    out+=("$(printf '"%s":%s' "$2" "$(json_escape "$3")")")
  else
    out+=("$(printf '"%s":%s' "$2" "$(json_num "$3")")")
  fi
}

# Surface stats-record failures in the panel and keep a durable line.
stats_warn() { # $1=message $2=errlog
  printf '%s[WARN]%s %sstats record not written: %s%s\n' "$Y" "$N" "$Y" "$1" "$N"
  printf '%s stats record not written: %s\n' "$(date -u '+%FT%TZ')" "$1" >> "$2" 2>/dev/null
  warn=$((warn+1)); warn_msgs+=("stats record not written: $1")
}

record_stats() {
  local -a lj=() mj=() sj=()
  local lo mo so rec f week l_sc m_sc relay2_field=""
  local lp95 lw95 lb mp95 mw95 mb cert1="" cert2=""
  l_sc=$(printf '%s\n' "$l_strike" | awk '/^strikes /{print $2; exit}')
  m_sc=$(printf '%s\n' "$m_strike" | awk '/^strikes /{print $2; exit}')
  lp95=$(metric_p95_ms "$R1MET" nostr_writer_plugin_seconds)
  lw95=$(metric_p95_ms "$R1MET" nostr_writer_write_seconds)
  lb=$(printf '%s\n' "$R1MET" | awk '$1 == "nostr_writer_batch_msgs_last" { print $2; exit }')
  mp95=$(metric_p95_ms "$R2MET" nostr_writer_plugin_seconds)
  mw95=$(metric_p95_ms "$R2MET" nostr_writer_write_seconds)
  mb=$(printf '%s\n' "$R2MET" | awk '$1 == "nostr_writer_batch_msgs_last" { print $2; exit }')

  json_add lj http_code "$code" num
  json_add lj http_seconds "$lat" num
  json_add lj conns "$lest" num
  json_add lj relay_pid "$R1_PID" num
  json_add lj relay_exe "$R1_EXE" str
  json_add lj relay_uptime "$R1_UP" str
  json_add lj relay_cpu "$R1_CPU" num
  json_add lj warden_pid "$R1WARDEN_PID" num
  json_add lj warden_uptime "$R1W_UP" str
  json_add lj discernd_pid "$R1DISC_PID" num
  json_add lj discernd_uptime "$R1D_UP" str
  json_add lj req_flood_total "$l_rl" num
  json_add lj req_flood_rate "$l_rl_rate" num
  json_add lj shed_total "$l_sh" num
  json_add lj shed_rate "$l_sh_rate" num
  json_add lj inserted_total "$l_ins" num
  json_add lj inserted_rate "$l_ins_rate" num
  json_add lj inserted_avg "$l_ins_avg" num
  json_add lj ephemeral_total "$l_ephe" num
  json_add lj ephemeral_rate "$l_ephe_rate" num
  json_add lj events_sent_total "$l_sent" num
  json_add lj events_sent_rate "$l_sent_rate" num
  json_add lj events_sent_bytes_total "$l_sent_bytes" num
  json_add lj events_sent_bytes_rate "$l_sent_bytes_rate" num
  json_add lj fanout_mode "$l_fan_mode" str
  json_add lj fanout_ingress_s "$l_fan_ing" num
  json_add lj fanout_per_ip_budget_s "$l_fan_per" num
  json_add lj fanout_global_budget_s "$l_fan_glb" num
  json_add lj fanout_attempted_s "$l_fan_att" num
  json_add lj fanout_drop_max_s "$l_fan_win_drop_s" num
  json_add lj fanout_overflow_5m "$l_fan_win_ov" num
  json_add lj fanout_pauses_5m "$l_fan_win_pauses" num
  json_add lj fanout_bans_5m "$l_fan_win_bans" num
  json_add lj fanout_top_ratio "$l_fan_top_ratio" num
  json_add lj relay_log_mb "$l_szmb" num
  json_add lj db_bytes "$l_dbsz" num
  json_add lj db_bytes_per_hour "$l_db_rate" num
  json_add lj warden_rss_kb "$l_rss" num
  json_add lj warden_anon_kb "$l_anon" num
  json_add lj warden_file_kb "$l_rfile" num
  json_add lj feed_bytes "$l_fsz" num
  json_add lj feed_map_bytes "$l_map" num
  json_add lj feed_bytes_per_hour "$l_fsz_rate" num
  json_add lj feed_entries "$l_feed_entries" num
  json_add lj feed_entries_per_hour "$l_ent_rate" num
  json_add lj feed_seq "$l_seq" num
  json_add lj feed_seq_per_s "$l_seq_rate" num
  json_add lj heartbeat_age_s "$l_hb_age" num
  json_add lj heartbeat_status "$l_hb_status" num
  json_add lj reader_cleared "$l_reader_cleared" num
  json_add lj map_full "$l_mapfull" num
  json_add lj map_resized "$l_resized" num
  json_add lj plugin_timeouts "$l_readto" num
  json_add lj plugin_errors "$l_plugerr" num
  json_add lj internal_errors "$l_ierr" num
  json_add lj listen_backlog "$lbl" num
  json_add lj close_wait "$lcw" num
  json_add lj write_rate_s "$l_wr" num
  json_add lj write_ips "$l_wi" num
  json_add lj strikes "$l_sc" num
  json_add lj self_ephemeral "$l_st" str
  json_add lj self_persistent "$l_pst" str
  json_add lj read_probe "$l_rd" str
  json_add lj writer_p95_plugin_ms "$lp95" num
  json_add lj writer_p95_write_ms "$lw95" num
  json_add lj writer_batch_last "$lb" num

if [ "$R2_ENABLED" = "1" ]; then
  json_add mj http_code "$mcode" num
  json_add mj http_seconds "$mlat" num
  json_add mj conns "$mest" num
  json_add mj recent_pid "$R2_PID" num
  json_add mj recent_exe "$R2_EXE" str
  json_add mj recent_uptime "$R2_UP" str
  json_add mj recent_cpu "$R2_CPU" num
  json_add mj hist_pid "$R2H_PID" num
  json_add mj hist_exe "$R2H_EXE" str
  json_add mj hist_uptime "$R2H_UP" str
  json_add mj hist_cpu "$R2H_CPU" num
  json_add mj hist_db_bytes "$mh_dbsz" num
  json_add mj hist_reader_cleared "$m_reader_cleared_hist" num
  json_add mj hist_conns "$mhest" num
  json_add mj mux_pid "$R2MUX_PID" num
  json_add mj mux_uptime "$R2MUX_UP" str
  json_add mj mux_cpu "$R2MUX_CPU" num
  json_add mj mux_rss_kb "$r2mux_rss" num
  json_add mj mux_fds "$r2mux_fds" num
  json_add mj mux_hist_events "$mx_hist_ev" num
  json_add mj mux_hist_skipped "$mx_hist_skip" num
  json_add mj mux_hist_unavailable "$mx_hist_down" num
  json_add mj mux_hist_unavailable_delta "$mx_hist_down_delta" num
  json_add mj mux_kind5_queued "$mx_k5q" num
  json_add mj mux_kind5_ack_age_s "$delq_ack_age" num
  json_add mj delq_bytes "$delq_sz" num
  json_add mj delq_acked "$delq_ack" num
  json_add mj delq_pending "$delq_pending" num
  json_add mj janitor_pid "$R2JAN_PID" num
  json_add mj janitor_uptime "$R2JAN_UP" str
  json_add mj warden_pid "$R2WARDEN_PID" num
  json_add mj warden_uptime "$R2W_UP" str
  json_add mj discernd_pid "$R2DISC_PID" num
  json_add mj discernd_uptime "$R2D_UP" str
  json_add mj req_flood_total "$m_rl" num
  json_add mj req_flood_rate "$m_rl_rate" num
  json_add mj shed_total "$m_sh" num
  json_add mj shed_rate "$m_sh_rate" num
  json_add mj inserted_total "$m_ins" num
  json_add mj inserted_rate "$m_ins_rate" num
  json_add mj inserted_avg "$m_ins_avg" num
  json_add mj ephemeral_total "$m_ephe" num
  json_add mj ephemeral_rate "$m_ephe_rate" num
  json_add mj events_sent_total "$m_sent" num
  json_add mj events_sent_rate "$m_sent_rate" num
  json_add mj events_sent_bytes_total "$m_sent_bytes" num
  json_add mj events_sent_bytes_rate "$m_sent_bytes_rate" num
  json_add mj fanout_mode "$m_fan_mode" str
  json_add mj fanout_ingress_s "$m_fan_ing" num
  json_add mj fanout_per_ip_budget_s "$m_fan_per" num
  json_add mj fanout_global_budget_s "$m_fan_glb" num
  json_add mj fanout_attempted_s "$m_fan_att" num
  json_add mj fanout_drop_max_s "$m_fan_win_drop_s" num
  json_add mj fanout_overflow_5m "$m_fan_win_ov" num
  json_add mj fanout_pauses_5m "$m_fan_win_pauses" num
  json_add mj fanout_bans_5m "$m_fan_win_bans" num
  json_add mj fanout_top_ratio "$m_fan_top_ratio" num
  json_add mj relay_log_mb "$m_szmb" num
  json_add mj db_bytes "$m_dbsz" num
  json_add mj db_bytes_per_hour "$m_db_rate" num
  json_add mj warden_rss_kb "$m_rss" num
  json_add mj warden_anon_kb "$m_anon" num
  json_add mj warden_file_kb "$m_rfile" num
  json_add mj feed_bytes "$m_fsz" num
  json_add mj feed_map_bytes "$m_map" num
  json_add mj feed_bytes_per_hour "$m_fsz_rate" num
  json_add mj feed_entries "$m_feed_entries" num
  json_add mj feed_entries_per_hour "$m_ent_rate" num
  json_add mj feed_seq "$m_seq" num
  json_add mj feed_seq_per_s "$m_seq_rate" num
  json_add mj heartbeat_age_s "$m_hb_age" num
  json_add mj heartbeat_status "$m_hb_status" num
  json_add mj reader_cleared "$m_reader_cleared" num
  json_add mj map_full "$m_mapfull" num
  json_add mj map_resized "$m_resized" num
  json_add mj plugin_timeouts "$m_readto" num
  json_add mj plugin_errors "$m_plugerr" num
  json_add mj internal_errors "$m_ierr" num
  json_add mj listen_backlog "$mbl" num
  json_add mj close_wait "$mcw" num
  json_add mj write_rate_s "$m_wr" num
  json_add mj write_ips "$m_wi" num
  json_add mj strikes "$m_sc" num
  json_add mj self_ephemeral "$m_st" str
  json_add mj self_persistent "$m_pst" str
  json_add mj read_probe "$m_rd" str
  json_add mj writer_p95_plugin_ms "$mp95" num
  json_add mj writer_p95_write_ms "$mw95" num
  json_add mj writer_batch_last "$mb" num
fi

  json_add sj conns_443 "$est443" num
  json_add sj connflood_ips "$c_cap" num
  json_add sj llm_ok "$llm_ok" num
  json_add sj llm_models_ms "$llm_models_ms" num
  json_add sj llm_chat_ms "$llm_chat_ms" num
  json_add sj llm_models "$llm_n" num
  json_add sj llm_model_status "$llm_model_status" str
  json_add sj llm_fail_streak "$llm_fail_streak" num
  json_add sj bunker_ok "$bunker_ok" num
  json_add sj bunker_health_ms "$bunker_health_ms" num
  json_add sj bunker_auth "$bunker_auth" str
  json_add sj bunker_fail_streak "$bunker_fail_streak" num
  json_add sj iprepd_pid "$IPREP_PID" num
  json_add sj iprepd_uptime "$IPREP_UP" str
  json_add sj iprepd_warn_15m "$IPREP_WARN" num
  json_add sj iprepd_ledger_bytes "$iprep_bytes" num
  json_add sj archiver_1_pid "$R1ARCH_PID" num
  json_add sj archiver_1_uptime "$R1ARCH_UP" str
  json_add sj archiver_1_age_s "$R1ARCH_AGE" num
  json_add sj archiver_1_warn_15m "$R1ARCH_WARN" num
  json_add sj archiver_2_pid "$R2ARCH_PID" num
  json_add sj archiver_2_uptime "$R2ARCH_UP" str
  json_add sj archiver_2_age_s "$R2ARCH_AGE" num
  json_add sj archiver_2_warn_15m "$R2ARCH_WARN" num
  json_add sj failed_units_n "$failed_n" num
  [ "${#CERT_DAYS[@]}" -gt 0 ] 2>/dev/null && cert1="${CERT_DAYS[0]}"
  [ "${#CERT_DAYS[@]}" -gt 1 ] 2>/dev/null && cert2="${CERT_DAYS[1]}"
  json_add sj cert_days_1 "$cert1" num
  json_add sj cert_days_2 "$cert2" num
  json_add sj conntrack_count "$ct_count" num
  json_add sj conntrack_max "$ct_max" num
  json_add sj conntrack_pct "$ct_pct" num
  json_add sj net_if "$NET_IF" str
  json_add sj net_speed_mbps "$NET_SPEED_MBPS" num
  json_add sj net_rx_bytes "$nic_rx_bytes" num
  json_add sj net_tx_bytes "$nic_tx_bytes" num
  json_add sj net_rx_bytes_per_s "$nic_rx_rate" num
  json_add sj net_tx_bytes_per_s "$nic_tx_rate" num
  json_add sj net_rx_pct "$nic_rx_pct" num
  json_add sj net_tx_pct "$nic_tx_pct" num
  json_add sj bans_hour "$b_h" num
  json_add sj bans_conn "$b_c" num
  json_add sj bans_req "$b_r" num
  json_add sj bans_warden "$b_w" num
  json_add sj bans_daily "$b_d" num
  json_add sj bans_weekly "$b_k" num
  json_add sj bans_fanout "$b_f" num
  json_add sj ban_loop_age_s "$b_age" num
  json_add sj disk_pct "$dfout" num
  json_add sj mem_total_kb "$mem_total" num
  json_add sj mem_free_kb "$mem_free" num
  json_add sj mem_available_kb "$mem_avail" num
  json_add sj mem_used_pct "$mem_used_pct" num
  json_add sj swap_total_kb "$swap_total" num
  json_add sj swap_free_kb "$swap_free" num
  json_add sj swap_used_pct "$swap_used_pct" num
  json_add sj wot_pid "$WOT_PID" num
  json_add sj wot_uptime "$WOT_UP" str
  json_add sj wot_cpu "$WOT_CPU" num
  json_add sj wot_rss_kb "$WOT_RS" num
  json_add sj wot_entries "$wot_entries" num
  json_add sj wot_db_bytes "$wot_sz" num
  json_add sj wot_db_age_s "$wot_age" num
  json_add sj wot_reader_cleared "$wot_reader" num
  json_add sj wot_warn_15m "$wot_err" num

  lo=$(IFS=,; printf '{%s}' "${lj[*]}")
  so=$(IFS=,; printf '{%s}' "${sj[*]}")
  if [ "$R2_ENABLED" = "1" ]; then
    mo=$(IFS=,; printf '{%s}' "${mj[*]}")
    relay2_field=",\"$R2_ID\":$mo"
  fi
  local wo co msg
  local -a wja=() cja=()
  for msg in "${warn_msgs[@]}"; do wja+=("$(json_escape "$msg")"); done
  for msg in "${crit_msgs[@]}"; do cja+=("$(json_escape "$msg")"); done
  wo="[$(IFS=,; printf '%s' "${wja[*]}")]"
  co="[$(IFS=,; printf '%s' "${cja[*]}")]"
  rec=$(printf '{"ts":"%s","epoch":%s,"crit":%s,"warn":%s,"warn_msgs":%s,"crit_msgs":%s,"%s":%s%s,"shared":%s}' \
    "$(date -u '+%FT%TZ')" "$now" "$crit" "$warn" "$wo" "$co" "$R1_ID" "$lo" "$relay2_field" "$so")

  local errlog="$LOG_DIR/${STATS_PREFIX}-stats.err"
  if ! mkdir -p "$STATS_DIR" 2>/dev/null; then
    stats_warn "cannot create $STATS_DIR" "$errlog"
    return 0
  fi
  week=$(date -u '+%G-W%V' 2>/dev/null)
  if [ -z "$week" ]; then
    stats_warn "date week lookup failed" "$errlog"
    return 0
  fi
  f="$STATS_DIR/${STATS_PREFIX}-$week.jsonl"
  if ! printf '%s\n' "$rec" >> "$f" 2>/dev/null; then
    stats_warn "append to $f failed" "$errlog"
  fi
  find "$STATS_DIR" -maxdepth 1 -type f -name "${STATS_PREFIX}-*.jsonl" -mmin +43200 -delete 2>/dev/null
}

record_stats

# ---------- verdict ----------
flush_rows
printf '\n'
if [ "$crit" -gt 0 ]; then
  printf '%s>>> CRITICAL: %s issue(s) - ACT NOW (see CRIT lines)%s\n' "$R" "$crit" "$N"
elif [ "$warn" -gt 0 ]; then
  printf '%s>>> WARNING: %s issue(s) - keep an eye%s\n' "$Y" "$warn" "$N"
else
  printf '%s>>> ALL CLEAR%s\n' "$G" "$N"
fi

# ---------- emit buffered panel (stats already recorded) ----------
if [ -n "$PANEL_BUF" ]; then
  exec 1>&3 3>&-
  cat "$PANEL_BUF"
  rm -f "$PANEL_BUF"
  trap - EXIT
fi
exit 0
