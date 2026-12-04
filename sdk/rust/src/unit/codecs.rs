//! Isolated codec checks for editable draft inputs and binary evidence.

use super::*;
use time::{
    UtcOffset,
    macros::{date, datetime},
};

#[test]
fn audit_request_timestamps_preserve_utc_and_fractional_groups() {
    for (input, wire, nanos) in [
        ("2024-02-29T23:15:00Z", "2024-02-29T23:15:00Z", 0),
        (
            "2024-03-01T00:15:00.12+01:00",
            "2024-02-29T23:15:00.120Z",
            120_000_000,
        ),
        (
            "2024-02-29T21:15:00.1234-02:00",
            "2024-02-29T23:15:00.123400Z",
            123_400_000,
        ),
        (
            "2024-02-29T23:15:00.12345678Z",
            "2024-02-29T23:15:00.123456780Z",
            123_456_780,
        ),
    ] {
        let request: AuditExportRequest = serde_json::from_value(json!({
            "occurredFrom": input,
            "occurredBefore": "2024-02-29T23:45:00Z",
            "reason": "Inspect evidence"
        }))
        .unwrap();
        assert_eq!(request.occurred_from.date(), date!(2024 - 02 - 29));
        assert_eq!(request.occurred_from.offset(), UtcOffset::UTC);
        assert_eq!(
            (request.occurred_from.hour(), request.occurred_from.minute()),
            (23, 15)
        );
        assert_eq!(request.occurred_from.nanosecond(), nanos);
        assert_eq!(serde_json::to_value(request).unwrap()["occurredFrom"], wire);
    }

    let request = AuditExportRequest::builder(
        datetime!(2024-02-29 23:45:00.1234 UTC),
        datetime!(2024-03-01 00:15:00.12 +01:00),
        "Compare reviewed receipts".into(),
    )
    .build();
    assert_eq!(
        serde_json::to_string(&request).unwrap(),
        r#"{"occurredBefore":"2024-02-29T23:45:00.123400Z","occurredFrom":"2024-02-29T23:15:00.120Z","reason":"Compare reviewed receipts"}"#
    );
}

#[test]
fn optional_timestamp_and_date_keep_their_distinct_wire_shapes() {
    let sunset = ReleaseTransition::builder("Planned deprecation".into())
        .sunset_at(datetime!(2024-02-29 23:15:00.12 -02:00))
        .build();
    assert_eq!(
        serde_json::to_value(sunset).unwrap(),
        json!({
            "reason": "Planned deprecation",
            "sunsetAt": "2024-03-01T01:15:00.120Z"
        })
    );

    for input in [
        json!({"reason":"Planned deprecation"}),
        json!({"reason":"Planned deprecation", "sunsetAt":null}),
    ] {
        let transition: ReleaseTransition = serde_json::from_value(input).unwrap();
        assert!(transition.sunset_at.is_none());
        assert_eq!(
            serde_json::to_value(transition).unwrap(),
            json!({"reason":"Planned deprecation"})
        );
    }
    let transition: ReleaseTransition = serde_json::from_value(
        json!({"reason":"Planned deprecation", "sunsetAt":"2024-03-01T00:15:00.12+01:00"}),
    )
    .unwrap();
    let time = transition.sunset_at.unwrap();
    assert_eq!(time.offset(), UtcOffset::UTC);
    assert_eq!(time.date(), date!(2024 - 02 - 29));
    assert_eq!(time.nanosecond(), 120_000_000);
    assert_eq!(
        serde_json::to_value(transition).unwrap()["sunsetAt"],
        "2024-02-29T23:15:00.120Z"
    );

    let leap_day = json!({"date":"2024-02-29","partial":false});
    let day: ReviewDay = serde_json::from_value(leap_day.clone()).unwrap();
    assert_eq!(day.date, date!(2024 - 02 - 29));
    assert_eq!(serde_json::to_value(day).unwrap(), leap_day);
}

