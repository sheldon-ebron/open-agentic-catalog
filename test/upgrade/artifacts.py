"""Prepare and recheck the local inputs for both shipped-release upgrade drills."""

import hashlib
import json
from pathlib import Path
import secrets
import shutil
import subprocess
import sys
import tarfile
import tempfile
from types import SimpleNamespace

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "compatibility"))
sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "ci"))
sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "packaging"))
import admission
import candidate
import check
import image
import versioning

ROOT = Path(__file__).resolve().parents[2]
PLATFORM = "linux/amd64"
REPOSITORY = "ghcr.io/open-agentic-catalog/open-agentic-catalog"
# Published asset digests of the immutable v0.1.2 release. The two inventories
# in turn bind the registry references, CLI archive and chart archive.
RELEASE_MANIFEST = "eb5ae474f0879960c7d58c827d5e41f7b011e92e22b4fcd9161fb29bad1a51c0"
RELEASE_SUMS = "4c6cb4368e067463176ba7c255dd47bd0f2145a7b1f1e210b26f5d7e1d4e0362"
SPEC = "api/openapi/control-v1.yaml"


def digest(path):
    with Path(path).open("rb") as stream:
        return hashlib.file_digest(stream, "sha256").hexdigest()


def require(condition, reason):
    if not condition:
        raise ValueError(reason)


def release_assets(assets):
    require(digest(assets / "release.json") == RELEASE_MANIFEST and digest(assets / "SHA256SUMS") == RELEASE_SUMS,
            "release.json or SHA256SUMS differs from the published v0.1.2 asset")
    manifest = json.loads((assets / "release.json").read_bytes())
    entries = (line.split("  ", 1) for line in (assets / "SHA256SUMS").read_text().splitlines())
    sums = {name: checksum for checksum, name in entries}
    archives = []
    for key in ("cli/catalogctl-0.1.2-linux-amd64.tar.gz", "charts/open-agentic-catalog-0.1.2.tgz"):
        path = assets / Path(key).name
        require(digest(path) == sums[path.name] == manifest["files"][key], f"released archive mismatch: {path.name}")
        archives.append(path)
    require(manifest["build"]["commit"] == check.release_commit(ROOT), "release manifest/tag mismatch")
    return manifest, *archives


def inspect_labels(reference, identifier, build):
    raw, = json.loads(subprocess.check_output(["docker", "image", "inspect", reference], timeout=30))
    candidate.image_identity(raw, {"product": "backend", "platform": PLATFORM, "imageId": identifier, "build": build})


def verify_cli(path, build):
    require(json.loads(subprocess.check_output([path, "version"], timeout=8)) == build, "CLI build mismatch")


class ImageCleanupError(RuntimeError):
    """The engine could not confirm removal of an invocation's private tags."""


def remove_images(tags):
    failures = []
    for tag in tags:
        # A failed build may never have created its tag. An engine error is
        # different from a successful listing with no match.
        try:
            present = subprocess.check_output(["docker", "image", "ls", "--quiet", "--filter", "reference=" + tag], timeout=30)
            if present.strip():
                subprocess.run(["docker", "image", "rm", tag], check=True, timeout=30)
        except (OSError, subprocess.SubprocessError) as exc:
            failures.append(f"{tag}: {exc}")
    if failures:
        raise ImageCleanupError("\n".join(failures))


