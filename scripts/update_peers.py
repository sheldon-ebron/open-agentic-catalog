"""Refresh source and lock identities for the two npm interoperability fixtures."""

import base64
import hashlib
import json
from pathlib import Path
import re
import subprocess
from urllib.request import urlopen

from update_common import Held

MCP = Path("test/interoperability/mcp")
PI = Path("test/interoperability/pi-ard/runtime")
PI_HOST = "@earendil-works/pi-coding-agent"
PEER_RECORDS = {MCP: MCP / "provenance.json", PI: PI.parent / "inputs.json"}
SOURCES = {
    "@modelcontextprotocol/inspector": ("modelcontextprotocol/inspector", "package.json"),
    "@modelcontextprotocol/server-everything": ("modelcontextprotocol/servers", "src/everything/package.json"),
    "@modelcontextprotocol/sdk": ("modelcontextprotocol/typescript-sdk", "package.json"),
    PI_HOST: ("earendil-works/pi", "packages/coding-agent/package.json"),
    "@earendil-works/pi-ai": ("earendil-works/pi", "packages/ai/package.json"),
}


def github(endpoint):
    result = subprocess.run(["gh", "api", endpoint], capture_output=True, timeout=30)
    if result.returncode and b"HTTP 404" in result.stderr:
        raise Held(f"missing upstream source at {endpoint}")
    result.check_returncode()
    return json.loads(result.stdout)


def contents(repo, revision, path):
    return base64.b64decode(github(f"repos/{repo}/contents/{path}?ref={revision}")["content"])


def registry(name, version):
    with urlopen(f"https://registry.npmjs.org/{name}/{version}", timeout=30) as response:
        return json.load(response)


def provenance(name, package):
    version = package["version"]
    if not re.fullmatch(r"\d+\.\d+\.\d+", version):
        raise Held(f"{name}@{version}: review release version")
    repo, manifest = SOURCES[name]
    release = registry(name, version)
    dist = release["dist"]
    if (release["name"], release["version"], dist["integrity"], dist["tarball"]) != (
        name, version, package["integrity"], package["resolved"]
    ):
        raise Held(f"{name}@{version}: registry artifact differs from lock")
    revision = release.get("gitHead")
    pin = {"version": version, "gitHead": revision, "dist.integrity": dist["integrity"], "dist.tarball": dist["tarball"]}
    if revision is None:
        tag = ("v" if repo == "earendil-works/pi" else "") + version
        ref = github(f"repos/{repo}/git/ref/tags/{tag}")["object"]
        if ref["type"] == "tag":
            ref = github(f"repos/{repo}/git/tags/{ref['sha']}")["object"]
        if ref["type"] != "commit":
            raise Held(f"{name}@{version}: release tag does not identify a commit")
        revision = pin["sourceRevision"] = ref["sha"]
    if not re.fullmatch("[0-9a-f]{40}", revision):
        raise Held(f"{name}@{version}: missing immutable source")
    source = json.loads(contents(repo, revision, manifest))
    if (source.get("name"), source.get("version")) != (name, version):
        raise Held(f"{name}@{version}: source manifest differs at {revision}")
    return pin, revision


def refresh_peer(work, project, dates):
    path = work / PEER_RECORDS[project]
    record = json.loads(path.read_bytes())
    directory = work / project
    lock = directory / "package-lock.json"
    packages = json.loads(lock.read_bytes())["packages"]
    if project == MCP:
        for key in list(record):
            name, old = key.rsplit("@", 1)
            package = packages["node_modules/" + name]
            if package["version"] == old:
                continue
            pin, revision = provenance(name, package)
            if name == "@modelcontextprotocol/server-everything":
                if contents(SOURCES[name][0], revision, "LICENSE") != (work / MCP / "Everything-LICENSE").read_bytes():
                    raise Held(f"{name}: upstream license changed")
            del record[key]
            record[name + "@" + package["version"]] = pin
    else:
        host = packages["node_modules/" + PI_HOST]
        ai = packages["node_modules/@earendil-works/pi-ai"]
        if ai["version"] != host["version"]:
            raise Held("Pi host and AI package selected different releases")
        pairs = {key.rsplit("node_modules/", 1)[-1] + "@" + item["version"] for key, item in packages.items() if key}
        stamps = record["releaseDates"] | dates
        record["releaseDates"] = {key: stamps[key] for key in sorted(pairs)}
        if host["version"] != record["hostVersion"]:
            _, revision = provenance(PI_HOST, host)
            _, ai_revision = provenance("@earendil-works/pi-ai", ai)
            if revision != ai_revision:
                raise Held("Pi host and AI packages identify different source commits")
            if hashlib.sha256(contents(SOURCES[PI_HOST][0], revision, "LICENSE")).hexdigest() != record["hostLicenseDigest"]:
                raise Held("Pi host license changed")
            record.update(hostVersion=host["version"], hostRevision=revision, hostPublished=stamps[PI_HOST + "@" + host["version"]])
        if packages["node_modules/undici"]["version"] != record["dispatcherVersion"]:
            raise Held("Pi dispatcher changed; review its qualified transport behavior")
        record.update(packagePaths=len(packages) - 1, packageVersions=len(pairs),
                      runtimeManifestDigest=hashlib.sha256((directory / "package.json").read_bytes()).hexdigest(),
                      runtimeLockDigest=hashlib.sha256(lock.read_bytes()).hexdigest())
    path.write_text(json.dumps(record, indent=2) + "\n")
