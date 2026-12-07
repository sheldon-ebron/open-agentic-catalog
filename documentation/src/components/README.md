# Documentation components

[architecture/](architecture/README.md) contains static Astro components for technical diagrams embedded in MDX pages and reviewed source projections. These are build-time documentation components, not Catalog UI components or runtime dependencies.

Keep explanations and procedures in the surrounding manual page. Use `make docs-site-check` to verify rendered component inclusion, accessible labels and local SVG references.

The [manual edition panel](ManualEdition.astro) displays the public edition's version, source commit and PDF download link. See the [delivery procedure](../content/docs/contributing/documentation.mdx#prepare-the-public-website-and-pdf).

The [deployment sizing worksheet](DeploymentSizing.astro) renders measured Search profiles in HTML and loads its calculator in the browser. The [calculation module](deployment-sizing.ts) uses the direct PostgreSQL connection worksheet. Run `npm --prefix documentation run coverage:sizing` for the isolated calculator tests. The command requires every test to pass and the module to reach 100% line, branch and function coverage. After `make docs-build`, use `make test-docs-sizing` with the browser installed by `make docs-pdf-browser-install`. Use `DOCS_SIZING_TEST_URL` to select an owned loopback manual such as `http://127.0.0.1:4180/docs/`.
