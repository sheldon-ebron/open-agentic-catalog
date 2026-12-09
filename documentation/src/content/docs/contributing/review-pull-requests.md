---
title: Review and merge pull requests
description: Review a Catalog pull request, select local tests, compare coverage, and approve a verified revision.
---

Review a pull request (PR) against its intended outcome. Use the checklists to inspect the change, gather test evidence, and decide whether to approve. [Contribution workflow](../../../../../CONTRIBUTING.md).

## 1. Read the PR and check out the code

1. Read the PR description, linked issue, and open review threads on GitHub. Note the target branch and the expected outcome.
2. Open **Files changed**. Trace the changed workflow and inspect modified scripts, installers, and workflow steps before running them.
3. Run `git status --short` and use a separate checkout if you have local changes. With the GitHub CLI (`gh`) installed and signed in, replace `123` with the PR number. Record the commit from `git log` and compare it with the PR head on GitHub.

```sh
gh pr checkout 123
git log -1
```

### Review checklist

Use the items that apply to the change.

- [ ] The changed workflow achieves the issue's expected outcome through its normal entry point.
- [ ] Existing callers and stored records still work. Check affected API responses, CLI or client behavior, and supported upgrades.
- [ ] The server allows authorized actions and denies unauthorized ones. Check cross-tenant access and details disclosed in errors where relevant.
- [ ] Unit tests exercise changed logic and edge cases. For a bug fix, confirm the regression test catches the original failure. Run it against the pre-fix code when feasible.
- [ ] Functional tests use the affected API, database, process, or browser. Their assertions check success, relevant failures or denials, and the resulting state.
- [ ] Affected manuals, examples, defaults, deployment instructions, OpenAPI, and generated clients agree with the implementation.

If you find a suspected vulnerability, use the project's reporting process before sharing details in public review comments. [Report a vulnerability](../../../../../SECURITY.md).

## 2. Run the checks that fit the change

