# CLI HTTP transport

This package supplies the HTTP transport used by [catalogctl](../../../cmd/catalogctl/README.md). Each session uses an explicitly selected origin. HTTPS is required except for literal loopback IPs. Optional private CA certificates extend system trust.

- Authenticated sessions take a bearer value or token file. Callers select routes, encode requests, and supply command headers. Anonymous sessions build credential-free GET requests for the ARD manifest and List. See the [remote reads](../../../documentation/src/content/docs/reference/commands.md#remote-catalog-reads) and [anonymous publication](../../../documentation/src/content/docs/reference/commands.md#read-an-anonymous-publication) guides.
- The transport refuses redirects and disables environment proxies. It bounds response headers and applies the selected timeout to the request.
- [JSON exchanges](client.go) bound the response body and check the allowed status and JSON content type. They require an unambiguous JSON object and preserve accepted request IDs and ETags exactly. Failures expose bounded, token-redacted diagnostics.

Run `go test ./internal/platform/controlclient` for isolated input checks. The CLI's [remote transport](../../../cmd/catalogctl/remote_functional_test.go) and [anonymous discovery](../../../cmd/catalogctl/discovery_functional_test.go) tests exercise real local HTTP and TLS.
