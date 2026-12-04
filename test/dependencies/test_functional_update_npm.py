"""Run npm's lock-only updater against dated packages in a disposable local registry."""

import base64
from datetime import datetime, timezone
from functools import partial
import hashlib
import importlib
import io
from http.server import SimpleHTTPRequestHandler, ThreadingHTTPServer
import json
from pathlib import Path
import subprocess
import sys
import tarfile
import tempfile
import threading
import unittest
from unittest.mock import patch

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT / "scripts"))
try:
    update_npm = importlib.import_module("update_npm")
finally:
    sys.path.pop(0)


class QuietRegistry(SimpleHTTPRequestHandler):
    def do_GET(self):
        del self.headers["If-Modified-Since"]
        return super().do_GET()

    def log_message(self, *args):
        pass


class NpmUpdateTests(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.work = Path(temporary.name)
        self.project = Path("example")
        self.directory = self.work / self.project
        self.directory.mkdir()
        self.registry = self.work / "registry"
        self.registry.mkdir()
        server = ThreadingHTTPServer(("127.0.0.1", 0), partial(QuietRegistry, directory=self.registry))
        thread = threading.Thread(target=server.serve_forever)
        thread.start()
        self.addCleanup(server.server_close)
        self.addCleanup(thread.join)
        self.addCleanup(server.shutdown)
        self.origin = f"http://127.0.0.1:{server.server_port}/"
        self.manifest = self.directory / "package.json"
        self.lock = self.directory / "package-lock.json"
        self.cutoff = datetime(2026, 8, 15, tzinfo=timezone.utc)

    def publish(self, name, version, date, deps=None):
        path = self.registry / name
        path.parent.mkdir(parents=True, exist_ok=True)
        doc = json.loads(path.read_bytes()) if path.exists() else {"name": name, "time": {}, "versions": {}}
        integrity = base64.b64encode(hashlib.sha512(f"{name}-{version}".encode()).digest()).decode()
        doc["versions"][version] = {
            "name": name, "version": version, "dependencies": deps or {},
            "scripts": {"install": "exit 91"},
            "dist": {"tarball": f"{self.origin}{name}/-/{name}-{version}.tgz", "integrity": "sha512-" + integrity},
        }
        if date:
            doc["time"][version] = date
        doc["dist-tags"] = {"latest": version}
        path.write_text(json.dumps(doc))

    def initial(self, client="1.0.0", **fields):
        self.manifest.write_text(json.dumps({
            "name": "local-project", "version": "0.0.1", "private": True,
            "dependencies": {"client": client}, **fields,
        }) + "\n")
        subprocess.run([*update_npm.npm_command(ROOT, self.project), "install", "--package-lock-only", "--ignore-scripts",
                        "--no-audit", "--no-fund", "--registry", self.origin, "--userconfig", "/dev/null"],
                       cwd=self.directory, check=True, capture_output=True, timeout=30)

    def update(self):
        update_npm.update(ROOT, self.project, self.work, self.cutoff, registry=self.origin)

    def test_exact_pins_nested_cutoff_override_and_repeat(self):
        self.publish("client", "1.0.0", "2026-07-01T00:00:00Z", {"leaf": "^1", "fixed": "^1"})
        self.publish("leaf", "1.0.0", "2026-07-01T00:00:00Z")
        self.publish("fixed", "1.0.0", "2026-07-01T00:00:00Z")
        self.initial(overrides={"fixed": "1.0.0"})
        self.publish("client", "1.1.0", "2026-08-15T00:00:00Z", {"leaf": "^1", "fixed": "^1"})
        self.publish("client", "1.2.0", "2026-08-15T00:00:00.001Z")
        self.publish("client", "2.0.0", "2026-08-01T00:00:00Z")
        self.publish("leaf", "1.1.0", "2026-08-14T00:00:00Z")
        self.publish("leaf", "1.2.0", "2026-08-16T00:00:00Z")
        self.publish("fixed", "1.1.0", "2026-08-01T00:00:00Z")
        self.update()
        doc = json.loads(self.manifest.read_bytes())
        lock = json.loads(self.lock.read_bytes())["packages"]
        self.assertEqual(doc["dependencies"], {"client": "1.1.0"})
        self.assertEqual(lock[""]["dependencies"], doc["dependencies"])
        self.assertEqual(lock["node_modules/client"]["version"], "1.1.0")
        self.assertEqual(lock["node_modules/leaf"]["version"], "1.1.0")
        self.assertEqual(lock["node_modules/fixed"]["version"], "1.0.0")
        self.assertFalse((self.directory / "node_modules").exists())
        before = self.manifest.read_bytes(), self.lock.read_bytes()
        self.update()
        self.assertEqual((self.manifest.read_bytes(), self.lock.read_bytes()), before)

    def test_missing_transitive_timestamp_requires_manual_review(self):
        self.publish("client", "1.0.0", "2026-07-01T00:00:00Z")
        self.initial()
        self.publish("leaf", "1.1.0", None)
        self.publish("client", "1.1.0", "2026-08-01T00:00:00Z", {"leaf": "1.1.0"})
        with self.assertRaisesRegex(update_npm.Held, "leaf@1.1.0: missing"):
            self.update()

    def test_transitive_downgrade_holds_project(self):
        self.publish("client", "1.0.0", "2026-07-01T00:00:00Z", {"leaf": "^1"})
        self.publish("leaf", "1.0.0", "2026-07-01T00:00:00Z")
        self.publish("leaf", "1.1.0", "2026-08-16T00:00:00Z")
        self.initial()
        self.publish("client", "1.1.0", "2026-08-01T00:00:00Z", {"leaf": "^1"})
        with self.assertRaisesRegex(update_npm.Held, "leaf: retaining 1.1.0"):
            self.update()

    def test_existing_exact_pin_after_cutoff_holds_project(self):
        self.publish("client", "1.0.0", "2026-07-01T00:00:00Z")
        self.publish("client", "1.0.1", "2026-08-16T00:00:00Z")
        self.initial(client="1.0.1")
        old_lock = self.lock.read_bytes()
        with self.assertRaisesRegex(update_npm.Held, r"client@1\.0\.1"):
            self.update()
        self.assertEqual(self.lock.read_bytes(), old_lock)

    def test_unavailable_new_dependency_is_still_a_resolver_error(self):
        self.publish("client", "1.0.0", "2026-07-01T00:00:00Z")
        self.initial()
        self.publish("leaf", "1.0.0", "2026-07-01T00:00:00Z")
        self.publish("client", "1.1.0", "2026-08-01T00:00:00Z", {"leaf": "2.0.0"})
        with self.assertRaises(subprocess.CalledProcessError):
            self.update()

    def test_published_sdk_range_stays_intact(self):
        self.publish("client", "1.0.0", "2026-07-01T00:00:00Z")
        self.initial(client="~1.0.0", private=False)
        self.publish("client", "1.0.1", "2026-08-01T00:00:00Z")
        self.publish("client", "1.1.0", "2026-08-01T00:00:00Z")
        self.update()
        self.assertEqual(json.loads(self.manifest.read_bytes())["dependencies"]["client"], "~1.0.0")
        self.assertEqual(json.loads(self.lock.read_bytes())["packages"]["node_modules/client"]["version"], "1.0.1")

    def test_editor_types_stay_compatible_with_the_minimum_supported_host(self):
        types = "@types/vscode"
        self.publish("client", "1.0.0", "2026-07-01T00:00:00Z")
        for version in ("1.138.0", "1.139.4", "1.146.0"):
            self.publish(types, version, "2026-07-01T00:00:00Z")
        self.initial(devDependencies={types: "1.138.0"}, engines={"vscode": "^1.139.1"})
        self.update()
        self.assertEqual(json.loads(self.manifest.read_bytes())["devDependencies"][types], "1.139.4")
        self.assertEqual(json.loads(self.lock.read_bytes())["packages"]["node_modules/" + types]["version"], "1.139.4")

    def test_existing_sdk_archive_is_preserved_and_substitution_is_refused(self):
        source = self.work / "source"
        stage = self.work / "stage"
        project = Path("extensions/vscode")
        directory = stage / project
        directory.mkdir(parents=True)
        for path in ("sdk/typescript", "test/sdk/.tools/typescript"):
            dest = source / path
            dest.parent.mkdir(parents=True, exist_ok=True)
            dest.symlink_to(ROOT / path)
        archive = Path("output/artifacts/sdk/typescript/client-1.0.0.tgz")
        (source / archive).parent.mkdir(parents=True)
        with tarfile.open(source / archive, "w:gz") as tar:
            raw = b'{"name":"sdk","version":"1.0.0"}'
            info = tarfile.TarInfo("package/package.json")
            info.size = len(raw)
            tar.addfile(info, io.BytesIO(raw))
        (stage / archive).parent.mkdir(parents=True)
        (stage / archive).write_bytes((source / archive).read_bytes())
        self.publish("client", "1.0.0", "2026-07-01T00:00:00Z")
        source_ref = "file:../../" + str(archive)
        pkg = {"name": "local-host", "private": True, "dependencies": {"client": "1.0.0", "sdk": source_ref}}
        (directory / "package.json").write_text(json.dumps(pkg))
        subprocess.run([*update_npm.npm_command(ROOT, project), "install", "--package-lock-only", "--ignore-scripts",
                        "--no-audit", "--registry", self.origin, "--userconfig", "/dev/null"],
                       cwd=directory, check=True, capture_output=True, timeout=30)
        (stage / archive).unlink()
        self.publish("client", "1.1.0", "2026-08-01T00:00:00Z")
        update_npm.update(source, project, stage, self.cutoff, registry=self.origin)
        lock = json.loads((directory / "package-lock.json").read_bytes())["packages"]
        self.assertEqual(lock[""]["dependencies"], {"sdk": source_ref, "client": "1.1.0"})
        self.assertEqual(lock["node_modules/sdk"]["resolved"], source_ref)
        self.assertEqual((stage / archive).read_bytes(), (source / archive).read_bytes())
        (source / archive).write_bytes(b"substitute")
        with self.assertRaisesRegex(ValueError, "existing first-party archive differs"):
            update_npm.update(source, project, stage, self.cutoff, registry=self.origin)

    def test_pi_retires_override_only_when_new_host_supplies_fixed_package(self):
        day = "2026-07-01T00:00:00Z"
        self.publish("client", "1.0.0", day, {"minimatch": "1.0.0"})
        self.publish("minimatch", "1.0.0", day)
        self.publish("minimatch", "1.0.1", day)
        override = {"client@1.0.0": {"minimatch": "1.0.1"}}
        self.initial(overrides=override)
        original = self.manifest.read_bytes(), self.lock.read_bytes()
        with patch.object(update_npm, "PI", self.project), patch.object(update_npm, "PI_HOST", "client"):
            self.update()
            self.assertEqual((self.manifest.read_bytes(), self.lock.read_bytes()), original)
            self.publish("client", "1.1.0", day, {"minimatch": "1.0.0"})
            with self.assertRaisesRegex(update_npm.Held, "client@1.1.0 selects minimatch@1.0.0"):
                self.update()
            self.manifest.write_bytes(original[0])
            self.lock.write_bytes(original[1])
            self.publish("client", "1.2.0", day, {"minimatch": "1.0.1"})
            self.update()
        manifest = json.loads(self.manifest.read_bytes())
        self.assertNotIn("overrides", manifest)
        self.assertEqual(manifest["dependencies"]["client"], "1.2.0")
        self.assertEqual(json.loads(self.lock.read_bytes())["packages"]["node_modules/minimatch"]["version"], "1.0.1")
