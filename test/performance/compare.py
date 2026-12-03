"""Compare completed packaged Search smoke or public manifest trials offline."""
import json
import math
import os
from pathlib import Path
import re
import sys

import runner


def require(condition, reason):
    if not condition:
        raise ValueError(reason)


def measured_result(child):
    measured = child["measured"]
    count = measured["count"]
    previous = 0
    upper = None
    for limit, cumulative in zip(child["bucketUpperSeconds"], measured["latencyBuckets"], strict=True):
        if cumulative * 100 >= 95 * count:
            upper = limit
            break
        previous = limit
    return {
        "requests": count, "failed": measured["failed"], "elapsedSeconds": measured["elapsedSeconds"],
        "ratePerSecond": count / measured["elapsedSeconds"],
        "latencySecondsTotal": measured["latencySecondsTotal"],
        "meanMilliseconds": 1000 * measured["latencySecondsTotal"] / count,
        "p95Milliseconds": {"lowerExclusive": previous * 1000, "upperInclusive": upper * 1000 if upper is not None else None},
        "latencyBuckets": measured["latencyBuckets"], "latencyOverflow": measured["latencyOverflow"],
        "successfulBodyBytes": measured["successfulResponseBytes"],
    }


def sample_interval(samples, window):
    start, end = window["startedElapsedSeconds"], window["finishedElapsedSeconds"]
    require(0 <= start < end, "invalid-phase-window")
    inside = [s for s in samples if start <= s["startedElapsedSeconds"] <= s["elapsed"] <= end]
    result = {"samplesWhollyInside": len(inside)}
    if len(inside) < 2:
        return result | {"status": "insufficient-samples"}
    first, last = inside[0], inside[-1]
    result.update(status="observed", firstSampleStartedSeconds=first["startedElapsedSeconds"], lastSampleFinishedSeconds=last["elapsed"])
    for role, key, label in (
        ("database", "walBytes", "walBytesDelta"),
        ("api", "open_agentic_catalog_postgresql_pool_acquire_canceled_total", "apiCanceledAcquiresDelta"),
        ("api", "open_agentic_catalog_postgresql_pool_acquire_seconds_total", "apiAcquireSecondsDelta"),
        ("api", 'open_agentic_catalog_postgresql_operation_duration_seconds_total{operation="select",outcome="succeeded"}', "apiSelectClientSecondsDelta"),
    ):
        values = [sample[role].get(key) for sample in inside]
        if None in values:
            result[label] = None
        else:
            require(all(type(v) in (float, int) and math.isfinite(v) and v >= 0 for v in values)
                    and values == sorted(values), "invalid-or-reset-phase-counter")
            result[label] = values[-1] - values[0]
    return result


def require_drained(drain):
    require(drain["status"] == "passed" and all(type(drain[k]) is int and drain[k] == 0
            for k in ("nonterminalJobs", "pendingOutbox")), "worker-drain-incomplete")


def read_phases(report, mode):
    settings = report["settings"]
    expected = runner.workload_settings(mode, {"PERF_WORKERS": str(settings["workers"]), "PERF_DURATION_SECONDS": str(settings["seconds"]),
                                               "PERF_WARMUP_SECONDS": str(settings["warmupSeconds"])})
    require(settings == expected, "invalid-trial-settings")
    port = report["workload"]["profile"]["port"]
    require(type(port) is int and 1 <= port <= 65535, "invalid-workload-port")
    profile = expected | {"port": port}
    reads = report.get("readScenarios", {})
    phases = [(mode, report["workload"], profile)]
    if mode == "public-delivery":
        delivery = report["publicDelivery"]
        require(set(reads) == {"public-conditional"} and set(delivery["checks"]) == {
            "activation", "unpublish", "rollback", "staleMembershipRefused", "host", "audience", "access"
        } and all(v is True for v in delivery["checks"].values()), "public-controls-incomplete")
        require(delivery["smallManifest"]["entries"] == 4 and report["dataset"]["ardEntries"] == 1001
                and report["dataset"]["localReleases"] == 1000, "public-fixture-incomplete")
        seed = report["seedResult"]
        require(seed["status"] == "passed" and seed["stage"] == "inventory"
                and type(seed["inventory"]["fixtureVersion"]) is int and seed["inventory"]["fixtureVersion"] > 0
                and type(seed["completedLocalRecords"]) is int
                and seed["completedLocalRecords"] == report["dataset"]["ardEntries"] - delivery["smallManifest"]["entries"]
                and seed["inventory"]["listingReleases"] == report["dataset"]["localReleases"], "public-seed-incomplete")
        require_drained(report["preSeedDrain"])
        require_drained(report["seedDrain"])
        phases = [(label, child, profile | {"scenario": "public", "public": delivery["manifest"] | {"conditional": conditional}})
                  for label, child, conditional in (("public-full", report["workload"], False), ("public-conditional", reads["public-conditional"], True))]
    else:
        require(not reads and "publicDelivery" not in report, "unexpected-smoke-scenarios")
    require(set(report["phaseWindows"]) == {label for label, _, _ in phases}, "phase-inventory-mismatch")
    return phases


