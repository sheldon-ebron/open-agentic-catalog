"""Run one supported-release upgrade with prepared local artifacts."""

import argparse
import json
import os
import signal
from pathlib import Path
import subprocess
import sys
import tempfile

import artifacts


def verify_report(mode, report, inputs):
    if mode == "compose":
        passed = report.get("status") == "passed" and report.get("cleanup") == "passed" and report.get("phase") == "complete"
    else:
        passed = report.get("result") == "passed" and report.get("cleanupPassed") is True
    artifacts.require(passed, f"{mode} report did not confirm completion and cleanup")
    reference = report["releasedClients"]["released"]
    for phase, names in (("releasedClients", {"released"}), ("candidateClients", {"released", "candidate"})):
        artifacts.require(set(report[phase]) == names, f"{mode} omitted a client read")
        for name, result in report[phase].items():
            artifacts.require(result["cliSha256"] == inputs[name]["cliSha256"], f"{mode} reported a different CLI")
            for field in ("record", "manifestSha256", "aiCatalogSha256", "snapshotId", "etag", "aiCatalogEtag", "generation", "host", "audience", "ardProfile", "aiCatalogProfile"):
                artifacts.require(result[field] and result[field] == reference[field], f"{mode} changed retained {field}")


def campaign(command, environment):
    # The child owns its database/cluster cleanup. Give it the interrupt and
    # wait for teardown before discarding image aliases used by that deployment.
    with subprocess.Popen(command, cwd=artifacts.ROOT, env=environment, start_new_session=True) as child:
        def stop(number, _frame):
            child.send_signal(number)
        previous = {number: signal.signal(number, stop) for number in (signal.SIGINT, signal.SIGTERM)}
        try:
            status = child.wait()
        finally:
            for number, handler in previous.items():
                signal.signal(number, handler)
        if status:
            raise subprocess.CalledProcessError(status, command)


def run(mode):
    os.umask(0o077)
    base = artifacts.ROOT / "output/release-upgrade"
    base.mkdir(parents=True, exist_ok=True)
    selected = os.environ.get("RELEASE_UPGRADE_INPUTS", "")
    assets = Path(os.environ.get("RELEASE_UPGRADE_ASSETS") or base / "v0.1.2").resolve()
    helm = os.environ.get("CATALOG_HELM_BIN") or "helm"
    directory = Path(tempfile.mkdtemp(dir=base, prefix=mode + "-"))
    borrowed = bool(selected) and mode != "prepare"
    inputs = Path(selected).absolute() if borrowed else directory / "prepared/inputs.json"
    receipt = {"campaign": mode, "inputs": str(inputs), "stage": "admission" if borrowed else "preparation",
               "status": "failed", "preparedImages": "borrowed" if borrowed else "none"}
    tags = ()
    print(f"Running {mode} with {inputs}; results in {directory}", flush=True)
    try:
        if borrowed:
            inputs = inputs.resolve(strict=True)
            receipt["inputs"] = str(inputs)
            value = artifacts.verify(inputs)
        else:
            value = artifacts.prepare(assets, inputs.parent, helm)
        receipt["source"] = value["source"]
        if not borrowed:
            tags = (value["released"]["image"], value["candidate"]["image"])
            receipt["preparedImages"] = "owned"
        if mode == "prepare":
            receipt.update(stage="complete", status="passed", preparedImages="retained")
            tags = ()
            print("RELEASE_UPGRADE_INPUTS=" + str(inputs), flush=True)
            return
        # The deployment and both CLI reads consume the exact inputs admitted
        # above, even if a shared preparation file is replaced during the run.
        admitted = directory / "admitted-inputs.json"
        admitted.write_text(json.dumps(value, indent=2) + "\n")
        receipt["admittedInputsSha256"] = artifacts.digest(admitted)
        env = dict(os.environ, RELEASE_UPGRADE_INPUTS=str(admitted), RELEASE_UPGRADE_OUTPUT=str(directory / "helm.json"))
        report = directory / ("compose/report.json" if mode == "compose" else "helm.json")
        if mode == "compose":
            command = [sys.executable, "-B", "test/functional/release_upgrade.py", "--inputs", str(admitted),
                       "--output", str(directory)]
            receipt["stage"] = "deployment"
            campaign(command, env)
        else:
            receipt["stage"] = "harness-build"
            with tempfile.TemporaryDirectory(dir=directory) as stage:
                binary = Path(stage) / "minikube-upgrade"
                subprocess.run(["go", "build", "-tags=minikube", "-o", binary, "./test/minikube"],
                               check=True, cwd=artifacts.ROOT, env=env, timeout=600)
                receipt["stage"] = "deployment"
                campaign([binary, "--scenario", "release-upgrade"], env)
        receipt["stage"] = "verification"
        verify_report(mode, json.loads(report.read_text()), value)
        artifacts.require(artifacts.verify(inputs) == value, "prepared inputs changed during the upgrade")
        receipt.update(stage="complete", status="passed")
    except artifacts.ImageCleanupError:
        receipt["preparedImages"] = "cleanup-failed"
        raise
    finally:
        try:
            if tags:
                artifacts.remove_images(tags)
                receipt["preparedImages"] = "removed"
        except artifacts.ImageCleanupError:
            if receipt["status"] == "passed":
                receipt["stage"] = "cleanup"
            receipt.update(status="failed", preparedImages="cleanup-failed")
            raise
        finally:
            (directory / "verification.json").write_text(json.dumps(receipt, indent=2) + "\n")
    print(f"Verified {mode} upgrade and cleanup: {report}", flush=True)


if __name__ == "__main__":
    def terminate(signum, _frame):
        raise InterruptedError(f"release upgrade interrupted by signal {signum}")

    # During a deployment campaign forwards signals to the direct fixture owner.
    # Preparation and verification own their image tags in this process.
    signal.signal(signal.SIGTERM, terminate)
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("mode", choices=("prepare", "compose", "helm"))
    run(parser.parse_args().mode)
