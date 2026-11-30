"""Isolated release migration comparison controls."""

from pathlib import Path
import unittest

from check import check_history


class ReleaseMigrationTests(unittest.TestCase):
    def test_historical_bytes_and_forward_numbering(self):
        core = Path("000001_initial.sql")
        optional = Path("semantic/000001.sql")
        next_file = Path("000002_forward.sql")
        released = {core: b"core\n", optional: b"optional\n"}
        check_history(released, dict(released))
        check_history(released, {**released, next_file: b"new"})
        for name, current, bad in (
                ("changed core", {**released, core: b"core\r\n"}, core),
                ("changed optional", {**released, optional: b"optional"}, optional),
                ("removed", {core: released[core]}, optional),
                ("renamed", {optional: released[optional], Path("000001_renamed.sql"): released[core]}, core),
                ("duplicate baseline", {**released, Path("000001_second.sql"): b"other"}, "Duplicate migration 1"),
                ("duplicate additions", {**released, next_file: b"new", Path("000002_clash.sql"): b"clash"}, "Duplicate migration 2"),
                ("gap", {**released, Path("000003_later.sql"): b"new"}, "Expected next migration 2")):
            with self.subTest(case=name), self.assertRaises(ValueError) as error:
                check_history(released, current)
            self.assertIn(str(bad), str(error.exception))
