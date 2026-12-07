# In-process workflow tests

This package exercises complete Catalog workflows through composed services and HTTP boundaries with test-owned dependencies. All tests use the `functional` build tag. They run in the default broad local suite and do not require PostgreSQL or a deployed environment.

| File | Coverage |
| --- | --- |
| [e2e_test.go](e2e_test.go) | Author and review a release, run the publication worker, activate its candidate and verify the public manifest and search result. Replaying Resource creation preserves the original audit event. |
| [publication_replacement_functional_test.go](publication_replacement_functional_test.go) | Replace a release, reject stale activation and withdraw the replacement. An ineligible rollback leaves discovery withdrawn. A fresh snapshot restores both feeds and survives a retry of the original retirement. |
| [api_examples_test.go](api_examples_test.go) | Reviewed API examples exercised against the service. |
| [a2a_validation_test.go](a2a_validation_test.go) | Reject invalid Agent Card metadata at review and preserve retained validation evidence. |
| [artwork_functional_test.go](artwork_functional_test.go) | Qualify peer artwork and rating summaries through snapshots, source preferences and local artwork overrides. |
| [skill_frontmatter_test.go](skill_frontmatter_test.go) | Skill frontmatter through the composed validation path. |
| [upstream_corpus_functional_test.go](upstream_corpus_functional_test.go) | Qualify authoring, retained readback and publication eligibility across all four Resource kinds using reviewed upstream fixtures. |

Run `go test -tags=functional ./internal/integration -shuffle=on -count=1` for all tests in this package. `make test-e2e` selects only `TestEndToEndAuthorReviewPublishDiscoverAndWork`; it does not run the API-example or Skill-frontmatter tests. The full package is included in `make test` and `make verify`, but excluded by `make test-unit`. Database tests belong with [platform/database](../platform/database/README.md); packaged deployment workflows live under [test](../../test/README.md).
