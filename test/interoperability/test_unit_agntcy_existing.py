"""Check existing Directory endpoint admission and result validation without sockets."""

import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import Mock, patch

import agntcy_existing as directory
from agntcy_lab import ASSETS, read_json


class Admission(unittest.TestCase):
    def test_https_origin_is_explicit_and_unambiguous(self):
        self.assertEqual(directory.https_origin("https://Directory.test/"), "https://directory.test")
        self.assertEqual(directory.https_origin("https://[::1]:8443"), "https://[::1]:8443")
        for origin in ("", "http://directory.test", "https://user:pass@directory.test", "https://directory.test/prefix",
                       "https://directory.test?", "https://directory.test#", "https://directory.test:0",
                       "https://directory.test:65536", "https://[::1]other", " https://directory.test",
                       "https://direction.test\\@other.test", "https://%64irectory.test"):
            with self.subTest(origin=origin), self.assertRaises(ValueError):
                directory.https_origin(origin)

    def test_missing_trust_or_nonlocal_write_refuses_before_creating_a_client(self):
        for origin, ca_file, grpc in (
            ("https://directory.test", "", ""),
            ("https://directory.test:8443", "ca.pem", "127.0.0.1:8888"),
            ("https://127.0.0.1:8443", "ca.pem", "directory.test:8888"),
            ("https://127.0.0.1:8443", "ca.pem", "127.0.0.1:8888/"),
        ):
            with (self.subTest(origin=origin, grpc=grpc), tempfile.TemporaryDirectory() as output,
                  patch.object(directory, "OUTPUT", Path(output)), patch.object(directory, "DirectoryHTTP") as client):
                self.assertEqual(directory.check(origin, ca_file, grpc), 1)
                client.assert_not_called()
                self.assertEqual(json.loads(next(Path(output).glob("*/result.json")).read_text())["stage"], "setup")


class Evidence(unittest.TestCase):
    def test_native_list_requires_bounded_typed_evidence(self):
        row = dict(identifier="urn:ai:org.agntcy:cid:synthetic", type="application/agent-card+json")
        result = dict(results=[row], totalCount=2, nextPageToken="opaque")
        http = Mock()
        http.get.return_value = json.dumps(result).encode()
        self.assertEqual(directory.native_page(http), dict(path=directory.LIST, page_entries=1, total_count=2, has_continuation=True))
        for wrong in (dict(totalCount=True), dict(results=[row, row]), dict(results=[{}]), dict(nextPageToken="")):
            with self.subTest(wrong=wrong), self.assertRaises(ValueError):
                http.get.return_value = json.dumps({**result, **wrong}).encode()
                directory.native_page(http)
        for raw in (b'{"results":[],"totalCount":0,"totalCount":1}', b'{"totalCount":NaN}', b'[]', b'{"x":"\xff"}'):
            with self.subTest(raw=raw), self.assertRaises(ValueError):
                directory.document(raw)

    def test_artifact_checks_cli_before_write_and_binds_the_https_export(self):
        lock, card = read_json(ASSETS / "deployment.json"), read_json(ASSETS / "card.json")
        http, lab = Mock(), Mock(lock=lock)
        lab.native.return_value.stdout = lock["cli_version"]
        http.get.return_value = json.dumps(card).encode()
        with (patch.object(directory, "FreshLab", return_value=lab), patch.object(directory, "file_digest") as digest,
              patch.object(directory, "native_artifact", return_value=(card, False)) as native):
            with self.assertRaisesRegex(ValueError, "install the pinned dirctl"):
                directory.artifact_round_trip(http, Path("/private"), "ca.pem", "127.0.0.1:8888", {})
            native.assert_not_called()
            http.get.assert_not_called()
            digest.return_value = lock["cli_sha256"]
            evidence = {}
            directory.artifact_round_trip(http, Path("/private"), "ca.pem", "127.0.0.1:8888", evidence)
            native.assert_called_once_with(lab)
            http.get.assert_called_once_with(f"/v1/agents/{lock['cid']}/export?format=a2a")
            self.assertEqual(evidence["cid"], lock["cid"])
            self.assertFalse(evidence["existing_seed"])
            http.get.return_value = b'{}'
            with self.assertRaisesRegex(ValueError, "differs from the native fixture"):
                directory.artifact_round_trip(http, Path("/private"), "ca.pem", "127.0.0.1:8888", {})
