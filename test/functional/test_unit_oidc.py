import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import Mock, call, patch

import oidc
import runner


class OIDCTests(unittest.TestCase):
    def test_activity_waits_for_one_completed_search_without_repeating_it(self):
        process = {"role": "api", "instanceId": "new-api", "startedAt": "2026-01-02T12:00:00Z"}

        def activity(count):
            return ({**process, "scope": "responding_api_process", "source": "process_memory",
                     "controlSearch": {"outcomes": [{"outcome": "succeeded", "completed": str(count)}]}},
                    {"Cache-Control": "no-store"})

        search = call("POST", "/api/v1/catalog/search", {"origins": ["local"], "limit": 1})
        for final_count in (1, 2):
            client = Mock()
            client.request.side_effect = [(process, {}), activity(0), ({"items": [{"type": "local"}], "partial": False}, {}),
                                          activity(0), activity(final_count)]
            with self.subTest(count=final_count), patch("federation.time.sleep"):
                if final_count == 1:
                    self.assertEqual(oidc.check_search_activity(client, restarted_from="old-api"), "new-api")
                else:
                    with self.assertRaisesRegex(AssertionError, "counted"):
                        oidc.check_search_activity(client, restarted_from="old-api")
                self.assertEqual(client.request.call_args_list.count(search), 1)

    def test_filtered_role_directory_rejects_stale_revision_and_wrong_state(self):
        role = {"id": "role", "name": "Temporary reader", "revision": 3, "state": "archived", "permissions": ["namespace.read"]}
        for active, archived in (([], [role]), ([], [dict(role, revision=2)]), ([role], [role])):
            admin = Mock()
            admin.request.side_effect = [({"items": active}, {}), ({"items": archived}, {})]
            with self.subTest(active=active, archived=archived):
                if not active and archived == [role]:
                    oidc.verify_role_directory(admin, role)
                else:
                    with self.assertRaises(AssertionError):
                        oidc.verify_role_directory(admin, role)

    def test_revoked_assignment_is_retained_in_impact_but_only_original_grant_is_effective(self):
        admin, reader = Mock(), Mock()
        grant = {"id": "sibling", "roleDefinitionId": "custom", "membershipId": "member",
                 "namespaceId": "other", "revision": 2, "state": "revoked"}
        admin.request.return_value = ({"items": [grant]}, {})
        original = {"assignment": {"id": "original"}}
        reader.request.return_value = ({"items": [original]}, {})
        oidc.verify_assignment_views(admin, reader, {"id": "custom"}, grant, "original")
        for extra in ("unrelated", "sibling", "original"):
            with self.subTest(extra=extra), self.assertRaisesRegex(runner.Failure, "effective-assignments"):
                reader.request.return_value = ({"items": [original, {"assignment": {"id": extra}}]}, {})
                oidc.verify_assignment_views(admin, reader, {"id": "custom"}, grant, "original")

    def test_configuration_has_only_the_selected_mapping(self):
        with tempfile.TemporaryDirectory() as directory:
            journey = object.__new__(oidc.OIDCJourney)
            journey.fixture = Path(directory)
            journey.issuer = "https://catalog-oidc:12345/realms/catalog"
            for mode in ("dedicated", "shared"):
                journey.configure_catalog(mode, scopes=True)
                value = runner.read_document(journey.fixture / "oidc-catalog.json")
                self.assertEqual(value["environment"], "production")
                auth = value["auth"]
                self.assertEqual(auth["issuer"], journey.issuer)
                self.assertTrue(auth["enforceScopes"])
                self.assertEqual("dedicatedTenantId" in auth, mode == "dedicated")
                self.assertEqual("organizationClaim" in auth, mode == "shared")
                self.assertEqual(auth["trustBundleFile"], "/fixture/trust/functional-ca.pem")

    def test_provider_identity_requires_both_digests(self):
        valid = {"configurationDigest": "sha256:" + "a" * 64, "indexDigest": "sha256:" + "b" * 64}
        self.assertTrue(runner.valid_oidc_identity(valid))
        for value in (None, [], {}, {"configurationDigest": valid["configurationDigest"]}, {**valid, "extra": "secret"}, {**valid, "indexDigest": 1}, {**valid, "indexDigest": "latest"}):
            self.assertFalse(runner.valid_oidc_identity(value))

    def test_realm_is_ephemeral_service_only(self):
        with patch.object(Path, "read_bytes", return_value=b'{"realm":"catalog","clients":[]}'):
            value = oidc.realm_template("private-secret")
        self.assertCountEqual([client["clientId"] for client in value["clients"]],
                              ["catalog", "namespace-reader", "namespace-reader-control", "unknown", "wrong-audience", "wrong-organization"])
        fixture_scope, = [scope for scope in value["clientScopes"] if scope["name"] == oidc.SCP_FIXTURE_SCOPE]
        self.assertEqual(fixture_scope["attributes"]["include.in.token.scope"], "false")
        mapper, = fixture_scope["protocolMappers"]
        self.assertEqual(mapper["config"]["claim.name"], "scp")
        self.assertEqual(mapper["config"]["jsonType.label"], "String")
        self.assertEqual(mapper["config"]["claim.value"], "catalog.read")
        scopes = {scope["name"] for scope in value["clientScopes"]} - {oidc.SCP_FIXTURE_SCOPE}
        self.assertEqual(scopes, {"catalog.read", "catalog.write", "catalog.review", "tenant.admin", "publishers.read"})
        for client in value["clients"]:
            self.assertTrue(client["serviceAccountsEnabled"])
            self.assertFalse(client["standardFlowEnabled"])
            self.assertFalse(client["directAccessGrantsEnabled"])
            self.assertFalse(client["publicClient"])
            self.assertEqual(client["secret"], "private-secret")
            self.assertEqual(client["defaultClientScopes"], [])
            expected = {"catalog": scopes | {oidc.SCP_FIXTURE_SCOPE}, "namespace-reader": scopes, "namespace-reader-control": {"catalog.read"}}
            self.assertEqual(set(client["optionalClientScopes"]), expected.get(client["clientId"], set()))

    def test_progress_and_identity_cannot_be_skipped(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory)
            self.assertEqual(runner.oidc_progress(path), [])
            for invalid in ({"completed": ["shared-mapping"]}, {"completed": [], "extra": True}):
                runner.write_document(path / "oidc-cases.json", invalid)
                with self.assertRaises(runner.Failure):
                    runner.oidc_progress(path)
        base = {"profile": "oidc", "images": {"api": {}}, "servedVersion": {"commit": "x"}, "smoke": {"checkCount": 1},
                "oidc": {"configurationDigest": "sha256:" + "a" * 64, "indexDigest": "sha256:" + "b" * 64}, "oidcCases": runner.OIDC_CASES}
        for field in ("oidc", "oidcCases"):
            report = json.loads(json.dumps(base))
            del report[field]
            self.assertFalse(runner.finalize(report, list(runner.OIDC_STEPS), "", True))
        incomplete = {**base, "oidcCases": runner.OIDC_CASES[:-1]}
        self.assertFalse(runner.finalize(incomplete, list(runner.OIDC_STEPS), "", True))
        self.assertTrue(runner.finalize(base, list(runner.OIDC_STEPS), "", True))
        self.assertEqual(base["qualification"], "independent-oidc-profile")
