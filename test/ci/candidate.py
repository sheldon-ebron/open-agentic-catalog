"""Local image archive admission and same-source release evidence. Never publishes."""

import argparse
import hashlib
import json
import os
from pathlib import Path
import platform as host_platform
import re
import subprocess
import tempfile

import admission

ROOT = admission.ROOT
PRODUCTS = ("backend", "ui")
PLATFORMS = ("linux/amd64", "linux/arm64")
DIGEST = re.compile(r"sha256:[0-9a-f]{64}\Z")
MAX_DESCRIPTOR_BYTES = 4 << 20
MAX_SPDX_BYTES = 64 << 20


def digest(path):
    value = hashlib.sha256()
    with path.open("rb") as stream:
        for block in iter(lambda: stream.read(1 << 20), b""):
            value.update(block)
    return value.hexdigest()


def run(args):
    return subprocess.check_output(args, cwd=ROOT, timeout=900, text=True).strip()


def image_identity(raw, value):
    """Bind the exact engine object to declared product, platform and build inputs."""
    if (value["product"] not in PRODUCTS or value["platform"] not in PLATFORMS
            or not DIGEST.fullmatch(value["imageId"]) or raw.get("Id") != value["imageId"]
            or raw.get("Os", "") + "/" + raw.get("Architecture", "") != value["platform"]):
        raise ValueError("Candidate image/platform mismatch")
    labels = raw.get("Config", {}).get("Labels", {})
    expected = {"org.opencontainers.image.version": value["build"]["version"],
                "org.opencontainers.image.revision": value["build"]["commit"],
                "io.open-agentic-catalog.source-state": value["build"]["sourceState"],
                "org.opencontainers.image.title": "Open Agentic Catalog" + (" UI" if value["product"] == "ui" else "")}
    if any(labels.get(key) != entry for key, entry in expected.items()):
        raise ValueError("Candidate build labels mismatch")


def inventory(directory):
    files = {}
    total = 0
    for path in sorted(directory.rglob("*")):
        name = path.relative_to(directory).as_posix()
        if path.is_symlink() or any(part.startswith(".") for part in Path(name).parts) or not re.fullmatch(r"[A-Za-z0-9_./+-]{1,512}", name):
            raise ValueError("Unsafe candidate file")
        if path.is_dir():
            continue
        if not path.is_file():
            raise ValueError("Nonregular candidate file")
        if name == "candidate.json":
            continue
        total += path.stat().st_size
        if len(files) >= 20000 or total > 4 * 1024 ** 3 or path.stat().st_size > 3 * 1024 ** 3:
            raise ValueError("Candidate exceeds bounds")
        files[name] = digest(path)
    return files


def checked_inspection(directory, value):
    path = directory / "inspection.json"
    if not path.is_file() or path.is_symlink():
        raise ValueError("Missing exact-image inspection")
    raw = path.read_bytes()
    inspection = admission.evidence_object(raw)
    if inspection.get("imageId") != value["imageId"] or inspection.get("platform") != value["platform"]:
        raise ValueError("Missing exact-image inspection")
    return raw


def read_candidate(filename, *, identity=None, product=None, platform=None):
    if filename.is_symlink() or not filename.is_file() or filename.stat().st_size > MAX_DESCRIPTOR_BYTES:
        raise ValueError("Missing candidate descriptor")
    return validate_candidate(filename.parent, admission.evidence_object(filename.read_bytes()), identity, product, platform)


def validate_scan_result(report, product):
    """Only the pinned scanner's complete, zero-count results can accompany a candidate."""
    version = json.loads((ROOT / "test/packaging/trivy.json").read_bytes())["version"]
    if report.get("toolVersion") != version:
        raise ValueError("Candidate scanner version mismatch")
    findings = report.get("findings")
    groups = {"image", "frontend"} if product == "ui" else {"image"}
    if not isinstance(findings, dict) or set(findings) != groups:
        raise ValueError("Invalid candidate scan findings")
    for counts in findings.values():
        if (not isinstance(counts, dict) or set(counts) != {"vulnerabilities", "secrets"}
                or any(type(count) is not int or count != 0 for count in counts.values())):
            raise ValueError("Invalid candidate scan findings")


