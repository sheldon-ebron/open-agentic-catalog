"""Packaged comparisons use native child evidence and phase-local statistics."""
import copy
import unittest

import compare
from evidence_test_helpers import report


def trial(public=False):
    mode = "public-delivery" if public else "smoke"
    child = report()
    settings = compare.runner.workload_settings(mode, {})
    child["profile"] = settings | {"port": 12345}
    for key, seconds, start in (("warmup", settings["warmupSeconds"], 1000), ("measured", settings["seconds"], 6000)):
        phase = copy.deepcopy(child["measured"])
        phase.update(elapsedSeconds=seconds, startedAtUnixMillis=start, issuanceEndedAtUnixMillis=start+seconds*1000, finishedAtUnixMillis=start+seconds*1000)
        child[key] = phase
    memory = {role: {"memoryLimitBytes": 100} for role in ("api", "worker", "postgres")}
    containers = {role: {"containerId": digit*64, "startedAt": "2026-01-01T10:00:00Z", "restarts": 0, "oomKilled": False}
                  for role, digit in zip(memory, "abc", strict=True)}
    sample = {"resources": memory, "database": {"databaseStatsReset": 0, "walStatsReset": 0, "walBytes": 100}, "api": {}, "containers": containers}
    length = settings["seconds"] + settings["warmupSeconds"]
    end = 2 * length + 4 if public else length + 2
    samples = [copy.deepcopy(sample) | {"startedElapsedSeconds": n, "elapsed": n+1} for n in range(0, end, 10)]
    result = {
        "profile": mode, "version": 1, "status": "passed-development-diagnostic", "cleanup": "passed",
        "workerDrain": {"status": "passed", "nonterminalJobs": 0, "pendingOutbox": 0},
        "source": {"commit": "a"*40, "sourceDigest": "sha256:"+"b"*64}, "runId": "c"*24, "imageId": "sha256:"+"d"*64,
        "servedVersion": {"commit": "a"*40, "service": "catalog", "version": "performance", "ardProfile": "ard", "aiCatalogProfile": "ai"},
        "settings": settings, "containerBaseline": containers, "samples": samples,
        "final": sample | {"startedElapsedSeconds": end+1, "elapsed": end+2},
        "postgresSharedMemoryBytes": 256 << 20, "observation": {"maximumGapSeconds": 45},
        "wallClockCorrelation": "available", "workload": child,
        "phaseWindows": {mode: {"startedElapsedSeconds": 1, "finishedElapsedSeconds": 1+length}},
    }
    if public:
        manifest = {"entries": 1001, "etag": '"manifest"', "digest": child["responseDigest"], "bytes": 200}
        result.update(dataset={"ardEntries": 1001, "localReleases": 1000},
                      seedResult={"status": "passed", "stage": "inventory", "completedLocalRecords": 997,
                                  "inventory": {"fixtureVersion": 2, "listingReleases": 1000}},
                      preSeedDrain=copy.deepcopy(result["workerDrain"]), seedDrain=copy.deepcopy(result["workerDrain"]),
                      publicDelivery={"manifest": manifest, "smallManifest": {"entries": 4},
                                      "checks": dict.fromkeys(("activation", "unpublish", "rollback", "staleMembershipRefused", "host", "audience", "access"), True)})
        child["baselineResults"] = 1001
        child["profile"].update(scenario="public", public=manifest | {"conditional": False})
        conditional = copy.deepcopy(child)
        conditional["profile"]["public"]["conditional"] = True
        for key in ("measured", "warmup"):
            conditional[key]["successfulResponseBytes"] = 0
        result["readScenarios"] = {"public-conditional": conditional}
        result["phaseWindows"] = {"public-full": result["phaseWindows"][mode],
                                  "public-conditional": {"startedElapsedSeconds": length+2, "finishedElapsedSeconds": 2*length+2}}
    return result


def repeat(first):
    return copy.deepcopy(first) | {"runId": "e"*24}