Run Make from the repository root. For application Go code or tests, run the two commands below separately. The first checks isolated units and coverage floors. The second runs source checks and broad Go regression, race, coverage, and build checks. For other changes, start with `make check`. [Test setup](testing.md#start-here).

```sh
make coverage-unit
make check verify
```

| What the PR affects | Additional checks |
| --- | --- |
| HTTP contract | Run `make api-contract-check` and `make release-api-check`. Check affected bindings with `make client-go-check`, `make ui-client-check`, or the SDK checks below. |
| SQL, migrations, roles, or transaction behavior | Run `make test-integration` with real PostgreSQL, or `make coverage-postgres-check` to enforce the repository coverage floor. For changes affecting a supported upgrade, run the release comparison and retained-data checks. [Upgrade tests](testing.md#upgrade-from-the-supported-v012-release). |
| CLI, authentication, or durable behavior across processes | Rebuild and exercise the CLI as described below. Run `make test-process-postgres` for the real CLI, API, and worker with PostgreSQL. Use `make test-functional-oidc` for the packaged issuer profile and `make test-ui-oidc` for user sign-in where affected. |
| Container behavior or Compose configuration | Run `make test-functional` for the packaged API profiles. `make check` already includes `compose-check` for configuration. |
| Browser UI or sign-in | Set up with `make ui-install` and `make ui-browser-install`, then run `make test-ui`. Use `make test-ui-compose` for packaged browser workflows and `make test-ui-oidc` for login with the local issuer. Add `make ui-visual` when appearance changes. [Browser test selection](testing.md#select-local-and-packaged-browser-gates). |
| Federation or HTTP MCP | Run `make test-federation-peers` for federation between local Catalogs, or `make test-mcp-http` for authenticated MCP tool workflows. |
| Helm | Run `make helm-check` for chart validation, or select an applicable live Minikube scenario below. The live scenarios include chart checks. |
| SDK or VS Code client | Run the affected SDK qualification and extension checks below. |
| Python test tooling | Run `make test-tooling-unit` on its own. Also run the affected harness if its execution or cleanup changed. |
| Search, worker, or system performance | Reproduce the affected workload and compare it with the target branch. Use `make test-load-smoke` for a short search diagnostic. [Performance test selection](../guides/performance-and-monitoring.md). |
| Documentation | Run `make docs-check` during editing and `make check` for final source verification. For published content or site tooling, also run `make docs-site-check` after `make docs-install`. [Documentation checks](documentation.mdx#verify-a-documentation-change). |

Use synthetic data, local peers, and disposable fixtures. Select an additional scenario when the PR changes recovery behavior or a standards adapter. Run service-backed and browser suites sequentially when they share local resources. [Test boundaries](testing.md#test-boundaries), [Make target map](make-targets.md).

### Full local verification checklist

Use this checklist for a full application and client review. For a focused PR, select checks by the affected components in the table above. Run the direct suites and local workflow jobs against the same reviewed revision. Reuse passing results where an aggregate target already ran the same suite against those inputs.

- [ ] Run `make coverage-unit`, `make check verify`, `make test-tooling-unit`, and `make test-ui` for lint, isolated units, regression, and local browser journeys. Run the isolated targets in their own Make invocations.
- [ ] Build and test the disposable Compose stacks with `make test-functional` and `make test-ui-compose`. Verify readiness, an authenticated read, the changed workflow, and cleanup. Add `make test-ui-oidc` for sign-in or refresh changes and a live Helm scenario for affected chart deployments. [Compose walkthrough](#exercise-a-workflow-in-compose), [Helm scenarios](#deploy-with-helm-in-minikube).
- [ ] Build `catalogctl`, exercise the changed command with a local Catalog, and test the real CLI/API/worker flow against PostgreSQL. Run `make coverage-postgres-check` for the separate repository suite and coverage floor. [CLI checks](#build-and-test-the-cli).
- [ ] Rebuild and test the Go, Python, TypeScript, and Rust SDKs with `make sdk-check SDK_LANGUAGE=all`. Exercise the changed workflow through the affected clients that expose it. [SDK and editor checks](#rebuild-sdks-and-the-vs-code-extension).
- [ ] Build the matching TypeScript SDK package and qualify the VS Code extension with `make vscode-check` and `make test-vscode`. Check the tested VSIX identity.
- [ ] Run the local `act` lint and unit jobs and the additional workflow jobs that match the PR. Verify each job's result, reports, and cleanup. [Local workflow checks](#rehearse-github-actions-locally).
- [ ] Compare unit and functional coverage separately against the target commit. Check the existing floors and report any gaps. [Coverage procedure](#compare-unit-and-functional-coverage).

### Compare unit and functional coverage

For PRs affecting covered code or test selection, compare unit and functional coverage separately. **A drop in either unit or functional coverage blocks merge**, even when a combined report or coverage floor passes. Record the PR head and target commit. Run the same gates with matching tools, fixtures, and coverage settings. Save each run's results before another run overwrites them. Compare aggregate and affected-component coverage where reported.

- For isolated Go units, compare the `coverage/unit.out` profiles and the summaries from `make coverage-unit`.
- For the broad local Go suite, compare `coverage/default.out` from `make coverage-profile` or the `verify` coverage gate. This profile includes units and local functional tests, so also check which behaviors the functional assertions exercise. Compare the PostgreSQL and process profiles where applicable.
- For frontend units, compare the `make ui-coverage` reports. Compare separately measured browser or packaged API coverage within the same profile or scenario. For suites without a numeric report, compare which workflows and outcomes their assertions cover.

When you need all Go coverage profiles, run `make coverage-full` alone and reuse its passing constituent suites for the same revision. Keep `make check verify` for source, race, conformance, and binary checks.

Use successful reports for the recorded revisions. A failed gate can leave an older report on disk. Inspect uncovered paths in changed code and check that deleted or rewritten tests preserve assertions for behavior the PR keeps. Resolve coverage drops and missing evidence before approval. [Coverage accounting](testing.md#coverage-accounting).

### Exercise a workflow in Compose

Use `make test-functional` for the packaged API profiles and `make test-ui-compose` for packaged browser workflows. By default these targets build their own images and run in disposable stacks. Check the workflow results and cleanup. For the manual example below, start Docker and use a development stack you can safely change. `compose-up` rebuilds the images and runs migrations against that project's database. The example uses the default loopback ports and development identities. If those resources are in use, select a separate project, free ports, and a non-overlapping subnet, or use the automated targets. [Compose setup](../guides/local-development.mdx#compose-settings-and-packaged-checks), [workflow variables](../reference/configuration.mdx#workflow-only-variables).

```sh
make compose-up LOCAL_UI=on
make compose-ps LOCAL_UI=on
curl -fsS http://127.0.0.1:8080/readyz
curl -fsS -H 'Authorization: Bearer local-admin' http://127.0.0.1:8080/api/v1/capabilities
```

Open `http://127.0.0.1:4180/catalog` and choose a development identity. Use disposable records to exercise the changed workflow and a relevant failure or denial. Verify the resulting state. For a CLI change, run the [CLI smoke check](#build-and-test-the-cli) while the stack is running. Stop the stack with the same project and options used to start it.

```sh
make compose-stop LOCAL_UI=on
```

`compose-stop` keeps PostgreSQL data. For a disposable manual stack, follow the cleanup procedure and verify the selected project and volumes before any reset. [Stop and clean up local runs](../guides/local-development.mdx#stop-and-clean-up-local-runs).

### Build and test the CLI

Build the binaries from the reviewed checkout. If `make check verify` already built them for that revision, use those binaries. Check the CLI version and run an authenticated read against your local development Catalog. The example uses the Compose walkthrough's default address and synthetic development identity. Adjust the loopback port if you selected a different one. [Binary setup](../reference/commands.md#obtain-and-invoke-the-binaries), [remote CLI reads](../reference/commands.md#remote-catalog-reads).

```sh
make build
./bin/catalogctl version
CATALOG_REMOTE_TOKEN_FILE= CATALOG_REMOTE_TOKEN=local-admin \
  ./bin/catalogctl remote capabilities --base-url http://127.0.0.1:8080
```

Exercise the affected command with disposable inputs. Check its output, exit status, relevant refusals, and resulting state. For compiled CLI, API, and worker tests on disposable PostgreSQL, run `make test-process-postgres` or the instrumented `make coverage-process-postgres-profile`. For CLI login or refresh changes, run `make test-ui-oidc` with the local issuer. [CLI authentication tests](testing.md#human-cli-authentication-tests).

### Deploy with Helm in Minikube

For a live chart test, use Linux amd64 with Docker, the pinned Minikube tools and images, Helm, and compatible kubectl. Check host capacity for the selected scenario. [Minikube prerequisites](../operations/deployment.mdx#maintained-local-minikube-verification).

```sh
make test-minikube
```

The target builds the Catalog image and installs the Helm chart in a disposable cluster. Check migration, readiness, the API smoke workflow, retained state after Pod replacement, and cleanup.

- `make test-minikube-ui` tests the packaged UI and shared sessions.
- `make test-minikube-replicas` tests replicas and recovery.
- `make test-minikube-peers` tests federation across two Helm releases.
- `make test-minikube-upgrade` tests rollout order and recovery with builds from the same source. Use `make test-minikube-release-upgrade` for the published predecessor. [Supported-release upgrade checks](testing.md#upgrade-from-the-supported-v012-release).

### Rebuild SDKs and the VS Code extension

Install the prerequisites, including `uv` for Python. Run each target separately. To check one SDK, replace `all` with `go`, `python`, `typescript`, or `rust`. `sdk-check` builds and tests packages, checks generated code, and exercises units, transports, and package consumers. Use its qualification report to identify the tested package. [SDK setup and qualification](testing.md#combined-sdk-qualification).

```sh
make sdk-tools-install SDK_LANGUAGE=all
make sdk-check SDK_LANGUAGE=all
```

If the PR changes a workflow exposed by an SDK, exercise it through each affected client using the installed package and a local Catalog fixture. Check the expected result and relevant refusal. Compare the SDK's own coverage scope when it has a maintained report.

For VS Code, build the TypeScript SDK archive that matches the extension's lock. If you already ran `sdk-check`, save the tested archive, manifest, and qualification report first. The separate packaging step replaces the TypeScript manifest and clears its qualification report from the artifact directory. Run these commands separately. [Extension setup and requirements](testing.md#run-the-extension-checks), [SDK lock updates for intentional changes](build-and-release.md#refresh-the-local-sdk-lock).

```sh
make sdk-tools-install SDK_LANGUAGE=typescript
make sdk-package SDK_LANGUAGE=typescript
make vscode-tools-install
make vscode-check
make test-vscode
```

`vscode-check` runs types, lint, and isolated units. `test-vscode` builds a Visual Studio Code extension package (VSIX) and tests it in an installed editor against local fixtures. Check the artifact identity in the result. For a separate local packaging step, use `make vscode-package`.

### Rehearse GitHub Actions locally

Include `act` runs in a full local review. When hosted Actions is unavailable, run the supported local jobs that cover the PR. `workflow-local-list` works before setup. To run jobs, use Linux amd64, Python 3.12, Docker with Buildx and a local Unix socket, a non-root account, and at least 8 GiB of free disk. Run each job separately from a clean, committed checkout. See `test/ci/README.md` for runner setup.

```sh
make workflow-local-list
make workflow-local-tools-install
make workflow-local-lint
make workflow-local-unit
```

| If the PR affects | Run |
| --- | --- |
| Frontend | `make workflow-local-ui` |
| Published manual or docs tooling | `make workflow-local-docs` |
| Helm charts | `make workflow-local-charts` |
| Backend or UI image | `make workflow-local-image`. Set `WORKFLOW_LOCAL_PRODUCT=ui` for the UI image. |
| Source security or UI dependencies | `make workflow-local-security` |
| PostgreSQL integration | `make workflow-local-postgres` |

Check execution, reports, and cleanup in `output/artifacts/workflows/<run-id>/run.json`. Use the direct suites for the CLI, SDK, VS Code, and runtime checks in the full checklist. Report which workflow jobs ran and which still need evidence. [GitHub Actions selections](testing.md#github-actions).

## 3. Handle conflicts or a rebase

If GitHub reports conflicts or requires an updated branch, ask the author to update the PR against its target. Request the new commit and test results. Review conflict resolutions and rerun affected checks before approving.

If you own the PR branch, check it out, confirm the working tree is clean, and configure commit signing. This example fetches from `origin` and rebases onto its `main`. For a fork, use the remote and branch that correspond to the PR's target.

```sh
git fetch origin
git rebase --gpg-sign origin/main
```

Resolve conflicts by preserving the PR's intent and the target's fixes. Stage the resolved files and run `git rebase --continue`. Use `git rebase --abort` to return to the original branch state when you need to stop.

Rerun the affected tests before pushing to the PR's head branch. For a history-rewriting push, use `--force-with-lease=<ref>:<sha>` with the PR branch ref and the remote commit you accounted for. If Git rejects the lease, inspect the remote changes before retrying. [Contribution workflow](../../../../../CONTRIBUTING.md).

## 4. Leave a review and merge

Report the tested commit, commands, results, and reasons for any failed or unrun checks. Include the target commit and separate coverage results when applicable. For each blocker, cite the file and explain how the issue appears and what should happen. Put blockers first. Keep raw logs under ignored `output/` and share redacted summaries.

### Before approving

- [ ] The PR head and target match the reviewed revisions. Review intervening changes and refresh affected results if either moved.
- [ ] Selected checks passed for the reviewed revision, including fixture cleanup. Blocking findings are resolved.
- [ ] Where coverage comparisons apply, unit and functional coverage each meet the floors and hold steady or improve against the target.

Approve on GitHub once the review checks pass.

### Merge checklist

- [ ] The target branch is correct and GitHub shows the required approvals and status checks.
- [ ] A reviewer with merge permission merges the reviewed revision using the configured method or queue.
- [ ] GitHub confirms the merge completed. Check the linked issues expected to close.

If the PR enters a queue or waits for auto-merge, check its final state before marking it merged.

After a merge into `main`, update your clean local checkout. The example assumes local `main` tracks the repository that received the merge.

```sh
git switch main
git pull --ff-only
```

## Prompts for an AI agent

Copy a prompt and replace `[PR number]`. Ask your agent to use the `pr-review` skill in `.agents/skills/pr-review/SKILL.md`. Specify any edits, GitHub review submission, push, or merge you want it to perform.

### Review code, tests, coverage, and documentation

```text wrap
Review PR [PR number] against its linked issue and review threads. Check compatibility, permissions, retained data, and affected docs and contracts. Evaluate the unit and functional assertions and run the relevant checks. Compare each coverage scope with the target commit under matching settings. Flag coverage drops as blockers and report missing evidence. Include file locations, commands, and the tested revision. Leave edits and GitHub actions to me.
```

### Run the full local verification

```text wrap
Run the full local verification checklist for PR [PR number]. Rebuild the Compose images and test the packaged API and browser workflows. Run all applicable linters, units, regression checks, and coverage comparisons. Rebuild and test catalogctl, all four SDKs, and the installed VS Code extension. Use the actual clients to exercise the changed workflow against local fixtures. Run the local act lint and unit jobs plus the other relevant workflow jobs. Preserve existing deployments and data. Report the tested commit, commands, results, cleanup, and any unverified checks.
```

### Rebuild and test the CLI

```text wrap
Build catalogctl from PR [PR number] and verify its version. Against an owned local Catalog, check an authenticated API read and exercise the changed CLI command with disposable inputs. Check output, exit status, relevant refusals, and resulting state. Run make test-process-postgres or its coverage profile. Use make test-ui-oidc if sign-in or token refresh changed. Report the revision, commands, results, and cleanup.
```

### Test Helm and Minikube

```text wrap
Test the Helm changes in PR [PR number]. Select the Minikube scenario that exercises the change, starting with make test-minikube for a basic chart deployment. Check migrations, readiness, the API smoke workflow, and fixture cleanup. Report the tested revision, selected scenarios, and the first failing step for any failure.
```

### Rebuild and test SDKs

```text wrap
Rebuild and test the SDKs affected by PR [PR number]. Use make sdk-check with SDK_LANGUAGE set to the affected language or all. Verify units, local transports, and installed-package consumers. Report the result and package identity for each language, including any checks that could not run.
```

### Rebuild and test VS Code

```text wrap
Rebuild and test the VS Code extension for PR [PR number]. Save existing SDK qualification results before preparing the TypeScript archive for the extension's lock. Run make vscode-check and make test-vscode separately. Verify that the installed-editor run used the rebuilt VSIX. Report the unit, transport, installed-host, and cleanup results.
```

### Rehearse workflow jobs

```text wrap
Run the local act jobs for PR [PR number]. List them with make workflow-local-list. For a full pass run make workflow-local-lint and make workflow-local-unit, then select the UI, docs, chart, image, security, and PostgreSQL jobs relevant to the diff. Run jobs separately against the clean reviewed commit. Inspect execution, reports, and cleanup. Report which hosted checks still need evidence.
```

### Rebase your PR branch

```text wrap
Rebase my local branch for PR [PR number] onto its latest target. Preserve existing work and the target branch's fixes. Sign rewritten commits. Ask me about conflicts where the intended behavior is unclear. Rerun affected checks and give me the new commit and results. Leave the push to me.
```

### Check merge readiness

```text wrap
Check whether PR [PR number] is ready to merge. Compare the current head and target with the tested revisions. Verify that required reviews and checks are complete, unit and functional coverage each hold steady or improve, and blockers are resolved. Report any missing evidence and your recommendation. Leave approval and merge to me.
```
