#!/usr/bin/env python3
"""Move one time window from the recent shard into the historical shard.

Ordering is chosen so reads stay correct even if the process dies:
1. raise write_floor to newT (new writes in the migration window are rejected)
2. export recent [oldT,newT) with --fried
3. import into historical with --fried
4. atomically advance read_boundary to newT
5. delete recent events below the previous boundary (one-run grace)

If steps 2/3 fail, write_floor is restored to oldT and the boundary is not
advanced. Re-running is safe: import is idempotent and deletion is idempotent.
"""
import argparse
import json
import os
import subprocess
import sys
import tempfile
import time

DAY = 86400


def read_boundary(path):
    with open(path, "r", encoding="utf-8") as f:
        b = json.load(f)
    return int(b["read"]), int(b["write"])


def write_boundary(path, read, write):
    data = json.dumps({"read": int(read), "write": int(write)}, separators=(",", ":")) + "\n"
    d = os.path.dirname(os.path.abspath(path))
    fd, tmp = tempfile.mkstemp(prefix=".boundary.", dir=d)
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as f:
            f.write(data)
            f.flush()
            os.fsync(f.fileno())
        os.replace(tmp, path)
        dfd = os.open(d, os.O_DIRECTORY)
        try:
            os.fsync(dfd)
        finally:
            os.close(dfd)
    finally:
        try:
            os.unlink(tmp)
        except FileNotFoundError:
            pass


def write_cursor(path, value):
    tmp = path + ".tmp"
    with open(tmp, "w", encoding="utf-8") as f:
        f.write(str(int(value)) + "\n")
        f.flush()
        os.fsync(f.fileno())
    os.replace(tmp, path)


def run(cmd, cwd, stdin=None, stdout=None):
    return subprocess.run(cmd, cwd=cwd, stdin=stdin, stdout=stdout,
                          stderr=subprocess.PIPE, text=False)


