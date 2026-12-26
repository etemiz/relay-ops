import importlib.util
import json
import os
import tempfile
import unittest
from unittest.mock import patch


PATH = os.path.join(os.path.dirname(__file__), "..", "ops", "split", "migrate.py")
spec = importlib.util.spec_from_file_location("migrate", PATH)
migrate = importlib.util.module_from_spec(spec)
spec.loader.exec_module(migrate)


class MigrationTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.boundary = os.path.join(self.temp.name, "boundary.json")
        migrate.write_boundary(self.boundary, 100, 100)
        self.deletes = []

    def run_migration(self, new, *extra):
        args = ["migrate.py", "--recent-dir", self.temp.name, "--hist-dir", self.temp.name,
                "--strfry", "strfry", "--boundary", self.boundary,
                "--new-boundary", str(new), "--grace", "0", "--delete-sleep", "0",
                "--apply", *extra]

        def run(cmd, cwd, stdin=None, stdout=None):
            if "delete" in cmd:
                self.deletes.append(json.loads(cmd[cmd.index("--filter") + 1]))
            return type("Result", (), {"returncode": 0, "stderr": b""})()

        with patch.object(migrate.sys, "argv", args), patch.object(migrate, "run", run):
            return migrate.main()

    def test_first_and_following_cleanups(self):
        self.assertEqual(self.run_migration(110), 0)
        self.assertEqual(self.deletes, [{"until": 99}])
        self.assertEqual(self.run_migration(120, "--delete-chunk-seconds", "4"), 0)
        self.assertEqual(self.deletes[1:], [
            {"since": 100, "until": 103}, {"since": 104, "until": 107},
            {"since": 108, "until": 109},
        ])

    def test_unbounded_override_is_rejected_before_migration(self):
        self.assertEqual(self.run_migration(110, "--delete-older-than", "101"), 1)
        self.assertEqual(migrate.read_boundary(self.boundary), (100, 100))
        self.assertEqual(self.deletes, [])

    def test_unchunked_delete_respects_lower_bound(self):
        self.assertEqual(self.run_migration(110, "--delete-since", "80",
                                            "--delete-chunk-seconds", "0"), 0)
        self.assertEqual(self.deletes, [{"since": 80, "until": 99}])

    def test_invalid_cursor_fails_closed(self):
        with open(self.boundary + ".delete-cursor", "w", encoding="utf-8") as f:
            f.write("invalid")
        self.assertEqual(self.run_migration(110), 1)
        self.assertEqual(migrate.read_boundary(self.boundary), (100, 100))
        self.assertEqual(self.deletes, [])


if __name__ == "__main__":
    unittest.main()
