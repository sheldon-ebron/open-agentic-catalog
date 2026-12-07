# Human resource ratings

Each verified human account can retain at most one current opinion per tenant and target. A local target binds a Resource to an immutable VersionRevision. A foreign target binds the Source and its presentation generation to the exact identifier, advertised version and kind. See [target and principal identities](types.go) and the [ratings guide](../../documentation/src/content/docs/guides/ratings.mdx).

The service checks current target access before accepting a score. Owners can withdraw even after losing target access. Withdrawal and moderator removal clear the score and consent. The stores enforce revisions and commit audit evidence with each change. See the [rating service](service.go), [memory store](store.go) and [PostgreSQL store](../platform/database/postgres_ratings.go).

Readers with target access see the active opinion count and an average when the count is nonzero. Publication uses a separate aggregate of consenting opinions for a local released version. Sharing requires deployment enablement, tenant opt-in for the host and audience, and the configured minimum number of consenting opinions. See the [sharing decision](../../documentation/src/content/docs/architecture/decisions/0023-human-resource-ratings.md#optional-sharing) and the [summary schema](../../schemas/extensions/ratings-v1.schema.json).

Run `go test -race ./internal/ratings` for isolated tests. For the other boundaries, see the [HTTP projection tests](../platform/httpserver/ratings_projection_test.go) and run `make test-integration` for the [PostgreSQL lifecycle and isolation test](../platform/database/ratings_integration_test.go).
