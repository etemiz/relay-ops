#!/usr/bin/env python3
"""
sim replay — component 4 (phase 1): push a historical event stream through
one or both policies and record every verdict.

Inputs:
  events.jsonl : one nostr event per line (strfry export format), PLUS an
                 optional sourceInfo mapping (see --ips). If a feed dump
                 from a live warden run is used instead, each line should
                 be a feed row {"event":..., "ip":...} and --feed-dump is
                 set.
  --warden     : path to the warden binary + its config
  --legacy     : path to the legacy python wp + a working dir for it
                 (optional; only for phase-1 old-vs-new diffs)

Outputs:
  verdicts.jsonl : {"id","action","reason","ip","pubkey"} per event, one
                   file per policy (warden.jsonl, legacy.jsonl)

The warden run is hermetic: temp db dir, empty wot (or --wot to point at
a real one), fresh counters. It exits after stdin EOF, flushing state.

Usage:
  python3 replay.py events.jsonl --warden ../../dist/warden --config \
      warden.toml -o out/ [--legacy wp-26-06-11-lolconfig.py --legacy-dir \
      legacy-work/] [--feed-dump] [--ips ip-map.json]
"""

import argparse
import json
import os
import shutil
import subprocess
import sys
import tempfile


def load_events(path, feed_dump, ip_map_path):
    ip_map = {}
    if ip_map_path:
        with open(ip_map_path) as f:
            ip_map = json.load(f)
    events = []
    with open(path) as f:
        for line in f:
            line = line.strip()
            if not line:
                continue
            if feed_dump:
                row = json.loads(line)
                events.append((row["event"], row.get("ip", "0.0.0.0"),
                               int(row.get("receivedAt", 0))))
            else:
                ev = json.loads(line)
                events.append((ev, ip_map.get(ev.get("pubkey", ""), "127.0.0.1"), 0))
    return events


def replay_warden(events, warden_bin, cfg, out_path, replay_clock):
    lines = []
    for ev, ip, rat in events:
        lines.append(json.dumps({
            "type": "new", "event": ev, "receivedAt": rat,
            "sourceType": "IP4", "sourceInfo": ip,
        }))
    cmd = [warden_bin, "-c", cfg]
    if replay_clock:
        # boot anchored at the first event's time; per-event clock = receivedAt
        epoch = min(rat for _, _, rat in events if rat > 0) if any(
            r for _, _, r in events if r > 0) else 0
        if epoch:
            cmd += ["-replay-epoch", str(epoch)]
    p = subprocess.run(cmd, input="\n".join(lines) + "\n",
                       capture_output=True, text=True, timeout=None)
    if p.returncode != 0:
        raise RuntimeError(f"warden replay failed rc={p.returncode}: {p.stderr[-2000:]}")
    with open(out_path, "w") as out:
        for line in p.stdout.strip().splitlines():
            r = json.loads(line)
            out.write(json.dumps(r) + "\n")
    return out_path


def replay_legacy(events, script, workdir, out_path):
    """Run the legacy python wp on the same stream in an isolated dir.

    The legacy wp writes responses to stdout as
    {"id":..., "action":..., "msg":...}; we mirror replay_warden's output
    format. The legacy script needs its cwd (evs_per_pubk, txt/ etc) —
    workdir must be a prepared copy; we just run with cwd=workdir.
    """
    lines = []
    for ev, ip in events:
        lines.append(json.dumps({
            "type": "new", "event": ev, "receivedAt": 0,
            "sourceType": "IP4", "sourceInfo": ip,
        }))
    p = subprocess.run([os.path.abspath(script)], input="\n".join(lines) + "\n",
                       capture_output=True, text=True, cwd=workdir, timeout=None)
    with open(out_path, "w") as out:
        for line in p.stdout.strip().splitlines():
            try:
                r = json.loads(line)
            except json.JSONDecodeError:
                continue
            out.write(json.dumps({"id": r.get("id"), "action": r.get("action")}) + "\n")
    return out_path


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("events")
    ap.add_argument("--feed-dump", action="store_true",
                    help="input is warden feed rows (event+ip) not raw events")
    ap.add_argument("--ips", help="json map pubkey->source IP for raw-event dumps")
    ap.add_argument("--warden", required=True)
    ap.add_argument("--config", required=True, help="warden.toml for the replay")
    ap.add_argument("-o", "--out", required=True)
    ap.add_argument("--legacy", help="legacy python wp script (phase-1 diffs)")
    ap.add_argument("--legacy-dir", help="prepared working dir for the legacy wp")
    ap.add_argument("--replay-clock", action="store_true",
                    help="event-time pacing: warden boots anchored at the first "
                         "event's receivedAt and clocks valve/counter/strike/"
                         "ephemeral windows on receivedAt instead of wall time "
                         "(REQUIRED for faithful replays of historical dumps)")
    args = ap.parse_args()

    events = load_events(args.events, args.feed_dump, args.ips)
    print(f"loaded {len(events)} events")
    os.makedirs(args.out, exist_ok=True)
    replay_warden(events, args.warden, args.config, os.path.join(args.out, "warden.jsonl"),
                  args.replay_clock)
    print("warden verdicts written")
    if args.legacy:
        events2 = [(ev, ip) for ev, ip, _ in events]
        replay_legacy(events2, args.legacy, args.legacy_dir, os.path.join(args.out, "legacy.jsonl"))
        print("legacy verdicts written")


if __name__ == "__main__":
    main()
