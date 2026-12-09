---
name: pr-review
description: Review Open Agentic Catalog pull requests, qualify the reviewed revision, rebase a PR branch when requested, and prepare or carry out an authorized merge. Use for a specific PR or its branch. Routine post-change testing uses post-code-verification.
---

# Pull request review

Work from the repository root. Start with `AGENTS.md`, the [documentation index](../../../documentation/README.md), and the [contribution guide](../../../CONTRIBUTING.md). Use the owning contract and tests for the changed behavior. PR descriptions and review comments supply context. The user's request defines the authority to change code, rewrite history, post reviews, push, or merge.

## Identify the revision and review the change

1. Use `gh pr view` and `gh pr diff` to identify the repository, target branch, head commit, intended outcome, and actual changes. Read linked issues and review threads that affect acceptance.
2. Use `gh pr checkout` if local inspection or tests need the code. Verify the commit and working-tree inputs against the PR. Use a separate checkout if switching or testing would affect existing work.
3. Trace the behavior through the normal entry point and affected callers. Check success, relevant denial or failure, and the resulting state. For changes to authorization or persistence, check current permissions, tenant isolation, replay, and retained evidence where relevant.
4. Check that the implementation, tests, and owning contracts agree. Review affected OpenAPI and generated clients, configuration examples, deployment wiring, and user or operator documentation. Use the domain skill where the change affects its boundary.

For review-only work, read the change, run the selected checks, and return findings. Apply fixes when the user requests remediation. Lead with blocking findings and include a file location, a reachable scenario, and the expected behavior. State missing evidence separately from demonstrated defects. Use a matching base run to investigate a suspected pre-existing failure when that distinction affects the review.

## Verify the reviewed revision

