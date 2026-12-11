"""Bind the current SDK archive and reviewed sources into a local image build context."""

import hashlib
import json
from pathlib import Path
import shutil
import sys

ROOT = Path(__file__).resolve().parents[3]
FIXTURE = Path(__file__).resolve().parent


def stage(target):
    sdk = ROOT / "output/artifacts/sdk/typescript"
    manifest = json.loads((sdk / "manifest.json").read_text())
    release = (ROOT / "VERSION").read_text().strip()
    name = f"open-agentic-catalog-client-{release}.tgz"
    if (
        manifest["language"] != "typescript"
        or manifest["releaseBase"] != release
        or set(manifest["artifacts"]) != {name}
    ):
        raise ValueError(
            "Run make sdk-package SDK_LANGUAGE=typescript for the current release"
        )
    for path, digest in manifest["sources"].items():
        if hashlib.sha256((ROOT / path).read_bytes()).hexdigest() != digest:
            raise ValueError("The TypeScript SDK artifact is stale")
    archive = (sdk / name).read_bytes()
    if hashlib.sha256(archive).hexdigest() != manifest["artifacts"][name]:
        raise ValueError("TypeScript SDK artifact checksum mismatch")
    target.mkdir(mode=0o700)
    (target / "catalog-sdk.tgz").write_bytes(archive)
    for name in (
        "Containerfile",
        "app-config.yaml",
        "package.json",
        "package-lock.json",
        "tsconfig.backend.json",
        "backend.mjs",
        "provider.test.mjs",
    ):
        shutil.copyfile(FIXTURE / name, target / name)
    for name in ("src", "public"):
        shutil.copytree(FIXTURE / name, target / name)
    shutil.copyfile(
        ROOT / "examples/backstage-catalog-provider/module.ts", target / "module.ts"
    )


if __name__ == "__main__":
    stage(Path(sys.argv[1]))
