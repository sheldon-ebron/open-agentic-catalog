"""Qualify resumable Registry List against an independently served local HTTPS fixture."""

import argparse
import collections
import hashlib
import json
import os
from contextlib import contextmanager
from datetime import datetime
from pathlib import Path
from urllib.parse import urlencode

from federation import Client, fixture_tls_context, key, snapshot_items, sync, wait_until

SELECTED_URL = "https://federation-fixture:8443/large-registry/agents"
PREFIX = "urn:air:functional.example:default:large-inventory-"
BASELINE = PREFIX + "baseline"
ENTRIES = 12_800
BARRIER = 8


def wait_for_job(api, job_id, expected):
    def observe():
        job, _ = api.request("GET", f"/api/v1/jobs/{job_id}")
        if job["state"] == expected or expected == "failure" and job["state"] in ("failed", "dead_letter"):
            return job
        assert job["state"] not in ("failed", "dead_letter", "succeeded", "cancelled"), (
            "Registry Job ended unexpectedly", job["state"], job.get("failureClass"), job.get("failureCode")
        )
        return None

    return wait_until(f"Registry Job {expected}", observe, timeout=180)


def members(api, source_id):
    identifiers = set()
    cursor = ""
    for _ in range(129):
        query = urlencode({"sourceId": source_id, "freshness": "current", "limit": 100, **({"cursor": cursor} if cursor else {})})
        page, _ = api.request("GET", "/api/v1/observations?" + query)
        for item in page["items"]:
            assert item["identifier"] not in identifiers, "current inventory repeated an identifier"
            identifiers.add(item["identifier"])
        cursor = page.get("nextCursor", "")
        if not cursor:
            return identifiers
    raise AssertionError("current inventory pagination exceeded its bound")


def current_snapshot(api, source_id):
    source, _ = api.request("GET", f"/api/v1/federation/sources/{source_id}")
    return source["lastCompleteSnapshotId"]


def queue(api, source_id, label):
    source, _ = api.request("GET", f"/api/v1/federation/sources/{source_id}")
    return sync(api, source_id, source["revision"], label)["job"]["id"]


def registry_state(fixture):
    control, _ = fixture.request("GET", "/large-registry/control")
    return control


def requests(fixture):
    return registry_state(fixture)["requests"] or []


@contextmanager
def no_registry_requests(fixture):
    before = registry_state(fixture)["dataRequests"]
    yield
    assert registry_state(fixture)["dataRequests"] == before, "reading retained evidence made a new Registry request"


def set_mode(fixture, mode):
    fixture.request("POST", "/large-registry/control", {"mode": mode})


def begin(api, fixture):
    inspection, _ = api.request("POST", "/api/v1/federation/source-inspections", {
        "url": "https://federation-fixture:8443/large-registry/manifest.json",
        "networkProfile": "functional-fixture",
    }, (201,), {"Idempotency-Key": key("large-inspect")})
    assert inspection.get("registryListUrl") == SELECTED_URL
    source, _ = api.request("POST", "/api/v1/federation/sources", {
        "inspectionId": inspection["id"],
        "displayName": "Functional large Registry",
        "retrievalMode": "indexed",
        "scope": {"kinds": ["agent"], "excludedIdentifiers": [PREFIX + "excluded"]},
        "updateMode": "manual_review",
        "networkProfile": "functional-fixture",
        "reason": "Approve the owned synthetic Registry List fixture",
    }, (201,), {"Idempotency-Key": key("large-connect")})
    source_id = source["id"]
    wait_for_job(api, queue(api, source_id, "large-baseline"), "succeeded")
    previous = current_snapshot(api, source_id)
    assert members(api, source_id) == {BASELINE}
    small_diff, _ = api.request("GET", f"/api/v1/federation/snapshots/{previous}/comparison?otherSnapshotId={previous}&view=all")
    assert len(small_diff["items"]) == 1 and small_diff["items"][0]["change"] == "unchanged"
    set_mode(fixture, "hold")
    job_id = queue(api, source_id, "large-resume")
    wait_until("local Registry restart barrier", lambda: BARRIER in requests(fixture), timeout=90)
    delayed = wait_for_job(api, job_id, "waiting")
    assert (datetime.fromisoformat(delayed["notBefore"]) - datetime.fromisoformat(delayed["updatedAt"])).total_seconds() >= 5
    assert current_snapshot(api, source_id) == previous
    assert members(api, source_id) == {BASELINE}
    assert [item["id"] for item in snapshot_items(api, source_id)] == [previous], "staged snapshot was visible"
    return {"sourceId": source_id, "jobId": job_id, "baseline": previous}


