"""Upgrade evidence must identify the same approved release and real client result."""

import hashlib
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch

import artifacts
import readback
import run


class ClientEvidence(unittest.TestCase):
    def setUp(self):
        self.seed = {"identifier": "published", "resourceId": "resource", "listingId": "listing", "releaseId": "release"}
        self.record = {
            "resource": {"id": "resource", "canonicalIdentifier": "published"},
            "version": {"id": "version", "version": "1.0", "resourceId": "resource"},
            "listing": {"id": "listing", "currentReleaseId": "release", "resourceId": "resource"},
            "versionRevision": {"id": "vr", "resourceVersionId": "version", "evidenceSetId": "evidence", "contentSetDigest": "content"},
            "listingRevision": {"id": "lr", "listingId": "listing", "versionRevisionId": "vr"},
            "release": {"id": "release", "listingId": "listing", "versionRevisionId": "vr",
                        "listingRevisionId": "lr", "submissionId": "submitted"},
            "evidence": {"id": "evidence", "digest": "validation", "subjectDigest": "content"},
        }

    def test_wrong_evidence_or_revision_from_another_release(self):
        identity = readback.record_identity(self.record, self.seed)
        self.assertEqual((identity["evidenceId"], identity["versionRevisionId"], identity["submissionId"]),
                         ("evidence", "vr", "submitted"))
        self.assertEqual(identity["contentSetDigest"], "content")
        for section, key in (("evidence", "id"), ("evidence", "subjectDigest"), ("release", "listingRevisionId"), ("listing", "currentReleaseId"),
                             ("versionRevision", "resourceVersionId"), ("listingRevision", "versionRevisionId")):
            with self.subTest(section=section, key=key), patch.dict(self.record[section], {key: "unrelated"}):
                with self.assertRaises(ValueError):
                    readback.record_identity(self.record, self.seed)

    def test_same_etag_on_another_snapshot_is_insufficient(self):
        seed = {"snapshotId": "selected", "snapshotEtag": "digest"}
        profiles = {"ardProfile": "ard", "aiCatalogProfile": "ai-catalog"}
        host = {"host": "127.0.0.1", "mode": "anonymous", "status": "recorded", "mismatches": [],
                "active": {"id": "selected", "etag": "digest", "generation": 1, "host": "127.0.0.1",
                           "state": "active", "audience": "anonymous", **profiles}}
        self.assertEqual(readback.active_snapshot({"hosts": [host]}, host["host"], seed, profiles), host["active"])
        for field, wrong in (("id", "replacement"), ("host", "localhost"), ("audience", "authenticated"),
                             ("state", "retired"), ("ardProfile", "wrong"), ("aiCatalogProfile", "wrong")):
            with self.subTest(field=field), patch.dict(host["active"], {field: wrong}), self.assertRaises(ValueError):
                readback.active_snapshot({"hosts": [host]}, host["host"], seed, profiles)

    def test_ard_requires_one_exact_version_and_no_private_draft(self):
        identity = readback.record_identity(self.record, self.seed)
        item = {"identifier": "published", "version": "1.0"}
        readback.check_page({"items": [item], "total": 1}, "draft", identity)
        for page in ({"items": [item, item], "total": 2}, {"items": [{**item, "version": "2.0"}], "total": 1},
                     {"items": [item, {"identifier": "draft"}], "total": 2},
                     {"items": [item], "total": 2}, {"items": [item], "total": 1, "pageToken": "next"}):
            with self.subTest(page=page), self.assertRaises(ValueError):
                readback.check_page(page, "draft", identity)

    def test_paired_manifests_bind_exact_release_and_exclude_private_draft(self):
        identity = readback.record_identity(self.record, self.seed)
        item = {"identifier": "published", "version": "1.0"}
        ard = {"entries": [{**item, "@id": "published"}]}
        ai = {"specVersion": "1.0", "entries": [item]}
        readback.check_manifests(ard, ai, "draft", identity)
        for bad_ard, bad_ai in (({"entries": [{**item, "@id": "different"}]}, ai),
                                (ard, {**ai, "specVersion": "0.9"}),
                                (ard, {**ai, "entries": [{**item, "version": "2.0"}]}),
                                (ard, {**ai, "entries": [item, {"identifier": "draft"}]})):
            with self.subTest(ard=bad_ard, ai=bad_ai), self.assertRaises(ValueError):
                readback.check_manifests(bad_ard, bad_ai, "draft", identity)

    def test_readback_binds_ai_catalog_validator_and_bytes_to_released_baseline(self):
        origin = "http://127.0.0.1:8081"
        ard_path = "/.well-known/ard.json"
        ai_path = "/.well-known/ai-catalog.json"
        profiles = {"ardProfile": "ard", "aiCatalogProfile": "ai-catalog"}
        seed = {"snapshotId": "selected", "snapshotEtag": '"ard"', "resources": [{**self.seed, "kind": "mcp_server"}]}
        active = {**profiles, "id": "selected", "etag": '"ard"', "generation": 1,
                  "host": "127.0.0.1", "audience": "anonymous", "state": "active"}
        overview = {"hosts": [{"host": active["host"], "mode": "anonymous", "status": "recorded", "mismatches": [], "active": active}]}
        entry = {"identifier": "published", "version": "1.0"}
        ard = {"entries": [{**entry, "@id": "published"}]}
        ai_bytes = b'{"specVersion":"1.0","entries":[{"identifier":"published","version":"1.0"}]}'
        responses = {ard_path: (json.dumps(ard).encode(), '"ard"'), ai_path: (ai_bytes, '"ai"'),
                     "/openapi/control-v1.yaml": (b"contract", None),
                     "/api/v1/overview/publication": (json.dumps(overview).encode(), None)}

        def get(base, path, headers=None, status=200):
            self.assertEqual(base, origin)
            body, etag = responses[path]
            if status == 304:
                self.assertIn(path, (ard_path, ai_path))
                self.assertEqual(headers, {"If-None-Match": etag})
                return b"", etag
            return body, etag

        cli_responses = {"record": {"data": self.record}, "list": {"data": {"items": [entry], "total": 1}},
                         "manifest": {"meta": {"etag": '"ard"'}, "data": ard}}
        with tempfile.TemporaryDirectory() as temporary, patch.object(readback, "raw_get", side_effect=get) as fetch, \
             patch.object(readback, "run_cli", side_effect=lambda _binary, args, *_: cli_responses[args[1]]):
            root = Path(temporary)
            baseline = root / "baseline.json"
            inputs = {}
            for phase in ("released", "candidate"):
                cli = root / phase
                cli.write_bytes(phase.encode())
                build = {**profiles, "version": phase, "commit": phase, "sourceState": "clean"}
                inputs[phase] = {**build, "cli": str(cli), "cliSha256": artifacts.digest(cli),
                                 "openapiSha256": hashlib.sha256(b"contract").hexdigest()}
                responses["/version"] = (json.dumps(build).encode(), None)
                evidence = readback.readback(inputs, phase, origin, seed, "draft", baseline, "reader", "operator")
                self.assertEqual(evidence[phase]["aiCatalogEtag"], '"ai"')
                self.assertEqual(evidence[phase]["aiCatalogSha256"], hashlib.sha256(ai_bytes).hexdigest())
            fetch.assert_any_call(origin, ai_path, {"If-None-Match": '"ai"'}, status=304)
            responses[ai_path] = (ai_bytes + b"\n", '"ai"')
            with self.assertRaisesRegex(ValueError, "readback differs from released baseline"):
                readback.readback(inputs, "candidate", origin, seed, "draft", baseline, "reader", "operator")


