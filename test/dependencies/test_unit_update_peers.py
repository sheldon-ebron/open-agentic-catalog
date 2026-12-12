"""Interoperability lock and immutable source records use the same selected artifacts."""

import hashlib
import json
from pathlib import Path
import shutil
import sys
import tempfile
import unittest
from unittest.mock import call, patch

ROOT = Path(__file__).resolve().parents[2]
with patch.object(sys, "path", [str(ROOT / "scripts"), *sys.path]):
    import update_peers as peers


class PeerUpdates(unittest.TestCase):
    def setUp(self):
        self.work = Path(self.enterContext(tempfile.TemporaryDirectory()))

    def inputs(self, project):
        directory = self.work / project
        directory.mkdir(parents=True)
        for f in [project / "package.json", project / "package-lock.json", peers.PEER_RECORDS[project]]:
            shutil.copyfile(ROOT / f, self.work / f)
        return directory, self.work / peers.PEER_RECORDS[project]

    def test_pi_annotated_tag_binds_the_manifest_to_the_commit(self):
        name, version = peers.PI_HOST, "9.0.0"
        package = {"version": version, "resolved": "https://registry.example/host.tgz", "integrity": "sha512-host"}
        dist = {"tarball": package["resolved"], "integrity": package["integrity"]}
        release = {"name": name, "version": version, "dist": dist}
        registry = self.enterContext(patch.object(peers, "registry", return_value=release))
        tag, commit = "a" * 40, "b" * 40
        ref = {"object": {"type": "tag", "sha": tag}}
        replies = [ref, {"object": {"type": "commit", "sha": commit}}]
        github = self.enterContext(patch.object(peers, "github", side_effect=replies))
        manifest = json.dumps({"name": name, "version": version}).encode()
        source = self.enterContext(patch.object(peers, "contents", return_value=manifest))
        pin, revision = peers.provenance(name, package)
        registry.assert_called_once_with(name, version)
        tag_calls = [call("repos/earendil-works/pi/git/ref/tags/v9.0.0"), call("repos/earendil-works/pi/git/tags/" + tag)]
        self.assertEqual(github.call_args_list, tag_calls)
        source.assert_called_once_with("earendil-works/pi", commit, "packages/coding-agent/package.json")
        self.assertEqual((revision, pin["sourceRevision"], pin["gitHead"]), (commit, commit, None))

        registry.return_value = release | {"gitHead": commit}
        github.reset_mock()
        source.reset_mock()
        pin, revision = peers.provenance(name, package)
        self.assertEqual((revision, pin["gitHead"]), (commit, commit))
        github.assert_not_called()
        source.assert_called_once_with("earendil-works/pi", commit, "packages/coding-agent/package.json")

        for label, head, target, reason in (
            ("tree", None, {"type": "tree", "sha": commit}, "release tag does not identify a commit"),
            ("short commit", None, {"type": "commit", "sha": commit[:-1]}, "missing immutable source"),
            ("invalid gitHead", "g" * 40, None, "missing immutable source"),
        ):
            with self.subTest(label=label):
                registry.return_value = release if head is None else release | {"gitHead": head}
                github.reset_mock()
                github.side_effect = [ref, {"object": target}] if target else []
                source.reset_mock()
                with self.assertRaisesRegex(peers.Held, reason):
                    peers.provenance(name, package)
                self.assertEqual(github.call_args_list, tag_calls if target else [])
                source.assert_not_called()

    def test_pi_different_releases_hold_before_source_lookup_or_record_write(self):
        directory = self.work / peers.PI
        directory.mkdir(parents=True)
        manifest, lock = directory / "package.json", directory / "package-lock.json"
        record = self.work / peers.PEER_RECORDS[peers.PI]
        record.write_text(json.dumps({"hostVersion": "1.0.0", "dispatcherVersion": "7.0.0", "releaseDates": {}}))
        registry = self.enterContext(patch.object(peers, "registry"))
        github = self.enterContext(patch.object(peers, "github"))

        def inputs(host):
            deps = {peers.PI_HOST: host, "@earendil-works/pi-ai": "1.0.0", "undici": "7.0.0"}
            packages = {"node_modules/" + name: {"version": version} for name, version in deps.items()}
            manifest.write_text(json.dumps({"dependencies": deps}))
            lock.write_text(json.dumps({"packages": {"": {"dependencies": deps}, **packages}}))
            return {name + "@" + version: "2026-01-01T00:00:00Z" for name, version in deps.items()}

        dates = inputs("1.0.0")
        peers.refresh_peer(self.work, peers.PI, dates)
        self.assertEqual(json.loads(record.read_bytes())["releaseDates"], dates)
        changed_dates = inputs("1.1.0")
        before = [path.read_bytes() for path in (manifest, lock, record)]
        with self.assertRaisesRegex(peers.Held, "Pi host and AI package selected different releases"):
            peers.refresh_peer(self.work, peers.PI, changed_dates)
        self.assertEqual([path.read_bytes() for path in (manifest, lock, record)], before)
        registry.assert_not_called()
        github.assert_not_called()

    def test_mcp_tag_missing_githead_requires_matching_immutable_manifest_and_archive(self):
        directory, record = self.inputs(peers.MCP)
        lock = json.loads((directory / "package-lock.json").read_bytes())
        name = "@modelcontextprotocol/inspector"
        package = lock["packages"]["node_modules/" + name]
        package["version"] = "9.0.0"
        (directory / "package-lock.json").write_text(json.dumps(lock))
        release = {"name": name, "version": "9.0.0", "dist": {"integrity": package["integrity"], "tarball": package["resolved"]}}
        revision = "f" * 40
        tag = {"object": {"type": "commit", "sha": revision}}
        before = record.read_bytes()
        self.enterContext(patch.object(peers, "registry", return_value=release))
        ref = self.enterContext(patch.object(peers, "github", return_value=tag))
        source = self.enterContext(patch.object(peers, "contents"))
        for field, wrong in (("name", "@example/other"), ("version", "8.0.0")):
            with self.subTest(field=field):
                source.return_value = json.dumps(release | {field: wrong}).encode()
                with self.assertRaisesRegex(peers.Held, "source manifest differs"):
                    peers.refresh_peer(self.work, peers.MCP, {})
                self.assertEqual(record.read_bytes(), before)
        source.return_value = json.dumps(release).encode()
        peers.refresh_peer(self.work, peers.MCP, {})
        ref.assert_called_with("repos/modelcontextprotocol/inspector/git/ref/tags/9.0.0")
        source.assert_called_with("modelcontextprotocol/inspector", revision, "package.json")
        self.assertEqual(json.loads(record.read_bytes())[name + "@9.0.0"]["sourceRevision"], revision)
        release["dist"]["integrity"] += "changed"
        with self.assertRaisesRegex(peers.Held, "artifact differs"):
            peers.provenance(name, package)

    def test_pi_refresh_binds_both_packages_license_dates_and_file_digests(self):
        directory, record = self.inputs(peers.PI)
        lock = directory / "package-lock.json"
        value = json.loads(lock.read_bytes())
        manifest = directory / "package.json"
        doc = json.loads(manifest.read_bytes())
        names = [peers.PI_HOST, "@earendil-works/pi-ai"]
        new = "9.0.0"
        for name in names:
            value["packages"]["node_modules/" + name]["version"] = new
            value["packages"][""]["dependencies"][name] = doc["dependencies"][name] = new
        manifest.write_text(json.dumps(doc))
        lock.write_text(json.dumps(value))
        dates = {name + "@" + new: "2026-01-01T00:00:00Z" for name in names}
        original = json.loads(record.read_bytes())
        original["hostLicenseDigest"] = hashlib.sha256(b"license").hexdigest()
        record.write_text(json.dumps(original))
        source = self.enterContext(patch.object(peers, "provenance", side_effect=[({}, "a"*40), ({}, "b"*40)]))
        license_file = self.enterContext(patch.object(peers, "contents", return_value=b"changed"))
        with self.assertRaisesRegex(peers.Held, "different source commits"):
            peers.refresh_peer(self.work, peers.PI, dates)
        license_file.assert_not_called()
        self.assertEqual(json.loads(record.read_bytes()), original)
        source.side_effect = None
        source.return_value = ({}, "a"*40)
        with self.assertRaisesRegex(peers.Held, "license changed"):
            peers.refresh_peer(self.work, peers.PI, dates)
        self.assertEqual(json.loads(record.read_bytes()), original)
        license_file.return_value = b"license"
        peers.refresh_peer(self.work, peers.PI, dates)
        result = json.loads(record.read_bytes())
        self.assertEqual(result["hostVersion"], new)
        self.assertEqual(result["hostRevision"], "a"*40)
        self.assertEqual(result["hostPublished"], dates[names[0] + "@" + new])
        self.assertNotIn(names[0] + "@" + original["hostVersion"], result["releaseDates"])
        self.assertEqual(result["runtimeLockDigest"], hashlib.sha256(lock.read_bytes()).hexdigest())
        self.assertEqual(result["runtimeManifestDigest"], hashlib.sha256(manifest.read_bytes()).hexdigest())
