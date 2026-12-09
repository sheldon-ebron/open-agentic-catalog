---
title: "ADR-0006: Identity and tenancy"
---

- Status: Accepted

## Question

Which identity responsibilities belong in the Catalog, and how does a verified caller resolve to one tenant?

## Context

Authentication establishes who or what is calling. Authorization establishes what that principal may do. Tenancy establishes which organization's data the request can address. These remain separate controls.

Resolve tenant identity through trusted deployment configuration and provisioned mappings before reading tenant-owned data. Row-level security, idempotency, cursors, Jobs, audit, source credentials and publication all depend on that tenant. The Catalog must not trust a tenant UUID selected through a request header, path, body or arbitrary claim.

The Catalog does not need to become an identity provider. The owning platform, UI, CLI, IDE, automation environment, or external identity service already handles login, consent, token acquisition, refresh, client credentials, and workload identity.

## Decision

The Catalog API is a token verifier, not an OAuth authorization server. It does not implement login, passwords, sessions, consent, PKCE, token issuance, refresh, client registration, or an identity directory. The optional browser host owns its OIDC client login, PKCE and encrypted sessions under [ADR-0018](0018-optional-catalog-browser-client.md). The separate [human CLI login](../../reference/commands.md#human-cli-login) owns an explicit private credential file and serialized refresh. Both clients send the user's access token without changing API authority.

Production callers present a bearer access token whose audience includes the Catalog. Each deployment selects one verifier. Both bind the verified issuer, audience, subject and time limits before resolving the Catalog membership.

- OIDC verifies signed JSON Web Token (JWT) access tokens with the configured issuer's discovered keys. It enforces its asymmetric algorithm allowlist, required issued-at and expiry times, valid optional not-before time and bounded clock skew.
- OAuth introspection verifies externally acquired bearer access tokens, including opaque tokens, through one resource-bound HTTPS endpoint. The API authenticates to that endpoint with its separate confidential client and validates the active response. It makes a bounded exchange for each protected bearer request, with no retries or caching. Endpoint failure denies the request without making the API unready. See the [introspection profile](../../reference/configuration.mdx#oauth-introspection-profile).

Ingress identity headers grant no Catalog authority. Fixed bearer credentials remain available only in explicitly configured development profiles. Private Control and authenticated ARD HTTP MCP use OIDC in production.

### Tenancy modes

Both modes use the same domain model, tenant columns, and forced PostgreSQL row-level security:

| Mode | Tenant derivation | Intended use |
| --- | --- | --- |
| Dedicated | One internal tenant UUID is bound to deployment configuration. A caller cannot select or override it. | Default for customer-controlled and single-organization deployments. |
| Shared | A trusted external organization key from the verified identity maps to an explicitly provisioned internal tenant UUID. | Opt-in for a shared platform deployment. |

Shared mode keys the mapping by identity realm and external organization key. An unknown key fails closed and never self-provisions a tenant. Dedicated mode retains tenant isolation internally; it does not use a separate schema or remove tenant keys.

### Authorization

The Catalog owns domain authorization: action permissions, assignment scopes, record visibility, ownership, lifecycle rules, separation of duties and audit. It stores memberships and scoped assignments in PostgreSQL. The identity provider does not need to carry Catalog namespace UUIDs. A future identity-provider group reconciliation feature would require a reviewed administrative allowlist and could never grant a role directly from a request-time claim.

OAuth scopes optionally limit what the token may do. OIDC reads the one configured string claim, `scope` by default or `scp`. Introspection reads the active response's standard string `scope`. Both require current Catalog permission on each protected operation. A broad scope never expands a narrower Catalog grant. See the [scope requirements by route family](../../reference/api-conventions.md#authentication-and-authorization).

Human and service callers use the same verified-token, tenant, authorization, row-level security, and audit path. Service credentials or workload identities are obtained outside the Catalog and map to explicit service actors; they do not bypass domain controls.

Tenant and realm provisioning, mapping, and realm suspension are operator or owning-platform operations. Whole-tenant hard deletion is outside v1. Support break-glass access remains disabled until an owning organization defines an audited, time-bounded policy.

### Scoped permission model

[Scoped authorization](0022-local-postgresql-authorization.md) defines tenant permissions, custom roles, direct-member groups and exact-namespace assignments in PostgreSQL. Authentication, realm, tenancy and OAuth checks remain independent. Runtime decisions use current retained permissions; compact principals and bounded self-access hints are not authorization authority. The [identity and security guide](../security.mdx) describes the implemented model.

### Public discovery

Public ARD access is decided separately in ADR-0009. Anonymous publication, when enabled, runs as a fixed anonymous principal against an active immutable publication snapshot and cannot reach private Catalog state. The pinned [ARD v0.91 specification](https://agenticresourcediscovery.org/spec/) does not require this service to operate an OAuth authorization server; authenticated discovery-host and Control API policy remain Catalog-owned deployment contracts rather than ARD conformance conditions.

### Provider-neutral qualification

Production interoperability requires both protocol-independent verifier tests and at least one independent provider path. The independent-provider test uses an exact digest-pinned provider for local HTTPS [OIDC discovery](https://openid.net/specs/openid-connect-discovery-1_0.html), JSON Web Key Set (JWKS) retrieval and client-credentials token acquisition. Controlled-provider tests retain deterministic malformed-document, redirect, rotation, cache-expiry and outage cases.

The independent Keycloak scenario follows the [local testing boundary](0003-runtime-packaging-and-local-test-environments.md#packaged-oidc-qualification). Its results apply only to the tested configuration. The provider remains external test tooling, not a runtime dependency.

A selected deployment still qualifies its actual issuer, token-acquisition owner, claim mapping, certificates, and failure behavior through selected-deployment tests.

Client credentials fits the automated real-provider scenario because it represents an application or service caller without automating login, consent, browser redirects, or passwords. The real-provider path proves a Catalog service membership. Human membership classification and denial remain testable with controlled signed OIDC tokens because actor type is Catalog-owned membership state rather than a trusted token role; the actual human login and token acquisition flow belongs to the owning UI, IDE, CLI, platform, or selected-deployment test. Direct Access Grants and other password flows are not introduced merely to manufacture a human token.

The [local introspection process tests](../../../../../../test/functional/README.md#oauth-introspection-qualification) use a separate loopback HTTPS issuer to issue opaque access tokens and exercise the resource-bound verification endpoint. They cover refresh-token refusal, revocation, provider failure, protected replay, current Catalog authorization and private trust.

Both verifiers use the embedded public roots and accept one optional bounded private certificate authority (CA) bundle on their dedicated HTTPS transport. OIDC uses it for discovery and key retrieval. Introspection uses it for the configured endpoint.

The bundle does not disable hostname or chain verification. It creates no general trust store, client-certificate support or provider-specific adapter.

## Rationale

- A common verified-bearer boundary lets Catalog clients use an external issuer for login and token acquisition. An operator can select local JWT validation or require a current decision from a resource-bound introspection endpoint.
- Audience binding prevents a token intended for another service from becoming a Catalog credential.
- Dedicated tenancy keeps the common self-managed deployment simple while preserving a safe path to shared deployments.
- Internal tenant UUID mapping prevents callers from selecting another tenant and keeps external organization identifiers out of persistence keys.
- Catalog-owned namespace authorization avoids oversized, stale, and provider-specific tokens.
- Optional scope ceilings preserve upstream least privilege without forcing two independent role systems to stay synchronized.

## Consequences

- Deployment configuration supplies verifier mode, trusted issuer and audience, optional private trust, tenancy settings, and optional OAuth scope enforcement. Introspection additionally requires a configured endpoint and API-only credential. The verified `sub` identifies the subject. Catalog membership supplies actor type and authority. Catalog ignores token roles, groups and tenant UUIDs.
- Shared deployments require durable, explicit identity-realm-to-tenant mappings. Operator commands suspend and reactivate realms. Membership administration supports suspension, reactivation and terminal offboarding. Suspending the final active realm requires operators to unpublish active snapshots and disable every configured discovery host for that tenant. The [realm command](../../operations/database-roles.mdx#identity-realm-administration) checks these prerequisites; it does not change hosts or snapshots. v1 does not add a tenant Control API or hard-delete workflow.
- Both verifiers use the dedicated and shared tenant resolver, durable human and service memberships, scoped assignments, final-administrator protections and optional OAuth scope ceiling. `catalogctl identity provision` establishes explicit identity state. Catalog derives authority from current assignments.
- The dedicated verifier supports the optional bounded `auth.trustBundleFile` input. Public roots remain the default, private certificates never enter other clients' pools, and process-wide root overrides are not a supported substitute. Trust loads at API startup; diagnostics report configured presence and the exact loaded content digest, not the file path or PEM bytes.
- Further identity-provider group mapping, if a demonstrated integration requirement later needs it, requires a separate reviewed design and explicit allowlist. It may only create or reconcile Catalog-owned assignments through an administrative boundary and can never become a direct request-time role grant.
- No authorization-server, login UI, token exchange, or credential issuance code belongs in `catalogd`. The optional UI host's client login and session boundary remains separate under ADR-0018.
- The runtime uses protocol-level verification with configured endpoints. Provider administration stays outside Catalog. Readiness remains independent of provider availability.

## Verification

- Positive and negative signature, algorithm, issuer, audience, subject, issued-at, expiry, not-before, key-rotation, and clock-skew tests pass.
- Dedicated binding, shared external-key mapping, unknown organization, request-supplied tenant selectors, service actors, and cross-tenant access are tested and fail closed.
- Role, namespace, visibility, separation-of-duties, and optional scope-ceiling tests prove that external claims cannot expand Catalog authority.
- PostgreSQL API transactions set the resolved tenant before tenant-table access, bind the resolved actor to authorization and audit evidence, and preserve forced row-level security in both modes.
- Local development cannot accidentally start with fixed tokens under a production profile.
- Provider outage tests prove bounded cached-key behavior and rejection after the safe cache window.
- The packaged independent-provider gate obtains a genuine Catalog-audience access token through the exact pinned independent provider's client-credentials flow and proves the service-account subject resolves only through its provisioned Catalog membership in dedicated and shared configurations. For the selected Keycloak canary, the gate also binds its exact upstream image and complete image-license inventory under ADR-0003's non-distributed test-tool rule.
- Private-trust tests prove a matching private issuer and its discovered HTTPS key endpoint work only through the configured OIDC transport, a hostname mismatch and an unconfigured private CA fail, public-root behavior remains available, and unrelated HTTPS clients do not inherit the private CA.
