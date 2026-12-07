# Local embedding profiles

[profiles/](profiles/README.md) contains checksum-pinned model inputs for local qualification and retrieval benchmarks. The application accepts one configured OpenAI-compatible endpoint per deployment. These profiles define the maintained test inputs.

For the [two-profile comparison](../../test/search-relevance/comparison-v2/README.md), use `make search-relevance-compare-install` to acquire BGE-small and MiniLM, then run `make search-relevance-compare` offline. The full [discovery-quality benchmark](../../test/search-relevance/benchmark/README.md) also evaluates Granite 278M and multilingual E5 Large. Follow its separate setup and run instructions.

For a single-model Go client check, use `make embeddings-install`, then `make test-embeddings`. These targets accept MiniLM or BGE-small and default to MiniLM. The test verifies the Catalog embedding adapter against an owned offline TEI container. `make embeddings-check` runs without services. See the [endpoint harness](../../test/embeddings/README.md) for selection, prerequisites and cleanup.

`make compose-up LOCAL_EMBEDDINGS=on` starts the offline model service. Enable runtime retrieval and apply the optional schema separately. See [hybrid search operations](../../documentation/src/content/docs/operations/hybrid-search.mdx) for the setup and Helm endpoint configuration.

Only selected model files enter ignored local caches. No model weights or Python runtime are included in Catalog images. Server/model pins, licences and preprocessing must be reviewed together before adding a new versioned profile; do not silently replace weights or tune using an inspected held-out set.
