"""Static contract controls for the proposed anonymous MCP Registry gallery."""

import hashlib
import json
from pathlib import Path
import unittest

from jsonschema import Draft202012Validator, FormatChecker
from referencing import Registry, Resource
import yaml

HERE = Path(__file__).resolve().parent
ROOT = HERE.parents[1]
FIXTURES = HERE / "mcp-registry-gallery"
PROFILE = FIXTURES / "upstream/v0.1-f52dc85"
NATIVE_SCHEMA = ROOT / "schemas/upstream/mcp/mcp-registry-server-1.8.1-f52dc85/server.schema.json"
LIST = "/v0.1/servers"
DETAIL = LIST + "/{serverName}/versions/{version}"


def read_json(path):
    return json.loads(path.read_bytes())


class RegistryGalleryFixtures(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.openapi = yaml.safe_load((PROFILE / "openapi.yaml").read_bytes())
        cls.definitions = read_json(FIXTURES / "definitions.json")
        cls.detail = read_json(FIXTURES / "expected-detail.json")
        cls.pages = read_json(FIXTURES / "expected-list.json")
        cls.formats = FormatChecker()
        cls.native = Draft202012Validator(read_json(NATIVE_SCHEMA), format_checker=cls.formats)
        cls.http_schema = {
            "$schema": cls.openapi["jsonSchemaDialect"],
            "$id": cls.openapi["$id"],
            "components": cls.openapi["components"],
        }
        cls.registry = Registry().with_resource(cls.http_schema["$id"], Resource.from_contents(cls.http_schema))

    def http_validator(self, path, status, expected_schema):
        operation = self.openapi["paths"][path]["get"]
        schema = operation["responses"][status]["content"]["application/json"]["schema"]
        self.assertEqual(schema, expected_schema)
        # Resolve components without a network retrieval handler.
        return Draft202012Validator(
            {**self.http_schema, **schema}, registry=self.registry, format_checker=self.formats,
        )

    def test_pin_checksums_cover_the_contract_and_license(self):
        lines = (PROFILE / "SHA256SUMS").read_text(encoding="ascii").splitlines()
        checksums = dict(line.split("  ", 1)[::-1] for line in lines)
        self.assertEqual(len(lines), 2)
        self.assertEqual(set(checksums), {"LICENSE", "openapi.yaml"})
        for name, digest in checksums.items():
            with self.subTest(name=name):
                self.assertEqual(hashlib.sha256((PROFILE / name).read_bytes()).hexdigest(), digest)
        self.assertEqual(self.openapi["info"]["version"], "2025-12-01")

    def test_distributions_are_schema_valid_and_have_no_live_targets(self):
        detail = self.http_validator(DETAIL, "200", {"$ref": "#/components/schemas/ServerResponse"})
        for label, server in self.definitions.items():
            with self.subTest(label=label):
                self.native.validate(server)
                detail.validate({"server": server, "_meta": {}})
                self.assertEqual(len(server["remotes"]), 1)
                self.assertEqual(server["remotes"][0]["type"], "streamable-http")
                self.assertTrue(server["remotes"][0]["url"].startswith("https://runtime.example.invalid/"))
                self.assertTrue({"icons", "packages", "repository", "websiteUrl"}.isdisjoint(server))

    def test_versions_and_disclosure_controls_have_distinct_inputs(self):
        eligible, withdrawn, conflict, rebind = (self.definitions[key] for key in ("eligible", "withdrawn", "conflict", "rebind"))
        self.assertEqual((eligible["name"], eligible["version"]), ("com.example/docs-index", "2.4.0+build.7"))
        self.assertEqual((withdrawn["name"], withdrawn["version"]), (eligible["name"], "1.9.0"))
        self.assertEqual(conflict["name"], eligible["name"])
        self.assertNotEqual(conflict["version"], eligible["version"])
        self.assertEqual((rebind["name"], rebind["version"]), (withdrawn["name"], withdrawn["version"]))
        self.assertNotEqual(rebind, withdrawn)
        self.assertEqual(self.definitions["reserved"]["version"], "latest")
        self.assertEqual(self.definitions["undisclosed"]["name"], "com.example/docs-private")
        self.assertEqual(self.definitions["nonmatch"]["name"], "com.example/weather")

    def test_list_and_detail_examples_preserve_exact_membership_and_page_counts(self):
        detail = self.http_validator(DETAIL, "200", {"$ref": "#/components/schemas/ServerResponse"})
        detail.validate(self.detail)
        self.assertEqual(self.detail, {"server": self.definitions["eligible"], "_meta": {}})

        listing = self.http_validator(LIST, "200", {"$ref": "#/components/schemas/ServerList"})
        self.assertEqual(set(self.pages), {"first", "terminal", "empty"})
        for page in self.pages.values():
            listing.validate(page)
        self.assertEqual(self.pages["first"], {
            "servers": [self.detail], "metadata": {"count": 1, "nextCursor": "opaque-token-placeholder"},
        })
        self.assertEqual(self.pages["terminal"], {
            "servers": [{"server": self.definitions["secondMatch"], "_meta": {}}], "metadata": {"count": 1},
        })
        self.assertEqual(self.pages["empty"], {"servers": [], "metadata": {"count": 0}})

    def test_schema_checks_reject_malformed_examples(self):
        detail = self.http_validator(DETAIL, "200", {"$ref": "#/components/schemas/ServerResponse"})
        listing = self.http_validator(LIST, "200", {"$ref": "#/components/schemas/ServerList"})
        self.assertFalse(detail.is_valid({"server": {**self.detail["server"], "version": 7}, "_meta": {}}))
        self.assertFalse(listing.is_valid({"servers": [self.detail], "metadata": {"count": "1"}}))
        self.assertFalse(listing.is_valid({"servers": [self.detail], "metadata": {"count": 1, "nextCursor": None}}))


if __name__ == "__main__":
    unittest.main()