#[test]
fn invalid_catalog_dates_and_timestamps_return_codec_errors() {
    let mut request = json!({"occurredBefore":"2024-03-01T01:00:00Z","reason":"Inspect evidence"});
    assert!(serde_json::from_value::<AuditExportRequest>(request.clone()).is_err());
    for invalid in [
        json!(null),
        json!(17),
        json!("2023-02-29T00:00:00Z"),
        json!("2024-02-29T00:00:00"),
    ] {
        request["occurredFrom"] = invalid;
        assert!(serde_json::from_value::<AuditExportRequest>(request.clone()).is_err());
    }
    assert!(
        serde_json::from_value::<ReleaseTransition>(
            json!({"reason":"Inspect evidence","sunsetAt":"invalid"})
        )
        .is_err()
    );
    assert!(
        serde_json::from_value::<ReviewDay>(json!({"date":"2023-02-29","partial":false})).is_err()
    );

    for out_of_range in [
        datetime!(-9999-01-01 00:00 +01:00),
        datetime!(0000-01-01 00:00 +01:00),
        datetime!(9999-12-31 23:59:59 -01:00),
    ] {
        let transition = ReleaseTransition::builder("Inspect evidence".into())
            .sunset_at(out_of_range)
            .build();
        assert!(serde_json::to_value(transition).is_err());
    }
}

#[test]
fn malformed_catalog_timestamps_are_not_rewritten_into_valid_commands() {
    // Both strings are refused by the Catalog's time.Time JSON decoder.
    // The dependency parser accepts an arbitrary separator and approximates leap seconds.
    for malformed in ["2024-02-29X23:15:00Z", "2016-12-31T23:59:60Z"] {
        let audit = serde_json::from_value::<AuditExportRequest>(json!({
            "occurredFrom": malformed,
            "occurredBefore": "2024-03-01T00:00:00Z",
            "reason": "Inspect evidence"
        }));
        let transition = serde_json::from_value::<ReleaseTransition>(json!({
            "reason": "Planned deprecation",
            "sunsetAt": malformed
        }));
        assert!(
            audit.is_err(),
            "accepted invalid audit timestamp {malformed}"
        );
        assert!(
            transition.is_err(),
            "accepted invalid sunset timestamp {malformed}"
        );
    }

    for input in [
        "2016-12-31T23:59:59.999999999Z",
        "2016-12-31t23:59:59.999999999z",
        "2016-12-31 23:59:59.999999999Z",
    ] {
        let valid: ReleaseTransition =
            serde_json::from_value(json!({"reason":"Planned deprecation","sunsetAt":input}))
                .unwrap();
        assert_eq!(
            serde_json::to_value(valid).unwrap()["sunsetAt"],
            "2016-12-31T23:59:59.999999999Z"
        );
    }
}

