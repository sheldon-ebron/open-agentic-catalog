---
title: Performance tuning
description: Diagnose slow Catalog reads, delayed Jobs and resource pressure, then verify the effect of a tuning change.
---

## Establish a baseline

Choose an operation users experience as slow. For Search, record the tenant, query, filters, page size, catalog size and access route. Measure completed correct requests/s, errors and latency over the same interval. Record peak demand separately. A rising queue or a growing number of timeouts can hide behind a steady average response time.

Compare metrics across all serving API Pods, the workers and the active PostgreSQL writer. Check whether traffic reaches each ready replica. Use the [Grafana dashboard](helm-monitoring.mdx#import-the-dashboard), [metrics contract](observability.mdx#metrics-contract) and [sampled traces](observability.mdx#distributed-tracing). The [planning examples](plan-deployment.mdx#measured-search-configurations) give starting points for specific workloads.

## Diagnose slow Search

| Observation under load | What to check | Change to evaluate |
| --- | --- | --- |
| PostgreSQL CPU reaches its limit while API pools have spare connections | Inspect SQL time and the plan for the same query, page, tenant and database role. Look for expensive scans, sorts or temporary writes. | Reproduce the [indexed Search plan](../guides/performance-and-monitoring.md#work-through-an-indexed-search-plan) on a disposable database. Test a writer resource change if CPU is limiting throughput. |
| Requests wait for a pool connection | Compare active and idle connections, checkout waits and cancellations on each API with PostgreSQL activity. Check for slow transactions and competing clients. | Resolve the long-running work first. Increase a pool cap only when demand still queues and the [writer budget](database-roles.mdx#replica-and-dependency-budget) covers every live process. |
| Hybrid searches slow down or fresh searches fall back to keywords | Check the reported fallback reason. Compare query and batch embedding latency and outcomes while workers index metadata. | If the provider is limiting throughput, review its request quota and the combined API and worker concurrency. See [hybrid search sizing](plan-deployment.mdx#plan-for-hybrid-search). |
| API CPU is saturated while the writer has headroom | Compare CPU throttling, request distribution and readiness per API Pod. Use a request trace to locate time spent outside SQL. | Test a CPU allocation change or an additional API replica. Check routing, connection capacity and the [autoscaler's CPU request](deployment.mdx#use-an-external-api-autoscaler). |

## Diagnose slow background work

Check the age of runnable Jobs, successful completions, retries and worker readiness over the same period. Use one fresh database-wide queue snapshot. Inspect whether a downstream source, embedding endpoint or webhook destination is limiting the affected work. See [worker status](observability.mdx#read-a-running-workers-status) and [retry signals](observability.mdx#retry-signals).

When workers remain busy and dependencies have capacity, test one change to worker concurrency or replica count. Check that the oldest runnable Jobs finish, retries stay bounded and foreground Search latency stays within its objective. Both roles share the writer.

## Diagnose memory pressure and unavailable capacity

| Symptom | Evidence and action |
| --- | --- |
| Database restarts or clients receive HTTP 503 | Check writer readiness, OOM events and database memory against its limit. Recover the writer first. Retest the workload with measured memory headroom before adding API replicas. |
| API or worker memory grows | Compare container working set with live heap after garbage collection. Identify the operation driving growth. Repeat it with the same input and confirm memory recovers while requests or Jobs still complete. |
| New Pods stay Pending or receive little traffic | Inspect scheduler events, CPU and memory requests, placement constraints, ready endpoints and routing. Confirm new API Pods actually serve reads and worker Pods claim work. See [replica planning](deployment.mdx#plan-replicas-and-availability). |

## Verify or revert the change

Change one setting at a time. Compare the same workload, duration and traffic mix before and after the change. Use a representative burst as well as a steady period. Check errors, correct pages, p95/p99 latency, worker progress, pool waits and restarts. Observe the service after load falls.

Keep the change when it meets the objective within the deployment's resource and connection budgets. If correctness, latency or worker progress regresses, restore the previous settings through the [coordinated deployment procedure](maintenance.mdx#coordinated-release-deployment) and repeat the read and Job checks. For reproducible load generation and code profiling, use [local performance testing and diagnostics](../guides/performance-and-monitoring.md).
