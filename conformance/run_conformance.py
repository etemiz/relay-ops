#!/usr/bin/env python3
"""Run the isolated relay conformance suite.

Example:
    python3 run_conformance.py --binary /path/to/strfry --keep-temp
"""

from __future__ import annotations

import argparse
import json
import shutil
import sys
import time
import traceback
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))

from harness import RelayHarness, TestFailure, make_temp_root
import tests_auth
import tests_core
import tests_http
import tests_limits
import tests_negentropy


GROUPS = [
    ("core", tests_core, True),
    ("auth", tests_auth, True),
    ("negentropy", tests_negentropy, True),
    ("http", tests_http, True),
    ("limits", tests_limits, False),
]


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--binary", required=True, type=Path,
                        help="strfry-compatible relay binary to test")
    parser.add_argument("--work-dir", type=Path, default=None,
                        help="parent directory for temporary test runs")
    parser.add_argument("--keep-temp", action="store_true",
                        help="keep temporary databases, configs, and logs")
    parser.add_argument("--seed", type=int, default=17001)
    parser.add_argument("--group", action="append", default=[],
                        help="only run matching group name (repeatable)")
    parser.add_argument("--filter", default="",
                        help="only run tests whose name contains this string")
    parser.add_argument("--json-report", type=Path, default=None)
    parser.add_argument("--list", action="store_true", help="list tests and exit")
    args = parser.parse_args()

    binary = args.binary.resolve()
    if not binary.is_file():
        print(f"error: binary not found: {binary}", file=sys.stderr)
        return 2

    selected_groups = {g for g in args.group}
    plan = []
    for group_name, module, needs_started_harness in GROUPS:
        if selected_groups and group_name not in selected_groups:
            continue
        tests = module.TESTS
        if args.filter:
            tests = [(name, fn) for name, fn in tests if args.filter in name]
        if tests:
            plan.append((group_name, tests, needs_started_harness))

    if args.list:
        for group_name, tests, _ in plan:
            for name, _ in tests:
                print(f"{group_name}: {name}")
        return 0

    root = make_temp_root(str(args.work_dir) if args.work_dir else None)
    print(f"conformance run root: {root}")
    results = []
    failed = 0

    for group_name, tests, needs_start in plan:
        print(f"\n=== group: {group_name} ({len(tests)} tests) ===")
        group_seed = args.seed + sum(ord(ch) for ch in group_name) * 17
        h = RelayHarness(binary, root / group_name, seed=group_seed)
        if needs_start:
            try:
                h.start()
            except Exception as exc:
                failed += 1
                msg = f"group {group_name} failed to start: {exc}"
                print(f"FAIL {msg}")
                results.append({"group": group_name, "name": "<startup>", "status": "FAIL",
                                "error": msg, "duration_s": 0})
                h.close()
                continue
        try:
            for name, fn in tests:
                started = time.monotonic()
                status = "PASS"
                error = ""
                try:
                    fn(h)
                except TestFailure as exc:
                    status = "FAIL"
                    error = str(exc)
                except Exception as exc:
                    status = "FAIL"
                    error = f"{type(exc).__name__}: {exc}\n{traceback.format_exc()}"
                duration = time.monotonic() - started
                results.append({
                    "group": group_name, "name": name, "status": status,
                    "error": error, "duration_s": round(duration, 3),
                })
                print(f"[{status}] {name} ({duration:.2f}s)")
                if status == "FAIL":
                    failed += 1
                    print(f"       {error.splitlines()[0] if error else ''}")
                    if not needs_start:
                        pass
                    else:
                        tail = h.read_log_tail(3000)
                        if tail:
                            print("  relay log tail:")
                            for line in tail.splitlines()[-12:]:
                                print(f"    {line}")
        finally:
            h.close()

    total = len(results)
    passed = total - failed
    print(f"\nSUMMARY total={total} passed={passed} failed={failed}")
    if args.json_report:
        args.json_report.parent.mkdir(parents=True, exist_ok=True)
        args.json_report.write_text(
            json.dumps({"root": str(root), "total": total, "passed": passed,
                        "failed": failed, "results": results}, indent=2),
            encoding="utf-8",
        )
    if failed == 0 and not args.keep_temp:
        shutil.rmtree(root, ignore_errors=True)
    else:
        print(f"artifacts kept at: {root}")
    return 1 if failed else 0


if __name__ == "__main__":
    sys.exit(main())
