# AIR identifier compatibility assessment

**Disposition.** Retain ARD `ard-0.91-aa3e598` and AI Catalog `ai-catalog-1.0-b062278`. Preserve released identifiers, lookup behavior, and immutable snapshots. Keep the current sync classification. Inspect the proposed endpoint before a planned profile transition. A changed discovery interface requires a replacement Source. A same-label grammar change can make an entry disappear from indexed Search even when the peer still serves the same artifact URL. [Issue #130](https://github.com/open-agentic-catalog/open-agentic-catalog/issues/130)

The assessment used Catalog main `8a39cde67c400280808f90c7670ae57fe1a69467` and the shipped `v0.1.2` at `9b8d5d2473e8afe4173a2edf2a404469700a5e2c`. Both have the same AIR parser and pinned bundles. The upstream review is dated 2026-12-07. It follows the [IETF draft-00 assessment](ietf-ard-draft-00-assessment.md). [Supported release](https://github.com/open-agentic-catalog/open-agentic-catalog/releases/tag/v0.1.2)

## Exact comparison inputs

| Input | Immutable revision and version evidence |
| --- | --- |
| Selected ARD | `aa3e598bb7752a9175897823234311216acfa864`. Prose v0.91. The old basic example declares manifest `specVersion: "1.0"`. The public specification still describes the older grammar. [Pinned profile inventory](../../schemas/PROFILES.md) and [published Appendix C](https://agenticresourcediscovery.org/spec/#appendix-c-agent-naming-urn-format) |
| Merged ARD | `03063a3c15a16ddf26e9772211b73fec1883590a`. No release tag was listed. The prose still prints v0.91 and the basic example still declares `specVersion: "1.0"`. The naming change is at `41c8712de45185e501b1828d0de90ba1e4514759`. [Merged PR](https://github.com/ards-project/ard-spec/pull/119) and [commit and ADR](https://github.com/ards-project/ard-spec/blob/03063a3c15a16ddf26e9772211b73fec1883590a/adr/0011-adopt-ai-catalog-urn-grammar.md) |
| Selected AI Catalog | `b062278fd7f5a83202d33208f1d07c5b5eb7ccb3`. Catalog accepts consumer major 1 and emits wire `1.0`. The selection uses a commit and retained bundle. [Pinned profile inventory](../../schemas/PROFILES.md) |
| AI Catalog release candidate | Tag `v0.9.0` at `19208af2f8adbc0a6457e3ff36ce691a304fbd97`. GitHub lists it as a release. The specification calls it the candidate for 1.0 and requires wire `0.9`. The checked `main` at `08692c41e6760d8e57279c98315079c6b4c369d6` still uses wire `0.9`. [Tag](https://github.com/Agent-Card/ai-catalog/releases/tag/v0.9.0), [RC specification](https://github.com/Agent-Card/ai-catalog/blob/19208af2f8adbc0a6457e3ff36ce691a304fbd97/specification/ai-catalog.md), and [post-tag changes](https://github.com/Agent-Card/ai-catalog/compare/19208af2f8adbc0a6457e3ff36ce691a304fbd97...08692c41e6760d8e57279c98315079c6b4c369d6) |

Both ARD comparisons used `$defs.ArdEntry` and `$defs.ArdManifest` from the exact `spec/schemas/ard-entry.schema.json`. The pinned `conformance/bin/conformance-test` was last changed at `c21ac6a70c5ee0c857a84db875a81e44a028919d` and has Git blob `672c29ae25707503936beaa2cbcc92683bf29083`. The merged comparison tool was last changed at `41c8712de45185e501b1828d0de90ba1e4514759` and has blob `6bc1677a3d26264a8dcd8e76a5d6536d4f7979fb`. Only the pinned tool was executed. Its warnings and results qualify the selected profile.

| Exact file | SHA-256 |
| --- | --- |
| Pinned ARD schema | `011b86d55fd5d2883dffae3f0577d26f5efb56ca866eb079edbc78a628f95499` |
| Merged ARD schema | `b97545500e1d4f2771ac71e7d00b5065d66b552e688c68788fac8bb1692f4109` |
| Pinned ARD `conformance/examples/basic/ard.json` | `9c6b35eebc6da1e8b3aba9ef80ff97c1e07bdb52806e8a68f2afc145753cd5f2` |
| Merged ARD `conformance/examples/basic/ard.json` | `2ee42a2659b6d643394c78befda3a5637e0ed57712bff3917c8739cfc99770d5` |
| AI RC `specification/examples/ai-catalog.json` | `2c6c0e47cdca76ff08f6b1efd8ad019ce6652231beac6fc64aa751c0e693f7d2` |

The IETF discovery draft remains an individual `-00`. It describes a namespace-bearing identifier and requests AIR registration. The checked IANA registry has no `air` entry. Track the DAWN drafts separately. The ARD v1.0 work, proposed direct identifier lookup, and proposed latest-version Search are also separate from the merged comparison. The selected ARD v0.91 has no normative complete-entry lookup by identifier. [IETF draft](https://datatracker.ietf.org/doc/draft-bu-dawn-ard-discovery/), [IANA registry](https://www.iana.org/assignments/urn-namespaces), [ARD v1.0 gaps](https://github.com/ards-project/ard-spec/issues/117), [lookup proposal](https://github.com/ards-project/ard-spec/pull/74), and [version proposal](https://github.com/ards-project/ard-spec/pull/120)

## Identity matrix

The 25 synthetic cases use these complete entry bytes, with the identifier and any indicated fields replaced. For the complete manifest check, wrap each entry in `{"entries":[...]}`. The entry and single-entry manifest schemas agreed for every case.

```json
{"identifier":"urn:air:acme.com:weather","displayName":"Synthetic assessment entry","type":"application/a2a-agent-card+json","url":"https://fixture.invalid/entry.json"}
```

| Identifier or entry variation | Pinned schema | Merged schema | Catalog interpretation |
| --- | --- | --- | --- |
| `urn:air:acme.com:weather` | Pass | Pass | Terminal name `weather`, with no namespace in the selected grammar and no kind in the merged grammar. |
| `urn:air:acme.com:finance:assistant` | Pass | Pass | Namespace `finance`, name `assistant`. The merged grammar reads name `finance`, kind `assistant`. |
| `urn:air:acme.com:finance:reports:assistant` | Pass | Fail | Two namespace segments, name `assistant`. |
| `urn:air:acme.com:finance/assistant` | Fail | Pass | AIR parser refuses slash. The merged name is `finance/assistant`. |
| `urn:air:acme.com:finance/assistant:skill` | Fail | Pass | AIR parser refuses slash. The merged kind is `skill`. |
| `urn:air:acme.com:code-review` | Pass | Pass | Name `code-review`. Distinct from the kind-bearing spelling. |
| `urn:air:acme.com:code-review:skill` | Pass | Pass | Namespace `code-review`, name `skill`. The merged grammar reads name `code-review`, kind `skill`. |
| `urn:air:ACME.com:finance:assistant` | Pass | Pass | Canonicalizes to lowercase publisher. The merged comparison preserves the spelling. |
| `urn:air:acme.com.:finance:assistant` | Pass | Pass | Removes the publisher's trailing dot. The merged comparison does not imply equivalence. |
| `URN:AIR:acme.com:finance:assistant` | Fail | Fail | Direct AIR parsing accepts and canonicalizes the prefix. Both schemas require lowercase `urn:air:`. |
| `urn:air:acme.com:finance:Assistant` | Pass | Pass | Retains uppercase `A` in the name. The exact key differs from `assistant`. |
| `urn:air:acme.com:finance%2Fassistant` | Fail | Pass | AIR parser refuses the escape. The merged comparison keeps the escape and is exact. |
| `urn:air:acme.com:finance%2fassistant` | Fail | Pass | Merged schema accepts the lowercase hex spelling. Merged canonical spelling uses uppercase hex. |
| `urn:air:acme.com:finance%G0assistant` | Fail | Fail | Invalid escape. |
| `urn:air:localhost:weather` | Pass | Pass | AIR parser requires a dotted domain. |
| `urn:air:127.0.0.1:weather` | Pass | Pass | AIR parser refuses IP literals. |
| `urn:air:acme.com:.:kind` | Pass | Pass | AIR parser refuses the dot segment. |
| `urn:air:acme.com:finance:..` | Pass | Pass | AIR parser refuses the double-dot segment. |
| `urn:air:acme.com:weather:` | Fail | Fail | Empty terminal segment. |
| `https://id.acme.com/weather` | Fail | Fail | Private authoring and explicit AI Catalog Level 1 validation can admit this opaque identity. It has no normalized AIR projection. |
| `urn:air:acme.com:` plus 65 lowercase `s` characters | Pass | Pass | AIR parser enforces a 64-character segment limit. |
| `finance:assistant` with identical complete `@id` and `identifier` | Pass | Pass | Complete-entry validation accepts the match. |
| `finance:assistant` with `@id: "urn:air:ACME.com:finance:assistant"` | Pass | Pass | Catalog rejects the complete entry because the two strings differ before canonicalization. |
| `weather` with `version: ""` | Pass | Pass | Complete-entry schema validation accepts it. The federation projection rejects a present empty version for indexing. |
| `weather` with `version: "Preview 01"` | Pass | Pass | Federation can retain the supplied version label. Omission and presence bind different version groups. |

In the last four rows, the short name follows `urn:air:acme.com:`. The unmodified pinned basic manifest passed both schemas. The unmodified merged manifest passed the merged schema and failed the pinned schema on all four entry identifiers. The Catalog's standalone pinned manifest validator reported `/entries/0/identifier`. The merged prose permits an `@id` that identifies the same resource. Catalog's complete-entry validator requires the exact same string. [Selected validator](../../internal/standards/jsonschema.go) and [merged ARD text](https://github.com/ards-project/ard-spec/blob/03063a3c15a16ddf26e9772211b73fec1883590a/spec/ard.md)

The merged profile's whole-string comparison keeps kind-bearing, kindless, escaped, and literal slash spellings distinct. Its equality rules differ from generic RFC 8141 comparison for NID and scheme case or percent-escape hex case. The schemas check structure. Exact identity, FQDN validity, and publisher authorization each require separate checks. An RC publisher release signature binds exact fields, and a canonicalized Catalog projection can differ from the publisher-authorized input spelling. [RFC 8141 section 3.1](https://www.rfc-editor.org/rfc/rfc8141.html#section-3.1) and [RC release coverage](https://github.com/Agent-Card/ai-catalog/blob/19208af2f8adbc0a6457e3ff36ce691a304fbd97/specification/ai-catalog.md#entry-release-coverage)

In the persisted spelling control, a local peer served `urn:air:ACME.com.:agents:identity-calibration` twice, once without a version and once with `Preview 01`. Both occurrences retained the exact input spelling. Searching with that spelling returned two version groups under `urn:air:acme.com:agents:identity-calibration`, with version presence preserved. The control demonstrates normalization of raw evidence and supplies no publisher authorization.

## Retained read and affected boundaries

The supported-release Compose drill installed the shipped image, published an MCP Server, then upgraded the same PostgreSQL database to the assessment build. The private read `GET /api/v1/catalog/resources/{catalogRecordId}` used the retained ListingRelease UUID. Both released and current CLIs read that release after upgrade. The paired ARD and AI Catalog reads used the same immutable active snapshot, host, and audience. Both preserved the canonical identifier and version. ARD emitted the same string in `identifier` and `@id`. AI Catalog emitted `identifier` with wire `1.0`. Both documents' byte digests and response ETags stayed stable.

The Registry descriptor's identity was `urn:air:catalog.example.com:registry:open-agentic-catalog` and its operational endpoint was the fixture's `/ard/v1/` base URL. Querying the original identifier found the exact release. Querying a slash rewrite returned the old identifier as a lexical match in this fixture and did not yield an exact candidate identity. [Publication projection](../../internal/publication/manager.go) and [release upgrade drill](../../test/upgrade/README.md)

| Boundary | Binding to preserve |
| --- | --- |
| Authoring and relationships | Resource creation canonicalizes valid AIR identifiers and can accept bounded opaque private identifiers. Relationships require a canonical AIR target and may bind a specific Version. Public discovery requires a parseable AIR identifier and eligible native representation. [Catalog service](../../internal/catalog/service.go) and [AIR parser](../../internal/catalog/urn.go) |
| Exact Search and continuation | Exact ranking normalizes otherwise valid AIR spelling. A lexical match can still return a different key. Indexed identity groups bind normalized identifier, version presence and version, plus eligible source evidence. Live continuation binds selected Source revisions, configuration and fetch-time access, and exact result identifiers, versions and entry digests. [Exact Search](../../internal/catalog/search_profile.go), [indexed projection](../../internal/platform/database/postgres_indexed_search.go), and [live replay](../../internal/federation/live_replay.go) |
| Source scope and evidence | Scope checks publishers and exact exclusions against the selected interpretation. An approved fetch origin can supply evidence under its Source revision. Scope and origin confer no publisher signature. Observation groups use the canonical AIR key with version presence when possible. A raw-only entry with no parseable AIR key uses retrieval digest, entry position and exact entry digest. A raw-only entry with a parseable key can still have an identifier-keyed observation. [Source scope](../../internal/federation/scope.go) and [observation keys](../../internal/federation/observation.go) |
| Adoption and import | Adoption checks current Source membership and scope and binds the exact occurrence, revision, version and digests before local mutation. A matching URL cannot transfer that authority to another spelling. CLI draft import and retained release reads use their explicit Resource or ListingRelease references. [Adoption](../../internal/federation/adoption_version.go) and [draft import](../../cmd/catalogctl/import_draft.go) |
| Publisher-bound ANS | The selected verifier checks the configured publisher and exact entry identifier, name, version and receipt subject. Its local `TestNameCollisionAndPublisher` accepted the permitted publisher and rejected a colliding display name and an unapproved publisher. A syntax change cannot transfer that result. [Trust job selection](../../internal/federation/trust.go) and [verifier](../../internal/standards/anstrust/verify.go) |

The selected AI Catalog Level 1 validator accepted a non-empty opaque HTTPS identifier without a Trust Manifest. Normalized Catalog federation still requires valid AIR and a supported media type. For a nameless Agent in the pinned example, Catalog indexed the full `urn:air:acme-corp.com:agent:finance` as its display name. The pinned AI Catalog prose uses the trailing segment as a fallback and the RC uses the full name component. The optional kind label cannot change Catalog's kind derived from the delivery media type. [AI Catalog validator](../../internal/standards/ai_catalog.go) and [RC naming proposal](https://github.com/Agent-Card/ai-catalog/blob/19208af2f8adbc0a6457e3ff36ce691a304fbd97/adr/0030-urn-air-name-and-kind.md)

## Persisted refresh observations

The probe used compiled Catalog API and worker processes, disposable PostgreSQL, and a loopback TLS peer. It kept the approval and Source revision fixed in each sequence. Artifact URLs in the fixtures stayed as metadata.

| Refresh or control | Persisted result | Indexed result |
| --- | --- | --- |
| One unchanged old Agent entry to the full unmodified merged manifest | The successful sync advanced `LastCompleteSnapshotID` with withdrawal authority. The slash entry retained the exact bytes with `ARD_ENTRY_SCHEMA_INVALID`, with no normalized digest. The old colon-form observation became withdrawn. | One to zero. No normalized result for the slash spelling. |
| A mixed colon/slash manifest to slash-only | Two observations became withdrawn. The old slash occurrence at `/entries/1` and the new one at `/entries/0` had the same exact digest and different retrieval digests and source keys. | One to zero. |
| Preserve one entry with a changed JSON-LD input and remove another | Two observations became withdrawn. **Compare saved entries** reported **Changed** for the same key with the same exact entry digest and different normalization identity, and **Absent** for the removed key. | The changed key stayed searchable. The absent key disappeared. |
| Invalid root `{"entries":{}}` | The Job ended in `dead_letter` with `invalid_input`. The failed snapshot retained the retrieval digest and had zero members. Observation and occurrence counts stayed the same, and the complete pointer stayed at its previous snapshot. | Previous current view preserved. |
| Ordinary valid removal and valid colon-to-colon rename | A valid empty manifest removed the former key. A valid rename withdrew the former observation and established the new key. | An exact match on the old key disappeared in both controls. Search text could still match the renamed record lexically. |
| Explicit AI Catalog `0.9`, after an explicit `1.0` control | The parser refused major 0 as `UNSUPPORTED_PROFILE`. Inspection projected HTTP 400 `INVALID_ARGUMENT`. The sync Job ended in `dead_letter` with `invalid_input`. The failed snapshot retained the exact RC retrieval digest and had zero members. No observations or occurrences were added, and the complete `1.0` pointer and membership stayed current. | The original normalized `1.0` result stayed searchable. |
| The unchanged RC example served as `application/json` | The selected parser was ARD. The first Agent entry lacked the ARD display name and was retained with its exact bytes and an identifier-keyed observation. | No normalized result for that entry. A query could still match the different pinned AI Catalog control lexically. |

The old indexed entry was `urn:air:acme.com:agent:assistant`. Its candidate rewrite was `urn:air:acme.com:agent/assistant`. The unchanged shared URL supplied no identity link. The mixed and slash-only raw entry digest was `sha256:5671b1e290adacd9a598e2d26506196af1c69c1162f886e4133ab77925dd2bda`. The mixed retrieval digest was `sha256:da599a3349d32a386c42bfbc99493fb283a5c2407b560289cd5ff33a509b9e34`. The slash-only retrieval digest was `sha256:c88ed1aedfb0429a4d59c7aafd3090c4a52238ca61c8b6cfef04e096a8b268bf`. [PostgreSQL reconciliation](../../internal/platform/database/postgres_federation.go) and [operator guidance](../src/content/docs/operations/federation.mdx#maintain-publication-and-synchronization)

## Reproduction and follow-up

- Retrieve the schema and example paths from the exact upstream commits with `gh api` and the `application/vnd.github.raw+json` request header. Verify the SHA-256 values above. Validate with `jsonschema.Draft202012Validator`, referencing each schema's local `$defs` without resolving network references. Run both complete entry and complete manifest checks. Run `make profiles conformance-fixture` for the maintained pinned checks and pinned CLI.
- Use `make test-process-postgres` for the maintained synthetic slash-spelling, same-key context replacement, and AI Catalog wire-version cases. The suite compares saved occurrences and queries indexed Search. It also checks refusal of `0.9` on an approved `1.0` Source and recovery with a corrected document. To repeat the original-byte comparison, take the first entry as raw JSON from each upstream example. Serve the pinned entry alone, the full merged manifest, the two entries together, and the merged entry alone in the sequences above on a single owned peer. Keep the same media type and Source revision. Use the same peer for the generic JSON controls.
- Use `make test-release-upgrade` with the [verified shipped inputs](../../test/upgrade/README.md). The drill reads the exact ListingRelease and both well-known manifests before and after the upgrade. It checks matching identifiers and versions, the active snapshot, and both document hashes and ETags. To repeat the separate Search check, query the original key and the slash spelling and inspect the returned identifiers.
- Revisit the pins when an immutable upstream revision resolves the grammar and wire-version boundary or a selected peer has a concrete compatibility requirement. Require independent peer evidence, coverage for preserved issued identifiers and snapshot bytes, and exact positive and refusal cases before a separate profile change. Evaluate a Source-specific withdrawal hold separately if a compatibility need warrants it. Include genuine removal, valid rename, and incomplete-refresh controls. A general hold on entry errors could suppress genuine removals.

The assessment qualifies the documented local fixtures. Independent peer exchange, new profile conformance, automatic aliases, historical migration, and changes to trust policy require separate decisions and verification.
