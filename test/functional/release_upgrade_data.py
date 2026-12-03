"""Retained private commands and a source refresh crossing the shipped schema."""
import hashlib
import json
import uuid

from federation import Client, audit_events, check_job_completion, key, observations, sync, wait_job, wait_until
from journeys import header

PRIMARY = "00000000-0000-7000-8000-000000000001"
IDENTIFIER = "urn:air:functional.example:default:upgrade"
SOURCE = "/api/v1/federation/sources"
RESOURCES = "/api/v1/resources"


def create(api, path, body):
    return api.request("POST", path, body, (201,), {"Idempotency-Key": key("upgrade")})


def resource_body(namespace, suffix):
    return {"namespaceId": namespace, "kind": "skill", "canonicalIdentifier": "urn:air:catalog.example.com:upgrade:" + suffix}


def private_seed(base, namespace, suffix):
    admin, reader, foreign = Client(base, "local-admin"), Client(base, "local-reader"), Client(base, "other-tenant-admin")
    body = resource_body(namespace, suffix)
    denied, _ = reader.request("POST", RESOURCES, body, (403,), {"Idempotency-Key": key("ungranted")})
    assert denied["code"] == "FORBIDDEN", "create succeeded without the fixture grant"
    grant, headers = create(admin, "/api/v1/role-assignments", {
        "subject": "local-reader", "actorType": "human", "role": "contributor", "namespaceId": namespace, "reason": "Released scoped create"})
    command = {"Idempotency-Key": key("original")}
    raw, receipt = reader.request("POST", RESOURCES, body, (201,), command, decode_body=False)
    row = json.loads(raw)
    assert all(row[field] == body[field] for field in ("canonicalIdentifier", "namespaceId", "kind")) and row["tenantId"] == PRIMARY
    assert header(receipt, "Location") == RESOURCES + "/" + row["id"] and header(receipt, "ETag") == '"rev-1"'
    assert row["revision"] == 1 and header(receipt, "Idempotency-Replayed") is None
    content = ("---\nname: upgrade-" + suffix + "\ndescription: Private upgrade fixture.\nlicense: Apache-2.0\n"
               "---\n\n# Instructions\n\nRead this retained private draft.\n")
    created, _ = create(reader, RESOURCES + "/" + row["id"] + "/versions", {
        "version": "1.0.0", "representations": [{"role": "primary", "mediaType": "application/agent-skills+md", "content": content}]})
    revision = created["revision"]
    representation, = revision["representations"]
    assert representation["validationState"] == "valid" and representation["contentDigest"] == digest(content.encode())
    draft = {"versionId": created["version"]["id"], "revisionId": revision["id"],
             "artifactId": representation["artifactId"], "digest": digest(content.encode())}
    other_namespace, _ = create(foreign, "/api/v1/namespaces", {"slug": "upgrade-" + suffix, "displayName": "Other upgrade tenant"})
    other, _ = create(foreign, RESOURCES, resource_body(other_namespace["id"], suffix + "-other"))
    return {"body": body, "raw": raw, "receipt": receipt, "id": row["id"], "other": other,
            "key": command, "grant": grant["id"], "grantETag": header(headers, "ETag"), "draft": draft}


