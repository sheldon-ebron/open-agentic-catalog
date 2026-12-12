"""Dependency selection and lock identities without package managers or registries."""

import io
import json
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import patch

ROOT = Path(__file__).resolve().parents[2]
with patch.object(sys, "path", [str(ROOT / "scripts"), *sys.path]):
    import update_modules
    import update_npm
    import update_python


class PythonPins(unittest.TestCase):
    def test_project_edits_only_exact_dependencies_and_group_pins(self):
        manifest = """[project]
dependencies = ["client[http]==1.2.0", "public>=2,<3"]  # public API
[dependency-groups]
dev = ['lint==2.0', {include-group = "tests"}]
tests = ["runner~=3.0"]
[tool.uv]
constraint-dependencies = ["leaf==1.2.0"]
"""
        pins = update_python.project_pins(manifest)
        replacements = {"client[http]==1.2.0": "client[http]==1.3.0", "lint==2.0": "lint==2.1"}
        self.assertCountEqual(pins, replacements)
        updated = update_python.update_pins(manifest, pins, lambda m: replacements[m[0]], project=True)
        expected = manifest.replace("client[http]==1.2.0", "client[http]==1.3.0").replace("lint==2.0", "lint==2.1")
        self.assertEqual(updated, expected)

    def test_repeated_toml_pin_requires_review(self):
        manifest = """[project]
dependencies = ["client==1.2.0"]
[tool.uv]
constraint-dependencies = ['client==1.2.0']
"""
        pins = update_python.project_pins(manifest)
        self.assertEqual(pins, ["client==1.2.0"])
        with self.assertRaisesRegex(update_python.Held, "also fixed elsewhere in the manifest"):
            update_python.update_pins(manifest, pins, lambda _: "client==1.3.0", project=True)

    def test_requirements_edits_preserve_comments_ranges_and_longer_versions(self):
        text = "# client==1.2\nclient==1.2  # retain comment\nclient==1.20\nclient>=1.2\n"
        updated = update_python.update_pins(text, ["client==1.2"], lambda _: "client==1.3", project=False)
        self.assertEqual(updated, "# client==1.2\nclient==1.3  # retain comment\nclient==1.20\nclient>=1.2\n")

    def test_changed_environment_specific_versions_require_review(self):
        registry = {"registry": "https://pypi.org/simple"}
        split = update_python.package_versions({"package": [
            {"name": "Client.Core", "version": "1.9", "source": registry},
            {"name": "client_core", "version": "1.10", "source": registry},
            {"name": "local", "version": "0.1", "source": {"editable": "."}},
        ]})
        self.assertEqual(split, {"client-core": {"1.9", "1.10"}})
        update_python.guard_downgrades(split, {"client-core": {"1.9", "1.10"}})
        single = {"client-core": {"1.10"}}
        for before, after in ((split, single), (single, split)):
            reason = "client-core has different versions by environment"
            with self.subTest(before=before), self.assertRaisesRegex(update_python.Held, reason):
                update_python.guard_downgrades(before, after)

    def test_numeric_comparison_and_manual_prerelease_review(self):
        previous, candidate = {"client": {"1.9.9"}}, {"client": {"1.10.0"}}
        update_python.guard_downgrades(previous, candidate)
        with self.assertRaisesRegex(update_python.Held, "would downgrade"):
            update_python.guard_downgrades(candidate, previous)
        with self.assertRaisesRegex(update_python.Held, "manual version comparison"):
            update_python.guard_downgrades(previous, {"client": {"1.10.0rc1"}})


class LockIdentities(unittest.TestCase):
    def test_npm_keeps_nested_paths_scoped_names_and_alias_targets(self):
        direct = "node_modules/@example/tool"
        nested = "node_modules/parent/node_modules/@example/tool"
        alias = "node_modules/local-alias"
        package = {"version": "1.2.0", "resolved": "https://registry.example/tool.tgz", "integrity": "sha512-first"}
        packages = {
            "": {"name": "root"}, direct: package, alias: package | {"name": "@example/tool"},
            nested: {"version": "1.1.0", "resolved": "https://registry.example/older.tgz", "integrity": "sha512-other"},
        }
        identity = ("@example/tool", "1.2.0", "https://registry.example/tool.tgz", "sha512-first")
        self.assertEqual(update_npm.package_ids(packages), {
            direct: identity, alias: identity,
            nested: ("@example/tool", "1.1.0", "https://registry.example/older.tgz", "sha512-other"),
        })

    def test_stable_releases_exclude_prereleases_and_go_pseudo_versions(self):
        self.assertEqual(update_modules.stable("v2.10.3+incompatible"), (2, 10, 3))
        self.assertEqual(update_modules.stable("1.0.2"), (1, 0, 2))
        for version in ("v2.1", "1.0.2-rc.1", "v0.0.0-20260101000000-abcdef012345"):
            with self.subTest(version=version):
                self.assertEqual(update_modules.stable(version), ())

    def test_module_json_stream_keeps_nested_objects_and_rejects_a_truncated_tail(self):
        rows = [{"Path": "example.test/module", "Replace": {"Path": "../local"}}, {"Path": "example.test/leaf"}]
        stream = "  " + json.dumps(rows[0], indent=2) + "\n\t" + json.dumps(rows[1]) + "\n"
        self.assertEqual(list(update_modules.json_rows(stream)), rows)
        with self.assertRaises(json.JSONDecodeError):
            list(update_modules.json_rows(stream + '{"Path":'))

    def test_crate_index_uses_lowercase_paths_and_exact_package_records(self):
        for name, path in (("x", "1/x"), ("io", "2/io"), ("Log", "3/l/log"), ("Tool-kit", "to/ol/tool-kit")):
            with self.subTest(name=name):
                old = {"name": name, "vers": "1.0.0", "cksum": "a" * 64, "yanked": True}
                new = {"name": name, "vers": "1.1.0", "cksum": "b" * 64, "yanked": False}
                rows = [old, new, new | {"name": name.swapcase(), "cksum": "c" * 64}]
                stream = io.BytesIO("\n".join(map(json.dumps, rows)).encode())
                with patch.object(update_modules, "urlopen", return_value=stream) as fetch:
                    self.assertEqual(update_modules.crate_index(name), {"1.0.0": old, "1.1.0": new})
                fetch.assert_called_once()
                self.assertEqual(fetch.call_args.args[0], "https://index.crates.io/" + path)

    def test_invalid_crate_names_stop_before_lookup(self):
        with patch.object(update_modules, "urlopen") as fetch:
            for name in ("", "../local", "crate?version=1"):
                with self.subTest(name=name), self.assertRaisesRegex(ValueError, "invalid crate name"):
                    update_modules.crate_index(name)
            fetch.assert_not_called()

    def test_cargo_lock_skips_local_packages_and_holds_other_registries(self):
        lock = Path(self.enterContext(tempfile.TemporaryDirectory())) / "Cargo.lock"
        source = "registry+https://github.com/rust-lang/crates.io-index"
        text = f"""[[package]]
name = "local"
version = "0.1.0"
[[package]]
name = "leaf"
version = "1.2.0"
source = "{source}"
checksum = "{'a' * 64}"
"""
        lock.write_text(text)
        self.assertEqual(update_modules.locked_crates(lock), {("leaf", "1.2.0"): "a" * 64})
        other = text.replace(source, "registry+https://other.example/index")
        lock.write_text(other)
        with self.assertRaisesRegex(update_modules.Held, r"leaf: review the non-crates\.io source"):
            update_modules.locked_crates(lock)
        self.assertEqual(lock.read_text(), other)
