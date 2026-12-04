"""Actual Go and Cargo resolver runs against disposable, dated module registries."""

from datetime import datetime
from functools import partial
from http.server import SimpleHTTPRequestHandler, ThreadingHTTPServer
import hashlib
import importlib
import io
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tarfile
import tempfile
import threading
import tomllib
import unittest
from unittest.mock import patch
from urllib.request import urlopen
import zipfile

ROOT = Path(__file__).resolve().parents[2]
with patch.object(sys, "path", [str(ROOT / "scripts"), *sys.path]):
    updater = importlib.import_module("update_modules")

CUTOFF = datetime.fromisoformat("2026-11-15T12:00:00+00:00")
OLD = "2026-11-01T00:00:00Z"
YOUNG = "2026-11-16T00:00:00Z"


class QuietHTTP(SimpleHTTPRequestHandler):
    def log_message(self, *_):
        pass


class ModuleUpdates(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.directory = Path(temp.name)
        self.root = self.directory / "source"
        self.root.mkdir()
        self.work = self.directory / "staging"
        self.work.mkdir()
        self.registry = self.directory / "packages"
        self.registry.mkdir()

    def test_go_get_selects_aged_module_and_checks_the_final_transitive(self):
        go = updater.pinned_go(ROOT, updater.go_environment())
        pin = subprocess.check_output([go, "version"], cwd=ROOT, text=True).split()[2][2:]
        (self.root / "go.mod").write_text(f"module fixture.test/root\n\ngo {pin}\n")
        env = dict(updater.go_environment(), GOPROXY=self.registry.as_uri(), GOSUMDB="off",
                   GOMODCACHE=str(self.directory / "cache"))
        rows = []

        def package(name, version, date, dependency=False):
            path = "fixture.test/" + name
            directory = self.registry / path / "@v"
            directory.mkdir(parents=True, exist_ok=True)
            with (directory / "list").open("a") as out:
                print(version, file=out)
            manifest = f"module {path}\ngo 1.20\n"
            source = f"package {name}\n"
            if dependency:
                manifest += f"require fixture.test/leaf {version}\n"
                source += 'import _ "fixture.test/leaf"\n'
            (directory / (version + ".mod")).write_text(manifest)
            # All commit times are old. Only the index records actual availability.
            (directory / (version + ".info")).write_text(json.dumps({"Version": version, "Time": OLD}))
            with zipfile.ZipFile(directory / (version + ".zip"), "w") as archive:
                archive.writestr(f"{path}@{version}/go.mod", manifest)
                archive.writestr(f"{path}@{version}/lib.go", source)
            rows.append({"Path": path, "Version": version, "Timestamp": date})

        for version, date in (("v1.0.0", OLD), ("v1.1.0", CUTOFF.isoformat()), ("v1.2.0", YOUNG)):
            package("leaf", version, date)
            package("direct", version, date, dependency=True)
        project = Path(".")
        directory = self.root / project
        subprocess.run(["git", "init", "--quiet", str(directory)], check=True)
        (directory / ".gitignore").write_text("output/\n")
        (directory / "main.go").write_text('package main\nimport _ "fixture.test/direct"\nfunc main(){}\n')
        (directory / "go.mod").write_text(f"module fixture.test/consumer\ngo {pin}\nrequire fixture.test/direct v1.0.0\n")
        subprocess.run([go, "mod", "tidy"], cwd=directory, env=env, check=True)
        output = directory / "output"
        output.mkdir()
        (output / "discard.go").write_text('package output\nimport _ "fixture.test/unavailable"\n')
        initial = (directory / "go.mod").read_bytes()
        dest = self.work / project

        def public_page(url, **_):
            if not isinstance(url, str):
                self.assertEqual(url.get_method(), "HEAD")
                response = io.BytesIO()
                response.headers = {}
                return response
            self.assertTrue(url.startswith("https://index.golang.org/index?"))
            return io.BytesIO("\n".join(map(json.dumps, rows)).encode())

        with patch.dict(os.environ, GO=str(go)), patch.object(updater, "go_environment", return_value=env), \
                patch.object(updater, "urlopen", side_effect=public_page):
            shutil.copytree(directory, dest, dirs_exist_ok=True)
            updater.update_go(self.root, project, self.work, CUTOFF)
            selected = (dest / "go.mod").read_text()
            for dep in ("leaf", "direct"):
                self.assertIn(f"fixture.test/{dep} v1.1.0", selected)
                self.assertIn(f"fixture.test/{dep} v1.1.0 h1:", (dest / "go.sum").read_text())
            self.assertNotIn("v1.2.0", selected)
            self.assertEqual((directory / "go.mod").read_bytes(), initial)
            updater.update_go(self.root, project, self.work, CUTOFF)
            self.assertEqual((dest / "go.mod").read_text(), selected)
            shutil.copytree(directory, dest, dirs_exist_ok=True)
            rows[2]["Timestamp"] = YOUNG  # v1.1.0 leaf, newly required by the eligible v1.1.0 direct.
            with self.assertRaisesRegex(updater.Held, "fixture.test/leaf"):
                updater.update_go(self.root, project, self.work, CUTOFF)
            shutil.copytree(directory, dest, dirs_exist_ok=True)
            rows.clear()
            with self.assertRaisesRegex(updater.Held, "public index"):
                updater.update_go(self.root, project, self.work, CUTOFF)

    def test_go_proxy_cache_date_locates_only_the_exact_index_record(self):
        name, version = "fixture.test/Upper", "v1.2.0"
        for path, ver, date in ((name, version, OLD), (name, version, YOUNG),
                                (name.lower(), version, OLD), (name, "v1.2.1", OLD)):
            with self.subTest(path=path, version=ver, date=date):
                head = io.BytesIO()
                head.headers = {"Last-Modified": "Mon, 02 Nov 2026 10:00:00 GMT"}
                row = {"Path": path, "Version": ver, "Timestamp": date}
                responses = [io.BytesIO(), head, io.BytesIO(json.dumps(row).encode())]
                with patch.object(updater, "urlopen", side_effect=responses) as reads:
                    if (name, version) == (path, ver):
                        self.assertEqual(updater.go_publication(name, version, OLD), datetime.fromisoformat(date))
                    else:
                        with self.assertRaises(updater.Held):
                            updater.go_publication(name, version, OLD)
                request = reads.call_args_list[1].args[0]
                self.assertEqual(request.method, "HEAD")
                self.assertEqual(request.full_url, "https://proxy.golang.org/fixture.test/!upper/@v/v1.2.0.mod")
                self.assertIn("2026-11-02T09%3A59%3A59", reads.call_args_list[2].args[0])

    def test_cargo_updates_aged_direct_and_transitive_crates_and_preserves_a_younger_pin(self):
        settings, pinned = self.rust_tools()
        project = Path("sdk/rust")
        directory = self.work / project
        directory.mkdir(parents=True)
        src = self.root / project / "src"
        src.mkdir(parents=True)
        (src / "lib.rs").touch()

        httpd = ThreadingHTTPServer(("127.0.0.1", 0), partial(QuietHTTP, directory=str(self.registry)))
        thread = threading.Thread(target=httpd.serve_forever)
        thread.start()
        self.addCleanup(httpd.server_close)
        self.addCleanup(thread.join)
        self.addCleanup(httpd.shutdown)
        index = f"http://127.0.0.1:{httpd.server_port}"
        registry_config = directory / ".cargo/config.toml"
        registry_config.parent.mkdir()
        registry_config.write_text('[source.crates-io]\nreplace-with="fixture"\n'
                                   f'[source.fixture]\nregistry="sparse+{index}/"\n')
        (self.registry / "config.json").write_text(json.dumps({"dl": index + "/never-download"}))
        checksums = {}
        for name in ("fixture-direct", "fixture-leaf", "fixture-retain"):
            rows = []
            for n, date in enumerate((OLD, CUTOFF.isoformat(), YOUNG)):
                version = f"1.{n}.0"
                checksum = f"{(n+1):064x}"
                checksums[name, version] = checksum
                deps = [{"name":"fixture-leaf", "req":"^1", "features":[], "optional":False,
                         "default_features":True, "target":None, "kind":"normal"}] if name == "fixture-direct" else []
                rows.append(dict(name=name, vers=version, cksum=checksum, deps=deps,
                                 pubtime=date.replace("+00:00", "Z"), yanked=False, features={}))
            path = self.registry / "fi/xt" / name
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text("\n".join(map(json.dumps, rows)) + "\n")

        manifest = directory / "Cargo.toml"
        manifest.write_text('[package]\nname="consumer"\nversion="0.1.0"\nedition="2024"\n'
                            '[dependencies]\nfixture-direct="=1.0.0"\nfixture-leaf="=1.0.0"\nfixture-retain="=1.2.0"\n')
        (directory / "src").symlink_to(src, target_is_directory=True)
        env = os.environ | {"CARGO_HOME":str(self.root / "test/sdk/.tools/rust/cargo"), "RUSTC":str(pinned / "bin/rustc")}
        subprocess.run([pinned / "bin/cargo", "generate-lockfile"], cwd=directory, check=True, env=env)
        manifest.write_text(manifest.read_text().replace('="=1.0.0"', '="1"').replace('\nfixture-leaf="1"', ''))
        with patch.object(updater, "urlopen", side_effect=lambda url, **kw: urlopen(url.replace("https://index.crates.io", index), **kw)):
            updater.update_rust(self.root, project, self.work, CUTOFF)
            locked = updater.locked_crates(directory / "Cargo.lock")
            self.assertEqual(locked, {
                (name, version):checksums[name, version] for name, version in (
                    ("fixture-direct","1.1.0"), ("fixture-leaf","1.1.0"), ("fixture-retain","1.2.0"))
            })
            self.assertEqual(datetime.fromisoformat(json.loads(settings.read_text())["dependencyCutoff"]), CUTOFF)
            original = (directory / "Cargo.lock").read_bytes()
            updater.update_rust(self.root, project, self.work, CUTOFF)
            self.assertEqual((directory / "Cargo.lock").read_bytes(), original)
            self.assertEqual(tomllib.loads(manifest.read_text())["dependencies"]["fixture-direct"], "1")

    def rust_tools(self):
        config = json.loads((ROOT / "test/sdk/rust/tools.json").read_text())
        config["dependencyCutoff"] = OLD
        profile = config["rust"] + "-" + config["host"]
        pinned = ROOT / "test/sdk/.tools/rust/rustup/toolchains" / profile
        if not (pinned / "bin/cargo").is_file():
            self.skipTest("prepare the pinned Rust SDK toolchain to exercise the resolver")
        toolchain = self.root / "test/sdk/.tools/rust/rustup/toolchains" / profile
        toolchain.parent.mkdir(parents=True)
        toolchain.symlink_to(pinned, target_is_directory=True)
        settings = self.work / "test/sdk/rust/tools.json"
        settings.parent.mkdir(parents=True)
        settings.write_text(json.dumps(config))
        return settings, pinned

    def test_upstream_tool_locks_read_the_two_pinned_archives(self):
        settings, _ = self.rust_tools()
        config = json.loads(settings.read_text())
        downloads = self.root / "test/sdk/.tools/rust/downloads"
        downloads.mkdir()
        for stem, cache in (("generator", "generator"), ("deny", "deny-source")):
            name = "fixture-" + stem
            manifest = f'[package]\nname="{name}"\nversion="1.1.0"\nedition="2024"\n'.encode()
            archive = downloads / (cache + ".tar.gz")
            with tarfile.open(archive, "w:gz") as bundle:
                for path, data in (("Cargo.toml", manifest), ("src/lib.rs", b"")):
                    info = tarfile.TarInfo("checkout/" + path)
                    info.size = len(data)
                    bundle.addfile(info, io.BytesIO(data))
            config[stem]["archiveSha256"] = hashlib.sha256(archive.read_bytes()).hexdigest()
            (settings.parent / (stem + ".lock")).write_text(
                f'version = 4\n[[package]]\nname = "{name}"\nversion = "1.0.0"\n'
            )
        settings.write_text(json.dumps(config))
        updater.update_rust(self.root, Path("test/sdk/rust"), self.work, CUTOFF)
        self.assertEqual(config, json.loads(settings.read_text()))
        for stem in ("generator", "deny"):
            lock = tomllib.loads((settings.parent / (stem + ".lock")).read_text())
            self.assertEqual(lock["package"], [{"name": "fixture-" + stem, "version": "1.1.0"}])
        config["generator"]["archiveSha256"] = "0" * 64
        settings.write_text(json.dumps(config))
        with self.assertRaisesRegex(ValueError, "generator:.*checksum"):
            updater.update_rust(self.root, Path("test/sdk/rust"), self.work, CUTOFF)