def backend_notice(path):
    """Recognize the public notice tree emitted by deployments/container/licenses.sh."""
    if len(path.parts) < 4 or path.parts[0] != "licenses":
        return False
    relative = Path(*path.parts[2:])
    if relative.as_posix() in {"project/LICENSE", "go/LICENSE", "go/PATENTS", "upstream/checksums.txt", "samples/artwork/README.md"}:
        return True
    if relative.parts[0] not in {"dependencies", "upstream", "samples"} or relative.suffix.lower() not in {"", ".txt", ".md"}:
        return False
    return "LICENSES" in relative.parts[:-1] or relative.name.lower().startswith(("license", "notice", "copying"))


def validate_candidate(directory, value, identity, product, platform):
    """Apply the same checks before publishing a descriptor and when consuming it."""
    if (type(value.get("schemaVersion")) is not int or value["schemaVersion"] != 1
            or value.get("product") not in PRODUCTS or value.get("platform") not in PLATFORMS):
        raise ValueError("Invalid candidate descriptor")
    if (product and value["product"] != product) or (platform and value["platform"] != platform):
        raise ValueError("Wrong candidate selection")
    if identity is not None and value["source"] != identity:
        raise ValueError("Candidate source mismatch")
    if (value["build"]["commit"] != value["source"]["commit"]
            or value["build"]["sourceState"] not in {"clean", "modified"}
            or not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9.+-]{0,127}", value["build"]["version"])):
        raise ValueError("Candidate build identity mismatch")
    if inventory(directory) != value["files"] or "image.tar" not in value["files"]:
        raise ValueError("Candidate archive or evidence changed")
    checked_inspection(directory, value)
    inventories = []
    for name in value["files"]:
        if name in {"inspection.json", "image.tar", "scan-summary.json"}:
            continue
        path = Path(name)
        if name.endswith(".spdx.json") and path.parent in (Path("."), Path("sbom")):
            inventories.append(name)
        elif value["product"] != "backend" or not backend_notice(path):
            raise ValueError("Unexpected candidate evidence")
    if not inventories:
        raise ValueError("Missing candidate SPDX evidence")
    for name in inventories:
        path = admission.regular(directory, name)
        if path.stat().st_size > MAX_SPDX_BYTES:
            raise ValueError("Candidate SPDX evidence exceeds bounds")
        document = admission.evidence_object(path.read_bytes())
        if document.get("name") != value["imageId"]:
            raise ValueError("Candidate SPDX image mismatch")
    summary = admission.evidence_object(admission.regular(directory, "scan-summary.json").read_bytes())
    if (set(summary) != {"outcome", "imageId", "platform", "toolVersion", "findings"}
            or summary["outcome"] != "passed" or summary["imageId"] != value["imageId"] or summary["platform"] != value["platform"]):
        raise ValueError("Missing exact-image scan summary")
    validate_scan_result(summary, value["product"])
    if value["checks"] != {"inspection": "success", "sbom": "success", "scan": "success"}:
        raise ValueError("Incomplete candidate checks")
    return value


def seal(directory, image, product, platform, scan_directory):
    if product not in PRODUCTS or platform not in PLATFORMS or not re.fullmatch(r"[a-z0-9][a-z0-9./:_-]{0,200}", image):
        raise ValueError("Invalid candidate selection")
    outputs = ("candidate.json", "image.tar", "scan-summary.json")
    if directory.is_symlink() or not directory.is_dir() or any(os.path.lexists(directory / name) for name in outputs):
        raise ValueError("Select a fresh owned candidate directory")
    before = admission.source_identity(ROOT)
    build = json.loads(run(["python3", "-B", "test/packaging/versioning.py", "metadata"]))
    raw = json.loads(run(["docker", "image", "inspect", image]))[0]
    value = {"schemaVersion": 1, "product": product, "platform": platform, "image": image,
             "imageId": raw["Id"], "source": before, "build": build,
             "checks": {"inspection": "success", "sbom": "success", "scan": "success"}}
    image_identity(raw, value)
    inspection_bytes = checked_inspection(directory, value)
    scans = list(scan_directory.rglob("run.json"))
    if len(scans) != 1:
        raise ValueError("Missing exact-image scan")
    if scans[0].resolve().is_relative_to(directory.resolve()):
        raise ValueError("Private scan must be outside the candidate directory")
    scan = admission.evidence_object(scans[0].read_bytes())
    scanned = scan.get("image")
    if (scan.get("outcome") != "passed" or scan.get("profile") != product or not isinstance(scanned, dict)
            or scanned.get("imageId") != value["imageId"] or scanned.get("platform") != platform):
        raise ValueError("Candidate scan did not pass")
    validate_scan_result(scan, product)
    summary = {"outcome": "passed", "imageId": value["imageId"], "platform": platform,
               "toolVersion": scan["toolVersion"], "findings": scan["findings"]}
    summary_bytes = (json.dumps(summary, sort_keys=True) + "\n").encode()
    with (directory / "scan-summary.json").open("xb") as stream:
        stream.write(summary_bytes)
    run(["docker", "image", "save", "--output", str(directory / "image.tar"), image])
    if admission.source_identity(ROOT) != before:
        raise ValueError("Candidate source changed")
    image_identity(json.loads(run(["docker", "image", "inspect", image]))[0], value)
    value["files"] = inventory(directory)
    for name, data in (("inspection.json", inspection_bytes), ("scan-summary.json", summary_bytes)):
        if value["files"].get(name) != hashlib.sha256(data).hexdigest():
            raise ValueError("Candidate evidence changed during save")
    validate_candidate(directory, value, before, product, platform)
    descriptor = (json.dumps(value, sort_keys=True, indent=2) + "\n").encode()
    if len(descriptor) > MAX_DESCRIPTOR_BYTES:
        raise ValueError("Candidate descriptor exceeds bounds")
    # Publish only a complete descriptor and never replace an existing one.
    with tempfile.NamedTemporaryFile(dir=directory) as stream:
        stream.write(descriptor)
        stream.flush()
        os.link(stream.name, directory / "candidate.json")
    return value


