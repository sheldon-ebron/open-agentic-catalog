"""Seal synthetic release evidence using real files and no external processes."""

import hashlib
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import candidate


SOURCE = {"commit": "a" * 40, "sourceSha256": "b" * 64}
BUILD = {"version": "0.1.0", "commit": SOURCE["commit"], "sourceState": "clean"}
IMAGE = "open-agentic-catalog:fixture"
IMAGE_ID = "sha256:" + "c" * 64
OTHER_ID = "sha256:" + "d" * 64
PLATFORM = "linux/amd64"
ARCHIVE = b"fixture image archive"
TRIVY_VERSION = json.loads((candidate.ROOT / "test/packaging/trivy.json").read_bytes())["version"]


class CandidateSealTests(unittest.TestCase):
    def setUp(self):
        self.source = self.enterContext(patch.object(candidate.admission, "source_identity", return_value=SOURCE))
        self.enterContext(patch.object(candidate.subprocess, "Popen", side_effect=AssertionError("unexpected process")))
        self.enterContext(patch.object(candidate, "run", self.run_command))
        self.image_id = IMAGE_ID
        self.on_save = None
        self.prepare_evidence()

    def prepare_evidence(self, product="backend"):
        root = Path(self.enterContext(tempfile.TemporaryDirectory())).resolve()
        self.product = product
        self.directory = root / "candidate"
        self.descriptor = self.directory / "candidate.json"
        self.archive = self.directory / "image.tar"
        self.inspection = self.directory / "inspection.json"
        self.sbom = self.directory / "sbom/image.spdx.json"
        self.scan = root / "private/scan-fixture/run.json"
        self.sbom.parent.mkdir(parents=True)
        self.scan.parent.mkdir(parents=True)
        inspection = {"imageId": IMAGE_ID, "platform": PLATFORM, **BUILD}
        self.inspection.write_text(json.dumps(inspection))
        self.sbom.write_text(json.dumps({"name": IMAGE_ID, "spdxVersion": "SPDX-2.3"}))
        findings = {"image": {"vulnerabilities": 0, "secrets": 0}}
        if product == "ui":
            findings["frontend"] = {"vulnerabilities": 0, "secrets": 0}
        self.scan.write_text(json.dumps({
            "profile": product, "image": inspection, "outcome": "passed", "toolVersion": TRIVY_VERSION,
            "findings": findings,
        }))

    def run_command(self, args):
        if args == ["python3", "-B", "test/packaging/versioning.py", "metadata"]:
            return json.dumps(BUILD)
        if args == ["docker", "image", "inspect", IMAGE]:
            labels = {
                "org.opencontainers.image.title": "Open Agentic Catalog UI" if self.product == "ui" else "Open Agentic Catalog",
                "org.opencontainers.image.version": BUILD["version"],
                "org.opencontainers.image.revision": BUILD["commit"],
                "io.open-agentic-catalog.source-state": BUILD["sourceState"],
            }
            return json.dumps([{"Id": self.image_id, "Os": "linux", "Architecture": "amd64", "Config": {"Labels": labels}}])
        self.assertEqual(args, ["docker", "image", "save", "--output", str(self.archive), IMAGE])
        self.assertFalse(self.descriptor.exists())
        self.archive.write_bytes(ARCHIVE)
        if self.on_save:
            self.on_save()
        return ""

    def seal(self):
        return candidate.seal(self.directory, IMAGE, self.product, PLATFORM, self.scan.parent.parent)

    def test_seal_binds_the_saved_archive_and_only_the_public_evidence(self):
        self.assert_sealed({"image": {"vulnerabilities": 0, "secrets": 0}})

    def test_ui_seal_preserves_frontend_and_image_findings(self):
        self.prepare_evidence("ui")
        self.assert_sealed({"image": {"vulnerabilities": 0, "secrets": 0}, "frontend": {"vulnerabilities": 0, "secrets": 0}})

    def assert_sealed(self, findings):
        files = {
            "image.tar": hashlib.sha256(ARCHIVE).hexdigest(),
            "inspection.json": hashlib.sha256(self.inspection.read_bytes()).hexdigest(),
            "sbom/image.spdx.json": hashlib.sha256(self.sbom.read_bytes()).hexdigest(),
        }
        sealed = self.seal()
        summary = (self.directory / "scan-summary.json").read_bytes()
        self.assertEqual(json.loads(summary), {
            "outcome": "passed", "imageId": IMAGE_ID, "platform": PLATFORM, "toolVersion": TRIVY_VERSION,
            "findings": findings,
        })
        files["scan-summary.json"] = hashlib.sha256(summary).hexdigest()
        expected = {
            "schemaVersion": 1, "product": self.product, "platform": PLATFORM, "image": IMAGE,
            "imageId": IMAGE_ID, "source": SOURCE, "build": BUILD, "files": files,
            "checks": {"inspection": "success", "sbom": "success", "scan": "success"},
        }
        self.assertEqual(sealed, expected)
        self.assertEqual(candidate.read_candidate(self.descriptor, identity=SOURCE, product=self.product, platform=PLATFORM), expected)

    def test_inspection_must_match_image_and_platform_before_save(self):
        for change in ({"imageId": OTHER_ID}, {"platform": "linux/arm64"}):
            with self.subTest(change=change):
                self.inspection.write_text(json.dumps({"imageId": IMAGE_ID, "platform": PLATFORM, **BUILD, **change}))
                with self.assertRaisesRegex(ValueError, "Missing exact-image inspection"):
                    self.seal()
                self.assertFalse(self.archive.exists())
                self.assertFalse(self.descriptor.exists())

    def test_invalid_selection_stops_before_reading_the_checkout(self):
        for image, product, platform in ((IMAGE, "worker", PLATFORM), (IMAGE, "ui", "darwin/arm64"), ("--invalid", "backend", PLATFORM)):
            with self.subTest(image=image, product=product, platform=platform):
                with self.assertRaisesRegex(ValueError, "Invalid candidate selection"):
                    candidate.seal(self.directory, image, product, platform, self.scan.parent.parent)
                self.source.assert_not_called()

    def test_candidate_outputs_must_be_fresh(self):
        for path in (self.archive, self.descriptor, self.directory / "scan-summary.json"):
            with self.subTest(name=path.name):
                path.write_bytes(b"previous output")
                with self.assertRaisesRegex(ValueError, "Select a fresh owned candidate directory"):
                    self.seal()
                self.assertEqual(path.read_bytes(), b"previous output")
                path.unlink()
                self.source.assert_not_called()

    def test_save_does_not_follow_a_dangling_output_link(self):
        destination = self.directory.parent / "outside.tar"
        self.archive.symlink_to(destination)
        with self.assertRaisesRegex(ValueError, "Select a fresh owned candidate directory"):
            self.seal()
        self.assertFalse(destination.exists())
        self.source.assert_not_called()

    def test_scan_directory_must_supply_exactly_one_run(self):
        scan = self.scan.read_bytes()
        self.scan.unlink()
        with self.assertRaisesRegex(ValueError, "Missing exact-image scan"):
            self.seal()
        self.scan.write_bytes(scan)
        duplicate = self.scan.parent.parent / "scan-duplicate/run.json"
        duplicate.parent.mkdir()
        duplicate.write_bytes(scan)
        with self.assertRaisesRegex(ValueError, "Missing exact-image scan"):
            self.seal()
        self.assertFalse(self.archive.exists())
        self.assertFalse(self.descriptor.exists())

    def test_scan_must_have_passed(self):
        self.assert_scan_rejected(outcome="error")

    def test_private_scan_cannot_be_sealed_inside_the_candidate(self):
        private = self.directory / "licenses/fixture/scans"
        private.mkdir(parents=True)
        self.scan.rename(private / "run.json")
        with self.assertRaisesRegex(ValueError, "Private scan"):
            candidate.seal(self.directory, IMAGE, self.product, PLATFORM, private)
        self.assertFalse(self.archive.exists())
        self.assertFalse(self.descriptor.exists())

    def test_duplicate_json_members_cannot_hide_conflicting_evidence(self):
        for field, key in (("scan", "vulnerabilities"), ("inspection", "imageId"), ("sbom", "name")):
            with self.subTest(field=field):
                self.prepare_evidence()
                path = getattr(self, field)
                marker = json.dumps(key) + ":"
                raw = path.read_text()
                self.assertIn(marker, raw)
                path.write_text(raw.replace(marker, marker + "1," + marker, 1))
                with self.assertRaisesRegex(ValueError, "Duplicate release evidence key"):
                    self.seal()
                self.assertFalse(self.descriptor.exists())

    def test_readback_requires_the_matching_inspection_even_with_updated_hashes(self):
        for change in (None, {"imageId": OTHER_ID}, {"platform": "linux/arm64"}):
            with self.subTest(change=change):
                self.prepare_evidence("ui")
                sealed = self.seal()
                if change is None:
                    self.inspection.unlink()
                else:
                    inspection = json.loads(self.inspection.read_bytes())
                    self.inspection.write_text(json.dumps({**inspection, **change}))
                sealed["files"] = candidate.inventory(self.directory)
                self.descriptor.write_text(json.dumps(sealed))
                with self.assertRaisesRegex(ValueError, "Missing exact-image inspection"):
                    candidate.read_candidate(self.descriptor)

    def test_readback_rejects_ambiguous_descriptor_and_scan_summary(self):
        sealed = self.seal()
        original = self.descriptor.read_text()
        self.descriptor.write_text('{"schemaVersion": 0,' + original[1:])
        with self.assertRaisesRegex(ValueError, "Duplicate release evidence key"):
            candidate.read_candidate(self.descriptor)
        self.descriptor.write_text(json.dumps({**sealed, "schemaVersion": True}))
        with self.assertRaisesRegex(ValueError, "Invalid candidate descriptor"):
            candidate.read_candidate(self.descriptor)
        summary = self.directory / "scan-summary.json"
        summary.write_text('{"outcome": "failed",' + summary.read_text()[1:])
        sealed["files"]["scan-summary.json"] = candidate.digest(summary)
        self.descriptor.write_text(json.dumps(sealed))
        with self.assertRaisesRegex(ValueError, "Duplicate release evidence key"):
            candidate.read_candidate(self.descriptor)

    def test_readback_rejects_unexpected_files(self):
        sealed = self.seal()
        for evidence in (
            "run.json", "sbom/image.json", "scan-private/run.json",
            "licenses/fixture/private.spdx.json", "licenses/fixture/scans/run.json",
            "licenses/fixture/project/extra.spdx.json", "licenses/fixture/project/run.json",
            "licenses/fixture/go/image.json", "licenses/fixture/samples/frontend.json",
            "licenses/fixture/upstream/config.yaml", "licenses/fixture/dependencies/scan-test/secret.yaml",
            "licenses/fixture/go/ignore",
        ):
            with self.subTest(evidence=evidence):
                path = self.directory / evidence
                path.parent.mkdir(parents=True, exist_ok=True)
                path.write_text("{}")
                sealed["files"] = candidate.inventory(self.directory)
                self.descriptor.write_text(json.dumps(sealed))
                with self.assertRaisesRegex(ValueError, "Unexpected candidate evidence"):
                    candidate.read_candidate(self.descriptor)
                path.unlink()

    def test_backend_keeps_runtime_notices_only(self):
        for notice in (
            "project/LICENSE", "go/PATENTS", "dependencies/example.org/module/NOTICE",
            "upstream/checksums.txt", "upstream/spec/LICENSES/Apache-2.0.txt",
            "samples/artwork/README.md", "samples/packages/example/LICENSE.txt",
        ):
            path = self.directory / "licenses/fixture" / notice
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text("notice")
        sealed = self.seal()
        self.assertEqual(candidate.read_candidate(self.descriptor), sealed)

    def test_scan_must_match_product(self):
        self.assert_scan_rejected(profile="ui")

    def test_scan_must_match_image(self):
        self.assert_scan_rejected(image_id=OTHER_ID)

    def test_scan_must_match_platform(self):
        self.assert_scan_rejected(platform="linux/arm64")

    def test_passed_scan_requires_complete_zero_counts_for_the_selected_product(self):
        clean = {"vulnerabilities": 0, "secrets": 0}
        for product, findings in (
            ("backend", {}),
            ("backend", {"image": {"vulnerabilities": 0}}),
            ("backend", {"image": dict(clean, vulnerabilities=1)}),
            ("backend", {"image": dict(clean, secrets=False)}),
            ("backend", {"image": dict(clean, details="private fixture")}),
            ("backend", {"image": clean, "frontend": clean}),
            ("ui", {"image": clean}),
            ("ui", {"image": clean, "frontend": dict(clean, secrets=1)}),
        ):
            with self.subTest(product=product, findings=findings):
                self.prepare_evidence(product)
                scan = json.loads(self.scan.read_bytes())
                scan["findings"] = findings
                self.scan.write_text(json.dumps(scan))
                with self.assertRaisesRegex(ValueError, "Invalid candidate scan findings"):
                    self.seal()
                self.assertFalse((self.directory / "scan-summary.json").exists())
                self.assertFalse(self.archive.exists())
                self.assertFalse(self.descriptor.exists())

    def test_scan_must_use_the_pinned_tool(self):
        scan = json.loads(self.scan.read_bytes())
        scan["toolVersion"] += "-other"
        self.scan.write_text(json.dumps(scan))
        with self.assertRaisesRegex(ValueError, "Candidate scanner version mismatch"):
            self.seal()
        self.assertFalse((self.directory / "scan-summary.json").exists())
        self.assertFalse(self.archive.exists())
        self.assertFalse(self.descriptor.exists())

    def assert_scan_rejected(self, *, outcome="passed", profile="backend", image_id=IMAGE_ID, platform=PLATFORM):
        scan = json.loads(self.scan.read_bytes())
        scan.update(outcome=outcome, profile=profile)
        scan["image"].update(imageId=image_id, platform=platform)
        self.scan.write_text(json.dumps(scan))
        with self.assertRaisesRegex(ValueError, "Candidate scan did not pass"):
            self.seal()
        self.assertFalse(self.archive.exists())
        self.assertFalse(self.descriptor.exists())

    def test_missing_spdx_leaves_no_descriptor(self):
        self.sbom.unlink()
        with self.assertRaisesRegex(ValueError, "Missing candidate SPDX evidence"):
            self.seal()
        self.assertFalse(self.descriptor.exists())

    def test_oversized_inventory_leaves_no_descriptor(self):
        with patch.object(candidate, "MAX_SPDX_BYTES", self.sbom.stat().st_size - 1):
            with self.assertRaisesRegex(ValueError, "Candidate SPDX evidence exceeds bounds"):
                self.seal()
        self.assertFalse(self.descriptor.exists())

    def test_oversized_descriptor_is_never_published(self):
        with patch.object(candidate, "MAX_DESCRIPTOR_BYTES", 1):
            with self.assertRaisesRegex(ValueError, "Candidate descriptor exceeds bounds"):
                self.seal()
        self.assertFalse(self.descriptor.exists())

    def test_existing_descriptor_created_during_save_is_preserved(self):
        self.on_save = lambda: self.descriptor.write_bytes(b"other candidate")
        with self.assertRaises(FileExistsError):
            self.seal()
        self.assertEqual(self.descriptor.read_bytes(), b"other candidate")
        self.assertEqual(set(self.directory.iterdir()), {
            self.descriptor, self.archive, self.inspection, self.sbom.parent, self.directory / "scan-summary.json",
        })

    def test_spdx_for_another_image_leaves_no_descriptor(self):
        self.sbom.write_text(json.dumps({"name": OTHER_ID, "spdxVersion": "SPDX-2.3"}))
        with self.assertRaisesRegex(ValueError, "Candidate SPDX image mismatch"):
            self.seal()
        self.assertFalse(self.descriptor.exists())

    def test_readback_rejects_mixed_inventories_even_with_matching_file_hashes(self):
        sealed = self.seal()
        extra = self.sbom.with_name("other.spdx.json")
        extra.write_text(json.dumps({"name": OTHER_ID, "spdxVersion": "SPDX-2.3"}))
        sealed["files"]["sbom/other.spdx.json"] = hashlib.sha256(extra.read_bytes()).hexdigest()
        self.descriptor.write_text(json.dumps(sealed))
        with self.assertRaisesRegex(ValueError, "Candidate SPDX image mismatch"):
            candidate.read_candidate(self.descriptor)

    def test_readback_checks_the_scan_even_with_matching_file_hashes(self):
        sealed = self.seal()
        path = self.directory / "scan-summary.json"
        summary = json.loads(path.read_bytes())
        for change, reason in (
            ({"findings": {}}, "Invalid candidate scan findings"),
            ({"toolVersion": TRIVY_VERSION + "-other"}, "Candidate scanner version mismatch"),
            ({"private": "fixture"}, "Missing exact-image scan summary"),
        ):
            with self.subTest(change=change):
                path.write_text(json.dumps({**summary, **change}))
                sealed["files"][path.name] = hashlib.sha256(path.read_bytes()).hexdigest()
                self.descriptor.write_text(json.dumps(sealed))
                with self.assertRaisesRegex(ValueError, reason):
                    candidate.read_candidate(self.descriptor)

    def test_worktree_change_during_save_prevents_sealing_even_at_the_same_commit(self):
        def change_source():
            self.source.return_value = {**SOURCE, "sourceSha256": "f" * 64}

        self.on_save = change_source
        with self.assertRaisesRegex(ValueError, "Candidate source changed"):
            self.seal()
        self.assertEqual(self.archive.read_bytes(), ARCHIVE)
        self.assertFalse(self.descriptor.exists())

    def test_replaced_inspection_during_save_prevents_sealing(self):
        def replace_inspection():
            inspection = json.loads(self.inspection.read_bytes())
            inspection["imageId"] = OTHER_ID
            self.inspection.write_text(json.dumps(inspection))

        self.on_save = replace_inspection
        with self.assertRaisesRegex(ValueError, "Candidate evidence changed during save"):
            self.seal()
        self.assertFalse(self.descriptor.exists())

    def test_replaced_scan_summary_during_save_prevents_sealing(self):
        def replace_summary():
            path = self.directory / "scan-summary.json"
            summary = json.loads(path.read_bytes())
            summary["toolVersion"] += "-other"
            path.write_text(json.dumps(summary))

        self.on_save = replace_summary
        with self.assertRaisesRegex(ValueError, "Candidate evidence changed during save"):
            self.seal()
        self.assertFalse(self.descriptor.exists())

    def test_tag_replacement_during_save_prevents_sealing_even_with_identical_labels(self):
        def replace_image():
            self.image_id = OTHER_ID

        self.on_save = replace_image
        with self.assertRaisesRegex(ValueError, "Candidate image/platform mismatch"):
            self.seal()
        self.assertEqual(self.archive.read_bytes(), ARCHIVE)
        self.assertFalse(self.descriptor.exists())