class PackagedComparison(unittest.TestCase):
    def test_public_phases_bound_to_own_manifest_not_another_trial(self):
        first = trial(public=True)
        other = repeat(first)
        manifest = other["publicDelivery"]["manifest"]
        manifest.update(bytes=300, etag='"new"', digest="sha256:"+"f"*64)
        for label, child in (("full", other["workload"]), ("conditional", other["readScenarios"]["public-conditional"])):
            child["profile"].update(port=65000, public=manifest | {"conditional": label == "conditional"})
            child["responseDigest"] = manifest["digest"]
            for phase in ("measured", "warmup"):
                child[phase]["successfulResponseBytes"] = 900 if label == "full" else 0
        other["workload"]["measured"]["latencySecondsTotal"] = .027
        result = compare.compare(first, other)
        self.assertAlmostEqual(-10, result["candidateMinusBaseline"]["public-full"]["meanLatencyPercentChange"])
        self.assertEqual(0, result["candidateMinusBaseline"]["public-conditional"]["meanMillisecondsDelta"])
        summary = result["candidate"]["phases"]
        self.assertEqual(0, summary["public-conditional"]["successfulBodyBytes"])
        self.assertEqual(900, summary["public-full"]["successfulBodyBytes"])
        self.assertEqual({"lowerExclusive": 5, "upperInclusive": 10}, summary["public-full"]["p95Milliseconds"])
        other["readScenarios"]["public-conditional"] = first["readScenarios"]["public-conditional"]
        with self.assertRaises(compare.runner.Failure):
            compare.compare(first, other)

    def test_incomplete_or_incompatible_evidence(self):
        first = trial()
        for change in (lambda r: r.update(cleanup="failed"), lambda r: r.update(status="incomplete"),
                       lambda r: r["workload"]["measured"].update(failed=1), lambda r: r["settings"].update(workers=3),
                       lambda r: r["workload"].update(verdict="incomplete"), lambda r: r["workload"]["generator"].update(gomaxprocs=7),
                       lambda r: r["final"]["database"].update(walStatsReset=100), lambda r: r.update(postgresSharedMemoryBytes=64 << 20),
                       lambda r: r["servedVersion"].update(commit="0"*40), lambda r: r.update(runId=first["runId"])):
            other = repeat(first)
            change(other)
            with self.assertRaises((ValueError, compare.runner.Failure)):
                compare.compare(first, other)

    def test_public_refusals_and_incomplete_sampler(self):
        first = trial(public=True)
        for modify in (lambda r: r["publicDelivery"]["checks"].update(rollback=False),
                       lambda r: r["phaseWindows"]["public-conditional"].update(startedElapsedSeconds=2),
                       lambda r: r["readScenarios"].clear()):
            other = repeat(first)
            modify(other)
            with self.assertRaises((ValueError, compare.runner.Failure)):
                compare.compare(first, other)
        invalid = repeat(first)
        invalid["samples"][2]["database"]["walBytes"] = 20
        with self.assertRaisesRegex(ValueError, "reset-phase-counter"):
            compare.compare(first, invalid)

    def test_across_sources_requires_matching_workload_inputs(self):
        first = trial()
        other = repeat(first)
        other["source"].update(sourceDigest="sha256:"+"7"*64, commit="9"*40)
        other["servedVersion"]["commit"] = other["source"]["commit"]
        with self.assertRaisesRegex(ValueError, "missing-workload"):
            compare.compare(first, other)
        for r in (first, other):
            r["source"]["workloadDigest"] = "sha256:"+"6"*64
        with self.assertRaisesRegex(ValueError, "missing-measurement-environment"):
            compare.compare(first, other)
        environment = dict(system="linux", machine="x86_64", cpu="fixture", affinity=[0], cpuLimit="max", memoryLimit="max",
                           go=dict(GOVERSION="fixture", GOOS="linux", GOARCH="amd64", GOAMD64="v1", CGO_ENABLED="1", GOEXPERIMENT=""))
        first["measurementEnvironment"] = other["measurementEnvironment"] = environment
        compare.compare(first, other)
        other["measurementEnvironment"] = environment | {"cpu": "different"}
        with self.assertRaisesRegex(ValueError, "measurement-environments-differ"):
            compare.compare(first, other)
        del other["measurementEnvironment"]
        with self.assertRaisesRegex(ValueError, "missing-measurement-environment"):
            compare.compare(first, other)
        other["measurementEnvironment"] = environment
        other["source"]["workloadDigest"] = "sha256:"+"0"*64
        with self.assertRaisesRegex(ValueError, "workload-inputs-differ"):
            compare.compare(first, other)

    def test_conflicting_workload_fingerprints_are_refused_even_on_identical_source(self):
        first = trial()
        first["source"]["workloadDigest"] = "sha256:"+"6"*64
        other = repeat(first)
        other["source"]["workloadDigest"] = "sha256:"+"7"*64
        with self.assertRaisesRegex(ValueError, "workload-inputs-differ"):
            compare.compare(first, other)

    def test_public_measurements_require_matching_completed_seed_and_drain(self):
        first = trial(public=True)
        for field, update, error in (
            ("seedResult", {"status": "failed"}, "public-seed-incomplete"),
            ("seedResult", {"completedLocalRecords": 0}, "public-seed-incomplete"),
            ("seedResult", {"completedLocalRecords": 1000}, "public-seed-incomplete"),
            ("seedResult", {"inventory": {"listingReleases": 999, "fixtureVersion": 2}}, "public-seed-incomplete"),
            ("seedResult", {"inventory": {"listingReleases": 1000, "fixtureVersion": 3}}, "incompatible-workload-or-limits"),
            ("preSeedDrain", {"pendingOutbox": 1}, "worker-drain-incomplete"),
            ("seedDrain", {"nonterminalJobs": 1}, "worker-drain-incomplete"),
        ):
            other = repeat(first)
            other[field].update(update)
            with self.subTest(field=field, update=update), self.assertRaisesRegex(ValueError, error):
                compare.compare(first, other)

    def test_equal_but_incomplete_or_restarted_container_records_are_refused(self):
        first = trial()
        for change in (lambda value: value.pop("worker"), lambda value: value["worker"].update(restarts=1),
                       lambda value: value.update(worker=value["api"])):
            other = repeat(first)
            change(other["containerBaseline"])
            for sample in [*other["samples"], other["final"]]:
                sample["containers"] = other["containerBaseline"]
            with self.assertRaisesRegex(ValueError, "process-baseline-incomplete"):
                compare.compare(first, other)

    def test_missing_first_phase_observations_cannot_hide_behind_later_samples(self):
        first = trial(public=True)
        other = repeat(first)
        other["samples"] = other["samples"][6:]
        with self.assertRaisesRegex(compare.runner.Failure, "required-sample-gap"):
            compare.compare(first, other)
        for item in (first, other):
            item["observation"]["maximumGapSeconds"] = 1000
        with self.assertRaisesRegex(ValueError, "invalid-observation-gap"):
            compare.compare(first, other)

    def test_samples_overlap_and_clock_step(self):
        first = trial()
        first["workload"]["measured"]["clockAdjustmentMillis"] = -45
        first["wallClockCorrelation"] = "unavailable-clock-step"
        for i, sample in enumerate(first["samples"]):
            sample["database"]["walBytes"] = [9000, 100, 103, 105][i]
        first["workload"]["measured"].update(latencyBuckets=[0]*12, latencyOverflow=3, latencySecondsTotal=16)
        result = compare.compare(first, repeat(first))["baseline"]["phases"]["smoke"]
        self.assertIsNone(result["p95Milliseconds"]["upperInclusive"])
        interval = result["samplerInterval"]
        self.assertEqual(3, interval["samplesWhollyInside"])
        self.assertEqual(5, interval["walBytesDelta"])
        self.assertIsNone(interval["apiSelectClientSecondsDelta"])
        self.assertEqual("insufficient-samples", compare.sample_interval([], {"startedElapsedSeconds": 0, "finishedElapsedSeconds": 1})["status"])
