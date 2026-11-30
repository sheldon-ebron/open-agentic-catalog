"""Verify the reader's indexed artwork against two retained override revisions."""

import base64
import hashlib
from pathlib import Path
from urllib.parse import urlencode

from federation import Client, key
from journeys import header


def indexed_target(entry):
    assert entry["type"] == "indexed"
    target = {name: entry[name] for name in ("identifier", "kind", "versionPresent")}
    if entry["versionPresent"]:
        target["version"] = entry.get("version", "")
    return dict(target, sourceId=entry["indexed"]["presentationSourceId"],
                presentationGeneration=entry["indexed"]["presentationGeneration"])


class RecoveryArtwork:
    def __init__(self, journey):
        self.admin = journey.api
        self.reader = Client(journey.base, "local-reader")
        member = journey.sync_member
        identity = {"identifier": member["identifier"], "versionPresent": str(member["versionPresent"]).lower()}
        if member["versionPresent"]:
            identity["version"] = member.get("version", "")
        self.indexed_path = "/api/v1/catalog/indexed-record?" + urlencode(identity)
        entry, _ = self.reader.request("GET", self.indexed_path)
        self.target = indexed_target(entry)
        assert self.target["sourceId"] == member["sourceId"] == journey.source_id
        assert all(self.target[field] == member[field] for field in ("identifier", "kind", "versionPresent"))
        assert self.target.get("version", "") == member.get("version", "")
        self.path = "/api/v1/federation/sources/" + journey.source_id + "/artwork"
        query = urlencode(dict(identity, kind=self.target["kind"], presentationGeneration=self.target["presentationGeneration"]))
        self.head_path = self.path + "?" + query
        self.history_path = self.path + "/history?" + query + "&limit=1"
        self.read_body = {"origin": "indexed", "target": self.target, "slot": "icon"}
        self.png = (Path(__file__).parent / "fixture/testdata/recovery-icon.png").read_bytes()

    def edit(self, icon, etag=None, status=200):
        headers = {"Idempotency-Key": key("artwork")}
        if etag:
            headers["If-Match"] = etag
        body = {"target": self.target, "icon": icon, "screenshots": {"mode": "inherit"},
                "reason": "Check restored indexed artwork"}
        value, response_headers = self.admin.request("POST", self.path, body, (status,), headers)
        if status == 200:
            assert value["target"] == self.target and value["screenshots"] == body["screenshots"]
        return value, response_headers

    def seed(self):
        self.first, created_headers = self.edit({"mode": "suppress"})
        head, headers = self.admin.request("GET", self.head_path)
        self.first_etag = header(headers, "ETag")
        assert head == self.first and self.first_etag == header(created_headers, "ETag") == '"rev-1"'
        assert head["revision"] == 1 and head["icon"] == {"mode": "suppress"}
        asset = {"url": "https://federation-fixture:8443/artwork/recovery-icon.png", "alt": "Synthetic recovery icon",
                 "rights": {"basis": "owned", "attribution": "Catalog test fixture"}}
        self.second, headers = self.edit({"mode": "replace", "asset": asset}, self.first_etag)
        self.second_etag = header(headers, "ETag")
        assert self.second_etag == '"rev-2"' and self.second["revision"] == 2 and self.second["id"] != self.first["id"]
        assert self.second["icon"]["mode"] == "replace"
        sealed = self.second["icon"]["asset"]
        assert all(sealed[field] == expected for field, expected in asset.items())
        assert sealed["digest"] == "sha256:" + hashlib.sha256(self.png).hexdigest()
        self.verify_retained()

    def verify_indexed_icon(self, expected):
        entry, _ = self.reader.request("GET", self.indexed_path)
        assert indexed_target(entry) == self.target, "indexed lookup returned a different artwork target"
        artwork = entry.get("artwork", {})
        assert artwork.get("descriptor", {}).get("icon") == expected, "wrong icon in reader's indexed record"
        if expected is not None:
            assert artwork["iconSource"] == "local_override" and not artwork.get("mutableIcon", False)

    def verify_retained(self):
        head, headers = self.admin.request("GET", self.head_path)
        assert head == self.second and header(headers, "ETag") == self.second_etag, "wrong restored artwork head"
        first_page, _ = self.admin.request("GET", self.history_path)
        assert first_page["items"] == [self.first] and first_page.get("nextCursor"), "wrong first artwork revision"
        second_page, _ = self.admin.request("GET", self.history_path + "&" + urlencode({"cursor": first_page["nextCursor"]}))
        assert second_page["items"] == [self.second] and not second_page.get("nextCursor"), "wrong second artwork revision"
        self.verify_indexed_icon(self.second["icon"]["asset"])
        raw, headers = self.reader.request("POST", "/api/v1/artwork/read", self.read_body, decode_body=False)
        digest = base64.b64encode(hashlib.sha256(self.png).digest()).decode("ascii")
        assert raw == self.png and header(headers, "Content-Digest") == f"sha-256=:{digest}:", "wrong indexed artwork bytes"
        assert header(headers, "Content-Type") == "image/png" and header(headers, "X-Content-Type-Options") == "nosniff"
        assert header(headers, "Cache-Control") == "no-store"

    def suppress_after_target(self):
        later, headers = self.edit({"mode": "suppress"}, self.second_etag)
        current, read_headers = self.admin.request("GET", self.head_path)
        assert current == later and current["revision"] == 3 and current["icon"] == {"mode": "suppress"}
        assert header(read_headers, "ETag") == header(headers, "ETag") == '"rev-3"'
        self.verify_indexed_icon(None)
        problem, _ = self.reader.request("POST", "/api/v1/artwork/read", self.read_body, expected=(404,))
        assert problem["code"] == "NOT_FOUND", "suppressed icon was still available"

    def verify_recovered(self, other):
        self.verify_retained()
        missing, _ = other.request("GET", self.head_path, expected=(404,))
        history, _ = other.request("GET", self.history_path)
        assert missing["code"] == "NOT_FOUND" and not history["items"] and not history.get("nextCursor")
        problem, _ = self.edit({"mode": "suppress"}, self.first_etag, status=412)
        assert problem["code"] == "PRECONDITION_FAILED", "stale artwork revision was accepted"
        self.verify_retained()
