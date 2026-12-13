"""Real-tool controls over an owned listener, including deliberate defects."""

from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import threading

import pytest

from support import Session, schema, validate


@pytest.fixture
def fixture():
    class Handler(BaseHTTPRequestHandler):
        mode = "valid"
        page = None
        search = None
        redirects = 0

        def do_GET(self):
            if self.mode == "redirect":
                type(self).redirects += 1
                self.send_response(302)
                self.send_header("Location", "/api/v1/namespaces?limit=1")
                self.send_header("Content-Length", "0")
                self.end_headers()
                return
            body = {"items": []} if self.mode != "response" else {"items": "wrong"}
            if self.page is not None:
                body = self.page
            status = {"authentication": 401, "status": 201}.get(self.mode, 200)
            if self.mode in {"authentication", "status"}:
                body = {"type": "about:blank", "title": "Owned calibration", "status": 400 if self.mode == "status" else status, "code": "UNAUTHENTICATED", "detail": "Owned negative", "instance": "/api/v1/namespaces", "requestId": "calibration"}
            self.reply(status, body)

        def do_POST(self):
            length = int(self.headers.get("Content-Length", "0"))
            if (self.path != "/api/v1/catalog/search" or not 0 < length <= 1024
                    or json.loads(self.rfile.read(length)) != self.search):
                self.send_error(400)
                return
            self.reply(200, self.page)

        def reply(self, status, body):
            raw = json.dumps(body).encode()
            self.send_response(status)
            self.send_header("Content-Type", "application/problem+json" if self.mode in {"authentication", "status"} else "application/json")
            self.send_header("Content-Length", str(len(raw)))
            self.end_headers()
            self.wfile.write(raw)

        def log_message(self, *_args):
            # Suppress raw request logging; the harness records bounded outcomes.
            pass
    server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        yield Handler, "http://127.0.0.1:" + str(server.server_port)
    finally:
        server.shutdown()
        server.server_close()
        thread.join(timeout=2)
        assert not thread.is_alive()


def exercise(fixture, mode):
    handler, base = fixture
    handler.mode = mode
    operation = schema().find_operation_by_id("listNamespaces")
    case = operation.Case(query={"limit": -1} if mode == "acceptance" else {"limit": 1})
    with Session(base) as session:
        response = case.call(base_url=base, session=session)
    validate(case, response, "negative" if mode == "acceptance" else "positive")


def test_valid(fixture):
    import os
    from generated_api import OPERATIONS, require_inventory
    from runner import command
    authority = json.loads(command([os.environ["CATALOG_FUNCTIONAL_CONTRACT_DRIVER"], "--operations"], dict(os.environ), 15, capture=True, limit=65536))
    loaded = [result.ok().definition.raw["operationId"] for result in schema().get_all_operations()]
    require_inventory(loaded, authority)
    omitted = next(name for name in authority if name not in OPERATIONS)
    with pytest.raises(AssertionError, match="operation inventory differs"):
        require_inventory([name for name in loaded if name != omitted], authority)
    exercise(fixture, "valid")


def test_invalid_acceptance(fixture):
    from schemathesis.core.failures import FailureGroup
    with pytest.raises(FailureGroup, match="invalid input was not rejected"):
        exercise(fixture, "acceptance")


def test_response_defect(fixture):
    from schemathesis.core.failures import FailureGroup
    with pytest.raises(FailureGroup, match="Response violates schema"):
        exercise(fixture, "response")
    # A 201 Problem matches the default response schema, but is not a valid
    # success for this GET. The exact-status oracle must catch it independently.
    with pytest.raises(FailureGroup, match="valid control failed") as caught:
        exercise(fixture, "status")
    assert len(caught.value.exceptions) == 1 and caught.value.exceptions[0].__class__.__name__ == "CustomFailure"


def test_authentication_loss(fixture):
    from schemathesis.core.failures import FailureGroup
    with pytest.raises(FailureGroup, match="valid control failed"):
        exercise(fixture, "authentication")