def observation_limits(report):
    samples = report["samples"]
    require(isinstance(samples, list) and 2 <= len(samples) <= 80, "invalid-sample-inventory")
    final = report["final"]
    roles = ("api", "worker", "postgres")
    baseline = report["containerBaseline"]
    require(type(baseline) is dict and set(baseline) == set(roles), "process-baseline-incomplete")
    for role in roles:
        state = baseline[role]
        require(re.fullmatch(r"[a-f0-9]{64}", state["containerId"])
                and isinstance(state["startedAt"], str) and 1 <= len(state["startedAt"]) <= 64
                and type(state["restarts"]) is int and state["restarts"] == 0 and state["oomKilled"] is False,
                "process-baseline-incomplete")
    require(len({baseline[role]["containerId"] for role in roles}) == len(roles), "process-baseline-incomplete")
    limits = {role: final["resources"][role]["memoryLimitBytes"] for role in roles}
    require(all(type(n) is int and n > 0 for n in limits.values()) and report["postgresSharedMemoryBytes"] > 0, "invalid-resource-limit")
    require(report["observation"]["maximumGapSeconds"] == runner.MAX_SAMPLE_GAP_SECONDS, "invalid-observation-gap")
    first_phase = min(window["startedElapsedSeconds"] for window in report["phaseWindows"].values())
    runner.validate_observation_window(samples, final, min(first_phase, samples[0]["startedElapsedSeconds"]), runner.MAX_SAMPLE_GAP_SECONDS)
    for sample in [*samples, final]:
        require(sample["containers"] == report["containerBaseline"], "process-continuity-lost")
        require(all(sample["resources"][r]["memoryLimitBytes"] == limits[r] for r in roles), "resource-limits-changed")
        require(all(sample["database"][k] == final["database"][k] for k in ("databaseStatsReset", "walStatsReset")), "database-statistics-reset")
    return limits


