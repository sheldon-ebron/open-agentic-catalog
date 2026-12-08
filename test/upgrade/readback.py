"""Read one retained release through the actual shipped and candidate clients."""

import argparse
import hashlib
import http.client
import ipaddress
import json
import os
from pathlib import Path
import subprocess
from urllib.parse import urlsplit


def require(condition, reason):
    if not condition:
        raise ValueError(reason)


def raw_get(origin, path, headers=None, status=200):
    address = urlsplit(origin)
    require(address.scheme == "http" and address.hostname and ipaddress.ip_address(address.hostname).is_loopback
            and address.username is None and address.password is None and address.path in ("", "/")
            and not address.query and not address.fragment, "expected an owned loopback HTTP origin")
    connection = http.client.HTTPConnection(address.hostname, address.port, timeout=15)
    try:
        connection.request("GET", path, headers=headers or {})
        response = connection.getresponse()
        require(response.status == status, f"{path}: expected HTTP {status}, received {response.status}")
        body = response.read(8 * 1024 * 1024 + 1)
        require(len(body) <= 8 * 1024 * 1024, "oversized fixture response")
        return body, response.getheader("ETag")
    finally:
        connection.close()


def run_cli(binary, command, origin, token=None):
    environment = {"PATH": os.defpath}
    if token:
        environment["CATALOG_REMOTE_TOKEN"] = token
    result = subprocess.run([binary, *command, "--base-url", origin], capture_output=True, timeout=45, env=environment)
    require(result.returncode == 0, f"{Path(binary).name} {' '.join(command[:2])} exited {result.returncode}")
    value = json.loads(result.stdout)
    require(value["meta"]["requestId"], "CLI response missing request identity")
    return value


def record_identity(record, seeded):
    resource, version, listing, release = (record[k] for k in ("resource", "version", "listing", "release"))
    revision, listing_revision, evidence = (record[k] for k in ("versionRevision", "listingRevision", "evidence"))
    require(resource["id"] == seeded["resourceId"] == version["resourceId"] == listing["resourceId"]
            and resource["canonicalIdentifier"] == seeded["identifier"], "wrong published Resource")
    require(listing["id"] == seeded["listingId"] == release["listingId"] == listing_revision["listingId"]
            and release["id"] == seeded["releaseId"] == listing["currentReleaseId"], "wrong Listing release")
    require(version["id"] and revision["resourceVersionId"] == version["id"] and version["version"]
            and revision["id"] == release["versionRevisionId"] == listing_revision["versionRevisionId"]
            and listing_revision["id"] == release["listingRevisionId"],
            "wrong retained revision")
    require(evidence["id"] and revision["evidenceSetId"] == evidence["id"] and evidence["digest"] and release["submissionId"], "missing release evidence")
    require(revision["contentSetDigest"] and revision["contentSetDigest"] == evidence["subjectDigest"], "evidence describes different revision content")
    return {"identifier": seeded["identifier"], "resourceId": resource["id"], "version": version["version"],
            "versionId": version["id"], "versionRevisionId": revision["id"], "listingId": listing["id"],
            "listingRevisionId": listing_revision["id"], "submissionId": release["submissionId"],
            "releaseId": release["id"], "evidenceId": evidence["id"], "evidenceDigest": evidence["digest"],
            "contentSetDigest": revision["contentSetDigest"]}


def check_page(page, private, identity):
    items = page["items"]
    require(isinstance(items, list) and page.get("total") == len(items) and not page.get("pageToken"),
            "incomplete ARD List page")
    check_release_entries(items, private, identity, "ARD List")


def check_release_entries(items, private, identity, surface):
    require(isinstance(items, list), f"{surface} did not return an entry array")
    matches = [item for item in items if item["identifier"] == identity["identifier"]]
    require(len(matches) == 1 and matches[0].get("version") == identity["version"], f"{surface} changed the published identifier or version")
    require(all(item["identifier"] != private for item in items), f"{surface} disclosed the private draft")
    return matches[0]


def check_manifests(ard, ai_catalog, private, identity):
    entry = check_release_entries(ard["entries"], private, identity, "ARD manifest")
    require(entry.get("@id") == identity["identifier"], "ARD @id differs from the published identifier")
    require(ai_catalog.get("specVersion") == "1.0", "AI Catalog changed the pinned wire version")
    check_release_entries(ai_catalog["entries"], private, identity, "AI Catalog")


def active_snapshot(overview, host, seed, build):
    rows = [row for row in overview["hosts"] if row["host"] == host]
    require(len(rows) == 1 and rows[0]["mode"] == "anonymous" and rows[0]["status"] == "recorded"
            and rows[0]["mismatches"] == [], "publication host is missing or mismatched")
    active = rows[0]["active"]
    require(active["id"] == seed["snapshotId"] and active["etag"] == seed["snapshotEtag"] and active["generation"] > 0,
            "active snapshot differs from the seeded publication")
    require(active["host"] == host and active["audience"] == "anonymous" and active["state"] == "active",
            "retained snapshot has the wrong host, audience or state")
    for profile in ("ardProfile", "aiCatalogProfile"):
        require(active[profile] and active[profile] == build[profile], f"retained {profile} differs from the serving build")
    return active