def test_transport_bounds(fixture, monkeypatch):
    import requests
    handler, base = fixture
    handler.mode = "redirect"

    def forbidden_read(*_args, **_kwargs):
        pytest.fail("redirect body was read")

    with monkeypatch.context() as redirect_checks:
        redirect_checks.setattr(requests.Response, "iter_content", forbidden_read)
        with Session(base) as session, pytest.raises(AssertionError, match="redirect rejected"):
            session.get(base + "/api/v1/namespaces")
    assert handler.redirects == 1
    handler.mode = "valid"

    with Session(base) as session:
        for method, url in (("GET", "http://example.invalid/api/v1/namespaces"),
                            ("DELETE", base + "/api/v1/namespaces"),
                            ("GET", base + "/api/v1/catalog/search"),
                            ("POST", base + "/api/v1/resources"),
                            ("GET", base + "/api/v1/resources/00000000-0000-7000-8000-000000000001"),
                            ("POST", base + "/api/v1/resources/00000000-0000-7000-8000-000000000001/versions")):
            with pytest.raises(AssertionError):
                session.send(requests.Request(method, url).prepare())
        with pytest.raises(AssertionError, match="request byte budget"):
            session.post(base + "/api/v1/namespaces", data=b"x" * (1024*1024+1))
        owned = "00000000-0000-7000-8000-000000000001"
        session.resource_ids = {owned}
        session.version_parent = owned
        # Narrow setup permissions admit the exact owned paths, never arbitrary lifecycle work.
        for _ in range(3):
            session.get(base + "/api/v1/resources/" + owned)
        with pytest.raises(AssertionError, match="setup request budget"):
            session.get(base + "/api/v1/resources/" + owned)
        session.post(base + "/api/v1/resources/" + owned + "/versions", json={})
        with pytest.raises(AssertionError, match="setup request budget"):
            session.post(base + "/api/v1/resources/" + owned + "/versions", json={})
        session.deadline = 0
        with pytest.raises(AssertionError, match="request/time budget"):
            session.get(base + "/api/v1/namespaces")


def test_schema_keywords():
    # Exercise the pinned validator's 2020-12 semantics, not just YAML loading.
    from jsonschema_rs import Draft202012Validator
    raw = schema().raw_schema
    def validator(name):
        return Draft202012Validator({"$ref": "#/components/schemas/" + name, "components": raw["components"]}, validate_formats=True)
    create = validator("CreateNamespace")
    assert create.is_valid({"slug": "valid", "displayName": "🙂" * 160})
    for value in ({"slug": "valid", "displayName": "🙂" * 161}, {"slug": "bad_label", "displayName": "valid"},
                  {"slug": "valid", "displayName": "bad\0"}, {"slug": "valid", "displayName": None},
                  {"slug": "valid", "displayName": "valid", "extra": True}):
        assert not create.is_valid(value)
    patch = validator("PatchNamespace")
    assert patch.is_valid({"reason": "Review", "description": "Changed"})
    assert not patch.is_valid({"reason": "Review"})
    assert not patch.is_valid({"reason": " " , "description": "Changed"})
    identifier = Draft202012Validator({"type": "string", "format": "uuid"}, validate_formats=True)
    assert identifier.is_valid("00000000-0000-7000-8000-000000000001")
    assert not identifier.is_valid("bad-uuid")
    search = validator("CatalogSearch")
    assert search.is_valid({"publisher": "generated-unmatched-publisher", "limit": 1})
    for field in ("text", "publisher"):
        assert not search.is_valid({field: "\0", "limit": 1})
        assert search.is_valid({field: "literal \\u0000", "limit": 1})
    assert not search.is_valid({"tags": ["\0"], "limit": 1})
    assert search.is_valid({"tags": ["literal \\u0000"], "limit": 1})


def test_query_serialization():
    from support import invalid_wire_query
    for name in ("browseCatalog", "listResources", "listResourceVersions"):
        operation = schema().find_operation_by_id(name)
        options = {"path_parameters": {"resourceId": "00000000-0000-7000-8000-000000000001"}} if name == "listResourceVersions" else {}
        for value in ({"cursor": None}, {"cursor": ""}, {"limit": 1}, {"limit": "1"}, {"limit": None}):
            assert not invalid_wire_query(operation.Case(query=value, **options), "http://127.0.0.1:1234")
        for value in ({"limit": 0}, {"kind": "unsupported"}, {"extra": "value"}, {"limit": [1, 2]}, {"limit": 1.0}, {"limit": True}):
            assert invalid_wire_query(operation.Case(query=value, **options), "http://127.0.0.1:1234")
        case = operation.Case(query={"kind": "agent", "limit": 1}, **options)
        assert invalid_wire_query(case, "http://127.0.0.1:1234") == (name == "listResourceVersions")


