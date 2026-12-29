# MCP Registry gallery contract cases

These synthetic cases accompany the [anonymous gallery contract](../../../documentation/records/anonymous-mcp-registry-contract.md). They are static expectations. No fixture starts an MCP server, acquires a package, or makes an outbound request. The `.invalid` targets are inert.

## Reference provenance

The reference is [modelcontextprotocol/registry](https://github.com/modelcontextprotocol/registry) at `f52dc8525a441a3abf5fedc9912152d95af5aab1`. [`openapi.yaml`](upstream/v0.1-f52dc85/openapi.yaml) is an exact copy of [`docs/reference/api/openapi.yaml`](https://github.com/modelcontextprotocol/registry/blob/f52dc8525a441a3abf5fedc9912152d95af5aab1/docs/reference/api/openapi.yaml), Git blob `61cae2da70253505d2db0df16d60292be2735c28`. It declares MIT. The upstream [license file](upstream/v0.1-f52dc85/LICENSE) records the project's MIT to Apache-2.0 transition and preserves both notices. Retain both sources without making a blanket license claim. The separate VS Code source is reviewed by link, not vendored here.

This compatibility reference is not part of the shipped runtime profile bundle. Run `shasum -a 256 -c SHA256SUMS` from `upstream/v0.1-f52dc85` to check the copies. The Catalog still validates the inner distribution against the separate [pinned `server.json` schema](../../../schemas/upstream/mcp/mcp-registry-server-1.8.1-f52dc85/server.schema.json).

## Setup and expected membership

Use `https://gallery.example.invalid` for the enabled anonymous host. Use [definitions.json](definitions.json) as the synthetic release inputs. Release `withdrawn` as an older Version of the Listing for `eligible` and activate it first. Supersede it and activate a Registry generation with exactly the following members in order:

| Native name | Version | Input key |
| --- | --- | --- |
| `com.example/docs-index` | `2.4.0+build.7` | `eligible` |
| `com.example/docs-scan` | `preview-1` | `secondMatch` |
| `com.example/weather` | `1.0.0` | `nonmatch` |

Keep `undisclosed` on a separate public Listing but do not select it for the gallery. Select `reserved` on another Listing and confirm the version exclusion. Keep its eligible primary Server Card independently published on ARD. Leave `conflict` and `rebind` out of the succeeding baseline generation. Introduce them only in the scenarios below.

## Read cases

In the table, `L` is `/v0.1/servers` and `D(name, version)` is the encoded detail route. Use [expected-detail.json](expected-detail.json) for both successful detail forms. Compare the complete inner document, including its publisher extension. On list responses, assert the exact rows, page count, and wrapper shape. Use [expected-list.json](expected-list.json) for the filtered and empty pages. The example token is a placeholder. A live test must use the token that the server returns. Terminal pages omit the cursor, and all pages omit any total.

| Case | Request | Expected result |
| --- | --- | --- |
| Browse and probe | `L?limit=50&version=latest` and `L?limit=1` | `200`, the three baseline members in order for browse. The probe returns only `eligible` and a cursor. |
| Filter first page | `L?search=DOCS-&limit=1&version=latest` | `200`, count `1`, only `eligible`, nonempty `nextCursor`. |
| Continue without search | `L?cursor=<first-cursor>&limit=1&version=latest` | `200`, count `1`, only `secondMatch`, no cursor. Never return `nonmatch` or a duplicate. |
| Change bound input | `L?cursor=<first-cursor>&search=weather` or the same cursor with `limit=2` | `400`, `{"error":"Invalid registry request"}`. |
| Exact list filter | `L?version=2.4.0%2Bbuild.7` | `200`, count `1`, only `eligible`, no cursor. |
| Empty filter | `L?search=unknown` or `L?version=1.9.0` | `200`, body `{"servers":[],"metadata":{"count":0}}`. |
| Latest and exact | `D(com.example%2Fdocs-index, latest)` and `D(com.example%2Fdocs-index, 2.4.0%2Bbuild.7)` | `200`, the same expected detail. The editor defaults its display status to active. |
| Missing or withheld | Detail for `undisclosed` or `reserved`, or exact version `1.9.0` or `9.0.0` of `docs-index` | `404`, `{"error":"Server not found"}`. No fallback or disclosure. |
| Invalid encoding | `D(com.example%252Fdocs-index, latest)` or `D(com.example%2Fdocs-index, 2%2F4)` | `400`, `{"error":"Invalid registry request"}` on a matched route. No second decode or route reinterpretation. |
| Invalid parameter | `L?limit=0`, `L?limit=101`, `L?limit=1&limit=2`, `L?include_deleted=false`, `L?updated_since=2025-12-01T00:00:00Z`, or a cursor of 4,097 bytes | `400`, `{"error":"Invalid registry request"}`. No partial response. |
| Preflight and headers | `OPTIONS` on `L` and the encoded exact detail route, with `Origin: https://browser.example.invalid`, requested method `GET`, requested headers `authorization, content-type` | `204`, empty body, allow origin `*`, methods `GET, OPTIONS`, headers `Authorization, Content-Type`, no credential allowance. An enabled GET returns the same CORS policy. |
| CORS isolation | Same preflight on a disabled or unknown host, an unsupported version-history path, or Control API | No gallery CORS grant. Control retains its own configured policy. |

## Publication transitions

| Case | Preparation and change | Expected result |
| --- | --- | --- |
| No selection or current digest mismatch | Withhold selection for `undisclosed`. Also prepare a revised definition without selecting the new digest. | No list, latest, exact or continued read exposes those definitions. A namespace Publisher cannot add a selection. |
| Name collision | Select `conflict` from its separate Listing while `eligible` remains selected. Request a candidate and activation. | Refuse the ambiguous candidate. The previous generation still returns the three baseline members. |
| Exact URL rebind | Select `rebind` as a new current release after `withdrawn` left the active publication. | Refuse activation. Exact `1.9.0` still returns `404`. |
| Deprecation | Deprecate `secondMatch` without activating a replacement. Then activate a generation without it. | Existing generation still shows it as active. Fresh list omits it after activation. Exact and latest reads for it return `404`. The first-page cursor from the earlier generation returns `409`, `{"error":"Registry publication changed"}`. |
| Safety withdrawal | Mark `eligible` retired, superseded or revoked, or revoke the first slice's disclosure selection. Exercise a case where only Registry includes the release. | Preview lists the affected Registry snapshot. Withdrawal clears its active pointer. List, latest and exact reads return `404`, including a request with `If-None-Match: *`. Retained definition and review evidence do not change. Rollback cannot reactivate the ineligible member. |
| Missing retained bytes | Select a schema-valid artifact-backed distribution. Use separate missing and digest-mismatched blob cases. | Candidate fails. Active membership does not change. No remote is fetched. |
| Wrong host or audience | Repeat a successful list, detail or cursor request on an unknown or disabled host. Also replay the cursor on a different enabled Registry host with its own publication. | Unknown or disabled host returns `404`. An active wrong-scope host returns `400` for the cursor and never discloses the original host's members. |

## Run the static tests

From the repository root, install the locked development tools with `make dev-tools-install`. Run the focused offline tests with:

```sh
.tools/dev/bin/python -B -m unittest discover -s test/interoperability -p test_unit_mcp_registry_gallery.py
```

The tests check the upstream file hashes, definition and response schemas, and expected page contents. They also run as part of `make test-tooling-unit`. They do not exercise an HTTP handler, publication lifecycle, or editor.

## Native qualification boundary

The HTTP filter case uses `limit=1` to make continuation observable. To exercise native pagination under the proposed cap of 25, extend the fixture to at least 26 independently named matching definitions and one published nonmatch. The expected ordered set must be independent of the HTTP or editor output. Use the existing [owned VS Code fixture](../../vscode/README.md). Record the requests the editor makes and the members it actually displays. Test exact detail separately unless the editor itself requests that URL. Require cleanup and no request to a listed runtime, package, model, or unrelated origin.
