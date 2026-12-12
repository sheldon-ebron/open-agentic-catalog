use super::*;
use crate::unit::options;
use open_agentic_catalog::ApiError;

#[test]
fn search_continuation_keeps_the_local_origin_filters_and_per_page_limit() {
    let mut options = options();
    assert_eq!(
        serde_json::to_value(options.search(None).unwrap()).unwrap(),
        json!({"origins": ["local"], "limit": 10})
    );
    options.query = Some("tools + data".to_owned());
    options.kind = Some(ResourceKind::McpServer);
    let mut expected = json!({
        "origins": ["local"], "limit": 10, "text": "tools + data", "kinds": ["mcp_server"]
    });
    assert_eq!(
        serde_json::to_value(options.search(None).unwrap()).unwrap(),
        expected
    );
    expected["cursor"] = json!("next+/=%23");
    let next = options.search(Some("next+/=%23")).unwrap();
    assert_eq!(serde_json::to_value(next).unwrap(), expected);
}

fn record() -> CatalogRecord {
    let at = "2026-01-01T00:00:00Z";
    let digest = format!("sha256:{}", "a".repeat(64));
    let id = |n: u32| format!("00000000-0000-7000-8000-{n:012}");
    let (tenant, namespace, resource, version, revision) = (id(1), id(2), id(3), id(4), id(5));
    let (evidence, listing, metadata, release) = (id(6), id(7), id(8), id(9));
    serde_json::from_value(json!({
        "source": "local",
        "resource": {
            "id": resource, "tenantId": tenant, "namespaceId": namespace, "revision": 1,
            "kind": "agent", "canonicalIdentifier": "urn:air:catalog.example:demo:planner",
            "createdAt": at, "createdBy": "author", "updatedAt": at
        },
        "version": {
            "id": version, "tenantId": tenant, "resourceId": resource, "revision": 2,
            "version": "2.3.0", "sealedRevisionId": revision, "createdAt": at, "updatedAt": at
        },
        "versionRevision": {
            "id": revision, "tenantId": tenant, "resourceVersionId": version, "revisionNumber": 1,
            "contentSetDigest": digest, "evidenceSetId": evidence, "createdAt": at, "createdBy": "author",
            "representations": [{
                "id": id(10), "role": "primary", "mediaType": "application/a2a-agent-card+json",
                "profileId": "structural-v1", "contentDigest": digest, "size": 256,
                "validationState": "valid", "artifactId": "a".repeat(64)
            }]
        },
        "evidence": {
            "id": evidence, "tenantId": tenant, "subjectDigest": digest, "digest": digest,
            "state": "complete", "validationProfile": "structural-v1", "policyVersion": "unit",
            "legalRights": {"state": "not_assessed"}, "trust": {"state": "not_assessed"},
            "createdAt": at
        },
        "listing": {
            "id": listing, "tenantId": tenant, "namespaceId": namespace, "resourceId": resource,
            "revision": 2, "currentReleaseId": release, "createdAt": at, "updatedAt": at
        },
        "listingRevision": {
            "id": metadata, "tenantId": tenant, "listingId": listing, "revisionNumber": 1,
            "versionRevisionId": revision, "publisherId": id(11), "displayName": "Planner | Demo",
            "description": "Internal listing description", "license": "Apache-2.0",
            "visibility": "tenant", "digest": digest, "createdAt": at, "createdBy": "author"
        },
        "release": {
            "id": release, "tenantId": tenant, "listingId": listing, "listingRevisionId": metadata,
            "versionRevisionId": revision, "submissionId": id(12), "revision": 1, "state": "published",
            "activatedAt": at, "activatedBy": "publisher", "updatedAt": at
        }
    })).unwrap()
}

#[test]
fn projected_row_uses_the_release_identity_and_escapes_listing_text_once() {
    let row = Row::from_record(record());
    assert_eq!(row.name, "Planner | Demo");
    let report = Report {
        rows: vec![row],
        pages: 1,
        ..Report::default()
    };
    let output = report.render(&options());
    assert_eq!(
        output.lines().last().unwrap(),
        r"| Planner \| Demo | agent | 2.3.0 | 00000000-0000-7000-8000-000000000009 | urn:air:catalog.example:demo:planner | Apache-2.0 |"
    );
    assert!(!output.contains("Internal listing description"));
}

#[test]
fn projection_distinguishes_missing_license_from_a_long_declaration() {
    let mut value = record();
    value.listing_revision.license = None;
    assert_eq!(Row::from_record(value.clone()).license, None);
    let limit = "é".repeat(512);
    value.listing_revision.license = Some(limit.clone());
    assert_eq!(Row::from_record(value.clone()).license, Some(limit));
    value.listing_revision.license.as_mut().unwrap().push('é');
    assert_eq!(
        Row::from_record(value).license.as_deref(),
        Some("omitted: exceeds 512 characters")
    );
}

#[test]
fn malformed_success_and_refusal_have_distinct_body_free_diagnostics() {
    let response = |status| {
        ApiOpError::Api(Box::new(ApiError::<()> {
            status,
            headers: Default::default(),
            body: "private".to_owned(),
            raw_body: b"private".to_vec(),
            typed: None,
            parse_error: Some("private parse details".to_owned()),
        }))
    };
    assert_eq!(
        call_error("Record read", response(200)),
        "Record read failed: Catalog returned an unexpected or malformed success response (HTTP 200)."
    );
    assert_eq!(
        call_error("Search", response(403)),
        "Search failed: Catalog SDK: HTTP 403"
    );
}