def qualify_evidence_access(api, path):
    reader = Client(api.base_url, os.environ.get("CATALOG_FUNCTIONAL_READER_TOKEN", "local-reader"))
    other = Client(api.base_url, os.environ.get("CATALOG_FUNCTIONAL_OTHER_TENANT_TOKEN", "other-tenant-admin"))
    cases = (
        (Client(api.base_url), path, 401, "UNAUTHENTICATED"),
        (reader, path, 403, "FORBIDDEN"),
        (other, path, 404, "NOT_FOUND"),
        (api, "/api/v1/federation/snapshots/00000000-0000-7000-8000-00000000ffff/retrievals", 404, "NOT_FOUND"),
        (api, "/api/v1/federation/snapshots/invalid-id/retrievals", 400, "INVALID_ARGUMENT"),
        (api, path + "?limit=1", 400, "INVALID_ARGUMENT"),
    )
    for caller, route, status, code in cases:
        problem, _ = caller.request("GET", route, expected=(status,))
        assert problem["code"] == code and "items" not in problem


def check_completed_snapshot(snapshot, history, retrievals):
    assert snapshot["state"] == "complete" and snapshot["enumerationComplete"] and snapshot["memberCount"] == ENTRIES
    assert snapshot["reconcileCurrentView"] and not snapshot["withdrawalAuthority"]
    assert len(retrievals) == ENTRIES // 100 and snapshot["retrievals"] == retrievals[:32]
    assert history["retrievals"] == retrievals[:32], "history exceeded the inline evidence limit"
    for page, item in enumerate(retrievals):
        url = f"{SELECTED_URL}?pageSize=100"
        if page:
            url += f"&pageToken=fixture-page-{page}"
        digest = "sha256:" + hashlib.sha256(url.encode()).hexdigest()
        assert item["requestedUrlDigest"] == item["finalUrlDigest"] == digest, ("unexpected Registry page", page)
        assert item["status"] == 200 and item["receivedBody"] is True and item["reused"] is False, (
            "expected the accepted Registry response", page
        )
        assert item.get("representationDigest"), ("missing Registry page digest", page)
    pages = [item["representationDigest"] for item in retrievals]
    fingerprint = hashlib.sha256("\0".join(["registry-list-snapshot-v1", *pages]).encode())
    assert snapshot["bodyDigest"] == history["bodyDigest"] == "sha256:" + fingerprint.hexdigest(), (
        "Registry body digest does not match the ordered page digests"
    )


