"""Compare a supported audit export and a proposed action using the released CLI."""

import hashlib
import json
from pathlib import Path
import subprocess
import sys
import tempfile


def compact(value):
    return json.dumps(value, separators=(",", ":")).encode("ascii")


def digest(events):
    return "sha256:" + hashlib.sha256(compact(events)).hexdigest()


def verify(binary):
    fixture = Path(__file__).with_name("export-v1.json")
    original = json.loads(fixture.read_bytes())
    events = original["events"]
    manifest = original["manifest"]
    if (set(manifest["filters"]) != {"occurredFrom", "occurredBefore"}
            or [row["action"] for row in events] != ["review_submission.submitted", "review_submission.reject"]
            or manifest["eventsDigest"] != digest(events)):
        raise ValueError("Expected an unfiltered action interval and its canonical two-row digest")

    def run(path):
        return subprocess.run([binary, "audit", "verify-export", "--file", str(path)],
                              capture_output=True, check=False, timeout=15)

    def expect_refusal(path):
        result = run(path)
        if result.returncode != 1 or result.stdout:
            raise ValueError(f"Expected the released verifier to refuse {path.name}")

    def expect_valid(path):
        result = run(path)
        result.check_returncode()
        report = json.loads(result.stdout)
        if report["valid"] is not True or report["rowCount"] != 2 or report["eventsDigest"] != manifest["eventsDigest"]:
            raise ValueError("Released verifier did not validate the control interval")

    expect_valid(fixture)
    author, reviewer = events
    if author["actor"] == reviewer["actor"] or author["targetId"] != reviewer["targetId"]:
        raise ValueError("Expected an independent decision on the author's submission")

    with tempfile.TemporaryDirectory() as work:
        candidate = Path(work) / "proposed.json"
        # Exercise the same file, encoding and digest calculation for both actions.
        for action, check in (("review_submission.request_changes", expect_valid),
                              ("review_submission.withdrawn", expect_refusal)):
            reviewer["action"] = action
            manifest["eventsDigest"] = digest(events)
            candidate.write_bytes(compact(original))
            check(candidate)

    # A withdrawal would actually be made by the original author. Check the
    # complete frozen file, including its canonical event bytes and new digest.
    reviewer["actor"] = author["actor"]
    manifest["eventsDigest"] = digest(events)
    withdrawal = fixture.with_name("withdrawal-export-v1.json")
    if withdrawal.read_bytes() != compact(original) + b"\n":
        raise ValueError("Withdrawal fixture differs beyond its action, actor and derived digest")
    expect_refusal(withdrawal)
    print("Released catalogctl accepted the original and rehashed review controls and refused both withdrawal cases.")


if __name__ == "__main__":
    verify(sys.argv[1])
