# Anonymous MCP Registry publication contract

The Catalog implements the default-off read subset for [issue #24](https://github.com/open-agentic-catalog/open-agentic-catalog/issues/24). The [static cases](../../test/interoperability/mcp-registry-gallery/README.md) define expected results. The native Linux ARM64 editor passed anonymous browsing qualification.

## Selected inputs

The [pinned Registry OpenAPI](../../test/interoperability/mcp-registry-gallery/upstream/v0.1-f52dc85/openapi.yaml) identifies its document revision as `2025-12-01` and its wire paths as `/v0.1`. It is the reference for the read response shapes. It does not replace the [retained `server.json` schema](../../schemas/PROFILES.md#active-profiles), the experimental MCP Server Card, or the Catalog Control API contract.

[GitHub's custom-registry requirements](https://docs.github.com/en/copilot/how-tos/administer-copilot/manage-mcp-usage/configure-mcp-registry) select the list route and two detail forms below. The pin also defines version history, change filters, deleted records, and writes. The Catalog does not offer those operations in this slice. GitHub documents [separate policy limits](https://docs.github.com/en/copilot/concepts/enterprise/mcp-management). Browsing establishes neither enterprise enforcement nor permission to install or invoke a server.

The selected consumer is stock VS Code 1.143.1 at `e646868227c3e3a9e3f24277c8c7220be42c0be7`. The native run used Linux ARM64. Linux AMD64 was not tested. The [client source](https://github.com/microsoft/vscode/blob/e646868227c3e3a9e3f24277c8c7220be42c0be7/src/vs/platform/mcp/common/mcpGalleryService.ts) requests `limit=50&version=latest` for normal browsing and omits `search` on continuation. The [manifest source](https://github.com/microsoft/vscode/blob/e646868227c3e3a9e3f24277c8c7220be42c0be7/src/vs/platform/mcp/common/mcpGalleryManifestService.ts) appends the route to an HTTPS base origin. It can probe `/v0.1/servers?limit=1` without a version filter. The gallery sends no explicit Catalog bearer token. Source review does not qualify native behavior or private authentication.

## Authority and disclosure

An operator enables the Registry for an exact anonymous discovery host. The mapping fixes one tenant and approved publisher domain. The default is off. An authenticated ARD host, a forwarded host header, or a caller credential cannot select another audience. Keep a Registry host bound to its original tenant while it retains native version history.

1. A namespace Publisher releases a reviewed MCP Listing. This action does not authorize Registry disclosure, even when the release visibility is `public`.
2. A tenant Publication Administrator uses a private publication preview to inspect one exact, currently eligible public release and its selected distribution. Show the Catalog identity, native name and version, sealed digest, and full definition that will become public. Show publisher extensions and literal header or environment defaults as part of that definition. Do not resolve credential bindings or inject deployment values.
3. The Publication Administrator explicitly selects the shown definition for this host and the anonymous audience. Bind the selection to tenant, host, audience, ListingRelease, ListingRevision, VersionRevision, representation ID and sealed digest. Use current tenant `publication.generate` authority for the narrow preview and selection. When OAuth scope checks apply, require `catalog.read` for preview and `catalog.publish` for selection. Do not grant general Resource content reads. Apply idempotency and a selection revision precondition to changes. Write required audit evidence atomically and recheck authority before replay.
4. A publication Job builds an immutable candidate from selected distributions. The API activates it under current tenant `publication.activate` authority and rechecks eligibility and selection. Any changed release, revision, representation or digest requires a fresh selection. A failed candidate leaves the previous active publication in place.

Admit only current, `published` public releases with approved reviews, current validation and an approved Catalog publisher domain for their AIR identifier (the Catalog resource identifier). Domain approval does not prove ownership of an upstream Registry namespace. Admit only a `valid` distribution under `mcp-registry-server-1.8.1-f52dc85`. Use sealed inline content or the exact digest-matched retained artifact. A URL or retrieval receipt is insufficient. If selected evidence lacks valid retained bytes or fails the HTTP response schema, refuse the candidate without fetching a URL.

Reserve the literal native version `latest` for the alias. Exclude it and other labels that cannot use the version path grammar below. Keep the original release and evidence. This exclusion does not affect an independently eligible primary MCP Server Card on ARD.

## Immutable membership and withdrawal

Use the [existing publication lifecycle](../../internal/publication/README.md) with a separate Registry active pointer and membership for the host and audience. A shared active pointer would tie a Registry-only refusal or withdrawal to unrelated ARD and AI Catalog availability. A separate pointer avoids that dependency but must join the same atomic safety-withdrawal command. Persist exact definition bytes and the sealed release, revision, representation and digest bindings with the immutable Registry profile and generation. Serve only that active evidence. Do not read mutable authoring records or call remote endpoints to answer public requests.

Each native name resolves to one explicitly selected current release. Refuse two eligible Listings with the same exact native name, even when their native versions differ. At activation, use a bounded exact lookup of the retained binding for host, audience, name and version. Refuse a different digest at a previously activated exact URL, including after withdrawal. Check and persist this binding in the same transaction as activation to prevent concurrent rebinds. Rollback repeats current eligibility and selection checks. Private historical snapshots do not supply extra exact-version reads.

Deprecation removes a release from new candidates. An active generation can still show it until the next activation. Retirement, supersession, revocation, selection removal and existing safety withdrawals take affected Registry membership offline atomically. Include Registry-only releases in the existing withdrawal preview and command. In the first slice, clear the affected Registry active pointer rather than edit a retained snapshot. Fresh or conditional reads then return `404` until another eligible Registry generation activates. Preserve the existing required audit and independently classified notification effects.

## Read contract

| HTTPS request | Successful response |
| --- | --- |
| `GET /v0.1/servers` | `200` with `servers` and `metadata`. `metadata.count` is the current page size. Omit `metadata.nextCursor` on the last page. Do not return a total count. |
| `GET /v0.1/servers/{serverName}/versions/latest` | `200` with the sole active definition for the name. Do not sort version labels. |
| `GET /v0.1/servers/{serverName}/versions/{version}` | `200` only for the exact active version. A retired or missing version never falls forward. |

Each item and each detail response uses `{"server": <sealed definition>, "_meta": {}}`. Preserve every inner field. The sealed digest covers the retained definition, not this wrapper. Do not add an official Registry status or endorsement. The pinned editor reads wrapper `_meta`, defaults an omitted status to active, and drops definitions without a recognized package or a remote. Static schema validation alone cannot qualify what the editor displays.

Use one escaped path segment per parameter. Decode once and never reinterpret decoded text as a route. The decoded name must match the pinned schema's grammar, including exactly one slash. Compare names and versions exactly and case-sensitively. Allow a concrete version to match `[A-Za-z0-9][A-Za-z0-9._+-]{0,254}`. For example, `2.4.0%2Bbuild.7` means `2.4.0+build.7`. Refuse double encoding, malformed escapes, extra segments and other labels outside these rules.

| List parameter | Catalog behavior |
| --- | --- |
| `search` | ASCII case-insensitive substring of native `name` only. Accept 1 to 200 printable ASCII bytes when present. Omission means no filter on the first page. |
| `version` | Omission or `latest` selects the current definition per name. A concrete label matches the exact active version only. |
| `limit` | Accept decimal integers from 1 through 100. Default to 25. Cap a requested limit at 25 so the client can request 50 and still paginate. |
| `cursor` | Opaque, integrity-protected continuation, at most 4,096 bytes. Bind it to the Registry surface, tenant, host, audience, immutable generation, filters, effective limit and position. Keep the original filters and limit when the client omits them. Treat omitted `version` and `latest` alike on the first page. Refuse contradictory values. |

Refuse a raw query string over 16 KiB before decoding. Order by exact native name in byte order. Continue after the last returned name. Bound a definition to 256 KiB, a JSON page to 1 MiB, and a publication to 1,000 records and 16 MiB of Registry document data. Reuse the shared construction slot and aggregate projection, snapshot and work ceilings. Apply selection and byte bounds before materializing records. If the next item cannot fit the page budget, end the page with a continuation and leave that item for the next page. Reject excess candidate work rather than silently dropping membership.

| Condition | Result |
| --- | --- |
| Active generation, no matching definitions | `200`, `servers: []`, `metadata.count: 0`, no cursor. |
| Unknown or disabled host, no active generation, or missing name/version | `404`. On an enabled route return `{"error":"Server not found"}`. Do not reveal which condition applies. |
| Invalid or duplicate parameter, unsupported parameter such as `updated_since` or `include_deleted`, malformed matched path, or malformed cursor | `400` with `{"error":"Invalid registry request"}`. Detail reads accept no query parameters. |
| Valid cursor for a different generation of the same host and audience | `409` with `{"error":"Registry publication changed"}`. Restart from the first page. Wrong scope or contradictory parameters return `400`. |
| Unsupported HTTP method on an enabled read path | `405` with `Allow: GET, OPTIONS` and `{"error":"Method not allowed"}`. |
| Publication storage unavailable | `503` with `{"error":"Registry unavailable"}`. Do not disclose internal errors. |

Return `Cache-Control: no-store` on gallery responses. Do not return `304` for Registry reads or issue Registry ETags in this slice. In particular, a conditional request with an old validator cannot preserve a withdrawn body. Unsupported write and version history routes remain unavailable.

On enabled Registry routes, including error responses to matched requests, set `Access-Control-Allow-Origin: *`, `Access-Control-Allow-Methods: GET, OPTIONS`, and `Access-Control-Allow-Headers: Authorization, Content-Type`. An allowed browser preflight returns `204` with no body and no credential allowance. Check the exact host and supported path first. Refuse any other method or requested header in a preflight with `400`. A preflight does not read a definition or require an active generation. Allowing the `Authorization` header in preflight does not confer access. Leave the Control API's exact-origin rules unchanged.

## Qualification

The Linux ARM64 Compose API and worker used exact PostgreSQL roles. Two leased Jobs produced the old and replacement snapshots. The HTTPS gallery returned three selected definitions with exact sealed bytes, including the publisher extension. List pagination, latest and exact detail, preflight, wrong-host refusal, withdrawal and rollback passed. Removing a selection withdrew the active snapshot and blocked rollback. The run removed its Compose resources and local image.

The [functional inventory](../../test/functional/coverage.json) lists the PostgreSQL and HTTP evidence. The native editor run below is separate from the packaged service qualification above.

Stock VS Code on native Linux ARM64 used a disposable profile and trusted the private CA for the owned HTTPS Registry. The editor probed `/v0.1/servers` with `limit=1`. It then browsed with `limit=50&version=latest`. The filtered request added `search=docs-fixture`. The continuation used the returned cursor without repeating `search` and returned the remaining match.

The editor displayed all 26 matching entries in fixture order and excluded the nonmatching entry. It displayed version `2.4.0+build.7` for `com.example/docs-fixture-25` from the list metadata. The editor did not request a detail route. Separate HTTPS checks compared the exact and latest responses to the sealed definition bytes and verified missing-version refusal and preflight.

The editor could reach only the owned Registry edge. The network rule rejected other outbound traffic, and no listed runtime, package, or model was fetched. Cleanup removed the profile, network rule, Compose resources, and disposable guest. This result covers anonymous browsing only. It does not cover private authentication, installation, invocation, or enterprise policy enforcement.
