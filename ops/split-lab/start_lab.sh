#!/usr/bin/env bash
set -euo pipefail

LAB=${LAB:-$HOME/split-lab}
REPO=${REPO:-$HOME/o/relay-ops}
BIN=${BIN:-$HOME/relay-dir/relay-binary}
GO=${GO:-$HOME/.local/go/bin/go}
mkdir -p "$LAB/logs"

config() {
  local port=$1
  cat <<EOF
db = "./db/"
dbParams { maxreaders = 64
    mapsize = 1099511627776
    noReadAhead = true
}
events {
    maxEventSize = 65536
    rejectEventsNewerThanSeconds = 900
    rejectEventsOlderThanSeconds = 94608000
    rejectEphemeralEventsOlderThanSeconds = 60
    ephemeralEventsLifetimeSeconds = 300
    maxNumTags = 2000
    maxTagValSize = 1024
}
relay {
    bind = "127.0.0.1"
    port = $port
    nofiles = 0
    realIpHeader = "x-real-ip"
    auth { enabled = false serviceUrl = "" }
    info {
        name = "split-lab-$port"
        description = "isolated mux lab"
        pubkey = ""
        self = ""
        contact = ""
        icon = ""
        banner = ""
        privacy = ""
        terms = ""
        nips = ""
    }
    maxWebsocketPayloadSize = 131072
    maxReqFilterSize = 200
    autoPingSeconds = 240
    enableTcpKeepalive = false
    queryTimesliceBudgetMicroseconds = 10000
    maxFilterLimit = 500
    maxFilterLimitCount = 100000
    maxSubsPerConnection = 1000
    maxReqPerIPPerDecaSec = 0
    maxReqPerDecaSecGlobal = 0
    maxEventPerIPPerDecaSec = 0
    maxEventPerDecaSecGlobal = 0
    writePolicy { plugin = "" timeoutSeconds = 30 }
    compression { enabled = false slidingWindow = false }
    logging { dumpInAll = false dumpInEvents = false dumpInReqs = false dbScanPerf = false invalidEvents = false }
    numThreads { ingester = 2 reqWorker = 4 reqMonitor = 2 negentropy = 1 }
    negentropy { enabled = false maxSyncEvents = 100000 }
    filterValidation { enabled = false maxFiltersPerReq = 3 minFiltersPerReq = 1 maxKindsPerFilter = 3 allowedKinds = "" requireAuthorOrTag = false }
}
EOF
}

prepare() {
  local name=$1 port=$2 input=$3
  local dir="$LAB/$name"
  mkdir -p "$dir/db" "$dir/logs"
  config "$port" > "$dir/strfry.conf"
  if [ ! -s "$dir/db/data.mdb" ]; then
    echo "importing $name from $input"
    ( cd "$dir" && "$BIN" import --no-verify < "$input" ) > "$dir/logs/import.log" 2>&1
  fi
}

wait_http() {
  local port=$1
  for _ in $(seq 1 100); do
    if curl -fsS --max-time 1 -H 'Accept: application/nostr+json' "http://127.0.0.1:$port/" >/dev/null 2>&1; then
      return 0
    fi
    sleep 0.1
  done
  echo "port $port did not answer" >&2
  return 1
}

start_one() {
  local name=$1 port=$2
  local dir="$LAB/$name"
  if [ -f "$dir/pid" ] && kill -0 "$(cat "$dir/pid")" 2>/dev/null; then
    echo "$name already running pid=$(cat "$dir/pid")"
  else
    setsid bash -c 'cd "$0"; echo $$ > "$1"; exec "$2" relay' \
      "$dir" "$dir/pid" "$BIN" > "$dir/logs/relay.log" 2>&1 < /dev/null &
    echo "$name started pid=$(cat "$dir/pid")"
  fi
  wait_http "$port"
}

start_mux() {
  if [ -f "$LAB/mux.pid" ] && kill -0 "$(cat "$LAB/mux.pid")" 2>/dev/null; then
    echo "mux already running pid=$(cat "$LAB/mux.pid")"
    return 0
  fi
  mkdir -p "$REPO/dist"
  ( cd "$REPO" && "$GO" build -o dist/relaymux ./mux )
  setsid bash -c 'cd "$1"; echo $$ > "$2"; exec "${@:3}"' \
    _ "$LAB" "$LAB/mux.pid" "$REPO/dist/relaymux" \
    --listen 127.0.0.1:17790 \
    --recent ws://127.0.0.1:17777 \
    --hist ws://127.0.0.1:17778 \
    --max-filter-limit 500 \
    --max-filters 200 \
    --max-message-bytes 1048576 \
    --max-filter-bytes 130000 \
    --max-buffered-events 10000 \
    --boundary "$LAB/boundary.json" \
    --deletion-queue "$LAB/deletions.jsonl" \
    --hist-dir "$LAB/hist" \
    --strfry "$BIN" \
    > "$LAB/logs/mux.log" 2>&1 < /dev/null &
  sleep 0.2
  echo "mux started pid=$(cat "$LAB/mux.pid")"
  for _ in $(seq 1 100); do
    if curl -fsS --max-time 1 "http://127.0.0.1:17790/_mux/metrics" >/dev/null 2>&1; then
      return 0
    fi
    sleep 0.1
  done
  echo "mux did not answer" >&2
  return 1
}

stop_pid() {
  local f=$1
  if [ -f "$f" ]; then
    local pid
    pid=$(cat "$f")
    if kill -0 "$pid" 2>/dev/null; then
      kill "$pid" 2>/dev/null || true
      for _ in $(seq 1 50); do
        kill -0 "$pid" 2>/dev/null || break
        sleep 0.1
      done
    fi
    rm -f "$f"
  fi
}

case "${1:-start}" in
  start)
    [ -f "$LAB/recent.jsonl" ] || { echo "run build_lab.py first" >&2; exit 1; }
    prepare recent 17777 "$LAB/recent.jsonl"
    prepare hist 17778 "$LAB/hist.jsonl"
    prepare all 17779 "$LAB/all.jsonl"
    start_one recent 17777
    start_one hist 17778
    start_one all 17779
    start_mux
    ;;
  stop)
    stop_pid "$LAB/mux.pid"
    stop_pid "$LAB/all/pid"
    stop_pid "$LAB/hist/pid"
    stop_pid "$LAB/recent/pid"
    ;;
  status)
    for n in recent hist all; do
      if [ -f "$LAB/$n/pid" ] && kill -0 "$(cat "$LAB/$n/pid")" 2>/dev/null; then
        echo "$n running pid=$(cat "$LAB/$n/pid")"
      else
        echo "$n stopped"
      fi
    done
    if [ -f "$LAB/mux.pid" ] && kill -0 "$(cat "$LAB/mux.pid")" 2>/dev/null; then
      echo "mux running pid=$(cat "$LAB/mux.pid")"
      curl -fsS --max-time 2 http://127.0.0.1:17790/_mux/metrics | head -5
    else
      echo "mux stopped"
    fi
    ;;
  *)
    echo "usage: $0 start|stop|status" >&2
    exit 2
    ;;
esac