def test_sequence_oracles():
    from namespace_sequence import check_reply, check_state
    before = {"id": "owned", "displayName": "Before", "revision": 1, "updatedAt": "2026-01-01"}
    after = {**before, "displayName": "After", "revision": 2}
    check_state("change", before, after, "After")
    check_reply("replay", 200, after, '"rev-2"', (after, '"rev-2"'))
    for kind, status, code in (("reuse", 409, "IDEMPOTENCY_KEY_REUSED"), ("stale", 412, "PRECONDITION_FAILED")):
        check_reply(kind, status, {"code": code}, None)
        with pytest.raises(AssertionError, match="incorrect sequence rejection"):
            check_reply(kind, 200, after, '"rev-2"')
    with pytest.raises(AssertionError, match="replay changed"):
        check_reply("replay", 200, before, '"rev-1"', (after, '"rev-2"'))
    for kind in ("replay", "reuse", "stale", "reader", "tenant-read", "tenant-write"):
        check_state(kind, before, before)
        with pytest.raises(AssertionError, match="changed state"):
            check_state(kind, before, after)


def test_list_oracles(fixture):
    from resource_lists import check_page
    handler, base = fixture
    tenant = "00000000-0000-7000-8000-000000000001"
    first = {"id": "00000000-0000-7000-8000-000000000010", "tenantId": tenant, "namespaceId": tenant,
             "canonicalIdentifier": "urn:air:example.com:generated:first", "kind": "agent", "createdBy": "calibration",
             "revision": 1, "createdAt": "2026-01-01T00:00:00Z", "updatedAt": "2026-01-02T00:00:00Z"}
    second = {**first, "id": "00000000-0000-7000-8000-000000000011", "kind": "skill", "updatedAt": "2026-01-01T00:00:00Z"}
    version = {"id": second["id"], "tenantId": tenant, "resourceId": first["id"], "version": "1.0.0", "revision": 1,
               "createdAt": first["createdAt"], "updatedAt": first["updatedAt"]}
    cases = (
        ("listResources", {"items": [first]}, [first, second], {"canonical_identifier": " URN:AIR:EXAMPLE.COM.:generated:first ", "kind": "agent"}, False),
        ("listResources", {"items": []}, [first, second], {"canonical_identifier": "0"}, False),
        ("listResources", {"items": [first]}, [first, second], {"canonical_identifier": "0"}, True),
        ("listResources", {"items": [first, second]}, [first, second], {"canonical_identifier": first["canonicalIdentifier"], "kind": "agent"}, True),
        ("listResources", {"items": [first]}, [first, second], {"kind": "agent"}, False),
        ("listResources", {"items": [second]}, [first, second], {"kind": "agent"}, True),
        ("listResources", {"items": []}, [first, second], {"kind": "agent"}, True),
        ("listResources", {"items": [second, first]}, [first, second], {}, True),
        ("listResources", {"items": [first]}, [first, second], {"limit": 1}, True),
        ("listResources", {"items": [first], "nextCursor": "opaque"}, [first, second], {"limit": 1}, False),
        ("listResources", {"items": [first]}, [first, second], {"limit": 1, "offset": 1}, True),
        ("listResourceVersions", {"items": [version]}, [version], {"parent": first["id"]}, False),
        ("listResourceVersions", {"items": [{**version, "resourceId": second["id"]}]}, [version], {"parent": first["id"]}, True),
        ("listResourceVersions", {"items": [version], "nextCursor": "opaque"}, [version], {"parent": first["id"]}, True),
    )
    for name, page, inventory, kwargs, defective in cases:
        handler.page = page
        operation = schema().find_operation_by_id(name)
        options = {"path_parameters": {"resourceId": first["id"]}} if name == "listResourceVersions" else {}
        case = operation.Case(query={key: value for key, value in kwargs.items() if key in {"kind", "limit"}}, **options)
        with Session(base) as session:
            session.resource_ids = {first["id"]}
            response = case.call(base_url=base, session=session)
        validate(case, response, "positive")  # Every defect has a schema-valid HTTP 200.
        if defective:
            with pytest.raises(AssertionError, match="incorrect list"):
                check_page(name, response.json(), inventory, **kwargs)
        else:
            check_page(name, response.json(), inventory, **kwargs)


def catalog_item(name, seed, *, tenant_id="00000000-0000-7000-8000-000000000001"):
    """Build the two different local projections from one synthetic release."""
    identifier = "00000000-0000-7000-8000-000000000001"
    digest = "sha256:" + "a" * 64
    local = {
        "resource": {"id": seed["resourceId"], "tenantId": tenant_id, "namespaceId": identifier,
                     "canonicalIdentifier": seed["identifier"], "kind": seed["kind"]},
        "version": {"id": identifier, "version": "1.0.0"},
        "versionRevision": {"id": identifier, "contentSetDigest": digest, "evidenceSetId": identifier},
        "listing": {"id": seed["listingId"], "namespaceId": identifier},
        "listingRevision": {"id": identifier, "visibility": "tenant"},
        "release": {"id": seed["releaseId"], "versionRevisionId": identifier, "listingRevisionId": identifier,
                    "state": "published", "activatedAt": "2026-01-01T00:00:00Z"},
        "evidence": {"id": identifier, "digest": digest, "state": "complete",
                     "trust": {"state": "not_assessed"}, "legalRights": {"state": "not_assessed"}},
    }
    if name == "browseCatalog":
        local["listingRevision"].update(displayName="Owned", description="Calibration", tags=[], publisherId=identifier)
        return {**local, "source": "local"}
    return {"id": "local:" + seed["releaseId"], "type": "local", "identifier": seed["identifier"], "versionPresent": True,
            "version": "1.0.0", "kind": seed["kind"], "displayName": "Owned", "tags": [], "score": 0, "local": local}


