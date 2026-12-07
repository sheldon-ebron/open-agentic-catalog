"""Prepare and observe the fixed, invocation-owned two-tenant trial."""

import json
import re
import stat


PRIMARY = "00000000-0000-7000-8000-000000000001"
SECONDARY = "00000000-0000-7000-8000-000000000002"
PRESSURE_HOSTS = ("api", "api-pressure-two", "api-pressure-three")
QUIET_HOST = "api-primary"
ITEMS = 1000
PRESSURE_RATE = 100
IN_FLIGHT = 32


def configure(value):
    value["database"]["maxConnections"] = 2
    value["worker"]["concurrency"] = 1
    for host in (*PRESSURE_HOSTS[1:], QUIET_HOST):
        value["discovery"]["hosts"].append({
            "host": host, "tenantId": PRIMARY if host == QUIET_HOST else SECONDARY,
            "mode": "anonymous", "publisherDomain": "catalog.example.com",
        })


def policy_profiles(subnets):
    return [
        {"name": name, "origins": [f"http://{host}:8080" for host in hosts],
         "addressRanges": [subnets["default"]], "assignedTenantIds": [tenant], "transportRef": "direct"}
        for name, hosts, tenant in (("compose-catalogs", PRESSURE_HOSTS, PRIMARY),
                                    ("competition-quiet", (QUIET_HOST,), SECONDARY))
    ]


def private_release(journey, smoke, tenant):
    """Create an independent tenant-visible release with a common Search term."""
    contributor, reviewer, operator = (tenant + "-" + role for role in ("contributor", "reviewer", "admin"))
    sample = smoke["resources"][0]
    original, _ = journey.request("GET", "/catalog-listings/" + sample["listingId"], token=contributor)
    template, _ = journey.request("GET", "/listing-revisions/" + original["candidateRevisionId"], token=contributor)
    resource, _ = journey.command("/resources", {
        "namespaceId": original["namespaceId"], "kind": "skill",
        "canonicalIdentifier": f"urn:air:catalog.example.com:competition:{tenant}-probe",
    }, tenant + "-private-resource", token=contributor)
    version, _ = journey.command("/resources/" + resource["id"] + "/versions", {
        "version": "1.0.0", "representations": [{
            "role": "primary", "mediaType": "application/agent-skills+md",
            "content": "---\nname: competition-probe\ndescription: Tenant progress fixture.\n---\n# Instructions\nRead fixture metadata.\n",
        }],
    }, tenant + "-private-version", token=contributor)
    listing, headers = journey.command("/catalog-listings", {
        "namespaceId": original["namespaceId"], "resourceId": resource["id"],
    }, tenant + "-private-listing", token=contributor)
    path = "/catalog-listings/" + listing["id"]
    body = {"versionRevisionId": version["revision"]["id"], "publisherId": template["publisherId"],
            "displayName": "Competitionprobe", "description": "Owned tenant progress check.",
            "license": "Apache-2.0", "visibility": "tenant"}
    _, headers = journey.command(path + "/revisions", body, tenant + "-private-revision", headers["ETag"], contributor)
    submission, review = journey.command(path + "/submissions", {}, tenant + "-private-submit", token=contributor)
    journey.command("/review-submissions/" + submission["id"] + ":approve", {
        "reason": "Independent fixture review",
    }, tenant + "-private-approve", review["ETag"], reviewer, 200)
    published, _ = journey.command(path + ":publish", {"submissionId": submission["id"]},
                                   tenant + "-private-publish", headers["ETag"], tenant + "-publisher")
    current, _ = journey.request("GET", path, token=operator)
    if current["currentReleaseId"] != published["release"]["id"]:
        raise journey.failure("competition-private-release-mismatch")
    return {"release": current["currentReleaseId"], "listing": current["id"], "edit": body}


