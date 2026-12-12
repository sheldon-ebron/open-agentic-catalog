#!/usr/bin/env python3
"""One independent HTTPS access-token canary; not an identity product harness."""

import base64
import json
import os
from pathlib import Path
import secrets
import shlex
import time

from core import mutate
from federation import Client, key, wait_until
from http_client import ClientFailure, decode
from journeys import directory_items, header, namespace_state
from runner import Failure, command, port, write_document, OIDC_CASES


TENANT = "00000000-0000-7000-8000-000000000001"
SCP_FIXTURE_SCOPE = "catalog-fixture-scp"


def check_search_activity(admin, *, restarted_from=None):
    process, _ = admin.request("GET", "/api/v1/service-information")

    def sample():
        activity, headers = admin.request("GET", "/api/v1/service-activity")
        assert header(headers, "Cache-Control") == "no-store"
        assert activity["scope"] == "responding_api_process" and activity["source"] == "process_memory"
        assert activity["role"] == process["role"] == "api"
        assert activity["instanceId"] == process["instanceId"] and activity["startedAt"] == process["startedAt"]
        succeeded, = [row for row in activity["controlSearch"]["outcomes"] if row["outcome"] == "succeeded"]
        return int(succeeded["completed"])

    before = sample()
    if restarted_from is not None:
        assert process["instanceId"] != restarted_from and before == 0, "search activity survived API recreation"
    page, _ = admin.request("POST", "/api/v1/catalog/search", {"origins": ["local"], "limit": 1})
    item, = page["items"]
    assert page["partial"] is False and item["type"] == "local", "expected a local Catalog result"

    def completed():
        count = sample()
        assert before <= count <= before + 1, "one search was counted incorrectly"
        return count == before + 1

    # The API records completion as its handler returns. Poll only the activity read.
    wait_until("one completed local search", completed, timeout=5)
    return process["instanceId"]


def check_activity_refusal(client, *, challenge):
    problem, headers = client.request("GET", "/api/v1/service-activity", expected=(403,))
    assert problem["code"] == "FORBIDDEN" and header(headers, "WWW-Authenticate") == challenge
    assert header(headers, "Cache-Control") == "no-store" and not {"instanceId", "http", "controlSearch", "mcp"} & problem.keys()


def issued_subject(token):
    # Select the fixture account to grant. Catalog verifies its token on every request.
    payload = token.split(".")[1]
    return decode(base64.urlsafe_b64decode(payload + "=" * (-len(payload) % 4)))["sub"]


def direct_grants(api, member):
    page, _ = api.request("GET", "/api/v1/memberships/" + member["id"] + "/access?limit=100")
    if page["membership"] != member or page.get("nextCursor"):
        raise Failure("oidc-membership-grant-page")
    grants = {}
    expected_state = "revoked" if member["state"] == "offboarded" else "active"
    for item in page["items"]:
        grant = item["assignment"]
        if (grant.get("membershipId") != member["id"] or grant.get("namespaceId") or
                grant["id"] in grants or grant["state"] != expected_state or
                item["effective"] != (member["state"] == "active")):
            raise Failure("oidc-membership-grant-state")
        grants[grant["id"]] = item["role"]["key"]
    return grants


def membership_totals(admin):
    overview, _ = admin.request("GET", "/api/v1/overview/administration")
    if (overview["tenantId"] != TENANT or overview["human"]["total"]["limited"] or
            overview["service"]["total"]["limited"] or overview["activeAssignments"]["limited"]):
        raise Failure("oidc-membership-overview-scope")
    service = {row["state"]: row["count"] for row in overview["service"]["states"]}
    if set(service) != {"active", "suspended", "offboarded"} or sum(service.values()) != overview["service"]["total"]["value"]:
        raise Failure("oidc-membership-overview-states")
    return overview["human"], service, overview["activeAssignments"]["value"]


def verify_sibling_access(reader, visible, sibling, *, granted, readable):
    checks = [{"permission": "namespace.read", "namespaceId": sibling["id"]},
              {"permission": "resource.read", "namespaceId": sibling["id"]},
              {"permission": "namespace.read", "namespaceId": visible["id"]}]
    decision, _ = reader.request("POST", "/api/v1/access/capabilities", {"checks": checks})
    if decision["catalogAllowed"] != [readable, granted, True]:
        raise Failure("oidc-namespace-role-decisions")
    for namespace, permitted in ((visible, True), (sibling, readable)):
        value, headers = reader.request("GET", "/api/v1/namespaces/" + namespace["id"], expected=(200 if permitted else 403,))
        if permitted:
            if namespace_state(value) != namespace_state(namespace):
                raise Failure("oidc-namespace-role-read")
        elif value["code"] != "FORBIDDEN" or header(headers, "WWW-Authenticate"):
            raise Failure("oidc-namespace-role-denial")


def verify_assignment_views(admin, reader, role, grant, original_id):
    # Impact retains revoked grants. Self lists only paths currently in effect.
    impact, _ = admin.request("GET", "/api/v1/access/roles/" + role["id"] + "/assignments?limit=100")
    own, _ = reader.request("GET", "/api/v1/access/self?limit=100")
    if impact.get("nextCursor") or own.get("nextCursor") or len(impact["items"]) != 1:
        raise Failure("oidc-namespace-role-assignment-page")
    fields = ("id", "roleDefinitionId", "membershipId", "namespaceId", "revision", "state")
    if any(impact["items"][0][k] != grant[k] for k in fields):
        raise Failure("oidc-namespace-role-impact")
    paths = [item for item in own["items"] if item["assignment"]["id"] == grant["id"]]
    expected_ids = [original_id] if grant["state"] == "revoked" else [original_id, grant["id"]]
    if sorted(item["assignment"]["id"] for item in own["items"]) != sorted(expected_ids):
        raise Failure("oidc-namespace-effective-assignments")
    if paths and (any(paths[0]["assignment"][k] != grant[k] for k in fields) or
          paths[0]["role"]["id"] != role["id"] or paths[0]["role"]["revision"] != role["revision"] or
          set(paths[0]["role"]["permissions"]) != set(role["permissions"])):
        raise Failure("oidc-namespace-effective-role")


def verify_role_directory(admin, role):
    for state in ("active", "archived"):
        items = directory_items(admin, "/api/v1/access/roles", name=role["name"], state=state)
        expected = [role] if role["state"] == state else []
        assert items == expected, "filtered role directory differs from the retained role"


