"""Scanner receipt, file and result handling without installed tools or a daemon."""

from contextlib import redirect_stdout
from hashlib import sha256
import io
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest import mock

from fixtures import base, core, document, issue, native, runner


class RunnerCase(unittest.TestCase):
    def setUp(self):
        self.root = Path(self.enterContext(tempfile.TemporaryDirectory())).resolve()
        self.enterContext(mock.patch.object(subprocess, "Popen", side_effect=AssertionError("unexpected child process")))
        self.docker = self.enterContext(mock.patch.object(runner, "docker", side_effect=AssertionError("unexpected Docker call")))


class ReceiptTests(RunnerCase):
    def setUp(self):
        super().setUp()
        self.enterContext(mock.patch.object(runner, "require_host"))
        here, example = self.root / "test/mcp-scanner", self.root / "examples/mcp-scanner"
        owned = here / ".tools"
        owned.mkdir(parents=True)
        (example / "licenses").mkdir(parents=True)
        self.enterContext(mock.patch.multiple(runner, ROOT=self.root, HERE=here, EXAMPLE=example, OWNED=owned))
        self.inputs = [
            here / "pins.json", here / "requirements.in", here / "constraints.txt", here / "requirements.txt",
            here / "Containerfile", here / "runner.py", example / "worker.py", example / "catalog_mcp_scan.py",
            example / "licenses/libyara-COPYING",
        ]
        for path in self.inputs:
            path.write_bytes(b"original")
        self.env = runner.environment(self.root)
        self.path = owned / "installed.json"
        self.receipt = {"fingerprint": runner.fingerprint(), "version": runner.PINS["scanner"],
                        "rulesSha256": runner.PINS["rulesSha256"], "imageId": "sha256:" + "a" * 64}
        self.path.write_bytes(core.encoded(self.receipt))

    def test_changing_any_scanner_input_invalidates_the_installation(self):
        for path in self.inputs:
            with self.subTest(path=path.name):
                path.write_bytes(b"modified")
                try:
                    with self.assertRaisesRegex(runner.SetupError, "stale"):
                        runner.require_installed(self.env)
                finally:
                    path.write_bytes(b"original")
        self.docker.assert_not_called()

    def test_receipt_must_be_current_and_local_before_image_inspection(self):
        redirect = self.root / "redirect"
        redirect.symlink_to(runner.OWNED, target_is_directory=True)
        with mock.patch.object(runner, "OWNED", redirect), self.assertRaisesRegex(runner.SetupError, "missing"):
            runner.require_installed(self.env)
        for field, value in (("fingerprint", "0" * 64), ("version", "old")):
            with self.subTest(field=field):
                self.path.write_bytes(core.encoded({**self.receipt, field: value}))
                with self.assertRaisesRegex(runner.SetupError, "stale"):
                    runner.require_installed(self.env)
        self.path.write_bytes(core.encoded({**self.receipt, "imageId": "scanner:latest"}))
        with self.assertRaisesRegex(ValueError, "image identity"):
            runner.require_installed(self.env)
        self.path.unlink()
        with self.assertRaisesRegex(runner.SetupError, "missing"):
            runner.require_installed(self.env)
        target = self.root / "other.json"
        target.write_bytes(core.encoded(self.receipt))
        self.path.symlink_to(target)
        with self.assertRaisesRegex(runner.SetupError, "missing"):
            runner.require_installed(self.env)
        self.docker.assert_not_called()

    def test_missing_image_never_installs_or_discloses_docker_diagnostics(self):
        self.docker.side_effect = None
        self.docker.return_value = subprocess.CompletedProcess([], 1, "", "private Docker diagnostic")
        with self.assertRaisesRegex(runner.SetupError, "mcp-scanner-tools-install") as error:
            runner.require_installed(self.env)
        self.assertNotIn("private Docker diagnostic", str(error.exception))
        self.docker.assert_called_once_with(["image", "inspect", self.receipt["imageId"]], self.env)

    def test_receipt_requires_one_matching_non_root_image_and_pinned_rules(self):
        image = {"Id": self.receipt["imageId"], "Os": "linux", "Architecture": "amd64", "Config": {"User": "65532:65532"}}
        self.docker.side_effect = None
        self.docker.return_value = subprocess.CompletedProcess([], 0, json.dumps([image]))
        self.assertEqual(runner.require_installed(self.env), self.receipt)
        self.docker.assert_called_once_with(["image", "inspect", self.receipt["imageId"]], self.env)
        for images in ([], [image, image], [{**image, "Os": "windows"}], [{**image, "Architecture": "arm64"}],
                       [{**image, "Id": "sha256:" + "b" * 64}], [{**image, "Config": {"User": "0:0"}}]):
            with self.subTest(images=images):
                self.docker.return_value = subprocess.CompletedProcess([], 0, json.dumps(images))
                with self.assertRaises(ValueError):
                    runner.require_installed(self.env)
        self.docker.return_value = subprocess.CompletedProcess([], 0, json.dumps([image]))
        missing = self.receipt.copy()
        del missing["rulesSha256"]
        for receipt in (missing, {**self.receipt, "rulesSha256": "0" * 64}):
            with self.subTest(rules=receipt.get("rulesSha256")):
                self.path.write_bytes(core.encoded(receipt))
                with self.assertRaisesRegex(ValueError, "rules identity"):
                    runner.require_installed(self.env)