def summarize(report):
    mode = report["profile"]
    require(type(report["version"]) is int and report["version"] == 1 and mode in ("smoke", "public-delivery"), "unsupported-packaged-report")
    require(report["status"] == "passed-development-diagnostic" and report["cleanup"] == "passed", "trial-or-cleanup-incomplete")
    require_drained(report["workerDrain"])
    source = report["source"]
    require(re.fullmatch(r"[a-f0-9]{24}", report["runId"]) and re.fullmatch(r"[a-f0-9]{40}", source["commit"])
            and re.fullmatch(r"sha256:[a-f0-9]{64}", source["sourceDigest"]) and re.fullmatch(r"sha256:[a-f0-9]{64}", report["imageId"])
            and report["servedVersion"]["commit"] == source["commit"], "invalid-build-identity")
    if "workloadDigest" in source:
        require(re.fullmatch(r"sha256:[a-f0-9]{64}", source["workloadDigest"]), "invalid-workload-fingerprint")
    phases = read_phases(report, mode)
    limits = observation_limits(report)
    results, generators, populations = {}, {}, {}
    previous_end = 0
    for label, child, selected in phases:
        runner.validate_workload(child, selected)
        require(child["verdict"] == "passed", "child-workload-incomplete")
        window = report["phaseWindows"][label]
        require(previous_end <= window["startedElapsedSeconds"] and window["finishedElapsedSeconds"] <= report["final"]["elapsed"]
                and window["finishedElapsedSeconds"] - window["startedElapsedSeconds"] + .002 >=
                child["measured"]["elapsedSeconds"] + child["warmup"]["elapsedSeconds"], "invalid-phase-window")
        previous_end = window["finishedElapsedSeconds"]
        results[label] = measured_result(child) | {"samplerInterval": sample_interval(report["samples"], window)}
        generators[label] = child["generator"]["gomaxprocs"]
        populations[label] = child["baselineResults"]
    clock = "unavailable-clock-step" if any(abs(child[phase]["clockAdjustmentMillis"]) > 10
        for _, child, _ in phases for phase in ("warmup", "measured")) else "available"
    require(clock == report["wallClockCorrelation"], "clock-evidence-mismatch")
    controls = {"profile": mode, "settings": report["settings"], "dataset": report.get("dataset"), "population": populations,
                "generatorProcs": generators, "memoryLimitBytes": limits, "postgresSharedMemoryBytes": report["postgresSharedMemoryBytes"],
                "observation": report["observation"], "bucketUpperSeconds": report["workload"]["bucketUpperSeconds"]}
    if mode == "public-delivery":
        controls["publicFixtureVersion"] = report["seedResult"]["inventory"]["fixtureVersion"]
    environment = report.get("measurementEnvironment")
    if environment is not None:
        runner.benchmarks.validate_host_metadata(environment)
    controls["measurementEnvironment"] = environment
    controls["servedProfiles"] = {k: report["servedVersion"][k] for k in ("service", "version", "ardProfile", "aiCatalogProfile")}
    return controls, {"runId": report["runId"], "source": source, "imageId": report["imageId"], "wallClockCorrelation": clock, "phases": results}


def compare(baseline, candidate):
    controls, first = summarize(baseline)
    other, second = summarize(candidate)
    require(first["runId"] != second["runId"], "select-two-distinct-trials")
    first_env, second_env = controls["measurementEnvironment"], other["measurementEnvironment"]
    require((first_env is None) == (second_env is None), "missing-measurement-environment")
    require(first_env == second_env, "measurement-environments-differ")
    require(controls == other, "incompatible-workload-or-limits")
    signatures = [r["source"].get("workloadDigest") for r in (first, second)]
    if all(signatures):
        require(signatures[0] == signatures[1], "workload-inputs-differ")
    if first["source"]["sourceDigest"] != second["source"]["sourceDigest"]:
        require(all(signatures), "missing-workload-fingerprint")
        require(controls["measurementEnvironment"] is not None, "missing-measurement-environment")
    changes = {}
    for phase, base in first["phases"].items():
        measured = second["phases"][phase]
        changes[phase] = {
            "meanMillisecondsDelta": measured["meanMilliseconds"] - base["meanMilliseconds"],
            "meanLatencyPercentChange": 100 * (measured["meanMilliseconds"] / base["meanMilliseconds"] - 1) if base["meanMilliseconds"] else None,
            "ratePerSecondDelta": measured["ratePerSecond"] - base["ratePerSecond"],
        }
    return {"controls": controls, "baseline": first, "candidate": second, "candidateMinusBaseline": changes}


def read_selected(name):
    path = Path(os.environ.get(name, ""))
    require(path.is_file() and not path.is_symlink(), "select-two-bounded-report-files")
    return runner.local.safety.read_document(path)


if __name__ == "__main__":
    try:
        result = compare(read_selected("PERF_BASELINE"), read_selected("PERF_CANDIDATE"))
        print(json.dumps(result, indent=2, allow_nan=False))
    except (ValueError, KeyError, TypeError, AttributeError, OSError, runner.Failure, RecursionError, OverflowError) as error:
        # Only known comparison/runner diagnostics are suitable for display.
        reason = str(error) if type(error) in (ValueError, runner.Failure) and re.fullmatch(r"[a-z0-9-]{1,80}", str(error)) else "invalid-packaged-report"
        print("Packaged comparison failed: " + reason, file=sys.stderr)
        sys.exit(1)
