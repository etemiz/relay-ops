#!/bin/bash
# flood-ban-loop.sh (bansuite) - run flood-ban.sh every LOOP_INTERVAL seconds,
# forever. The systemd unit (flood-ban-loop) points at the deploy symlink of
# this script; it appends all output to $BAN_LOG.
#
# Watch live: tail -f $(grep BAN_LOG bansuite.conf | cut -d= -f2)
# Stop:       sudo systemctl stop flood-ban-loop
set -u
SCRIPT_DIR="$(cd "$(dirname "$(readlink -f "$0")")" && pwd)"
source "$SCRIPT_DIR/ufwlib.sh" || exit 1
bs_config_init "$0" || exit 1
export BANSUITE_CONFIG="$CONF"   # child flood-ban.sh must find the same config
LOOP_INTERVAL="${LOOP_INTERVAL:-300}"
mkdir -p "$(dirname "$BAN_LOG")" 2>/dev/null

log() { echo "$(date '+%F %T') [loop] $*"; }
log "loop start (pid $$, interval ${LOOP_INTERVAL}s)"

while true; do
  "$SCRIPT_DIR/flood-ban.sh" >> "$BAN_LOG" 2>&1
  sleep "$LOOP_INTERVAL"
done