def verify_custom_namespace_role(admin, reader, visible, sibling, original):
    base = "/api/v1/access"
    initial = {"name": "OIDC sibling access", "permissions": ["resource.read"], "reason": "Read resource metadata"}
    role, headers = admin.request("POST", base + "/roles", initial, (201,), {"Idempotency-Key": key("create-role")})
    if role["permissions"] != initial["permissions"]:
        raise Failure("oidc-namespace-role-initial-permissions")
    path = base + "/roles/" + role["id"]
    first_etag = header(headers, "ETag")
    body = {"roleDefinitionId": role["id"], "membershipId": original["membershipId"],
            "namespaceId": sibling["id"], "reason": "Grant access to the sibling"}
    grant, headers = admin.request("POST", base + "/assignments", body, (201,), {"Idempotency-Key": key("grant-role")})
    grant_etag = header(headers, "ETag")
    if (grant["state"] != "active" or grant["revision"] != 1 or
            any(grant[k] != body[k] for k in ("roleDefinitionId", "membershipId", "namespaceId"))):
        raise Failure("oidc-namespace-role-grant")
    verify_assignment_views(admin, reader, role, grant, original["id"])
    verify_sibling_access(reader, visible, sibling, granted=True, readable=False)

    expanded = {**initial, "permissions": ["resource.read", "namespace.read"], "reason": "Allow reading the sibling"}
    updated, headers = admin.request("PATCH", path, expanded, headers={"Idempotency-Key": key("edit-role"), "If-Match": first_etag})
    current_etag = header(headers, "ETag")
    if updated["revision"] != role["revision"] + 1 or set(updated["permissions"]) != set(expanded["permissions"]):
        raise Failure("oidc-namespace-role-update")
    verify_role_directory(admin, updated)
    verify_assignment_views(admin, reader, updated, grant, original["id"])
    verify_sibling_access(reader, visible, sibling, granted=True, readable=True)
    stale, _ = admin.request("PATCH", path, initial, (412,), {"Idempotency-Key": key("stale-role"), "If-Match": first_etag})
    archive = {"reason": "Archive the temporary sibling role"}
    busy, _ = admin.request("POST", path + ":archive", archive, (409,), {"Idempotency-Key": key("busy-role"), "If-Match": current_etag})
    retained, headers = admin.request("GET", path)
    if (stale["code"] != "PRECONDITION_FAILED" or busy["code"] != "CONFLICT" or retained["id"] != role["id"] or
            retained["state"] != "active" or retained["revision"] != updated["revision"] or
            set(retained["permissions"]) != set(expanded["permissions"]) or header(headers, "ETag") != current_etag):
        raise Failure("oidc-namespace-role-rejected-change")
    verify_role_directory(admin, retained)
    verify_sibling_access(reader, visible, sibling, granted=True, readable=True)
    for restricted in (base + "/roles", path + "/assignments", "/api/v1/overview/administration"):
        problem, headers = reader.request("GET", restricted, expected=(403,))
        if problem["code"] != "FORBIDDEN" or header(headers, "WWW-Authenticate"):
            raise Failure("oidc-namespace-role-admin-denial")

    revoked, _ = admin.request("POST", base + "/assignments/" + grant["id"] + ":revoke", {"reason": "Remove sibling access"},
                               headers={"Idempotency-Key": key("revoke-role"), "If-Match": grant_etag})
    if revoked["id"] != grant["id"] or revoked["state"] != "revoked" or revoked["revision"] != grant["revision"] + 1:
        raise Failure("oidc-namespace-role-revocation")
    verify_assignment_views(admin, reader, updated, revoked, original["id"])
    verify_sibling_access(reader, visible, sibling, granted=False, readable=False)
    archived, headers = admin.request("POST", path + ":archive", archive, headers={"Idempotency-Key": key("archive-role"), "If-Match": current_etag})
    final, final_headers = admin.request("GET", path)
    if (final["id"] != role["id"] or final["state"] != "archived" or final["revision"] != updated["revision"] + 1 or
            archived["state"] != final["state"] or archived["revision"] != final["revision"] or
            header(final_headers, "ETag") != header(headers, "ETag")):
        raise Failure("oidc-namespace-archived-role")
    verify_role_directory(admin, final)


def scoped_inventory(reader, tenant):
    namespaces = {row["id"] for row in directory_items(reader, "/api/v1/namespaces", limit=1)}
    resources = {row["id"]: (row["namespaceId"], row["kind"])
                 for row in directory_items(reader, "/api/v1/resources", limit=2)}
    directory, _ = reader.request("GET", "/api/v1/overview/namespaces")
    overview, _ = reader.request("GET", "/api/v1/overview/resources")
    assert directory["tenantId"] == overview["tenantId"] == tenant
    assert directory["scope"] == overview["scope"] == "current_access"
    assert directory["count"] == {"value": len(namespaces), "limited": False}
    assert overview["total"] == {"value": len(resources), "limited": False}
    counts = {kind: sum(row_kind == kind for _, row_kind in resources.values())
              for kind in ("agent", "mcp_server", "skill", "plugin")}
    assert {row["kind"]: row["count"] for row in overview["kinds"]} == counts
    return namespaces, resources


def group_namespace_access(reader, control, target, allowed):
    for namespace, accessible in ((control, True), (target, allowed)):
        result, headers = reader.request("GET", "/api/v1/namespaces/" + namespace, expected=(200 if accessible else 403,))
        if accessible:
            assert result["id"] == namespace, "wrong namespace returned"
        else:
            assert result["code"] == "FORBIDDEN" and not header(headers, "WWW-Authenticate"), "unexpected denial"


def verify_group_scope(admin, readers, members, control, retained_resource, hidden_resource):
    seed, _ = admin.request("GET", "/api/v1/catalog/resources?limit=1")
    resource = seed["items"][0]["resource"]
    target = resource["namespaceId"]
    assert len({control["id"], target, hidden_resource["namespaceId"]}) == 3
    tenant_resources = {row["id"]: (row["namespaceId"], row["kind"])
                        for row in directory_items(admin, "/api/v1/resources")}
    assert tenant_resources[retained_resource["id"]] == (control["id"], "skill")
    assert tenant_resources[hidden_resource["id"]] == (hidden_resource["namespaceId"], "skill")
    assert tenant_resources[resource["id"]] == (target, resource["kind"])
    both = {i: row for i, row in tenant_resources.items() if row[0] in (control["id"], target)}
    retained_resources = {i: row for i, row in both.items() if row[0] == control["id"]}
    for reader in readers:
        group_namespace_access(reader, control["id"], target, False)
    root = "/api/v1/access"
    role, _ = mutate(admin, "POST", root + "/roles", {"name": "Group namespace reader",
                     "permissions": ["namespace.read", "resource.read"], "reason": "Read one namespace"}, 201)
    group, created = mutate(admin, "POST", root + "/groups", {"name": "Scoped readers", "reason": "Share scoped access"}, 201)
    path = root + "/groups/" + group["id"]
    relations = []
    for member in members:
        relation, headers = mutate(admin, "POST", path + "/members", {"membershipId": member, "reason": "Add reader"}, 201)
        assert relation["membershipId"] == member and relation["groupId"] == group["id"]
        relations.append((path + "/members/" + relation["id"] + ":revoke", header(headers, "ETag")))
    assignment, granted = mutate(admin, "POST", root + "/assignments", {"roleDefinitionId": role["id"],
        "groupId": group["id"], "namespaceId": target, "reason": "Share target namespace"}, 201)
    renamed, edited = mutate(admin, "PATCH", path, {"name": "Shared namespace readers", "reason": "Clarify group purpose"},
                             etag=header(created, "ETag"))
    listed = [row for row in directory_items(admin, root + "/groups") if row["id"] == group["id"]]
    assert len(listed) == 1 and listed[0]["name"] == renamed["name"] == "Shared namespace readers"
    for reader in readers:
        group_namespace_access(reader, control["id"], target, True)
    suspended, paused = mutate(admin, "POST", path + ":suspend", {"reason": "Suspend both readers"}, etag=header(edited, "ETag"))
    assert suspended["state"] == "suspended"
    for reader in readers:
        group_namespace_access(reader, control["id"], target, False)
    active, resumed = mutate(admin, "POST", path + ":reactivate", {"reason": "Restore both readers"}, etag=header(paused, "ETag"))
    group_etag = header(resumed, "ETag")
    for reader in readers:
        group_namespace_access(reader, control["id"], target, True)
        assert scoped_inventory(reader, control["tenantId"]) == ({control["id"], target}, both), "incorrect group resource scope"

    first, second = relations
    removed, _ = mutate(admin, "POST", first[0], {"reason": "Revoke just the first reader"}, etag=first[1])
    assert removed["membershipId"] == members[0] and removed["state"] == "revoked"
    group_namespace_access(readers[0], control["id"], target, False)
    group_namespace_access(readers[1], control["id"], target, True)
    assert scoped_inventory(readers[0], control["tenantId"]) == ({control["id"]}, retained_resources), "incorrect remaining direct access"
    assert scoped_inventory(readers[1], control["tenantId"]) == ({control["id"], target}, both), "other member lost access"
    detail = "/api/v1/resources/" + resource["id"]
    denied, headers = readers[0].request("GET", detail, expected=(403,))
    assert denied["code"] == "FORBIDDEN" and not header(headers, "WWW-Authenticate")
    readable, _ = readers[1].request("GET", detail)
    assert readable["id"] == resource["id"] and readable["namespaceId"] == target
    reason = {"reason": "Archive the group"}
    refused, _ = admin.request("POST", path + ":archive", reason, (409,), {"Idempotency-Key": key("in-use"), "If-Match": group_etag})
    retained, headers = admin.request("GET", path)
    assert refused["code"] == "CONFLICT" and retained["state"] == active["state"] == "active"
    assert header(headers, "ETag") == group_etag and retained["revision"] == active["revision"]
    mutate(admin, "POST", second[0], {"reason": "Release second member"}, etag=second[1])
    mutate(admin, "POST", root + "/assignments/" + assignment["id"] + ":revoke", {"reason": "Release group scope"},
           etag=header(granted, "ETag"))
    archived, final = mutate(admin, "POST", path + ":archive", reason, etag=group_etag)
    retained, headers = admin.request("GET", path)
    assert retained["id"] == group["id"] and retained["state"] == archived["state"] == "archived"
    assert header(headers, "ETag") == header(final, "ETag")


