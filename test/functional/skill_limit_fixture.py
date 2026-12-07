"""Write the same bounded synthetic Skill ZIP for browser and CLI tests."""

import argparse
from pathlib import Path
from zipfile import ZIP_STORED, ZipFile, ZipInfo


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("destination", type=Path)
    parser.add_argument("--description-length", type=int, choices=(1024, 1025), default=1024)
    parser.add_argument("--small", action="store_true")
    args = parser.parse_args()
    description = "\u00e9" * args.description_length
    entries = {
        "limit-skill/SKILL.md": f"---\nname: limit-skill\ndescription: {description}\n---\nInspect the supplied reference.\n".encode(),
        # Stored bytes put the ZIP just above the base64-only 2 MiB threshold.
        "limit-skill/references/example.txt": b"x" * (4096 if args.small else 1536 * 1024),
    }
    with ZipFile(args.destination, "x") as archive:
        for name, contents in entries.items():
            entry = ZipInfo(name)
            entry.compress_type = ZIP_STORED
            entry.create_system = 3
            entry.external_attr = 0o100644 << 16
            archive.writestr(entry, contents)


if __name__ == "__main__":
    main()