def source(journey, host, tenant, publisher, profile):
    snapshot, headers = journey.command("/publication/snapshots", {"host": host}, host + "-snapshot", token=publisher)
    journey.command("/publication/snapshots/" + snapshot["id"] + ":activate", {
        "host": host, "reason": "Expose owned public fixture entries",
    }, host + "-activate", headers["ETag"], publisher, 200)
    inspection, _ = journey.command("/federation/source-inspections", {
        "url": f"http://{host}:8080/.well-known/ard.json", "networkProfile": profile,
    }, host + "-inspect", token=tenant)
    value, _ = journey.command("/federation/sources", {
        "inspectionId": inspection["id"], "displayName": host, "retrievalMode": "indexed",
        "scope": {"kinds": ["agent", "mcp_server", "skill"]}, "updateMode": "manual_review",
        "networkProfile": profile, "reason": "Approve the owned public fixture",
    }, host + "-source", token=tenant)
    return {"id": value["id"], "revision": value["revision"]}


def prepare(journey, primary, secondary, worker, rate):
    fixtures = {name: private_release(journey, data, name)
                for name, data in (("local", primary), ("second", secondary))}
    return {
        "api": journey.api, "worker": worker, "runId": journey.run_id, "rate": rate,
        "inFlight": IN_FLIGHT, "pressurePopulation": ITEMS - 3,
        "primaryRelease": fixtures["local"]["release"], "quietRelease": fixtures["second"]["release"],
        "quietListing": fixtures["second"]["listing"], "edit": fixtures["second"]["edit"],
        "quietSource": source(journey, QUIET_HOST, "second-admin", "local-publisher", "competition-quiet"),
        "pressureSources": [source(journey, host, "local-admin", "second-publisher", "compose-catalogs")
                            for host in PRESSURE_HOSTS],
        "quietMembers": sorted(item["identifier"] for item in primary["resources"]),
        "pressureMembers": sorted(item["identifier"] for item in secondary["resources"]),
    }


def execute(local, binary, directory, profile, environment, report):
    inputs = directory / "competition-input.json"
    output = directory / "competition-workload.json"
    if output.exists() or output.is_symlink():
        raise local.Failure("competition-report-already-exists")
    local.safety.write_document(inputs, profile)
    try:
        try:
            local.command([str(binary), "tenant-overload", str(inputs), str(output)], environment, 110)
            succeeded = True
        except local.Failure:
            succeeded = False
        if not output.is_file() or output.is_symlink() or output.stat().st_mode & 0o077:
            raise local.Failure("competition-report-missing-or-unsafe")
        if not stat.S_ISREG(output.stat().st_mode) or output.stat().st_size > 512 << 10:
            raise local.Failure("competition-report-out-of-bounds")
        result = local.safety.read_document(output)
        report["competition"] = result
        if (type(result) is not dict or result.get("version") != 2 or result.get("runId") != profile["runId"]
                or result.get("rate") != profile["rate"]):
            raise local.Failure("competition-report-identity")
        if not succeeded or result.get("status") != "passed":
            return False
        local.command([str(binary), "tenant-overload-verify", str(inputs), str(output)], environment, 10)
        return True
    finally:
        inputs.unlink()


def database_continuity(local, compose, environment, before=None):
    """Use only the fixture owner. Retain the process timestamp and role counts."""
    query = """BEGIN READ ONLY; SET LOCAL statement_timeout='2s';
SELECT json_build_object('postmasterStart', pg_postmaster_start_time(), 'idleInTransaction',
  (SELECT count(*) FROM pg_stat_activity WHERE datname=current_database()
   AND usename IN ('catalog_api','catalog_worker') AND state LIKE 'idle in transaction%'));
COMMIT;"""
    raw = local.command(compose + ["exec", "-T", "postgres", "psql", "-X", "-qAt", "-v", "ON_ERROR_STOP=1",
                                   "-U", "catalog", "-d", "catalog", "-c", query], environment, 5, True)
    value = json.loads(raw)
    if (set(value) != {"postmasterStart", "idleInTransaction"} or type(value["idleInTransaction"]) is not int
            or value["idleInTransaction"] != 0 or not re.fullmatch(r"[0-9T:.+-]{20,40}", value["postmasterStart"])
            or before is not None and value["postmasterStart"] != before["postmasterStart"]):
        raise local.Failure("competition-database-continuity-or-transaction")
    return value
