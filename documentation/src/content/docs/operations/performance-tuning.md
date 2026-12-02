---
title: Performance tuning
description: Find the cause of slow Search, delayed Jobs or resource pressure, then check whether a tuning change helped.
---

## Establish a baseline

Start with one operation that misses its objective. For Search, repeat the same query through the same route, with the same identity, filters, catalog size and page size. Record incoming requests/s, correct pages returned/s, errors and p95/p99 latency over the same interval. For initial sizing, see the [measured Search configurations](plan-deployment.mdx#measured-search-configurations).

## Diagnose slow Search

| What you observe | Where to look |
| --- | --- |
| API requests wait for a connection, or Search slows as writer CPU rises | Compare pool waits on the serving API with activity on the PostgreSQL writer. Follow [PostgreSQL and connection pools](performance-tuning/postgresql.md). A [worked indexed Search plan](../guides/performance-and-monitoring.md#work-through-an-indexed-search-plan) shows how to distinguish count and page costs. |
| API CPU reaches its limit, or adding replicas barely changes latency | Check the resources available to the running container and which replicas serve reads. Follow [Containers and Kubernetes](performance-tuning/containers-and-kubernetes.md). |
| A fresh query that used embeddings now returns keyword results, or slows during indexing | Check the returned tier and any fallback reason. Compare query and batch latency at the provider boundary. See [Confirm hybrid Search is active](hybrid-search.mdx#confirm-hybrid-search-is-active). |

Use the [Grafana dashboard](helm-monitoring.mdx#import-the-dashboard) to compare the same interval across replicas. If a slow request was sampled, use its [trace](observability.mdx#distributed-tracing) to locate the delay.

## Diagnose slow background work

Check worker readiness, the age of the oldest runnable Job and successful completions. Each reporting worker sees the same database queue. Use one fresh snapshot. If retries rise, inspect the affected [Job's failure classification and next attempt](observability.mdx#investigate-one-retained-job). When a dependency is failing, restore it first. If workers stay busy and the writer and downstream service have capacity, test one increase in worker concurrency or replicas.

## Diagnose memory pressure and unavailable capacity

For a container restart, check the termination reason and memory limit. For a Pending Pod, check its scheduling events. Use the [container and Kubernetes guide](performance-tuning/containers-and-kubernetes.md) for both. If the PostgreSQL writer is unavailable, restore writer readiness before tuning reads.

## Verify or revert the change

Change one setting. Repeat the workload for the same duration, including a representative burst if spikes caused the symptom. Check correct results, timeouts, tail latency and worker progress. Confirm the queue drains after demand falls. If results worsen or the change exceeds the resource or connection budget, restore the previous settings and repeat the checks. Follow the [coordinated deployment procedure](maintenance.mdx#coordinated-release-deployment) for release changes.
