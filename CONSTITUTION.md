# Constitution

> Non-negotiable architectural and engineering invariants of the Open Software Factory. For product scope, target users, requirements, and non-goals, see [INTENT.md](INTENT.md).

## Simplicity is the highest priority

Things are kept simple. Defend simplicity and simple design to the teeth.

We always look for minimalistic, yet extremely effective solutions. We keep the design simple at almost all costs, without compromising the functional and non-functional requirements in [INTENT.md](INTENT.md).

Why: adding more features and endpoints introduces complexities that must be managed later on and create more issues and more work. The most important thing to enable us to keep moving fast is to keep things simple.

We do not care about backwards compatibility in order to be able to keep the codebase simple and lean. Instead of making the code backwards compatible we aim to update code and data to be compatible with the new code.

## Everything configured is immutable

Everything configured — agents, prompts, policies, skills, and workflows — is immutable. Saving a change writes the next version (`v<N>`) beside the previous one; existing versions are never overwritten.

Only the description and canvas layout positions (`position`, `member_positions`) can be edited in place on an existing version. Renaming updates the name across all versions of a workflow; deleting removes an entry. A stored version's execution content is never rewritten.

## Old workflows can be rerun

Old workflows can be rerun with the exact versions of the agents, policies, and skills they had and with the original input. Every run that clones a Git repository records its repository, source branch, and resolved commit hash (including when `HEAD` was requested). This supports two distinct actions on any recorded input:

- **Backtest:** run the original input (on the same or a different workflow/version) against the **exact same recorded repository, source branch, and commit hash**, holding the code state fixed.
- **Re-run:** run the original input (on the same or a different workflow/version) while optionally **changing the repository, source branch, and/or commit hash** (accepting `HEAD`, which is recorded as its resolved commit hash when cloned).

Why: without that capability the factory is not able to improve agents, skills, workflows, and itself.

## Fail fast

The factory and its components must always fail fast.

Why: to surface any issues right away, so the underlying issue can be fixed.

## There are no fallbacks

There are no fallbacks.

## An error or issue is never suppressed

Suppressing an error or an issue means ignoring it. No error, warning, lint finding, or failing CI check is suppressed without written permission. The underlying cause is fixed instead.

## Recurring tests and checks run through `just ci` or `just e2e`

Every recurring test or check that verifies a functional or non-functional requirement must run through `just ci` or `just e2e`. Cluster-dependent end-to-end tests run through `just e2e`. Outside that suite, a recurring test or check that cannot run through `just ci` is an antipattern. One-off tests and checks are exempt.

## Temporary files belong in a temporary directory

Never write temporary files into Git-tracked folders. Write them to an OS temporary directory or to the repository's Git-ignored `./tmp/` directory.

## The factory doesn't adapt to a model

The factory doesn't adapt to a model. If a model can't handle something, that is the model's problem.

## The workflow is the source of truth

The workflow is the source of truth. An agent gets its configuration when it is started and can't change it.

## Every workflow leaves a trace

Every workflow run is traced with a unique trace ID (a UUIDv7 used as the Temporal workflow ID, never derived from its trigger and never reused). The trace logs all activities, including the steps the agent takes, and references the versioned configurations (agents, prompts, policies, skills) and artifacts from storage, so the entire run can be analyzed.

Inputs, step outputs, and gate decisions are stored as blobs under `runs/<trace>/`, each with a creator and trace ID. Nested workflows stay on the same trace; judge workflows get their own trace and record the ID of the run they scored.

Why: without this we will not be able to do error analysis and drive meaningful evals.

## All model calls go through the LLM gateway

Every LLM call made by any factory service (agents, judges, human-gate chat, or connectors) goes through `llm-gateway`. No service calls a model provider directly.

Why: bypassing the gateway breaks token usage tracking, cost calculation, and trace completeness.

## Services are thread safe

All services must be thread safe, deadlock free, and race condition free.

## Only the UI caches data

Only the UI may cache data to optimize responsiveness. Backend services do not cache.

## Workflow run operations use key-based lookups

All operations executed during a workflow run by the services of the factory must be key-based lookups to avoid scanning and searching. The only exception is an explicit search service. This is achieved by giving every asset a unique ID and using a key-value or blob store to store artifacts and configurations.

## Never crawl or scan the blobstore

No service or background loop may recursively crawl or periodically scan `blobstore` directories (for reconciliation, polling, or as a file-based work queue).

Why: crawling and listing growing `blobstore` directories over a host-mapped filesystem is a performance antipattern that generates thousands of filesystem calls, saturates `blobstore`, and stalls the entire factory. Use key-based lookups or `sqldb` for queries and indexing instead.

## SQLite is a bounded metadata index, never a data store

Only `services/sqldb` may use SQLite (enforced in CI by Semgrep `go.no-sqlite-outside-sqldb` and `python.no-sqlite-in-python`).

SQLite stores only short, bounded metadata and `blobstore` references: all tables are `STRICT`, no `BLOB` or payload/`*_json` columns are permitted, and every `TEXT` column is constrained to `<= 128` characters via `CHECK(length(...) <= 128)` (enforced at runtime and in `just ci`).

Actual data always lives in `blobstore` (fetched by key or bounded batch key retrieval); SQLite is a rebuildable index over `blobstore`.

## Never write partial data

Never persist partial or in-progress data to storage. Write a record or artifact only once it is complete. For example, while a model response is being generated or streamed, do not write incremental updates to storage as tokens arrive; write the response only after generation finishes (or fails).

Why: writing partial data during generation creates unnecessary storage contention and causes transient write timeouts to abort otherwise healthy runs.

## Configuration is never hardcoded

Configuration must never be hardcoded in code. Configuration must always be derived from configuration files.

