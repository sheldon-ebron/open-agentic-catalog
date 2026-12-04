"""Update an npm project's manifest and lock in the dispatcher's private working copy."""

import base64
import copy
from datetime import datetime
import hashlib
import json
import os
from pathlib import Path
import platform
import re
import subprocess
import sys

from update_common import Held
from update_peers import PI, PI_HOST

REGISTRY = "https://registry.npmjs.org/"
FIELDS = ("dependencies", "devDependencies", "optionalDependencies")
STABLE = re.compile(r"\d+\.\d+\.\d+")


def npm_command(root, project, manager=None):
    runtime = project / ".nvmrc"
    if not (root / runtime).exists():
        runtime = Path("sdk/typescript/.nvmrc" if project == Path("extensions/vscode") else "catalog-ui/.nvmrc")
    version = (root / runtime).read_text().strip()
    manager = manager or json.loads((root / "sdk/typescript/package.json").read_bytes())["packageManager"]
    if not re.fullmatch(r"npm@\d+\.\d+\.\d+", manager):
        raise ValueError(f"{project}: expected an exact npm version")
    tools = root / "test/sdk/.tools/typescript"
    arch = {"x86_64": "x64", "arm64": "arm64", "aarch64": "arm64"}.get(platform.machine())
    node = tools / "node" / f"node-v{version}-{platform.system().lower()}-{arch}/bin/node"
    npm = tools / "npm" / manager.replace("@", "-") / "node_modules/npm/bin/npm-cli.js"
    args = [node, npm] if node.is_file() and npm.is_file() else ["npm"]
    if subprocess.check_output([node if len(args) == 2 else "node", "--version"], text=True).strip() != "v" + version:
        raise ValueError(f"npm update requires Node {version} and {manager}")
    if subprocess.check_output([*args, "--version"], text=True).strip() != manager.removeprefix("npm@"):
        raise ValueError(f"npm update requires {manager}")
    return args


def package_ids(packages):
    return {
        location: (item.get("name") or location.rsplit("node_modules/", 1)[-1], item["version"],
                   item["resolved"], item["integrity"])
        for location, item in packages.items() if location
    }