def realm_template(secret):
    realm = decode(Path("test/functional/oidc-realm.json").read_bytes())
    catalog_scopes = ["catalog.read", "catalog.write", "catalog.review", "tenant.admin", "publishers.read"]
    realm["clientScopes"] = [{"name": scope, "protocol": "openid-connect", "attributes": {"include.in.token.scope": "true"}}
                             for scope in catalog_scopes]
    realm["clientScopes"].append({
        "name": SCP_FIXTURE_SCOPE, "protocol": "openid-connect", "attributes": {"include.in.token.scope": "false"},
        "protocolMappers": [{"name": "fixture-scp", "protocol": "openid-connect", "protocolMapper": "oidc-hardcoded-claim-mapper",
                             "config": {"claim.name": "scp", "claim.value": "catalog.read", "jsonType.label": "String",
                                        "access.token.claim": "true", "id.token.claim": "false"}}],
    })
    # Separate ordinary clients exercise issuer-issued claims, without an
    # Admin API, password flow, custom provider or token-signing shortcut.
    for name, audience, organization in (("catalog", "open-agentic-catalog", "owned"),
                                          ("namespace-reader", "open-agentic-catalog", "owned"),
                                          ("namespace-reader-control", "open-agentic-catalog", "owned"),
                                          ("unknown", "open-agentic-catalog", "owned"),
                                          ("wrong-audience", "not-catalog", "owned"),
                                          ("wrong-organization", "open-agentic-catalog", "unknown")):
        realm["clients"].append({
            "clientId": name, "secret": secret, "enabled": True, "protocol": "openid-connect",
            "publicClient": False, "serviceAccountsEnabled": True, "standardFlowEnabled": False,
            "directAccessGrantsEnabled": False, "implicitFlowEnabled": False,
            "defaultClientScopes": [], "optionalClientScopes": {"catalog": [*catalog_scopes, SCP_FIXTURE_SCOPE], "namespace-reader": catalog_scopes,
                "namespace-reader-control": ["catalog.read"]}.get(name, []),
            "protocolMappers": [
                {"name": "catalog-audience", "protocol": "openid-connect", "protocolMapper": "oidc-audience-mapper",
                 "config": {"included.custom.audience": audience, "access.token.claim": "true", "id.token.claim": "false"}},
                {"name": "organization", "protocol": "openid-connect", "protocolMapper": "oidc-hardcoded-claim-mapper",
                 "config": {"claim.name": "organization_id", "claim.value": organization,
                            "jsonType.label": "String", "access.token.claim": "true", "id.token.claim": "false"}},
            ]})
    return realm


