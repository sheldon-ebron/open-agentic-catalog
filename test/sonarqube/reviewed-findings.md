# Reviewed SonarQube findings

This record preserves the evidence for individual issue decisions across SonarQube instances. Paths and lines refer to commit `3a6d19828676e14bf815ba91946fcdc4c7e374f0` unless a section specifies its own revision.

On a fresh instance, run `make sonarqube-scan` and find each occurrence by rule, path and source context. Compare the current code and its callers with the evidence below. Apply the recorded status in the issue's menu and include the reason. Review any changed or ambiguous occurrence before changing its status. See the [Catalog review procedure](README.md#review-a-suspected-false-positive).

## PostgreSQL password literals

Rule `secrets:S6698` flags password components of PostgreSQL connection strings. The listed occurrences use documented local development defaults or passwords seeded by the test harness. The development stack publishes PostgreSQL on host loopback. Its role bootstrap defines the API and worker accounts used by the local stack and test overlays. [Development profile](../../documentation/src/content/docs/reference/configuration.mdx#sample-profiles) and [role bootstrap](../../deployments/postgres/init.sql).

| File | Lines | Reason for False positive |
| --- | --- | --- |
| `Makefile` | 244 | The default migration DSN selects the local Compose owner on host loopback. The operator target accepts a separately supplied DSN for other databases. |
| `Makefile` | 1287 | The integration target starts a disposable Compose database, validates its dynamically assigned loopback port, and removes its volumes on exit. |
| `compose.yaml` | 120, 140, 164, 213 | Migration, development identity provisioning, API and worker connect to PostgreSQL in this development stack using its bootstrap credentials. |
| `config/postgres.json` | 28 | The development profile selects the API account seeded by local PostgreSQL role bootstrap. The hostname is the Compose database service alias. |
| `test/embeddings/semantic.compose.yaml` | 10 | The semantic qualification overlay uses its Compose database owner to install the test extension before migration. |
| `test/embeddings/semantic_restore.py` | 49 | The migration helper selects the fixture's source or restored Compose service during the semantic recovery exercise. |
| `test/embeddings/semantic_restored_runtime.compose.yaml` | 5, 8 | The API and worker target the disposable restored service after the harness verifies the restore. |
| `test/functional/backup_restore.compose.yaml` | 36, 45 | The restore harness selects its source or restored Compose service and database for the API and worker. |
| `test/functional/backup_restore.py` | 163 | The harness runs operator commands against the source or restored writer in the owned Compose project. |
| `test/functional/compose.yaml` | 7, 18 | The functional overlay connects the API and worker to the Compose project database with its seeded runtime accounts. |
| `test/functional/failover.compose.yaml` | 5, 12 | The two database names are the owned primary and standby services in the writer recovery fixture. |
| `test/functional/failover.py` | 98 | The operator helper selects the standby service in the owned writer recovery project. |
| `test/functional/peers.compose.yaml` | 91, 108, 124, 132 | The peer Catalog's migration, identity provisioning, API and worker target its dedicated fixture database. |
| `test/functional/webhooks.py` | 400 | The restore migration targets the separate webhook restore database in the harness's Compose PostgreSQL service. |
| `test/interoperability/agentfield/config.yaml` | 30 | The harness's internal network contains the AgentField database service and provisions the matching test account. |
| `test/interoperability/contextforge/compose.yaml` | 51, 68, 85 | The fixture seeds its own PostgreSQL roles and connects Catalog components on its internal Compose network. |
| `test/interoperability/mcp_matrix.py` | 198, 217 | The MCP matrix creates an internal Docker network and an owned PostgreSQL service, then uses its fixture owner and worker accounts. |
| `test/mcp-scanner/compose.yaml` | 39, 51 | The scanner fixture runs Catalog API and worker against its own PostgreSQL service and mounts the local role bootstrap. |

## Python hardcoded secret literals

Rule `python:S6418` flags synthetic authorization inputs in the occurrences below. The Catalog development identities come from the development profiles or fixture-specific copies. Production OIDC mode rejects configurations containing development tokens. [Development authentication](../../documentation/src/content/docs/guides/local-development.mdx#development-identities) and [configuration validation](../../internal/platform/config/validation.go).

| File | Lines | Reason for False positive |
| --- | --- | --- |
| `test/functional/security_scan.py` | 187 | The incorrect bearer value calibrates the scanner against the fixture Catalog. The harness requires an HTTP 401 before proceeding. |
| `test/interoperability/agentfield_campaign.py` | 109, 114, 115, 259 | The campaign uses Catalog development identities for fixture authoring and the publication path on the owned Catalog. |
| `test/interoperability/agentic_registry_client.py` | 231 | A Catalog development identity exercises the expected HTTP 403 from the fixture Catalog's live search. |
| `test/interoperability/ard_registry_campaign.py` | 41, 45, 47, 86, 90, 91 | The campaign uses Catalog development identities for fixture authoring and publication through its loopback Catalog client. |
| `test/interoperability/contextforge/client.py` | 253 | The fixture intentionally submits an invalid bearer value to its ContextForge service and asserts HTTP 401. |
| `test/langgraph/ard_functional.py` | 330 | The invalid private-config field is a redaction sentinel. The test asserts configuration rejection and that diagnostics omit the value. |
| `test/performance/public_delivery.py` | 87, 100 | Invalid bearer values exercise HTTP 401 on the private discovery host of the local workload fixture. |
| `test/performance/scenarios.py` | 87 | The performance harness derives a second tenant identity from the development profile before publishing its synthetic source snapshot. |
| `test/search-relevance/benchmark/agent_benchmark.py` | 144 | The SDK targets a loopback Catalog and uses a reader identity created by the benchmark fixture. |
| `test/search-relevance/benchmark/runtime.py` | 202, 286 | The request helpers use the benchmark's fixture reader and send requests to its loopback Catalog. |

## Fixture credential file permissions

Rule `python:S2612` flags read permissions on these fixture files. The owners create private host directories before the files are written. Selected fixture containers receive the required directory as a read-only mount. [Tutorial input preparation](../../examples/tutorials/local-oidc/prepare.py), [functional fixture supervisor](../functional/runner.py) and [webhook Compose overlay](../functional/webhooks.compose.yaml).

| File | Lines | Reason for False positive |
| --- | --- | --- |
| `test/functional/tutorial_oidc.py` | 174 | The file is generation metadata for the fixture's separate bearer token file. The tutorial prepares its enclosing host directories with mode `0700` and mounts the credential directory read-only for the fixture runtimes. |
| `test/functional/webhooks.py` | 414 | The replacement key is generated for this disposable run. Its host fixture directory has mode `0700`. The webhook overlay mounts the key directory read-only into the selected Catalog containers. |

## TLS certificate validation

Rule `python:S4830` flags these calls to `ssl.create_default_context()`. The resulting client contexts require server certificates and check the hostname. The fixture CA arguments select trusted issuers. The negative controls use system trust to exercise refusal of untrusted fixture certificates.

| File | Lines | Reason for False positive |
| --- | --- | --- |
| `test/demo/qualify_runtimes.py` | 71 | This default-context negative control requires a certificate verification error for the untrusted demo runtime. |
| `test/interoperability/adk/client.py` | 87 | The observation client validates the certificate and hostname with the mounted fixture CA. |
| `test/interoperability/agntcy_lab.py` | 185 | The fixed-origin opener validates TLS with the fixture CA and refuses redirects. |
| `test/interoperability/ans/native.py` | 66 | The HTTPS finder forward uses the supplied fixture CA, validates the hostname, and refuses redirects. |
| `test/interoperability/contextforge/client.py` | 45, 177, 248 | REST, admin, and access-denial clients use a verifying context with the mounted fixture CA. They disable proxy environment settings and redirects. |
| `test/interoperability/gateway/native.py` | 146 | The native client validates certificates and hostnames with the selected fixture CA. |
| `test/interoperability/gateway/native.py` | 361 | The negative control uses system trust and requires rejection of the untrusted gateway certificate. |
| `test/interoperability/mcp/catalog_client.py` | 105 | The loopback peer observation client validates TLS with its mounted fixture CA. |
| `test/interoperability/mcp/catalog_matrix.py` | 70, 110, 344, 360, 364 | The peer observations and the Control and ARD clients, including the refusal and anonymous controls, use verifying contexts with the mounted fixture CA. |
| `test/interoperability/plugins_http.py` | 61 | The loopback HTTPS connection validates its peer certificate and IP address against the fixture trust file. |
| `test/interoperability/spire/kubernetes_writer.py` | 43 | The HTTPS client validates the Kubernetes service hostname and certificate using the CA in the projected volume. |
| `test/minikube/fixtures/argocd/campaign.py` | 453 | The session request validates the Argo CD endpoint with the CA prepared for this owned fixture. |

## Private temporary paths

Rule `python:S5443` flags these uses of `/tmp`. The paths are inside a private directory created for the invocation or a container or sandbox with its own temporary filesystem. Where two findings share a line, columns are one-based.

| File | Lines | Reason for False positive |
| --- | --- | --- |
| `test/ci/local_workflows.py` | 126 | `mkdtemp` atomically creates an owner-only directory. The harness keeps its run state under that directory and cleans it up. |
| `test/functional/operators.py` | 143, 144 | The paths are per-run backup and progress files on the owned API container's private tmpfs. The CLI refuses existing output paths. |
| `test/interoperability/ard-explorer/confined.py` | 111 | The assertion checks the sandbox home. The launcher binds the invocation's private directory over `/tmp`. |
| `test/interoperability/ard_explorer.py` | 191, 192 | The launcher binds a subdirectory of its private `mkdtemp` directory as the sandbox's `/tmp` and sets HOME inside it. |
| `test/interoperability/mcp/catalog_matrix.py` | 93, 95 | The restart handshake uses markers in a dedicated matrix client container's tmpfs. The supervisor reads and writes them inside that same container. |
| `test/interoperability/mcp_stdio.py` | 56 | The seed command runs inside the owned Catalog fixture container and writes its state to that container's tmpfs. |
| `test/interoperability/pi_ard.py` | 390 | The launcher binds the temporary subdirectory of this invocation's private `mkdtemp` directory into the sandbox. |
| `test/interoperability/plugins_native.py` | 87 | The code checks for a marker in the dedicated Plugin test container's private tmpfs. |
| `test/interoperability/plugins_tools.py` | 121 (columns 35 and 65) | Both literals are in the assertion that the owned Plugin container has only the expected private tmpfs, with execution and set-ID behavior disabled. |
| `test/mcp-scanner/runner.py` | 58 | `TemporaryDirectory` creates an owner-only directory for the invocation and removes it when the fixture ends. |

## Rendered Kubernetes fixture controls

The SPIRE qualification renders the base manifest and writer patch locally before applying them. Its existing checks also verify the live Pod's token mount and the writer's exact access. [Writer setup and assertions](../interoperability/spire/kubernetes_renewal.py).

| Rule | File | Lines | Reason for False positive |
| --- | --- | --- | --- |
| `kubernetes:S6864` | `test/interoperability/spire/kubernetes.yaml` | 131, 134 | The admin and reviewer containers inherit their resources through `<<: *reader`. Both render with a 128 MiB memory limit. |
| `kubernetes:S6865` | `test/interoperability/spire/kubernetes-writer.yaml` | 7 | The patch inherits disabled service-account token automount. Only the writer mounts the projected token. The harness binds get and patch to one named Secret and verifies denial for other access. |

## Build and benchmark fixtures

| Rule | File | Lines | Reason for False positive |
| --- | --- | --- | --- |
| `docker:S6470` | `test/embeddings/Containerfile` | 8 | The maintained Minikube build passes the verified model cache as its entire context. The validator rejects unlisted files, symlinks, and hash changes before the build and verifies the cache again afterward. |
| `python:S5852` | `test/sdk/rust/generation.py` | 95 | Each repeated body fragment consumes one complete line, and its character class ends at the first newline. The opening and closing lines use different indentation from the body, so the engine has no overlapping ways to partition it. The generator test covers absent closers and changed indentation. |
| `python:S2245` | `test/search-relevance/benchmark/protocol.py` | 177 | The seeded generator samples benchmark family means for a reproducible confidence interval. The sampled values have no credential, identity, or access-control role. |

## IP address literals in local fixtures

Rule `python:S1313` flags these validation ranges, local fixture defaults, and confinement controls. Where several findings share one line, columns are one-based.

| File | Lines | Reason for False positive |
| --- | --- | --- |
| `examples/tutorials/local-oidc/compose.py` | 49 (columns 57, 71 and 88) | The three private IPv4 ranges validate the selected tutorial subnet. The launcher does not use them as connection targets. |
| `examples/tutorials/local-oidc/local_auth.py` | 273, 274 | These overridable defaults select a private network and frontend address for the local tutorial. Preparation validates both together. |
| `examples/tutorials/local-oidc/prepare.py` | 132 (columns 65, 79 and 96) | The three private IPv4 ranges constrain the tutorial's selectable subnet before it creates any resources. |
| `examples/tutorials/local-oidc/prepare.py` | 266, 267 | These overridable defaults feed the private subnet and frontend address checks for the local tutorial. |
| `test/functional/tutorial_oidc.py` | 588, 589 | These overridable private address defaults serve the disposable two-Catalog tutorial. The harness checks subnet overlap before starting it. |
| `test/interoperability/agentfinder_runner.py` | 415 | The public address is a denial test vector. The harness verifies a Docker internal network and a single network attachment before running the probe in the fixture's namespace. It requires the public connection to fail. |
| `test/interoperability/contextforge_runner.py` | 120 | The initial CIDR is a placeholder. The harness replaces it with the inspected fixture service address before the Catalog starts. |
| `test/mcp-scanner/relay.py` | 30 | The private range is an admission bound for the fixture subnet. The relay uses separately inspected addresses within the selected subnet. |
| `test/monitoring/launcher.py` | 184, 185 | These are overridable private defaults for the local archive fixture. The launcher validates the address against the selected subnet. |
| `test/monitoring/launcher.py` | 191 (columns 113, 127 and 144) | The three private IPv4 ranges validate the archive fixture's address. The launcher uses the selected address, with development-mode checks. |
| `test/packaging/tutorial_test_helpers.py` | 28, 29 | These private addresses are inputs to generated-metadata tests that run without services. |

## A2A demo listener

Rule `python:S8392` flags the Uvicorn bind in the opt-in A2A demo. The Compose overlay gives the container one demo bridge attachment and publishes its HTTPS port only on host loopback. On Docker Engine 29.1.3, the demo lifecycle qualification passed. Inspection confirmed the loopback publication before and after restart. This disposition covers Docker Engine 28 or newer with default bridge routing. Peers on the same bridge can reach the listener. [Compose overlay](../../compose.demo-runtimes.yaml), [demo lifecycle qualification](../demo/qualify_runtimes.py) and [Docker port publishing](https://docs.docker.com/engine/network/port-publishing/).

| File | Lines | Reason for False positive |
| --- | --- | --- |
| `test/demo/agent_runtime.py` | 97 | Uvicorn binds inside the container so Docker can forward the host loopback port to the development fixture. The Compose overlay controls host ingress. |

## Cleartext protocol alerts in fixtures and local parsing

Rules `javascript:S5332` and `python:S5332` flag these URL literals, local test transports, and listeners. The reasons identify the effective transport or the specific fixture boundary.

| Rule | File | Lines | Reason for False positive |
| --- | --- | --- | --- |
| `javascript:S5332` | `catalog-ui/scripts/ard-explorer-startup.mjs` | 25, 68, 95, 110 | The documentation-range address is a refusal control in a sandbox without an external route. The proxy must reject it and the browser route handler aborts the direct attempt. |
| `javascript:S5332` | `catalog-ui/scripts/packaged-journeys.mjs` | 1967 | The URL is rejected form input. The test checks the HTTPS-only validation error and proves the form submits no adoption request. |
| `javascript:S5332` | `documentation/scripts/check.mjs` | 79 | The dummy origin exists only to resolve links and paths while checking local build files. The check makes no request to it. |
| `javascript:S5332` | `documentation/scripts/pdf-export.mjs` | 57 | The dummy origin only parses the path of a request already received by the exporter. Its asset server binds to loopback. |
| `python:S5332` | `test/apigenerated/authoring_calibration.py` | 150 | The deliberately foreign origin is rejected by the constrained session before any network transport. |
| `python:S5332` | `test/apigenerated/calibration.py` | 98 | The deliberately foreign origin is a transport-refusal input. The session rejects it before opening a connection. |
| `python:S5332` | `test/functional/ard_checker.py` | 102 | This pattern rejects non-loopback origins before the functional clients use the local fixture. |
| `python:S5332` | `test/functional/failover.py` | 154 | The worker observation endpoint is the owned Compose port after a strict loopback check. |
| `python:S5332` | `test/functional/operators.py` | 39 | This pattern rejects non-loopback origins before constructing the operator test client. |
| `python:S5332` | `test/functional/peers.py` | 429 | The client targets the peer fixture's verified loopback host port and uses only its development identities. |
| `python:S5332` | `test/functional/release_upgrade.py` | 186 | The uncredentialed worker status read uses the Compose port after a strict loopback check. |
| `python:S5332` | `test/functional/security_scan.py` | 214 | The browser uses the invocation's ZAP proxy for synthetic test traffic. The supervisor verifies the internal network, and browser routing admits only the fixture origin. |
| `python:S5332` | `test/functional/tracing.py` | 109, 165 | Both status reads use the same verified loopback worker port to check process identity during the tracing fixture. |
| `python:S5332` | `test/functional/webhooks.py` | 336 | The worker observation helper checks the owned Compose port for loopback before making uncredentialed requests. |
| `python:S5332` | `test/interoperability/agentfield/observer.py` | 149 | The flagged HTTP control listener binds to loopback within the fixture's network namespace. The separate peer endpoint uses TLS. |
| `python:S5332` | `test/interoperability/agntcy_fresh.py` | 40 | The string lets the helper parse and validate an invocation-owned loopback address. The native CLI receives only the resulting local gRPC socket address. |
| `python:S5332` | `test/interoperability/ard-explorer/confined.py` | 151 | This pattern reads the loopback origin from the explorer log in a sandbox with no external network route. |
| `python:S5332` | `test/interoperability/pi-ard/campaign.py` | 216 | The reserved hostname is a refusal input. The campaign asserts that the tool rejects the non-HTTPS URL in its isolated fixture. |
| `python:S5332` | `test/interoperability/spire/source_peer.py` | 105 | The HTTP server's listening socket is wrapped in a server-side TLS context before it serves requests. |
| `python:S5332` | `test/mcp-scanner/campaign.py` | 433, 654 | The API origin is built from the validated loopback relay record and checked again during qualification. The relay targets the invocation's internal fixture network. |
| `python:S5332` | `test/minikube/fixtures/argocd/git_server.py` | 61 | The Git fixture wraps its listener in server-side TLS before accepting connections. |
| `python:S5332` | `test/performance/runner.py` | 54 | The helper constructs an origin only after validating the fixture's loopback address and port. |
| `python:S5332` | `test/search-relevance/runner.py` | 187 (columns 14 and 16) | Both findings flag the same owned inference origin. It comes from an inspected Docker internal network. The request client restricts traffic to owned origins and disables proxies and redirects. |
| `python:S5332` | `test/security/calibration.py` | 34 | The loopback server returns only synthetic scanner calibration responses inside the isolated test. |

## Assertions at qualification boundaries

Rule `python:S5779` flags assertions inside try blocks whose handlers catch assertion failures. Each occurrence below converts assertion failure into an explicit failed outcome or retries a provisional observation within a deadline. Successful results still require valid evidence.

| File | Lines | Reason for False positive |
| --- | --- | --- |
| `test/functional/ard_checker.py` | 68, 69, 71, 72, 73, 74, 76, 77, 78, 79, 80, 81, 82, 85, 86, 87, 88, 89 | The evidence predicate returns false on assertion failure. Its caller requires a true result before writing the successful conformance record. |
| `test/interoperability/adk_tools.py` | 132, 133, 135, 137 | The installation guard raises a RuntimeError with the original assertion as its cause. The qualification cannot use stale tools. |
| `test/interoperability/agentfield_runner.py` | 110, 124, 127, 130, 132, 133, 134, 183, 184 | The supervisor records the failure for the active phase, runs cleanup, and raises if the resulting qualification report is unsuccessful. |
| `test/interoperability/agentfield_tools.py` | 36, 37, 39, 41, 42 | The installation guard converts failed checks into a chained RuntimeError before returning any tool selection. |
| `test/interoperability/agentfinder_runner.py` | 282 | Owned resource residue adds a cleanup error. The supervisor requires cleanup to complete before the qualification can pass. |
| `test/interoperability/agentfinder_runner.py` | 368, 388, 392, 394, 399, 411, 414, 422, 440, 458, 461 | An assertion failure records a failed phase. The supervisor runs cleanup and raises unless every required phase and cleanup passed. |
| `test/interoperability/agentic_registry_runner.py` | 131, 146, 148, 150, 153, 175, 183 | The runner records failed qualification, completes teardown, and returns false. The entry point exits unsuccessfully. |
| `test/interoperability/agntcy_fresh.py` | 221, 243, 247 | The child marks the affected case and run as failed, writes evidence during cleanup, and returns exit code 1. |
| `test/interoperability/ans/lifecycle.py` | 341, 342, 343 | Evidence starts in a failed state. The assertions must pass before the report can record success. The handler preserves failure and the phase exits nonzero. |
| `test/interoperability/ard_registry_campaign.py` | 106, 108, 109, 111, 114, 167, 168 | An observation that fails its assertion returns no result. The bounded waiter requires the exact native state or the expected TLS refusal and raises on timeout. |
| `test/interoperability/ard_registry_runner.py` | 111, 123, 132, 136, 137, 138, 139, 140, 142, 196, 200, 201 | The supervisor records the failed phase, tears down the owned project, and raises unless every required phase and cleanup passed. |
| `test/interoperability/contextforge_tools.py` | 110, 111, 112, 113, 114 | The installation guard raises a chained RuntimeError when the validated tool installation is stale or incomplete. |
| `test/interoperability/mcp_catalog_tools.py` | 103, 104, 105, 106, 107 | The installation guard raises a chained RuntimeError when the independent client fails its pin or inventory checks. |
| `test/interoperability/peer_runner.py` | 181, 215, 217, 218, 219, 220, 256, 280, 281, 287 | The qualification handler records failure before cleanup. The process returns nonzero for failed qualification or cleanup. |
| `test/interoperability/peer_runner.py` | 319 | The final source-identity assertion turns changed inputs into invalid evidence and a nonzero exit. |
| `test/interoperability/pi-ard/campaign.py` | 188 | The assertion checks startup readiness. The loop exits only after HTTP 200 and fails if readiness never arrives before the deadline. |
| `test/interoperability/publication_replay_runner.py` | 139, 148, 149, 150, 152, 163, 171, 177 | The provider runner records a failed outcome and preserves partial progress during cleanup. The entry point exits nonzero unless every selected provider and its cleanup passed. |

## Deliberate string ordering

Rules `javascript:S2871` and `typescript:S2871` flag implicit array comparators. These occurrences sort strings for exact comparison or deterministic processing. JavaScript's default string order supplies the required code-unit ordering. Where findings share a line, columns are one-based. [ECMAScript array sorting](https://tc39.es/ecma262/multipage/indexed-collections.html#sec-array.prototype.sort).

| Rule | File | Lines | Reason for False positive |
| --- | --- | --- | --- |
| `javascript:S2871` | `catalog-ui/scripts/authoring-archive.mjs` | 48, 58 | Both sides sort exact archive path strings before comparing the selected document inventory. |
| `javascript:S2871` | `catalog-ui/scripts/authorization-journey.mjs` | 826 | The assertion compares the exact string assignment IDs independent of response order. |
| `javascript:S2871` | `catalog-ui/scripts/authorization-qualification-journey.mjs` | 286 | The assertion compares observed and expected string IDs after verifying there are no duplicates. |
| `javascript:S2871` | `catalog-ui/scripts/packaged-journeys.mjs` | 1617, 3083, 3890 | The expected values are exact string IDs for revisions, sources, and saved items. |
| `javascript:S2871` | `catalog-ui/scripts/packaged-journeys.mjs` | 4034, 4035, 4071, 4072 | The comparison normalizes string request URLs to verify exact request membership regardless of arrival order. |
| `javascript:S2871` | `catalog-ui/scripts/peer-journeys.mjs` | 128, 410 | The assertions normalize exact canonical identifier strings gathered over pages to compare against the expected inventories. |
| `javascript:S2871` | `catalog-ui/scripts/performance-files.mjs` | 24 | Git paths are strings. The source fingerprint hashes them in deterministic code-unit order. |
| `javascript:S2871` | `catalog-ui/scripts/performance.mjs` | 125 | The asset report orders manifest object keys, which are strings. |
| `javascript:S2871` | `catalog-ui/scripts/ratings-oidc-journey.mjs` | 484 | The fixture derives the expected order from string IDs of items with the same label. |
| `javascript:S2871` | `documentation/scripts/bundle.mjs` | 28 (columns 38 and 71) | The manifest orders string script and style hashes deterministically. |
| `javascript:S2871` | `documentation/scripts/bundle.mjs` | 60 (columns 157 and 190) | The manifest orders string script and style paths deterministically. |
| `javascript:S2871` | `documentation/scripts/delivery.fixture.mjs` | 55 (columns 47 and 64) | Both sides normalize filename strings before comparing directory contents. |
| `javascript:S2871` | `extensions/vscode/tooling/build.mjs` | 108 | The notice builder processes package name strings in deterministic order. |
| `javascript:S2871` | `test/sdk/typescript/consumer.mjs` | 42, 91, 97, 109 | These inventories sort package names, lockfile keys, and archive paths as strings. |
| `javascript:S2871` | `test/sdk/typescript/contract.mjs` | 73, 74, 78, 81, 90, 91, 102, 103 | The contract checker converts generated member names into strings, then compares inventories of OpenAPI keys. Status codes here are also string keys. |
| `javascript:S2871` | `test/sdk/typescript/contract.mjs` | 97 (columns 36 and 72) | Both arrays contain exact string OpenAPI path keys. |
| `typescript:S2871` | `catalog-ui/src/api/reference.ts` | 177 | Undeclared tag strings receive deterministic order after the explicitly declared tags. |
| `typescript:S2871` | `catalog-ui/src/views/APIReference.tsx` | 154 | The definition selector sorts OpenAPI component keys, which are strings. |
| `typescript:S2871` | `catalog-ui/src/views/RevisionComparison.tsx` | 191, 198 | Object keys are ordered deterministically for canonical revision value and member comparisons. |
| `typescript:S2871` | `catalog-ui/src/views/declaration-changes.ts` | 53, 118 | The comparison orders normalized string membership values and exact Skill identifier keys. |
| `typescript:S2871` | `catalog-ui/src/views/webhook-events.ts` | 101 | The selector set contains canonical event names as strings. Sorting produces a deterministic selection. |
| `typescript:S2871` | `extensions/vscode/src/install.ts` | 194 | The receipt scanner sorts filename strings returned by readdir. |
| `typescript:S2871` | `extensions/vscode/src/mcp-references.ts` | 14 | Sorted object-key strings are compared with the literal expected field inventory. |
| `typescript:S2871` | `extensions/vscode/src/package-credentials.ts` | 77 | The credential inventory fingerprint sorts string keys before serializing them. |
| `typescript:S2871` | `extensions/vscode/src/packages.ts` | 233 | The package diff orders the union of string paths from two inventories. |
| `typescript:S2871` | `extensions/vscode/src/plugins-host.ts` | 566 | The host returns installation path strings in deterministic order. |

## Cleanup callback and iteration scope

| Rule | File | Lines | Reason for False positive |
| --- | --- | --- | --- |
| `javascript:S7727` | `catalog-ui/scripts/draft-transfer-journeys.mjs` | 468 | The stopProcess helper takes one argument. It uses only the supplied child record. The index and array from map cannot affect cleanup. |
| `python:S8510` | `scripts/update_modules.py` | 237 (columns 17 and 23) | The downgrade scan runs in the preceding loop's else block, after that loop has finished. The function returns after the scan, so neither name is reused by an active outer iteration. |

## Medium Reliability findings

The keyboard focus findings below are on scroll regions. Sequential focus gives keyboard users access to content that can overflow, including regions without interactive descendants. [W3C scrollable-content rule](https://www.w3.org/WAI/standards-guidelines/act/rules/0ssw9k/).

| Rule | File | Lines | Reason for False positive |
| --- | --- | --- | --- |
| `typescript:S6845` | `catalog-ui/src/views/APIReference.tsx` | 818 | The named definition index has an independent vertical scroll area. Its tab stop lets users scroll the index without first moving to a child control. |
| `typescript:S6845` | `catalog-ui/src/views/Catalog.tsx` | 1629 | The named results-table region supports horizontal keyboard scrolling when columns overflow. |
| `typescript:S6845` | `catalog-ui/src/views/CodeBlock.tsx` | 61 | The named code region has a maximum height and scrollable overflow. Keyboard users can focus and scroll it with line wrapping enabled or disabled. |
| `typescript:S6845` | `catalog-ui/src/views/DocumentChanges.tsx` | 114 | Before and after excerpts have independent, height-limited scroll areas with distinct labels. Their tab stops let keyboard users scroll the excerpts. |
| `typescript:S6845` | `catalog-ui/src/views/ScrollableTable.tsx` | 43 | The component measures horizontal overflow and adds a tab stop only when the table needs scrolling. |
| `typescript:S6845` | `catalog-ui/src/views/Settings.tsx` | 268 | The current-settings table occupies a named horizontal scroll region. The browser test verifies arrow-key scrolling on a narrow viewport. |
| `javascript:S3403` | `test/vscode/webview.cjs` | 53, 65, 67, 252, 256, 265 | The default boolean selects the ordinary webview mode. Other callers pass the observer, guide, and browser string modes. Strict comparisons distinguish those modes from the boolean workbench mode. |
| `typescript:S8786` | `catalog-ui/src/api/retry-after.ts` | 61 | The parser rejects headers longer than 128 characters before trimming. Backtracking in the trim expression is limited to that small header input. |
| `typescript:S8786` | `catalog-ui/src/views/resource-identity.ts` | 84, 86 | The preceding normalization converts each contiguous run of non-alphanumeric characters to a single hyphen. The trim expressions can encounter only isolated hyphens, including after slicing. |
| `typescript:S8786` | `extensions/vscode/src/archive.ts` | 166 | Every caller supplies an 8- or 12-byte TAR numeric field. The expression cannot operate on a growing archive entry or header buffer. |
| `typescript:S8786` | `extensions/vscode/src/browse.ts` | 804 | The caller supplies a Fetch Headers value, which excludes the line terminators that could force the trailing capture to backtrack. The equals sign also separates the two whitespace matches. |
| `python:S8786` | `test/sdk/rust/generation.py` | 277 | The body consumes only non-backticks. If there is no later closing run, the first run either has a single backtick or can supply a closing backtick itself after one retreat of the opening quantifier. There is no repeated partition of the body. |
| `kubernetes:S6897` | `test/interoperability/spire/kubernetes.yaml` | 131, 134 | The YAML merge inherits the reader's resource requests. Both rendered containers request 8 MiB of ephemeral storage. |
| `kubernetes:S6873` | `test/interoperability/spire/kubernetes.yaml` | 131, 134 | The YAML merge inherits the reader's resource requests. Both rendered containers request 16 MiB of memory. |
| `kubernetes:S6892` | `test/interoperability/spire/kubernetes.yaml` | 131, 134 | The YAML merge inherits the reader's resource requests. Both rendered containers request 10 millicores of CPU. |
| `typescript:S6323` | `catalog-ui/src/views/federation-inputs.ts` | 32 | The empty branch implements the OpenAPI contract for clearing the selected ANS policy. |
| `typescript:S6323` | `catalog-ui/src/views/responses.ts` | 1009 | The empty branch accepts the contract's cleared policy name in source readbacks. |
| `typescript:S6323` | `catalog-ui/src/views/responses.ts` | 1708 | The response contract allows an empty policy digest when there is no digest to report. |
| `javascript:S8784` | `extensions/vscode/test/transport.unit.test.mjs` | 68, 73 | The module checks that its network and file stubs loaded before registering any test. A failed assertion fails the test file and prevents the suite from running against the real boundaries. |
| `typescript:S7773` | `documentation/src/components/deployment-sizing.ts` | 11 | The global NaN and Number.NaN represent the same ECMAScript value. The function returns it as the invalid-input sentinel. |
| `typescript:S7773` | `extensions/vscode/src/archive.ts` | 168 | Number.parseInt and the unshadowed global parseInt are the same built-in. The TAR reader also supplies the radix explicitly. |
| `python:S1244` | `test/functional/backup_ratings.py` | 105 | The fixture requires an average of seven points across two equally weighted ratings. The expected 3.5 is exactly representable and the test checks exact JSON readback. |
| `python:S4143` | `test/interoperability/mcp_stdio.py` | 161 | The report changes from fixture setup to independent-client execution only after setup returns. If setup raises, the saved report still identifies the failing setup phase. |
| `python:S5850` | `test/demo/qualify_catalog.py` | 23 | The lookahead intentionally stops at either the next line that starts a top-level sample or the end of the document. The two alternatives have distinct anchor requirements. |
| `typescript:S5850` | `catalog-ui/src/views/SkillHandoff.tsx` | 131 | A slash is forbidden at the start of the directory, while a colon, backslash, or control character is forbidden anywhere. Interior forward slashes separate valid relative path segments. |

## Low Reliability findings

These decisions cover intentional JSX rendering and keyboard behavior, exact string and byte operations, and async and import contracts at integration boundaries. A local Chromium fixture confirmed that the five flagged checkbox labels without explicit layout classes have visible separation, expose the label as the checkbox's accessible name, and respond to Space.

The OpenAPI download anchor remains open for review. While a new download URL is being prepared, the anchor retains its `download` attribute without an `href`. Six findings also remain open where the source matches a constructor, fixed-string replacement, or dictionary-construction convention. [HTML anchor and download requirements](https://html.spec.whatwg.org/multipage/text-level-semantics.html#the-a-element).

| Rule | File | Lines | Reason for False positive |
| --- | --- | --- | --- |
| `typescript:S6772` | `catalog-ui/src/shell/App.tsx` | 515 | The environment dot and caption are flex items separated by the environment label's CSS gap. |
| `typescript:S6772` | `catalog-ui/src/shell/QuickNavigation.tsx` | 92 | The label and search input use block layout, which separates the caption from the control. |
| `typescript:S6772` | `catalog-ui/src/shell/SignInChoices.tsx` | 49 | The label's grid layout puts the caption and search input on separate rows with a gap. |
| `typescript:S6772` | `catalog-ui/src/views/ActivityOverview.tsx` | 251 | The activity toolbar label's flex gap separates the checkbox from its caption. |
| `typescript:S6772` | `catalog-ui/src/views/Authorization.tsx` | 378 | The event-choice flex gap separates the checkbox from its caption. |
| `typescript:S6772` | `catalog-ui/src/views/Authorization.tsx` | 470 | The native checkbox margin separates the input from the acknowledgement in the enclosing label. The caption supplies the control's accessible name. |
| `typescript:S6772` | `catalog-ui/src/views/Catalog.tsx` | 264 | The comparison-choice flex gap separates the checkbox from its caption. |
| `typescript:S6772` | `catalog-ui/src/views/Catalog.tsx` | 777 | The period belongs directly after the link text. |
| `typescript:S6772` | `catalog-ui/src/views/Catalog.tsx` | 971, 985 | Each native checkbox margin separates the control from its enclosing consent label's caption, which supplies the accessible name. |
| `typescript:S6772` | `catalog-ui/src/views/Handoff.tsx` | 214 | The period belongs directly after the guide link text. |
| `typescript:S6772` | `catalog-ui/src/views/LifecycleOverview.tsx` | 369, 498 | The period and semicolon respectively belong directly after the link text. |
| `typescript:S6772` | `catalog-ui/src/views/Listings.tsx` | 707 | The period belongs directly after the link text. |
| `typescript:S6772` | `catalog-ui/src/views/NamespaceFilter.tsx` | 67 | The filter-field grid puts the namespace caption and selector on separate rows with a gap. |
| `typescript:S6772` | `catalog-ui/src/views/Observations.tsx` | 612 | The comma belongs directly after the link text. |
| `typescript:S6772` | `catalog-ui/src/views/OperationsOverview.tsx` | 333 | The period belongs directly after the emphasized text. |
| `typescript:S6772` | `catalog-ui/src/views/Personal.tsx` | 176 | The period belongs directly after the link text. |
| `typescript:S6772` | `catalog-ui/src/views/PersonalCriteriaEditor.tsx` | 120, 208 | Each native checkbox margin separates the control from its enclosing criteria label's caption, which supplies the accessible name. |
| `typescript:S6772` | `catalog-ui/src/views/PublicDiscovery.tsx` | 121, 132 | The public search form labels use grid rows with a gap between the caption and each control. |
| `typescript:S6772` | `catalog-ui/src/views/Ratings.tsx` | 648 | The rating-consent flex gap separates the checkbox from its caption. |
| `typescript:S6772` | `catalog-ui/src/views/Ratings.tsx` | 1407 | The period belongs directly after the status text. |
| `typescript:S6772` | `catalog-ui/src/views/ReviewOverview.tsx` | 204, 208 | Each legend swatch and its caption are separated by the legend item's flex gap. |
| `typescript:S6772` | `catalog-ui/src/views/Reviews.tsx` | 1692 | The semicolon belongs directly after the link text. |
| `typescript:S6772` | `catalog-ui/src/views/SearchFilters.tsx` | 476, 513, 635 | The filter-field grids put captions and controls on separate rows with a gap. |
| `typescript:S6772` | `catalog-ui/src/views/SearchFilters.tsx` | 682 | The filter-option flex gap separates the checkbox from its caption. |
| `typescript:S6772` | `catalog-ui/src/views/Webhooks.tsx` | 1014 | The event-choice flex gap separates the checkbox from its confirmation caption. |
| `typescript:S6847` | `catalog-ui/src/shell/App.tsx` | 526, 605 | The native summary supports keyboard activation. Its enclosing details listens for Escape from focused descendants and restores focus to that summary. |
| `typescript:S6847` | `catalog-ui/src/shell/App.tsx` | 762 | The workspace menu button supplies keyboard activation. The sidebar delegates Escape from the button and navigation links and restores focus to the toggle. |
| `typescript:S6847` | `catalog-ui/src/views/DocumentChanges.tsx` | 73 | The labelled region receives programmatic focus from the previous and next change buttons, which are keyboard operable. The advertised shortcuts supplement those buttons while the region has focus. |
| `typescript:S6747` | `catalog-ui/src/views/workspace.tsx` | 410 | The native HTML dialog defines the lowercase closedby attribute and both values used here. The cancellation handler independently enforces the busy and uncertain states. |
| `typescript:S7758` | `catalog-ui/src/views/ArtifactDownload.tsx` | 42 | Each SHA-256 digest byte is mapped to one code unit for btoa, which consumes a byte string. |
| `typescript:S7758` | `catalog-ui/src/views/Artwork.tsx` | 248 | Each SHA-256 digest byte is mapped to one code unit for btoa, which consumes a byte string. |
| `typescript:S7758` | `catalog-ui/src/views/CopyReference.tsx` | 22 (columns 22 and 50) | The predicate only tests the ASCII boundary through space and DEL. An astral character's leading surrogate and its code point both exceed those bounds. |
| `typescript:S7758` | `catalog-ui/src/views/DraftDownload.tsx` | 161 | Each SHA-256 digest byte is mapped to one code unit for btoa, which consumes a byte string. |
| `typescript:S7758` | `catalog-ui/src/views/json-input.ts` | 64 | The scanner walks validated JSON by UTF-16 offsets. The loop tests only ASCII whitespace in that input and stops at the end of the string. |
| `typescript:S7758` | `catalog-ui/src/views/native-capabilities.ts` | 83 | The regular expression matches only fixed BMP characters. Each match is escaped as exactly one JSON Unicode code unit. |
| `typescript:S7758` | `catalog-ui/src/views/representations.tsx` | 299 | Each Uint8Array chunk is converted to the byte string expected by btoa. |
| `typescript:S7758` | `catalog-ui/src/views/review-overview-values.ts` | 121 | The constant creates a single NUL code unit for the exact delimiter check. |
| `typescript:S7758` | `catalog-ui/src/views/skill-markdown.ts` | 23 | The regular expression matches only BMP control and separator characters. Each match is escaped as one JSON Unicode code unit. |
| `typescript:S7758` | `catalog-ui/src/views/trust-result.ts` | 164 | The input to the mapping is atob's byte string. Each code unit supplies one byte for the evidence digest. |
| `typescript:S7758` | `examples/typescript-ard-list/index.mts` | 144 | The regular expression matches only BMP control and separator characters. Each substitution emits one JSON Unicode escape in the terminal output. |
| `typescript:S7758` | `extensions/vscode/src/acquire.ts` | 57 (columns 32 and 56) | The predicate tests only the ASCII boundary through space and DEL. A leading surrogate and its astral code point both exceed those bounds. |
| `typescript:S7758` | `extensions/vscode/src/browse.ts` | 218 (columns 30 and 54) | The predicate tests only the ASCII boundary through space and DEL. A leading surrogate and its astral code point both exceed those bounds. |
| `typescript:S7758` | `extensions/vscode/src/config.ts` | 91 (columns 30 and 54) | The predicate tests only the ASCII boundary through space and DEL. A leading surrogate and its astral code point both exceed those bounds. |
| `typescript:S7758` | `extensions/vscode/src/oidc.ts` | 43 | The predicate admits only characters at or below U+007E. A leading surrogate and its astral code point both exceed the limit. |
| `typescript:S7758` | `extensions/vscode/src/views.ts` | 136 | The Unicode Cc category contains only C0 and C1 control characters. Each match fits in a single code unit for the tree label escape. |
| `typescript:S7758` | `sdk/typescript/src/index.ts` | 107 | The predicate checks a fixed ASCII boundary. A leading surrogate and its astral code point both exceed the bound. |
| `javascript:S7758` | `catalog-ui/scripts/monitoring-query.mjs` | 18 (columns 19 and 51) | The predicate checks only ASCII controls and DEL. A leading surrogate and its astral code point both exceed those bounds. |
| `javascript:S7758` | `catalog-ui/scripts/performance.mjs` | 46 | The predicate checks a fixed ASCII boundary. A leading surrogate and its astral code point both exceed the bound. |
| `javascript:S6859` | `test/interoperability/pi-ard/campaign.mjs` | 18, 19, 21 | These are fixtures and dependencies addressed through the harness's stable, read-only /pi mounts inside the sandbox. |
| `javascript:S6859` | `test/interoperability/pi-ard/host-session.mjs` | 6, 14 | These imports select the pinned Pi host dependency from the sandbox's read-only dependency mount at /pi/node_modules. |
| `javascript:S6859` | `test/interoperability/pi-ard/session.mjs` | 35, 37, 46 | The fixture resolves the pinned Pi dependency and the extension through paths supplied by the sandbox's read-only /pi mounts. |
| `javascript:S6859` | `test/sdk/typescript/browser.functional.mjs` | 65, 228, 273, 428 | /sdk.js is a same-origin browser URL served by the test's route fixture. It resolves from the origin root regardless of the consumer page's path. |
| `python:S7503` | `examples/langgraph/ard_agent.py` | 216 | The scripted model implements the async ainvoke entry point expected by the graph. It computes the fixture reply in memory. |
| `python:S7503` | `sdk/python/src/catalog_sdk/transport.py` | 87 | Generated async clients await Response.read. The managed transport buffers the bytes before constructing the response, so reading the cached bytes requires no further I/O. |
| `python:S7503` | `test/interoperability/a2a_fixture.py` | 40 | The Starlette route is intentionally a coroutine on the ASGI event loop and returns its in-memory observations immediately. A sync route would dispatch to a thread. |
| `python:S7503` | `test/interoperability/contextforge/client.py` | 109 | The HTTPX AsyncClient awaits its response hooks. The fixture hook records the response synchronously within that required coroutine contract. |
| `python:S7503` | `test/langgraph/functional.py` | 27 | The scripted model implements the graph's async ainvoke entry point and derives its reply from the messages in memory. |
| `python:S7503` | `test/search-relevance/benchmark/agent_benchmark.py` | 188 | The scripted model implements the benchmark graph's async ainvoke entry point with deterministic replies from the supplied messages. |
| `typescript:S7781` | `catalog-ui/src/views/Listings.tsx` | 68 | The quantified whitespace class collapses runs of different whitespace characters. A fixed-string replacement cannot express that normalization, and the rule documents an exception for such patterns. |

## Blocker Maintainability findings

| Rule | File | Lines | Reason for False positive |
| --- | --- | --- | --- |
| `javascript:S2699` | `extensions/vscode/test/session.unit.test.mjs` | 712 | After each sign-in and notification drain, the test verifies the session and invokes its captured guard. That guard asserts that the epoch and connection binding still match. If either changes during verification, the guard throws and fails the test. |

## High Maintainability findings

Eleven findings remain open. Six empty methods lack the explanatory comments required by the rule. Four broad exception handlers translate process exit exceptions into the harness's own failure outcome. The Minikube peer override requires a host argument that its parent method allows callers to omit.

| Rule | File | Lines | Reason for False positive |
| --- | --- | --- | --- |
| `javascript:S4123` | `catalog-ui/scripts/packaged-test.mjs` | 4229 | Both assignments to lastPage come from Playwright BrowserContext.newPage. Page.screenshot returns a Promise for the image buffer, and the await lets the diagnostics handler catch screenshot failures. |
| `javascript:S4123` | `catalog-ui/scripts/packaged-test.mjs` | 4245 (columns 93 and 175) | Each Playwright Locator.count call returns a Promise for the number of matches. The await resolves that count before interpolation. |
| `typescript:S1994` | `catalog-ui/src/views/PluginAuthoring.tsx` | 736 | The increment clause advances the numeric counter n. The body derives the next candidate name from that counter, so each collision advances the stop condition to a different key. The authoring test verifies that an occupied server name leads to server-2. |

## Medium Maintainability findings

This review covers 226 confirmed false positives. The ARIA decisions distinguish advisory status messages from calculation or user-action results. They also cover control clusters and composite content where the suggested native element would change the semantics or content model. [HTML output element](https://html.spec.whatwg.org/multipage/form-elements.html#the-output-element) and [WAI-ARIA status role](https://www.w3.org/TR/wai-aria-1.2/#status).

The 173 open findings include applicable style and refactoring rules, valid native element substitutions, editable or reorderable lists with positional keys, and Helm resources whose defaults omit ephemeral-storage requests and limits.

| Rule | File | Lines | Reason for False positive |
| --- | --- | --- | --- |
| `typescript:S6477` | `catalog-ui/src/shell/Icon.tsx` | 158 | The JSX is the value in an Object.fromEntries tuple. Consumers select an individual named icon from the object. |
| `typescript:S6477` | `catalog-ui/src/views/Access.tsx` | 165, 166, 299, 300 | This element is a single value in a Facts row tuple. Facts renders it in a definition description within a Fragment keyed by the row label. |
| `typescript:S6477` | `catalog-ui/src/views/ActiveSnapshot.tsx` | 25, 38 | This element is a single value in a Facts row tuple. Facts renders it in a definition description within a Fragment keyed by the row label. |
| `typescript:S6477` | `catalog-ui/src/views/Catalog.tsx` | 2179, 2325, 2332 | This element is a single value in a Facts row tuple. Facts renders it in a definition description within a Fragment keyed by the row label. |
| `typescript:S6477` | `catalog-ui/src/views/Federation.tsx` | 337, 352, 356, 368, 577, 1107, 1455, 1742 | This element is a single value in a Facts row tuple. Facts renders it in a definition description within a Fragment keyed by the row label. |
| `typescript:S6477` | `catalog-ui/src/views/FederationSearch.tsx` | 368, 531, 538, 542, 548 | This element is a single value in a Facts row tuple. Facts renders it in a definition description within a Fragment keyed by the row label. |
| `typescript:S6477` | `catalog-ui/src/views/IndexedRecord.tsx` | 98, 167 | This element is a single value in a Facts row tuple. Facts renders it in a definition description within a Fragment keyed by the row label. |
| `typescript:S6477` | `catalog-ui/src/views/Jobs.tsx` | 510, 511, 530, 531, 532, 535, 549 | This element is a single value in a Facts row tuple. Facts renders it in a definition description within a Fragment keyed by the row label. |
| `typescript:S6477` | `catalog-ui/src/views/Listings.tsx` | 1153, 1156 | This element is a single value in a Facts row tuple. Facts renders it in a definition description within a Fragment keyed by the row label. |
| `typescript:S6477` | `catalog-ui/src/views/Namespaces.tsx` | 282, 287 | This element is a single value in a Facts row tuple. Facts renders it in a definition description within a Fragment keyed by the row label. |
| `typescript:S6477` | `catalog-ui/src/views/Observations.tsx` | 267, 270, 277, 795, 803, 809, 815, 824 | This element is a single value in a Facts row tuple. Facts renders it in a definition description within a Fragment keyed by the row label. |
| `typescript:S6477` | `catalog-ui/src/views/Publication.tsx` | 114 | This element is a single value in a Facts row tuple. Facts renders it in a definition description within a Fragment keyed by the row label. |
| `typescript:S6477` | `catalog-ui/src/views/Publishers.tsx` | 410 | This element is a single value in a Facts row tuple. Facts renders it in a definition description within a Fragment keyed by the row label. |
| `typescript:S6477` | `catalog-ui/src/views/Ratings.tsx` | 1190 | This element is a single value in a Facts row tuple. Facts renders it in a definition description within a Fragment keyed by the row label. |
| `typescript:S6477` | `catalog-ui/src/views/ResultComparison.tsx` | 78 | This element is a single value in a Facts row tuple. Facts renders it in a definition description within a Fragment keyed by the row label. |
| `typescript:S6477` | `catalog-ui/src/views/Reviews.tsx` | 1332, 1371, 1377 | This element is a single value in a Facts row tuple. Facts renders it in a definition description within a Fragment keyed by the row label. |
| `typescript:S6477` | `catalog-ui/src/views/SemanticAdmin.tsx` | 190, 191, 195 | This element is a single value in a Facts row tuple. Facts renders it in a definition description within a Fragment keyed by the row label. |
| `typescript:S6477` | `catalog-ui/src/views/Service.tsx` | 176, 198, 355, 395, 523, 541 | This element is a single value in a Facts row tuple. Facts renders it in a definition description within a Fragment keyed by the row label. |
| `typescript:S6477` | `catalog-ui/src/views/SnapshotComparison.tsx` | 205, 206 | This element is a single value in a Facts row tuple. Facts renders it in a definition description within a Fragment keyed by the row label. |
| `typescript:S6477` | `catalog-ui/src/views/SourceSnapshotComparison.tsx` | 240, 258, 263 | This element is a single value in a Facts row tuple. Facts renders it in a definition description within a Fragment keyed by the row label. |
| `typescript:S6477` | `catalog-ui/src/views/SourceSnapshots.tsx` | 93, 219 | This element is a single value in a Facts row tuple. Facts renders it in a definition description within a Fragment keyed by the row label. |
| `typescript:S6477` | `catalog-ui/src/views/SourceTrust.tsx` | 388 | This element is a single value in a Facts row tuple. Facts renders it in a definition description within a Fragment keyed by the row label. |
| `typescript:S6477` | `catalog-ui/src/views/TrustAssessment.tsx` | 333, 343, 360, 363 | This element is a single value in a Facts row tuple. Facts renders it in a definition description within a Fragment keyed by the row label. |
| `typescript:S6477` | `catalog-ui/src/views/UpstreamChanges.tsx` | 264, 265 | This element is a single value in a Facts row tuple. Facts renders it in a definition description within a Fragment keyed by the row label. |
| `typescript:S6477` | `catalog-ui/src/views/ValidationFindings.tsx` | 35, 36, 37 | This element is a single value in a Facts row tuple. Facts renders it in a definition description within a Fragment keyed by the row label. |
| `typescript:S6477` | `catalog-ui/src/views/Webhooks.tsx` | 502, 534, 540, 543, 1612, 1623, 1656, 1663, 1713, 1728 | This element is a single value in a Facts row tuple. Facts renders it in a definition description within a Fragment keyed by the row label. |
| `typescript:S6819` | `catalog-ui/src/shell/App.tsx` | 673, 678, 722, 753, 865, 881, 897, 947, 960, 1006, 1019, 1032, 1044, 1055, 1066, 1077, 1088 | The live region announces an in-progress operation. Its content is a waiting message, outside the result semantics of the HTML output element. |
| `typescript:S6819` | `catalog-ui/src/shell/App.tsx` | 792 | The labelled group is a navigation subsection made of links. The native alternatives do not represent a navigation link cluster. |
| `typescript:S6819` | `catalog-ui/src/shell/App.tsx` | 852 | This live notice warns that the session will expire soon and that it will clear unsaved input. This is advisory state, outside the result semantics of the HTML output element. |
| `typescript:S6819` | `catalog-ui/src/shell/Bootstrap.tsx` | 48, 69 | The live region announces an in-progress operation. Its content is a waiting message, outside the result semantics of the HTML output element. |
| `typescript:S6819` | `catalog-ui/src/views/APIReference.tsx` | 513 | The labelled group clusters buttons that switch reference views. The rule documents view-mode button groups as an exception. |
| `typescript:S6819` | `catalog-ui/src/views/APIReference.tsx` | 901 | The labelled group clusters definition navigation buttons. The buttons operate the index rather than collecting a form value. |
| `typescript:S6819` | `catalog-ui/src/views/Access.tsx` | 323 | The live region announces an in-progress operation. Its content is a waiting message, outside the result semantics of the HTML output element. |
| `typescript:S6819` | `catalog-ui/src/views/ActivityOverview.tsx` | 254 | The live region announces an in-progress operation. Its content is a waiting message, outside the result semantics of the HTML output element. |
| `typescript:S6819` | `catalog-ui/src/views/ActivityOverview.tsx` | 258 | The live notice reports that background refresh paused on document visibility change. This is advisory state, outside the result semantics of the HTML output element. |
| `typescript:S6819` | `catalog-ui/src/views/ActivityOverview.tsx` | 272 | The paragraph has a live status role only when the data is stale. An output element would provide a status role even while the timestamp is current. |
| `typescript:S6819` | `catalog-ui/src/views/Artwork.tsx` | 421 | The labelled group clusters previous and next artwork controls and the current position. This is a composite viewer control cluster. |
| `typescript:S6819` | `catalog-ui/src/views/Audit.tsx` | 419 | The live paragraph explains that unapplied edits have no effect on existing results or prepared exports. This is advisory state, outside the result semantics of the HTML output element. |
| `typescript:S6819` | `catalog-ui/src/views/Audit.tsx` | 496 | The live notice announces an access transition and explains how to continue with the retained export draft. This is advisory state, outside the result semantics of the HTML output element. |
| `typescript:S6819` | `catalog-ui/src/views/AuthoringWorkspace.tsx` | 719, 756 | The live region announces an in-progress operation. Its content is a waiting message, outside the result semantics of the HTML output element. |
| `typescript:S6819` | `catalog-ui/src/views/Authorization.tsx` | 1747 | The live paragraph describes unapplied filter edits before any new inventory result exists. This is advisory state, outside the result semantics of the HTML output element. |
| `typescript:S6819` | `catalog-ui/src/views/Catalog.tsx` | 718, 755, 1808, 2063 | The live region announces an in-progress operation. Its content is a waiting message, outside the result semantics of the HTML output element. |
| `typescript:S6819` | `catalog-ui/src/views/Catalog.tsx` | 850 | This labelled group clusters pressed-state buttons that switch the current catalog kind view. The rule documents view-mode button groups as an exception. |
| `typescript:S6819` | `catalog-ui/src/views/Catalog.tsx` | 925 | The live paragraph explains that unapplied search text has no effect on the existing results. This is advisory state, outside the result semantics of the HTML output element. |
| `typescript:S6819` | `catalog-ui/src/views/Catalog.tsx` | 1037 | This labelled group contains removal actions for applied criteria, with a display caption for their current state. |
| `typescript:S6819` | `catalog-ui/src/views/Catalog.tsx` | 1244 | This labelled group uses individually named pressed-state buttons to switch result visibility views. |
| `typescript:S6819` | `catalog-ui/src/views/Catalog.tsx` | 1285 | This labelled group clusters view controls for the currently displayed results. |
| `typescript:S6819` | `catalog-ui/src/views/Catalog.tsx` | 1307 | The live paragraph warns that the displayed results are stale while the requested page is pending or unavailable. This is advisory state, outside the result semantics of the HTML output element. |
| `typescript:S6819` | `catalog-ui/src/views/CategoryChoices.tsx` | 85 | The live region announces an in-progress operation. Its content is a waiting message, outside the result semantics of the HTML output element. |
| `typescript:S6819` | `catalog-ui/src/views/CodeBlock.tsx` | 56 | The pre element preserves whitespace and defines a named keyboard-scrollable group. The suggested replacement elements do not carry the preformatted text semantics. |
| `typescript:S6819` | `catalog-ui/src/views/DocumentChanges.tsx` | 18 | This live advisory explains that the comparison exceeds the work limit and directs the reader to the original documents. This is advisory state, outside the result semantics of the HTML output element. |
| `typescript:S6819` | `catalog-ui/src/views/DocumentChanges.tsx` | 112 | The pre element preserves whitespace and defines a named keyboard-scrollable change excerpt. The suggested replacement elements do not carry the preformatted text semantics. |
| `typescript:S6819` | `catalog-ui/src/views/DraftDownload.tsx` | 195 | The live region announces an in-progress operation. Its content is a waiting message, outside the result semantics of the HTML output element. |
| `typescript:S6819` | `catalog-ui/src/views/DraftFileActions.tsx` | 201 | The live region announces an in-progress operation. Its content is a waiting message, outside the result semantics of the HTML output element. |
| `typescript:S6819` | `catalog-ui/src/views/Explore.tsx` | 719 | This labelled group clusters buttons that remove already applied criteria and includes their instructions. |
| `typescript:S6819` | `catalog-ui/src/views/Federation.tsx` | 1761 | A local timer makes the live notice announce preview expiry and how to obtain new evidence. This is advisory state, outside the result semantics of the HTML output element. |
| `typescript:S6819` | `catalog-ui/src/views/FederationSearch.tsx` | 184 | This notice explains that pending filter edits have not changed the existing results. This is advisory state, outside the result semantics of the HTML output element. |
| `typescript:S6819` | `catalog-ui/src/views/FederationSearch.tsx` | 346 | This notice explains that pending live-query edits have not changed the submitted query or visible results. This is advisory state, outside the result semantics of the HTML output element. |
| `typescript:S6819` | `catalog-ui/src/views/Feedback.tsx` | 779 | This labelled group clusters feedback status view buttons with independently named actions. It uses the rule's control-cluster exception. |
| `typescript:S6819` | `catalog-ui/src/views/Feedback.tsx` | 908 | The live notice warns that the existing feedback page is retained while the latest read is unresolved. This is advisory state, outside the result semantics of the HTML output element. |
| `typescript:S6819` | `catalog-ui/src/views/Handoff.tsx` | 170 | The live region announces an in-progress operation. Its content is a waiting message, outside the result semantics of the HTML output element. |
| `typescript:S6819` | `catalog-ui/src/views/Handoff.tsx` | 275 | The labelled group clusters individual links and copy actions for the declared delivery references. |
| `typescript:S6819` | `catalog-ui/src/views/Handoff.tsx` | 418 | The labelled group clusters separately named copy controls for exact identifier and version references. |
| `typescript:S6819` | `catalog-ui/src/views/ListingPrefill.tsx` | 130 | The live region announces an in-progress operation. Its content is a waiting message, outside the result semantics of the HTML output element. |
| `typescript:S6819` | `catalog-ui/src/views/LocalDocument.tsx` | 125 | The live region announces an in-progress operation. Its content is a waiting message, outside the result semantics of the HTML output element. |
| `typescript:S6819` | `catalog-ui/src/views/NamespaceFilter.tsx` | 111 | The live region announces an in-progress operation. Its content is a waiting message, outside the result semantics of the HTML output element. |
| `typescript:S6819` | `catalog-ui/src/views/Overview.tsx` | 163 | The live region announces an in-progress operation. Its content is a waiting message, outside the result semantics of the HTML output element. |
| `typescript:S6819` | `catalog-ui/src/views/Personal.tsx` | 482 | This notice explains that pending saved-item filter edits have not been applied. This is advisory state, outside the result semantics of the HTML output element. |
| `typescript:S6819` | `catalog-ui/src/views/PluginAuthoring.tsx` | 298 | The live region announces an in-progress operation. Its content is a waiting message, outside the result semantics of the HTML output element. |
| `typescript:S6819` | `catalog-ui/src/views/PublicDiscovery.tsx` | 194 | The live region announces an in-progress operation. Its content is a waiting message, outside the result semantics of the HTML output element. |
| `typescript:S6819` | `catalog-ui/src/views/Publication.tsx` | 247 | The live notice reports disabled host configuration and directs the reader to an enabled host. This is advisory state, outside the result semantics of the HTML output element. |
| `typescript:S6819` | `catalog-ui/src/views/RecordWorkflows.tsx` | 51 | The live region announces an in-progress operation. Its content is a waiting message, outside the result semantics of the HTML output element. |
| `typescript:S6819` | `catalog-ui/src/views/Resources.tsx` | 74 | The live region announces an in-progress operation. Its content is a waiting message, outside the result semantics of the HTML output element. |
| `typescript:S6819` | `catalog-ui/src/views/ReviewOverview.tsx` | 138 | The labelled group clusters the chart and daily table view buttons. The rule documents view-mode button groups as an exception. |
| `typescript:S6819` | `catalog-ui/src/views/SearchMode.tsx` | 25 | The live region contains disclosure details and block paragraphs. The HTML output element permits phrasing content only. |
| `typescript:S6819` | `catalog-ui/src/views/Settings.tsx` | 317 | This live notice surfaces policy drift from the draft's base revision without replacing the draft. This is advisory state, outside the result semantics of the HTML output element. |
| `typescript:S6819` | `catalog-ui/src/views/SettingsControls.tsx` | 150 | The live region announces an in-progress operation. Its content is a waiting message, outside the result semantics of the HTML output element. |
| `typescript:S6819` | `catalog-ui/src/views/SkillEditor.tsx` | 141 | The live region contains a separate paragraph and a recovery action. The HTML output element cannot contain the block paragraph. |
| `typescript:S6819` | `catalog-ui/src/views/VersionSource.tsx` | 268 | The live region announces an in-progress operation. Its content is a waiting message, outside the result semantics of the HTML output element. |
| `typescript:S6819` | `catalog-ui/src/views/Versions.tsx` | 115, 280, 472, 668 | The live region announces an in-progress operation. Its content is a waiting message, outside the result semantics of the HTML output element. |
| `typescript:S6819` | `catalog-ui/src/views/Versions.tsx` | 937 | The labelled group clusters independently named controls for copying immutable representation references. |
| `typescript:S6819` | `catalog-ui/src/views/Webhooks.tsx` | 1093 | The live region announces an in-progress operation. Its content is a waiting message, outside the result semantics of the HTML output element. |
| `typescript:S6819` | `catalog-ui/src/views/representations.tsx` | 464, 554, 619, 649 | The live region announces an in-progress operation. Its content is a waiting message, outside the result semantics of the HTML output element. |
| `typescript:S6819` | `catalog-ui/src/views/workspace.tsx` | 170 | The live region announces an in-progress operation. Its content is a waiting message, outside the result semantics of the HTML output element. |
| `typescript:S6819` | `catalog-ui/src/views/workspace.tsx` | 224 | The labelled group clusters cursor-navigation buttons. It uses the rule's named control-cluster exception. |
| `typescript:S6819` | `catalog-ui/src/views/workspace.tsx` | 436 | A local timer triggers the live advisory when the evidence expires. This is advisory state, outside the result semantics of the HTML output element. |
| `typescript:S6479` | `catalog-ui/src/views/CodeBlock.tsx` | 70 | The indices identify presentation slots in a tokenized string. The spans render text with a syntax class and have no independent state, focus or interaction. |
| `typescript:S6479` | `catalog-ui/src/views/ReviewOverview.tsx` | 189 | Each row is keyed by day. Each cell represents a fixed metric column in an explicit tuple, so its column position is the stable identity. |
| `typescript:S6478` | `catalog-ui/src/views/Audit.tsx` | 221 | The immediately invoked expression returns a link element or no content. Heading receives that result as a ReactNode and renders it directly. |
| `typescript:S6478` | `catalog-ui/src/views/Feedback.tsx` | 252 | The immediately invoked expression returns a link element or no content. Heading receives that result as a ReactNode and renders it directly. |
| `typescript:S6478` | `catalog-ui/src/views/Ratings.tsx` | 948 | The immediately invoked expression returns a link element or no content. Heading receives that result as a ReactNode and renders it directly. |
| `typescript:S2234` | `catalog-ui/src/views/table-sort.tsx` | 29 | The descending branch deliberately reverses the comparator operands. That reverses the sort direction and preserves a zero result for ties. |
| `javascript:S6627` | `extensions/vscode/tooling/build.mjs` | 1 | The import targets the public entry point selected by esbuild's pinned package manifest for its main. |
| `javascript:S6627` | `test/embeddings/browser.mjs` | 3 | The import targets the public entry point selected by Playwright Test's pinned package manifest for its root import export. |
| `javascript:S6627` | `test/interoperability/pi-ard/host-session.mjs` | 6 | The import targets the public entry point selected by Pi AI's pinned package manifest for its root import export. |
| `javascript:S6627` | `test/interoperability/pi-ard/host-session.mjs` | 7 | The import targets the public entry point selected by Pi Coding Agent's pinned package manifest for its root import export. |
| `javascript:S6627` | `test/monitoring/browser.mjs` | 2 | The import targets the public entry point selected by Playwright Test's pinned package manifest for its root import export. |
| `javascript:S6627` | `test/sdk/typescript/browser.functional.mjs` | 8 | The import targets the public entry point selected by Playwright's pinned package manifest for its root import export. |
| `javascript:S6627` | `test/sdk/typescript/contract.mjs` | 4 | The import targets the public entry point selected by TypeScript's pinned package manifest for its main. |
| `javascript:S6627` | `test/sdk/typescript/contract.mjs` | 5 | The import targets the public entry point selected by YAML's pinned package manifest for its Node root export. |
| `javascript:S6627` | `test/tracing/browser.mjs` | 2 | The import targets the public entry point selected by Playwright Test's pinned package manifest for its root import export. |
| `javascript:S6627` | `test/vscode/a2a-peer.mjs` | 3 | The import targets the public entry point selected by esbuild's pinned package manifest for its main. |
| `javascript:S6627` | `test/vscode/a2a-peer.mjs` | 4 | The import targets the public entry point selected by A2A SDK's pinned package manifest for its root import export. |
| `javascript:S6627` | `test/vscode/a2a-peer.mjs` | 5 | The import targets the public entry point selected by A2A SDK's pinned package manifest for its server import export. |
| `javascript:S6627` | `test/vscode/host-peers.mjs` | 8 | The import targets the public entry point selected by jose's pinned package manifest for its root runtime export. |
| `javascript:S6627` | `test/vscode/host.mjs` | 1 | The import targets the public entry point selected by VS Code Test Electron's pinned package manifest for its main. |
| `javascript:S6627` | `test/vscode/install.mjs` | 1 | The import targets the public entry point selected by VS Code Test Electron's pinned package manifest for its main. |
| `javascript:S6627` | `test/vscode/remote.mjs` | 18 | The import targets the public entry point selected by esbuild's pinned package manifest for its main. |
| `javascript:S6627` | `test/vscode/renewal.mjs` | 7 | The import targets the public entry point selected by VS Code Test Electron's pinned package manifest for its main. |
| `javascript:S6627` | `test/vscode/renewal.mjs` | 10 | The import targets the public entry point selected by jose's pinned package manifest for its root runtime export. |
| `javascript:S6627` | `test/vscode/screenshots.mjs` | 7 | The import targets the public entry point selected by VS Code Test Electron's pinned package manifest for its main. |
| `javascript:S6627` | `test/vscode/webview.cjs` | 7 | The import targets the public entry point selected by ws's pinned package manifest for its CommonJS root export. |
| `python:S1515` | `scripts/update_python.py` | 48, 50 | re.sub evaluates its replacement callback before returning the updated string on the current iteration. |
| `python:S1515` | `test/apigenerated/authoring_calibration.py` | 127 | bind_body applies the field validator synchronously and returns an ordinary payload on the current schema iteration. |
| `python:S1515` | `test/embeddings/semantic_restore.py` | 120, 125 | verify_chain pulls each restore page synchronously and returns the completed chain before the caller advances to the next tenant. |
| `python:S1515` | `test/functional/backup_restore.py` | 479 | verify_chain consumes its restore page callback synchronously and finishes the current tenant before the caller advances. |
| `python:S1515` | `test/functional/federation.py` | 255 | wait_until calls the poll function on the same thread and returns or raises before the loop assigns another Job. |
| `python:S1515` | `test/functional/pitr_report.py` | 256 | wait_until polls while the current file context still holds the observed inode. It returns or raises before that context closes. |
| `python:S1515` | `test/hooks/qualify_test.py` | 313, 314 | The patch is entered and exited within the current subtest. fixture.check is synchronous, so the patched method observes the current name and replacement. |
| `python:S1515` | `test/interoperability/publication_replay_client.py` | 225, 226 | wait_for polls the callback on the current iteration and returns or raises before the loop changes the mode and Job ID. |
| `python:S1515` | `test/interoperability/spire/scenario.py` | 116 | until polls the issuer check synchronously before the loop can change the issuer. |
| `python:S1515` | `test/minikube/fixtures/argocd/campaign.py` | 718 | wait polls the selected role synchronously and finishes the drain check before the next role is selected. |
| `python:S1172` | `examples/langgraph/ard_agent.py` | 213 | The scripted model implements the bind_tools(tools) method called by the agent. Its fixed fixture behavior does not need to retain the supplied tools. |
| `python:S1172` | `test/search-relevance/benchmark/agent_benchmark.py` | 185 | The scripted benchmark model implements the same tool-binding call as the other model backends. Its deterministic replies use the benchmark's fixture tool names. |
| `python:S9081` | `test/interoperability/test_functional_pi_campaign.py` | 68 | The patch replaces a connection factory. The callback constructs a fresh HTTPConnection to the owned loopback listener each time, so a fixed return_value changes the factory behavior. |
| `python:S9081` | `test/sdk/python/tests/test_unit_client.py` | 46 | The patch constructs a fresh AsyncClient on each request. The transport closes that client after the exchange, so reusing one fixed return_value would reuse a closed client. |
| `python:S6019` | `test/demo/qualify_catalog.py` | 23 | The lookahead matches only at the next top-level sample marker or at the end of the document. The reluctant quantifier must consume the intervening sample content before the lookahead can succeed. |
| `kubernetes:S6596` | `test/interoperability/spire/kubernetes-writer.yaml` | 10 | The SPIRE harness builds and loads a run-tagged image, then substitutes its exact tag before applying the manifest, including the renewal writer patch. |
| `kubernetes:S6596` | `test/interoperability/spire/kubernetes.yaml` | 11, 64, 89, 103, 116 | The SPIRE harness builds and loads a run-tagged image, then substitutes its exact tag before applying the manifest, including the renewal writer patch. |
| `kubernetes:S6596` | `test/minikube/fixtures/argocd/git.yaml` | 41 | The Argo CD fixture replaces the image placeholder with the locally loaded alias for its digest-pinned Git fixture before applying the deployment. The container uses imagePullPolicy Never. |

## Medium findings reviewed December 6, 2026

This review covers commit `8b08b2b9b5b9a8fb8656812a5762364821967fdc`. All 119 open Medium findings affected Maintainability. The first pass confirmed 16 false positives. A second pass confirmed seven more. The other 96 findings stayed open.

| Rule | File | Line | Reason for False positive |
| --- | --- | --- | --- |
| `javascript:S1186` | `extensions/vscode/test/mcp-editor.mjs` | 15 | The compiled MCP host is loaded against an editor shim that never registers event listeners. The shim exposes the EventEmitter shape, and firing an event intentionally has no observer. |
| `javascript:S1186` | `extensions/vscode/test/mcp-editor.mjs` | 16 | The editor shim's EventEmitter registers no listeners and owns no resources. Its dispose method supplies the interface required by the compiled MCP host. |
| `javascript:S1186` | `extensions/vscode/test/mcp-editor.mjs` | 32 | The editor shim's cancel method aborts its controller, and each token subscription removes its own listener. The token source has no independent cleanup to perform. |
| `python:S1186` | `test/interoperability/agentic_registry_client.py` | 34 | This local HTTP fixture deliberately overrides BaseHTTPRequestHandler logging. Its dispatcher counts requests and unexpected traffic and records the protocol observations asserted by the test. |
| `python:S1186` | `test/interoperability/publication_replay_client.py` | 30 | This local publication peer deliberately suppresses BaseHTTPRequestHandler access logs. The test asserts its explicit counters for healthy and faulted publication reads, unexpected requests and refused fallbacks. |
| `python:S1186` | `test/interoperability/spire/source_peer.py` | 16 | The private TLS peer deliberately suppresses BaseHTTPRequestHandler access logs. Its handlers emit their own bounded request evidence, including classified paths and authorization presence. |
| `python:S5754` | `test/interoperability/adk/client.py` | 205 | The ADK CLI's outer boundary records the exception type in its redacted failure report and returns status 1. The entry point exits with that status through sys.exit(main()). |
| `python:S5754` | `test/interoperability/agentfield_runner.py` | 186 | The AgentField supervisor records the exception as qualification failure, then runs owned cleanup and saves the report. The success predicate requires an empty error field, so the failed result raises RuntimeError and exits the CLI unsuccessfully. |
| `python:S5754` | `test/interoperability/agentfinder_runner.py` | 464 | The Agent Finder supervisor records the exception as qualification failure, then runs owned cleanup and saves the report. The success predicate requires an empty error field, so the failed result raises RuntimeError and exits the CLI unsuccessfully. |
| `python:S5754` | `test/interoperability/ard_registry_runner.py` | 204 | The ARD registry supervisor records the exception as qualification failure, then runs owned cleanup and saves the report. The success predicate requires an empty error field, so the failed result raises RuntimeError and exits the CLI unsuccessfully. |
| `typescript:S6479` | `catalog-ui/src/views/Catalog.tsx` | 2371 | The categories belong to the immutable listing revision carried by the exact release. Both the full record and preview clear their record before loading a different one. Toggling a category changes filter state without reordering the retained category rows. |
| `typescript:S6479` | `catalog-ui/src/views/DocumentChanges.tsx` | 72 | The only app caller mounts the comparison under the selected representation IDs and verifies both documents against their retained digests. The same mounted list always has the same ordered change regions, and selecting a different pair clears that list and its ordinal keyboard navigation. |
| `typescript:S6479` | `catalog-ui/src/views/Federation.tsx` | 587 | The warnings are plain text from one retained inspection response. A subsequent inspection replaces the response as a whole, and each warning row has no focus target, editable value or component state to carry across responses. |
| `typescript:S6479` | `catalog-ui/src/views/FederationSearch.tsx` | 360 | A successful query consumes its form. Starting another query clears the result list and selected assessment position before enabling a fresh form. The result order stays fixed for each mounted list, including while its assessment buttons are in use. |
| `typescript:S6479` | `catalog-ui/src/views/FederationSearch.tsx` | 417 | Each diagnostic row belongs to one completed live query. The consumed query cannot be submitted again, and starting a new query removes the diagnostic list and its source links before the next response. |
| `typescript:S6479` | `catalog-ui/src/views/PublicationExclusions.tsx` | 35 | The reason codes belong to a resource exclusion in one immutable publication snapshot. Their rows render static text, with the resource link outside the list. |
| `typescript:S6479` | `catalog-ui/src/views/ReleaseRelationships.tsx` | 139 | Outgoing rows follow the exact order of the retained declarations, which the client verifies for every lookup response. Incoming and dependency pages clear the prior rows when loading a different page or refreshing. Row positions do not transfer the links to different declarations in a mounted list. |
| `typescript:S6479` | `catalog-ui/src/views/ResultComparison.tsx` | 112 | The modal reads tags from two selected result snapshots and closes on changes to the underlying data, request, client or identity. Each tag is plain text within its keyed result, and there is no tag reordering or editing within that snapshot. |
| `typescript:S6479` | `catalog-ui/src/views/Service.tsx` | 413 | Each advisory is plain text from one capability response. Refresh clears the previous response before rendering the next, so a change in advisories cannot reuse a row across responses. |
| `typescript:S6479` | `catalog-ui/src/views/ValidationFindings.tsx` | 116 | Each row displays a retained reviewer decision as text and a timestamp. Decisions form immutable submission history, with no row-local state or interactive controls to transfer between decisions. |
| `typescript:S6479` | `catalog-ui/src/views/Versions.tsx` | 974 | These findings are text paragraphs from retained version evidence, under a component keyed by kind and name. The findings cannot be moved or edited in this view and their paragraphs have no focus target or local state. |
| `typescript:S6479` | `catalog-ui/src/views/listing-metadata.tsx` | 298 | This list renders sealed relationship declarations on the retained listing revision submitted for review. Each row is text only, and the revision's relationship order is fixed. |
| `typescript:S6479` | `catalog-ui/src/views/overview-presentation.tsx` | 61 | The overview remounts its panel grid on view changes and refresh. Each API-backed distribution belongs to one read result, and the indexing and waiting-time bars use fixed literal row orders. Counts can update without reassigning a link or other row content by position. |

## Low Maintainability findings

These decisions cover comparisons where the proposed inverse changes the accepted inputs, snapshots of mutable collections, retained error evidence, and declarations whose use the analyzer missed. The 520 open findings include applicable style and refactoring rules and cases that require more evidence.

| Rule | File | Lines | Reason for False positive |
| --- | --- | --- | --- |
| `go:S1940` | `test/minikube/monitoring.go` | 223 | ParseFloat accepts NaN. Negating the positive comparison rejects NaN, while a less-than-or-equal comparison would allow it past this check. The finite-positive monitoring test exercises the rejection. |
| `javascript:S2094` | `extensions/vscode/test/mcp-editor.mjs` | 34 | The constructor initializes the label, URI, headers and version inspected by the fixture. The extension creates this stand-in with the same new operation used for the VS Code API. |
| `javascript:S6551` | `catalog-ui/scripts/ratings-oidc-journey.mjs` | 851 | Both entries place a string route in tuple position zero and a request object in position one. The concatenation uses the route string. |
| `javascript:S7778` | `catalog-ui/scripts/packaged-test.mjs` | 1050 | The first push records the successful build identity before the second check awaits its result. The failure report includes completed checks, so combining the pushes would discard the build evidence if the awaited check rejects. |
| `python:S1940` | `test/embeddings/semantic.py` | 302 | The paraphrase result must be a subset of the expected collection. A proper-superset comparison would miss incomparable sets that contain both missing and unexpected entries. |
| `python:S1940` | `test/embeddings/semantic_restore.py` | 26 | The restored hybrid result must be a subset of the expected collection. A proper-superset comparison would miss incomparable sets that contain both missing and unexpected entries. |
| `python:S1940` | `test/functional/oidc.py` | 753 | The issued role assignments must be a subset of the expected collection. A proper-superset comparison would miss incomparable sets that contain both missing and unexpected entries. |
| `python:S1940` | `test/packaging/application_coverage.py` | 83 | The unit coverage file inventory must be a subset of the expected collection. A proper-superset comparison would miss incomparable sets that contain both missing and unexpected entries. |
| `python:S3415` | `test/dependencies/test_functional_update_npm.py` | 99 | The two assertions labelled expected-first put freshly read files first and the saved before or original baseline second. They use the same actual-first order as the other findings in the file. |
| `python:S3415` | `test/dependencies/test_functional_update_python.py` | 105 | The assertion labelled expected-first puts the post-attempt file reads first and the saved prior baseline second. The file's reported mix therefore has only actual-first assertions. |
| `python:S3415` | `test/search-relevance/test_unit_evaluation.py` | 19 | The assertion labelled expected-first puts the post-evaluation documents and queries first and their saved deep copy second. It follows the same actual-first order as the other reported assertions. |
| `python:S5906` | `test/functional/test_unit_backup_ratings.py` | 97 | The test checks equality with True in the command payload. assertTrue would also accept unrelated truthy values, including a nonempty string. |
| `python:S5906` | `test/langgraph/test_unit_agent.py` | 568 | The test checks equality with False in the client constructor arguments. assertFalse would also accept None, which would leave the environment-trust setting unspecified. |
| `python:S7492` | `test/interoperability/publication_replay_runner.py` | 228 | The list runs every selected provider qualification and writes each provider's evidence before aggregating their outcomes. A generator passed to all would skip later providers after the first failure. |
| `python:S7500` | `test/interoperability/a2a_runner.py` | 260 | The interrupt handler uses the generator's throw method to raise an exception from a lambda. The generator is never consumed to copy a collection. |
| `python:S7500` | `test/interoperability/adk_cleanup.py` | 192 | The interrupt handler uses the generator's throw method to raise an exception from a lambda. The generator is never consumed to copy a collection. |
| `python:S7500` | `test/interoperability/adk_runner.py` | 260 | The interrupt handler uses the generator's throw method to raise an exception from a lambda. The generator is never consumed to copy a collection. |
| `python:S7500` | `test/interoperability/agentfield_runner.py` | 259 | The interrupt handler uses the generator's throw method to raise an exception from a lambda. The generator is never consumed to copy a collection. |
| `python:S7500` | `test/interoperability/ard_registry_runner.py` | 281 | The interrupt handler uses the generator's throw method to raise an exception from a lambda. The generator is never consumed to copy a collection. |
| `python:S7500` | `test/interoperability/mcp_matrix.py` | 128 | The deadline handler uses the generator's throw method to raise an exception from a lambda. The generator is never consumed to copy a collection. |
| `python:S7500` | `test/interoperability/mcp_runner.py` | 82 | The deadline handler uses the generator's throw method to raise an exception from a lambda. The generator is never consumed to copy a collection. |
| `python:S7500` | `test/interoperability/mcp_runner.py` | 286 | The interrupt handler uses the generator's throw method to raise an exception from a lambda. The generator is never consumed to copy a collection. |
| `python:S7500` | `test/interoperability/mcp_stdio.py` | 101 | The deadline handler uses the generator's throw method to raise an exception from a lambda. The generator is never consumed to copy a collection. |
| `python:S7504` | `scripts/update_peers.py` | 79 | The loop removes old version keys and inserts replacements in the same dictionary. The list captures the original keys before those edits. |
| `python:S7504` | `test/functional/generated_api.py` | 161 | The loop deletes keys from the dictionary it is inspecting. Iterating over a list keeps dictionary-size changes from invalidating the iteration. |
| `python:S7504` | `test/sdk/python_runner.py` | 38 | The loop pops selected keys from the same environment dictionary. The list preserves the keys to inspect through those removals. |
| `python:S7504` | `test/search-relevance/benchmark/benchmark.py` | 160 | The loop removes tracing settings from the process environment. The list fixes the set of keys before those mutations. |
| `python:S8714` | `test/functional/test_unit_backup_restore.py` | 343, 364 | The exception handler passes the original traceback to the diagnostic projection and checks its retained source locations. unittest.assertRaises clears the traceback on its captured exception. |
| `typescript:S1940` | `catalog-ui/src/views/Federation.tsx` | 872 | The inspection guard treats an unparseable timestamp as expired. Date.parse returns NaN for that input, so negating the future-time comparison preserves the refusal where a less-than-or-equal comparison would bypass it. |
| `typescript:S1940` | `catalog-ui/src/views/Federation.tsx` | 1798 | The preview guard treats an unparseable timestamp as expired. Date.parse returns NaN for that input, so negating the future-time comparison preserves the refusal where a less-than-or-equal comparison would bypass it. |
| `typescript:S1940` | `catalog-ui/src/views/use-expired.ts` | 14 | The local expiry guard treats an unparseable timestamp as expired. Date.parse returns NaN for that input, so negating the future-time comparison preserves the refusal where a less-than-or-equal comparison would bypass it. |
| `typescript:S1940` | `catalog-ui/src/views/workspace.tsx` | 361 | The confirmation guard treats an unparseable timestamp as expired. Date.parse returns NaN for that input, so negating the future-time comparison preserves the refusal where a less-than-or-equal comparison would bypass it. |
| `typescript:S6551` | `catalog-ui/src/views/new-version-content.ts` | 36 | The Agent Card and MCP document readers accept only text or an absent version field. The preview formats that string or its explicit fallback. |
| `typescript:S6551` | `extensions/vscode/src/a2a-client.ts` | 183 | The pinned A2A JSON-RPC transport passes its configured endpoint string to this fetch callback. The callback compares it with the fixed endpoint before sending. |
| `typescript:S6551` | `extensions/vscode/src/a2a.ts` | 70 | The text validator requires a string before constructing the URL. The later check inspects that original spelling for characters that URL parsing can normalize. |
| `typescript:S6551` | `extensions/vscode/src/config.ts` | 210 | The text validator requires a string before constructing the URL. The later check inspects that original spelling for characters that URL parsing can normalize. |
| `typescript:S6551` | `extensions/vscode/src/opinions-host.ts` | 292 | The recent-feedback read validates updatedAt as a timestamp string and validates any response as text. The detail uses those strings or the written-response fallback. |
| `typescript:S6767` | `catalog-ui/src/views/DraftDownload.tsx` | 13, 14 | DraftDownload consumes both props in its namespace authorization checks before mounting the retained download component. The finding points to the shared prop declaration. |
| `typescript:S6767` | `catalog-ui/src/views/MCPClientExport.tsx` | 26 | MCPClientExport uses permissionState to gate the export and key the prepared configuration to the current access state. The finding points to the shared prop declaration. |

## Low findings reviewed December 6, 2026

This review covers commit `8b08b2b9b5b9a8fb8656812a5762364821967fdc`. The first pass confirmed 19 false positives among 539 open Low findings. The second pass confirmed 17 more. The other 503 findings stayed open, including 478 in Maintainability and 25 in Security.

| Rule | File | Line | Reason for False positive |
| --- | --- | --- | --- |
| `javascript:S5332` | `catalog-ui/scripts/packaged-test.mjs` | 1358 | The packaged browser test writes this URL into the temporary UI host configuration. The hostname resolves to the API service in the same owned Compose project. The upstream carries synthetic Catalog data and local test identities, while the browser reaches the fixture through its HTTPS listener. |
| `python:S5332` | `test/minikube/fixtures/flux/handoff.py` | 156 | The Flux test confines this ClusterIP endpoint to a dedicated Minikube profile. The server exposes locally generated chart files from an immutable ConfigMap. The test verifies both retrieved artifact digests against the local archives before it creates the HelmRelease. |
| `python:S5685` | `test/interoperability/ans/trust.py` | 98 | The assignment runs inside the polling callback. Each probe reads the Job once and returns that exact row when it reaches a terminal state. Hoisting the read out of the callback would reuse a stale response. |
| `python:S5685` | `test/interoperability/ans/trust.py` | 475 | The assignment runs inside the polling callback. Each probe reads the current Job once and returns that row when it reaches the retry waiting state. Reading it before polling would freeze the Job state. |
| `python:S5685` | `test/interoperability/ans/trust.py` | 499 | The assignment runs inside the polling callback. Each probe reads the retained assessment and returns that exact response once its applicability is expired. Reading it once before polling would miss the time-dependent transition. |
| `python:S5906` | `test/hooks/qualify_test.py` | 189 | This assertion checks that the diagnostic withholds a fixture credential. assertNotIn would print the searched value and diagnostic if the assertion failed. The boolean assertion reports only the fixed failure message. |
| `typescript:S5906` | `catalog-ui/tests/browser/performance.spec.ts` | 170 | The comparison checks the retained representation's MiB-scale field and reports only the boolean result. The proposed direct matcher puts representation content in the assertion diagnostic on failure. |
| `typescript:S5906` | `catalog-ui/tests/browser/webhooks.spec.ts` | 740 | The boolean comparison verifies exact equality of the two rotation request bindings while keeping the raw idempotency headers out of assertion failures. The proposed direct matcher renders both header values. |
| `typescript:S6754` | `catalog-ui/src/views/use-expired.ts` | 5 | The clock hook uses the state setter to request a render when time advances. It calculates expiry from the timestamp and current clock, so the counter is deliberately omitted from the tuple binding. |
| `typescript:S6819` | `catalog-ui/src/views/Audit.tsx` | 230 | This notice explains the UTC bounds staged in the audit filter editor through a workspace handoff. The handoff can stage the bounds on entry, before an audit query runs. |
| `typescript:S6819` | `catalog-ui/src/views/Catalog.tsx` | 1227 | This live region announces the search's waiting, unavailable and completed states. It also contains the search-mode explanation. A native output would give the waiting and unavailable states result semantics. |
| `typescript:S6819` | `catalog-ui/src/views/Catalog.tsx` | 2128 | The live region announces progress and availability while the preview refreshes proof for the current artwork. It begins with a waiting message and can instruct the reader to start a new search. |
| `typescript:S6819` | `catalog-ui/src/views/CategoryChoices.tsx` | 87 | This notice explains that optional suggestions could not be loaded and that manual entry remains available. It is advisory guidance for the category field. |
| `typescript:S6819` | `catalog-ui/src/views/Collections.tsx` | 348 | This notice restates the filters active on the collection. Membership requests and their returned entries are presented separately, and the notice can stay visible while the next page loads. |
| `typescript:S6819` | `catalog-ui/src/views/MCPClientExport.tsx` | 334 | The focusable preview groups explanatory text, a prepared code sample and a download link. A fieldset would give the prepared evidence the semantics of a group of form controls. |
| `typescript:S6819` | `catalog-ui/src/views/PluginAuthoring.tsx` | 700 | The live region gives corrective guidance for the draft server fields as they are edited. The prepared files and any save acknowledgement are presented separately. |
| `typescript:S6819` | `catalog-ui/src/views/Ratings.tsx` | 748 | This live region announces a running proof refresh, possible unavailability and preservation of unsaved draft fields. The rating and submission outcome appear separately. |
| `typescript:S6819` | `catalog-ui/src/views/Settings.tsx` | 252 | The notice explains that historical overrides are staged against fresh settings. It describes the unsaved draft and the prerequisites for a subsequent save. |
| `typescript:S6819` | `catalog-ui/src/views/Settings.tsx` | 265 | The focusable group labels the scroll container for a read-only settings table. A fieldset would give this display container the semantics of grouped form controls. |
| `typescript:S6819` | `catalog-ui/src/views/SettingsControls.tsx` | 152 | The live notice reports that the capability read failed and that enablement is unknown. It supplies guidance before any capability result is available. |
| `typescript:S6819` | `catalog-ui/src/views/SourceSnapshots.tsx` | 71 | The status message asks for two snapshots of the same source revision. It appears before the comparison is available and contains no comparison result. |
| `typescript:S6819` | `catalog-ui/src/views/TrustAssessment.tsx` | 307 | The live note explains the currency of the saved assessment at the last read. Refresh rereads the same retained assessment, and the actual evidence check results are displayed separately. |
| `typescript:S6819` | `catalog-ui/src/views/catalog-directory-filters.tsx` | 81 | The named paragraph groups the current filter criteria with instructions for unapplied edits. It sits outside the filter form and contains no input controls for a fieldset to group. |
| `typescript:S7722` | `catalog-ui/src/views/agent-card.ts` | 169 | The throw joins URL refusal cases inside the same try block. The catch discards that error and returns fixed HTTPS field guidance. The user's input stays out of the failure message. |
| `typescript:S7722` | `catalog-ui/src/views/mcp-metadata.ts` | 239 | The throw joins the malformed and disallowed URL paths inside the same try block. The catch discards the exception and returns fixed field guidance for HTTPS links. |
| `typescript:S7722` | `catalog-ui/src/views/mcp-metadata.ts` | 240 | An unsuccessful declaration grammar check in the literal URL branch follows the same local catch as a parse failure. The catch discards the exception and supplies the fixed HTTPS validation message. |
| `typescript:S7722` | `catalog-ui/src/views/plugin-files.ts` | 111 | The throw sends the invalid URL to the local catch and the shared field guidance. That guidance describes the accepted HTTPS and exact loopback forms without showing the input. |
| `typescript:S7722` | `extensions/vscode/src/connection-ui.ts` | 218 | The OIDC field validator signals refusal to the native input's accept handler. It displays the selected field's title and prompt as the validation message and discards the ordinary error's message. |
| `typescript:S7722` | `extensions/vscode/src/connection-ui.ts` | 229 | The native input's accept handler reports the connection ID grammar through the field prompt. A duplicate ID takes the separate typed error path and gets a different message. |
| `typescript:S7722` | `extensions/vscode/src/connection-ui.ts` | 372 | The native input's accept handler gives fixed guidance for the Catalog CA file, including the absolute-path requirement. The thrown error only signals invalid input. |
| `typescript:S7722` | `extensions/vscode/src/connection-ui.ts` | 411 | The native input's accept handler uses each transport field's prompt to display its exact integer range. The thrown error only signals that the entered value failed the check. |
| `typescript:S7722` | `extensions/vscode/src/connection-ui.ts` | 574 | The native trust-file prompt supplies the absolute-path guidance in the accept handler for the selected trust scope. The thrown error only signals a refusal of the input. |
| `typescript:S7722` | `extensions/vscode/src/views.ts` | 562 | The NUL-byte refusal takes the same local catch as a UTF-8 decode failure. The catch replaces either error with the stable document_is_not_text code before preview. |
| `typescript:S7765` | `catalog-ui/src/views/Jobs.tsx` | 52 | The readonly job-kind tuple retains its literal element type. This predicate accepts any server string, including unknown kinds. The suggested includes call rejects that string type at compile time. |
| `typescript:S7765` | `catalog-ui/src/views/SettingsControls.tsx` | 105 | The task definitions retain several distinct readonly tuple types. The includes call on their union requires an argument common to all the tuples, which TypeScript infers as never. The predicate compares each candidate against the navigation path without weakening the tuples. |
| `typescript:S7765` | `extensions/vscode/src/archive.ts` | 163 | The tar reader needs the byte offset of the first NUL to bound the subarray it decodes. includes can report presence but cannot supply that offset. |

## Low findings reviewed on commit 8dca0da

This review of commit `8dca0dac8c13b6b7b208b74c1c8e96bf2c098474` covered all 419 open Low findings in analysis `f4cb46f9-7f11-44db-8ab0-d21f62e17d18`. Three were marked false positive. The other 416 stayed open, including 402 Maintainability and 14 Security findings.

| Rule | File | Line | Reason for False positive |
| --- | --- | --- | --- |
| `typescript:S5906` | `catalog-ui/tests/browser/public-discovery.spec.ts` | 262 | The request ledger retains Authorization and Cookie values and request bodies to detect credential forwarding. The count-only assertion keeps those fields out of failure output. With synthetic credentials, the suggested toHaveLength matcher prints the received entries on failure. |
| `typescript:S5906` | `catalog-ui/tests/browser/shell-recovery.spec.ts` | 66 | This check counts the retained browser session cookies after a failed sign-out. The count-only assertion keeps cookie values out of the failure output. A synthetic cookie value appeared in the diagnostic from the suggested toHaveLength matcher. |
| `typescript:S6819` | `catalog-ui/src/views/SourceTrust.tsx` | 431 | The status paragraph combines a queued Job notice with independent copy buttons, navigation links, and guidance about where to read the assessment. The paragraph is an advisory live region for those follow-up actions. A single output element would present the entire group as the assessment action result. |

The role decision follows the [HTML output element](https://html.spec.whatwg.org/multipage/form-elements.html#the-output-element) and the [WAI-ARIA status role](https://www.w3.org/TR/wai-aria-1.2/#status).

## Info findings reviewed December 6, 2026

This review covers commit `8b08b2b9b5b9a8fb8656812a5762364821967fdc`. The first pass confirmed 183 false positives among 493 open Info findings. The second pass confirmed 36 more. The other 274 findings stayed open, including three Python exception-test findings and 271 React prop findings. All Info findings affect Maintainability.

The Python decisions identify the call that can raise the expected exception. The other calls prepare fixture inputs, construct exception values for later injection, or establish the cleanup scope that the test exercises.

| Rule | File | Lines | Reason for False positive |
| --- | --- | --- | --- |
| `python:S5778` | `test/apigenerated/authoring_calibration.py` | 146 | Requests only prepares a fixture request from the fixed method and URL. The matched unselected-operation assertion comes from the test session's send method. |
| `python:S5778` | `test/apigenerated/calibration.py` | 104 | The six fixed methods and URLs produce ordinary request objects with default hooks. Preparation alone succeeds for each fixture. The test session's send method provides the assertion that rejects the unselected operation or origin. |
| `python:S5778` | `test/apigenerated/calibration.py` | 219 | Response JSON decoding precedes the list check and raises a decode error on invalid JSON. Only the list check raises the asserted incorrect-list diagnostic. |
| `python:S5778` | `test/ci/test_unit_admission.py` | 167 | Each subtest runs one staging or qualification operation. The fixture writes a fixed ASCII string to an owned file. File I/O failures use a separate exception type from the expected admission ValueError. |
| `python:S5778` | `test/ci/test_unit_local_workflows.py` | 217 | The body deliberately raises the matched error inside the resource context. The assertion checks propagation through cleanup with a mocked engine. |
| `python:S5778` | `test/dependencies/test_functional_update_python.py` | 149, 156 | The date constructor builds a fixed UTC fixture timestamp. Only the dependency update raises the custom Held exception. |
| `python:S5778` | `test/embeddings/test_unit_semantic_restore.py` | 32, 39 | The mock constructor stores the supplied fixture responses for later use. The pagination verifier is the call that can reject the resulting chain. |
| `python:S5778` | `test/embeddings/test_unit_semantic_restore.py` | 47 | The mock constructor stores a fixture path. The context checks the path before entry, and the unreachable self.fail would raise AssertionError. Only the archive context raises the matched RuntimeError. |
| `python:S5778` | `test/embeddings/test_unit_semantic_restore.py` | 110 | The mock constructor stores the fixed response and headers. Only the document verifier raises the matched change diagnostic. |
| `python:S5778` | `test/embeddings/test_unit_semantic_restore.py` | 191 | The mock constructor stores a fixed stdout value. The restore routine supplies the failure checked by this test. |
| `python:S5778` | `test/formal/test_functional_formal.py` | 109 | The child marker is a regular temporary file containing a decimal PID. Reading and converting the marker supplies the argument. The signal-zero process lookup is the operation that can raise ProcessLookupError. |
| `python:S5778` | `test/formal/test_unit_formal.py` | 49, 52 | The digest computes SHA-256 from the retained bytes and the dict constructor copies the fixture pin. The projection is the call that raises the contract validation error. |
| `python:S5778` | `test/functional/test_unit_backup_ratings.py` | 137 | Mock constructs an inert fixture. The directory verification supplies the matched content assertion. |
| `python:S5778` | `test/functional/test_unit_backup_ratings.py` | 278 | The digest hashes the prepared ratings expectation. Digest and JSON failures have their own exception types. Only the ratings API verifier raises the expected runner Failure. |
| `python:S5778` | `test/functional/test_unit_backup_restore.py` | 417, 430, 433, 435, 437, 439 | The page helper creates fixture dictionaries and Mock stores those rows. The chain verifier is the call that can raise the expected restore runner Failure. |
| `python:S5778` | `test/functional/test_unit_backup_restore.py` | 441 | The mock stores a successful fixture page followed by a Failure instance. The instance is raised when the chain invokes the mock, after processing the first page. |
| `python:S5778` | `test/functional/test_unit_backup_restore.py` | 628 | Attribute lookup binds a known method on the fixture. The selected archive operation is the call that raises the matched copy failure. |
| `python:S5778` | `test/functional/test_unit_core.py` | 44 | The mock constructor supplies an inert fixture argument. The Plugin admission checker raises the matched readback assertion. |
| `python:S5778` | `test/functional/test_unit_failover.py` | 37 | The mock stores the Failure as a side effect. The wait loop must invoke the callback and propagate that same failure. |
| `python:S5778` | `test/functional/test_unit_federation.py` | 23 | Client construction trims the fixed origin and checks environment selection for coverage. The request evaluates a mocked HTTP response and raises the assertion. The test also checks the fixed response diagnostic. |
| `python:S5778` | `test/functional/test_unit_generated_api.py` | 136 | Encoding the fixture text produces bytes. The JUnit parser supplies the expected parser or runner exception. |
| `python:S5778` | `test/functional/test_unit_http_client.py` | 62 | The urllib Request constructor only prepares the fixed fixture URL. The owned HTTP client call raises the matched ClientFailure deadline. |
| `python:S5778` | `test/functional/test_unit_operations.py` | 177, 182 | The mock constructor supplies an inert fixture client. Only the recovery checker can raise the matched assertion about Job work. |
| `python:S5778` | `test/functional/test_unit_peers.py` | 130 | Attribute lookup binds one of two known fixture methods. The test requires the exact AssertionError instance supplied by the mock on the second request, which identifies the failure source. |
| `python:S5778` | `test/functional/test_unit_peers.py` | 380, 557 | Creating the exception and constructing the mock only set up the side effect. The call under test must invoke the mock and propagate the injected exception. |
| `python:S5778` | `test/functional/test_unit_peers.py` | 650 | The mock constructor supplies an inert fixture client. The recovery operation raises the matched authority assertion. |
| `python:S5778` | `test/functional/test_unit_postgres_archive.py` | 14, 42 | The archive context is expected to reject allocation before entry. The self.fail inside its body would raise AssertionError, distinct from the expected runner Failure. |
| `python:S5778` | `test/functional/test_unit_publication_report.py` | 58 | The monotonic clock only sets the deadline. The identity capture raises the expected runner Failure. |
| `python:S5778` | `test/functional/test_unit_response_contract.py` | 42 | Client construction trims the fixed origin and checks environment selection for coverage. The request evaluates a mocked HTTP response and raises the assertion. The test also checks the fixed response diagnostic. |
| `python:S5778` | `test/functional/test_unit_runner.py` | 136, 169 | The monotonic clock only sets the deadline. The identity capture raises the expected runner Failure. |
| `python:S5778` | `test/functional/test_unit_runner.py` | 644, 647, 665 | The helper expressions serialize and encode the prepared fixture document. The receipt check is the call that can raise the expected runner Failure. |
| `python:S5778` | `test/functional/test_unit_tracing_recovery.py` | 153 | The fixture constructor initializes state and mocks. The recovery exercise in run raises the exact exception and message selected by the subtest. |
| `python:S5778` | `test/functional/test_unit_tracing_viewer.py` | 146 | The dictionary values view and list only collect fixture rows. The handoff verifier raises the expected runner Failure. |
| `python:S5778` | `test/hooks/test_functional_runner.py` | 648, 652 | Checks construction resolves the repository root with Git. The policy read supplies the matched error for a missing policy or a path that fails the regular-file check. |
| `python:S5778` | `test/hooks/test_functional_runner.py` | 671 | Checks construction only discovers the root. The check method inspects the index for unmerged entries and supplies the exact conflict diagnostic matched by the test. |
| `python:S5778` | `test/hooks/test_unit_runner.py` | 75 | The four reports are fixed JSON-compatible dictionaries or lists, and the path constructor wraps a literal. The linter location parser rejects the serialized fixture. |
| `python:S5778` | `test/interoperability/test_functional_runner.py` | 90 | The test completes a loopback exchange and then raises the matched synthetic assertion explicitly. The assertion scope covers server teardown so the test can verify that the listener closes on failure. |
| `python:S5778` | `test/interoperability/test_functional_runner.py` | 108 | Constructing an urllib Request only assembles the request. The opener is the call that can produce the expected HTTPError response. |
| `python:S5778` | `test/interoperability/test_unit_a2a_handoff.py` | 183 | Result is a plain dataclass that stores the synthetic command output. Its constructor and any fixture JSON serialization are separate from the protocol validation that raises the expected exception. |
| `python:S5778` | `test/interoperability/test_unit_a2a_handoff.py` | 208 | The success fixture constructs a report and validates its Card with ValueError on refusal. The governed result checker is the call that raises the expected AssertionError. |
| `python:S5778` | `test/interoperability/test_unit_adk.py` | 65 | Result is a plain dataclass that stores the synthetic command output. Its constructor and any fixture JSON serialization are separate from the protocol validation that raises the expected exception. |
| `python:S5778` | `test/interoperability/test_unit_adk_cleanup.py` | 76, 78 | The fixture dictionary is serialized to JSON without custom encoders. The native failure evidence validator supplies the expected assertion. |
| `python:S5778` | `test/interoperability/test_unit_agentfield.py` | 239 | The open BytesIO fixture supplies in-memory archive bytes. The extractor raises the matched archive budget or digest diagnostic. |
| `python:S5778` | `test/interoperability/test_unit_agentic_registry.py` | 81 | The dictionary items view only projects fixture fields. The schema validator is the call that can raise ValidationError. |
| `python:S5778` | `test/interoperability/test_unit_agntcy.py` | 79 | The mock constructor supplies an inert fixture lock. The search checker raises the matched query-object error. |
| `python:S5778` | `test/interoperability/test_unit_agntcy.py` | 273 | The installed handler records the synthetic signal and returns. The test observes the registration side effect before the context exits and raises the matched KeyboardInterrupt. |
| `python:S5778` | `test/interoperability/test_unit_agntcy_imports.py` | 30, 82 | The output helper only formats synthetic text into a Result dataclass. The import refusal checker is the call that can raise the expected assertion. |
| `python:S5778` | `test/interoperability/test_unit_agntcy_tools.py` | 106 | The open BytesIO fixture supplies in-memory archive bytes. The extractor raises the matched archive budget or digest diagnostic. |
| `python:S5778` | `test/interoperability/test_unit_ans.py` | 135, 137 | Fake stores the provided page without calling the client. The traversal is the call that can raise the matched cursor or schema assertion. |
| `python:S5778` | `test/interoperability/test_unit_ans_trust.py` | 56, 59 | JSON serialization builds the synthetic history input. The history binding validator supplies the expected assertion. |
| `python:S5778` | `test/interoperability/test_unit_ard_explorer.py` | 229 | Counter builds the fixed synthetic traffic tally. The browser evidence verifier is the call that can raise the matched discrepancy assertion. |
| `python:S5778` | `test/interoperability/test_unit_contextforge.py` | 316, 326 | The fixture helpers store the supplied pages in an iterator and build namespace objects. The page traversal raises the expected assertion. |
| `python:S5778` | `test/interoperability/test_unit_contextforge_runtime.py` | 59, 63, 69, 73, 98 | The helper constructs a fixture and installs deferred callbacks. The runtime control invoked by the test is the call that raises the expected assertion. |
| `python:S5778` | `test/interoperability/test_unit_gateway.py` | 188 | The helper constructs the expected identifiers from fixed names. The page walk is the call that rejects the changed response. |
| `python:S5778` | `test/interoperability/test_unit_gateway.py` | 336 | The HTTP redirect handler constructor is inert. Its redirect_request override is the call that raises the matched ValueError. |
| `python:S5778` | `test/interoperability/test_unit_mcp.py` | 49, 62 | The fixture helper serializes the mocked output into a Result dataclass. The case validator is the call that raises AssertionError. |
| `python:S5778` | `test/interoperability/test_unit_mcp.py` | 51, 84, 86 | Result is a plain dataclass that stores the synthetic command output. Its constructor and any fixture JSON serialization are separate from the protocol validation that raises the expected exception. |
| `python:S5778` | `test/interoperability/test_unit_mcp_catalog_tools.py` | 22, 29, 33, 38 | The date expression supplies a fixture observation time. Only the metadata validator raises the asserted AssertionError. |
| `python:S5778` | `test/interoperability/test_unit_mcp_handoff.py` | 215 | Result is a plain dataclass that stores the synthetic command output. Its constructor and any fixture JSON serialization are separate from the protocol validation that raises the expected exception. |
| `python:S5778` | `test/interoperability/test_unit_mcp_matrix.py` | 48, 53 | Result is a plain dataclass that stores the synthetic command output. Its constructor and any fixture JSON serialization are separate from the protocol validation that raises the expected exception. |
| `python:S5778` | `test/interoperability/test_unit_mcp_stdio.py` | 32, 38 | Result is a plain dataclass that stores the synthetic command output. Its constructor and any fixture JSON serialization are separate from the protocol validation that raises the expected exception. |
| `python:S5778` | `test/interoperability/test_unit_native_search.py` | 183 | The payload helper copies the fixture entries and adds fixed search fields. The qualification raises the matched smoke assertion. |
| `python:S5778` | `test/interoperability/test_unit_native_search.py` | 219 | The helper builds the case inventory. Its initial checks use AssertionError and it records RuntimeError from individual searches as failed outcomes. The report checker raises the expected RuntimeError when it reads the modified inventory. |
| `python:S5778` | `test/interoperability/test_unit_navigation.py` | 53, 79, 92 | The helper builds navigation evidence from fixture dictionaries. Any JSON encoding and Result construction only prepare arguments for the call that raises the matched assertion. |
| `python:S5778` | `test/interoperability/test_unit_navigation.py` | 206 | The fixture helper builds a dictionary for a known case name, and the merge applies ordinary fixture values. The report checker rejects the malformed evidence and raises the expected RuntimeError. |
| `python:S5778` | `test/interoperability/test_unit_pi_ard.py` | 72 | The datetime constructor creates a valid literal UTC timestamp. The lock validator rejects the fixture lock. |
| `python:S5778` | `test/interoperability/test_unit_plugins.py` | 220, 223, 233, 235 | The ZIP helper writes bounded byte strings and ordinary member metadata into an open BytesIO archive. The Catalog decoder applies the tested member policy and raises the expected ValueError. |
| `python:S5778` | `test/interoperability/test_unit_plugins.py` | 243 | The ZIP helper creates the same valid fixture in each iteration. The patches change only the Catalog decoder's bounds. The decoder is the call that raises the expected ValueError. |
| `python:S5778` | `test/interoperability/test_unit_plugins.py` | 269, 275 | Result is a plain dataclass that stores the synthetic command output. Its constructor and any fixture JSON serialization are separate from the protocol validation that raises the expected exception. |
| `python:S5778` | `test/interoperability/test_unit_plugins.py` | 330 | The tar helper writes the same valid regular-file fixture used by the positive check. The unpacker performs the expected-file comparison and rejects the mismatched inventory. |
| `python:S5778` | `test/interoperability/test_unit_publication_replay.py` | 66 | The encoding helper serializes a synthetic document from fixed entries. The inventory validator raises the expected assertion. |
| `python:S5778` | `test/interoperability/test_unit_runner.py` | 196, 198, 200 | Result is a plain dataclass that stores the synthetic command output. Its constructor and any fixture JSON serialization are separate from the protocol validation that raises the expected exception. |
| `python:S5778` | `test/interoperability/test_unit_skills.py` | 116, 119, 124 | Result is a plain dataclass that stores the synthetic command output. Its constructor and any fixture JSON serialization are separate from the protocol validation that raises the expected exception. |
| `python:S5778` | `test/interoperability/test_unit_skills.py` | 183 | The RuntimeError constructor creates a value for the simulated Git failure. The refusal checker raises the asserted AssertionError. |
| `python:S5778` | `test/interoperability/test_unit_spire_renewal.py` | 75 | Base64 encoding builds the fixture binding and the token helper assembles fixed ASCII fragments. The update function validates the staged binding and raises the expected ValueError. |
| `python:S5778` | `test/interoperability/test_unit_spire_renewal.py` | 103, 196 | The token helper serializes plain fixture claims and assembles a string. The renewal function validates the claims and retained binding and raises the expected ValueError. |
| `python:S5778` | `test/langgraph/test_unit_agent.py` | 226, 266, 274, 282, 300, 307, 311 | The tools method registers fixed tool definitions. The selected tool invocation runs the tested branch and raises DemoError. |
| `python:S5778` | `test/langgraph/test_unit_agent.py` | 241, 388, 407 | The constructor uses the valid default page budget. Its separate invalid-page-budget error cannot satisfy the run's expected diagnostic. |
| `python:S5778` | `test/langgraph/test_unit_agent.py` | 290, 294 | The fixture uses the valid default page budget and creates the fixed tool definitions. Running the selected tool is the operation that raises the matched response error. |
| `python:S5778` | `test/langgraph/test_unit_agent.py` | 316, 325, 332 | The model and API helpers construct local fixtures. The discovery constructor uses the valid default page budget. The awaited agent run raises the matched failure. |
| `python:S5778` | `test/langgraph/test_unit_agent.py` | 368 | The API helper creates the mock discovery endpoints. The DiscoveryTools constructor checks the deliberately invalid budget and raises DemoError. |
| `python:S5778` | `test/langgraph/test_unit_agent.py` | 416 | The model constructor initializes in-memory call state. The agent run raises the matched graph limit diagnostic. |
| `python:S5778` | `test/langgraph/test_unit_ard.py` | 727, 752 | The typed Service and Settings containers perform Pydantic shape checks. Only the ARDClient constructor raises ARDError for the disallowed endpoint configuration. |
| `python:S5778` | `test/langgraph/test_unit_ard.py` | 820 | The scripted model constructor initializes its input. The agent run performs the recommendation check and raises the matched ARDError. |
| `python:S5778` | `test/langgraph/test_unit_ard.py` | 882 | The ARDTools dataclass stores the supplied client and initializes local containers. The agent run raises the expected ARDError. |
| `python:S5778` | `test/langgraph/test_unit_benchmark.py` | 116 | Calling the async episode function creates a coroutine. The body runs inside asyncio.run, where it raises the matched boundary error. |
| `python:S5778` | `test/langgraph/test_unit_model_evaluation.py` | 26 | The result helper builds a recommendation dictionary from the supplied identifiers. The classifier raises the matched unbound-result error. |
| `python:S5778` | `test/mcp-scanner/test_unit_campaign.py` | 46 | The body deliberately raises the matched startup error. The defer scope is part of the test because it must preserve that error through cleanup. |
| `python:S5778` | `test/mcp-scanner/test_unit_capture.py` | 38, 45 | The supplied fixtures contain JSON-compatible values that the encoder accepts. The capture parser rejects the serialized tool shape or item count, which the encoder does not inspect. |
| `python:S5778` | `test/mcp-scanner/test_unit_capture.py` | 59, 61 | The fixture helpers build and copy a plain tool dictionary with synthetic schema fields. The schema checker raises the expected ValueError. |
| `python:S5778` | `test/mcp-scanner/test_unit_receiver_fuzz.py` | 23 | The event helper serializes the fixture rows as newline-delimited JSON. The baseline validator rejects the resulting sequence. |
| `python:S5778` | `test/monitoring/test_unit_helm.py` | 34, 44, 52, 61, 81, 108 | The options helper merges fixture values into an argparse Namespace. The Helm command runner is the call that raises the expected exception. |
| `python:S5778` | `test/packaging/test_functional_local_auth.py` | 30 | The argument expressions copy an existing argparse Namespace and a fixture path. The initializer performs the symlink check and raises the matched error. |
| `python:S5778` | `test/packaging/test_functional_property.py` | 89 | The settings helper validates its fixed, valid defaults. The selected fault only affects the simulated Go process, and the execution check raises after reading its output. |
| `python:S5778` | `test/packaging/test_functional_versioning.py` | 309 | The executable lookup resolves a literal program name or returns None. The installer performs the stale-lock check and supplies the expected ValueError. |
| `python:S5778` | `test/packaging/test_unit_completion.py` | 74, 78, 80, 89, 116, 143, 145 | The fixture helper serializes test event dictionaries. The completion or discovery checker raises the matched RuntimeError after reading those events. |
| `python:S5778` | `test/packaging/test_unit_dead_code.py` | 52, 85 | The fixture contains only ordinary JSON values. Serialization succeeds before the parser rejects fields that violate the findings or exceptions contract. |
| `python:S5778` | `test/packaging/test_unit_go_licenses.py` | 26, 28 | The Rapid fixture helper returns a plain module record. The dependency policy checker raises the matched ValueError. |
| `python:S5778` | `test/packaging/test_unit_go_licenses.py` | 43 | String replacement only prepares synthetic license report text. The report checker raises the unapproved-license error. |
| `python:S5778` | `test/packaging/test_unit_local_auth.py` | 103, 114 | The Path constructor wraps a fixed fixture path. The preflight checks raise the matched image or port diagnostic. |
| `python:S5778` | `test/packaging/test_unit_local_auth.py` | 179 | The mock constructor stores the permanent failure for a later call. The wait loop must invoke the mock and propagate its RuntimeError. |
| `python:S5778` | `test/packaging/test_unit_packaging.py` | 45 | The settings helper returns a fixed image inspection dictionary. The image settings checker raises the expected validation error. |
| `python:S5778` | `test/packaging/test_unit_property.py` | 61, 63, 65 | The fixture builder serializes a fixed event sequence, with the selected terminal status or diagnostic string. The event validator raises the matched coverage error. |
| `python:S5778` | `test/packaging/test_unit_sonarqube_coverage.py` | 403, 415 | String replacement only constructs the malformed LCOV fixture. The LCOV parser raises the expected ValueError. |
| `python:S5778` | `test/packaging/test_unit_trivy.py` | 125, 138, 143 | The fixture helper returns a plain dictionary of synthetic metadata or inspection values. The Trivy check raises the expected validation error. |
| `python:S5778` | `test/packaging/test_unit_tutorial_credentials.py` | 82, 93, 113 | The arguments helper constructs an argparse Namespace from existing fixture paths and values. The credential conversion raises the expected ValueError. |
| `python:S5778` | `test/packaging/test_unit_ui.py` | 61 | The settings helper returns a fixed image inspection dictionary. The image settings checker raises the expected validation error. |
| `python:S5778` | `test/performance/test_functional_evidence.py` | 25 | The profile helper returns a fixed local workload dictionary. The workload runner or evidence validator is the call that can raise the expected runner Failure. |
| `python:S5778` | `test/performance/test_functional_scale.py` | 34 | The environment helper prepares the owned test environment. The plan collection operation raises the matched scale-plan Failure. |
| `python:S5778` | `test/performance/test_unit_benchmarks.py` | 38 | The report helper constructs a synthetic benchmark report from fixed values. The compatibility checker raises the matched environment discrepancy error. |
| `python:S5778` | `test/performance/test_unit_evidence.py` | 21, 42, 45, 55, 63, 67, 79, 83, 89, 121 | The profile helper returns a fixed local workload dictionary. The workload runner or evidence validator is the call that can raise the expected runner Failure. |
| `python:S5778` | `test/performance/test_unit_monitoring.py` | 134 | The samples helper copies fixture labels and builds sample dictionaries. The mock stores those samples for later calls, and the recovery validator raises the expected runner Failure. |
| `python:S5778` | `test/performance/test_unit_scale.py` | 45 | The mock constructors store inert fixture inputs or responses. The operation under test is the call that can raise the expected runner Failure. |
| `python:S5778` | `test/performance/test_unit_scenarios.py` | 27 | The mock constructors store inert fixture inputs or responses. The operation under test is the call that can raise the expected runner Failure. |
| `python:S5778` | `test/pgbouncer/test_unit_runner.py` | 35 | The event helper serializes the fixture result rows. The test-completion check supplies the missing-case RuntimeError. |
| `python:S5778` | `test/pgbouncer/test_unit_runner.py` | 74, 83, 87, 122 | The fixture contains serializable strings, lists and dictionaries. The held-evidence validator rejects the decoded identifiers, process records, outbox evidence or listener origins. |
| `python:S5778` | `test/sdk/python/tests/test_functional_transport.py` | 224, 325 | The assertion after the context requires the exact invalid_configuration code. Only Config's initial validation issues that code, before construction reaches the client or its HTTP operation. |
| `python:S5778` | `test/sdk/python/tests/test_functional_transport.py` | 348 | With the existing client supplied, the generated API constructor only stores the client reference. The invoked API method provides the expected validation or response error. |
| `python:S5778` | `test/sdk/python/tests/test_unit_client.py` | 214 | Config validates the fixed origin and budgets. The HTTP boundary loads the CA file and supplies the specific invalid-TLS-configuration error asserted below the context. |
| `python:S5778` | `test/sdk/python/tests/test_unit_client.py` | 368, 720, 727 | With the existing client supplied, the generated API constructor only stores the client reference. The invoked API method provides the expected validation or response error. |
| `python:S5778` | `test/sdk/test_unit_python_runner.py` | 103 | The dictionary view only filters the prepared runtime receipt. The runtime validation raises the matched missing-qualification error. |
| `python:S5778` | `test/sdk/test_unit_runner.py` | 173 | String replacement creates the modified template fixture. The template validator raises the matched response-body error. |
| `python:S5778` | `test/search-relevance/test_unit_comparison.py` | 218 | The signal lookup returns the installed callback. Invoking that callback is the operation that raises the matched KeyboardInterrupt. |
| `python:S5778` | `test/search-relevance/test_unit_comparison.py` | 259 | The dictionary and path constructors prepare fixed fixture arguments. The qualification routine raises the matched single/batch or parity error. |
| `python:S5778` | `test/search-relevance/test_unit_runner.py` | 54 | The signal callback defers the interrupt while the cleanup scope is active. The body raises the matched cleanup error, and the assertion verifies that the scope preserves it. |
| `python:S5778` | `test/search-relevance/test_unit_runner.py` | 238 | The path resolution supplies a filename inside the temporary fixture. Constructing the nonfinite float is deliberate, and the report writer raises the expected JSON value error. |

## Accepted Medium maintainability findings December 6, 2026

This review covers 24 findings at commit `cfa975ff39d82554ed1ce3187cd85a91dd7eaafc`. Apply **Accepted** for the listed occurrences. Recheck the rationale when the owning code or contract changes.

| Rule | File | Line | Reason for Accepted |
| --- | --- | --- | --- |
| `go:S1192` | `cmd/catalogctl/main.go` | 181 | Keep each command's help beside its flag declaration. The repeated prose does not encode a receipt or wire identity. |
| `go:S1192` | `internal/platform/database/restore_verify.go` | 116 | The inline SQL phrase exposes the trigger timing and event set beside the independent restore inventory entry. |
| `go:S1192` | `internal/platform/database/restore_verify.go` | 118 | The inline SQL phrase exposes the trigger timing and event set beside the independent restore inventory entry. |
| `go:S1192` | `internal/platform/database/restore_verify.go` | 125 | The inline SQL phrase exposes the trigger timing and event set beside the independent restore inventory entry. |
| `go:S1192` | `internal/platform/database/restore_verify.go` | 156 | The inline SQL phrase exposes the trigger timing and event set beside the independent restore inventory entry. |
| `javascript:S7721` | `catalog-ui/scripts/local-password-journey.mjs` | 150 | Keep the login helper beside the owned password journey that sets up the browser and verifies access. |
| `javascript:S7721` | `catalog-ui/scripts/local-password-journey.mjs` | 161 | Keep the browser Control API helper scoped to the password journey and its owned requests. |
| `javascript:S7721` | `catalog-ui/scripts/local-password-journey.mjs` | 185 | Keep the Reader grant helper in the journey that verifies the resulting access through the browser. |
| `javascript:S7785` | `catalog-ui/scripts/mutation.mjs` | 266 | The guarded mutation CLI handles errors and exit status at its entry point. Its Promise handler keeps module imports synchronous. |
| `javascript:S7785` | `test/validation/runner.mjs` | 212 | The direct-run guard and Promise handler keep validation commands, typed exit codes and error reporting local to the CLI entry point. |
| `python:S1066` | `examples/langgraph/ard_client.py` | 106 | The outer HTTPS check and inner loopback exception read as two distinct stages of the endpoint policy. |
| `python:S1192` | `test/monitoring/queries.py` | 62 | The promtool notation is sample data and is easiest to compare with the neighboring time series inline. |
| `python:S1192` | `test/sdk/rust_runner.py` | 101 | Cargo.toml is the standard filename. The name is recognizable inline across distinct manifests and package member checks. |
| `python:S5843` | `test/monitoring/helm.py` | 20 | The SemVer expression keeps release and prerelease numbering rules and build metadata syntax explicit. |
| `python:S5843` | `test/packaging/sonarqube.py` | 175 | The LCOV expression lists the allowed record forms and keeps line and branch counter syntax explicit. |
| `python:S7483` | `examples/langgraph/agent.py` | 253 | The Catalog example validates the caller-selected budget, applies it around the graph invocation and translates timeout to a typed result. |
| `python:S7483` | `examples/langgraph/ard_agent.py` | 125 | The ARD example validates the caller-selected budget and owns the graph invocation timeout and typed result. |
| `python:S7483` | `sdk/python/src/catalog_sdk/transport.py` | 161 | The exchange applies the remaining caller budget after credential preparation and retains response status and request ID on a timeout. |
| `typescript:S5843` | `catalog-ui/src/views/code-document.ts` | 16 | The token expression keeps original JSON number and string spellings for display. It follows JSON validation and uses a bounded source length. |
| `typescript:S5843` | `extensions/vscode/src/mcp.ts` | 81 | The expression shows the reserved environment variable names and prefixes together at the input boundary. |
| `typescript:S5843` | `extensions/vscode/src/packages.ts` | 170 | The OCI reference expression shows the host and repository grammar alongside the required SHA-256 digest. The input length is bounded. |
| `typescript:S6481` | `catalog-ui/src/views/audit-handoff.tsx` | 77 | Revisit memoization if profiling shows avoidable consumer renders. The provider updates pending handoffs and callbacks with the current policy key. |
| `typescript:S6481` | `catalog-ui/src/views/operation-context.tsx` | 69 | Revisit memoization if profiling shows avoidable consumer renders. The current acknowledgment callback binds receipts to the active scope. |
| `typescript:S7721` | `catalog-ui/src/views/artwork.ts` | 119 | Keep the asset validator inside artwork preparation, beside field-path handling and removal of sealed backend facts. |
