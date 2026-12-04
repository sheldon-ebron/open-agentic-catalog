#!/usr/bin/env python3
"""Check module tidiness against current source, excluding ignored development output."""

import argparse
import os
from pathlib import Path
import sys
import subprocess
import tempfile


ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT / "scripts"))
from go_module_source import stage  # noqa: E402


def main():
    """Run Go's read-only tidy comparison in a temporary source checkout."""
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--go", default="go", help="Go executable")
    args = parser.parse_args()
    with tempfile.TemporaryDirectory(prefix="catalog-module-check-") as directory:
        stage(ROOT, Path(directory))
        environment = dict(os.environ, GOWORK="off")
        return subprocess.run([args.go, "mod", "tidy", "-diff"], cwd=directory,
                              env=environment, check=False, timeout=300).returncode


if __name__ == "__main__":
    raise SystemExit(main())
