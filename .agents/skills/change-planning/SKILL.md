---
name: change-planning
description: Plan Open Agentic Catalog changes and draft, create, review, or edit GitHub epics and issues. Use for design plans, user stories, acceptance criteria, and epic completion reviews.
---

# Change planning

Work from the repository root. Resolve instruction paths from that root. Read `AGENTS.md` and use the documentation index (`documentation/README.md`) to find the affected sources. For a narrow issue edit, use the issue workflow and inspect the sources relevant to the requested change. A plan-only request produces a plan. Continue into implementation when that work is authorized.

## Establish the current behavior

Inspect the working tree and relevant existing changes. Start with implementation status (`CONTEXT.md`) for runnable behavior, `DESIGN.md` for architecture, and the owning package, contract and tests. Use components (`documentation/src/content/docs/architecture/components.mdx`) to locate ownership and trace actual callers. Read only the applicable architecture chapter or ADR; a design constraint does not prove a feature is implemented.

When local `todo/` exists, check its active tracker (`todo/todo.md`), closed work (`todo/done.md`) and deferred proposals (`todo/deferred.md`) before proposing another implementation. These files are gitignored and optional. Otherwise, use the current request and maintained contracts. Reuse completed work and existing fixtures. A deferred proposal or a reference product's behavior is not an accepted Catalog requirement.

Distinguish a selected research direction, an accepted architecture decision and implemented capability. A superseded alternative remains historical evidence, not a parallel implementation plan or prerequisite. Resolve pending decisions before claiming their behavior is accepted or runnable.

## Map the affected boundaries

Identify the user-visible before/after behavior and the owning domain transition. Trace affected contracts through callers and adapters: HTTP, CLI/UI, persistence, workers and configuration only where relevant. Check authorization and tenant predicates, immutable evidence, command replay, audit/outbox atomicity, cancellation and work bounds along that path. Keep domain decisions in their owning package; use an existing port unless a concrete caller and implementation require another.

For each affected area, identify the source to change, the existing behavior or seam to reuse, and the acceptance assertion. Distinguish a genuine missing assertion from an already covered case. Do not add a framework, compatibility layer or production abstraction solely to simplify a plan or increase coverage. Use an ADR only for a durable architecture choice with meaningful alternatives; follow the current compatibility boundary in AGENTS.md.

For PostgreSQL work, use database changes (`.agents/skills/database-changes/SKILL.md`) and the role runbook (`documentation/src/content/docs/operations/database-roles.mdx`). Identify affected roles, migrations, exact grants, tenant isolation, and retained-data compatibility. Plan who applies migrations, any drain and recovery, and the required evidence from real PostgreSQL. Record managed-service prerequisites and require evidence from that provider for a compatibility claim.

For deployment work, use the deployment guide (`documentation/src/content/docs/operations/deployment.mdx`). Select build and deployment (`.agents/skills/build-and-deployment/SKILL.md`) for images and Compose, Helm and Minikube (`.agents/skills/helm-and-minikube/SKILL.md`) for chart and Kubernetes work, or configuration and credentials (`.agents/skills/configuration-and-credentials/SKILL.md`) for settings, secrets, and activation. Record the affected roles, required inputs, rollout owner, recovery path, and the environment that can prove the change. Use the supported-release drills (`test/upgrade/README.md`) for applicable retained-schema or grant changes.

## Sequence and verify

Group work into independently reviewable behavior changes with their contract, tests and documentation kept together. Order shared prerequisites before dependent work and expose unresolved assumptions that could change the design. Scale the plan to the task; a small change does not need a separate planning document or batches.

Select acceptance checks from post-code verification (`.agents/skills/post-code-verification/SKILL.md`), and test cases from unit testing (`.agents/skills/unit-testing/SKILL.md`) or functional testing (`.agents/skills/functional-testing/SKILL.md`). Preserve explicit unit-only limits and identify any real-boundary evidence still needed. Reuse Make targets and owning harnesses; do not turn a targeted change into a mandatory full environment matrix.

When tracking is requested or an existing local item owns the work, update that item using the local tracker rules (`todo/README.md`). Keep its scope and acceptance criteria in one place. Do not require or create local trackers for ordinary planning. If local `continue.md` exists, update its concise handoff when the implementation sequence changes. Do not require or create that optional file for planning. Reader procedures and dated verification evidence have separate owners.

Report the chosen approach, affected areas, acceptance checks, and decisions that affect scope.

## Draft, review, or revise an issue

Select the intended repository with `--repo` for every GitHub issue command. Use `open-agentic-catalog/open-agentic-catalog` for upstream Catalog work.

- For a new issue, use the supplied context and search open and closed issues for related work with `gh issue list --state all --search` when GitHub is available. Choose the template using `.github/TEMPLATES.md`. Use `.github/ISSUE_TEMPLATE/03-epic.md` for an epic. Keep stories in the epic unless a work item needs independent tracking. Return the draft in the response or in the requested file.
- For an existing issue, read its body and status with `gh issue view`. Use `--comments` for relevant discussion and follow linked work that affects the request. Preserve decisions, references, and verified results outside the requested revision. If a requirement changes, update its affected acceptance criteria and planned checks. When asked for a review, propose exact changes and identify open decisions.
- Write each requested story around a concrete actor, action, and outcome. For planned work, keep each observable requirement in one acceptance checklist and map it to a planned check. Include denial, recovery, upgrade, or compatibility evidence where the behavior depends on it. Use synthetic examples and keep credentials, private paths, and raw reports out of published issue text.
- For a completion review, trace the criteria through linked PRs, shipped behavior, and test evidence. Check the release or deployment when the criteria require one. Report the criteria met and the remaining work.

## Publish an authorized issue change

Follow the GitHub authorization boundary in `AGENTS.md`. Use the drafted Markdown body without the template frontmatter. A request to publish the scoped change is sufficient authorization for that operation.

- Create a requested issue with `gh issue create --title ... --body-file ...`. Use the template's title convention. Request `--label epic` if the account can apply labels. Recommend the Epic chooser to contributors without label permissions. If the result is uncertain, check recent issues for the draft and retry only if you establish that creation failed.
- Re-read the current body before editing. Incorporate concurrent changes or surface any conflict with the agreed scope. Use `gh issue edit NUMBER --body-file ...` for description edits. Change the title, labels, or status, or post a comment, only as authorized.
- Use `gh issue view` to verify the issue and the requested changes. After CLI creation, check the `epic` label on an epic. Leave any missing label for triage on that issue. Return its number and URL.
