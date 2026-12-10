---
title: Plan changes and write epics
description: Write Catalog issues, define acceptance criteria, and plan PostgreSQL and deployment verification.
---

A good issue tells a contributor what needs to change, where to start, and how to know the work is complete. Use a feature request for one focused outcome. Use an epic when related outcomes or dependent phases need their own acceptance criteria. Choose the most specific template for a bug, documentation correction, test, or maintenance task. [GitHub issue templates](https://github.com/open-agentic-catalog/open-agentic-catalog/blob/main/.github/TEMPLATES.md).

## Draft an epic

1. Search open and closed issues for related work. Reuse an existing issue when it already owns the same outcome.
2. Answer the template's opening questions. Explain the problem, describe the intended outcome, and point to the owning contract, code entry point, and existing tests.
3. Record what works today and cite a source revision, supported release, or test result when relevant. State the gap and scope. Identify the affected contracts and callers.
4. Write a story for each distinct outcome. Name the actor, their goal, and why it matters. Add an example with a starting condition, an action, and an expected result.
5. List each observable acceptance criterion once. Map it to a planned check. Include a relevant failure, refusal, or recovery case when the outcome depends on it.
6. Order prerequisites before dependent work. Record unresolved decisions and who can resolve them. Keep stories in the epic and link separate issues for work that needs independent tracking.

Use the title form `[EPIC][CATEGORY]: Outcome`. The Epic template supplies the `epic` label in GitHub's issue chooser. Select other labels during triage and set a priority when the priority is agreed. Use synthetic examples in public issues. Follow the private reporting process for suspected vulnerabilities. [Report a vulnerability](../../../../../SECURITY.md).

### Example story and acceptance criteria

**US-1. Read retained data after an upgrade.** As a Catalog operator, I want readers to find the same published Listing after an upgrade so their existing references keep working.

- [ ] After a supported-release upgrade, the released and candidate CLIs can both read the same retained Listing. An unpublished draft stays out of public discovery.
- [ ] An authorized contributor can create a new Resource after the upgrade. A reader can retrieve the same Resource through the Control API.

For a shared schema or runtime-grant change, use the maintained Compose and Helm upgrade drills with the same admitted predecessor and candidate inputs. They exercise retained data and fresh writes through the deployed runtimes. Record the input identities, readback results, and fixture cleanup for both runs. [Supported-release upgrade checks](testing.md#upgrade-from-the-supported-v012-release).

## Plan PostgreSQL and deployment changes

When a change touches PostgreSQL, identify the affected queries, schema, exact grants, or tenant isolation rules. PostgreSQL 18 with `pgcrypto` is the production baseline. Optional hybrid search also needs pgvector and its separate schema setup. Preserve the separate API and worker logins and the dedicated schema owner who applies migrations and reconciles grants. Identify affected retained data and how to verify it after migration. [Database roles and migration requirements](../operations/database-roles.mdx), [required deployment dependencies](../operations/deployment.mdx#required-dependencies).

When a change affects delivery, name the affected images, charts, and process roles. Record configuration defaults, required Secrets or trust material, and which operator supplies external dependencies. Describe who coordinates any drain, rollout, and recovery. Select the environment that can prove the result. [Coordinated release deployment](../operations/maintenance.mdx#coordinated-release-deployment).

When the epic proposes a database service, use the [deployment planner](../operations/plan-deployment.mdx#choose-postgresql) to choose a candidate. Qualify a managed service by running the [database preflight and runtime checks](../operations/database-roles.mdx#check-a-postgresql-service-before-installing) on the selected provider.

| Boundary | Evidence to plan |
| --- | --- |
| Isolated logic | Unit tests for changed decisions and edge cases. |
| PostgreSQL behavior | An owned PostgreSQL fixture with the relevant roles. Select `make test-integration` for repository, transaction, migration, or role assertions. |
| Packaged application workflows | A disposable Compose fixture. Select `make test-functional` for the packaged API profiles or `make test-ui-compose` for packaged browser workflows. |
| Helm deployment | `make helm-check` for chart checks and a selected Minikube scenario for installed behavior, such as migration hooks, mounted configuration, or replica recovery. |
| Supported-release upgrade | Relevant release comparisons and, for shared schema or grant changes, the Compose and Helm upgrade drills linked above. |

Extend the existing tests where an acceptance criterion lacks an assertion. Use disposable fixtures, record the test commands and cleanup, and identify any manual or external checks that still need prerequisites. For affected code, plan comparable unit and functional evidence so reviewers can detect a drop in either coverage scope. [Test boundaries](testing.md#test-boundaries), [compare unit and functional coverage](review-pull-requests.md#compare-unit-and-functional-coverage).

## Create, edit, or review the issue

Install and sign in to GitHub CLI (`gh`). These commands target the upstream Catalog repository, including from a fork checkout. Choose search terms that match the proposed work. Replace `ISSUE_NUMBER` with the upstream issue number.

```sh
gh issue list --repo open-agentic-catalog/open-agentic-catalog --state all --search "retained Listing upgrade"
gh issue view ISSUE_NUMBER --repo open-agentic-catalog/open-agentic-catalog --comments
```

Use the Epic template in GitHub's issue chooser if you lack label permissions. To create an epic with the CLI, put the reviewed issue body in a file such as `epic.md`. Use the actual title and append `--label epic` if you have permission to apply labels.

```sh
gh issue create --repo open-agentic-catalog/open-agentic-catalog \
  --title "[EPIC][TESTING]: Qualify a retained Listing through an upgrade" --body-file epic.md
```

Use the number of the created issue to check its labels. If the `epic` label is missing, leave it for triage on that issue.

```sh
gh issue view ISSUE_NUMBER --repo open-agentic-catalog/open-agentic-catalog --json url,labels
```

To revise an existing epic, read its latest body and relevant discussion. Preserve decisions and evidence outside the requested revision. Update the acceptance criteria and planned checks if a requirement changes. Verify the published description after editing.

```sh
gh issue edit ISSUE_NUMBER --repo open-agentic-catalog/open-agentic-catalog --body-file epic.md
gh issue view ISSUE_NUMBER --repo open-agentic-catalog/open-agentic-catalog
```

Before closing an epic, check its acceptance criteria against the implementation and test evidence. Check the actual release or deployment when a criterion requires it. Record any follow-up scope and link the relevant PRs. [Review and merge pull requests](review-pull-requests.md).

## Prompts for an AI agent

**Draft an epic.** Draft an epic for [outcome] using the Catalog template. Check related issues and the current behavior. Write user stories and observable acceptance criteria. Include applicable PostgreSQL and deployment requirements, planned tests, and open decisions. Return a Markdown draft for review.

**Review an existing epic.** Review issue [number], including its discussion, linked work, and current implementation. Identify missing or ambiguous requirements and what would prove them. Return proposed wording and decisions that need my input.

**Apply an agreed revision.** Update the description of issue [number] with the agreed draft. Re-read the current description and incorporate relevant recent changes. Preserve existing evidence and metadata outside the requested edit. Verify the updated description and return the issue link.
