# Reusable draft files

This package encodes and decodes `open-agentic-catalog-draft-v1` files. The Go codec loads the embedded `CatalogDraftFile` schema. The browser guard checks the same format, and both use shared fixtures. See the [draft file contract](../../api/README.md#reusable-draft-file-contract), [browser guard](../../catalog-ui/src/views/draft-file.ts) and [shared fixtures](../../api/testdata/catalog-draft/README.md).

The codec checks encoded size, JSON structure and decoded text budgets. Native documents and extension editor input stay opaque text, including unfinished input. Listing projection copies authoring fields and converts sealed artwork to input declarations. Import callers separately handle file access, package acquisition, native validation and destination authorization. See the [codec](draftfile.go), [Listing projection](listing.go) and [transfer guide](../../documentation/src/content/docs/guides/draft-transfer.mdx).

Run the Go fixture, budget and projection tests from the repository root.

```sh
go test -race ./internal/draftfile
```

Run `make ui-test-unit` for the [browser fixture tests](../../catalog-ui/src/views/draft-file.test.ts).
