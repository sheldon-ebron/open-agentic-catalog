"""Install the pinned ContextForge compatibility test image."""

import json
from pathlib import Path
import re

from runner import ROOT, docker, local_daemon

INPUTS = Path(__file__).resolve().parent / "contextforge"
OUTPUT = ROOT / "output/interoperability/contextforge"


class ImageUnavailable(RuntimeError):
    """The local test cannot start with the pinned image."""


def pins():
    value = json.loads((INPUTS / "inputs.json").read_text())
    repository = "ghcr.io/ibm/mcp-context-forge:v" + value["version"]
    if value["platform"] != "linux/amd64" or not re.fullmatch(re.escape(repository) + r"@sha256:[0-9a-f]{64}", value["reference"]):
        raise ValueError("ContextForge requires a digest-pinned Linux AMD64 image")
    return value


def install():
    value = pins()
    if "linux/" + local_daemon() != value["platform"]:
        raise RuntimeError("ContextForge requires a Linux AMD64 Docker engine")
    result = docker("pull", "--platform", value["platform"], value["reference"], timeout=900)
    print(result.stdout.strip())


def installed():
    value = pins()
    reference = value["reference"]
    try:
        result = docker("image", "inspect", reference, timeout=10)
    except RuntimeError as error:
        raise ImageUnavailable("Pinned ContextForge image unavailable locally. Run make contextforge-tools-install first.") from error
    image = json.loads(result.stdout)[0]
    platform = image["Os"] + "/" + image["Architecture"]
    if platform != value["platform"]:
        raise ImageUnavailable("Pinned ContextForge image must be Linux AMD64")
    return {"reference": reference, "id": image["Id"], "platform": platform}


if __name__ == "__main__":
    install()