/// Draft modes retain authored strings, including unfinished editor content.
#[test]
fn draft_input_modes_select_exact_variants_and_preserve_editor_values() {
    let document = "{\"unknown\":9007199254740993,\"unfinished\":";
    for mode in ["data", "content"] {
        let wire = json!({"mode": mode, "text": document});
        let input: CatalogDraftRepresentationInput = serde_json::from_value(wire.clone()).unwrap();
        match &input {
            CatalogDraftRepresentationInput::CatalogDraftDocumentInput(value) => {
                assert_eq!(
                    value.mode,
                    if mode == "data" {
                        CatalogDraftDocumentInputMode::Data
                    } else {
                        CatalogDraftDocumentInputMode::Content
                    }
                );
                assert_eq!(value.text, document);
            }
            _ => panic!("Document mode selected another draft variant"),
        }
        assert_eq!(serde_json::to_value(input).unwrap(), wire);
    }

    let wire = json!({"mode": "url", "url": "https://"});
    let input: CatalogDraftRepresentationInput = serde_json::from_value(wire.clone()).unwrap();
    match &input {
        CatalogDraftRepresentationInput::CatalogDraftURLInput(value) => {
            assert_eq!(value.mode, CatalogDraftURLInputMode::Url);
            assert_eq!(value.url, "https://");
        }
        _ => panic!("URL mode selected another draft variant"),
    }
    assert_eq!(serde_json::to_value(input).unwrap(), wire);

    let handoff = "{\"git\":{\"repository\":\"";
    let wire = json!({"mode": "skill-package", "handoff": handoff});
    let input: CatalogDraftRepresentationInput = serde_json::from_value(wire.clone()).unwrap();
    match &input {
        CatalogDraftRepresentationInput::CatalogDraftSkillPackageInput(value) => {
            assert_eq!(value.mode, CatalogDraftSkillPackageInputMode::SkillPackage);
            assert_eq!(value.handoff, handoff);
        }
        _ => panic!("Skill package mode selected another draft variant"),
    }
    assert_eq!(serde_json::to_value(input).unwrap(), wire);

    let wire = json!({
        "mode": "plugin-archive",
        "url": "",
        "expectedDigest": "sha256:unfinished"
    });
    let input: CatalogDraftRepresentationInput = serde_json::from_value(wire.clone()).unwrap();
    match &input {
        CatalogDraftRepresentationInput::CatalogDraftPluginArchiveInput(value) => {
            assert_eq!(
                value.mode,
                CatalogDraftPluginArchiveInputMode::PluginArchive
            );
            assert_eq!(value.url, "");
            assert_eq!(value.expected_digest.as_deref(), Some("sha256:unfinished"));
        }
        _ => panic!("Plugin archive mode selected another draft variant"),
    }
    assert_eq!(serde_json::to_value(input).unwrap(), wire);

    let skill = "---\nname: unfinished\n";
    let wire = json!({
        "mode": "plugin-preparation",
        "manifest": "{\"name\":",
        "mcp": "{\"mcpServers\":",
        "skills": [skill],
        "sourceFiles": [
            {"path": "skills/example/SKILL.md", "retained": false},
            {"path": ".mcp.json", "retained": true}
        ]
    });
    let input: CatalogDraftRepresentationInput = serde_json::from_value(wire.clone()).unwrap();
    match &input {
        CatalogDraftRepresentationInput::CatalogDraftPluginPreparationInput(value) => {
            assert_eq!(
                value.mode,
                CatalogDraftPluginPreparationInputMode::PluginPreparation
            );
            assert_eq!(value.manifest, "{\"name\":");
            assert_eq!(value.mcp, "{\"mcpServers\":");
            assert_eq!(value.skills.len(), 1);
            assert_eq!(value.skills[0], skill);
            let files = value.source_files.as_ref().unwrap();
            assert_eq!(files.len(), 2);
            assert_eq!(files[0].path, "skills/example/SKILL.md");
            assert!(!files[0].retained);
            assert_eq!(files[1].path, ".mcp.json");
            assert!(files[1].retained);
        }
        _ => panic!("Plugin preparation mode selected another draft variant"),
    }
    assert_eq!(serde_json::to_value(input).unwrap(), wire);
}

