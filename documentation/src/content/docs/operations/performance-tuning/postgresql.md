---
title: PostgreSQL and connection pools
description: Distinguish time spent waiting for a Catalog pool connection from time spent on the PostgreSQL writer.
---

## Trace a slow indexed Search

Suppose an indexed Search returns the right page but takes longer as more readers arrive. On the API instance serving those reads, compare **Database pool connections** and **Pool acquisition wait (seconds/second)** over the slow interval. The wait panel sums time spent waiting for empty pool slots per second. Several requests can wait at once. Check canceled checkouts separately in the [metrics contract](../observability.mdx#metrics-contract).

Use writer CPU, I/O and session wait information from your database monitoring for the same interval. Catalog exposes its client pools. Your PostgreSQL monitoring supplies the writer measurements.

| Evidence | Decision |
| --- | --- |
| Pool waits stay low, the writer is busy, and sampled requests spend time on database work | Inspect the count and page queries for the same tenant, filters and page size. The [worked Search plan](../../guides/performance-and-monitoring.md#work-through-an-indexed-search-plan) uses the API role on a disposable database. Look for repeated scans or temporary writes before changing writer resources. |
| Sessions wait on locks, and pool waits also rise | Identify the blocking transaction, its age and its owner. Address the blocker, then check whether checkout waits clear. |
| Checkouts still queue at the serving API's pool limit, with short transactions and spare writer capacity | Test a higher `database.maxConnections` for the affected role within the [replica and connection budget](../database-roles.mdx#replica-and-dependency-budget). Include workers, peak replicas, rollout overlap, other clients and reserves. |

With [session-mode PgBouncer](../database-roles.mdx#size-and-configure-the-pools), also check the pooler's client queue and backend limits. Increasing an API pool can move the wait to the pooler. Repeat the [original Search](../performance-tuning.md#verify-or-revert-the-change) and check where it spends time after the change.