def native_platform():
    """Runtime admission requires a supported native host, never emulation."""
    architecture = {"x86_64": "amd64", "aarch64": "arm64", "arm64": "arm64"}.get(host_platform.machine().lower())
    if host_platform.system() != "Linux" or architecture is None:
        raise ValueError("Candidate runtime requires native Linux AMD64 or ARM64")
    return "linux/" + architecture


def admit(filename, product, *, load=False, platform=None):
    native = native_platform()
    if platform is not None and platform != native:
        raise ValueError("Candidate runtime platform is not native to this host")
    value = read_candidate(filename, identity=admission.source_identity(ROOT), product=product, platform=native)
    if load:
        run(["docker", "image", "load", "--input", str(filename.parent / "image.tar")])
    # Resolve by immutable engine ID. Never trust a tag after archive admission.
    image_identity(json.loads(run(["docker", "image", "inspect", value["imageId"]]))[0], value)
    return value


def release_results(source, results):
    expected = {"source", "security", "clients", "charts", "candidates", "runtime", "native"}
    if set(results) != expected or any(result != "success" for result in results.values()):
        raise ValueError("Incomplete release qualification")
    return {"schemaVersion": 1, "source": source, "checks": results, "result": "success"}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest="command", required=True)
    selected = sub.add_parser("seal")
    selected.add_argument("--directory", type=Path, required=True)
    selected.add_argument("--image", required=True)
    selected.add_argument("--scan-directory", type=Path, required=True)
    selected.add_argument("--product", choices=PRODUCTS, required=True)
    selected.add_argument("--platform", choices=PLATFORMS, required=True)
    for name in ("admit", "load"):
        selected = sub.add_parser(name)
        selected.add_argument("--backend", type=Path, required=True)
        selected.add_argument("--ui", type=Path)
        selected.add_argument("--platform", choices=PLATFORMS, help="require this native host architecture; does not enable emulation")
    selected = sub.add_parser("results")
    selected.add_argument("--results", required=True)
    selected.add_argument("--output", type=Path, required=True)
    args = parser.parse_args()
    if args.command == "seal":
        seal(args.directory.absolute(), args.image, args.product, args.platform, args.scan_directory)
    elif args.command in {"admit", "load"}:
        value = {"backend": admit(args.backend.absolute(), "backend", load=args.command == "load", platform=args.platform)}
        if args.ui:
            value["ui"] = admit(args.ui.absolute(), "ui", load=args.command == "load", platform=args.platform)
            if value["ui"]["build"] != value["backend"]["build"]:
                raise ValueError("Candidate builds differ")
        print(json.dumps(value, sort_keys=True))
    else:
        results = admission.evidence_object(args.results)
        value = release_results(admission.source_identity(ROOT), results)
        args.output.parent.mkdir(parents=True, exist_ok=True)
        args.output.write_text(json.dumps(value, sort_keys=True) + "\n")


if __name__ == "__main__":
    main()
