"""Check migration evidence and failure reporting without a running deployment."""
from contextlib import redirect_stdout
from io import StringIO
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import Mock, patch

from release_upgrade import Upgrade, check_apply, main
from release_upgrade_data import enqueue_held_sync


class UpgradeOwnerTests(unittest.TestCase):
    def test_owner_evidence(self):
        target = [{"version": 56, "name": "000056_example.sql", "checksum": "a" * 64, "applied": True}]

        def role(name, **changes):
            return {"runtimeRole": name, "databaseRole": "catalog_" + name, "schema": "public",
                    "manifestVersion": 1, "compliant": True} | changes

        good = [role("worker"), role("api")]
        self.assertEqual(check_apply({"applied": target, "runtimePrivileges": good}, target),
                         {"applied": [56], "runtimePrivileges": good})
        for changes, roles in (([], good), (target, good[:1]), (target, [role("api"), role("api")]),
                               (target, [role("worker", compliant=False), role("api")]),
                               (target, [role("worker"), role("api", databaseRole="catalog_worker")]),
                               (target, [role("worker"), role("api", differences=["excess column privilege"])])):
            with self.subTest(applied=changes, roles=roles), self.assertRaises(AssertionError):
                check_apply({"applied": changes, "runtimePrivileges": roles}, target)


class UpgradeFailureTests(unittest.TestCase):
    def test_follow_the_job_accepted_by_the_released_api(self):
        source = {"id": "source", "revision": 2, "tenantId": "own-tenant"}
        receipt = {"job": {"id": "accepted"}, "existing": False}
        status = {"id": "accepted", "tenantId": "own-tenant", "kind": "source.sync", "state": "queued", "attempt": 0}
        api = Mock()
        api.request.side_effect = [(receipt, {}), (status, {})]
        self.assertEqual(enqueue_held_sync(api, source, "previous", "holding"), "accepted")
        self.assertEqual(api.request.call_args.args, ("GET", "/api/v1/jobs/accepted"))
        for changes in ({"id": "unrelated"}, {"tenantId": "foreign"}, {"state": "running"}, {"attempt": 1}):
            api.request.side_effect = [(receipt, {}), ({**status, **changes}, {})]
            with self.subTest(changes=changes), self.assertRaises(AssertionError):
                enqueue_held_sync(api, source, "previous", "holding")

    def test_failed_setup_still_records_cleanup(self):
        with tempfile.TemporaryDirectory() as tmp, patch("sys.argv", [
                "release_upgrade", "--output", tmp, "--inputs", str(Path(tmp) / "missing")]), redirect_stdout(StringIO()):
            with self.assertRaises(FileNotFoundError):
                main()
            directory = Path(tmp) / "compose"
            report, = directory.iterdir()
            self.assertEqual(json.loads(report.read_text()), {"status": "failed", "phase": "prepare", "cleanup": "passed"})

    def test_cleanup_failure_keeps_first_failing_phase(self):
        for failed, phase in ((False, "cleanup"), (True, "candidate owner apply")):
            with self.subTest(failed=failed), tempfile.TemporaryDirectory() as tmp:
                with patch("sys.argv", ["release_upgrade", "--output", tmp, "--inputs", tmp]), \
                     patch("release_upgrade.Upgrade", autospec=Upgrade) as constructor, redirect_stdout(StringIO()):
                    drill = constructor.return_value
                    drill.report = {"status": "failed", "phase": "candidate owner apply", "cleanup": "pending"}
                    drill.execute.side_effect = ValueError("owner refused") if failed else None
                    drill.cleanup.side_effect = RuntimeError("container remains")
                    with self.assertRaisesRegex(RuntimeError, "container remains"):
                        main()
                    drill.cleanup.assert_called_once_with()
                result = json.loads((Path(tmp) / "compose/report.json").read_text())
                self.assertEqual(result, {"status": "failed", "phase": phase, "cleanup": "failed"})
