#!/usr/bin/env python3
"""Isolated panel regression tests. No network or production services are used."""

import json
import os
import shlex
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path


PANEL = Path(__file__).resolve().parents[2] / "health" / "relay-status.sh"
GIB = 1024 ** 3


class RelayStatusTest(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="relay-status-test-")
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.bin = self.root / "bin"
        self.bin.mkdir()
        self.feed = self.root / "feed"
        self.feed.mkdir()
        # Sparse file: exercises a nearly full default-sized feed without disk use.
        with (self.feed / "data.mdb").open("wb") as f:
            f.truncate(9 * GIB + GIB // 2)
        self.wot = self.root / "wot"
        self.wot.mkdir()
        (self.root / "warden.toml").write_text("[db]\n")
        (self.root / "relay.log").write_text("Inserted event\n")

        self.executable("pgrep", '#!/bin/sh\nprintf "%s\\n" "$TEST_PID"\n')
        self.executable("curl", '#!/bin/sh\ncase " $* " in *" -w "*) printf "200:0.010";; esac\n')
        self.executable("ss", '#!/bin/sh\nprintf "State Recv-Q Send-Q Local Peer\\n"\n')
        self.executable("systemctl", "#!/bin/sh\nexit 0\n")
        self.executable("journalctl", "#!/bin/sh\nexit 0\n")
        self.executable(
            "date", '#!/bin/sh\nif [ "$1" = "+%s" ]; then printf "%s\\n" "$FAKE_NOW"; '
            'else exec /usr/bin/date "$@"; fi\n'
        )
        self.executable(
            "custom-python", "#!/bin/sh\nexport CUSTOM_PY=1\nexec "
            + shlex.quote(sys.executable) + ' "$@"\n'
        )
        self.helper = self.root / "wstats.py"
        self.helper.write_text(
            'import os, sys\n'
            'assert os.environ.get("CUSTOM_PY") == "1"\n'
            'with open(os.environ["HELPER_LOG"], "a") as f: f.write(" ".join(sys.argv[1:]) + "\\n")\n'
            'print("wot_entries=3 wot_reader_cleared=0" if "--wot-db" in sys.argv '
            'else "hb_age=0 hb_status=0 feed_seq=42 feed_entries=1")\n'
        )
        self.readprobe = self.root / "readprobe.py"
        self.readprobe.write_text('print("fail simulated read failure")\n')
        self.config = self.root / "relay-status.conf"
        values = {
            "PY": self.bin / "custom-python", "BASE": self.root,
            "R1_ID": "relay1", "R1_NAME": "test", "R1_URL": "http://test/",
            "R1_CWD": Path.cwd(), "R1_LOG": self.root / "relay.log",
            "R1_WARDEN_DB": self.root, "R1_FEED_DB": self.feed,
            "R1_DISCERN_DB": self.root / "discern", "R1_STRFRY_DB": self.root / "db",
            "R1_WARDEN_TOML": self.root / "warden.toml", "R1_RELAY_PGREP": "mock",
            "WSTATS": self.helper, "READPROBE": self.readprobe, "WOT_DB": self.wot,
            "WOT_CWD": Path.cwd(),
        }
        self.config.write_text(
            "\n".join(f"{key}={shlex.quote(str(value))}" for key, value in values.items())
            + "\nR1_ENABLED=1\nR1_PORT=7000\nSELF_SKIP=1\nENABLE_WOT=1\nNET_BW=0\n"
        )
        self.env = os.environ.copy()
        self.env.update({
            "PATH": str(self.bin) + os.pathsep + os.environ["PATH"],
            "TEST_PID": str(os.getpid()), "HELPER_LOG": str(self.root / "helpers.log"),
            "FAKE_NOW": "1000",
        })

    def executable(self, name, content):
        path = self.bin / name
        path.write_text(content)
        path.chmod(0o755)

    def run_panel(self, now=1000):
        env = dict(self.env, FAKE_NOW=str(now))
        result = subprocess.run(
            ["bash", str(PANEL), "--config", str(self.config)], cwd=self.root,
            env=env, capture_output=True, text=True, timeout=30,
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        return result

    def stats(self):
        path = next((self.root / "logs" / "stats").glob("*.jsonl"))
        return [json.loads(line) for line in path.read_text().splitlines()]

    def test_interpreter_map_and_read_probe(self):
        result = self.run_panel()
        record = self.stats()[-1]
        self.assertEqual(record["relay1"]["feed_seq"], 42)
        self.assertEqual(record["relay1"]["feed_map_bytes"], 10 * GIB)
        self.assertEqual(record["shared"]["wot_entries"], 3)
        self.assertIn("warden feed at 95%", result.stdout)
        self.assertIn("read FAILED: simulated read failure", result.stdout)
        self.assertIn("--wot-db", (self.root / "helpers.log").read_text())

    def test_read_probe_reports_bytes_per_sec(self):
        self.readprobe.write_text(
            'print("ok first=2 n=500 total=100 rate=5000 bytes=420000 bps=4200000")\n'
        )
        result = self.run_panel()
        self.assertIn("read 2ms 500/100ms 5000/s 4.2MB/s", result.stdout)

    def test_stalls_accumulate_across_short_intervals_and_reset(self):
        for now in (1000, 1010, 1020):
            self.assertNotIn("feed seq stalled", self.run_panel(now).stdout)
        result = self.run_panel(1031)
        self.assertIn("feed seq stalled at 42 for 31s", result.stdout)
        self.assertIn("no event insertions for 31s", result.stdout)
        with (self.root / "relay.log").open("a") as f:
            f.write("Inserted event\n")
        self.assertNotIn("no event insertions for", self.run_panel(1040).stdout)

    def test_missing_helpers_and_unreadable_map_warn(self):
        self.config.write_text(
            self.config.read_text()
            + f"\nREADPROBE={shlex.quote(str(self.root / 'missing-read'))}"
            + f"\nLLMPROBE={shlex.quote(str(self.root / 'missing-llm'))}"
            + f"\nBUNKERPROBE={shlex.quote(str(self.root / 'missing-bunker'))}"
            + f"\nR1_WARDEN_TOML={shlex.quote(str(self.root / 'missing-toml'))}"
            + "\nLLM_BASE_URL=http://unused/\nLLM_MODEL=test\nBUNKER_URL=http://unused/\n"
        )
        result = self.run_panel()
        self.assertIn("read: helper produced no result", result.stdout)
        self.assertIn("llm probe: unavailable", result.stdout)
        self.assertIn("bunker probe: helper produced no result", result.stdout)
        self.assertIn("warden feed map_size unavailable", result.stdout)

    def test_explicit_map_and_failed_lmdb_helper(self):
        (self.root / "warden.toml").write_text(
            "[other]\nmap_size=1\n[db]\nmap_size=20_000_000_000 # bytes\n"
        )
        self.helper.write_text('raise RuntimeError("test helper failure")\n')
        result = self.run_panel()
        self.assertIn("warden LMDB stats unavailable", result.stdout)
        self.assertEqual(self.stats()[-1]["relay1"]["feed_map_bytes"], 20_000_000_000)

    def test_crashed_llm_helper_does_not_reuse_cached_success(self):
        llm = self.root / "llm.py"
        llm.write_text('raise RuntimeError("simulated crash")\n')
        self.config.write_text(
            self.config.read_text() + f"\nLLMPROBE={shlex.quote(str(llm))}"
            + "\nLLM_BASE_URL=http://unused/\nLLM_MODEL=test\nLLM_PROBE_EVERY=0\n"
        )
        result = self.run_panel()
        self.assertIn("llm probe: produced no result", result.stdout)
        self.assertEqual(self.stats()[-1]["shared"]["llm_ok"], 0)

    def test_parallel_state_updates(self):
        processes = [subprocess.Popen(
            ["bash", str(PANEL), "--config", str(self.config)], cwd=self.root,
            env=self.env, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True,
        ) for _ in range(4)]
        for proc in processes:
            _, stderr = proc.communicate(timeout=30)
            self.assertEqual(proc.returncode, 0, stderr)
            self.assertNotIn("cannot stat", stderr)
        self.assertEqual(len(self.stats()), 4)
        self.assertIn("last_ts=1000", (self.root / "logs" / ".relay-status.state").read_text())


if __name__ == "__main__":
    unittest.main()
