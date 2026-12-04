"""Interoperability lock and immutable source records use the same selected artifacts."""

import hashlib
import json
from pathlib import Path
import shutil
import sys
import tempfile
import unittest
from unittest.mock import patch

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
        source = self.enterContext(patch.object(peers, "contents", return_value=b'{"version":"8.0.0"}'))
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
        with self.assertRaisesRegex(peers.Held, "different source commits"):
            peers.refresh_peer(self.work, peers.PI, dates)
        source.side_effect = None
        source.return_value = ({}, "a"*40)
        license_file = self.enterContext(patch.object(peers, "contents", return_value=b"changed"))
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
