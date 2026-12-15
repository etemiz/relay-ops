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


def run(cmd, cwd, stdin=None, stdout=None):
    return subprocess.run(cmd, cwd=cwd, stdin=stdin, stdout=stdout,
                          stderr=subprocess.PIPE, text=False)


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--recent-dir", required=True)
    ap.add_argument("--hist-dir", required=True)
    ap.add_argument("--strfry", required=True)
    ap.add_argument("--boundary", required=True)
    ap.add_argument("--new-boundary", type=int, default=0,
                    help="new T (default: now - 30 days)")
    ap.add_argument("--grace", type=float, default=5.0,
                    help="seconds to wait after raising the write floor")
    ap.add_argument("--delete-older-than", type=int, default=0,
                    help="delete recent events below this timestamp (default oldT)")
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

    print(json.dumps({
        "recent": args.recent_dir, "hist": args.hist_dir,
        "oldT": oldT, "newT": newT, "deleteBelow": deleteBelow,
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
            p = run([args.strfry, "export", "--since", str(oldT),
                     "--until", str(newT - 1), "--fried"], args.recent_dir, stdout=out)
        if p.returncode != 0:
            raise RuntimeError("export failed: " + p.stderr.decode("utf-8", "replace")[-2000:])
        size = os.path.getsize(tmp)
        # 3. Import into historical.
        with open(tmp, "rb") as inp:
            p = run([args.strfry, "import", "--fried"], args.hist_dir, stdin=inp)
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

    # 5. Delete the previous day's already-migrated events from recent. This
    # runs after the read boundary flip, so it cannot hide visible events.
    flt = json.dumps({"until": int(deleteBelow) - 1}, separators=(",", ":"))
    p = run([args.strfry, "delete", "--filter", flt], args.recent_dir)
    if p.returncode != 0:
        print("delete failed (rerun later): " + p.stderr.decode("utf-8", "replace")[-2000:],
              file=sys.stderr)
        return 1
    print(f"deleted recent events until {deleteBelow - 1}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