def readback(inputs, phase, origin, seed, private, baseline, token, publication_token):
    selected = inputs[phase]
    build = json.loads(raw_get(origin, "/version")[0])
    require(all(build[k] == selected[k] for k in ("version", "commit", "sourceState")), "wrong serving API")
    require(hashlib.sha256(raw_get(origin, "/openapi/control-v1.yaml")[0]).hexdigest() == selected["openapiSha256"],
            "served OpenAPI differs from phase input")
    require(seed["snapshotId"] and seed["snapshotEtag"] and private, "missing seed identities")
    seeded, = [r for r in seed["resources"] if r["kind"] == "mcp_server"]
    require(private != seeded["identifier"], "private and published identifiers coincide")
    overview = json.loads(raw_get(origin, "/api/v1/overview/publication", {"Authorization": "Bearer " + publication_token})[0])
    active = active_snapshot(overview, urlsplit(origin).hostname, seed, build)
    expected = None if phase == "released" else json.loads(baseline.read_text())
    manifest_bytes, etag = raw_get(origin, "/.well-known/ard.json")
    require(etag == seed["snapshotEtag"], "served manifest ETag differs from released snapshot")
    validation_etag = etag if expected is None else expected["etag"]
    unchanged, _ = raw_get(origin, "/.well-known/ard.json", {"If-None-Match": validation_etag}, status=304)
    require(unchanged == b"", "conditional manifest returned bytes")
    ai_bytes, ai_etag = raw_get(origin, "/.well-known/ai-catalog.json")
    require(ai_etag, "AI Catalog response omitted its validator")
    ai_validation_etag = ai_etag if expected is None else expected["aiCatalogEtag"]
    unchanged_ai, _ = raw_get(origin, "/.well-known/ai-catalog.json", {"If-None-Match": ai_validation_etag}, status=304)
    require(unchanged_ai == b"", "conditional AI Catalog returned bytes")
    ard, ai_catalog = json.loads(manifest_bytes), json.loads(ai_bytes)
    result = {}
    for name in (("released",) if phase == "released" else ("released", "candidate")):
        client = inputs[name]
        binary = Path(client["cli"])
        with binary.open("rb") as stream:
            require(hashlib.file_digest(stream, "sha256").hexdigest() == client["cliSha256"], "CLI checksum changed")
        record = run_cli(binary, ["remote", "record", "--id", seeded["releaseId"]], origin, token)["data"]
        identity = record_identity(record, seeded)
        check_manifests(ard, ai_catalog, private, identity)
        listed = run_cli(binary, ["discovery", "list", "--page-size", "100"], origin)
        check_page(listed["data"], private, identity)
        manifest = run_cli(binary, ["discovery", "manifest"], origin)
        require(manifest["meta"]["etag"] == etag and manifest["data"] == ard,
                "CLI manifest differs from HTTP read")
        observed = {"record": identity, "etag": etag, "manifestSha256": hashlib.sha256(manifest_bytes).hexdigest(),
                    "aiCatalogEtag": ai_etag, "aiCatalogSha256": hashlib.sha256(ai_bytes).hexdigest(),
                    "snapshotId": active["id"], "generation": active["generation"], "host": active["host"],
                    "audience": active["audience"], "ardProfile": active["ardProfile"], "aiCatalogProfile": active["aiCatalogProfile"]}
        if phase == "released":
            with baseline.open("x") as output:
                json.dump({**observed, "privateIdentifier": private}, output)
        else:
            require({**observed, "privateIdentifier": private} == expected, f"{name} client readback differs from released baseline")
        result[name] = {**observed, "cliSha256": client["cliSha256"], "listCount": len(listed["data"]["items"])}
    return result


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--inputs", type=Path, required=True)
    parser.add_argument("--phase", choices=("released", "candidate"), required=True)
    parser.add_argument("--base-url", required=True)
    parser.add_argument("--seed", type=Path, required=True)
    parser.add_argument("--private-identifier", required=True)
    parser.add_argument("--baseline", type=Path, required=True)
    args = parser.parse_args()
    os.umask(0o077)
    print(json.dumps(readback(json.loads(args.inputs.read_text()), args.phase, args.base_url,
                              json.loads(args.seed.read_text()), args.private_identifier,
                              args.baseline, os.environ["CATALOG_REMOTE_TOKEN"], os.environ["CATALOG_UPGRADE_PUBLICATION_TOKEN"])))


if __name__ == "__main__":
    main()
