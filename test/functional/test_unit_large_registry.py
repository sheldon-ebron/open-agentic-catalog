import unittest
from unittest import mock

import large_registry


class LargeRegistryChecks(unittest.TestCase):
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
