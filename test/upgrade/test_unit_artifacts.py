"""Recheck the shipped and candidate artifacts before an upgrade can borrow them."""

import hashlib
import io
import json
import os
from pathlib import Path
import subprocess
import tarfile
import tempfile
import unittest
from unittest.mock import patch

import artifacts
import run


def sha256(data):
    return hashlib.sha256(data).hexdigest()


def archive(path, name, data):
    member = tarfile.TarInfo(name)
    member.size = len(data)
    with tarfile.open(path, "w:gz") as bundle:
        bundle.addfile(member, io.BytesIO(data))


class UpgradeAdmission(unittest.TestCase):
    def setUp(self):
        self.root = Path(self.enterContext(tempfile.TemporaryDirectory())).resolve()
        self.inputs = self.root / "inputs.json"
        self.enterContext(patch.object(artifacts, "ROOT", self.root))
        self.enterContext(patch.object(subprocess, "Popen", side_effect=AssertionError("unexpected process")))
        self.enterContext(patch.object(artifacts.candidate, "native_platform", return_value="linux/amd64"))
        self.commands = {}
        self.enterContext(patch.object(subprocess, "check_output", side_effect=self.command))
        source = {"commit": "b" * 40, "sourceSha256": sha256(b"source")}
        self.enterContext(patch.object(artifacts.admission, "source_identity", return_value=source))

        old = {"version": "0.1.2", "commit": "a" * 40, "sourceState": "clean"}
        new = {"version": "0.1.2-dev+gbbbbbbbbbbbb", "commit": source["commit"], "sourceState": "modified"}
        self.enterContext(patch.object(artifacts.check, "release_commit", return_value=old["commit"]))
        self.enterContext(patch.object(artifacts.versioning, "metadata", return_value=new))
        tagged = {(self.root, "show", old["commit"] + ":api/openapi/control-v1.yaml"): b"old contract"}
        self.enterContext(patch.object(artifacts.check, "git", side_effect=lambda *args: tagged[args]))
        spec = self.root / "api/openapi/control-v1.yaml"
        spec.parent.mkdir(parents=True)
        spec.write_bytes(b"new contract")

        released = self.phase("released", old, b"old contract")
        candidate = self.phase("candidate", new, b"new contract")
        released.update(indexDigest="sha256:" + sha256(b"index"), platformDigest="sha256:" + sha256(b"platform"))
        assets = self.root / "released"
        cli = assets / "catalogctl-0.1.2-linux-amd64.tar.gz"
        archive(cli, "catalogctl", Path(released["cli"]).read_bytes())
        files = {"cli/" + cli.name: sha256(cli.read_bytes()),
                 "charts/open-agentic-catalog-0.1.2.tgz": released["chartSha256"]}
        manifest = {"build": old, "files": files, "images": {"backend-amd64": released["imageId"]},
                    "indexDigests": {"backend": released["indexDigest"]},
                    "platformDigests": {"backend-amd64": released["platformDigest"]}}
        inventory = assets / "release.json"
        inventory.write_text(json.dumps(manifest))
        sums = assets / "SHA256SUMS"
        sums.write_text("".join(f"{digest}  {Path(key).name}\n" for key, digest in files.items()))
        self.enterContext(patch.object(artifacts, "RELEASE_MANIFEST", sha256(inventory.read_bytes())))
        self.enterContext(patch.object(artifacts, "RELEASE_SUMS", sha256(sums.read_bytes())))
        inspection = {"imageId": candidate["imageId"], "binaries": {"catalogctl": {"sha256": candidate["cliSha256"]}}}
        (self.root / "candidate/inspection.json").write_text(json.dumps(inspection))
        self.value = {"platform": "linux/amd64", "source": source, "releaseAssets": str(assets),
                      "released": released, "candidate": candidate}
        self.inputs.write_text(json.dumps(self.value))
        self.assertEqual(artifacts.verify(self.inputs), self.value)

    def phase(self, phase, build, contract):
        directory = self.root / phase
        directory.mkdir()
        cli = directory / "catalogctl"
        cli.write_bytes((phase + " executable").encode())
        chart = directory / "open-agentic-catalog-0.1.2.tgz"
        archive(chart, "open-agentic-catalog/Chart.yaml",
                f"apiVersion: v2\nname: open-agentic-catalog\nversion: 0.1.2\nappVersion: {build['version']}\n".encode())
        tag = "upgrade:" + phase
        identifier = "sha256:" + sha256(tag.encode())
        labels = {"org.opencontainers.image.title": "Open Agentic Catalog", "org.opencontainers.image.version": build["version"],
                  "org.opencontainers.image.revision": build["commit"], "io.open-agentic-catalog.source-state": build["sourceState"]}
        self.commands["docker", "image", "inspect", tag] = [
            {"Id": identifier, "Os": "linux", "Architecture": "amd64", "Config": {"Labels": labels}}]
        self.commands[str(cli), "version"] = build
        return {**build, "image": tag, "imageId": identifier, "cli": str(cli), "cliSha256": sha256(cli.read_bytes()),
                "chart": str(chart), "chartSha256": sha256(chart.read_bytes()), "openapiSha256": sha256(contract)}

    def command(self, args, **kwargs):
        return json.dumps(self.commands[tuple(args)]).encode()

    def reject(self, reason, **changes):
        self.inputs.write_text(json.dumps({**self.value, **changes}))
        with self.assertRaisesRegex(ValueError, reason):
            artifacts.verify(self.inputs)

    def test_platform_and_checkout_must_match_preparation(self):
        self.reject("native platform mismatch", platform="linux/arm64")
        self.reject("checkout differs from the prepared candidate", source={**self.value["source"], "sourceSha256": sha256(b"changed")})

    def test_release_digests_must_match_the_published_inventory(self):
        for field in ("indexDigest", "platformDigest", "chartSha256"):
            with self.subTest(field=field):
                wrong = ("sha256:" if field != "chartSha256" else "") + sha256(b"changed")
                self.reject("released image or chart mismatch", released={**self.value["released"], field: wrong})

    def test_released_and_candidate_identities_are_not_interchangeable(self):
        old, new = self.value["released"], self.value["candidate"]
        for phase, item, other in (("released", old, new), ("candidate", new, old)):
            image_error = "released image or chart mismatch" if phase == "released" else "candidate inspection mismatch"
            for field, reason in (
                ("imageId", image_error),
                ("cliSha256", "released CLI mismatch" if phase == "released" else image_error),
                ("openapiSha256", "served contract expectation differs"),
                ("commit", f"{phase} build identity mismatch"),
                ("cli", f"{phase} CLI or chart changed"),
                ("chart", f"{phase} CLI or chart changed"),
            ):
                with self.subTest(phase=phase, field=field):
                    self.reject(reason, **{phase: {**item, field: other[field]}})

    def test_runtime_image_and_cli_must_still_match_each_build(self):
        for phase in ("released", "candidate"):
            item = self.value[phase]
            image, = self.commands["docker", "image", "inspect", item["image"]]
            cli = (item["cli"], "version")
            with self.subTest(phase=phase, field="image"), patch.dict(image, Id="sha256:" + sha256(b"retagged")):
                with self.assertRaisesRegex(ValueError, "image/platform mismatch"):
                    artifacts.verify(self.inputs)
            with self.subTest(phase=phase, field="label"), patch.dict(image["Config"]["Labels"], {"org.opencontainers.image.revision": "c" * 40}):
                with self.assertRaisesRegex(ValueError, "build labels mismatch"):
                    artifacts.verify(self.inputs)
            with self.subTest(phase=phase, field="CLI"), patch.dict(self.commands, {cli: {**self.commands[cli], "version": "other"}}):
                with self.assertRaisesRegex(ValueError, "CLI build mismatch"):
                    artifacts.verify(self.inputs)

    def test_changed_borrowed_chart_stops_both_drills_before_deployment(self):
        Path(self.value["candidate"]["chart"]).write_bytes(b"changed after preparation")
        inputs = {"RELEASE_UPGRADE_INPUTS": str(self.inputs), "RELEASE_UPGRADE_ASSETS": self.value["releaseAssets"]}
        for mode in ("compose", "helm"):
            with self.subTest(mode=mode), patch.dict(os.environ, inputs), \
                    patch.object(run.os, "umask"), patch.object(run, "campaign", side_effect=AssertionError("unexpected deployment")) as launch, \
                    patch.object(artifacts, "remove_images") as remove:
                with self.assertRaisesRegex(ValueError, "candidate CLI or chart changed"):
                    run.run(mode)
                launch.assert_not_called()
                remove.assert_not_called()
                receipt, = (self.root / "output/release-upgrade").glob(f"{mode}-*/verification.json")
                self.assertEqual(json.loads(receipt.read_bytes()), {
                    "campaign": mode, "inputs": str(self.inputs), "stage": "admission", "status": "failed", "preparedImages": "borrowed"})
                self.assertFalse(receipt.with_name("admitted-inputs.json").exists())