Why: hardcoded configuration makes it more difficult to debug and reduces transparency. We aim to be explicit with our configuration via config files.

## All timeouts are config-driven

Every timeout, deadline, polling interval, and retry backoff — whether for HTTP servers/clients, storage/checkpoint writes, Temporal activities, commands, or agent turns — must come from a configuration file and never be hardcoded in source code. Services must fail fast on startup if a required timeout is missing or non-positive, with no silent fallback.

Why: hardcoded timeouts hide operational limits, cause unexpected `context deadline exceeded` failures under local load, and make tuning impossible without rebuilding services. Enforced in CI by Semgrep (`go.no-hardcoded-durations` and `go.no-hardcoded-operational-limits`).

## Factory configuration is mapped to the host filesystem

All configuration files of the factory are mapped to the host filesystem for direct inspection rather than hidden inside ephemeral container volumes.

## Evaluation judges are normal workflows

A judge is an agent step in a normal workflow, started manually or by Intake with a pinned version when a workflow finishes. The judge writes a JSON artifact, and field mappings turn that JSON into named metrics. If a mapping fails or changes, evaluation re-reads the existing artifact without making another model call.

## Usage records are immutable; costs are derived

`llm-gateway` records provider-reported token counts as immutable usage rows. A missing count stays missing, and posting the same usage twice does not add a second charge. Costs are derived by multiplying usage by the current price row and EUR/USD rate; changing a price recalculates costs without altering usage rows. Usage, execution, and judge measurements are stored as separate records.

## Human gates are workflow steps

A human-in-the-loop gate is a step in the workflow graph. Execution pauses until a person acts — either approving/rejecting a decision or collaborating in a chat session to produce a document for the next node. The gate's outcome is stored as the step's artifact. A rejection either ends the run or routes back to an earlier step via a back edge. Publish approvals use the same gate mechanism.

## The browser talks only to factory-ui

The browser calls `/api/...` on `factory-ui`, which proxies backend services. The UI never calls Claude Code or any agent CLI; agents run in the agent service. From the browser, `factory-ui` forwards blobstore writes only for task files, task templates, and session files. The cluster view is read-only, and only the model list call reaches `llm-gateway`.

## Agents access Factory capabilities through tool-gateway

Agents exercise Factory capabilities only through explicitly granted, purpose-specific Factory tools served by tool-gateway. Agents and their execution environments have no direct registry access. A running agent cannot change its own grants. Human gate decisions remain human actions.

## MCP tools are allowlist-gated

An MCP tool call is executed only when the tool name is in `allowlist.json` and absent from `denylist.json`. A name on the denylist is refused even if it is also on the allowlist, and an unlisted name is refused. `mcp-gateway` does not auto-register servers.

## Intake is idempotent per event and binding

On first arrival of an `(event, binding)` pair, the orchestrator claims a new run ID and persists the claim before starting the run. Retries of the same pair return the existing run without starting a new one, even if the run has ended or was removed. Claims store a hash of the event, binding, and pinned workflow version; the same pair with a different payload is refused. Disabling a binding stops new starts while keeping already-received events queued.

## Seeds never overwrite existing versions

On startup, services (registry for agents and configs, connectors for repositories) copy a seed into storage only when that version does not already exist. Existing user edits are never overwritten.

## Intervals are configured in seconds and shown in minutes

Internal intervals and durations are always configured and stored in seconds. The UI only displays and accepts intervals in minutes.

Why: keeping one canonical internal unit (seconds) avoids unit mismatches across backend configs and APIs, while presenting minutes in the UI keeps operator-facing controls simple and consistent.

## Appendix: one-line summary

- Simplicity is the highest priority. See "Simplicity is the highest priority".
- Everything configured is immutable. See "Everything configured is immutable".
- Old workflows can be rerun. See "Old workflows can be rerun".
- Fail fast. See "Fail fast".
- There are no fallbacks. See "There are no fallbacks".
- An error or issue is never suppressed. See "An error or issue is never suppressed".
- Recurring tests and checks run through `just ci` or `just e2e`. See "Recurring tests and checks run through `just ci` or `just e2e`".
- Temporary files belong in a temporary directory. See "Temporary files belong in a temporary directory".
- The factory doesn't adapt to a model. See "The factory doesn't adapt to a model".
- The workflow is the source of truth. See "The workflow is the source of truth".
- Every workflow leaves a trace. See "Every workflow leaves a trace".
- All model calls go through the LLM gateway. See "All model calls go through the LLM gateway".
- Services are thread safe. See "Services are thread safe".
- Only the UI caches data. See "Only the UI caches data".
- Workflow run operations use key-based lookups. See "Workflow run operations use key-based lookups".
- Never crawl or scan the blobstore. See "Never crawl or scan the blobstore".
- SQLite is a bounded metadata index, never a data store. See "SQLite is a bounded metadata index, never a data store".
- Never write partial data. See "Never write partial data".
- Configuration is never hardcoded. See "Configuration is never hardcoded".
- All timeouts are config-driven. See "All timeouts are config-driven".
- Factory configuration is mapped to the host filesystem. See "Factory configuration is mapped to the host filesystem".
- Evaluation judges are normal workflows. See "Evaluation judges are normal workflows".
- Usage records are immutable; costs are derived. See "Usage records are immutable; costs are derived".
- Human gates are workflow steps. See "Human gates are workflow steps".
- The browser talks only to factory-ui. See "The browser talks only to factory-ui".
- MCP tools are allowlist-gated. See "MCP tools are allowlist-gated".
- Intake is idempotent per event and binding. See "Intake is idempotent per event and binding".
- Seeds never overwrite existing versions. See "Seeds never overwrite existing versions".
- Intervals are configured in seconds and shown in minutes. See "Intervals are configured in seconds and shown in minutes".
