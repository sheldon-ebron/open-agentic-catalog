"""Working-tree and failure handling at the local dependency command boundary."""

import contextlib
import importlib.util
import io
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch


ROOT = Path(__file__).resolve().parents[2]
SCRIPTS = ROOT / "scripts"
spec = importlib.util.spec_from_file_location("dependency_update", SCRIPTS / "update-dependencies.py")
update = importlib.util.module_from_spec(spec)
with patch.object(sys, "path", [str(SCRIPTS), *sys.path]):
    spec.loader.exec_module(update)


class UpdateCommandTests(unittest.TestCase):
    def setUp(self):
        self.root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        self.git("init", "--quiet")
        for project in ("docs", "ui", "other"):
            directory = self.root / project
            directory.mkdir()
            for name in ("package.json", "package-lock.json"):
                (directory / name).write_text("{}\n")
        self.git("add", ".")
        self.commit()

    def git(self, *args):
        return subprocess.check_output(["git", "-c", "core.hooksPath=/dev/null", "-c", "commit.gpgsign=false",
                                        "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", *args],
                                       cwd=self.root)

    def commit(self):
        self.git("commit", "-qm", "Fixture inputs")

    def command(self, project, days, resolver):
        out = io.StringIO()
        with (patch.object(update, "ROOT", self.root), patch.object(update, "resolve", resolver),
              patch.object(sys, "argv", ["deps-update", "--project", project, "--days", days]),
              contextlib.redirect_stdout(out), contextlib.redirect_stderr(out)):
            status = update.main()
        return status, out.getvalue()

    def test_all_selects_both_npm_peers_and_writes_their_records_with_the_lock(self):
        for project, record in update.PEER_RECORDS.items():
            (self.root / project).mkdir(parents=True)
            for path in (project / "package.json", project / "package-lock.json", record):
                (self.root / path).write_text("{}\n")
        (self.root / update.MCP / "Everything-LICENSE").write_text("fixture license")
        self.git("add", ".")
        self.commit()

        def resolve(_root, work, project, family, _cutoff):
            if project in update.PEER_RECORDS:
                self.assertEqual(family, "npm")
                record = work / update.PEER_RECORDS[project]
                self.assertEqual(record.read_text(), "{}\n")
                record.write_text('{"source": "fixture"}\n')
                (work / project / "package-lock.json").write_text('{"updated": true}\n')

        status, out = self.command("all", "14", resolve)
        self.assertEqual(status, 0)
        for project, record in update.PEER_RECORDS.items():
            self.assertIn(f"npm {project}: changed", out)
            self.assertEqual((self.root / record).read_text(), '{"source": "fixture"}\n')
            self.assertEqual((self.root / project / "package-lock.json").read_text(), '{"updated": true}\n')

    def test_bad_selectors_and_age_fail_before_writing(self):
        for project, days in [("all", "13"), ("ui", "2"), ("docs", "7.5"), ("missing", "14"), ("", "7")]:
            with self.subTest(project=project, days=days), self.assertRaises(SystemExit) as result:
                self.command(project, days, self.fail)
            self.assertEqual(result.exception.code, 2)
        self.assertEqual(self.git("status", "--porcelain"), b"")

    def test_partial_candidate_stays_private_and_other_project_finishes(self):
        def resolver(_root, work, project, _family, _cutoff):
            (work / project / "package-lock.json").write_text('{"new":true}\n')
            if project == Path("docs"):
                raise RuntimeError("fixture resolver failed")
            self.assertEqual(project, Path("ui"))

        (self.root / "other/package-lock.json").write_text("staged local change")
        self.git("add", "other/package-lock.json")
        (self.root / "other/package-lock.json").write_text("{}\n")
        status, out = self.command("all", "14", resolver)
        self.assertEqual(status, 1)
        self.assertIn("fixture resolver failed", out)
        self.assertIn("held npm other", out)
        self.assertIn("npm ui: changed", out)
        self.assertEqual((self.root / "docs/package-lock.json").read_text(), "{}\n")
        self.assertEqual((self.root / "ui/package-lock.json").read_text(), '{"new":true}\n')
        self.assertEqual(self.git("show", ":other/package-lock.json"), b"staged local change")

    def test_manifest_edit_during_resolution_preserves_old_lock(self):
        def resolver(root, work, project, _family, _cutoff):
            (work / project / "package-lock.json").write_text('{"new":true}\n')
            (root / project / "package.json").write_text('{"private":true}\n')

        status, out = self.command("ui", "7", resolver)
        self.assertEqual(status, 1)
        self.assertIn("ui/package.json changed", out)
        self.assertEqual((self.root / "ui/package-lock.json").read_text(), "{}\n")
        self.assertEqual(self.git("diff", "--name-only"), b"ui/package.json\n")

    def test_error_replacing_lock_restores_manifest(self):
        replace = update.os.replace

        def fail_lock(src, dest):
            if dest.name == "package-lock.json":
                raise OSError("fixture lock is unavailable")
            return replace(src, dest)

        def resolver(_root, work, project, _family, _cutoff):
            for name in ("package.json", "package-lock.json"):
                (work / project / name).write_text('{"new":true}\n')

        with patch.object(update.os, "replace", side_effect=fail_lock):
            status, out = self.command("ui", "7", resolver)
        self.assertEqual(status, 1)
        self.assertIn("fixture lock is unavailable", out)
        self.assertEqual(self.git("status", "--porcelain"), b"")

    def test_constraints_edit_during_resolution_preserves_old_python_lock(self):
        project = Path("python")
        directory = self.root / project
        directory.mkdir()
        (directory / "requirements.in").write_text("widget>=1\n")
        (directory / "requirements.txt").write_text("widget==1.0\n")
        (directory / "constraints.txt").write_text("widget<2\n")
        self.git("add", "python")
        self.commit()

        def resolver(root, work, project, _family, _cutoff):
            self.assertEqual((work / project / "constraints.txt").read_text(), "widget<2\n")
            (work / project / "requirements.txt").write_text("widget==1.1\n")
            (root / project / "constraints.txt").write_text("widget<1.1\n")

        status, out = self.command("python", "14", resolver)
        self.assertEqual(status, 1)
        self.assertIn("python/constraints.txt changed", out)
        self.assertEqual((directory / "constraints.txt").read_text(), "widget<1.1\n")
        self.assertEqual((directory / "requirements.txt").read_text(), "widget==1.0\n")

    def test_selected_project_can_repeat_without_touching_sibling(self):
        def resolver(_root, work, project, _family, _cutoff):
            self.assertEqual(project, Path("ui"))
            (work / project / "package-lock.json").write_text('{"new":true}\n')

        self.assertIn("ui/package-lock.json", self.command("ui", "3", resolver)[1])
        self.assertEqual(self.git("diff", "--name-only"), b"ui/package-lock.json\n")
        self.git("add", "ui/package-lock.json")
        self.commit()
        self.assertIn("unchanged", self.command("ui", "30", resolver)[1])
        self.assertEqual(self.git("status", "--porcelain"), b"")


if __name__ == "__main__":
    unittest.main()