def finish(api, fixture, state):
    source_id = state["sourceId"]
    assert current_snapshot(api, source_id) == state["baseline"], "restart exposed private staged results"
    assert members(api, source_id) == {BASELINE}
    set_mode(fixture, "release")
    job = wait_for_job(api, state["jobId"], "succeeded")
    with no_registry_requests(fixture):
        snapshot_id = current_snapshot(api, source_id)
        snapshot, _ = api.request("GET", f"/api/v1/federation/snapshots/{snapshot_id}")
        assert job["result"]["snapshotId"] == snapshot_id and job["progress"] == 100
        evidence_path = f"/api/v1/federation/snapshots/{snapshot_id}/retrievals"
        qualify_evidence_access(api, evidence_path)
        all_evidence, _ = api.request("GET", evidence_path)
        history = next(item for item in snapshot_items(api, source_id) if item["id"] == snapshot_id)
    retrievals = all_evidence["items"]
    check_completed_snapshot(snapshot, history, retrievals)
    counts = collections.Counter(requests(fixture))
    assert set(counts) == set(range(ENTRIES // 100))
    assert all(count == 1 for page, count in counts.items() if page != BARRIER), "worker reread a saved page"
    assert counts[BARRIER] >= 2, "worker did not resume at the barrier"
    expected = {f"{PREFIX}{index:05d}" for index in range(ENTRIES)}
    assert members(api, source_id) == expected
    comparison_path = f"/api/v1/federation/snapshots/{state['baseline']}/comparison"
    problem, _ = api.request("GET", f"{comparison_path}?otherSnapshotId={snapshot_id}", expected=(412,))
    assert problem["code"] == "PRECONDITION_FAILED" and "items" not in problem
    indexed_query = urlencode({"identifier": f"{PREFIX}{ENTRIES - 1:05d}", "versionPresent": "false"})
    indexed, _ = api.request("GET", "/api/v1/catalog/indexed-record?" + indexed_query)
    assert indexed["indexed"]["sourceIds"] == [source_id]
    preview, _ = api.request("POST", f"/api/v1/federation/sources/{source_id}/change-previews",
                             {"intent": "remove"}, (200,), {"Idempotency-Key": key("large-remove-preview")})
    assert preview["currentMatched"] == ENTRIES and preview["excludedObservations"] == ENTRIES
    for mode, expected_requests in (("overflow", [0]), ("duplicate", [0, 1]), ("expired", [0, 1]),
                                    ("inconsistent", [0, 1]), ("repeat-token", [0, 1]), ("malformed", [0, 1]),
                                    ("throttle", [0] * 5), ("retry-beyond-run", [0]),
                                    ("redirect", [0]), ("context-required", [0]), ("oversize", [0])):
        set_mode(fixture, mode)
        failed = wait_for_job(api, queue(api, source_id, f"large-{mode}"), "failure")
        assert requests(fixture) == expected_requests, (mode, requests(fixture))
        if mode in ("throttle", "retry-beyond-run", "oversize"):
            assert failed["failureClass"] == "invalid_input" and failed["attempt"] == len(expected_requests) < failed["attemptLimit"]
        assert current_snapshot(api, source_id) == snapshot_id, f"{mode} run replaced the complete inventory"
        assert {item["id"] for item in snapshot_items(api, source_id)} == {state["baseline"], snapshot_id}

    set_mode(fixture, "hold")
    cancelled_id = queue(api, source_id, "large-cancel")
    wait_until("local Registry cancellation barrier", lambda: BARRIER in requests(fixture), timeout=90)
    api.request("POST", f"/api/v1/jobs/{cancelled_id}:cancel", {"reason": "Cancel the owned staged traversal"},
                (200,), {"Idempotency-Key": key("large-cancel")})
    wait_for_job(api, cancelled_id, "cancelled")
    assert current_snapshot(api, source_id) == snapshot_id
    assert members(api, source_id) == expected

    source_path = f"/api/v1/federation/sources/{source_id}"
    set_mode(fixture, "revise")
    stale_id = queue(api, source_id, "large-stale-revision")
    wait_until("local Registry revision barrier", lambda: BARRIER in requests(fixture), timeout=90)
    wait_for_job(api, stale_id, "waiting")
    prior, _ = api.request("GET", source_path)
    tested, _ = api.request("POST", source_path + ":test", {}, headers={
        "Idempotency-Key": key("large-refreshed-approval"), "If-Match": f'"rev-{prior["revision"]}"',
    })
    assert tested["status"] == "succeeded" and tested["sourceRevision"] == prior["revision"] + 1
    stranded = wait_for_job(api, stale_id, "failure")
    assert stranded["failureClass"] == "invalid_input"
    assert requests(fixture) == list(range(BARRIER + 1))
    assert current_snapshot(api, source_id) == snapshot_id
    assert members(api, source_id) == expected

    preview, _ = api.request("POST", source_path + "/change-previews", {"intent": "remove"},
                             headers={"Idempotency-Key": key("large-final-remove-preview")})
    assert preview["currentMatched"] == preview["excludedObservations"] == ENTRIES
    api.request("POST", source_path + ":remove",
                {"changePreviewDigest": preview["digest"], "reason": "Remove the owned Registry at the inventory ceiling"},
                (204,), {"Idempotency-Key": key("large-final-remove"), "If-Match": f'"rev-{tested["sourceRevision"]}"'})
    with no_registry_requests(fixture):
        retained, _ = api.request("GET", evidence_path)
    assert retained["items"] == retrievals, "source removal affected immutable retrieval evidence"
    print(f"Registry synchronized {ENTRIES} entries across {len(counts)} pages after worker replacement")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--base-url", required=True)
    parser.add_argument("--fixture-url", required=True)
    parser.add_argument("--ca-file", required=True)
    parser.add_argument("--state", required=True, type=Path)
    parser.add_argument("phase", choices=("begin", "finish"))
    args = parser.parse_args()
    api = Client(args.base_url, os.environ.get("CATALOG_FUNCTIONAL_ADMIN_TOKEN", "local-admin"))
    fixture = Client(args.fixture_url, ssl_context=fixture_tls_context(args.ca_file), catalog=False)
    if args.phase == "begin":
        args.state.write_text(json.dumps(begin(api, fixture)), encoding="utf-8")
    else:
        finish(api, fixture, json.loads(args.state.read_text(encoding="utf-8")))


if __name__ == "__main__":
    main()