def test_catalog_oracles(fixture):
    from resource_lists import check_catalog_page
    handler, base = fixture
    agent = {"resourceId": "00000000-0000-7000-8000-000000000010", "listingId": "00000000-0000-7000-8000-000000000011",
             "releaseId": "00000000-0000-7000-8000-000000000012",
             "kind": "agent", "identifier": "urn:air:example.com:generated:agent"}
    skill = {"resourceId": "00000000-0000-7000-8000-000000000020", "listingId": "00000000-0000-7000-8000-000000000021",
             "releaseId": "00000000-0000-7000-8000-000000000022",
             "kind": "skill", "identifier": "urn:air:example.com:generated:skill"}
    api = schema()
    for name in ("browseCatalog", "searchCatalog"):
        operation = api.find_operation_by_id(name)
        search = name == "searchCatalog"
        selected = {"kinds": ["agent"], "origins": ["local"]} if search else {"kind": "agent"}
        plugin = {"kinds": ["plugin"]} if search else {"kind": "plugin"}
        total = "durableTotal" if search else "total"
        item = catalog_item(name, agent)
        page = {"items": [item], total: 1}
        if search:
            page.update(liveCount=0, profile="core-lexical-v1", generation="sha256:" + "a" * 64, tier="core", partial=False)
        paged = {**page, total: 2}
        empty = {**page, total: 0, "items": []}
        wrong_listing = catalog_item(name, {**agent, "listingId": skill["listingId"]})
        wrong_resource = catalog_item(name, {**agent, "resourceId": skill["resourceId"]})
        wrong_release = catalog_item(name, {**agent, "releaseId": skill["releaseId"]})
        wrong_tenant = catalog_item(name, agent, tenant_id="00000000-0000-7000-8000-000000000002")
        cases = [
            (selected, page, None),
            ({**selected, "cursor": ""}, page, None),
            ({**selected, "cursor": "not-issued"}, page, "unbound generated catalog cursor"),
            ({"limit": 1}, {**paged, "nextCursor": "opaque"}, None),
            (plugin, empty, None),
            (selected, {**page, "items": [wrong_listing]}, "incorrect catalog item identities"),
            (selected, {**page, "items": [wrong_release]}, "incorrect catalog item identities"),
            (selected, {**page, "items": [wrong_tenant]}, "seed Resource tenant mismatch"),
            ({"limit": 1}, {**paged, "nextCursor": "opaque", "items": [wrong_resource]}, "incorrect catalog item identities"),
            ({"limit": 2}, {**paged, "items": [item, item]}, "incorrect catalog item identities"),
            (selected, {**page, "items": [catalog_item(name, skill)]}, "incorrect catalog item identities"),
            (selected, {**page, total: 2}, "incorrect catalog total"),
            ({"limit": 1}, paged, "incorrect catalog continuation"),
            (selected, {**page, "nextCursor": "opaque"}, "incorrect catalog continuation"),
            (plugin, {**empty, "items": [item]}, "incorrect catalog page size"),
        ]
        if search:
            cases.extend([
                (selected, {**page, "liveCount": 1}, "unexpected catalog live count"),
                (selected, {**page, "items": [{**item, "id": "local:" + skill["releaseId"]}]}, "incorrect search projection"),
                (selected, {**page, "items": [{**item, "kind": "skill"}]}, "incorrect search projection"),
            ])
        with Session(base) as session:
            for parameters, reply, error in cases:
                handler.page = reply
                handler.search = parameters
                case = operation.Case(body=parameters, media_type="application/json") if search else operation.Case(query=parameters)
                response = case.call(base_url=base, session=session)
                # Require a schema-valid 200 before exercising the independent assertion.
                validate(case, response, "positive")
                wire = {"url": response.request.url, "body": response.request.body}
                if error:
                    with pytest.raises(AssertionError, match=f"^{error}$"):
                        check_catalog_page(name, response.json(), [agent, skill], **wire)
                else:
                    assert check_catalog_page(name, response.json(), [agent, skill], **wire)