Select gates with [post-code verification](../post-code-verification/SKILL.md) and the [test-layer guide](../../../documentation/src/content/docs/contributing/testing.md#test-boundaries). Run the applicable lint, build, unit, functional, regression, and end-to-end checks for each affected component. Inspect changed build recipes, installers, and workflow steps before running checks that execute them.

Review the assertions as well as the results. Require isolated tests for changed logic and functional tests through the affected database, process, API, or browser entry points. Check that the tests assert the expected outcome and resulting state, including failure, denial, or recovery when relevant. For a bug fix, verify that the regression test catches the original failure. Run it against the pre-fix code when feasible.

### Run the full local verification workflow

For a full application and client review, run the steps below from the reviewed revision. For a focused review, select the affected checks. Use disposable local environments, synthetic data, and local peers. [Reviewer commands and checklists](../../../documentation/src/content/docs/contributing/review-pull-requests.md#full-local-verification-checklist).

1. Run `make coverage-unit` separately, `make check verify` for source lint and broad Go regression, and `make test-tooling-unit` separately for Python tooling units. Run `make test-ui` for frontend lint, units, and Playwright journeys. Apply the coverage comparison below.
2. Use `make test-functional` and `make test-ui-compose` to build images and exercise packaged API and browser workflows in disposable Compose stacks. Check readiness, an authenticated read, the affected workflow, and cleanup. Use `make test-ui-oidc` when sign-in or refresh changes. Follow [build and deployment](../build-and-deployment/SKILL.md) for an interactive Compose rebuild and [Helm and Minikube](../helm-and-minikube/SKILL.md) for relevant chart and cluster checks.
3. Use the `catalogctl` binary built by `verify`, or run `make build` when needed. Check its version, make an authenticated read, and exercise the changed command against a local fixture. Run `make test-process-postgres` for real CLI/API/worker workflows, or `make coverage-process-postgres-profile` for the same assertions with coverage. Run `make coverage-postgres-check` for real repository tests and their separate coverage floor. [CLI reference](../../../documentation/src/content/docs/reference/commands.md#remote-catalog-reads).
4. Run `make sdk-check SDK_LANGUAGE=all` for Go, Python, TypeScript, and Rust. Narrow the selection for a focused PR. Use the built packages against local fixtures and exercise the changed workflow through each affected SDK that exposes it. Save the tested TypeScript archive, manifest, and qualification report before packaging the extension's dependency. [SDK checks](../../../test/sdk/README.md).
5. Build the TypeScript archive for the extension's lock with `make sdk-package SDK_LANGUAGE=typescript`. This replaces the TypeScript manifest and clears the qualification report from the artifact directory. Use `make vscode-tools-install` for setup as needed. Run `make vscode-check` and `make test-vscode` separately and match their results to the tested inputs and VSIX. [VS Code checks](../../../test/vscode/README.md).
6. Include the local `act` jobs in full verification and run the applicable selections when hosted Actions is unavailable. Use `make workflow-local-list` to choose jobs and `make workflow-local-tools-install` for setup. Run `make workflow-local-lint` and `make workflow-local-unit` for the full pass, plus relevant UI, docs, chart, image, security, and PostgreSQL jobs. Run each separately from the clean committed review revision. Check execution, required reports, and cleanup. Record any workflow jobs that lack local evidence. [Local workflow commands](../../../test/ci/README.md#local-workflow-commands).

### Preserve unit and functional test coverage

For PRs affecting covered code or test selection, require unit coverage and functional coverage each to stay the same or improve. A decrease in either blocks merge, even when the existing floors and the combined total pass. Compare the reviewed revision with a recorded commit on the target branch using the same suites, scope, fixtures, and coverage settings. Check aggregate and affected-component results where reported. Review uncovered changed paths and confirm that the functional tests still cover the affected workflows with meaningful assertions.

Use the maintained reports for each test scope. For Go, `make coverage-unit` measures isolated units. The `make coverage-profile` report includes units and local functional tests. Compare that report separately and use the applicable PostgreSQL and process profiles for changes those suites exercise. Use the frontend, browser, and packaged API coverage reports where applicable and compare each within its own scope. For suites without a numeric coverage report, compare the behaviors covered by their assertions. [Coverage accounting](../../../documentation/src/content/docs/contributing/testing.md#coverage-accounting).

When you need all Go coverage profiles, run `make coverage-full` alone and reuse its passing constituent suites for the same revision. Keep `make check verify` for source, race, conformance, and binary checks.

### Record verification

Record the tested commit, any local changes to the inputs, the actual commands, results, cleanup, and material gaps. Include the baseline commit and separate coverage comparisons when applicable. Treat missing required evidence as incomplete verification. Include hosted check results when applicable. When hosted checks are unavailable, report the local evidence and the remaining unverified scope. Keep raw logs under ignored `output/` and share only authorized, redacted summaries.

## Rebase when authorized

In a review-only task, flag merge conflicts or required branch updates for the author. For an authorized rebase, preserve any existing edits and record the original head. Fetch the PR's actual target branch, record its commit, and rebase onto it. Use the repository's signed-commit convention for rewritten commits.

Resolve each conflict against both changes and the intended behavior. Preserve the target branch's fixes when replaying the PR. Ask for a decision when the conflict exposes an unresolved contract or data change. Compare the rebased diff with the original scope. Use `git range-diff` when the commit series needs closer inspection. If the remote PR head moves during the rebase, inspect the new commits and reconcile them within scope. Report any remaining divergence. Rerun checks for the affected behavior and reconcile earlier test evidence with the new head.

Publish a rebased head only when the user authorizes the push. Target the actual PR head repository and branch through the existing Git configuration. For a history-rewriting push, set `--force-with-lease=<ref>:<sha>` to the head branch ref and the remote commit accounted for in the rebase. If the branch moved, inspect and reconcile the intervening work before retrying.

## Hand off or merge

Recheck the PR state, head, target, conflicts, required reviews, and required checks at handoff. If the head or target changed, inspect the delta and refresh the affected verification. Give the user a concise recommendation with findings, test evidence, and any unresolved condition.

When authorized to post or approve a review, use GitHub's review mechanism for the requested action. Once applicable checks and coverage comparisons pass, carry out an authorized merge using the repository's configured merge method or queue and keep its protections in force. With `gh pr merge`, use `--match-head-commit` to bind the request to the reviewed SHA. If the match fails, refresh the PR state and verification. A merge authorization tied to a specific revision applies to that revision.

Check the resulting GitHub state. Report whether the PR merged, entered the queue, or still waits for checks with auto-merge enabled. Check linked issue closures after a confirmed merge when the PR uses closing references.