def strfry_cmd(args, config, *parts):
    cmd = [args.strfry]
    if config:
        cmd += ["--config", config]
    if args.max_event_size > 0:
        cmd += ["--set", "events.maxEventSize=" + str(args.max_event_size)]
    cmd += list(parts)
    return cmd


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--recent-dir", required=True)
    ap.add_argument("--hist-dir", required=True)
    ap.add_argument("--strfry", required=True)
    ap.add_argument("--boundary", required=True)
    ap.add_argument("--recent-config", default="",
                    help="config file passed to strfry for recent (default: ./strfry.conf in recent-dir)")
    ap.add_argument("--hist-config", default="",
                    help="config file passed to strfry for historical (default: ./strfry.conf in hist-dir)")
    ap.add_argument("--max-event-size", type=int, default=0,
                    help="override events.maxEventSize via strfry --set (0 = config default)")
    ap.add_argument("--new-boundary", type=int, default=0,
                    help="new T (default: now - 30 days)")
    ap.add_argument("--grace", type=float, default=5.0,
                    help="seconds to wait after raising the write floor")
    ap.add_argument("--delete-older-than", type=int, default=0,
                    help="delete recent events below this timestamp (default oldT)")
    ap.add_argument("--delete-since", type=int, default=None,
                    help="lower bound for batched deletion (default: cursor; without one, delete all older events)")
    ap.add_argument("--delete-cursor", default="",
                    help="delete progress cursor file (default: <boundary>.delete-cursor)")
    ap.add_argument("--delete-chunk-seconds", type=int, default=3600,
                    help="delete recent events in time windows of this size (0 = one filter)")
    ap.add_argument("--delete-sleep", type=float, default=0.25,
                    help="seconds to sleep between deletion chunks")
    ap.add_argument("--apply", action="store_true")
    args = ap.parse_args()

    oldT, oldWrite = read_boundary(args.boundary)
    newT = args.new_boundary or (int(time.time()) - 30 * DAY)
    if newT <= oldT:
        print(f"nothing to do: newT={newT} oldT={oldT}")
        return 0
    if oldWrite != oldT:
        print(f"warning: write floor {oldWrite} differs from read boundary {oldT}", file=sys.stderr)
    deleteBelow = args.delete_older_than or oldT
    if deleteBelow > oldT:
        print("delete-older-than exceeds the previous read boundary", file=sys.stderr)
        return 1
    cursorPath = args.delete_cursor or (args.boundary + ".delete-cursor")
    deleteSince = args.delete_since
    if deleteSince is None:
        try:
            with open(cursorPath, "r", encoding="utf-8") as f:
                deleteSince = int(f.read().strip())
        except FileNotFoundError:
            pass
        except ValueError:
            print(f"invalid delete cursor: {cursorPath}", file=sys.stderr)
            return 1
    if deleteSince is not None and deleteSince < 0:
        print("delete cursor and delete-since must be non-negative", file=sys.stderr)
        return 1

    print(json.dumps({
        "recent": args.recent_dir, "hist": args.hist_dir,
        "recentConfig": args.recent_config or None,
        "histConfig": args.hist_config or None,
        "oldT": oldT, "newT": newT,
        "deleteSince": deleteSince, "deleteBelow": deleteBelow,
        "deleteCursor": cursorPath,
        "apply": args.apply,
    }, indent=2))
    if not args.apply:
        return 0

    # 1. Stop accepting normal writes in the window being exported.
    write_boundary(args.boundary, oldT, newT)
    time.sleep(max(0.0, args.grace))

    tmp = None
    try:
        fd, tmp = tempfile.mkstemp(prefix=".migrate.", suffix=".jsonl", dir=args.recent_dir)
        os.close(fd)
        # 2. Snapshot/export the window.
        with open(tmp, "wb") as out:
            p = run(strfry_cmd(args, args.recent_config, "export", "--since", str(oldT),
                               "--until", str(newT - 1), "--fried"), args.recent_dir, stdout=out)
        if p.returncode != 0:
            raise RuntimeError("export failed: " + p.stderr.decode("utf-8", "replace")[-2000:])
        size = os.path.getsize(tmp)
        # 3. Import into historical.
        with open(tmp, "rb") as inp:
            p = run(strfry_cmd(args, args.hist_config, "import", "--fried"), args.hist_dir, stdin=inp)
        if p.returncode != 0:
            raise RuntimeError("import failed: " + p.stderr.decode("utf-8", "replace")[-2000:])
        # 4. Reads now route the window to historical.
        write_boundary(args.boundary, newT, newT)
        print(f"migrated [{oldT},{newT}) bytes={size}; read/write boundary={newT}")
    except Exception as e:
        write_boundary(args.boundary, oldT, oldWrite)
        print(f"migration failed, restored write floor {oldWrite}: {e}", file=sys.stderr)
        return 1
    finally:
        if tmp:
            try:
                os.unlink(tmp)
            except FileNotFoundError:
                pass

    # 5. Delete already-migrated events from recent. This runs after the read
    # boundary flip, so it cannot hide visible events. Large windows are split
    # into time chunks so the relay writer is not blocked for minutes by one
    # huge delete transaction.
    if deleteSince is None or deleteBelow > deleteSince:
        if deleteSince is not None and args.delete_chunk_seconds > 0:
            start = deleteSince
            while start < deleteBelow:
                end = min(start + args.delete_chunk_seconds, deleteBelow)
                flt = json.dumps({"since": int(start), "until": int(end) - 1},
                                 separators=(",", ":"))
                p = run(strfry_cmd(args, args.recent_config, "delete", "--filter", flt),
                        args.recent_dir)
                if p.returncode != 0:
                    print("delete failed (rerun later): "
                          + p.stderr.decode("utf-8", "replace")[-2000:], file=sys.stderr)
                    return 1
                start = end
                write_cursor(cursorPath, start)
                if start < deleteBelow and args.delete_sleep > 0:
                    time.sleep(args.delete_sleep)
        else:
            # With no cursor there is no known lower bound. Preserve the
            # original cleanup semantics rather than silently skipping all
            # existing events below the previous boundary.
            bounds = {"until": int(deleteBelow) - 1}
            if deleteSince is not None:
                bounds["since"] = int(deleteSince)
            flt = json.dumps(bounds, separators=(",", ":"))
            p = run(strfry_cmd(args, args.recent_config, "delete", "--filter", flt),
                    args.recent_dir)
            if p.returncode != 0:
                print("delete failed (rerun later): "
                      + p.stderr.decode("utf-8", "replace")[-2000:], file=sys.stderr)
                return 1
            write_cursor(cursorPath, deleteBelow)
        print(f"deleted recent events below {deleteBelow}" if deleteSince is None else
              f"deleted recent events [{deleteSince},{deleteBelow})")
    else:
        print("no recent events to delete")
    return 0


if __name__ == "__main__":
    sys.exit(main())
