"""Recover a real Catalog while the publication receiver keeps its own PostgreSQL ledger."""

from datetime import datetime
import hashlib
import json
import os
import re
import secrets
import sys
from uuid import UUID

from core import mutate, records, snapshot
from federation import wait_until
from journeys import header
from pitr_recovery import PITRRecovery, valid_evidence as valid_pitr
from publication_report import (DATABASE, RECOVERY_CALLBACK_ORIGIN, SOURCE, TENANT, check_observation, current_snapshot, grant_reader,
                                install_signer, private_write, publication_trigger, read_report)
from runner import DIGEST, record_scenario_failure, write_document


ORIGIN = "https://federation-fixture:8443"
CALLBACK = RECOVERY_CALLBACK_ORIGIN + "/webhook"


def valid_evidence(value, physical):
    """Check both timelines, the independent ledger, and the duplicate observation window."""
    if not isinstance(value, dict) or not valid_pitr(physical, missing_wal=False):
        return False
    try:
        first, later, restored, fresh = [value[key] for key in ("target", "later", "restored", "fresh")]
        for checkpoint in (first, later, restored, fresh):
            if not (str(UUID(checkpoint["id"])) == checkpoint["id"]
                    and re.fullmatch(r'"[a-f0-9]{64}"', checkpoint["etag"])
                    and all(type(checkpoint[k]) is int and checkpoint[k] >= 0 for k in ("generation", "delivery", "capacity"))):
                return False
        before, after = value["readsBeforeDuplicate"], value["readsAfterDuplicate"]
        receipts = value["receipts"]
        accepted = value["acceptedBodyDigests"]
        original, refusal, duplicate, delivered = [value["deliveries"][key] for key in ("original", "refused", "redelivered", "fresh")]
        return (value["targetName"] == physical["targetName"]
                and first == restored and len({first["id"], later["id"], fresh["id"]}) == 3
                and len({first["etag"], later["etag"], fresh["etag"]}) == 3
                and first["generation"] < later["generation"] and first["generation"] < fresh["generation"]
                and first["delivery"] + 1 == later["delivery"] and fresh["delivery"] == first["delivery"]
                and first["capacity"] == later["capacity"] == fresh["capacity"]
                and value["origin"] == ORIGIN and value["callback"] == CALLBACK
                and re.fullmatch(r"[0-9]{1,20}", value["receiverSystemIdentifier"]) is not None
                and value["receiverSystemIdentifier"] != physical["systemIdentifier"]
                and datetime.fromisoformat(value["receiverServerStartedAt"]).tzinfo is not None
                and all(DIGEST.fullmatch(value[k]) for k in ("programDigest", "backupManifestDigest", "checkpointDigest"))
                and before == after and set(before) == {"snapshots", "losses"}
                and all(type(n) is int and n > 0 for counts in (before, after) for n in counts.values())
                and len(accepted) == 4 and all(DIGEST.fullmatch(digest) for digest in accepted)
                and accepted[0] == accepted[2] and len(set(accepted)) == 3
                and original == duplicate and original["status"] == delivered["status"] == 204 and refusal["status"] == 410
                and original["endpointId"] == delivered["endpointId"] != refusal["endpointId"]
                and all(str(UUID(d["endpointId"])) == d["endpointId"] for d in (original, refusal))
                and [d["eventId"] for d in (original, refusal, delivered)] == [r["event"]["id"] for r in receipts]
                and value["startupReads"] == {"snapshots": 1, "losses": 1}
                and all(type(n) is int for n in value["startupReads"].values())
                and len(receipts) == 3 and len({r["event"]["id"] for r in receipts}) == 3
                and all(r["event"]["source"] == SOURCE and r["event"]["action"] == "publication.activated"
                        and str(UUID(r["event"]["id"])) == r["event"]["id"]
                        and r["event"]["targetId"] == point["id"]
                        and datetime.fromisoformat(r["accepted"]).tzinfo and datetime.fromisoformat(r["completed"]).tzinfo
                        for r, point in zip(receipts, (first, later, fresh), strict=True)))
    except (KeyError, TypeError, ValueError, AttributeError):
        return False