class RunnerFileTests(RunnerCase):
    def test_bounded_reads_reject_links_and_growth_after_stat(self):
        capture = self.root / "capture"
        capture.write_bytes(b"abcd")
        self.assertEqual(runner.read_file(capture, 4), b"abcd")
        link = self.root / "link"
        link.symlink_to(capture)
        with self.assertRaises(OSError):
            runner.read_file(link, 4)
        with self.assertRaises(ValueError):
            runner.read_file(self.root, core.INPUT_LIMIT)
        before = capture.stat()
        capture.write_bytes(b"abcde")
        with self.assertRaises(ValueError):
            runner.read_file(capture, 4)
        with mock.patch.object(os, "fstat", return_value=before), self.assertRaisesRegex(ValueError, "input exceeds"):
            runner.read_file(capture, 4)

    def test_report_limit_includes_final_newline(self):
        output = self.root / "reports" / "scan.json"
        expected = b'{"a":1,"z":2}\n'
        with mock.patch.object(core, "REPORT_LIMIT", len(expected)):
            runner.write_report(output, {"z": 2, "a": 1})
            with self.assertRaisesRegex(ValueError, "report exceeds"):
                runner.write_report(output, {"z": 2, "a": 10}, replace=True)
        self.assertEqual(output.read_bytes(), expected)
        self.assertEqual(output.stat().st_mode & 0o077, 0)

    def test_publishing_and_replacing_preserve_existing_files_and_remove_staging(self):
        output = self.root / "scan.json"
        output.write_bytes(b"original")
        old = self.root / "retained"
        os.link(output, old)
        with self.assertRaises(FileExistsError):
            runner.write_report(output, {})
        self.assertEqual(output.read_bytes(), b"original")
        runner.write_report(output, {"updated": True}, replace=True)
        self.assertEqual(output.read_bytes(), b'{"updated":true}\n')
        self.assertEqual(old.read_bytes(), b"original")
        link = self.root / "link"
        link.symlink_to(output)
        with self.assertRaisesRegex(ValueError, "redirected"):
            runner.write_report(link, {}, replace=True)
        self.assertTrue(link.is_symlink())
        self.assertEqual(output.read_bytes(), b'{"updated":true}\n')
        self.assertEqual(set(self.root.iterdir()), {output, old, link})