def update(root: Path, project: Path, work: Path, cutoff: datetime, *, registry=REGISTRY):
    directory = work / project
    manifest = directory / "package.json"
    lockfile = directory / "package-lock.json"
    raw_manifest, raw_lock = manifest.read_bytes(), lockfile.read_bytes()
    original = json.loads(raw_manifest)
    before = package_ids(json.loads(raw_lock)["packages"])
    candidate = copy.deepcopy(original)
    exact = []
    for field in FIELDS:
        for name, spec in candidate.get(field, {}).items():
            if spec.startswith("file:"):
                archive = (root / project / spec[5:]).resolve()
                if archive.parent != root / "output/artifacts/sdk/typescript" or archive.suffix != ".tgz":
                    raise ValueError(f"unsupported local npm source for {name}")
                content = archive.read_bytes()
                integrity = "sha512-" + base64.b64encode(hashlib.sha512(content).digest()).decode()
                if before[f"node_modules/{name}"][2:] != (spec, integrity):
                    raise ValueError(f"{name}: existing first-party archive differs from the lock")
                dest = work / archive.relative_to(root)
                dest.parent.mkdir(parents=True, exist_ok=True)
                dest.write_bytes(content)
            elif (STABLE.fullmatch(spec) and name not in original.get("overrides", {})
                  and (original.get("private") or field == "devDependencies")):
                wanted = "^" + spec
                if name == "@types/vscode" and "vscode" in original.get("engines", {}):
                    # VSCE checks the major and minor against the oldest supported editor.
                    engine = original["engines"]["vscode"].removeprefix("^")
                    if not STABLE.fullmatch(engine):
                        continue
                    wanted = f"{spec} - {engine.rsplit('.', 1)[0]}"
                candidate[field][name] = wanted
                exact.append((field, name))

    npm = npm_command(root, project, original.get("packageManager"))
    env = {k: v for k, v in os.environ.items() if not k.lower().startswith(("npm_config_", "node_options"))}
    env.update(NPM_CONFIG_USERCONFIG=os.devnull, NPM_CONFIG_GLOBALCONFIG=str(work / "empty.npmrc"),
               NPM_CONFIG_REGISTRY=registry, NPM_CONFIG_IGNORE_SCRIPTS="true", NPM_CONFIG_FUND="false",
               NPM_CONFIG_AUDIT="false", NPM_CONFIG_UPDATE_NOTIFIER="false", NPM_CONFIG_FETCH_RETRIES="1")

    def run(*args, stderr=None):
        return subprocess.check_output([*npm, *args], cwd=directory, env=env, text=True, timeout=300, stderr=stderr)

    def published_at(name, version, source, digest):
        info = json.loads(run("view", "--json", f"{name}@{version}", "time", "dist"))
        if isinstance(info, list) and len(info) == 1:
            info = info[0]
        if not isinstance(info, dict):
            raise ValueError(f"{name}@{version}: unexpected registry response")
        if (info["dist"].get("tarball"), info["dist"].get("integrity")) != (source, digest):
            raise ValueError(f"{name}@{version}: lock differs from registry artifact")
        published = info.get("time", {}).get(version)
        return datetime.fromisoformat(published) if isinstance(published, str) else None

    flags = ["--package-lock-only", "--ignore-scripts", "--no-audit", "--prefer-online", "--engine-strict", "--strict-peer-deps",
             "--allow-git=none", "--allow-remote=none", "--allow-directory=none", "--allow-file=root",
             "--before", cutoff.isoformat()]
    # Probe the normal upstream graph before carrying a version-specific override forward.
    pi_host = original.get("dependencies", {}).get(PI_HOST)
    override_key = f"{PI_HOST}@{pi_host}"
    workaround = candidate.get("overrides", {}).get(override_key) if project == PI else None
    if workaround:
        if set(workaround) != {"minimatch"} or not STABLE.fullmatch(workaround["minimatch"]):
            raise Held(f"{override_key}: review the changed override")
        del candidate["overrides"][override_key]

    manifest.write_text(json.dumps(candidate, indent=2, ensure_ascii=False) + "\n")
    try:
        run("update", "--save", "--json", *flags, stderr=subprocess.PIPE)
    except subprocess.CalledProcessError as exc:
        # A reviewed exact pin can be newer than a later run's cutoff.
        # Only classify ETARGET as a hold when the registry confirms that exact lock.
        try:
            response = json.loads(exc.output)
        except ValueError:
            response = {}
        error = response.get("error", {}) if isinstance(response, dict) else {}
        if isinstance(error, dict) and error.get("code") == "ETARGET":
            for field, name in exact:
                wanted = candidate[field][name]
                prior = before.get(f"node_modules/{name}")
                if not prior or prior[:2] != (name, original[field][name]):
                    continue
                if not error.get("summary", "").startswith(f"No matching version found for {name}@{wanted} with a date before "):
                    continue
                stamp = published_at(*prior)
                if stamp and stamp.tzinfo and stamp > cutoff:
                    raise Held(f"{name}@{prior[1]}: retaining reviewed pin newer than the cutoff") from exc
        print(exc.stderr, file=sys.stderr, end="")
        raise
    packages = json.loads(lockfile.read_bytes())["packages"]
    if workaround:
        host = packages[f"node_modules/{PI_HOST}"]
        if host["version"] == pi_host:
            candidate["dependencies"][PI_HOST] = pi_host
            candidate["overrides"][override_key] = workaround
            manifest.write_text(json.dumps(candidate, indent=2) + "\n")
            lockfile.write_bytes(raw_lock)
            run("update", "--save", "--json", *flags)
            packages = json.loads(lockfile.read_bytes())["packages"]
        else:
            nested = f"node_modules/{PI_HOST}/node_modules/minimatch"
            selected = packages.get(nested, packages.get("node_modules/minimatch", {})).get("version", "")
            if "minimatch" in host.get("dependencies", {}) and (
                not STABLE.fullmatch(selected) or tuple(map(int, selected.split("."))) < tuple(map(int, workaround["minimatch"].split(".")))
            ):
                raise Held(f"{PI_HOST}@{host['version']} selects minimatch@{selected}; review the existing {workaround['minimatch']} fix")
            del original["overrides"][override_key]
            if not original["overrides"]:
                del original["overrides"]
    after = package_ids(packages)
    if before == after:
        manifest.write_bytes(raw_manifest)
        lockfile.write_bytes(raw_lock)
        return

    known = {(name, version): (source, digest) for name, version, source, digest in before.values()}
    additions = set(after.values()) - set(before.values())
    dates = {}
    for name, version, source, digest in sorted(additions):
        if not STABLE.fullmatch(version) or not source.startswith(registry) or not digest.startswith("sha512-"):
            raise Held(f"{name}@{version}: new prerelease or nonstandard registry artifact needs manual review")
        if (name, version) in known:
            raise ValueError(f"{name}@{version}: previously locked artifact changed")
        # npm's --before accepts a release with a missing timestamp. Check only new lock identities.
        stamp = published_at(name, version, source, digest)
        if not stamp or stamp.tzinfo is None or stamp > cutoff:
            raise Held(f"{name}@{version}: missing or too recent registry publication time")

        dates[f"{name}@{version}"] = stamp.isoformat().replace("+00:00", "Z")

    for location in before.keys() & after.keys():
        name, prior, *_ = before[location]
        new = after[location][1]
        old_core = prior.partition("-")[0]
        if name == after[location][0] and STABLE.fullmatch(old_core) and STABLE.fullmatch(new):
            if tuple(map(int, new.split("."))) < tuple(map(int, old_core.split("."))):
                raise Held(f"{name}: retaining {prior} instead of downgrading to {new}")

    for field, name in exact:
        original[field][name] = after[f"node_modules/{name}"][1]
    manifest.write_text(json.dumps(original, indent=2, ensure_ascii=False) + "\n")
    run("install", "--offline", *flags)
    if package_ids(json.loads(lockfile.read_bytes())["packages"]) != after:
        raise ValueError("npm changed the selected graph while saving exact requirements")
    return dates
