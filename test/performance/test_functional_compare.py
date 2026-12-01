"""Invoke the report-only Make target with explicit files and no running fixture."""
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest

import runner
from test_unit_compare import repeat, trial


class PackagedComparisonCommand(unittest.TestCase):
    def test_explicit_reports_and_refusals(self):
        with tempfile.TemporaryDirectory() as temp:
            directory = Path(temp)
            baseline = directory / "report A.json"
            candidate = directory / "report B.json"
            first = trial()
            baseline.write_text(json.dumps(first))
            candidate.write_text(json.dumps(repeat(first)))
            environment = dict(os.environ, DOCKER_HOST="unix:///absent-catalog-performance-test.sock")
            # An isolated target must ignore the caller's application environment file.
            env_file = directory / "unused.env"
            env_file.write_text("$(error unexpected-application-environment)\n")
            args = ["make", "--no-print-directory", "-s", "perf-compare", "CATALOG_ENV_FILE="+str(env_file),
                    "PERF_BASELINE="+str(baseline), "PERF_CANDIDATE="+str(candidate)]
            def invoke(extra=()):
                return subprocess.run(args + list(extra), cwd=runner.ROOT, env=environment, capture_output=True, timeout=15, check=False)
            success = invoke()
            self.assertEqual(0, success.returncode, success.stderr)
            self.assertEqual(3, json.loads(success.stdout)["candidate"]["phases"]["smoke"]["requests"])
            self.assertIn(b"must run alone", invoke(["help"]).stderr)
            inconsistent = repeat(first)
            inconsistent["workload"]["measured"]["latencySecondsTotal"] = 0
            candidate.write_text(json.dumps(inconsistent))
            refused = invoke()
            self.assertNotEqual(0, refused.returncode)
            self.assertFalse(refused.stdout)
            self.assertIn(b"inconsistent-workload-latency", refused.stderr)
            for raw in (b'{"version":1,"version":1}', b"x"*(runner.local.safety.MAX_DOCUMENT+1), b"[]"):
                candidate.write_bytes(raw)
                refused = invoke()
                self.assertNotEqual(0, refused.returncode)
                self.assertFalse(refused.stdout)
                self.assertNotIn(b"Traceback", refused.stderr)
            candidate.unlink()
            self.assertNotEqual(0, invoke().returncode)
