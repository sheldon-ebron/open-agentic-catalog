"""Offline comparisons against the first supported Catalog release."""

import argparse
import json
import os
from pathlib import Path
import re
import subprocess
import tempfile

ROOT = Path(__file__).resolve().parents[2]
CHART = Path("deployments/helm/open-agentic-catalog")
SPEC = Path("api/openapi/control-v1.yaml")


def git(root, *arguments):
    return subprocess.check_output(["git", "--no-replace-objects", "-C", root, *arguments], timeout=30)


def release_commit(root):
    policy = json.loads((root / "test/compatibility/baseline.json").read_bytes())
    if not re.fullmatch(r"v[0-9]+\.[0-9]+\.[0-9]+", policy["tag"]) or not re.fullmatch(r"[0-9a-f]{40}", policy["commit"]):
        raise ValueError("Invalid supported release tag or commit")
    resolved = git(root, "rev-parse", "--verify", "refs/tags/" + policy["tag"] + "^{commit}").decode().strip()
    if resolved != policy["commit"]:
        raise ValueError(f"Tag {policy['tag']} points to {resolved}, expected {policy['commit']}")
    return resolved


def release_files(root, commit, directory):
    files = {}
    for line in git(root, "ls-tree", "-rz", commit, "--", directory).split(b"\0"):
        if not line:
            continue
        header, path = line.split(b"\t", 1)
        mode, kind, oid = header.split()
        if kind != b"blob" or mode not in (b"100644", b"100755"):
            raise ValueError(f"Expected a regular release file: {path!r}")
        files[Path(os.fsdecode(path)).relative_to(directory)] = git(root, "cat-file", "blob", oid)
    if not files:
        raise ValueError(f"Missing release directory {directory}")
    return files


def check_history(released, current):
    for path, body in released.items():
        if path not in current or current[path] != body:
            raise ValueError(f"Missing or changed released migration: {path}")
    numbered = {}
    for path in current:
        if path.parent != Path("."):
            continue  # The owning loader test independently checks every nested SQL input.
        match = re.fullmatch(r"([0-9]{6})_[a-z0-9_]+\.sql", path.name)
        if not match:
            raise ValueError(f"Invalid numbered migration name: {path}")
        number = int(match[1])
        if number in numbered:
            raise ValueError(f"Duplicate migration {number}: {numbered[number]} and {path}")
        numbered[number] = path
    for expected, (version, path) in enumerate(sorted(numbered.items()), 1):
        if version != expected:
            raise ValueError(f"Expected next migration {expected}, found {path}")


def migrations(root, commit):
    released = {name: body for name, body in release_files(root, commit, "migrations").items() if name.suffix == ".sql"}
    if not released:
        raise ValueError("Supported release has no migration SQL")
    directory = root / "migrations"
    current = {}
    for path in directory.rglob("*.sql"):
        if path.is_symlink() or not path.is_file():
            raise ValueError(f"Expected regular migration SQL: {path}")
        current[path.relative_to(directory)] = path.read_bytes()
    check_history(released, current)


def api(root, commit, temporary):
    baseline = temporary / "released-control.yaml"
    baseline.write_bytes(git(root, "show", f"{commit}:{SPEC}"))
    subprocess.run(["node", "test/validation/runner.mjs", "breaking"], cwd=root, check=True,
                   env={**os.environ, "API_BASE": str(baseline)}, timeout=180)


def render(chart, helm, kube_version, override, upgrading=False):
    import yaml

    command = [helm, "template", "qualification", str(chart), "--namespace", "catalog-upgrade", "--kube-version", kube_version]
    if override:
        command.extend(["--set-string", "fullnameOverride=" + override])
    if upgrading:
        command.append("--is-upgrade")
    roles = {}
    for resource in yaml.safe_load_all(subprocess.check_output(command, timeout=60)):
        if not resource or resource.get("kind") != "Deployment":
            continue
        metadata = resource["metadata"]
        role = metadata["labels"]["app.kubernetes.io/component"]
        if role not in {"api", "worker"}:
            continue
        if role in roles:
            raise ValueError(f"Multiple {role} Deployments in {chart}")
        roles[role] = (metadata["name"], resource["spec"]["selector"])
    if roles.keys() != {"api", "worker"}:
        raise ValueError(f"Missing API or worker Deployment in {chart}")
    return roles


def compare_charts(previous, candidate, helm, kube_version):
    for override in ("", "compat-catalog"):
        installed = render(previous, helm, kube_version, override)
        for phase in ("ordinary", "upgrade"):
            target = render(candidate, helm, kube_version, override, upgrading=phase == "upgrade")
            for role, before in installed.items():
                if before != target[role]:
                    raise ValueError(f"{phase} render ({override or 'default'} naming), {role} name or selector differs: "
                                     f"released {before!r}, candidate {target[role]!r}")


def charts(root, commit, temporary):
    previous = temporary / "chart"
    for name, body in release_files(root, commit, CHART).items():
        path = previous / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_bytes(body)
    compare_charts(previous, root / CHART, os.environ.get("HELM", "helm"), os.environ["HELM_KUBE_VERSION"])


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("scope", choices=("migration", "api", "chart"))
    scope = parser.parse_args().scope
    commit = release_commit(ROOT)
    with tempfile.TemporaryDirectory(prefix="catalog-compat-") as directory:
        if scope == "migration":
            migrations(ROOT, commit)
        elif scope == "api":
            api(ROOT, commit, Path(directory))
        else:
            charts(ROOT, commit, Path(directory))
    print(f"Passed {scope} comparison against {commit}")


if __name__ == "__main__":
    main()
