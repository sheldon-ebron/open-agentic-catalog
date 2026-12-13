import hashlib
import unittest
from unittest import mock
from urllib.parse import urlencode

import large_registry


class LargeRegistryChecks(unittest.TestCase):
    def test_completed_snapshot_requires_the_accepted_response_for_every_page(self):
        retrievals = []
        for page in range(128):
            params = {"pageSize": 100}
            if page:
                params["pageToken"] = f"fixture-page-{page}"
            url = large_registry.SELECTED_URL + "?" + urlencode(params)
            digest = "sha256:" + hashlib.sha256(url.encode()).hexdigest()
            retrievals.append({
                "status": 200, "receivedBody": True, "reused": False,
                "requestedUrlDigest": digest, "finalUrlDigest": digest,
                "representationDigest": f"sha256:{page:064x}",
            })
        snapshot = {"state": "complete", "enumerationComplete": True, "memberCount": 12_800,
                    "reconcileCurrentView": True, "withdrawalAuthority": False, "retrievals": retrievals[:32]}
        fingerprint = hashlib.sha256(b"registry-list-snapshot-v1")
        for item in retrievals:
            fingerprint.update(b"\0" + item["representationDigest"].encode())
        snapshot["bodyDigest"] = "sha256:" + fingerprint.hexdigest()
        history = {"retrievals": retrievals[:32], "bodyDigest": snapshot["bodyDigest"]}
        large_registry.check_completed_snapshot(snapshot, history, retrievals)
        for page in (large_registry.BARRIER, 65):
            with self.subTest(page=page), mock.patch.dict(retrievals[page], representationDigest=retrievals[page - 1]["representationDigest"]):
                with self.assertRaisesRegex(AssertionError, "Registry body digest"):
                    large_registry.check_completed_snapshot(snapshot, history, retrievals)
        for record in (snapshot, history):
            with mock.patch.dict(record, bodyDigest="sha256:" + "f" * 64):
                with self.assertRaisesRegex(AssertionError, "Registry body digest"):
                    large_registry.check_completed_snapshot(snapshot, history, retrievals)
        with self.subTest(enumerationComplete=False), self.assertRaises(AssertionError):
            large_registry.check_completed_snapshot(dict(snapshot, enumerationComplete=False), history, retrievals)

        # A failed attempt at the restart barrier and its retry share a URL.
        for change in ({"status": 503}, {"receivedBody": False}, {"reused": True},
                       {"finalUrlDigest": retrievals[0]["finalUrlDigest"]}, {"representationDigest": ""}):
            with self.subTest(change=change), mock.patch.dict(retrievals[large_registry.BARRIER], change):
                with self.assertRaises(AssertionError):
                    large_registry.check_completed_snapshot(snapshot, history, retrievals)
        with self.assertRaises(AssertionError):
            large_registry.check_completed_snapshot(snapshot, history, retrievals[:-1])
        with self.assertRaises(AssertionError):
            large_registry.check_completed_snapshot(snapshot, history, retrievals[:-1] + [retrievals[-2]])

    def test_evidence_reads_reject_traffic_even_when_page_progress_is_unchanged(self):
        fixture = mock.Mock()
        fixture.request.side_effect = [
            ({"requests": [0, 1], "dataRequests": count}, {}) for count in (3, 3, 3, 4)
        ]
        with large_registry.no_registry_requests(fixture):
            pass
        with self.assertRaisesRegex(AssertionError, "new Registry request"), large_registry.no_registry_requests(fixture):
            pass
        self.assertEqual(fixture.request.call_args_list, [mock.call("GET", "/large-registry/control")] * 4)

    def test_inventory_read_follows_opaque_cursors_with_source_and_freshness_filters(self):
        api = mock.Mock()
        api.request.side_effect = [
            ({"items": [{"identifier": "first"}], "nextCursor": "cursor+/="}, {}),
            ({"items": [{"identifier": "second"}]}, {}),
        ]
        self.assertEqual(large_registry.members(api, "source"), {"first", "second"})
        endpoint = "/api/v1/observations?sourceId=source&freshness=current&limit=100"
        self.assertEqual(api.request.call_args_list, [
            mock.call("GET", endpoint),
            mock.call("GET", endpoint + "&cursor=cursor%2B%2F%3D"),
        ])

    def test_inventory_read_rejects_duplicate_members_and_excess_pages(self):
        api = mock.Mock()
        api.request.return_value = ({"items": [{"identifier": "duplicate"}], "nextCursor": "next"}, {})
        with self.assertRaisesRegex(AssertionError, "repeated an identifier"):
            large_registry.members(api, "source")
        self.assertEqual(api.request.call_count, 2)

        api.reset_mock()
        api.request.return_value = ({"items": [], "nextCursor": "nonterminal"}, {})
        with self.assertRaisesRegex(AssertionError, "pagination exceeded its bound"):
            large_registry.members(api, "source")
        self.assertEqual(api.request.call_count, 129)

    def test_job_poll_accepts_only_the_expected_disposition(self):
        def poll(label, observe, *, timeout):
            self.assertTrue(label.startswith("Registry Job "))
            self.assertEqual(timeout, 180)
            self.assertIsNone(observe())
            return observe()

        for expected, terminal in (("succeeded", "succeeded"), ("waiting", "waiting"),
                                   ("failure", "failed"), ("failure", "dead_letter")):
            with self.subTest(expected=expected, terminal=terminal), mock.patch.object(large_registry, "wait_until", poll):
                api = mock.Mock()
                returned = {"state": terminal}
                api.request.side_effect = [({"state": "running"}, {}), (returned, {})]
                self.assertEqual(large_registry.wait_for_job(api, "job", expected), returned)
                self.assertEqual(api.request.call_args_list, [mock.call("GET", "/api/v1/jobs/job")] * 2)

        api = mock.Mock()
        api.request.side_effect = [({"state": "running"}, {}), ({"state": "cancelled"}, {})]
        with mock.patch.object(large_registry, "wait_until", poll), self.assertRaisesRegex(
            AssertionError, "Registry Job ended unexpectedly"
        ):
            large_registry.wait_for_job(api, "job", "succeeded")