class OIDCJourney:
    def __init__(self):
        self.env = dict(os.environ)
        self.env.pop("CATALOG_AUTH_SCOPE_CLAIM", None)
        self.fixture = Path(self.env["CATALOG_FUNCTIONAL_FIXTURE_DIRECTORY"])
        self.state = Path(self.env["CATALOG_FUNCTIONAL_STATE_DIRECTORY"])
        self.project = "open-agentic-catalog-functional-" + self.env["CATALOG_FUNCTIONAL_SUFFIX"]
        self.base = self.env["CATALOG_FUNCTIONAL_BASE_URL"]
        self.port = str(port())
        self.origin = "https://catalog-oidc:" + self.port
        self.issuer = self.origin + "/realms/catalog"
        self.completed = []
        self.phase = "setup"
        self.env.update(IMAGE="open-agentic-catalog:functional-" + self.env["CATALOG_FUNCTIONAL_SUFFIX"],
                        VERSION="functional", COMPOSE_PROGRESS="quiet", COMMIT=self.env["CATALOG_FUNCTIONAL_COMMIT"],
                        CATALOG_COMPOSE_HTTP_PORT=self.env["CATALOG_FUNCTIONAL_HTTP_PORT"],
                        CATALOG_COMPOSE_POSTGRES_PORT="0", CATALOG_COMPOSE_SUBNET=self.env["CATALOG_FUNCTIONAL_SUBNET"],
                        CATALOG_COMPOSE_FEDERATION_POLICY_FILE=str(self.fixture / "policy.json"),
                        CATALOG_COMPOSE_FEDERATION_TRUST_DIRECTORY=str(self.fixture / "trust"),
                        CATALOG_FUNCTIONAL_OIDC_PORT=self.port,
                        CATALOG_FUNCTIONAL_OIDC_HOSTS=json.dumps([
                            {"host": "127.0.0.1", "tenantId": TENANT, "mode": "anonymous", "publisherDomain": "catalog.example.com"},
                            {"host": "private.catalog.test", "tenantId": TENANT, "mode": "authenticated", "publisherDomain": "catalog.example.com"},
                            {"host": "disabled.catalog.test", "tenantId": TENANT, "mode": "disabled", "publisherDomain": "catalog.example.com"}]))

    def record(self, name):
        if name != OIDC_CASES[len(self.completed)]:
            raise Failure("oidc-case-order")
        self.completed.append(name)
        write_document(self.state / "oidc-cases.json", {"completed": self.completed})

    def configure_catalog(self, mode, scopes=False):
        auth = {"mode": "oidc", "issuer": self.issuer, "audience": "open-agentic-catalog", "tenancyMode": mode,
                "enforceScopes": scopes, "trustBundleFile": "/fixture/trust/functional-ca.pem"}
        auth["dedicatedTenantId" if mode == "dedicated" else "organizationClaim"] = TENANT if mode == "dedicated" else "organization_id"
        path = self.fixture / "oidc-catalog.json"
        write_document(path, {"environment": "production", "profile": "functional-oidc", "auth": auth,
                              "http": {"serviceActivityEnabled": mode == "shared"}})
        path.chmod(0o444)

    def compose(self, *args, capture=False):
        argv = shlex.split(self.env.get("CATALOG_FUNCTIONAL_COMPOSE_COMMAND", "docker compose"))
        argv += ["--env-file", "/dev/null", "-f", "compose.yaml", "-f", "test/functional/compose.yaml"]
        argv += ["-f", "test/functional/compose.oidc.yaml"]
        return command(argv + ["-p", self.project, *args], self.env, 120, capture=capture, limit=1 << 20)

    def realm_command(self, action, *args):
        return decode(self.compose("run", "--rm", "--no-deps", "--entrypoint", "/usr/local/bin/catalogctl", "migrate",
                                   "identity", "realms", action, "--config", "/config/config.json", "--tenant", TENANT, *args, capture=True))

    def provider(self, path, client=None, *, scope=None):
        argv = ["curl", "--silent", "--show-error", "--fail", "--max-time", "10", "--max-filesize", str(1 << 20),
                "--noproxy", "*", "--cacert", str(self.fixture / "trust/functional-ca.pem"),
                "--resolve", "catalog-oidc:" + self.port + ":127.0.0.1", self.issuer + path]
        if client:
            argv += ["--data-urlencode", "grant_type=client_credentials", "--data-urlencode", "client_id=" + client,
                     "--data-urlencode", "client_secret@" + str(self.fixture / "oidc-client-secret")]
            if scope:
                argv += ["--data-urlencode", "scope=" + scope]
        return decode(command(argv, self.env, 15, limit=1 << 20, capture=True))

    def token(self, client="catalog", *, scope=None):
        token = self.provider("/protocol/openid-connect/token", client, scope=scope)["access_token"]
        if not isinstance(token, str) or not 0 < len(token) <= 32768 or len(token.split(".")) != 3:
            raise Failure("oidc-token-shape")
        return token

    def verify_scope_claim_selector(self, membership_id, namespace_id):
        # Both signed tokens belong to the same retained member. The optional
        # mapper emits scp without adding its value to scope.
        conflicting = Client(self.base, self.token(scope="tenant.admin " + SCP_FIXTURE_SCOPE))
        scope_only = Client(self.base, self.token(scope="catalog.read tenant.admin"))
        namespace_path = "/api/v1/namespaces/" + namespace_id

        def expect_scopes(client, scopes):
            caller, _ = client.request("GET", "/api/v1/me")
            if (caller["membershipId"] != membership_id or caller["tenantId"] != TENANT or
                    not caller["scopeEnforcement"] or caller["scopes"] != scopes):
                raise Failure("oidc-selected-scope-membership")

        def expect_read_refusal(client):
            problem, headers = client.request("GET", namespace_path, expected=(403,))
            if problem["code"] != "FORBIDDEN" or header(headers, "WWW-Authenticate") != 'Bearer error="insufficient_scope", scope="catalog.read"':
                raise Failure("oidc-selected-scope-namespace-refusal")

        expect_scopes(conflicting, ["tenant.admin"])
        conflicting.request("GET", "/api/v1/service-activity")
        expect_read_refusal(conflicting)

        # Exercise the shipped Compose environment wiring and replace only the API.
        self.env["CATALOG_AUTH_SCOPE_CLAIM"] = "scp"
        self.compose("up", "--detach", "--no-deps", "--no-build", "--force-recreate", "api")
        self.ready()
        expect_scopes(conflicting, ["catalog.read"])
        namespace, _ = conflicting.request("GET", namespace_path)
        if namespace["id"] != namespace_id or namespace["tenantId"] != TENANT:
            raise Failure("oidc-selected-scope-namespace-read")
        check_activity_refusal(conflicting, challenge='Bearer error="insufficient_scope", scope="tenant.admin"')
        expect_scopes(scope_only, [])
        expect_read_refusal(scope_only)

        self.env.pop("CATALOG_AUTH_SCOPE_CLAIM")
        self.compose("up", "--detach", "--no-deps", "--no-build", "--force-recreate", "api")
        self.ready()
        expect_scopes(conflicting, ["tenant.admin"])
        conflicting.request("GET", "/api/v1/service-activity")
        expect_read_refusal(conflicting)

    def verify_namespace_scope_retry(self, limited, scoped, membership_id):
        for client, has_admin_scope in ((limited, False), (scoped, True)):
            access, _ = client.request("GET", "/api/v1/me")
            if (not access["scopeEnforcement"] or access["membershipId"] != membership_id or
                    ("tenant.admin" in access["scopes"]) != has_admin_scope):
                raise Failure("oidc-self-scope-ceiling")

        path = "/api/v1/namespaces"
        body = {"slug": "oidc-scope-retry", "displayName": "OIDC scope retry"}
        lookup = path + "?slug=" + body["slug"] + "&limit=2"
        command_headers = {"Idempotency-Key": key("scope")}

        def expect_scope_denial():
            problem, headers = limited.request("POST", path, body, (403,), command_headers)
            challenge = 'Bearer error="insufficient_scope", scope="tenant.admin"'
            if (problem["code"] != "FORBIDDEN" or header(headers, "WWW-Authenticate") != challenge or
                    header(headers, "Idempotency-Replayed")):
                raise Failure("oidc-namespace-scope-denial")

        expect_scope_denial()
        page, _ = scoped.request("GET", lookup)
        if page["items"] or page.get("nextCursor"):
            raise Failure("oidc-denied-namespace-created")
        created, headers = scoped.request("POST", path, body, (201,), command_headers)
        if (created["tenantId"] != TENANT or created["slug"] != body["slug"] or created["displayName"] != body["displayName"] or
                created["revision"] != 1 or header(headers, "Idempotency-Replayed")):
            raise Failure("oidc-namespace-scope-retry")
        expect_scope_denial()
        replay, replay_headers = scoped.request("POST", path, body, (201,), command_headers)
        if replay != created or header(replay_headers, "Idempotency-Replayed") != "true":
            raise Failure("oidc-namespace-scope-replay")
        page, _ = scoped.request("GET", lookup)
        if [namespace_state(item) for item in page["items"]] != [namespace_state(created)] or page.get("nextCursor"):
            raise Failure("oidc-namespace-scope-readback")
        return created

    def verify_namespace_reader(self, admin, visible):
        token = self.token("namespace-reader", scope="catalog.read tenant.admin")
        reader = Client(self.base, token)
        assignment, _ = admin.request("POST", "/api/v1/role-assignments", {
            "actorType": "service", "subject": issued_subject(token), "role": "reader", "namespaceId": visible["id"],
            "reason": "Read one namespace"}, (201,), {"Idempotency-Key": key("reader-grant")})
        access, _ = reader.request("GET", "/api/v1/me")
        if (access["membershipId"] != assignment["membershipId"] or access["tenantId"] != visible["tenantId"] or
                not access["scopeEnforcement"] or not {"catalog.read", "tenant.admin"} <= set(access["scopes"])):
            raise Failure("oidc-reader-identity-or-scopes")
        check_activity_refusal(reader, challenge=None)

        path = "/api/v1/namespaces"
        read, _ = reader.request("GET", path + "/" + visible["id"])
        if namespace_state(read) != namespace_state(visible):
            raise Failure("oidc-reader-namespace-read")

        body = {"slug": "oidc-private-sibling", "displayName": "Private OIDC sibling"}
        command_headers = {"Idempotency-Key": key("reader-create")}

        def expect_create_refusal():
            problem, headers = reader.request("POST", path, body, (403,), command_headers)
            if (problem["code"] != "FORBIDDEN" or header(headers, "WWW-Authenticate") or
                    header(headers, "Idempotency-Replayed")):
                raise Failure("oidc-reader-namespace-create")

        expect_create_refusal()
        page, _ = admin.request("GET", path + "?limit=1&slug=" + body["slug"])
        if page["items"] or page.get("nextCursor"):
            raise Failure("oidc-reader-created-namespace")
        sibling, _ = admin.request("POST", path, body, (201,), command_headers)
        expect_create_refusal()
        exact = path + "/" + sibling["id"]
        retained, _ = admin.request("GET", exact)
        if (sibling["slug"] != body["slug"] or sibling["displayName"] != body["displayName"] or
                sibling["tenantId"] != visible["tenantId"] or sibling["revision"] != 1 or
                namespace_state(retained) != namespace_state(sibling)):
            raise Failure("oidc-sibling-namespace-readback")
        problem, headers = reader.request("GET", exact, expected=(403,))
        serialized = json.dumps(problem)
        if (problem["code"] != "FORBIDDEN" or header(headers, "ETag") or
                body["slug"] in serialized or body["displayName"] in serialized):
            raise Failure("oidc-reader-sibling-read")
        page, _ = reader.request("GET", path + "?limit=1")
        if [namespace_state(item) for item in page["items"]] != [namespace_state(visible)] or page.get("nextCursor"):
            raise Failure("oidc-reader-namespace-page")
        verify_custom_namespace_role(admin, reader, visible, sibling, assignment)
        tokens = [self.token(name, scope="catalog.read") for name in ("namespace-reader", "namespace-reader-control")]
        readers = [Client(self.base, value) for value in tokens]
        second, _ = mutate(admin, "POST", "/api/v1/role-assignments", {
            "actorType": "service", "subject": issued_subject(tokens[1]), "role": "reader", "namespaceId": visible["id"],
            "reason": "Independent control reader"}, 201)
        members = [assignment["membershipId"], second["membershipId"]]
        assert members[0] != members[1] and issued_subject(tokens[0]) != issued_subject(tokens[1])
        for client, member in zip(readers, members, strict=True):
            me, _ = client.request("GET", "/api/v1/me")
            assert me["tenantId"] == visible["tenantId"] and me["membershipId"] == member and me["scopeEnforcement"]
            assert set(me["scopes"]) == {"catalog.read"}
        author = Client(self.base, self.token(scope="catalog.write"))
        retained_resource, hidden_resource = [
            mutate(author, "POST", "/api/v1/resources", {
                "namespaceId": namespace["id"], "kind": "skill",
                "canonicalIdentifier": "oidc-group-scope-" + namespace["id"]}, 201)[0]
            for namespace in (visible, sibling)
        ]
        verify_group_scope(admin, readers, members, visible, retained_resource, hidden_resource)
        return assignment["membershipId"]

    def verify_publisher_overview(self, admin_id, reader_id, expected_publisher_ids):
        path = "/api/v1/overview/publishers"
        def scoped_client(name, membership_id, scope):
            client = Client(self.base, self.token(name, scope=scope))
            me, _ = client.request("GET", "/api/v1/me")
            assert me["membershipId"] == membership_id and me["tenantId"] == TENANT
            assert me["scopeEnforcement"] and me["scopes"] == [scope], "unexpected Publisher test token scope"
            return client

        limited = scoped_client("catalog", admin_id, "catalog.read")
        seed, _ = limited.request("GET", "/api/v1/catalog/resources?limit=1")
        publisher = seed["items"][0]["listingRevision"]["publisherId"]
        problem, headers = limited.request("GET", path, expected=(403,))
        assert problem["code"] == "FORBIDDEN" and header(headers, "WWW-Authenticate") == 'Bearer error="insufficient_scope", scope="publishers.read"'

        admin = scoped_client("catalog", admin_id, "publishers.read")
        publishers = directory_items(admin, "/api/v1/publishers", limit=1)
        assert publisher in expected_publisher_ids, "seed Listing references an unexpected Publisher"
        assert {row["id"] for row in publishers} == expected_publisher_ids, "scoped Publisher directory differs from the fixture"
        overview, headers = admin.request("GET", path)
        assert overview["tenantId"] == TENANT and overview["scope"] == "current_access" and header(headers, "Cache-Control") == "no-store"
        assert overview["count"] == {"value": len(publishers), "limited": False}, "Publisher count differs from the directory"

        reader = scoped_client("namespace-reader", reader_id, "publishers.read")
        problem, headers = reader.request("GET", path, expected=(403,))
        assert problem["code"] == "FORBIDDEN" and not header(headers, "WWW-Authenticate"), "expected a Catalog permission refusal"

    def verify_review_submitter(self, membership_id):
        admin = Client(self.base, self.token(scope="catalog.read catalog.write catalog.review tenant.admin"))
        reader = Client(self.base, self.token("namespace-reader", scope="catalog.read"))
        writer = Client(self.base, self.token("namespace-reader", scope="catalog.write"))
        page, _ = admin.request("GET", "/api/v1/catalog/resources?limit=1")
        listing = page["items"][0]["listing"]
        path = "/api/v1/catalog-listings/" + listing["id"] + "/submissions"
        queue = "/api/v1/review-submissions"
        role_body = {"name": "Submit for review", "reason": "Submit one listing for independent review"}
        companions = ["resource.read_history", "resource.read_content"]
        def check_descriptor():
            descriptors, _ = reader.request("GET", "/api/v1/access/permissions")
            descriptor, = [item for item in descriptors if item["key"] == "review.submit"]
            assert descriptor["namespaceScoped"] and descriptor["delegable"] and sorted(descriptor["requires"]) == sorted(companions)

        def check_authority(submit, content, history):
            checks = [{"permission": p, "namespaceId": listing["namespaceId"]}
                      for p in ("review.submit", "resource.read_content", "resource.read_history")]
            decision, _ = reader.request("POST", "/api/v1/access/capabilities", {"checks": checks})
            assert decision["catalogAllowed"] == [submit, content, history], "review capabilities differ from the scoped grant"

        check_descriptor()
        check_authority(False, False, False)
        for companion in companions:
            problem, _ = admin.request("POST", "/api/v1/access/roles",
                                       {**role_body, "permissions": ["review.submit", companion]},
                                       (400,), {"Idempotency-Key": key("role-missing-companion")})
            if problem["code"] != "INVALID_ARGUMENT":
                raise Failure("oidc-review-companion-refusal")
        role, role_headers = admin.request("POST", "/api/v1/access/roles", {**role_body, "permissions": ["review.submit", *companions]},
                                           (201,), {"Idempotency-Key": key("submit-role")})
        grant, grant_headers = admin.request("POST", "/api/v1/access/assignments", {
            "roleDefinitionId": role["id"], "membershipId": membership_id, "namespaceId": listing["namespaceId"],
            "reason": "Grant review submission in the published listing namespace"}, (201,), {"Idempotency-Key": key("submit-grant")})
        command = {"Idempotency-Key": key("submit")}
        check_authority(True, True, True)
        submitted, headers = writer.request("POST", path, {}, (201,), command)
        target = queue + "/" + submitted["id"]
        if (submitted["listingId"] != listing["id"] or submitted["state"] != "submitted" or
                submitted["submittedBy"] != issued_subject(writer.token) or submitted["revision"] != 1 or
                header(headers, "ETag") != '"rev-1"'):
            raise Failure("oidc-review-submit-binding")
        for read_path in (target, target + "/evidence", queue, queue + "?listingId=" + listing["id"]):
            problem, denied = writer.request("GET", read_path, expected=(403,))
            if problem["code"] != "FORBIDDEN" or header(denied, "WWW-Authenticate") != 'Bearer error="insufficient_scope", scope="catalog.read"':
                raise Failure("oidc-review-read-scope")
        retained, _ = reader.request("GET", target)
        evidence, _ = reader.request("GET", target + "/evidence")
        pending_path = queue + "?state=submitted"
        pending, _ = reader.request("GET", pending_path)
        if (retained["id"] != submitted["id"] or retained["state"] != "submitted" or
                evidence["id"] != submitted["evidenceSetId"] or evidence["digest"] != submitted["evidenceDigest"] or
                [row["id"] for row in pending["items"]] != [submitted["id"]] or pending.get("nextCursor")):
            raise Failure("oidc-review-authorized-history")
        renewed, _ = admin.request("POST", "/api/v1/version-revisions/" + submitted["versionRevisionId"] + ":validate", {}, (201,),
                                   {"Idempotency-Key": key("renew-evidence")})
        bound, _ = reader.request("GET", target + "/evidence")
        if renewed["evidence"]["id"] == submitted["evidenceSetId"] or bound != evidence:
            raise Failure("oidc-review-evidence-renewal")
        stale, _ = admin.request("POST", target + ":approve", {"reason": "Check original evidence"}, (412,),
                                 {"Idempotency-Key": key("stale-approval"), "If-Match": header(headers, "ETag")})
        occupied, _ = writer.request("POST", path, {}, (409,), {"Idempotency-Key": key("occupied-slot")})
        if stale["code"] != "PRECONDITION_FAILED" or occupied["code"] != "CONFLICT":
            raise Failure("oidc-review-pending-slot")
        reason = "Request an independent correction"
        admin.request("POST", target + ":request-changes", {"reason": reason},
                      headers={"Idempotency-Key": key("changes"), "If-Match": header(headers, "ETag")})
        retained, _ = reader.request("GET", target)
        decisions = [(d["action"], d["actor"], d["reason"]) for d in retained["decisions"]]
        if (retained["submittedBy"] != submitted["submittedBy"] or
                decisions != [("request_changes", issued_subject(admin.token), reason)]):
            raise Failure("oidc-review-decision-attribution")
        receipt, replay = writer.request("POST", path, {}, (201,), command)
        denied_receipt, denied = reader.request("POST", path, {}, (403,), command)
        if (denied_receipt["code"] != "FORBIDDEN" or header(denied, "Idempotency-Replayed") or
                header(denied, "WWW-Authenticate") != 'Bearer error="insufficient_scope", scope="catalog.write"'):
            raise Failure("oidc-review-replay-write-scope")
        if (retained["state"] != "changes_required" or retained["evidenceSetId"] != submitted["evidenceSetId"] or
                receipt != submitted or header(replay, "Idempotency-Replayed") != "true"
                or header(replay, "ETag") != header(headers, "ETag")):
            raise Failure("oidc-review-submit-replay")
        fresh, _ = writer.request("POST", path, {}, (201,), {"Idempotency-Key": key("resubmit")})
        visible, _ = reader.request("GET", pending_path)
        revision, _ = admin.request("GET", "/api/v1/listing-revisions/" + submitted["listingRevisionId"])
        if (fresh["id"] == submitted["id"] or fresh["state"] != "submitted" or fresh["listingId"] != listing["id"] or
                fresh["evidenceSetId"] != renewed["evidence"]["id"] or fresh["evidenceDigest"] != renewed["evidence"]["digest"] or
                fresh["listingRevisionId"] != submitted["listingRevisionId"] or fresh["versionRevisionId"] != submitted["versionRevisionId"] or
                [row["id"] for row in visible["items"]] != [fresh["id"]] or visible.get("nextCursor") or
                visible["items"][0].get("submittedDisplayName") != revision["displayName"] or "canonicalIdentifier" in visible["items"][0]):
            raise Failure("oidc-review-resubmit")

        # The author can still read history after losing the right to submit or read native content.
        admin.request("PATCH", "/api/v1/access/roles/" + role["id"],
                      {**role_body, "permissions": ["resource.read_history"], "reason": "Keep only review history access"},
                      headers={"Idempotency-Key": key("history-only"), "If-Match": header(role_headers, "ETag")})
        check_authority(False, False, True)
        history, _ = reader.request("GET", target)
        pending, _ = reader.request("GET", pending_path + "&listingId=" + listing["id"])
        if (history["id"] != submitted["id"] or history["decisions"] != retained["decisions"] or
                [row["id"] for row in pending["items"]] != [fresh["id"]] or
                "submittedDisplayName" in pending["items"][0] or "canonicalIdentifier" in pending["items"][0] or pending.get("nextCursor")):
            raise Failure("oidc-review-history-only-read")
        denied_evidence, _ = reader.request("GET", target + "/evidence", expected=(403,))
        denied_receipt, denied = writer.request("POST", path, {}, (403,), command)
        if (denied_evidence["code"] != "FORBIDDEN" or denied_receipt["code"] != "FORBIDDEN" or
                header(denied, "Idempotency-Replayed") or header(denied, "WWW-Authenticate")):
            raise Failure("oidc-review-history-only-disclosure")

        admin.request("POST", "/api/v1/access/assignments/" + grant["id"] + ":revoke", {"reason": "End scoped review access"},
                      headers={"Idempotency-Key": key("revoke-submit-grant"), "If-Match": header(grant_headers, "ETag")})
        check_authority(False, False, False)
        check_descriptor()
        for read_path in (target, target + "/evidence", queue + "?listingId=" + listing["id"]):
            problem, denied = reader.request("GET", read_path, expected=(403,))
            if problem["code"] != "FORBIDDEN" or header(denied, "WWW-Authenticate"):
                raise Failure("oidc-review-grant-refusal")
        hidden, _ = reader.request("GET", pending_path)
        if hidden != {"items": []}:
            raise Failure("oidc-review-queue-disclosure")
        problem, denied = writer.request("POST", path, {}, (403,), command)
        if problem["code"] != "FORBIDDEN" or header(denied, "Idempotency-Replayed"):
            raise Failure("oidc-review-revoked-replay")

    def provision(self, token, mode, organization=""):
        args = ["run", "--rm", "--no-deps", "--entrypoint", "/usr/local/bin/catalogctl", "migrate",
                "identity", "provision", "--config", "/config/config.json", "--tenant", TENANT,
                "--tenant-name", "Tenant " + TENANT, "--issuer", self.issuer, "--tenancy-mode", mode,
                "--subject", issued_subject(token), "--actor-type", "service", "--roles", "tenant_admin,publisher,reader",
                "--operator", "owned-functional-oidc", "--reason", "Independent provider qualification"]
        if organization:
            args += ["--external-organization", organization]
        return decode(self.compose(*args, capture=True))

    def ready(self):
        deadline = time.monotonic() + 60
        api = Client(self.base)
        while time.monotonic() < deadline:
            try:
                api.request("GET", "/readyz", retry_unavailable=True)
                version, _ = api.request("GET", "/version")
                if version.get("commit") != self.env["CATALOG_FUNCTIONAL_COMMIT"] or version.get("version") != "functional":
                    raise Failure("oidc-catalog-build-drift")
                return
            except (ClientFailure, AssertionError):
                time.sleep(0.2)
        raise Failure("oidc-catalog-startup")

    def run(self):
        self.configure_catalog("dedicated")
        secret = secrets.token_urlsafe(32)
        write_document(self.fixture / "catalog-realm.json", realm_template(secret))
        # The private invocation parent is 0700; exact container-mounted leaves
        # must be readable by the upstream non-root UID, not host-owned 0600.
        (self.fixture / "catalog-realm.json").chmod(0o444)
        for name, value in (("oidc-client-secret", secret), ("oidc-cursor-key", base64.b64encode(secrets.token_bytes(32)).decode())):
            path = self.fixture / name
            path.write_text(value, encoding="ascii")
            path.chmod(0o444)
        configuration = decode(self.compose("config", "--format", "json", capture=True))
        reference = configuration["services"]["oidc"]["image"]
        engine = shlex.split(self.env.get("CATALOG_FUNCTIONAL_ENGINE_COMMAND", "docker"))
        if not command(engine + ["image", "ls", "--quiet", "--no-trunc", reference], self.env, 10, capture=True).strip():
            self.compose("pull", "oidc")
        self.compose("up", "--detach", "--no-deps", "oidc")
        deadline = time.monotonic() + 120
        while True:
            try:
                discovery = self.provider("/.well-known/openid-configuration")
                break
            except Failure:
                if time.monotonic() >= deadline:
                    raise Failure("oidc-provider-startup") from None
                time.sleep(0.5)
        if discovery.get("issuer") != self.issuer or discovery.get("jwks_uri") != self.issuer + "/protocol/openid-connect/certs":
            raise Failure("oidc-discovery-identity")
        keys = self.provider("/protocol/openid-connect/certs")["keys"]
        token = self.token()
        encoded = token.split(".")[0]
        token_header = decode(base64.urlsafe_b64decode(encoded + "=" * (-len(encoded) % 4)))
        if token_header.get("kid") not in {value.get("kid") for value in keys}:
            raise Failure("oidc-key-binding")
        self.record("provider-startup")
        self.phase = "provision"
        provisioned = self.provision(token, "dedicated")
        self.phase = "provision-replay"
        if self.provision(token, "dedicated") != provisioned:
            raise Failure("oidc-provision-replay")
        self.phase = "dedicated-startup"
        self.compose("up", "--detach", "--no-deps", "--no-build", "api")
        self.ready()
        self.phase = "capabilities"
        api = Client(self.base, token)
        api.request("GET", "/api/v1/capabilities")
        access, _ = api.request("GET", "/api/v1/me")
        if access["membershipId"] != provisioned["membershipId"] or access["actorType"] != "service" or access["scopeEnforcement"]:
            raise Failure("oidc-self-access")
        self.phase = "membership"
        membership, _ = api.request("GET", "/api/v1/memberships/" + provisioned["membershipId"])
        if membership["actorType"] != "service":
            raise Failure("oidc-service-membership")
        self.phase = "token-rejection"
        # Provision this subject so wrong-audience refusal cannot accidentally
        # pass merely because the subject has no Catalog membership.
        self.provision(self.token("wrong-audience"), "dedicated")
        for client in ("unknown", "wrong-audience"):
            Client(self.base, self.token(client)).request("GET", "/api/v1/capabilities", expected=(401,))
        self.record("dedicated-mapping")
        self.phase = "discovery"
        # The production profile changes the advertised scheme from the
        # development seed. An immutable snapshot must match that configuration;
        # publish a fresh one through the ordinary reviewed control boundary.
        snapshot, _ = api.request("POST", "/api/v1/publication/snapshots", {"host": "127.0.0.1"}, (201,), {"Idempotency-Key": key("public-snapshot")})
        api.request("POST", "/api/v1/publication/snapshots/" + snapshot["id"] + ":activate",
                    {"host": "127.0.0.1", "reason": "Owned production discovery configuration"},
                    headers={"Idempotency-Key": key("public-activate"), "If-Match": snapshot["etag"]})
        # Real-token issuer/audience changes must not be accepted by signature
        # bypass; malformed and time/cache matrices stay in verifier unit tests.
        public, public_headers = Client(self.base).request("GET", "/.well-known/ard.json")
        with_token, token_headers = api.request("GET", "/.well-known/ard.json")
        if public != with_token or header(public_headers, "ETag") != header(token_headers, "ETag"):
            raise Failure("oidc-anonymous-widened")
        for host in ("disabled.catalog.test", "unknown.catalog.test"):
            api.request("GET", "/.well-known/ard.json", expected=(404,), headers={"Host": host})
        Client(self.base).request("GET", "/.well-known/ard.json", expected=(401,), headers={"Host": "private.catalog.test"})
        snapshot, _ = api.request("POST", "/api/v1/publication/snapshots", {"host": "private.catalog.test"}, (201,), {"Idempotency-Key": key("private-snapshot")})
        api.request("POST", "/api/v1/publication/snapshots/" + snapshot["id"] + ":activate",
                    {"host": "private.catalog.test", "reason": "Owned authenticated discovery"},
                    headers={"Idempotency-Key": key("activate"), "If-Match": snapshot["etag"]})
        _, private_headers = api.request("GET", "/.well-known/ard.json", headers={"Host": "private.catalog.test"})
        if "private" not in (header(private_headers, "Cache-Control") or ""):
            raise Failure("oidc-private-cache")
        self.record("discovery-isolation")
        self.phase = "membership-lifecycle"
        # A second service account is administered by the first, so suspension
        # and offboarding cannot accidentally depend on disabling our operator.
        second = self.token("unknown")
        target = self.provision(second, "dedicated")
        member_path = "/api/v1/memberships/" + target["membershipId"]
        subject = Client(self.base, second)
        self.phase = "membership-lifecycle-read"
        current, h = api.request("GET", member_path)
        me, _ = subject.request("GET", "/api/v1/me")
        if current["state"] != "active" or current["id"] != target["membershipId"] or me["membershipId"] != current["id"]:
            raise Failure("oidc-membership-provisioned")
        original = direct_grants(api, current)
        issued = {grant["id"]: grant["role"] for grant in target["assignments"]}
        if set(issued.values()) != {"tenant_admin", "publisher", "reader"} or not issued.items() <= original.items():
            raise Failure("oidc-membership-provisioned-grants")
        human_before, service_before, grants_before = membership_totals(api)
        lifecycle_body = {"reason": "Owned identity lifecycle"}

        def expect_subject_access(member, status):
            """Check the same service token across lifecycle transitions."""
            subject.request("GET", "/api/v1/capabilities", expected=(status,))
            caller, _ = subject.request("GET", "/api/v1/me", expected=(status,))
            access, _ = subject.request("GET", member_path + "/access", expected=(status,))
            if status == 200:
                if caller["membershipId"] != member["id"] or access["membership"] != member:
                    raise Failure("oidc-membership-subject")
                own, _ = subject.request("GET", "/api/v1/access/self?limit=100")
                if own.get("nextCursor") or sorted(item["assignment"]["id"] for item in own["items"]) != sorted(original):
                    raise Failure("oidc-membership-subject-grants")

        for action, expected_state in (("suspend", "suspended"), ("reactivate", "active"), ("offboard", "offboarded")):
            self.phase = "membership-lifecycle-" + action
            previous_etag = header(h, "ETag")
            result, _ = api.request("POST", member_path + ":" + action, lifecycle_body,
                                    headers={"Idempotency-Key": key(action), "If-Match": previous_etag})
            expected_revocations = len(original) if action == "offboard" else 0
            if result["membership"]["state"] != expected_state or result["revokedRoleAssignments"] != expected_revocations:
                raise Failure("oidc-membership-state")
            self.phase = "membership-lifecycle-" + action + "-readback"
            current, h = api.request("GET", member_path)
            if current != result["membership"] or direct_grants(api, current) != original:
                raise Failure("oidc-membership-readback")
            human, service, active_grants = membership_totals(api)
            expected_service = service_before.copy()
            expected_service["active"] -= 1
            expected_service[expected_state] += 1
            if human != human_before or service != expected_service or active_grants != grants_before - expected_revocations:
                raise Failure("oidc-membership-overview-transition")
            self.phase = "membership-lifecycle-" + action + "-access"
            expect_subject_access(current, 200 if action == "reactivate" else 401)
            if action == "reactivate":
                # The suspended ETag just accepted for reactivation must now be stale.
                active_etag = header(h, "ETag")
                if not active_etag or active_etag == previous_etag:
                    raise Failure("oidc-membership-reactivation-etag")
                self.phase = "membership-lifecycle-offboard"
                problem, _ = api.request("POST", member_path + ":offboard", lifecycle_body, (412,),
                                         {"Idempotency-Key": key("stale-offboard"), "If-Match": previous_etag})
                if problem["code"] != "PRECONDITION_FAILED":
                    raise Failure("oidc-offboarding-precondition")
                retained, headers = api.request("GET", member_path)
                if (retained != current or header(headers, "ETag") != active_etag or
                        direct_grants(api, retained) != original or membership_totals(api) != (human, service, active_grants)):
                    raise Failure("oidc-stale-offboarding-readback")
                expect_subject_access(retained, 200)
        self.phase = "membership-lifecycle-terminal"
        problem, _ = api.request("POST", member_path + ":reactivate", {"reason": "Check terminal offboarding"},
                                 (409,), {"Idempotency-Key": key("reactivate-offboarded"), "If-Match": header(h, "ETag")})
        retained, _ = api.request("GET", member_path)
        if problem["code"] != "CONFLICT" or retained != current or direct_grants(api, retained) != original:
            raise Failure("oidc-offboarding-terminal")
        subject.request("GET", member_path + "/access", expected=(401,))
        self.record("membership-lifecycle")
        self.phase = "shared-mapping"
        shared = self.provision(token, "shared", "owned")
        self.configure_catalog("shared")
        self.compose("up", "--detach", "--no-deps", "--no-build", "--force-recreate", "api")
        self.ready()
        api.request("GET", "/api/v1/capabilities")
        self.provision(self.token("wrong-organization"), "shared", "owned")
        Client(self.base, self.token("wrong-organization")).request("GET", "/api/v1/capabilities", expected=(401,))
        self.record("shared-mapping")
        self.phase = "realm-operations"
        page = self.realm_command("list", "--limit", "100")
        realm = next(item for item in page["items"] if item["id"] == shared["realmId"])
        for action, state in (("suspend", "suspended"), ("reactivate", "active")):
            arguments = ("--realm", realm["id"], "--revision", str(realm["revision"]),
                         "--operator", "owned-functional-oidc", "--reason", "Owned realm lifecycle")
            result = self.realm_command(action, *arguments)
            realm = result["realm"]
            if realm["state"] != state or result["tenantAccessSuspended"]:
                raise Failure("oidc-realm-transition")
            # A stale command must fail, not mutate or append another transition.
            try:
                self.realm_command(action, *arguments)
            except Failure as error:
                if str(error) != "child-failed":
                    raise
            else:
                raise Failure("oidc-realm-stale-accepted")
            retained = next(item for item in self.realm_command("list", "--limit", "100")["items"] if item["id"] == realm["id"])
            if retained != realm:
                raise Failure("oidc-realm-readback")
            api.request("GET", "/api/v1/capabilities", expected=(401,) if action == "suspend" else (200,))
        self.record("realm-operations")
        self.phase = "provider-outage"
        token = self.token()
        api = Client(self.base, token)
        api.request("GET", "/api/v1/capabilities")
        self.compose("stop", "--timeout", "10", "oidc")
        api.request("GET", "/api/v1/capabilities")
        invalid_header = {**token_header, "kid": "owned-unknown-key"}
        invalid_token = base64.urlsafe_b64encode(json.dumps(invalid_header).encode()).decode().rstrip("=") + "." + token.split(".", 1)[1]
        # An unknown key requires a refresh. While the issuer is stopped, this
        # is unavailable verification, not a completed signature rejection.
        problem, _ = Client(self.base, invalid_token).request("GET", "/api/v1/capabilities", expected=(503,))
        if problem["code"] != "DEPENDENCY_UNAVAILABLE":
            raise Failure("oidc-unknown-key-outage-classification")
        Client(self.base).request("GET", "/readyz")
        self.compose("start", "oidc")
        deadline = time.monotonic() + 60
        while True:
            try:
                token = self.token()
                break
            except Failure:
                if time.monotonic() >= deadline:
                    raise Failure("oidc-provider-recovery") from None
                time.sleep(0.5)
        api = Client(self.base, token)
        api.request("GET", "/api/v1/capabilities")
        # With key retrieval available, the same forged token is invalid.
        problem, _ = Client(self.base, invalid_token).request("GET", "/api/v1/capabilities", expected=(401,))
        if problem["code"] != "UNAUTHENTICATED":
            raise Failure("oidc-unknown-key-recovery-classification")
        self.record("provider-outage")
        self.phase = "scope-ceiling"
        # Set up a second directory page before enabling OAuth scope ceilings.
        # The scoped reader can then check the count without a Publisher write scope.
        publisher_ids = {row["id"] for row in directory_items(api, "/api/v1/publishers")}
        overview, _ = api.request("GET", "/api/v1/overview/publishers")
        assert publisher_ids and overview["count"] == {"value": len(publisher_ids), "limited": False}
        created, _ = mutate(api, "POST", "/api/v1/publishers", {
            "displayName": "OIDC directory publisher", "domains": ["publisher.example.test"]}, 201)
        assert created["id"] not in publisher_ids, "Publisher creation returned an existing ID"
        previous_instance = check_search_activity(api)
        self.configure_catalog("shared", scopes=True)
        self.compose("up", "--detach", "--no-deps", "--no-build", "--force-recreate", "api")
        self.ready()
        admin = Client(self.base, self.token(scope="catalog.read tenant.admin"))
        check_search_activity(admin, restarted_from=previous_instance)
        check_activity_refusal(api, challenge='Bearer error="insufficient_scope", scope="tenant.admin"')
        visible = self.verify_namespace_scope_retry(api, admin, shared["membershipId"])
        self.record("scope-ceiling")
        self.phase = "namespace-grants"
        reader_membership = self.verify_namespace_reader(admin, visible)
        self.verify_publisher_overview(shared["membershipId"], reader_membership, publisher_ids | {created["id"]})
        self.record("namespace-grants")
        self.phase = "review-submit-recovery"
        self.verify_review_submitter(reader_membership)
        self.record("review-submit-recovery")
        self.phase = "scope-claim-selector"
        self.verify_scope_claim_selector(shared["membershipId"], visible["id"])
        self.record("scope-claim-selector")
        self.phase = "identity-report"
        print("Independent HTTPS provider, tenancy, membership/realm, outage, discovery and scope cases passed.")
        identifier = self.compose("ps", "-q", "oidc", capture=True).decode().strip()
        engine = shlex.split(self.env.get("CATALOG_FUNCTIONAL_ENGINE_COMMAND", "docker"))
        digest = command(engine + ["container", "inspect", "--format", "{{.Image}}", identifier], self.env, 10, capture=True).decode().strip()
        # Read the pin from the resolved overlay, never maintain a second pin.
        configuration = decode(self.compose("config", "--format", "json", capture=True))
        reference = configuration["services"]["oidc"]["image"]
        pinned = reference.split("@", 1)[1]
        image_info = decode(command(engine + ["image", "inspect", reference], self.env, 10, capture=True))[0]
        if image_info["Id"] != digest or not any(item.endswith("@" + pinned) for item in image_info["RepoDigests"]):
            raise Failure("oidc-provider-image-drift")
        write_document(self.state / "oidc.json", {"configurationDigest": digest, "indexDigest": pinned})


if __name__ == "__main__":
    journey = OIDCJourney()
    try:
        journey.run()
    except Exception:
        write_document(journey.state / "oidc-failure.json", {"phase": journey.phase})
        raise