def private_reads(base, seed):
    reader, foreign = Client(base, "local-reader"), Client(base, "other-tenant-admin")
    row, response = reader.request("GET", RESOURCES + "/" + seed["id"])
    assert row["id"] == seed["id"] and row["tenantId"] == PRIMARY
    assert all(row[field] == seed["body"][field] for field in ("canonicalIdentifier", "namespaceId", "kind"))
    assert header(response, "ETag") == header(seed["receipt"], "ETag")
    draft = seed["draft"]
    version, _ = reader.request("GET", "/api/v1/resource-versions/" + draft["versionId"])
    assert (version["id"], version["resourceId"], version["version"], version["candidateRevisionId"]) == (
        draft["versionId"], row["id"], "1.0.0", draft["revisionId"])
    assert not version.get("sealedRevisionId")
    result, _ = reader.request("GET", "/api/v1/version-revisions/" + draft["revisionId"])
    revision = result["revision"]
    representation, = revision["representations"]
    assert (revision["id"], revision["resourceVersionId"], representation["artifactId"], representation["contentDigest"]) == (
        draft["revisionId"], draft["versionId"], draft["artifactId"], draft["digest"])
    raw, _ = reader.request("GET", "/api/v1/artifacts/" + draft["artifactId"] + "/content", decode_body=False)
    assert digest(raw) == draft["digest"], "private draft artifact bytes changed"
    other, _ = foreign.request("GET", RESOURCES + "/" + seed["other"]["id"])
    assert all(other[field] == seed["other"][field] for field in ("id", "canonicalIdentifier", "kind", "namespaceId", "tenantId"))
    assert other["tenantId"] != PRIMARY
    refusals = []
    for identifier in (seed["id"], str(uuid.uuid4())):
        path = RESOURCES + "/" + identifier
        problem, headers = foreign.request("GET", path, expected=(404,))
        assert problem["code"] == "NOT_FOUND" and seed["body"]["canonicalIdentifier"] not in json.dumps(problem)
        assert problem["requestId"] == header(headers, "X-Request-ID") and problem.get("instance", path) == path
        refusals.append({k: v for k, v in problem.items() if k not in ("requestId", "instance")})
    assert refusals[0] == refusals[1], "foreign and absent Resource disclosures differ"
    return {"resourceId": row["id"], "etag": header(response, "ETag"), "draft": draft,
            "foreignControlId": other["id"], "refusal": refusals[0]["code"]}


def replay(base, seed, sql):
    admin, reader = Client(base, "local-admin"), Client(base, "local-reader")
    raw, headers = reader.request("POST", RESOURCES, seed["body"], (201,), seed["key"], decode_body=False)
    assert raw == seed["raw"] and header(headers, "Idempotency-Replayed") == "true"
    assert header(headers, "X-Request-ID") and header(seed["receipt"], "X-Request-ID")
    assert header(headers, "X-Request-ID") != header(seed["receipt"], "X-Request-ID")
    for name in ("ETag", "Location"):
        assert header(headers, name) == header(seed["receipt"], name)
    different = dict(seed["body"])
    different["canonicalIdentifier"] += "-unused"
    problem, _ = reader.request("POST", RESOURCES, different, (409,), seed["key"])
    assert problem["code"] == "IDEMPOTENCY_KEY_REUSED"
    revoked, _ = admin.request("POST", "/api/v1/role-assignments/" + seed["grant"] + ":revoke",
                               {"reason": "End fixture grant"}, (200,), {"Idempotency-Key": key("revoke"), "If-Match": seed["grantETag"]})
    assert revoked["state"] == "revoked"
    raw, headers = reader.request("POST", RESOURCES, seed["body"], (403,), seed["key"], decode_body=False)
    assert json.loads(raw)["code"] == "FORBIDDEN"
    assert all(header(headers, field) is None for field in ("Idempotency-Replayed", "Location", "ETag")), "revoked replay disclosed receipt headers"
    assert seed["id"].encode() not in raw and seed["body"]["canonicalIdentifier"].encode() not in raw
    counts = sql("""
        WITH audits AS (SELECT after_digest FROM audit_events WHERE tenant_id=:'tenant' AND target_type='resource'
                        AND target_id=:'id' AND action='resource.created'),
             events AS (SELECT data FROM outbox_events WHERE tenant_id=:'tenant' AND subject=:'id'
                         AND event_type='com.open.agentic.catalog.resource.created.v1')
        SELECT (SELECT count(*) FROM resources WHERE tenant_id=:'tenant' AND canonical_identifier=:'original'),
               (SELECT count(*) FROM resources WHERE tenant_id=:'tenant' AND canonical_identifier=:'unused'),
               (SELECT count(*) FROM audits), (SELECT count(*) FROM events),
               (SELECT count(*) FROM events, audits WHERE events.data = jsonb_build_object(
                   'action','resource.created','targetType','resource','targetId',:'id','digest',audits.after_digest));
    """, tenant=PRIMARY, original=seed["body"]["canonicalIdentifier"], unused=different["canonicalIdentifier"], id=seed["id"])
    assert counts == "1|0|1|1|1", "replay changed the original action or its outbox reference, or created the refused Resource"
    return {"status": 201, "location": header(seed["receipt"], "Location"), "etag": header(seed["receipt"], "ETag"),
            "conflictingRequest": problem["code"], "revokedRequest": json.loads(raw)["code"], "creates": 1, "auditEvents": 1, "outboxEvents": 1}


