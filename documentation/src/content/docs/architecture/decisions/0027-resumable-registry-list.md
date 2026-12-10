---
title: "ADR-0027: Resumable Registry List synchronization"
---

- Status: Accepted

## Decision

Use one existing source synchronization Job and one private PostgreSQL checkpoint for an operator-selected, inspected Registry List endpoint. The worker reserves each request before issuing it, fetches outside any transaction, and stores each accepted page with the next opaque token. Any worker holding the current lease can continue. Successful chunks release their worker slot through the existing waiting state.

Bind the checkpoint to the tenant, source revision, exact List endpoint, profile, source scope, effective egress policy and credential revision. An authority change or invalid continuation requires a fresh Job. Unfinished runs retain their private staging under the existing terminal Job retention policy.

Publish through the existing immutable source snapshot, occurrence and retrieval evidence contracts. The final transaction rechecks the lease and elapsed budget, reconciles the indexed set, writes audit and outbox evidence, switches the source pointer and succeeds the Job. Cancellation that wins the Job lock prevents the transaction from succeeding. Readers continue using the previous complete view until this transaction commits.

## Rationale and limits

A larger complete Registry inventory cannot fit the ordinary per-attempt request ceiling. Raising that ceiling would leave interruption recovery unsolved. A second durable scheduler would duplicate lease and cancellation authority. The selected Registry profile uses full unfiltered List traversal because the available native filter does not cover the complete selected inventory and Catalog scope can include local predicates. Enablement grants no new egress or credential authority.

The work ceiling is 128 pages or 12,800 observed entries. A request reservation charges the full per-response allowance before I/O, so a crash cannot reset the response budget. Staging caps the decoded projection and its duplicate keys separately. Finalization still indexes the whole accepted set in one deadline-bound transaction. This preserves current observation identities and search projections without introducing a second versioned index. Raising capacity further would require requalifying finalization cost and the existing downstream bounds.

Registry absence supplies stale membership evidence. Opaque page tokens do not promise a frozen upstream snapshot. The operator [federation runbook](../../operations/federation.mdx#synchronize-a-selected-larger-registry) defines supported inputs, limits, and recovery.

See [ADR-0014](0014-bounded-synchronous-work.md) for collection and work bounds and [ADR-0021](0021-logging-observability-and-audit.md) for private audit and diagnostics.