class ReceiverRecovery(PITRRecovery):
    def receiver_sql(self, statement):
        return self.sql(statement, "report-db", DATABASE)

    def read_counts(self):
        return self.receiver.request("GET", "/report-read-counts")[0]

    def accepted_body(self, count):
        observation = self.receiver.request("GET", "/report-accepted")[0]
        assert observation["count"] == count and DIGEST.fullmatch(observation["digest"])
        return observation["digest"]

    def receipts(self):
        rows = self.receiver_sql("SELECT coalesce(json_agg(json_build_object('source',source,'id',id,'event',event,'accepted',accepted_at,"
                                 "'completed',completed_at) ORDER BY id),'[]') FROM publication_receiver_inbox")
        receipts = {}
        for row in json.loads(rows):
            assert row.pop("source") == row["event"]["source"] == SOURCE
            identifier = row.pop("id")
            assert identifier == row["event"]["id"] and identifier not in receipts
            receipts[identifier] = row
        return receipts

    def checkpoint(self, active, trigger, losses):
        def matches():
            rendered = read_report(self.output)
            if not check_observation(rendered, trigger, active) or not rendered.get("lossCountsObservedAt"):
                return None
            if (rendered["deliveryLossCount"], rendered["capacityLossCount"]) != losses:
                return None
            stored = json.loads(self.receiver_sql("SELECT json_build_array(last_success,delivery_loss,capacity_loss,"
                    "attempted_at,loss_observed_at,failure) FROM publication_receiver_report WHERE singleton"))
            if (stored[:3] == [rendered["lastSuccessfulObservation"], *losses] and not stored[5]
                    and all(datetime.fromisoformat(stored[i]) == datetime.fromisoformat(rendered[field])
                            for i, field in ((3, "lastAttemptAt"), (4, "lossCountsObservedAt")))):
                return rendered
            return None
        return wait_until("matching stored and rendered receiver checkpoint", matches)

    def loss_counts(self):
        value, _ = self.reader.request("GET", "/api/v1/webhooks/reconciliation")
        return value["deliveryLossCount"], value["capacityLossCount"]

    def retire_seed_release(self, kind):
        # Give each timeline different published bytes, so a report retaining
        # the old ETag cannot pass merely by switching the snapshot ID.
        record, = [row for row in records(self.api) if row["resource"]["kind"] == kind]
        path = "/api/v1/listing-releases/" + record["release"]["id"]
        _, headers = self.api.request("GET", path)
        mutate(self.api, "POST", path + ":retire", {"reason": "Change the recovery fixture publication"},
               etag=header(headers, "ETag"))

    def activate(self):
        selected = snapshot(self.api)
        active = current_snapshot(self.reader, self.snapshots, selected["id"])
        return active, publication_trigger(self, active["id"], "publication.activated")

    def start(self, service):
        self.compose("up", "--no-deps", "--detach", "--wait", "--wait-timeout", "60", service)

    def register_publication(self, url):
        return mutate(self.api, "POST", "/api/v1/webhooks", {"name": "Recovery receiver", "url": url,
                      "eventTypes": ["publication.activated"]}, 201)[0]

    def setup_report(self):
        inputs = self.fixture / "publication-report"
        self.output = self.fixture / "publication-report-output/report.json"
        self.reader, self.snapshots, *_ = grant_reader(self)
        self.endpoint = self.register_publication(CALLBACK)
        install_signer(inputs, self.endpoint)
        private_write(inputs / "ca.pem", (self.fixture / "trust/functional-ca.pem").read_bytes())
        password = secrets.token_hex(24)
        owner = {"server": "report-db", "database": "postgres"}
        self.sql("CREATE ROLE publication_receiver LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT "
                 "NOREPLICATION NOBYPASSRLS PASSWORD '" + password + "'", **owner)
        self.compose("exec", "-T", "report-db", "createdb", "-U", "catalog", "--owner=publication_receiver", DATABASE)
        self.sql("REVOKE CONNECT ON DATABASE publication_receiver FROM PUBLIC", **owner)
        assert self.sql("SELECT count(*) FROM pg_roles WHERE rolname='publication_receiver'") == "0"
        private_write(inputs / "receiver.dsn", ("postgres://publication_receiver:" + password
                      + "@report-db:5432/publication_receiver?sslmode=disable").encode())
        self.report_args = ["--origin", ORIGIN, "--tenant", TENANT, "--host", "127.0.0.1",
                            "--database-file", "/report-inputs/receiver.dsn"]
        self.compose("run", "--rm", "--no-deps", "publication-report", "init", *self.report_args)
        assert self.receiver_sql("SELECT concat_ws('|',origin,tenant,host) FROM publication_receiver_settings") == f"{ORIGIN}|{TENANT}|127.0.0.1"
        self.server_id = self.receiver_sql("SELECT system_identifier FROM pg_control_system()")
        self.server_started = self.receiver_sql("SELECT pg_postmaster_start_time()")
        assert self.server_id != self.pitr["systemIdentifier"]
        self.start("publication-report")
        wait_until("receiver startup reconciliation", lambda: (read_report(self.output) or {}).get("lossCountsObservedAt"))
        assert self.receipts() == {}

    def pending(self, event_id):
        assert self.sql(f"SELECT published_at IS NULL AND lease_owner IS NULL FROM outbox_events WHERE tenant_id='{TENANT}' AND id='{event_id}'") == "t"
        assert self.sql(f"SELECT count(*) FROM webhook_deliveries WHERE tenant_id='{TENANT}' AND event_id='{event_id}'") == "0"

    def completed_receipt(self, trigger):
        entry = self.receipts()[trigger["id"]]
        assert entry["event"] == trigger and entry["accepted"] and entry["completed"]
        return entry

    def run(self):
        self.compose("stop", "--timeout", "20", "worker", "peer-archives")
        self.stopped("worker", "peer-archives")
        self.base_backup()
        self.stage("baseline")
        self.setup_report()
        self.plan = self.ctl("migrate", "plan", "--config", "/config/config.json")
        self.profiles = self.ctl("profiles", "verify")
        self.database_properties = self.database_settings()
        self.version = int(self.sql("SHOW server_version_num"))
        self.marker_a = self.namespace()["id"]
        first, event = self.activate()
        low = self.loss_counts()
        self.pending(event["id"])
        self.capture_target()

        self.stage("later-changes")
        self.start("worker")
        first_delivery = self.delivery(self.endpoint, event["id"])
        assert first_delivery["responseStatus"] == 204
        original_body = self.accepted_body(1)
        self.checkpoint(first, event, low)
        first_receipt = self.completed_receipt(event)
        refusal = self.register_publication(ORIGIN + "/webhooks/events")
        self.configure(refusal, status=410)
        self.retire_seed_release("agent")
        later, later_event = self.activate()
        assert self.delivery(self.endpoint, later_event["id"])["responseStatus"] == 204
        rejected = self.delivery(refusal, later_event["id"], "dead_letter", label="terminal-response", attempt=1)
        assert rejected["responseStatus"] == 410 and not rejected.get("nextAttemptAt")
        later_body = self.accepted_body(2)
        self.checkpoint(later, later_event, low)
        self.marker_b = self.namespace()["id"]
        self.compose("stop", "--timeout", "20", "worker", "publication-report")
        self.stopped("worker", "publication-report")
        high = self.loss_counts()
        assert high == (low[0] + 1, low[1])
        self.compose("run", "--rm", "--no-deps", "publication-report", "reconcile", *self.report_args,
                     "--ca-file", "/report-inputs/ca.pem", "--token-file", "/report-inputs/catalog-token",
                     "--output", "/report-output/report.json")
        later_checkpoint = self.checkpoint(later, None, high)
        later_receipt = self.completed_receipt(later_event)
        previous = self.receipts()
        assert previous == {event["id"]: first_receipt, later_event["id"]: later_receipt}
        self.compose("stop", "--timeout", "20", "api")
        self.archive_and_stop(missing_wal=False)
        self.restore_target()

        self.stage("runtime")
        self.stopped("api", "worker", "publication-report", "postgres")
        offline_reads = self.read_counts()
        self.output.unlink()  # Remove only this drill's rendered copy; keep the receiver ledger.
        self.compose("run", "--rm", "--no-deps", "publication-report", "render", *self.report_args,
                     "--output", "/report-output/report.json")
        assert self.checkpoint(later, None, high) == later_checkpoint
        assert self.read_counts() == offline_reads
        self.env["CATALOG_FUNCTIONAL_BACKUP_DATABASE"] = "restored"
        self.start("api")
        self.verify_runtime_login("api")
        self.stopped("worker", "postgres", "publication-report")
        assert self.sql(f"SELECT count(*) FROM publication_snapshots WHERE tenant_id='{TENANT}' AND id='{later['id']}'") == "0"
        self.pending(event["id"])
        assert self.receiver_sql("SELECT system_identifier FROM pg_control_system()") == self.server_id
        assert self.receiver_sql("SELECT pg_postmaster_start_time()") == self.server_started
        assert self.receipts() == previous
        restored = current_snapshot(self.reader, self.snapshots, first["id"])
        assert restored == first and self.loss_counts() == low
        before = self.read_counts()
        self.start("publication-report")
        baseline = self.checkpoint(restored, None, low)
        reads = self.read_counts()
        startup_reads = {key: reads[key] - before[key] for key in ("snapshots", "losses")}
        assert startup_reads == {"snapshots": 1, "losses": 1}
        self.stopped("worker")
        self.start("worker")
        duplicate = self.delivery(self.endpoint, event["id"])
        for delivery in (first_delivery, duplicate):
            assert (delivery["endpointId"], delivery["eventId"], delivery["tenantId"], delivery["responseStatus"]) == (
                self.endpoint["endpoint"]["id"], event["id"], TENANT, 204)
        replayed_body = self.accepted_body(3)
        assert replayed_body == original_body, "redelivery changed the signed CloudEvent body"
        # Hold the inode so it cannot be reused. A replacement after the 204
        # proves the receiver completed another process/render pass.
        for _ in range(2):
            with self.output.open("rb") as observed:
                wait_until("post-duplicate receiver pass", lambda: self.output.stat().st_ino != os.fstat(observed.fileno()).st_ino)
        assert self.checkpoint(restored, None, low) == baseline
        after = self.read_counts()
        assert reads == after and self.receipts() == previous
        self.verify_runtime_login("worker")
        self.retire_seed_release("mcp_server")
        fresh, fresh_event = self.activate()
        delivered = self.delivery(self.endpoint, fresh_event["id"])
        assert delivered["responseStatus"] == 204 and self.loss_counts() == low
        fresh_body = self.accepted_body(4)
        self.checkpoint(fresh, fresh_event, low)
        assert self.read_counts() == {"snapshots": after["snapshots"] + 1, "losses": after["losses"]}
        final = self.completed_receipt(fresh_event)
        assert self.receipts() == {**previous, fresh_event["id"]: final}
        self.pitr["historicalRecoveryTested"] = True

        def point(active, losses):
            return {k: active[k] for k in ("id", "etag", "generation")} | {"delivery": losses[0], "capacity": losses[1]}

        evidence = {"targetName": self.point, "target": point(first, low), "later": point(later, high), "restored": point(restored, low),
                    "fresh": point(fresh, low), "readsBeforeDuplicate": reads, "readsAfterDuplicate": after,
                    "receipts": [first_receipt, later_receipt, final], "origin": ORIGIN, "callback": CALLBACK,
                    "receiverSystemIdentifier": self.server_id, "receiverServerStartedAt": self.server_started,
                    "backupManifestDigest": self.evidence["backupManifestDigest"],
                    "checkpointDigest": "sha256:" + hashlib.sha256(json.dumps(baseline, sort_keys=True).encode()).hexdigest(),
                    "programDigest": "sha256:" + hashlib.sha256((self.fixture / "publication-report/receiver").read_bytes()).hexdigest(),
                    "startupReads": startup_reads, "acceptedBodyDigests": [original_body, later_body, replayed_body, fresh_body],
                    "deliveries": {stage: {"status": d["responseStatus"], "endpointId": d["endpointId"], "eventId": d["eventId"]}
                                   for stage, d in (("original", first_delivery), ("refused", rejected),
                                                    ("redelivered", duplicate), ("fresh", delivered))}}
        assert valid_evidence(evidence, self.pitr)
        write_document(self.state / "receiver-recovery.json", evidence)
        write_document(self.state / "pitr-recovery.json", self.pitr)
        self.phase("complete")


if __name__ == "__main__":
    try:
        if sys.argv[1:] or os.environ.get("CATALOG_FUNCTIONAL_PROFILE") != "pitr-report":
            raise ValueError("invalid receiver recovery selection")
        ReceiverRecovery(os.environ).run()
    except Exception as error:
        record_scenario_failure("pitr_report", error)
        raise SystemExit("Receiver recovery failed; inspect the reported phase and source location.") from None