def connect(api, path, display, nested=False):
    inspected, _ = create(api, "/api/v1/federation/source-inspections",
                          {"url": "https://federation-fixture:8443" + path, "networkProfile": "functional-fixture"})
    body = {"inspectionId": inspected["id"], "displayName": display, "scope": {"kinds": ["agent"]},
            "retrievalMode": "indexed", "updateMode": "manual_review", "networkProfile": "functional-fixture", "reason": "Qualify a release upgrade"}
    if nested:
        body["nesting"] = {"enabled": True, "maxDepth": 1}
    return create(api, SOURCE, body)[0]


def indexed(api, tag):
    page, _ = api.request("POST", "/api/v1/catalog/search", {"origins": ["indexed"], "tags": [tag], "limit": 10})
    assert not page["partial"] and not page.get("nextCursor"), "incomplete indexed search"
    return [item for item in page["items"] if item["identifier"] == IDENTIFIER]


def digest(raw):
    return "sha256:" + hashlib.sha256(raw).hexdigest()


def observation(api, peer, source, snapshot_id, tags):
    snapshot = api.request("GET", "/api/v1/federation/snapshots/" + snapshot_id)[0]
    assert (snapshot["id"], snapshot["state"], snapshot["sourceId"], snapshot["sourceRevision"], snapshot["memberCount"]) == (
        snapshot_id, "complete", source["id"], source["revision"], 1)
    assert snapshot["enumerationComplete"]
    row, = observations(api, source["id"])
    assert row["identifier"] == IDENTIFIER and row["version"] == "1.0.0"
    path = "/api/v1/observations/" + row["id"]
    raw = api.request("GET", path + "/raw", decode_body=False)[0]
    feed = peer.request("GET", "/upgrade/entries.json", decode_body=False)[0]
    assert json.loads(raw)["tags"] == tags and raw in feed
    member, = json.loads(feed)["entries"]
    assert json.loads(raw) == member
    occurrences = api.request("GET", path + "/occurrences?limit=10")[0]
    assert not occurrences.get("nextCursor")
    occurrence, = [value for value in occurrences["items"] if value["snapshotId"] == snapshot_id]
    assert (occurrence["observationId"], occurrence["sourceId"], occurrence["sourceRevision"], occurrence["entryLocation"]) == (
        row["id"], source["id"], source["revision"], "/entries/0")
    assert occurrence["exactEntryDigest"] == row["exactEntryDigest"] == digest(raw)
    assert occurrence["retrievalDigest"] == digest(feed)
    assert occurrence["evidenceComplete"] and occurrence["normalizedEntryDigest"] == row["normalizedEntryDigest"]
    result, = indexed(api, tags[0])
    assert result["version"] == "1.0.0" and result["tags"] == [tags[0]]
    assert result["indexed"]["sourceIds"] == [source["id"]] and result["indexed"]["normalizedEntryDigest"] == row["normalizedEntryDigest"]
    return {"id": row["id"], "snapshot": snapshot_id, "exactDigest": digest(raw), "digest": row["normalizedEntryDigest"], "occurrence": occurrence}


def enqueue_held_sync(api, source, completed_id, held_id):
    second = sync(api, source["id"], source["revision"], "target")
    job_id = second["job"]["id"]
    assert second["existing"] is False and len({completed_id, held_id, job_id}) == 3
    job = api.request("GET", "/api/v1/jobs/" + job_id)[0]
    assert (job["id"], job["tenantId"], job["kind"], job["state"], job["attempt"]) == (job_id, source["tenantId"], "source.sync", "queued", 0)
    return job_id


