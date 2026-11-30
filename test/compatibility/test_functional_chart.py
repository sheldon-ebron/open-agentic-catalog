"""Calibrate the release selector comparison against real offline Helm renders."""

import os
from pathlib import Path
import tempfile
import unittest

from check import compare_charts


DEPLOYMENT = """apiVersion: apps/v1
kind: Deployment
metadata:
  name: {{ .Values.fullnameOverride | default .Release.Name }}-ROLE
  labels: {app.kubernetes.io/component: ROLE}
spec:
  replicas: 1
  selector:
    matchLabels:
      app: ROLE
  template:
    metadata:
      labels:
        app: ROLE
    spec:
      containers: [{name: app, image: fixture:local}]
"""


class ChartComparisonTests(unittest.TestCase):
    def test_compatible_and_incompatible_renders(self):
        with tempfile.TemporaryDirectory() as directory:
            old, new = (Path(directory) / name for name in ("release", "candidate"))
            for chart in (old, new):
                (chart / "templates").mkdir(parents=True)
                (chart / "Chart.yaml").write_text("apiVersion: v2\nname: fixture\nversion: 1.0.0\n")
                for role in ("api", "worker"):
                    (chart / f"templates/{role}.yaml").write_text(DEPLOYMENT.replace("ROLE", role))
            worker = new / "templates/worker.yaml"
            original = worker.read_text()

            def compare():
                compare_charts(old, new, os.environ.get("HELM", "helm"), os.environ["HELM_KUBE_VERSION"])

            worker.write_text(original.replace("replicas: 1", "replicas: 3"))
            compare()
            worker.write_text(original.replace("app: worker", 'app: worker\n      added: "yes"', 1)
                              .replace("        app: worker", '        app: worker\n        added: "yes"'))
            with self.assertRaisesRegex(ValueError, "ordinary render .*worker name or selector"):
                compare()
            worker.write_text(original.replace("-worker\n", '-worker{{ if and (not .Release.IsUpgrade) (not .Values.fullnameOverride) }}-other{{ end }}\n', 1))
            with self.assertRaisesRegex(ValueError, r"ordinary render \(default naming\).*qualification-worker-other"):
                compare()
            worker.write_text(original.replace("-worker\n", '-worker{{ if and .Release.IsUpgrade .Values.fullnameOverride }}-other{{ end }}\n', 1))
            with self.assertRaisesRegex(ValueError, r"upgrade render \(compat-catalog naming\).*compat-catalog-worker-other"):
                compare()


if __name__ == "__main__":
    unittest.main()