class ReleaseEvidence(unittest.TestCase):
    def test_replacing_shared_inputs_cannot_redirect_an_admitted_campaign(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            shared = root / "inputs.json"
            original = {"source": {"commit": "commit"}, "candidate": {"chart": "first-chart.tgz"}}
            replacement = {**original, "candidate": {"chart": "second-chart.tgz"}}
            shared.write_text(json.dumps(original))

            def deployment(command, environment):
                shared.write_text(json.dumps(replacement))
                child_inputs = Path(environment["RELEASE_UPGRADE_INPUTS"])
                self.assertEqual(command[command.index("--inputs") + 1], str(child_inputs))
                self.assertEqual(json.loads(child_inputs.read_bytes()), original)
                report = child_inputs.parent / "compose/report.json"
                report.parent.mkdir()
                report.write_text("{}")

            with patch.object(artifacts, "ROOT", root), patch.dict(os.environ, RELEASE_UPGRADE_INPUTS=str(shared)), \
                 patch.object(run.os, "umask"), patch.object(artifacts, "verify", side_effect=lambda p: json.loads(p.read_bytes())), \
                 patch.object(run, "campaign", side_effect=deployment), patch.object(run, "verify_report"):
                with self.assertRaisesRegex(ValueError, "prepared inputs changed"):
                    run.run("compose")
            receipt_file, = (root / "output/release-upgrade").glob("compose-*/verification.json")
            receipt = json.loads(receipt_file.read_bytes())
            self.assertEqual((receipt["stage"], receipt["status"], receipt["preparedImages"]), ("verification", "failed", "borrowed"))
            self.assertEqual(receipt["admittedInputsSha256"], artifacts.digest(receipt_file.with_name("admitted-inputs.json")))

    def test_unreadable_borrowed_inputs_report_admission_failure(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            missing = root / "missing.json"
            with patch.object(artifacts, "ROOT", root), patch.dict(os.environ, RELEASE_UPGRADE_INPUTS=str(missing)), \
                 patch.object(run.os, "umask"), patch.object(artifacts, "remove_images") as remove:
                with self.assertRaises(FileNotFoundError):
                    run.run("compose")
            remove.assert_not_called()
            receipt, = (root / "output/release-upgrade").glob("compose-*/verification.json")
            self.assertEqual(json.loads(receipt.read_bytes()), {
                "campaign": "compose", "inputs": str(missing), "stage": "admission", "status": "failed", "preparedImages": "borrowed"})

    def test_cleanup_attempts_second_alias_after_first_removal_fails(self):
        with patch.object(subprocess, "check_output", return_value=b"image-id"), \
             patch.object(subprocess, "run", side_effect=[subprocess.CalledProcessError(1, ["docker"]), None]) as remove:
            with self.assertRaisesRegex(artifacts.ImageCleanupError, "private:released"):
                artifacts.remove_images(("private:released", "private:candidate"))
        self.assertEqual([call.args[0] for call in remove.call_args_list],
                         [["docker", "image", "rm", "private:released"], ["docker", "image", "rm", "private:candidate"]])

    def test_inventory_and_archive_both_bind_shipped_bytes(self):
        with tempfile.TemporaryDirectory() as tmp:
            d = Path(tmp)
            keys = ("cli/catalogctl-0.1.2-linux-amd64.tar.gz", "charts/open-agentic-catalog-0.1.2.tgz")
            files = {}
            for k in keys:
                p = d / Path(k).name
                p.write_bytes(k.encode())
                files[k] = artifacts.digest(p)
            manifest = {"build": {"commit": "old"}, "files": files}
            m, sums = d / "release.json", d / "SHA256SUMS"
            m.write_text(json.dumps(manifest))
            sums.write_text("".join(f"{v}  {Path(k).name}\n" for k, v in files.items()))
            with patch.object(artifacts, "RELEASE_MANIFEST", artifacts.digest(m)), \
                 patch.object(artifacts, "RELEASE_SUMS", artifacts.digest(sums)), \
                 patch.object(artifacts.check, "release_commit", return_value="old"):
                actual, cli, chart = artifacts.release_assets(d)
                self.assertEqual(actual, manifest)
                self.assertEqual(artifacts.digest(cli), files[keys[0]])
                chart.write_bytes(b"locally repackaged")
                with self.assertRaisesRegex(ValueError, "archive mismatch"):
                    artifacts.release_assets(d)
                sums.write_text("alternate inventory")
                with self.assertRaisesRegex(ValueError, "published"):
                    artifacts.release_assets(d)

    def test_missing_client_or_cleanup_cannot_report_a_pass(self):
        inputs = {"candidate": {"cliSha256": "new"}, "released": {"cliSha256": "old"}}
        retained = {"cliSha256": "old", "record": {"releaseId": "abc"}, "manifestSha256": "manifest",
                    "aiCatalogSha256": "ai-manifest", "aiCatalogEtag": "ai-validator",
                    "snapshotId": "snapshot", "etag": "validator", "generation": 1, "host": "127.0.0.1",
                    "audience": "anonymous", "ardProfile": "ard", "aiCatalogProfile": "ai-catalog"}
        current = {**retained, "cliSha256": "new"}
        report = {"result": "passed", "cleanupPassed": True, "releasedClients": {"released": retained},
                  "candidateClients": {"released": retained, "candidate": current}}
        run.verify_report("helm", report, inputs)
        for change in ({"cleanupPassed": False}, {"candidateClients": {"candidate": current}}, *(
            {"candidateClients": {"released": retained, "candidate": {**current, field: "new"}}}
            for field in ("etag", "aiCatalogEtag", "aiCatalogSha256")
        )):
            with self.subTest(change=change), self.assertRaises(ValueError):
                run.verify_report("helm", {**report, **change}, inputs)
