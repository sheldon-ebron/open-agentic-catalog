# Shared collections

A collection belongs to a namespace and holds references to local Listings. Member reads resolve each Listing's current eligible release. Readers need collection access in the owner namespace and resource access in each target namespace. Unavailable references stay retained and can reappear when access or eligibility returns. See the [shared collections guide](../../documentation/src/content/docs/guides/concepts.md#curate-a-shared-collection).

The service validates inputs, normalizes member filters and checks collection revisions. The stores apply current policy and filters before pagination, enforce quotas on retained references, and bind the member page to the collection revision and Catalog generation. Each save pairs the change with its audit record. See the [service and store contract](collections.go), [memory store](memory.go) and [PostgreSQL store](../platform/database/postgres_collection.go).

Run the isolated tests from the repository root.

```sh
go test -race ./internal/collections
```

Use the [HTTP authorization tests](../platform/httpserver/collection_authorization_functional_test.go) for scoped pages and revocation. Run `make test-integration` for the [PostgreSQL authorization and continuation tests](../platform/database/collection_authorization_integration_test.go) against a disposable database.
