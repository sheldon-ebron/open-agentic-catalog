"""Stage current Go module sources without ignored development output."""

import os
from pathlib import Path
import shutil
import subprocess


def stage(root, destination):
    """Copy tracked and new non-ignored files, including unstaged edits and embeds."""
    environment = {key: value for key, value in os.environ.items() if not key.startswith("GIT_")}
    result = subprocess.run(
        ["git", "-C", str(root), "ls-files", "--cached", "--others", "--exclude-standard", "-z"],
        env=environment, check=True, capture_output=True, timeout=30,
    )
    for name in set(result.stdout.split(b"\0")) - {b""}:
        relative = Path(os.fsdecode(name))
        source = root / relative
        if source.is_symlink() or any(parent.is_symlink() for parent in source.parents if parent != root):
            raise ValueError(f"Module check refuses symlinked source: {relative}")
        if not source.is_file():
            continue
        target = destination / relative
        target.parent.mkdir(parents=True, exist_ok=True)
        shutil.copyfile(source, target)
