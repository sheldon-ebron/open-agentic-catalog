---
title: "ADR-0026: Author withdrawal of a pending review"
---

- Status: Accepted

## Decision

Keep independent review as the way to close a pending submission under Control v1. The supported v0.1.2 readers cannot represent an author withdrawal in both review history and audit history. Enabling writes for even one client would put records into shared collections that other supported clients could no longer read.

An author whose submitted evidence goes stale can ask an independent reviewer to request changes or reject the submission. The author can then submit again with the latest eligible evidence. The first submission retains the revisions and evidence it originally bound. The [publishing guide](../../guides/publishing.mdx#correct-or-update-content) describes the steps.

## What the released readers accept

| Boundary | Positive control | Proposed change and observed result |
| --- | --- | --- |
| Review detail and queue | The released Rust crate decodes the detail and queue returned by v0.1.2 after an independent rejection. | A fifth state, `withdrawn`, prevents decoding the detail or the whole page. |
| Review record and decisions | The same crate decodes the existing decision, including actor, reason and time. | Adding a `withdrawal` member to the record fails even when the state is familiar. Using `withdraw` as a decision action also fails. |
| Audit page | The crate decodes a submission and its independent review decision. | Changing the second action to `review_submission.withdrawn` prevents decoding the page. |
| Offline audit export | Released `catalogctl audit verify-export` validates a two-event interval with no action filter. It also accepts the recomputed digest when the independent decision is changed from rejection to a request for changes. | Changing the decision to `review_submission.withdrawn` and recomputing the digest fails verification. The author-attributed withdrawal fails too. The v1 verifier validates registered actions when rebuilding the export. |
| Retained command replay | An authorized exact-key retry of a submit returns its original receipt after an independent decision. An audit export retry returns its original file bytes. | Rewriting an old receipt to show current state, or regenerating an old export with different bytes, would break recovery. Live reads and original receipts serve different purposes. |

An opt-in route, response projection or feature flag could isolate the new command. It could not isolate its effect on the existing queue, submission detail, tenant audit pages and time-range exports. Leaving closed work as `submitted` would tell a reviewer they can still act. Calling it a rejection would attribute a reviewer decision to the author. Dropping the submission or its audit action from v1 would conceal retained history. See [audit evidence and verification](0013-audit-evidence-and-verification.md).

## Author authority and disclosure

Catalog roles with `review.submit` must explicitly include both `resource.read_history` and `resource.read_content`. This applies to custom roles as well as the effective permissions of the built-in submitters. Supported role administration cannot create a submit-only grant missing either companion. OAuth scopes are a separate ceiling. With enforcement enabled, an author can have all three permissions in the Listing's namespace and present a token with `catalog.write` but without `catalog.read`.

With that token the existing submit command can return its receipt. Fresh queue, detail and evidence reads return HTTP 403 with a `catalog.read` challenge. With a read-scoped token the same principal can inspect the submission while the grant is active. After revocation, the general queue excludes that namespace before pagination, and Listing-filtered history, detail and evidence remain protected by their own permissions. Retrying the original submit key after losing submit authority cannot recover its receipt.

The following constraints apply if a future contract supports an author withdrawal.

- Require a current active membership matching **all** of the retained submitter's tenant, membership ID, realm and subject, plus current `review.submit` in the exact namespace and `catalog.write` when enforced. Refuse an inconsistent grant missing its companions. The broader same-principal check used to prevent self-review is insufficient to authorize an author action. An independent peer, an offboarded member or a same-subject identity in another realm cannot withdraw.
- Bind the submission, a nonblank bounded reason, its strong `If-Match` and the idempotency key. Return HTTP 200 with just the submission ID, terminal state and revision, a strong revision ETag, `X-Request-ID` and `Cache-Control: no-store`. Keep reasons, decisions, native content and evidence behind their authorized reads. The future author route needs an explicit write-scope rule because existing reviewer commands use `catalog.review`.
- During the replay window, an exact-key retry under equivalent current authority returns the original status, body and ETag with `Idempotency-Replayed: true`. It checks identity, authority and request binding before disclosing the receipt. A revoked grant or insufficient token cannot replay it. Reusing the key with changed input conflicts. A fresh command with a stale ETag fails its precondition. A fresh command naming the current revision of an already closed submission conflicts.

## When to revisit

Revisit when a maintainer selects a coordinated review **and** audit version transition with an explicit support and cutover policy for v1 readers. Adding a v2 write alongside unchanged v1 reads still exposes the same shared state. Before the first withdrawal write, demonstrate how supported SDKs, UI/CLI readers, audit pages and offline verifiers can report it truthfully. Qualify retained pre-transition submissions, original export bytes, idempotent receipts and backup/restore across the cutover.

For that transition, preserve the one-pending-submission constraint in memory and PostgreSQL. Serialize a withdrawal and an independent review decision against the same revision. Only one may commit. Store the distinct author audit and command receipt in the same transaction and emit no reviewer notification. Only a winning approval may seal the submitted revision. A fresh submission needs ordinary authorization and current eligible evidence. An unchanged current candidate becomes eligible for the author's submission work again when it otherwise qualifies. Keep author withdrawals out of reviewer decision counts and turnaround times. Public releases, ARD feeds and snapshots have their own lifecycles.

## Verification

To reproduce the checks with the released Rust SDK and CLI, follow [test/compatibility/review-withdrawal/README.md](../../../../../../test/compatibility/review-withdrawal/README.md) in the source checkout.

`make test-functional-oidc` exercises revalidation and independent review against PostgreSQL. Reducing the submitter's role to history access preserves the decision and queue entry while denying evidence reads and submit replay. `make test-functional-default-off` checks that an authorized retry returns the original audit file byte for byte, records exactly one export for that user, and refuses the same key after export permission is revoked.