def seed_sync(api, peer):
    source = connect(api, "/upgrade/root.json", "Upgrade feed", True)
    holding = connect(api, "/pressure/0/.well-known/ard.json", "Occupied worker slot")
    first = sync(api, source["id"], source["revision"], "initial")
    assert first["existing"] is False
    completed = wait_job(api, first["job"]["id"], {"succeeded"})
    assert completed["id"] == first["job"]["id"]
    before = observation(api, peer, source, completed["result"]["snapshotId"], ["before-upgrade"])
    peer.request("POST", "/pressure/arm", expected=(204,))
    hold = sync(api, holding["id"], holding["revision"], "hold")
    assert hold["existing"] is False
    wait_until("worker waiting on owned peer", lambda: peer.request("GET", "/pressure/state")[0]["active"] == 1)
    held = api.request("GET", "/api/v1/jobs/" + hold["job"]["id"])[0]
    assert held["id"] == hold["job"]["id"] and held["state"] == "running"
    job_id = enqueue_held_sync(api, source, completed["id"], held["id"])
    return {"source": source, "before": before, "job": job_id, "tenant": source["tenantId"], "holdingJob": held["id"]}


def verify_upgraded_interval(api, source):
    path = SOURCE + "/" + source["id"]
    legacy, headers = api.request("GET", path)
    inherited, _ = api.request("GET", path + "?includeSyncInterval=true")
    policy = api.request("GET", "/api/v1/tenant-settings")[0]
    assert inherited["revision"] == legacy["revision"] == source["revision"] and inherited["id"] == source["id"]
    assert "syncInterval" not in inherited and inherited["effectiveSyncInterval"] == policy["effective"]["automaticSourceSyncInterval"]
    preview, _ = api.request("POST", path + "/change-previews", {"intent": "update", "syncInterval": "6h"},
                             headers={"Idempotency-Key": key("interval-preview")})
    changed, _ = api.request("PATCH", path, {"syncInterval": "360m", "changePreviewDigest": preview["digest"], "reason": "Set upgraded source interval"},
                             headers={"Idempotency-Key": key("interval-patch"), "If-Match": header(headers, "ETag")})
    assert changed["revision"] == source["revision"] + 1 and "syncInterval" not in changed
    updated = api.request("GET", path + "?includeSyncInterval=true")[0]
    assert updated["revision"] == changed["revision"] and updated["syncInterval"] == updated["effectiveSyncInterval"] == "6h0m0s"
    return {"revision": updated["revision"], "effectiveSyncInterval": updated["effectiveSyncInterval"]}


def finish_sync(api, peer, state, sql):
    done = wait_job(api, state["job"], {"succeeded"})
    assert (done["id"], done["tenantId"], done["kind"], done["attempt"]) == (state["job"], state["tenant"], "source.sync", 1)
    check_job_completion(audit_events(api, "source.sync.completed"), done)
    snapshot = done["result"]["snapshotId"]
    assert snapshot != state["before"]["snapshot"]
    after = observation(api, peer, state["source"], snapshot, ["after-upgrade", "é" * 81])
    current = api.request("GET", SOURCE + "/" + state["source"]["id"])[0]
    assert current["lastCompleteSnapshotId"] == snapshot
    assert after["digest"] != state["before"]["digest"] and after["id"] != state["before"]["id"]
    old_path = "/api/v1/observations/" + state["before"]["id"]
    assert digest(api.request("GET", old_path + "/raw", decode_body=False)[0]) == state["before"]["exactDigest"]
    assert state["before"]["occurrence"] in api.request("GET", old_path + "/occurrences?limit=10")[0]["items"]
    assert not indexed(api, "before-upgrade")
    assert sql("SELECT array_to_json(search_tags) FROM observations WHERE tenant_id=:'tenant' AND id=:'id';",
               tenant=state["tenant"], id=after["id"]) == '["after-upgrade"]'
    return {"intervalAfterUpgrade": verify_upgraded_interval(api, current), "jobId": done["id"], "sourceId": current["id"], "sourceRevision": current["revision"], "snapshotId": snapshot,
            "originalSnapshotId": state["before"]["snapshot"], "normalizedEntryDigest": after["digest"], "attempt": done["attempt"]}
