# tool-gateway

An MCP server that gives factory agents their built-in Factory tools. Every non-underscore `.py` file in `TOOLS_DIR` (default `/tools`) becomes a namespace served over streamable HTTP, stateless with JSON responses, at `POST /mcp/{namespace}` (for example `POST /mcp/factory`, `POST /mcp/devpod`, `POST /mcp/skills`). `GET /api/namespaces` returns the sorted list of namespaces, `GET /healthz` checks process liveness, and `GET /readyz` checks that every namespace loaded and registered cleanly.

Tools are plain Python functions in [`tools/factory.py`](tools/factory.py), [`tools/devpod.py`](tools/devpod.py), and [`tools/skills.py`](tools/skills.py), host-mounted into the pod at `/tools`. Every public module-level function becomes a tool: its docstring is the description and its type hints are the input schema. Helpers whose names start with `_` are not exposed. `factory.py` provides purpose-specific clients for the registries, orchestrator, evaluation, llm-gateway, connectors, trace evidence, and artifact storage. Factory tools never accept an arbitrary service URL, registry path, or SQL statement.

The `factory` namespace exposes individually grantable tools for versioned agents, skills, policies and workflows; run inspection, shutdown, replay and backtesting; dependency and version inspection; evaluation sets and measurements; schedules; and Intake bindings. A name appearing in the catalog only makes it selectable. Agent configuration still has to grant the exact `factory/<name>` tool. Validation tools run the owning service's normal validation without storing a version. Updates always require a base version and create a new immutable version.

Run comparisons use two keyed evaluation reads. Token, duration, and numeric judge metrics include a numeric delta only when both runs report the value. Derived costs retain their exact numerator and denominator and are compared as decimal strings, while unavailable pricing remains explicitly missing. Evaluation-set membership is indexed by trace ID, and the orchestrator refuses an agent-requested run deletion while any evaluation set retains that run.

Adding, removing, or saving any `.py` file in `tools/` makes the server exit within 2 seconds so Kubernetes restarts it with the updated tools. If a file fails to import or a tool fails registration, the server logs the error and returns 503 from `/readyz`. When a mounted tool needs a change to the bundled `factory.py` client, rebuild and deploy both with `just _update-tool-gateway`.

Service request timeouts come from the mounted gateway configuration. `http_timeout_seconds` applies to ordinary Factory service calls and `connector_tool_timeout_seconds` applies to long-running dev-pod tools. Both are required positive integers, so a missing operational limit fails startup.

| Variable | Default |
| --- | --- |
| `PORT` | `8080` |
| `TOOLS_DIR` | `/tools` |
| `BLOBSTORE_URL` | `http://blobstore:8080` |
| `POLICY_REGISTRY_URL` | `http://policy-registry:8080` |
| `AGENT_REGISTRY_URL` | `http://agent-registry:8080` |
| `SKILL_REGISTRY_URL` | `http://skill-registry:8080` |
| `ORCHESTRATOR_URL` | `http://orchestrator:8080` |
| `CONNECTORS_URL` | `http://connectors:8080` |
| `EVALUATION_URL` | `http://evaluation:8080` |
| `LLM_GATEWAY_URL` | `http://llm-gateway:8080` |

Run the tests from the repository root:

```sh
uv run --project services/tool-gateway pytest
```


## Assignment boundary

Choose each tool in the agent editor and pin that agent version in the workflow.
For example, the read-only catalog fixture uses `"tools": ["factory/agent_get"]`.
The operator catalog lists all schemas. During execution, the gateway filters
discovery to the assigned tools and checks every call again. Missing authority
returns 403 before dispatch. A missing Factory namespace fails discovery.

The private worker resolver is outside MCP. It uses the worker credential to
open an assignment with the orchestrator and returns an opaque capability
that the worker releases after its turn. The grant binds the agent, workflow,
trace, execution, activity, attempt, step, workspace and pod. It expires at
the configured agent timeout. An orchestrator restart invalidates active
assignments. Credentials stay in transport headers and never enter prompts.

`just deploy` creates the local `factory-assignments` Secret. The agent has only
`FACTORY_WORKER_KEY`. The gateway uses `FACTORY_GATEWAY_KEY` with the issuer
and `FACTORY_REGISTRY_KEY` with the registries. Registry-backed blob paths
require registry authority too. The UI accepts operator traffic from outside
the pod network and rejects in-cluster attempts to use its proxy.

An agent can delegate only the tools and exact command patterns it holds.
A successor may carry the same pinned skills. To authorize a specific additional
skill version for a candidate, list it in the parent agent configuration under
`"delegable_skills": ["test/docs@v2"]`. This does not load the skill into the
parent. The orchestrator rechecks delegation at launch and when configuring
schedules and Intake bindings.

## Management contracts

All names below have the `factory/` prefix. The MCP schemas describe the exact
arguments. Each call returns the requested object, list or operation result.
An invalid definition, failed precondition or missing pin fails the call.

| Grant | Result and checks |
| --- | --- |
| `agent_*`, `skill_*`, `policy_*`, `workflow_*` | Grant each of `list`, `get`, `validate`, `create`, `update` and `delete` separately. Validation writes nothing. Use an exact base version for updates. Registry lists use `limit` and `cursor`. Follow `next_cursor` until `query_complete`. |
| `workflow_rename`, `workflow_start` | Rename a workflow or launch its pinned version with a run-owned input. Launch returns the new trace and execution IDs. |
| `get_dependencies`, `get_dependents`, `compare_versions` | Inspect outgoing or incoming references and compare two explicit versions. |
| `list_available_tools`, `list_available_models` | Discover selectable names. Discovery does not grant execution. |
| `run_list`, `run_get`, `read_trace`, `read_trace_artifact` | Filter runs, retrieve a run, and inspect evidence by trace and execution. |
| `run_list_pending_gates`, `shutdown_run`, `run_delete` | Inspect pending gates, stop a step or run, or remove a disposable run. Only people decide gates. |
| `run_rerun`, `run_backtest` | Start a new trace with the original input. Backtests reuse recorded repository, branch and commit. Reruns accept overrides. Unchanged agent versions retain their recorded policy pins. A new candidate agent resolves and records its own pins. |
| `list_measurements`, `compare_runs` | Query metrics or compare numeric values. A delta stays absent when an operand is missing. |
| `evaluation_set_*` | List, get, create or update evaluation cases. |
| `schedule_*`, `binding_*` | List, get, create, update or delete an automation. Only `schedule_run` starts a schedule immediately. |

The older `get_policy`, `workflow_get_status` and `list_workflow_traces` grants
remain separate so existing pinned agents retain their original selection.
Use `put_artifact` for new objects under `runs/<trace>/artifacts/`. The
gateway derives the creator and trace and refuses replacement.

For an existing installation, run `just migrate-registry-index` once after
deploying the matched service images. The migration populates the SQL catalog
from existing immutable definitions. It is safe to repeat. Ordinary catalog
queries read the index. Run `./scripts/integration.sh factory-tools` for the
isolated deterministic test and `./scripts/e2e.sh factory-tools` for the live
LM Studio and cluster isolation checks.