class ScanTests(RunnerCase):
    def setUp(self):
        super().setUp()
        fixture = base()
        self.identity = {**fixture["scanner"], "rulesSha256": fixture["rulesSha256"]}
        self.enterContext(mock.patch.object(runner, "require_installed", return_value=self.identity))
        self.execute = self.enterContext(mock.patch.object(runner, "execute"))
        self.capture = self.root / "capture.json"
        self.capture.write_bytes(core.encoded(document()))

    def scan(self, name, context=None):
        output = self.root / name
        with redirect_stdout(io.StringIO()):
            code = runner.scan(self.capture, output, "test capture", "2026-10-28T00:00:00Z", context)
        return code, json.loads(output.read_bytes())

    def test_empty_capture_skips_execution(self):
        self.capture.write_bytes(b'{"tools":[]}')
        code, result = self.scan("empty")
        self.execute.assert_not_called()
        self.assertEqual((code, result["status"], result["cleanup"]), (2, "skipped", "passed"))
        self.assertEqual((result["plannedTools"], result["completedTools"], result["results"]), (0, 0, []))

    def test_findings_remain_bound_to_exact_staged_input_and_context(self):
        content = b" " + self.capture.read_bytes() + b"\n"
        self.capture.write_bytes(content)
        context = self.root / "context.json"
        caller = b'{"origin": "synthetic"}\n'
        context.write_bytes(caller)
        reply = native()
        reply["inputSha256"] = sha256(content).hexdigest()
        reply["contextSha256"] = sha256(caller).hexdigest()
        reply["results"][0]["findings"] = [issue()]

        def execute(image, directory, env):
            self.assertEqual(image, self.identity["imageId"])
            self.assertEqual((directory / "input/capture.json").read_bytes(), content)
            self.assertEqual((directory / "input/context.json").read_bytes(), caller)
            return core.encoded(reply), 0, None, False

        self.execute.side_effect = execute
        code, result = self.scan("finding", context)
        self.execute.assert_called_once()
        self.assertFalse(self.execute.call_args.args[1].exists())
        self.assertEqual((code, result["status"], result["cleanup"]), (1, "completed", "passed"))
        self.assertEqual(result["results"], reply["results"])
        self.assertEqual(result["capture"]["inputSha256"], reply["inputSha256"])
        self.assertEqual(result["contextSha256"], reply["contextSha256"])
        self.assertEqual(result["callerContext"], {"origin": "synthetic"})

    def test_failures_cannot_claim_a_completed_scan(self):
        valid = core.encoded(native())
        report = native()
        report["results"][0]["findings"] = [issue()]
        matched = core.encoded(report)
        for name, response, error, cleanup in (
            ("clean", (valid, 0, None, False), None, "passed"),
            ("malformed", (b"{", 0, None, False), "invalid_scanner_report", "passed"),
            ("nonzero", (matched, 1, None, False), "scanner_process_failed", "passed"),
            ("cleanup", (matched, 0, None, True), "scanner_cleanup_failed", "failed"),
            ("both", (matched, 0, "scanner_timeout", True), "scanner_timeout", "failed"),
            ("exception", OSError("private diagnostic"), "scanner_process_failed", "failed"),
        ):
            with self.subTest(name=name):
                self.execute.side_effect = [response]
                code, result = self.scan(name)
                expected_code, expected_status = (2, "failed") if error else (0, "completed")
                self.assertEqual(code, expected_code)
                self.assertEqual(result["status"], expected_status)
                self.assertEqual((result.get("error"), result["cleanup"]), (error, cleanup))
                if name in {"nonzero", "cleanup", "both"}:
                    self.assertEqual(result["results"], report["results"])
                self.assertNotIn("private diagnostic", json.dumps(result))

    def test_final_report_that_only_fits_without_newline_is_replaced_by_failure(self):
        self.execute.return_value = (core.encoded(native()), 0, None, False)
        code, _ = self.scan("full")
        self.assertEqual(code, 0)
        limit = (self.root / "full").stat().st_size - 1
        with mock.patch.object(core, "REPORT_LIMIT", limit):
            code, result = self.scan("bounded")
        self.assertEqual((code, result["status"], result["cleanup"]), (2, "failed", "passed"))
        self.assertEqual((result["reportError"], result["error"]), ("scanner_report_limit", "scanner_report_limit"))
        self.assertEqual((result["completedTools"], result["results"]), (1, []))
        self.assertLessEqual((self.root / "bounded").stat().st_size, limit)
