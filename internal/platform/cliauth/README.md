# CLI human authentication

This package implements `catalogctl auth login`, `status`, and `logout`, plus access-token selection for commands that explicitly supply a login file. See the [human CLI login guide](../../../documentation/src/content/docs/reference/commands.md#human-cli-login) for flags and issuer setup.

- [Login](login.go) uses OpenID Connect (OIDC) authorization code flow with S256 Proof Key for Code Exchange (PKCE) and a loopback callback. It checks callback state and the signed ID token, then confirms the same human subject through the Catalog's `/api/v1/me`.
- [Issuer access and refresh](oidc.go) keep discovery, token, and key requests on the selected issuer origin. The caller supplies issuer and API trust separately. Refresh rechecks the original human membership with the Catalog before saving rotated credentials. A failed refresh prevents the requested Catalog operation.
- [Credential storage](store.go) binds each file to the issuer, client, API origin, subject, tenant, and membership. Owned private files and a persistent lock protect reads, atomic replacement, and removal. Status reads local state. Logout removes the local credentials.

Run `go test ./internal/platform/cliauth` for local checks. The [functional tests](login_functional_test.go) use owned issuer and API fixtures for login, refresh, and concurrent logout.
