"""Update tracked package-manager projects with one UTC release cutoff."""

import argparse
from collections import defaultdict
from datetime import datetime, timedelta, timezone
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile

from update_common import Held
from update_peers import MCP, PEER_RECORDS, refresh_peer


ROOT = Path(__file__).resolve().parents[1]
# These locks have a separate producer or a coupled upstream release.
MANUAL = {
    "sdk/python": "published SDK ranges are exercised by test/sdk/python and examples/langgraph",
    "examples/typescript-ard-list": "uses the locally packaged TypeScript SDK",
    "test/ci/uv": "update the uv bootstrap pin and platform wheel hashes together",
    "test/apigenerated": "refresh the selected Linux wheels with the API tool procedure",
    "test/clientcompat/go": "regenerate the compatibility client with its pinned generator",
}
CARGO_PINS = Path("test/sdk/rust/tools.json")
CI_PINS = Path("test/ci/pins.json")
FAMILIES = {
    "package-lock.json": ("npm", ("package.json", "package-lock.json")),
    "uv.lock": ("python", ("pyproject.toml", "uv.lock")),
    "requirements.in": ("python", ("requirements.in", "requirements.txt")),
    "tools.in": ("python", ("tools.in", "tools.txt")),
    "Cargo.lock": ("rust", ("Cargo.toml", "Cargo.lock")),
    "generator.lock": ("rust", ("generator.lock", "deny.lock")),
    "go.mod": ("go", ("go.mod", "go.sum")),
}


def git_paths(root, *args):
    raw = subprocess.check_output(["git", *args], cwd=root)
    return {Path(os.fsdecode(path)) for path in raw.split(b"\0") if path}


def projects(tracked):
    groups = defaultdict(list)
    for path in sorted(tracked):
        if path.name not in FAMILIES:
            continue
        if path == Path("test/validation/go.mod"):
            continue  # Empty traversal boundary for the npm project.
        family, names = FAMILIES[path.name]
        outputs = [path.parent / name for name in names]
        if family == "npm" and path.parent in PEER_RECORDS:
            outputs.append(PEER_RECORDS[path.parent])
        if family == "rust":
            outputs.append(CARGO_PINS)
        if path == Path("test/ci/markdown/package-lock.json"):
            outputs.append(CI_PINS)
        groups[path.parent].append((family, outputs))
    return groups


def mirror(root, work, inputs):
    for path in inputs:
        source = root / path
        if source.resolve() != source or not source.is_file():
            raise ValueError(f"{path}: expected a regular file")
        dest = work / path
        dest.parent.mkdir(parents=True, exist_ok=True)
        shutil.copyfile(source, dest)


def resolve(root, work, project, family, cutoff):
    if family == "npm":
        from update_npm import update
    elif family == "python":
        from update_python import update
    elif family == "go":
        from update_modules import update_go as update
    else:
        from update_modules import update_rust as update
    dates = update(root, project, work, cutoff)
    if project in PEER_RECORDS and dates is not None:
        refresh_peer(work, project, dates)
    if project == Path("test/ci/markdown"):
        pins = work / CI_PINS
        document = json.loads(pins.read_bytes())
        version = json.loads((work / project / "package.json").read_bytes())["dependencies"]["markdownlint-cli"]
        if document["markdownlint-cli"] != version:
            document["markdownlint-cli"] = version
            pins.write_text(json.dumps(document, indent=2) + "\n")


def apply_changes(root, work, changes, before):
    # Stage complete files before replacing the originals. Keep successful sibling
    # projects intact if writing one project's manifest/lock pair fails.
    for path, old in before.items():
        dest = root / path
        if dest.resolve() != dest or (dest.read_bytes() if dest.exists() else None) != old:
            raise ValueError(f"{path} changed while the resolver ran")
    backups = work / ".originals"
    replaced = []
    try:
        for path in changes:
            dest = root / path
            candidate = work / path
            if dest.exists():
                backup = backups / path
                backup.parent.mkdir(parents=True, exist_ok=True)
                shutil.copy2(dest, backup)
                shutil.copymode(dest, candidate)
            os.replace(candidate, dest)
            replaced.append(path)
    except OSError:
        for path in reversed(replaced):
            if before[path] is None:
                (root / path).unlink()
            else:
                os.replace(backups / path, root / path)
        raise


