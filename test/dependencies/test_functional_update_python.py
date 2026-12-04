"""Resolve a dated local wheel index with the pinned uv, without installing packages."""

from datetime import datetime, timezone
from functools import partial
import hashlib
import importlib
from http.server import SimpleHTTPRequestHandler, ThreadingHTTPServer
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import threading
import tomllib
import unittest
from unittest.mock import patch
import zipfile

ROOT = Path(__file__).resolve().parents[2]
with patch.object(sys, "path", [str(ROOT / "scripts"), *sys.path]):
    update_python = importlib.import_module("update_python")


class SilentFiles(SimpleHTTPRequestHandler):
    def log_message(self, format, *args):
        pass


class PythonUpdateTests(unittest.TestCase):
    def setUp(self):
        self.uv = shutil.which(os.environ.get("UV", "uv"))
        expected = tomllib.loads((ROOT / "pyproject.toml").read_text())["tool"]["uv"]["required-version"][2:]
        if not self.uv or subprocess.check_output([self.uv, "--version"], text=True).split()[1] != expected:
            self.skipTest(f"set UV to the repository-pinned uv {expected}")
        self.tmp = Path(self.enterContext(tempfile.TemporaryDirectory()))
        self.work = self.tmp / "checkout"
        self.project = Path("example")
        self.directory = self.work / self.project
        self.directory.mkdir(parents=True)
        self.index = self.tmp / "index"
        self.index.mkdir()
        handler = partial(SilentFiles, directory=str(self.index))
        server = ThreadingHTTPServer(("127.0.0.1", 0), handler)
        self.addCleanup(server.server_close)
        thread = threading.Thread(target=server.serve_forever)
        thread.start()
        self.addCleanup(thread.join)
        self.addCleanup(server.shutdown)
        index = f"http://127.0.0.1:{server.server_port}/simple"
        self.enterContext(patch.object(update_python, "PYPI", index))
        self.enterContext(patch.dict(os.environ, {"UV": self.uv, "UV_CACHE_DIR": str(self.tmp / "uv-cache")}))

    def publish(self, name, version, day, *, tag="py3-none-any", yanked=False, content="", timestamp=None):
        wheel = self.index / f"{name}-{version}-{tag}.whl"
        with zipfile.ZipFile(wheel, "w") as archive:
            archive.writestr(f"{name}/__init__.py", content)
            dist = f"{name}-{version}.dist-info"
            archive.writestr(dist + "/METADATA", f"Metadata-Version: 2.1\nName: {name}\nVersion: {version}\n"
                             + ("Requires-Dist: leaf>=1,<2\n" if name == "widget" else ""))
            archive.writestr(dist + "/WHEEL", f"Wheel-Version: 1.0\nTag: {tag}\n")
        digest = hashlib.sha256(wheel.read_bytes()).hexdigest()
        page = self.index / "simple" / name / "index.html"
        page.parent.mkdir(exist_ok=True, parents=True)
        with page.open("a") as out:
            if day is not None:
                timestamp = timestamp or f"2026-01-{day:02d}T00:00:00Z"
            upload = f' data-upload-time="{timestamp}"' if timestamp else ""
            out.write(f'<a href="../../{wheel.name}#sha256={digest}"{upload}'
                      + (' data-yanked="withdrawn"' if yanked else "") + f'>{wheel.name}</a>\n')
        return digest

    def initial(self, kind):
        self.publish("widget", "1.0.0", 1)
        self.publish("leaf", "1.0.0", 1)
        cutoff = "2026-01-03T00:00:00Z"
        if kind == "uv":
            (self.directory / "pyproject.toml").write_text(
                '[project]\nname = "sample"\nversion = "1"\nrequires-python = ">=3.12"\n'
                'dependencies = ["widget==1.0.0"]\n[tool.uv]\nexclude-newer = "' + cutoff + '"\n'
            )
            command = ["lock", "--python", sys.executable, "--no-build"]
        else:
            (self.directory / "requirements.in").write_text("widget==1.0.0 # keep this comment\n")
            command = ["pip", "compile", "requirements.in", "--output-file", "requirements.txt", "--generate-hashes",
                       "--only-binary", ":all:", "--python-version", "3.12"]
        subprocess.run([self.uv, "--no-config", *command, "--default-index", update_python.PYPI,
                        "--no-python-downloads", "--exclude-newer", cutoff],
                       cwd=self.directory, check=True, stdout=subprocess.DEVNULL, stderr=subprocess.PIPE)

    def exercise(self, kind):
        self.initial(kind)
        for name in ("widget", "leaf"):
            self.publish(name, "1.1.0", 5, timestamp="2026-01-05T23:59:59.999Z")
            self.publish(name, "1.1.3", 6, timestamp="2026-01-06T00:00:00.000100Z")
            self.publish(name, "1.1.2", None)
            self.publish(name, "1.2.0", 9)
            self.publish(name, "1.1.1", 5, yanked=True)
        young_wheel = self.publish("widget", "1.1.0", 9, tag="cp312-cp312-win_amd64")
        cutoff = datetime(2026, 1, 6, tzinfo=timezone.utc)
        update_python.update(ROOT, self.project, self.work, cutoff)
        if kind == "uv":
            lock = self.directory / "uv.lock"
            source = self.directory / "pyproject.toml"
            self.assertEqual(update_python.package_versions(tomllib.loads(lock.read_text())),
                             {"widget": {"1.1.0"}, "leaf": {"1.1.0"}})
        else:
            lock = self.directory / "requirements.txt"
            source = self.directory / "requirements.in"
            self.assertEqual(set(update_python.hashed_requirements(lock.read_text())),
                             {("widget", "1.1.0"), ("leaf", "1.1.0")})
            self.assertIn("# keep this comment", source.read_text())
        self.assertIn("widget==1.1.0", source.read_text())
        self.assertNotIn(young_wheel, lock.read_text())
        prior = (source.read_bytes(), lock.read_bytes())
        update_python.update(ROOT, self.project, self.work, cutoff.replace(microsecond=50))
        self.assertEqual((source.read_bytes(), lock.read_bytes()), prior)
        self.assertFalse((self.directory / ".venv").exists())

    def test_project_keeps_exact_pins_and_filters_dates(self):
        self.exercise("uv")

    def test_wheel_lock_checks_direct_and_transitive_dates(self):
        self.exercise("requirements")

    def test_project_constraints_and_local_sdk_source_survive(self):
        self.initial("uv")
        source = self.directory / "pyproject.toml"
        sibling = self.work / "sdk"
        sibling.mkdir()
        (sibling / "pyproject.toml").write_text(
            '[project]\nname = "local-sdk"\nversion = "1"\nrequires-python = ">=3.12"\ndependencies = ["leaf>=1"]\n'
        )
        source.write_text(source.read_text().replace('["widget==1.0.0"]', '["widget==1.0.0", "local-sdk"]')
                          + 'constraint-dependencies = ["leaf==1.0.0"]\n'
                          + '[tool.uv.sources]\nlocal-sdk = { path = "../sdk" }\n')
        self.publish("widget", "1.1.0", 4)
        self.publish("leaf", "1.1.0", 4)
        update_python.update(ROOT, self.project, self.work, datetime(2026, 1, 6, tzinfo=timezone.utc))
        after = tomllib.loads((self.directory / "uv.lock").read_text())
        self.assertEqual(update_python.package_versions(after), {"widget": {"1.1.0"}, "leaf": {"1.0.0"}})
        self.assertIn({"directory": "../sdk"}, [p["source"] for p in after["package"] if p["name"] == "local-sdk"])
        self.assertIn('constraint-dependencies = ["leaf==1.0.0"]', source.read_text())

    def test_compiled_lock_rejects_replaced_wheel_bytes(self):
        self.initial("requirements")
        (self.index / "simple/widget/index.html").unlink()
        self.publish("widget", "1.0.0", 1, content="# replacement")
        with self.assertRaisesRegex(update_python.Held, "file changed"):
            update_python.update(ROOT, self.project, self.work, datetime(2026, 1, 5, tzinfo=timezone.utc))

    def test_older_cutoff_cannot_downgrade_a_retained_transitive(self):
        self.initial("requirements")
        self.publish("leaf", "1.1.0", 7)
        update_python.update(ROOT, self.project, self.work, datetime(2026, 1, 9, tzinfo=timezone.utc))
        with self.assertRaisesRegex(update_python.Held, "downgrade"):
            update_python.update(ROOT, self.project, self.work, datetime(2026, 1, 5, tzinfo=timezone.utc))
