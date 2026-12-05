# Reviewed SonarQube findings

This record preserves the evidence for individual issue decisions across SonarQube instances. The reviewed source is commit `3a6d19828676e14bf815ba91946fcdc4c7e374f0`. Paths and lines refer to that revision.

On a fresh instance, run `make sonarqube-scan` and find each occurrence by rule, path and source context. Compare the current code and its callers with the evidence below. Apply **False positive** in the issue's status menu and include the reason. Review any changed or ambiguous occurrence before changing its status. See the [Catalog review procedure](README.md#review-a-suspected-false-positive).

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
