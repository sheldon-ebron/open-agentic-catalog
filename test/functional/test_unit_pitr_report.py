"""A passing receiver recovery report must bind the surviving ledger and both timelines."""

import copy
import unittest
from uuid import UUID

from pitr_report import CALLBACK, ORIGIN, SOURCE, valid_evidence
from test_unit_pitr_recovery import physical_evidence
import runner


def receiver_physical():
    physical = physical_evidence()
    del physical["missingWALRejected"]
    return physical


def receiver_evidence():
    def point(number, generation, loss):
        return {"id": str(UUID(int=number)), "etag": '"' + str(number) * 64 + '"',
                "generation": generation, "delivery": loss, "capacity": 4}
    target, later, fresh = point(1, 7, 2), point(2, 8, 3), point(3, 8, 2)
    timestamp = "2026-11-29T01:00:00+00:00"
    receipts = [{"event": {"id": str(UUID(int=n)), "source": SOURCE, "action": "publication.activated",
                           "targetId": p["id"]}, "accepted": timestamp, "completed": timestamp}
                for n, p in enumerate((target, later, fresh), start=10)]
    digest = "sha256:" + "a" * 64
    def delivery(receipt, endpoint, status):
        return {"eventId": receipt["event"]["id"], "endpointId": str(UUID(int=endpoint)), "status": status}

    return {"targetName": "catalog-pitr-012345abcdef",
            "target": target, "later": later, "restored": target.copy(), "fresh": fresh, "receipts": receipts,
            "receiverSystemIdentifier": "9876543", "receiverServerStartedAt": timestamp, "origin": ORIGIN,
            "acceptedBodyDigests": ["sha256:" + char * 64 for char in "abac"],
            "callback": CALLBACK, "startupReads": {"snapshots": 1, "losses": 1}, "backupManifestDigest": digest,
            "deliveries": {"original": delivery(receipts[0], 20, 204), "refused": delivery(receipts[1], 21, 410),
                           "redelivered": delivery(receipts[0], 20, 204), "fresh": delivery(receipts[2], 20, 204)},
            "programDigest": digest, "checkpointDigest": digest, "readsBeforeDuplicate": {"snapshots": 7, "losses": 3},
            "readsAfterDuplicate": {"snapshots": 7, "losses": 3}}


class ReceiverRecoveryTests(unittest.TestCase):
    def test_deliveries_require_valid_uuids_for_both_endpoints(self):
        for deliveries, endpoint in ((("original", "redelivered", "fresh"), ""),
                                     (("refused",), None), (("refused",), "not-a-uuid"),
                                     (("refused",), UUID(int=21).hex)):
            with self.subTest(deliveries=deliveries, endpoint=endpoint):
                evidence = receiver_evidence()
                for stage in deliveries:
                    evidence["deliveries"][stage]["endpointId"] = endpoint
                self.assertFalse(valid_evidence(evidence, receiver_physical()))

    def test_rejects_wrong_timeline_checkpoint_receipt_and_extra_reads(self):
        physical = receiver_physical()
        good = receiver_evidence()
        self.assertTrue(valid_evidence(good, physical))
        for path, wrong in [(("receiverSystemIdentifier",), physical["systemIdentifier"]), (("later", "delivery"), 2),
                            (("restored", "capacity"), 0), (("restored", "etag"), good["later"]["etag"]),
                            (("fresh", "id"), good["later"]["id"]), (("later", "etag"), good["target"]["etag"]), (("receipts", 0, "completed"), None),
                            (("receipts", 0, "event", "targetId"), good["later"]["id"]),
                            (("deliveries", "redelivered", "eventId"), good["receipts"][2]["event"]["id"]),
                            (("acceptedBodyDigests", 2), "sha256:" + "d" * 64),
                            (("deliveries", "redelivered", "status"), 401), (("startupReads", "losses"), 0),
                            (("startupReads", "losses"), True), (("readsAfterDuplicate", "snapshots"), 7.0),
                            (("readsAfterDuplicate", "snapshots"), 8), (("readsAfterDuplicate", "losses"), 4)]:
            with self.subTest(path=path, wrong=wrong):
                changed = copy.deepcopy(good)
                parent = changed
                for part in path[:-1]:
                    parent = parent[part]
                parent[path[-1]] = wrong
                self.assertFalse(valid_evidence(changed, physical))

    def test_profile_requires_physical_and_receiver_evidence_and_cleanup(self):
        report = {"profile": "pitr-report", "runId": "functional-012345abcdef", "images": {"api": "owned"},
                  "servedVersion": {"version": "functional"}, "smoke": {"retained": True},
                  "pitrRecovery": receiver_physical(), "receiverRecovery": receiver_evidence()}
        steps = list(runner.selected_steps("pitr-report"))
        self.assertTrue(runner.finalize(report.copy(), steps, "", True))
        other_target = "catalog-pitr-abcdef012345"
        other = dict(report, runId="functional-abcdef012345",
                     pitrRecovery=dict(report["pitrRecovery"], targetName=other_target),
                     receiverRecovery=dict(report["receiverRecovery"], targetName=other_target))
        self.assertTrue(runner.finalize(other.copy(), steps, "", True))
        mixed = dict(report, receiverRecovery=other["receiverRecovery"])
        self.assertFalse(runner.finalize(mixed, steps, "", True))
        self.assertEqual(mixed["failureCode"], "missing-receiver-recovery-evidence")
        invalid = copy.deepcopy(report)
        invalid["receiverRecovery"]["deliveries"]["refused"]["endpointId"] = None
        self.assertFalse(runner.finalize(invalid, steps, "", True))
        self.assertEqual(invalid["failureCode"], "missing-receiver-recovery-evidence")
        for missing in ("pitrRecovery", "receiverRecovery"):
            candidate = report.copy()
            del candidate[missing]
            self.assertFalse(runner.finalize(candidate, steps, "", True))
        self.assertFalse(runner.finalize(report.copy(), steps, "", False))
