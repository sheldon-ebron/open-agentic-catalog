# Supported-release compatibility checks

These checks compare the current checkout with the first supported Catalog release. [baseline.json](baseline.json) records the release tag and commit. [check.py](check.py) uses the local tag and refuses a different commit.

| Target | What it checks |
| --- | --- |
| `make release-migration-check` | Checks that released SQL is unchanged, numbered migrations stay contiguous, and the embedded loaders consume every candidate SQL file. |
| `make release-api-check` | Uses the pinned API validator to check the candidate Control OpenAPI against the released contract. |
| `make release-chart-check` | Compares API and worker Deployment names and selectors in ordinary and upgrade Helm renders. |

Follow the [supported-release testing guide](../../documentation/src/content/docs/contributing/testing.md#upgrade-from-the-supported-v012-release) for the local tag and tool prerequisites. These comparisons run without a deployment. The [upgrade harness](../upgrade/README.md) exercises the released and candidate artifacts against retained data in owned Compose and Minikube deployments.

The [review-withdrawal fixtures](review-withdrawal/README.md) provide separate offline checks of published Rust and CLI readers against review and audit records.
