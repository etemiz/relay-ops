"""Isolated compaction regressions. Set STRFRY_TEST_BIN to a built strfry."""

import hashlib
import json
import os
from pathlib import Path
import subprocess
import struct
import sys
import tempfile
import time
import unittest

try:
    import coincurve
    import lmdb
    import zstandard  # noqa: F401
except ImportError:
    coincurve = lmdb = None


ROOT = Path(__file__).resolve().parents[1]
COMPACT = ROOT / "ops/relay-compact/compact-relay-db.sh"
TAIL = ROOT / "ops/relay-compact/relay-tail-sync.py"
BIN = os.environ.get("STRFRY_TEST_BIN")


def compact(value):
    return json.dumps(value, separators=(",", ":"), ensure_ascii=False)


@unittest.skipUnless(BIN and Path(BIN).is_file() and lmdb and coincurve,
                     "requires STRFRY_TEST_BIN, lmdb, zstandard and coincurve")
class RelayCompactTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory(prefix="relay-compact-test-")
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)
        self.key = coincurve.PrivateKey()
        self.pubkey = self.key.public_key.format(compressed=True)[1:].hex()
        self.now = int(time.time())
        self.seq = 0

    def event(self, kind=1, content="", tags=None):
        self.seq += 1
        ev = {"kind": kind, "created_at": self.now + self.seq, "tags": tags or [],
              "content": content, "pubkey": self.pubkey}
        serialized = compact([0, self.pubkey, ev["created_at"], kind, ev["tags"], content]).encode()
        ev["id"] = hashlib.sha256(serialized).hexdigest()
        ev["sig"] = self.key.sign_schnorr(bytes.fromhex(ev["id"])).hex()
        return ev

    def run_cmd(self, cmd, data=None, env=None, check=True):
        p = subprocess.run(cmd, input=data, stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
                           cwd=self.root, env=env, timeout=90)
        if check and p.returncode:
            self.fail(f"command failed ({p.returncode}): {cmd}\n{p.stdout.decode(errors='replace')}")
        return p

    def setup_db(self, name):
        db = self.root / name
        db.mkdir()
        return db, self.config(name + ".conf", db)

    def config(self, name, db):
        path = self.root / name
        path.write_text(f'db = {json.dumps(str(db))}\nrelay {{\n nofiles = 0\n}}\n')
        return path

    def add(self, cfg, *events):
        self.run_cmd([BIN, f"--config={cfg}", "import"],
                     data="".join(compact(e) + "\n" for e in events).encode())

    def export(self, cfg):
        p = subprocess.run([BIN, f"--config={cfg}", "export"], stdout=subprocess.PIPE,
                           stderr=subprocess.PIPE, cwd=self.root, timeout=90)
        self.assertEqual(p.returncode, 0, p.stderr.decode(errors="replace"))
        return {e["id"]: e for e in map(json.loads, p.stdout.decode().splitlines())}

    def snapshot(self, cfg):
        db = self.root / "snapshot"
        db.mkdir()
        self.run_cmd([BIN, f"--config={cfg}", "compact", str(db / "data.mdb")])
        return db, self.config("snapshot.conf", db)

    def sync(self, source, target, target_cfg, reconcile=False, batch_size=2):
        return self.run_cmd([sys.executable, str(TAIL), "--bin", BIN, "--config", str(target_cfg),
                             "--source-db", str(source), "--new-db", str(target),
                             "--state", str(self.root / "watermark"), "--mapsize", "10995116277760",
                             "--maxreaders", "256", "--batch-size", str(batch_size)] +
                            (["--reconcile"] if reconcile else []))

    def test_reconcile_removes_resurrected_deletion_and_imports_missing(self):
        source, cfg = self.setup_db("source")
        victim, filler = self.event(content="victim"), self.event(content="filler")
        self.add(cfg, victim, filler)
        target, dst_cfg = self.snapshot(cfg)
        deletion = self.event(kind=5, tags=[["e", victim["id"]]])
        deletion_of_deletion = self.event(kind=5, tags=[["e", deletion["id"]]])
        self.add(cfg, deletion)
        self.add(cfg, deletion_of_deletion)
        self.sync(source, target, dst_cfg)
        self.assertIn(victim["id"], self.export(dst_cfg))
        self.sync(source, target, dst_cfg, reconcile=True, batch_size=1)
        self.assertEqual(self.export(cfg), self.export(dst_cfg))
        self.assertNotIn(victim["id"], self.export(dst_cfg))

    def test_reconcile_handles_reused_highest_id(self):
        source, cfg = self.setup_db("source")
        old = self.event(content="old")
        self.add(cfg, old)
        target, dst_cfg = self.snapshot(cfg)
        self.run_cmd([BIN, f"--config={cfg}", "delete", "--filter=" + compact({"ids": [old["id"]]})])
        new = self.event(content="new")
        self.add(cfg, new)
        self.sync(source, target, dst_cfg)
        self.assertNotIn(new["id"], self.export(dst_cfg))
        self.sync(source, target, dst_cfg, reconcile=True)
        self.assertEqual(self.export(cfg), self.export(dst_cfg))

    def test_large_fried_event_imports(self):
        source, cfg = self.setup_db("source")
        self.add(cfg, self.event(content="seed"))
        target, dst_cfg = self.snapshot(cfg)
        large = self.event(content="x" * 65100)
        self.assertLess(len(compact(large).encode()) + 1, 65536)
        self.add(cfg, large)
        self.sync(source, target, dst_cfg)
        self.assertEqual(self.export(cfg), self.export(dst_cfg))

    def test_reconcile_repairs_changed_payload_with_same_id(self):
        source, cfg = self.setup_db("source")
        event = self.event(content="original")
        self.add(cfg, event)
        target, dst_cfg = self.snapshot(cfg)
        env = lmdb.open(str(target), max_dbs=64, map_size=10995116277760)
        try:
            with env.begin(write=True) as txn:
                payloads = env.open_db(b"rasgueadb_defaultDb__EventPayload", txn=txn)
                key = struct.pack("<Q", 1)
                changed = json.loads(txn.get(key, db=payloads)[1:])
                changed["sig"] = "0" * 128
                txn.put(key, b"\0" + compact(changed).encode(), db=payloads)
        finally:
            env.close()
        self.sync(source, target, dst_cfg, reconcile=True)
        self.assertEqual(self.export(cfg), self.export(dst_cfg))

    def test_reconcile_across_multiple_batches(self):
        source, cfg = self.setup_db("source")
        original = [self.event(content=f"original-{i}") for i in range(40)]
        self.add(cfg, *original)
        target, dst_cfg = self.snapshot(cfg)
        removed = [ev["id"] for ev in original[::5]]
        self.run_cmd([BIN, f"--config={cfg}", "delete", "--filter=" + compact({"ids": removed})])
        self.add(cfg, *[self.event(content=f"added-{i}") for i in range(12)])
        self.sync(source, target, dst_cfg)
        self.sync(source, target, dst_cfg, reconcile=True, batch_size=3)
        self.assertEqual(self.export(cfg), self.export(dst_cfg))

    def test_reconcile_compares_compressed_and_plain_payloads(self):
        source, cfg = self.setup_db("source")
        self.add(cfg, *[self.event(content=f"sample {i} " + "repeated training material " * 20)
                        for i in range(150)])
        self.run_cmd([BIN, f"--config={cfg}", "dict", "train", "--dictSize=2048"])
        target, dst_cfg = self.snapshot(cfg)
        new = self.event(content="compressed tail " + "repeated training material " * 20)
        self.add(cfg, new)
        self.run_cmd([BIN, f"--config={cfg}", "dict", "compress", "--dictId=1",
                      "--filter=" + compact({"ids": [new["id"]]})])
        self.sync(source, target, dst_cfg)
        self.sync(source, target, dst_cfg, reconcile=True, batch_size=17)
        self.assertEqual(self.export(cfg), self.export(dst_cfg))

    def fake_commands(self, active, http_ok=True):
        fake = self.root / "commands"
        fake.mkdir()
        systemctl = ('case "$*" in *is-active*) printf "active\\n";; '
                     '*MainPID*) printf "123\\n";; esac\nexit 0') if active else "exit 3"
        commands = {"systemctl": systemctl,
                    "lsof": '[ "$1" = "-t" ] && { printf "123\\n"; exit 0; }\nexit 1',
                    "sync": "exit 0", "sleep": "/usr/bin/sleep 0.02",
                    "curl": "exit 0" if http_ok else "exit 1"}
        for name, body in commands.items():
            path = fake / name
            path.write_text("#!/bin/sh\n" + body + "\n")
            path.chmod(0o755)
        env = os.environ.copy()
        env["PATH"] = str(fake) + os.pathsep + env["PATH"]
        return env

    def compact_cmd(self, relay, cfg, db, *extra, env):
        return self.run_cmd(["bash", str(COMPACT), str(relay), "--yes", "--poll-seconds", "1",
                             "--config", str(cfg), "--db", str(db), "--binary", BIN,
                             "--python", sys.executable, *extra], env=env, check=False)

    def test_inactive_db_override_compacts_selected_db(self):
        relay = self.root / "relay"
        relay.mkdir()
        configured, cfg = self.setup_db("configured")
        selected, selected_cfg = self.setup_db("selected directory")
        a, b = self.event(content="configured"), self.event(content="selected")
        self.add(cfg, a)
        self.add(selected_cfg, b)
        p = self.compact_cmd(relay, cfg, selected, "--allow-stopped", env=self.fake_commands(False))
        self.assertEqual(p.returncode, 0, p.stdout.decode(errors="replace"))
        self.assertEqual(set(self.export(cfg)), {a["id"]})
        self.assertEqual(set(self.export(selected_cfg)), {b["id"]})

    def test_active_db_mismatch_is_rejected(self):
        relay = self.root / "relay"
        relay.mkdir()
        _, cfg = self.setup_db("configured")
        selected, selected_cfg = self.setup_db("selected")
        event = self.event(content="selected")
        self.add(selected_cfg, event)
        p = self.compact_cmd(relay, cfg, selected, env=self.fake_commands(True))
        self.assertNotEqual(p.returncode, 0)
        self.assertIn(b"differs from the active unit", p.stdout)
        self.assertEqual(set(self.export(selected_cfg)), {event["id"]})

    def test_failed_http_check_keeps_old_database(self):
        relay = self.root / "relay"
        relay.mkdir()
        db, cfg = self.setup_db("database")
        self.add(cfg, self.event(content="health"))
        p = self.compact_cmd(relay, cfg, db, "--delete-old", env=self.fake_commands(True, False))
        self.assertNotEqual(p.returncode, 0)
        self.assertIn(b"health check failed", p.stdout)
        self.assertEqual(len(list(self.root.glob("database.old-*"))), 1)
        self.assertEqual(len(self.export(cfg)), 1)

    def test_live_flow_reconciles_deletion_chain(self):
        relay = self.root / "relay"
        relay.mkdir()
        db, cfg = self.setup_db("database")
        victim, filler = self.event(content="victim"), self.event(content="filler")
        self.add(cfg, victim, filler)
        deletion = self.event(kind=5, tags=[["e", victim["id"]]])
        second = self.event(kind=5, tags=[["e", deletion["id"]]])
        tail = self.root / "tail.jsonl"
        tail.write_text(compact(deletion) + "\n" + compact(second) + "\n")
        wrapper = self.root / "strfry-wrapper"
        wrapper.write_text(
            f"#!{sys.executable}\n"
            "import os, subprocess, sys\n"
            "p = subprocess.run([os.environ['REAL_BIN']] + sys.argv[1:])\n"
            "if p.returncode == 0 and 'compact' in sys.argv:\n"
            "    with open(os.environ['TAIL_EVENTS'], 'rb') as f:\n"
            "        p = subprocess.run([os.environ['REAL_BIN'], '--config=' + os.environ['SOURCE_CONF'], 'import'], stdin=f)\n"
            "sys.exit(p.returncode)\n"
        )
        wrapper.chmod(0o755)
        env = self.fake_commands(True)
        env.update(REAL_BIN=BIN, TAIL_EVENTS=str(tail), SOURCE_CONF=str(cfg))
        p = self.run_cmd(["bash", str(COMPACT), str(relay), "--yes", "--live", "--poll-seconds", "1",
                          "--config", str(cfg), "--db", str(db), "--binary", str(wrapper),
                          "--python", sys.executable], env=env, check=False)
        self.assertEqual(p.returncode, 0, p.stdout.decode(errors="replace"))
        old = list(self.root.glob("database.old-*"))
        self.assertEqual(len(old), 1)
        old_cfg = self.config("old.conf", old[0])
        self.assertEqual(self.export(old_cfg), self.export(cfg))
        self.assertNotIn(victim["id"], self.export(cfg))
        self.assertIn(b"reconciled removed=1", p.stdout)


if __name__ == "__main__":
    unittest.main()