/// Incomplete or mixed editor modes must not silently select another branch.
#[test]
fn draft_input_rejects_missing_required_and_other_mode_fields() {
    for (wire, required, other_field, other_value) in [
        (
            json!({"mode": "data", "text": ""}),
            vec!["mode", "text"],
            "url",
            json!("https://example.com/card"),
        ),
        (
            json!({"mode": "content", "text": "# Unfinished\n"}),
            vec!["mode", "text"],
            "handoff",
            json!("{}"),
        ),
        (
            json!({"mode": "url", "url": ""}),
            vec!["mode", "url"],
            "text",
            json!("must not be dropped"),
        ),
        (
            json!({"mode": "skill-package", "handoff": ""}),
            vec!["mode", "handoff"],
            "packageData",
            json!("AAEC/w=="),
        ),
        (
            json!({"mode": "plugin-archive", "url": ""}),
            vec!["mode", "url"],
            "manifest",
            json!("{}"),
        ),
        (
            json!({
                "mode": "plugin-preparation",
                "manifest": "",
                "mcp": "",
                "skills": []
            }),
            vec!["mode", "manifest", "mcp", "skills"],
            "url",
            json!("https://example.com/archive.zip"),
        ),
    ] {
        let mode = wire["mode"].as_str().unwrap();
        assert!(
            serde_json::from_value::<CatalogDraftRepresentationInput>(wire.clone()).is_ok(),
            "Valid {mode} editor control was refused"
        );
        for name in required {
            let mut missing = wire.clone();
            missing.as_object_mut().unwrap().remove(name);
            assert!(
                serde_json::from_value::<CatalogDraftRepresentationInput>(missing).is_err(),
                "{mode} accepted missing required field {name}"
            );
        }
        let mut mixed = wire.clone();
        mixed[other_field] = other_value;
        assert!(
            serde_json::from_value::<CatalogDraftRepresentationInput>(mixed).is_err(),
            "{mode} dropped the other mode's {other_field} field"
        );
        let mut unknown = wire;
        unknown["mode"] = json!("unsupported-editor-mode");
        assert!(
            serde_json::from_value::<CatalogDraftRepresentationInput>(unknown).is_err(),
            "Unknown mode fell through to a known branch"
        );
    }
}

/// Binary package decoding refuses damaged bytes and non-string wire values.
#[test]
fn skill_package_data_rejects_invalid_base64_and_wrong_wire_types() {
    let wire = json!({
        "role": "primary",
        "mediaType": "application/agent-skills+zip",
        "packageData": "AAEC/w==",
        "handoff": {
            "git": {
                "repository": "https://example.com/skills.git",
                "commit": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
                "directory": "skills/example"
            }
        }
    });
    let valid: RepresentationInput = serde_json::from_value(wire.clone()).unwrap();
    assert_eq!(
        valid.package_data.as_deref(),
        Some([0u8, 1, 2, 255].as_slice())
    );
    for invalid in [
        json!("not*base64"),
        json!("AAEC/w="),
        json!(42),
        json!(false),
        json!({"bytes": [0, 1, 2, 255]}),
    ] {
        let mut changed = wire.clone();
        changed["packageData"] = invalid;
        assert!(
            serde_json::from_value::<RepresentationInput>(changed).is_err(),
            "Typed packageData accepted damaged base64 or a non-string value"
        );
    }
}

/// The opt-in selector and exact private explanation survive generated codecs.
#[test]
fn declared_mcp_tools_keep_explicit_false_distinct_from_omission() {
    for wire in [
        json!({"nativeCapabilities":{"agentStreaming":false,"agentSkillIds":["resolve-invoices"],"agentSkillTags":["finance, billing "]},"origins":["local"]}),
        json!({"nativeCapabilities":{"mcpTransports":["sse"],"mcpProtocolVersions":["2026-07-28"]},"origins":["local"]}),
        json!({"text":"pdf tables","includeMcpTools":true,"origins":["local"]}),
        json!({"includeMcpTools":false}),
        json!({}),
    ] {
        let query: CatalogSearch = serde_json::from_value(wire.clone()).unwrap();
        assert_eq!(serde_json::to_value(query).unwrap(), wire);
    }
    let wire = json!({"representationId":"00000000-0000-7000-8000-000000000001",
        "contentDigest":"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
        "matchedToolCount":1,"tools":[{"name":"extract_pdf_tables","descriptionTruncated":false}],"truncated":false});
    let matched: MCPToolMatch = serde_json::from_value(wire.clone()).unwrap();
    assert_eq!(serde_json::to_value(matched).unwrap(), wire);
}
