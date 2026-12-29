"""Data syntax and inventory policy operate on values, without external tools."""

from contextlib import redirect_stderr, redirect_stdout
from io import StringIO
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import data_checks


class DataSyntaxTests(unittest.TestCase):
    def test_json_valid_values_and_exact_number_tokens(self):
        for raw in (b'null', b'[]', b'1e999999', b'1.2345678901234567890',
                    b'9' * 5000, '{"é": [true, false, -1, {"a": 1}], "b": {"a": 2}}'.encode()):
            with self.subTest(raw=raw[:40]):
                data_checks.validate_json(raw)

    def test_json_rejects_malformed_ambiguous_and_non_utf8_input(self):
        for raw in (b'', b'{} {}', b'{"a":1,"a":2}', b'{"a":1,"\\u0061":2}',
                    b'[{"nested": {"a":1,"a":2}}]', b'NaN', b'Infinity', b'-Infinity',
                    b'{"x":NaN}', b'01', b'1.', b'1e', b'{"a":}', b'{/*comment*/}',
                    b'[1,]', b'"\xff"', '{}'.encode('utf-16'), b'\xef\xbb\xbf{}'):
            with self.subTest(raw=raw), self.assertRaises(ValueError):
                data_checks.validate_json(raw)

    def test_check_json_names_all_invalid_files_without_disclosing_keys_or_document_bytes(self):
        failures = {
            Path("duplicate.json"): b'{"private-key":1,"private-key":2}',
            Path("malformed.jsonld"): b'{"payload":"private-value",\n"private":}',
            Path("encoding.json"): b'{"payload":"private-bytes\xff"}',
        }
        files = [Path("valid.jsonld"), *failures]
        with tempfile.TemporaryDirectory() as directory, patch.object(data_checks, "source_files", return_value=files) as inventory:
            root = Path(directory)
            for path in files:
                (root / path).write_bytes(b'{}')
            with redirect_stdout(StringIO()) as success:
                data_checks.check_json(root)
            inventory.assert_called_once_with(root, {".json", ".jsonld"})
            self.assertIn("4 files", success.getvalue())

            for path, content in failures.items():
                (root / path).write_bytes(content)
            with redirect_stdout(StringIO()) as out, redirect_stderr(StringIO()) as err, self.assertRaises(ValueError) as failure:
                data_checks.check_json(root)
            message = str(failure.exception)
            self.assertIn("'duplicate.json': duplicate JSON object key", message)
            self.assertRegex(message, r"'malformed\.jsonld': .* at line 2, column 11")
            self.assertIn("'encoding.json': invalid UTF-8", message)
            self.assertNotIn("valid.jsonld", message)
            self.assertNotIn("private", message)
            self.assertNotIn("0xff", message)
            self.assertEqual(out.getvalue() + err.getvalue(), "")

    def test_yaml_owners_are_narrow(self):
        for name in ('deployments/helm/open-agentic-catalog/templates/service.yaml',
                     'deployments/helm/open-agentic-catalog-monitoring/templates/configmap.yaml',
                     'api/openapi/control-v1.yaml'):
            self.assertIsNone(data_checks.yaml_scope(name))
        for name in ('schemas/upstream/profile/spec.yaml',
                     'test/interoperability/mcp-registry-gallery/upstream/v0.1-f52dc85/openapi.yaml'):
            self.assertEqual(data_checks.yaml_scope(name), 'upstream')
        for name in ('.yamllint.yml', 'test/clientcompat/generate.yaml',
                     'test/interoperability/mcp-registry-gallery/cases.yaml',
                     'deployments/helm/open-agentic-catalog/ci/semantic-values.yaml',
                     'test/templates/real.yaml'):
            self.assertEqual(data_checks.yaml_scope(name), 'maintained')


if __name__ == '__main__':
    unittest.main()
