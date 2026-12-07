# Packaged performance workloads

This directory contains the workloads for owned local Compose fixtures and the Search client used by the Minikube harness. The [performance guide](../../documentation/src/content/docs/guides/performance-and-monitoring.md) defines settings, phases, measurements and cleanup.

| Files | Responsibility |
| --- | --- |
| [runner.py](runner.py) | Invocation ownership, Compose lifecycle, observation deadlines, process continuity, evidence validation and abandoned-run cleanup. |
| [compose.yaml](compose.yaml) | Disposable workload-specific service inputs. |
| [main.go](main.go), [scenarios.go](scenarios.go) | Bounded HTTP workload client, response validation and measurements. |
| [scenarios.py](scenarios.py) | Fixture setup and scenario orchestration used by the supervisor. |
| [scale.py](scale.py), [scale.go](scale.go) | Closed scale cases, correctness oracles, capacity controls and restart checks. |
| [scalefixture/](scalefixture/README.md), [seed/](seed/README.md) | Deterministic metadata and governed, exact-role setup helper. |
| `*_test.go`, `test_*.py` | Client/report and supervisor safety, failure, sampling and qualification regressions; the Go wrapper includes Python tests. |

Use these Make entry points from the repository root:

| Target | Purpose |
| --- | --- |
| `make test-load-smoke` | Short owned Search diagnostic with supported duration/concurrency inputs. |
| `make test-load` | Local/indexed/public read phases and bounded mixed mutations. |
| `make test-public-delivery` | Separate 1,001-entry full/conditional public delivery trial with fixed settings. |
| `make test-scale PERF_ITEMS=1000` | Fresh 1k, 10k or 100k searchable-item fixture; 16 timed read cases, three Plugin preflight checks and mixed writes. Default size is 1k. |
| `make test-minikube-search-capacity` | [Kubernetes Search reference deployment](../minikube/README.md#search-capacity-reference-deployment) with the 1k fixture, authenticated Service reads and [fixed-arrival driver qualification](../minikube/README.md#search-load-generator-qualification) at two and three API replicas. |
| `make test-minikube-search-sustained` | [Sustained Search throughput](../minikube/README.md#sustained-search-throughput) with scheduled arrivals and repeated five-minute confirmations of both latency objectives at each replica count. |
| `make test-minikube-search-qualification` | [Delivered-rate qualification](../minikube/README.md#database-comparison-and-delivered-rate-qualification) on one fresh deployment at a selected replica count. It requires two five-minute confirmations and a 30-minute hold at the selected throughput and latency objectives. |
| `make test-minikube-search-spike` | [Kubernetes spike and recovery](../minikube/README.md#search-spike-and-recovery) with continuous authenticated Search, a separate probe and per-Pod observations through each rate change. |
| `make test-soak` | Finite one-hour mixed profile with bounded writes and two readers. |
| `make test-tenant-overload` | Two tenants in one owned Compose deployment, with fixed-arrival API pressure and overlapping source Jobs. |
| `make test-monitoring` | Owned collector/provisioning qualification using the same workload infrastructure. |
| `make perf-compare PERF_BASELINE=<report> PERF_CANDIDATE=<report>` | Compare two completed smoke or two public-delivery reports offline. |
| `make perf-clean PERF_RUN_ID=<id>` | Explicit recovery of a validated abandoned run, not general Docker cleanup. |

The separately selected [PgBouncer qualification](../pgbouncer/README.md) reuses this directory's workload client for three short matched direct/pooled public-local Search pairs. Its fixed bounds and aggressive connection-churn settings, exact response equality, error checks, source/image identity and cleanup belong to `make test-pgbouncer`; results remain under `output/pgbouncer/`, separate from the packaged performance reports. Ordinary load/scale targets retain their direct PostgreSQL fixtures.

`go test -tags=functional ./test/performance/... -shuffle=on -count=1` runs service-free regressions. Run each load target as a single Make goal. The Compose workloads ignore developer env files and accept only their documented inputs. The supervisor writes reports under ignored `coverage/performance/`. The Minikube harness prints its JSON report after cleanup. For the sustained and spike targets, check the Make exit status and the selected campaign's `verifiedAfterCleanup` field.

Job polling allows 30 seconds on a monotonic clock. All polls for one Job share this allowance. Only `queued`, `running` and `waiting` continue polling. A `succeeded` response must complete before the deadline. The `failed`, `cancelled` and `dead_letter` states stop the workflow immediately. Malformed or unknown states fail explicitly; request errors retain their original classification.

Polling sleeps use at most the remaining allowance. The deadline does not cancel an active HTTP request; existing transport bounds still apply. Isolated regressions use controlled clocks and inert request doubles. Process regressions and the owned load trial verify the surrounding workflow separately.

Failed HTTP requests retain only status counts and two fixed cursor classifications. `400-stale-generation` identifies the exact stale-generation problem. `400-invalid-live-cursor` identifies the exact invalid-or-expired live-cursor problem; it does not distinguish signature, binding, shape or clock rejection. Every such response still fails the workload. Unknown problem details remain plain status counts; reports do not copy their text. The Python report validator accepts only the fixed vocabulary. Diagnose clock-related refusals with the original token and bounded observations; do not replace cursors or change host time to obtain a pass.

Never prune shared Docker resources or use retained development data as a benchmark fixture.

## Competing tenants under bounded overload

Run `make test-tenant-overload` alone on an otherwise idle host. The runner builds one API and one worker with PostgreSQL 18, two connections per runtime pool, and one worker Job slot. Container budgets are 1 CPU and 256 MiB for the API, half a CPU and 256 MiB for the worker, and 1 CPU and 512 MiB for PostgreSQL, including a 256 MiB shared-memory ceiling. The competing tenant has 1,001 local releases. The quiet tenant has four. Each has one independently published, tenant-visible probe release. The other three releases in each tenant are public and supply the owned source fixtures.

| Phase | Duration | Quiet tenant | Competing tenant |
| --- | ---: | --- | --- |
| Baseline | 20 seconds | One Search per second, one Listing revision, one Source sync | Idle |
| Pressure | 30 seconds | Same schedule | 100 offered broad local Searches per second, at most 32 in flight and no client queue, plus three distinct Source sync commands |
| Recovery | 20 seconds | Same schedule | Stops issuing work. The report retains completions after issuance stops. |

Before timing, the same local-only Search must return the correct private release for each reader. Swapped readers must return HTTP 200 with the other tenant's expected release, which fails the original identity check. The timed quiet reads use that same oracle. The competing Search queries 997 tenant-visible scale releases and checks the ordered first page and exact total. Both tenants' source policies permit only their predeclared origins on the owned network. Source snapshots are checked against the public fixture identities and exact retained occurrences.

Every quiet read must be issued. At least 90% must complete successfully within its phase, with no incorrect responses or unclassified failures. The edit starts two seconds into each phase and must be verified before second 12. The quiet Source sync starts at second 3.05 and its Job and snapshot must be verified before second 15. A newly admitted Job counts once by ID. Worker competition requires overlap between the eligible intervals of the quiet Job and at least one competing Job during pressure. Each interval starts at the latest of the Job creation time, its scheduled eligibility, and the harness's confirmation of admission. Only first-attempt successes qualify. Recovery requires a drained worker inside its time window and no idle-in-transaction runtime sessions in the bounded post-drain database query.

An uncertain edit is read back first. Independently verifying the new Listing pointer and immutable revision requires exactly one revision advance. An uncertain enqueue is checked through the exact Source's retained admission audit and Job read. If a complete read shows the original effect is absent, the harness replays once with the original actor, key, body and ETag. If the replay response is also lost, the harness checks the retained effect again. Every attempt outcome remains in the report. Competing Search alone may record a client timeout or HTTP 503 with `REQUEST_DEADLINE_EXCEEDED` as a pressure outcome. An unlisted error, malformed acknowledgement, wrong result, or unaccounted completion fails qualification. Unissued, late, busy, and canceled work is visible separately from server results. Request duration runs from client start through response body receipt and is reported separately from scheduling delay.

The selected resource is the warm API PostgreSQL pool. Required pressure evidence includes an observed full pool, an empty-acquire share of at least 10% and five percentage points above baseline, and positive cumulative empty-acquire wait in the phase. Each phase uses its own start and end scrapes of the same API process. Both HTTP exchanges must finish inside their phase. A missing signal is inconclusive. The counts are process-wide. The report retains individual pool samples, timing, process and container continuity, source and image identity, host data, and cleanup. The measured result applies to this finite local fixture.

For calibration only, set `PERF_COMPETITION_CALIBRATION_RATE` to an integer from 20 through 160. The other limits remain fixed and successful calibration reports use `passed-calibration`. The supervisor verifies the native version 2 workload report by recomputing its verdict from the retained evidence. Qualification requires the default demand profile and `cleanup: passed`. Reports remain under ignored `coverage/performance/<run-id>/`, including failed first attempts. The standalone functional tests exercise failure and command-replay controls without Docker.

The scale seed uses a temporary container beside its owned PostgreSQL process, with the same backend image and exact database roles. It prepares two drafts at a time, joins preparation, then publishes both serially. The [seed guide](seed/README.md) defines its limits, ownership labels and fixed SQL-cost counters. The helper exits before timed readers start. Setup failures retain their own stage; `failureCommand` identifies only a failed source-connect or mixed-workload command.

Scale validation binds local/indexed, exact-identifier and continuation cases to the fixture's expected result population, as well as checking identities, counts, ordering, tenant scope and provenance shape. Mixed cases retain both populations. This independent check runs before accepting the baseline; later digest comparisons detect drift but cannot prove that a consistently wrong baseline was correct.

The fixture oracle remains outside timed request sampling; existing digest checks still run per sample.

Compare timing with serial matched runs and the same source, fixtures and resource limits. Query-count regressions and exact-role SQL plans live in [the database package](../../internal/platform/database/README.md), exposed through `make test-integration`, `make bench-search` and `make bench-search-plans`. The plan benchmark uses 45/100/1,000 local records and a separate 10,000-observation indexed fixture; it also compares warmed local reads with cached versus request-planned execution, including parameter encoding and hydration.

The plan benchmark uses a retained reader fixture and initializes current collection permissions before each probe. On the 1,000-release seed it also reads the common, selective and absent terms through the repository and checks exact ordered identities, totals and the first page's continuation flag. On the 10,000-observation indexed seed it checks the first 20 identities in order, the exact total and the empty result for an absent term. Compare the common-term page scans with transaction-local JIT disabled. The output shows the relation and chosen index, estimated and actual rows, rows removed by the filter per loop, and loop counts. Root buffer totals include child nodes. It reuses the scale collector's argument lists and validates their arity against PostgreSQL. Failed probes release their owned prepared statements after rollback, before the connection returns to its pool. A real PostgreSQL regression verifies failure followed by a successful different statement on the same connection.

It is not a full HTTP scale trial. `make bench` separately measures Go runtime metric collection/exposition. Constant round trips, successful short trials and profiler samples answer different questions and are not capacity promises.

Local Search and Explore use bound unnamed extended-protocol queries, avoiding named generic-plan reuse under normal auto planning without changing session settings. Local `page` plans include the combined exact count and bounded page selection; standalone local `count` plans are reference diagnostics, not a second runtime statement. Explore shares one matching pass across the exact total and requested facet buckets, materializing only requested value arrays.

Indexed count/page remain separate, and an exact zero indexed count skips page selection. The [measured baseline](../../documentation/src/content/docs/guides/performance-and-monitoring.md#measured-baseline) summarizes current qualification; keep source identities, results and limitations with local run evidence.

Indexed selection disables JIT only within its transaction. The plan benchmark compares default execution with transaction-local JIT disabled and records compiled function counts. Native scale probes apply the same indexed policy as runtime queries.

Failed correctness reads record the HTTP status and an allowlisted service code. Exact cursor refusals distinguish invalid live cursors from stale generations. Reports exclude arbitrary response details and private values.

The PostgreSQL fixture has one CPU, 512 MiB total memory and an explicit 256 MiB shared-memory ceiling for parallel queries; the shared-memory ceiling is not additional reserved memory. The report verifies and records the Docker limit. A failed seeded trial also records fixed error classifications from a bounded PostgreSQL log tail before cleanup.

No SQL or log text is retained; false or unavailable classifications do not prove that a failure never occurred.

Add `PERF_SQL_PLANS=on` to `make test-scale` to collect bounded SQL plan diagnostics on the same fixture after HTTP measurements and before cleanup. The supervisor builds an integration-tagged binary before measurement and runs `TestPostgresScalePlans`. Ordinary unit and integration targets skip this diagnostic. The 86 custom and generic plan probes comprise 42 local Search/Explore, 24 indexed Search and 20 Overview probes.

Search probes cover browse, common, rare, absent, exact-identifier and kind-filter queries. Local probes include `Scale Local` first and third pages and combined kind/tag facets. Eight of the local page probes use the production publisher ordering expression and cursor key to compare ascending and descending first and third pages. They share the default count probes. Overview probes cover Resources, releases, indexed identities, reviews and Sources, including sparse Namespace access.

The mixed scale phase binds its expected population through `mixedScaleItems`. Only the first seven generated indexed identities require two distinct sources. Other identities, ordinary load and soak retain their single-source checks. Mixed totals can grow only by the planned number of publications.

Before timed traffic, fourteen GET requests check twelve dashboard summaries, the sparse reader's first `/me` page and its Resource summary. Independent owner counts supply the expected populations. Each response must fit within 128 KiB. The dashboard checks make no commands or live-source queries. Plugin preflight checks select local, indexed and combined Plugin populations. All sixteen existing timed cases remain selected.

The third-page boundary comes from traversing two real 20-item pages in one read-only snapshot using the same score/sort/identity position as the HTTP cursor; it is not an OFFSET approximation. SQL deadlines are five seconds, continuation setup is bounded to 30 seconds, and the helper deadline is 390 seconds. Reports retain plan node statistics, not expressions, SQL, documents, cursor values or credentials.

Plan probes resolve the fixture's retained `local-reader` membership and initialize its collection policy in each read-only transaction. They use the same API role and permissions as the HTTP reader. Empty license and category filters remain explicit parameters. An isolated regression compares diagnostic argument counts with the current count, page and facet statements.

Preparation and argument-count drift fail collection; the helper compares separate arguments with the actual prepared parameter descriptor. Executed query failures remain visible as `query-failed`; collected plans do not turn a failed workload into a pass. Handled interruption skips diagnostics.

The report allows at most 512 KiB, 320 nodes per plan, 32 levels below the root and 128 children per node. Zero counters, empty relation names and empty child lists are omitted. An omitted counter means zero; every node and nonzero measurement remains present. Current indexed page plans reach 260 nodes. This diagnostic bound does not change application limits or performance budgets.

If collection fails, inspect `sqlPlans.failure`. Fixed codes distinguish helper failure, deadline, output size, report shape and plan bounds. Only an allowlisted stage escapes a failed helper; raw stdout, stderr and parser errors are not retained. A failed SQL-plan phase makes the overall trial incomplete even when HTTP measurements pass.

The binary is removed by normal and abandoned-run cleanup.

Scale checks reject empty or repeated Source IDs before measurement. Only seven exact fixture identifiers expect two distinct contributors. Isolated tests check all four kind populations at each supported size. The 100k population test does not qualify a deployed 100k Catalog.

## Compare completed packaged trials

Pass two explicit local `report.json` paths to `make perf-compare`. It prints JSON after verifying successful cleanup, workload completion and compatible recorded controls. The baseline and candidate must come from distinct runs. Public trials compare full responses with full responses and conditional responses with conditional responses. Each trial's expected body size and digest come from its own manifest. Fresh fixture identities, ports and image ownership labels can differ.

The comparator checks that the API, worker and PostgreSQL kept their identities throughout each trial. For public delivery it verifies that the seed added 997 records to the initial four-entry manifest, that the resulting inventory contains 1,000 releases, and that both worker drains completed. Paired trials must use the same fixture version. The reported latency sum must fit the counts in each bucket and the elapsed time available to the concurrent clients. Contradictory evidence causes the command to exit with an error before it prints a comparison.

Read the request count, mean, achieved rate, cumulative buckets and p95 interval for each measured phase. An open upper bound means p95 exceeded the last bucket. The separate sampler interval includes only observations collected wholly inside the parent's phase, which also includes warm-up. Null counters indicate missing observations. Fewer than two samples cannot establish a counter delta. Clock steps disable wall-clock correlation. Client durations and the parent phase windows use monotonic time.

Record the intended code change, host contention and minimum useful effect before comparing timings. New smoke and public reports record host and Go settings and a fingerprint of workload drivers, fixture inputs and build configuration. Different source digests require matching workload fingerprints. If either fingerprint is missing, repeat the baseline and candidate with the same measurement harness. Older reports with identical source inputs can be compared together; qualify their host settings separately. The output describes the observed difference. To attribute it to a change, repeat matched trials and review correctness and resource costs.

## Matched Go benchmark comparison

```sh
make benchstat-tools-install
make bench
# Run again serially on the same otherwise idle machine after the proposed change.
make bench
make bench-compare BENCH_BASELINE=coverage/performance/bench-OLD/report.json BENCH_CANDIDATE=coverage/performance/bench-NEW/report.json
```

Installation explicitly acquires `golang.org/x/perf/cmd/benchstat` at `v0.0.0-20261009192801-be2c69fb417e` (BSD-3-Clause); comparison never downloads it. Both targets run alone and ignore deployment env files. `make clean` includes the private tool directory but preserves reports.

`bench` records ten samples each for runtime metric collection and exposition, with source identity, Go build settings, kernel/architecture, CPU model, affinity, visible cgroup CPU/memory limits and exact arguments. Version-2 successful reports with matching environments, matching benchmark `GOMAXPROCS` values and complete finite measurements are required; historical reports without metadata are rejected. Go omits the benchmark suffix when `GOMAXPROCS=1`; the comparison recognizes this form.

Different source revisions are allowed. The wrapper checks installed module identity and retains raw input/output and both source identities in an owned comparison directory.

Benchstat reports estimates, confidence intervals and statistical comparisons. It does not enforce a timing threshold, qualify capacity, prove an improvement or account for unobserved host contention, frequency scaling and inherited infrastructure limits. Use serial matched trials on the same idle host and interpret effect size alongside code/profile evidence.

Identical metadata is necessary, not proof that the host was equally idle. The [upstream guide](https://pkg.go.dev/golang.org/x/perf/cmd/benchstat) recommends at least ten samples; SQL plans, HTTP load and browser timings remain separate measurements.

Load and soak reuse the same exact API/worker/PostgreSQL identity, start-time, restart and OOM checks as scale. The mode-neutral `containerBaseline` is captured after intentional setup; samples and finalization must agree. Collection windows cover leading/trailing gaps as well as adjacent observations. Injected-clock tests reject readiness/drain success at or after the allowance; supervisor units prove continuity checks are wired into load and soak and preserve cleanup on failure. Native functional wrappers and actual owned trials qualify the real boundaries separately.

## Publisher-sort preparation

The scale preflight includes four `publisher-asc-first`, `publisher-asc-third`, `publisher-desc-first` and `publisher-desc-third` cases. Third-page cursors come from two real 20-item HTTP pages with the same order. The client requires the fixture-derived identities, totals, local tenant evidence and publisher name. A missing or reordered entry fails before timing. The default 16 timed cases remain unchanged.

Sparse-access checks traverse all 179 generated local results in the selected Namespace at 1k. Each order must match the independent fixture identifiers. Another tenant must receive no results. Existing exact-role tests cover multiple publisher names, both directions and stale-generation refusal after a publisher rename.

Fixture v2 remains unchanged. At 1k, `Scale Local` matches 897 generated releases across all four kinds. They share `Scale publisher`; publisher ties retain ascending display-name and ID ordering in both directions. This tests repeated local publisher lookup cost, not diverse publisher cardinalities or indexed sorting performance.

The publisher-sort experiment uses two serial 1k trials on unchanged source. Each trial compares default, publisher ascending and publisher descending on first and third pages. Use two readers, five seconds of warm-up and 30 seconds per phase. Retain existing request, SQL, resource and cleanup bounds. Require zero errors and exact results. Report timings without a new latency threshold. Run at most one additional 10k pair only if the 1k pair cannot resolve the suspected cost. No index or cache change is selected.

Run `make test-scale PERF_ITEMS=1000 PERF_SQL_PLANS=on` to qualify the preparation on an owned database. It executes the existing timed inventory, the new correctness preflight and 86 plans. These timings are qualification evidence, not the selected six-phase baseline/repeat experiment.

Run the matched publisher-sort workload twice, serially:

```sh
make test-scale PERF_ITEMS=1000 PERF_SCALE_WORKLOAD=publisher-sort PERF_SQL_PLANS=on
make test-scale PERF_ITEMS=1000 PERF_SCALE_WORKLOAD=publisher-sort PERF_SQL_PLANS=on
```

The explicit selector runs six timed read cases instead of the standard sixteen. It retains all 23 preflight cases, sparse-access checks, monitoring, mixed writes, 86 optional plans and owned cleanup. The selector fixes two readers, five-second warm-up and 30-second phases. It accepts 1k or 10k only. Other selectors or settings fail before setup. Reports record `scaleWorkload` to distinguish these trials from the standard profile.

Child report schema 3 records `successfulResponseBytes` separately for warm-up and measured phases. This counts encoded response-body bytes for successful requests only, excluding headers, transport overhead and failed responses. Historical schema-2 reports do not supply this counter.

Use parent monotonic `phaseWindows` when selecting metric samples. Include only samples collected wholly inside a phase. Samples include warm-up traffic; phase counter deltas are approximate and include observer requests. A wall-clock step disables wall-clock alignment, not these monotonic brackets. Do not add inclusive plan-node buffers or derive physical I/O from shared-block reads.

The recorded matched 1k trials measure a 4-8 ms mean overhead for publisher ordering. Both runs pass correctness, operational bounds and cleanup. Plans attribute the extra work to 897 cached publisher lookups. No production SQL or index change is selected.

## Public snapshot delivery

Run `make test-public-delivery` twice, serially, for a matched baseline and repeat. Each trial uses two closed-loop readers, five seconds of warm-up and sixty seconds of measurement per phase. Settings are fixed. Do not run other builds, tests or dashboard queries during measurement.

The owned fixture adds 997 small, independently reviewed public MCP Server Cards to the three smoke releases. The resulting manifest has exactly 1,001 unique entries, including the Registry entry. Existing scale/public cases retain their four-entry smoke manifest. This workload measures delivery, not ingestion or all resource-kind distributions.

Before timing, the fixture verifies activation, withdrawal, refusal of obsolete snapshot membership and rollback to an eligible large snapshot. The restored document and ETag must match exactly. It checks unknown hosts, authenticated-host access, cross-tenant refusal and audience-specific ETags for full and conditional reads. All metadata remains local. No resource endpoint is invoked.

The full `200` phase is `workload`; the empty-body `304` phase is `readScenarios.public-conditional`. Separate `phaseWindows` bind samples to each phase. Both child reports retain the large manifest's digest and entry count. `successfulResponseBytes` counts encoded bodies only; valid 304 samples contribute zero. The report also records exact manifest bytes/ETag, CPU, memory, database work and pool waits. Headers and network overhead are not included in body-byte totals.

Use the existing resource, monitoring, source-identity and cleanup checks. Public response reads remain bounded by the selected encoded size and the 16 MiB publication limit. Timings have no new latency threshold and do not establish offered-load capacity or a production SLA. Raw reports remain under ignored `coverage/performance/<run-id>/`.

The [November 2 comparison](../../documentation/src/content/docs/guides/performance-and-monitoring.md#public-snapshot-results) predates reuse of standards validation on active reads. On the current path, both phases select the active row and check the freshly computed hashes of both documents against their retained identities. A matching pair lets the host's publication manager reuse the standards checks. Measure full against full and conditional against conditional when comparing builds.
