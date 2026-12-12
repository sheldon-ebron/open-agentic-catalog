"""Verify the offline worker's identity without Docker or scanner dependencies."""

from contextlib import redirect_stderr, redirect_stdout
from functools import partial
from hashlib import sha256
import importlib.util
import io
import json
from pathlib import Path
import sys
from tempfile import TemporaryDirectory
from types import SimpleNamespace
import unittest
from unittest.mock import patch

from fixtures import core, runner


spec = importlib.util.spec_from_file_location("scanner_worker", runner.EXAMPLE / "worker.py")
worker = importlib.util.module_from_spec(spec)
with patch.dict(sys.modules, {"catalog_mcp_scan": core}):
    spec.loader.exec_module(worker)


class WorkerIdentityTests(unittest.TestCase):
    def setUp(self):
        temporary = TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.rules = Path(temporary.name).resolve()

    def test_digest_binds_sorted_names_and_exact_bytes_of_both_rule_types(self):
        last, first = self.rules / "z.yara", self.rules / "a_λ.yar"
        last.write_bytes(b"second\r\n")
        first.write_bytes(b"first\n")
        manifest = [{"name": "a_λ.yar", "sha256": sha256(b"first\n").hexdigest()},
                    {"name": "z.yara", "sha256": sha256(b"second\r\n").hexdigest()}]
        expected = sha256(json.dumps(manifest, sort_keys=True, ensure_ascii=True, separators=(",", ":")).encode("ascii")).hexdigest()
        # A filesystem may already enumerate these files in name order.
        reverse = SimpleNamespace(iterdir=lambda: iter((last, first)))
        self.assertEqual(worker.rules_digest(reverse), expected)
        (self.rules / "old.yar.bak").write_bytes(b"ignore")
        self.assertEqual(worker.rules_digest(self.rules), expected)
        last.write_bytes(b"second\n")
        self.assertNotEqual(worker.rules_digest(self.rules), expected)
        last.write_bytes(b"second\r\n")
        first.rename(self.rules / "b.yar")
        self.assertNotEqual(worker.rules_digest(self.rules), expected)

    def test_digest_rejects_missing_rules_and_non_regular_entries(self):
        (self.rules / "README").write_bytes(b"unrelated")
        with self.assertRaisesRegex(ValueError, "missing YARA rules"):
            worker.rules_digest(self.rules)
        valid = self.rules / "valid.yar"
        valid.write_bytes(b"rule")
        link = self.rules / "alias.yara"
        link.symlink_to(valid)
        with self.assertRaisesRegex(ValueError, "invalid rules file"):
            worker.rules_digest(self.rules)
        link.unlink()
        (self.rules / "directory.yar").mkdir()
        with self.assertRaisesRegex(ValueError, "invalid rules file"):
            worker.rules_digest(self.rules)

    def test_identity_normalizes_distribution_names_and_binds_rules(self):
        (self.rules / "test.yar").write_bytes(b"test rule")
        digest = worker.rules_digest(self.rules)
        packages = [
            SimpleNamespace(version="1.2", metadata={"Name": "Cisco_AI.MCP--Scanner", "License-Expression": "MIT", "License": "legacy"}),
            SimpleNamespace(version="2.3", metadata={"Name": "Yara_Python", "License": "BSD"}),
            SimpleNamespace(version="3.4", metadata={"Name": "Other"}),
        ]
        local_digest = partial(worker.rules_digest, self.rules)
        with patch.object(worker, "metadata") as metadata, patch.object(worker, "rules_digest", local_digest):
            metadata.distributions.return_value = packages
            metadata.version.return_value = "1.2"
            observed = worker.identity()
            metadata.version.assert_called_once_with("cisco-ai-mcp-scanner")
        self.assertEqual(observed, {"version": "1.2", "rulesSha256": digest, "packages": {
            "cisco-ai-mcp-scanner": {"version": "1.2", "license": "MIT"},
            "yara-python": {"version": "2.3", "license": "BSD"},
            "other": {"version": "3.4", "license": "unspecified"},
        }})

    def identity_output(self):
        errors = io.StringIO()
        with io.TextIOWrapper(io.BytesIO(), encoding="utf-8", write_through=True) as output, \
                redirect_stdout(output), redirect_stderr(errors), patch.object(sys, "argv", ["worker.py", "--identity"]):
            code = worker.main()
            return code, output.buffer.getvalue(), errors.getvalue()

    def test_identity_limit_includes_newline_and_errors_reveal_no_input(self):
        prefix, suffix = b'{"version":"', b'"}\n'
        value = "x" * ((4 << 20) - len(prefix) - len(suffix))
        diagnostic = "Offline scanner failed; inspect the supplied input and tool installation.\n"
        with patch.object(worker, "identity", return_value={"version": value}):
            self.assertEqual(self.identity_output(), (0, prefix + value.encode("ascii") + suffix, ""))
        with patch.object(worker, "identity", return_value={"version": value + "x"}):
            self.assertEqual(self.identity_output(), (2, b"", diagnostic))
        with patch.object(worker, "identity", side_effect=ValueError("private rule name")):
            self.assertEqual(self.identity_output(), (2, b"", diagnostic))