def prepare(assets, directory, helm):
    require(candidate.native_platform() == PLATFORM, "upgrade fixtures require native Linux AMD64")
    manifest, archive, chart = release_assets(assets)
    released = manifest["build"]
    identifier = manifest["images"]["backend-amd64"]
    for checksum in (manifest["indexDigests"]["backend"], manifest["platformDigests"]["backend-amd64"]):
        inspect_labels(f"{REPOSITORY}@{checksum}", identifier, released)
    source = admission.source_identity(ROOT)
    build = versioning.metadata(ROOT)
    directory.mkdir(mode=0o700, parents=True, exist_ok=False)
    prefix = "oac-upgrade-" + secrets.token_hex(7)
    old_tag, new_tag = prefix + ":released", prefix + ":candidate"
    try:
        old = directory / "released"
        new = directory / "candidate"
        old.mkdir()
        new.mkdir()
        with tarfile.open(archive, mode="r:gz") as tar:
            member = tar.getmember("catalogctl")
            require(member.isfile() and 0 < member.size <= 128 << 20, "invalid release CLI archive member")
            with tar.extractfile(member) as reader, (old / "catalogctl").open("xb") as writer:
                shutil.copyfileobj(reader, writer)
        (old / "catalogctl").chmod(0o500)
        verify_cli(old / "catalogctl", released)
        subprocess.run(["docker", "image", "tag", identifier, old_tag], check=True, timeout=20)
        subprocess.run(["make", "--no-print-directory", "container-build", f"IMAGE={new_tag}",
                        "CONTAINER_PLATFORM=" + PLATFORM, "CONTAINER_ENGINE=docker", "CATALOG_ENV_FILE=/dev/null"],
                       check=True, cwd=ROOT, timeout=1200)
        options = SimpleNamespace(action="inspect", profile="backend", engine="docker", go="go", image=new_tag,
                                  platform=PLATFORM, version=build["version"], commit=build["commit"],
                                  source_state=build["sourceState"])
        with tempfile.TemporaryDirectory(dir=new) as stage:
            inspected = image.inspect(options, Path(stage))
            shutil.copy2(Path(stage) / "catalogctl", new / "catalogctl")
        new_cli_sha = inspected["binaries"]["catalogctl"]["sha256"]
        require(digest(new / "catalogctl") == new_cli_sha, "candidate CLI differs from inspected executable")
        verify_cli(new / "catalogctl", build)
        (new / "inspection.json").write_text(json.dumps(inspected, indent=2) + "\n")
        subprocess.run([helm, "package", ROOT / "deployments/helm/open-agentic-catalog", "--destination", new],
                       check=True, timeout=60)
        new_chart, = new.glob("*.tgz")
        result = {"platform": PLATFORM, "source": source, "releaseAssets": str(assets),
                  "released": {**released, "image": old_tag, "imageId": identifier, "cli": str(old / "catalogctl"),
                               "cliSha256": digest(old / "catalogctl"), "chart": str(chart), "chartSha256": digest(chart),
                               "indexDigest": manifest["indexDigests"]["backend"],
                               "platformDigest": manifest["platformDigests"]["backend-amd64"],
                               "openapiSha256": hashlib.sha256(check.git(ROOT, "show", released["commit"] + ":" + SPEC)).hexdigest()},
                  "candidate": {**build, "image": new_tag, "imageId": inspected["imageId"], "cli": str(new / "catalogctl"),
                                "cliSha256": new_cli_sha, "chart": str(new_chart), "chartSha256": digest(new_chart),
                                "openapiSha256": digest(ROOT / SPEC)}}
        require(admission.source_identity(ROOT) == source, "checkout changed during preparation")
        output = directory / "inputs.json"
        output.write_text(json.dumps(result, indent=2) + "\n")
        return verify(output)
    except BaseException:
        remove_images((old_tag, new_tag))
        raise


def verify(inputs):
    value = json.loads(inputs.read_text())
    require(candidate.native_platform() == value["platform"] == PLATFORM, "native platform mismatch")
    require(admission.source_identity(ROOT) == value["source"], "checkout differs from the prepared candidate")
    manifest, archive, chart = release_assets(Path(value["releaseAssets"]))
    inspected = json.loads((inputs.parent / "candidate/inspection.json").read_text())
    old = value["released"]
    require(old["imageId"] == manifest["images"]["backend-amd64"] and old["indexDigest"] == manifest["indexDigests"]["backend"]
            and old["platformDigest"] == manifest["platformDigests"]["backend-amd64"]
            and digest(chart) == old["chartSha256"], "released image or chart mismatch")
    with tarfile.open(archive, mode="r:gz") as tar, tar.extractfile("catalogctl") as reader:
        require(hashlib.file_digest(reader, "sha256").hexdigest() == old["cliSha256"], "released CLI mismatch")
    new = value["candidate"]
    require(inspected["imageId"] == new["imageId"] and inspected["binaries"]["catalogctl"]["sha256"] == new["cliSha256"],
            "candidate inspection mismatch")
    require(old["openapiSha256"] == hashlib.sha256(check.git(ROOT, "show", manifest["build"]["commit"] + ":" + SPEC)).hexdigest()
            and new["openapiSha256"] == digest(ROOT / SPEC), "served contract expectation differs from its source")
    for phase, build in (("released", manifest["build"]), ("candidate", versioning.metadata(ROOT))):
        item = value[phase]
        require(all(build[k] == item[k] for k in build), f"{phase} build identity mismatch")
        inspect_labels(item["image"], item["imageId"], build)
        require(digest(item["cli"]) == item["cliSha256"] and digest(item["chart"]) == item["chartSha256"],
                f"{phase} CLI or chart changed")
        verify_cli(item["cli"], build)
    return value