def update_project(root, project, family, outputs, inputs, dirty, cutoff):
    overlap = (set(outputs) | inputs) & dirty
    if overlap:
        raise Held("existing edits in " + ", ".join(map(str, sorted(overlap))))
    # Isolate native resolver failures. Only copy back the selected project's result.
    with tempfile.TemporaryDirectory(prefix=".deps-update-", dir=root) as directory:
        work = Path(directory)
        mirror(root, work, inputs)
        before = {p: (work / p).read_bytes() if p in inputs else None for p in inputs.union(outputs)}
        resolve(root, work, project, family, cutoff)
        changes = []
        for path in outputs:
            old = before[path]
            candidate = work / path
            if not candidate.exists() and old is None:
                continue
            if candidate.resolve() != candidate or not candidate.is_file():
                raise ValueError(f"resolver removed or redirected {path}")
            data = candidate.read_bytes()
            if data != old:
                changes.append(path)
        if changes:
            apply_changes(root, work, changes, before)
        return changes


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--project", required=True)
    parser.add_argument("--days", required=True, type=int)
    args = parser.parse_args()
    if args.days < 3 or (args.project == "all" and args.days < 14):
        parser.error("use at least 3 days for one project or at least 14 days for all projects")
    try:
        cutoff = datetime.now(timezone.utc) - timedelta(days=args.days)
    except OverflowError:
        parser.error("days exceeds the calendar range")
    tracked = git_paths(ROOT, "ls-files", "-z")
    groups = projects(tracked)
    manual = {Path(p): reason for p, reason in MANUAL.items()
              if any(f.parent == Path(p) for f in tracked)}
    selected = sorted(groups.keys() | manual.keys()) if args.project == "all" else [Path(args.project)]
    if not args.project or any(p not in groups and p not in manual for p in selected):
        parser.error(f"unknown project {args.project!r}, choose " + ", ".join(map(str, sorted(groups.keys() | manual.keys()))))
    dirty = git_paths(ROOT, "diff", "--name-only", "-z", "HEAD") | git_paths(ROOT, "ls-files", "--others", "--exclude-standard", "-z")
    # Include staged edits even when an unstaged edit cancels the staged diff.
    dirty |= git_paths(ROOT, "diff", "--cached", "--name-only", "-z")
    print(f"Updating {args.project} with a {args.days}-day cutoff ({cutoff.isoformat()})", flush=True)
    failed = False
    for project in selected:
        if project in manual:
            print(f"manual {project}: {manual[project]}", flush=True)
            continue
        for family, outputs in groups[project]:
            try:
                inputs = set(outputs) & tracked
                # A few manifests refer to the first-party SDK via a relative path.
                if family == "python" and (project / "uv.lock") in inputs and project.parts:
                    inputs |= {Path("sdk/python/pyproject.toml")} & tracked
                if project == MCP:
                    inputs.add(MCP / "Everything-LICENSE")
                if family == "rust" and project != CARGO_PINS.parent:
                    inputs |= {Path("sdk/rust/Cargo.toml")} & tracked
                if project / "constraints.txt" in tracked:
                    inputs.add(project / "constraints.txt")
                changed = update_project(ROOT, project, family, outputs, inputs, dirty, cutoff)
                result = "changed " + ", ".join(map(str, changed)) if changed else "unchanged"
                print(f"{family} {project}: {result}", flush=True)
            except Held as exc:
                print(f"held {family} {project}: {exc}", flush=True)
            except (OSError, ValueError, KeyError, IndexError, TypeError, RuntimeError, subprocess.SubprocessError) as exc:
                failed = True
                print(f"failed {family} {project}: {exc}", file=sys.stderr, flush=True)
    if args.project == "all":
        print("Manual updates: external peer revisions and upstream locks, images, Actions, standalone tools and model pins.")
    return int(failed)


if __name__ == "__main__":
    sys.exit(main())
