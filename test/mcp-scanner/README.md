# Offline MCP Scanner qualification

This harness owns the optional [saved-capture example](../../examples/mcp-scanner/README.md) and its offline scanner runner. The separate [signed-webhook receiver](../../examples/mcp-scanner/receiver/README.md) uses that runner. Neither is a Catalog runtime dependency.

Qualify the connection with the native scanner controls and complete Compose campaign. Receiver tests with a scanner double qualify only their selected boundaries. Track scanner dependency findings separately: they do not prevent native functional qualification, but a successful integration run does not clear those findings.

## Setup and checks

Run these targets separately:

```sh
make mcp-scanner-tools-install
make mcp-scanner-check
```

Setup, checks and scans require a non-root Linux AMD64 host, Python 3.11 or later, Make and the local Unix Docker socket. Downloads occur only during setup. Tests require the installed image, a current source-bound receipt and the [shared development tools](../../documentation/src/content/docs/contributing/build-and-release.md#shared-development-tools).

The example guide explains the `mcp-scanner-scan` inputs, limits, report fields and exit statuses. All three targets bypass workflow env files. Scan inputs pass literally through target-scoped environment variables. The runner gives Docker a separate environment without provider credentials, proxies or host Docker configuration.

`mcp-scanner-check` runs three distinct selections:

1. Pure capture, schema and report validation tests.
2. Owned subprocess doubles for process limits, failures, cleanup and file handling.
3. The pinned scanner's actual YARA controls inside network-disabled containers.

When Go uses an automatically downloaded toolchain, select its native binary before the check:

```sh
export PATH="$(go env GOROOT)/bin:$PATH"
```

The receiver fuzz calibrations use the Go executable on PATH with `GOTOOLCHAIN=local` and network access disabled. The host launcher alone can select an older local compiler in those temporary modules.

The third selection verifies real benign, description-only and parameter-only outcomes. It also tests pagination, empty work, invalid rules and timeout cleanup. The scanner command must reject the entire capture if the second tool has an invalid schema or an unsupported dialect. Test-only YARA failures exercise the worker's serialized output. A partial scan must retain findings from the successful check and identify the failed check. Both partial and failed reports map to exit status 2.

Ordinary `make test-tooling-unit PYTHON_UNIT_DIRS=mcp-scanner` runs only isolated tests. It uses the shared development environment's existing JSON Schema validator. These units do not import MCP Scanner, start subprocesses, access Docker or require a database.

The tagged Go functional wrapper runs the subprocess tests. Native scanner tests run only when `CATALOG_TEST_MCP_SCANNER=1`. An unselected native suite is skipped, not qualified. The explicit check target selects it and fails when installation is missing or stale.

## Signed-webhook receiver checks

Run these separate targets after `make sdk-tools-install SDK_LANGUAGE=go` and shared development-tool setup:

```sh
make mcp-scanner-receiver-check
make test-mcp-scanner-receiver
```

The first target checks the independent Go module, copied signature verifier, SDK, licenses, isolated units and local MCP/TLS behavior. It checks real MCP SDK JSON and finite SSE responses. It rejects redirects, wrong credentials, invalid trust, malformed pages and excessive work. It permits metadata reads and session setup/cleanup only.

Local process tests run a Python child at the receiver's exact stdout and stderr limits and one byte over. They check the child exit status, the receiver's error code and the worker's retry decision.

The second target starts one owned PostgreSQL container. It creates a dedicated receiver database/account and builds the receiver binary. Tests use controlled HTTPS Catalog responses, a real MCP SDK peer and an explicit Python scanner executable double. They verify durable acceptance, bounded storage, reconciliation, report bindings, failure handling and restart recovery. Cleanup removes only the owned fixture.

The receiver must refuse initialization in a disposable database with the Catalog migration marker. In a separate receiver database, a changed namespace mapping must leave the original settings, stored scans and rendered reports intact.

The process test also checks what happens when the scanner exceeds its output limit. It reads back the receipt and the previous scan from PostgreSQL and checks that the receiver omits private scanner diagnostics from its command output.

The report recovery test runs `render` with two mapped Resources and no Catalog token or scanner process. It blocks the second Resource's metadata filename with a directory and verifies that the previous index survives the failed write. After removing the directory, it replaces the second Resource's native file with the first Resource's scan and reruns the command. It follows the recovered index to verify each release, capture time, native report and SHA-256.

These tests do not execute MCP Scanner or qualify YARA results. They do not run the full Catalog API/worker delivery workflow. The receiver guide documents private inputs, permissions and manual commands. Build the binary separately with `make mcp-scanner-receiver-build`.

The runner's `identity` command checks the existing installation receipt and prints only scanner/image and rules/configuration identities. It never installs tools or uploads package inventories.

## Complete Compose campaign

Run `make test-mcp-scanner-compose` after native scanner setup and checks. The [manual guide](../../documentation/src/content/docs/guides/mcp-scanner.mdx) owns operator setup and the isolated demonstration. The campaign exposes `prepare`, `start`, `test` and `stop` for bounded manual qualification.

The command prints its owned run directory. Exit status `0` requires all cases and cleanup to pass. Its `report.json` retains `completed`, `success`, `cleanup`, source/build identities and failure details. The `test` action cleans up automatically; use `stop --directory` for an unfinished run. This campaign does not leave a persistent receiver or UI running.

Run native checks and the campaign sequentially. Avoid concurrent container removal or retained-environment rebuilds during the campaign. Cleanup checks that every container present at preparation still exists.

This target builds the current backend and one inert MCP fixture. It owns one Compose project with an internal network. Application containers publish no ports. The receiver runs on the host and binds to that project's private bridge. This permits native network-disabled scanner execution without mounting a Docker socket into a container.

An owned host process binds three loopback TCP listeners for the API, receiver database and MCP peer. Targets come from inspected containers in the exact owned subnet. The relay validates project, service, network and address identity; discovered metadata never selects its targets. It preserves protocol bytes, permits 16 active connections per listener and cancels open streams during cleanup. This does not require Docker to publish ports on an internal bridge. Keep the internal network and loopback checks enabled; do not redirect the campaign to retained services.

The campaign uses real authoring, independent review, publication, worker delivery, current scoped reads and a separate receiver database/account. It requires native benign and finding reports, durable acceptance before restart, duplicate/stale delivery controls, unchanged sealed evidence and zero tool invocations. It checks incorrect credentials/trust, revoked access, a failed scanner process and a release published while the endpoint is disabled. The process-failure control exits without fabricating a YARA report; native analyzer-error controls remain in `mcp-scanner-check`.

For the benign and finding releases, the test matches the Catalog's HTTP 204 delivery to the receiver's completed receipt for the same event. The mapped MCP server serves `absolute_value` and `add_integers` on separate pages. Only the description of `add_integers` changes after startup reconciliation. The next published event must produce a fresh scan with the finding on that tool and a clean result for `absolute_value`. The test compares the rendered observation and scan file with the records saved in PostgreSQL.

The campaign takes the scanner runner offline after the receiver starts. The receiver must acknowledge the publication and a duplicate with HTTP 204. Starting a processor during the outage must leave the receipt pending without contacting MCP or recording a scan. Restoring the runner and repeating the same command must process that receipt. Another signed duplicate after completion must leave the receipt intact, and a fresh processor must leave the MCP request count and report unchanged.

Persistent reports and selected private scan evidence stay under ignored `output/review/mcp-scanner/`. Tests do not acquire a missing scanner or substitute an executable double for native qualification.

Cleanup stops the receiver before it copies final reports. It checks the resource ID and any referenced scan file and checksum before replacing evidence. Invalid evidence records a `report-evidence` failure and leaves private inputs available for repair. Cleanup still stops the owned relay and removes the project network. Thread and process creation register ownership before delivering a deferred stop signal. The single-threaded coordinator restores the child's original signal mask before execution. A failed process record stops and reaps the new child.

Cleanup removes only the owned project, processes, unique image tag and private inputs. It verifies that retained containers remain present. An unavailable container inventory fails cleanup and preserves private inputs. SIGTERM or Ctrl+C marks the run as interrupted and starts scoped cleanup.

Check `failureStage` in `report.json`. If it is `check-phase`, verify the command order. If it is `check-source`, prepare a fresh run from the current source. Only a scenario assertion sets `failedCase`. If cleanup also fails, `cleanupFailures` records those errors separately. Correct the cause and retry `stop` with the same run directory. Successful cleanup clears those errors and preserves the original failure.

The isolated campaign units run through the scanner's existing unit selection. Ordinary functional tests render Compose and execute the first-party HTTPS/MCP fixture and loopback relay. They check byte preservation, half-close, stream cancellation, process ownership and actual SIGTERM during thread/process registration. Separate CLI tests simulate Docker responses for failed cleanup and recovery. The functional tests require cached Go modules and Docker Compose, but do not install or execute MCP Scanner. The full campaign remains a separate explicit selection.

## Pins and lock maintenance

[pins.json](pins.json) fixes scanner 4.8.8, source revision, bundled-rule digest and the Python image digest. [requirements.in](requirements.in) names direct requirements. [constraints.txt](constraints.txt) retains previously approved exact security exceptions. [requirements.txt](requirements.txt) pins the complete wheel closure and hashes.

The installer enforces the ordinary 14-day release-age policy. Set `scannerAgeExceptionApproved` only for an explicitly reviewed exception to the selected release. The maintainer approved early adoption of the 4.8.8 PyPI wheel (SHA-256 `447fea3edcba17d88fb58a237d7cf0e2dc5e818febf03385e620268f0e6f40fb`) to resolve two High advisories. This approval applies only to that release. Reset the flag when selecting another release.

Use the uv version selected by the root `pyproject.toml` to regenerate the lock. The command in its header records the fixed cutoff and package-specific exceptions. Start from the repository root. Do not inherit registry credentials or user uv configuration. Review every changed version, wheel hash, release timestamp and dependency requirement before reinstalling.

The base image and pip 26.3 reuse earlier approved exact security exceptions. The lock also reuses certifi 2026.10.23 and filelock 4.2.9. The constraint file preserves earlier approvals for Pillow and setuptools if a future resolution needs them. Constraints do not add absent packages.

The rules hash covers a sorted array of filenames and SHA-256 file hashes. Its JSON encoding uses sorted keys, ASCII escapes and compact separators. Setup checks the wheel's actual rules against this independent source-derived pin. Runtime binds each report to the installed rules and image.

The scanner imports LiteLLM at startup, including for YARA-only scans. Scanner 4.8.8 permits the locked LiteLLM 1.103.10, which fixes the [proxy privilege escalation](https://github.com/advisories/GHSA-7hp6-4w63-5g45) and [credential-file disclosure](https://github.com/advisories/GHSA-g5ff-637f-6q2m). The example runs YARA offline without starting the proxy or passing provider credentials. Scan the complete image separately for operating-system and bundled package findings.

Keep [upstream notices](../../examples/mcp-scanner/NOTICE.md) with the example and installed distributions. The complete image has additional licenses; do not ship it as an Apache-only dependency bundle.

## Local files and cleanup

The ignored `.tools/installed.json` receipt binds the image, package inventory, rules and implementation fingerprint. Setup and scans use private temporary directories. Each scan checks exact container ownership before removal. An engine failure leaves cleanup unconfirmed and fails the scan.

The host validates capture structure and byte limits. The isolated worker validates JSON Schemas before importing the scanner. Report validation rejects mismatched identities, missing completion evidence and unexpected analyzers.

`make clean` includes this harness's `.tools/` directory. It does not remove Docker images or saved reports. Do not run cleanup while a scan or setup is active. Use the existing separate output-cleanup policy for reports under `output/review/`.

No target publishes images, uploads reports or changes retained Compose services. The current runtime platform is Linux AMD64; ARM64, Windows and macOS execution are not qualified.
