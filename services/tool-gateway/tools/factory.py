"""Factory tools served by the tool gateway under the "factory" namespace.

Every public function defined here (name not starting with "_") becomes an MCP
tool at POST /mcp/factory. Its docstring is the description the model sees and
its type hints are the input schema. Saving this file restarts the gateway.
"""

import json
import multiprocessing
import re
from collections.abc import Callable
from datetime import UTC, datetime
from fractions import Fraction
from typing import TYPE_CHECKING, Any, cast

import factory as factory_client
from factory import NotFoundError, agents, blobstore, config_int, connectors, evidence, orchestrator, policies, skills, valid_id


def _search_seconds() -> float:
    return float(config_int("search_seconds"))


# The return type of the tools that answer with a JSON object. At run time it is the bare
# dict: the MCP library derives an output schema from dict[str, Any] and then validates the
# answer and adds structured content, while a bare dict keeps the answer as text only.
if TYPE_CHECKING:
    JsonObject = dict[str, Any]
else:
    JsonObject = dict


def read_trace(trace_id: str, execution_id: str, cursor: str = "", limit: int = 100) -> JsonObject:
    """Read target workflow execution spans and artifact references without modifying them.

    Supply the 32-hex trace_id and target execution_id from the workflow event.
    Follow next_cursor to read more. query_complete describes pagination only;
    source_status explicitly reports unknown or unavailable trace evidence.
    This tool cannot change traces, submit SQL, or access another HTTP endpoint.
    """
    return evidence.read(trace_id, execution_id, cursor, limit)


def read_trace_artifact(trace_id: str, execution_id: str, artifact_id: str) -> JsonObject:
    """Read an artifact only within the target workflow execution's evidence scope.

    Use an artifact_id returned by read_trace. The factory verifies its trace and
    execution ownership and bounds returned content, reporting truncation.
    This operation cannot read arbitrary blob namespaces or modify artifacts.
    """
    return evidence.artifact(trace_id, execution_id, artifact_id)


def agent_create(name: str, system_prompt: str, settings: dict[str, Any]) -> JsonObject:
    """Create a new versioned agent definition as v1.

    name is the agent name (up to four lowercase segments separated by "/").
    system_prompt is the full system prompt text (systemprompt.md).
    settings is the complete agent.json object, including any pinned skill
    references. Fails if an agent with this name already exists or if the
    definition is invalid. Returns {"name", "version"} with version "v1".
    """
    return agents.create(name, _agent_files(system_prompt, settings))


def agent_update(name: str, base_version: str, system_prompt: str, settings: dict[str, Any]) -> JsonObject:
    """Store a new version of an existing agent, preserving all previous versions.

    name is the agent name. base_version is the version the caller edited (for
    example "v1"); the update fails if the agent does not exist, if a newer
    version already exists, or if the definition is invalid. system_prompt is
    the full system prompt text and settings is the complete agent.json object,
    including any pinned skill references. Returns {"name", "version"}.
    """
    return agents.update(name, base_version, _agent_files(system_prompt, settings))


def skill_create(name: str, files: dict[str, str]) -> JsonObject:
    """Create a new versioned skill as v1.

    name is the skill name (up to four lowercase segments separated by "/").
    files maps relative file paths to complete UTF-8 file contents and must
    include "SKILL.md". Fails if a skill with this name already exists or if
    the files are invalid. Returns {"name", "version"} with version "v1".
    """
    return skills.create(name, _skill_files(files))


def skill_update(name: str, base_version: str, files: dict[str, str]) -> JsonObject:
    """Store a new version of an existing skill, preserving all previous versions.

    name is the skill name. base_version is the version the caller edited (for
    example "v1"); the update fails if the skill does not exist, if a newer
    version already exists, or if the files are invalid. files maps relative
    file paths to complete UTF-8 file contents and must include "SKILL.md".
    Returns {"name", "version"}.
    """
    return skills.update(name, base_version, _skill_files(files))


def workflow_create(name: str, definition: dict[str, Any]) -> JsonObject:
    """Create a new versioned workflow as version 1.

    name is the workflow name (up to four segments separated by "/").
    definition is the complete workflow graph, including its steps and pinned
    agent references. Fails if a workflow with this name already exists or if
    the definition is invalid. Returns {"name", "version"} with version 1.
    """
    return orchestrator.create_workflow(name, definition)


def workflow_update(name: str, base_version: int, definition: dict[str, Any]) -> JsonObject:
    """Store a new version of an existing workflow, preserving all previous versions.

    name is the workflow name. base_version is the integer version the caller
    edited (for example 1); the update fails if the workflow does not exist, if
    a newer version already exists, or if the definition is invalid. definition
    is the complete workflow graph, including its steps and pinned agent
    references. Returns {"name", "version"}.
    """
    return orchestrator.update_workflow(name, base_version, definition)


def workflow_start(workflow_name: str, workflow_version: int, input_artifact_id: str) -> JsonObject:
    """Start a pinned workflow version asynchronously using an existing input artifact.

    workflow_name is the workflow name. workflow_version is the positive integer
    version to run. input_artifact_id is the blobstore object ID of the input
    artifact. Returns {"trace_id", "execution_id"} as soon as the run is
    accepted without waiting for completion. Pass trace_id to
    workflow_get_status to check progress, or pass trace_id and execution_id to
    read_trace to inspect execution evidence.
    """
    return orchestrator.start_workflow(workflow_name, workflow_version, input_artifact_id)


def workflow_get_status(trace_id: str) -> JsonObject:
    """Return the current or terminal status of a workflow run.

    trace_id is the 32-character lowercase hexadecimal trace ID returned by
    workflow_start. Returns the run status object including status, started,
    finished, artifacts, and error when present. Fails if the trace ID does not
    exist.
    """
    return orchestrator.workflow_status(trace_id)


def list_workflow_traces(workflow_name: str, workflow_version: int) -> JsonObject:
    """List completed executions of a pinned workflow version.

    workflow_name is the workflow name and workflow_version is the positive
    integer version. Returns {"traces": [{"trace_id", "execution_id",
    "input_artifact_id"}]}, one entry per completed execution of that workflow
    version. Pass trace_id and execution_id to read_trace to inspect an
    execution.
    """
    return evidence.list_workflow_traces(workflow_name, workflow_version)


def agent_list(cursor: str = "", limit: int = 100) -> JsonObject:
    """List all versioned agent definitions."""
    return agents.list(cursor, limit)


def agent_get(name: str, version: str = "latest") -> JsonObject:
    """Return one complete agent definition at an exact version or latest."""
    return agents.fetch(name, version)


def agent_validate(name: str, system_prompt: str, settings: dict[str, Any]) -> JsonObject:
    """Validate a complete agent definition without storing it."""
    return agents.validate(name, _agent_files(system_prompt, settings))


def agent_delete(name: str, version: str = "") -> JsonObject:
    """Delete an unreferenced agent or one unreferenced version."""
    return agents.delete(name, version)


def skill_list(cursor: str = "", limit: int = 100) -> JsonObject:
    """List all versioned skill definitions."""
    return skills.list(cursor, limit)


def skill_get(name: str, version: str = "latest") -> JsonObject:
    """Return all files of one skill version."""
    return skills.fetch(name, version)


def skill_validate(name: str, files: dict[str, str]) -> JsonObject:
    """Validate a complete skill package without storing it."""
    return skills.validate(name, _skill_files(files))


def skill_delete(name: str, version: str = "") -> JsonObject:
    """Delete an unreferenced skill or one unreferenced version."""
    return skills.delete(name, version)


def policy_list(cursor: str = "", limit: int = 100) -> JsonObject:
    """List all versioned policy definitions."""
    return policies.list(cursor, limit)


def policy_get(name: str, version: str = "latest") -> JsonObject:
    """Return one complete policy definition at an exact version or latest."""
    return policies.fetch(name, version)


def policy_create(name: str, content: str) -> JsonObject:
    """Create version one of a policy."""
    return policies.create(name, _policy_files(content))


def policy_update(name: str, base_version: str, content: str) -> JsonObject:
    """Create the next immutable policy version when base_version is latest."""
    return policies.update(name, base_version, _policy_files(content))


def policy_validate(name: str, content: str) -> JsonObject:
    """Validate policy Markdown without storing it."""
    return policies.validate(name, _policy_files(content))


def policy_delete(name: str, version: str = "") -> JsonObject:
    """Delete an unreferenced policy or one unreferenced version."""
    return policies.delete(name, version)


def workflow_list() -> JsonObject:
    """List workflows and all immutable versions."""
    return orchestrator.list_workflows()


def workflow_get(name: str, version: int) -> JsonObject:
    """Return a complete pinned workflow graph."""
    return orchestrator.get_workflow(name, version)


def workflow_validate(name: str, definition: dict[str, Any]) -> JsonObject:
    """Validate a workflow graph and references without storing it."""
    return orchestrator.validate_workflow(name, definition)


def workflow_rename(name: str, new_name: str) -> JsonObject:
    """Rename a workflow consistently across all versions."""
    return orchestrator.rename_workflow(name, new_name)


def workflow_delete(name: str) -> JsonObject:
    """Delete a workflow whose versions are not retained by another resource."""
    return orchestrator.delete_workflow(name)


def get_dependencies(kind: str, name: str, version: str) -> JsonObject:
    """Return exact configuration references used by one pinned definition."""
    return orchestrator.configuration_references(kind, name, version, "dependencies")


def get_dependents(kind: str, name: str, version: str) -> JsonObject:
    """Return definitions, runs and automations that retain a pinned definition."""
    return orchestrator.configuration_references(kind, name, version, "dependents")


def compare_versions(kind: str, name: str, from_version: str, to_version: str) -> JsonObject:
    """Compare two keyed immutable versions without scanning storage."""
    before = _configuration_get(kind, name, from_version)
    after = _configuration_get(kind, name, to_version)
    return {"kind": kind, "name": name, "from": before, "to": after, "changed": before != after}


def list_available_tools() -> JsonObject:
    """List reviewed built-in Factory tool names without granting them."""
    return {"tools": sorted(factory_client.tool_catalog)}


def list_available_models() -> JsonObject:
    """List model names currently offered through llm-gateway."""
    return factory_client.llm_gateway.list_models()


def run_list(
    workflow: str = "",
    version: int = 0,
    status: str = "",
    started_after: str = "",
    started_before: str = "",
    limit: int = 100,
) -> JsonObject:
    """List bounded workflow runs filtered by workflow, version or status."""
    return orchestrator.list_runs(workflow, version, status, started_after, started_before, limit)


def run_get(trace_id: str) -> JsonObject:
    """Return a workflow run with recorded inputs, versions, steps and outputs."""
    return orchestrator.workflow_status(trace_id)


def run_list_pending_gates() -> JsonObject:
    """List workflow gates awaiting human action without decision authority."""
    return orchestrator.list_pending_gates()


def run_rerun(trace_id: str, options: dict[str, Any] | None = None) -> JsonObject:
    """Repeat a recorded run, optionally changing its pinned target or repository."""
    return orchestrator.repeat_run(trace_id, "rerun", options or {})


def run_backtest(trace_id: str, workflow_name: str = "", workflow_version: int = 0) -> JsonObject:
    """Repeat recorded input against its exact repository commit and a pinned workflow."""
    options: dict[str, Any] = {}
    if workflow_name:
        options["workflow_name"] = workflow_name
    if workflow_version:
        options["workflow_version"] = workflow_version
    return orchestrator.repeat_run(trace_id, "backtest", options)


def run_delete(trace_id: str) -> JsonObject:
    """Delete a disposable run that has no retained dependencies."""
    return orchestrator.delete_run(trace_id)


def list_measurements(trace_id: str = "", kind: str = "", limit: int = 100) -> JsonObject:
    """List bounded execution, usage and judge measurements."""
    return factory_client.evaluation.request(
        "GET", "/api/indexed-measurements", params=_query(trace_id=trace_id, kind=kind, limit=limit), payload=None
    )


def compare_runs(left_trace_id: str, right_trace_id: str) -> JsonObject:
    """Compare numeric measurements using exactly two keyed aggregate reads."""
    left = factory_client.evaluation.run_measurements(left_trace_id)
    right = factory_client.evaluation.run_measurements(right_trace_id)
    left_values = _numeric_values(left)
    right_values = _numeric_values(right)
    metrics: dict[str, Any] = {}
    for name in sorted(left_values.keys() | right_values.keys()):
        left_value = left_values.get(name)
        right_value = right_values.get(name)
        metrics[name] = {
            "left": left_value,
            "right": right_value,
            "delta": right_value - left_value if left_value is not None and right_value is not None else None,
        }
    left_costs = _cost_values(left)
    right_costs = _cost_values(right)
    for currency in sorted(left_costs.keys() | right_costs.keys()):
        left_cost = left_costs.get(currency)
        right_cost = right_costs.get(currency)
        metrics["cost." + currency] = {
            "left": _exact_decimal(left_cost),
            "right": _exact_decimal(right_cost),
            "delta": _exact_decimal(right_cost - left_cost) if left_cost is not None and right_cost is not None else None,
        }
    return {
        "left": left,
        "right": right,
        "metrics": metrics,
        "changed": left_values != right_values or left_costs != right_costs,
    }


def evaluation_set_list() -> JsonObject:
    """List evaluation data sets."""
    return factory_client.evaluation.request("GET", "/api/sets", params=None, payload=None)


def evaluation_set_get(set_id: str) -> JsonObject:
    """Return one evaluation set and its recorded cases."""
    return factory_client.evaluation.request("GET", f"/api/sets/{_single_id(set_id)}", params=None, payload=None)


def evaluation_set_create(definition: dict[str, Any]) -> JsonObject:
    """Create an evaluation set from complete case definitions."""
    return factory_client.evaluation.request("POST", "/api/sets", params=None, payload=definition)


def evaluation_set_update(set_id: str, definition: dict[str, Any]) -> JsonObject:
    """Update an evaluation set's case selection and metadata."""
    return factory_client.evaluation.request("PUT", f"/api/sets/{_single_id(set_id)}", params=None, payload=definition)


def schedule_list() -> JsonObject:
    """List configured workflow schedules."""
    return orchestrator.automation("schedules", "list", "", None)


def schedule_get(schedule_id: str) -> JsonObject:
    """Return one workflow schedule."""
    return orchestrator.automation("schedules", "get", schedule_id, None)


def schedule_create(definition: dict[str, Any]) -> JsonObject:
    """Create a schedule with a pinned workflow target."""
    return orchestrator.automation("schedules", "create", "", definition)


def schedule_update(schedule_id: str, definition: dict[str, Any]) -> JsonObject:
    """Replace one schedule definition."""
    return orchestrator.automation("schedules", "update", schedule_id, definition)


def schedule_delete(schedule_id: str) -> JsonObject:
    """Delete one workflow schedule."""
    return orchestrator.automation("schedules", "delete", schedule_id, None)


def schedule_run(schedule_id: str) -> JsonObject:
    """Start one scheduled workflow immediately."""
    return orchestrator.automation("schedules", "run", schedule_id, None)


def binding_list() -> JsonObject:
    """List event Intake bindings."""
    return orchestrator.automation("intake/bindings", "list", "", None)


def binding_get(binding_id: str) -> JsonObject:
    """Return one event Intake binding."""
    return orchestrator.automation("intake/bindings", "get", binding_id, None)


def binding_create(definition: dict[str, Any]) -> JsonObject:
    """Create an event Intake binding with a pinned workflow target."""
    return orchestrator.automation("intake/bindings", "create", "", definition)


def binding_update(binding_id: str, definition: dict[str, Any]) -> JsonObject:
    """Replace one event Intake binding."""
    return orchestrator.automation("intake/bindings", "update", binding_id, definition)


def binding_delete(binding_id: str) -> JsonObject:
    """Delete one event Intake binding."""
    return orchestrator.automation("intake/bindings", "delete", binding_id, None)


def _policy_files(content: object) -> dict[str, str]:
    if not isinstance(content, str) or not content.strip():
        raise ValueError("content must be non-empty policy Markdown")
    return {"policy.md": content}


def _configuration_get(kind: str, name: str, version: str) -> JsonObject:
    if kind == "agent":
        return agents.fetch(name, version)
    if kind == "skill":
        return skills.fetch(name, version)
    if kind == "policy":
        return policies.fetch(name, version)
    if kind == "workflow":
        try:
            workflow_version = int(version.removeprefix("v"))
        except ValueError as exc:
            raise ValueError("workflow versions are positive integers") from exc
        return orchestrator.get_workflow(name, workflow_version)
    raise ValueError("kind must be agent, skill, policy, or workflow")


def _single_id(value: object) -> str:
    if not isinstance(value, str) or not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9._-]{0,127}", value):
        raise ValueError(f"invalid resource id {value!r}")
    return value


def _query(trace_id: str, kind: str, limit: int) -> dict[str, str | int]:
    if isinstance(limit, bool) or not 1 <= limit <= 500:
        raise ValueError("limit must be between 1 and 500")
    result: dict[str, str | int] = {"limit": limit}
    if trace_id:
        result["trace_id"] = trace_id
    if kind:
        if kind not in {"usage", "execution", "judge"}:
            raise ValueError("kind must be usage, execution, or judge")
        result["kind"] = kind
    return result


def _numeric_values(aggregate: object) -> dict[str, float]:
    if not isinstance(aggregate, dict):
        raise RuntimeError("evaluation returned an invalid run measurement aggregate")
    data = cast(dict[str, object], aggregate)
    if "values" not in data:
        raise RuntimeError("evaluation returned an invalid run measurement aggregate")
    raw_values = data["values"]
    if not isinstance(raw_values, dict):
        raise RuntimeError("evaluation returned an invalid run measurement aggregate")
    values: dict[str, float] = {}
    for name, value in cast(dict[object, object], raw_values).items():
        if not isinstance(name, str) or isinstance(value, bool) or not isinstance(value, int | float):
            raise RuntimeError("evaluation returned a non-numeric run measurement")
        values[name] = float(value)
    return values


def _cost_values(aggregate: object) -> dict[str, Fraction | None]:
    if not isinstance(aggregate, dict):
        raise RuntimeError("evaluation returned an invalid run measurement aggregate")
    data = cast(dict[str, object], aggregate)
    if "costs" not in data or not isinstance(data["costs"], dict):
        raise RuntimeError("evaluation returned an invalid run cost aggregate")
    costs: dict[str, Fraction | None] = {}
    for currency, raw_cost in cast(dict[object, object], data["costs"]).items():
        if not isinstance(currency, str) or not isinstance(raw_cost, dict):
            raise RuntimeError("evaluation returned an invalid run cost aggregate")
        cost = cast(dict[str, object], raw_cost)
        if cost.get("missing") is True:
            costs[currency] = None
            continue
        numerator, denominator = cost.get("amount_numerator"), cost.get("amount_denominator")
        if not isinstance(numerator, str) or not isinstance(denominator, str):
            raise RuntimeError("evaluation returned an invalid exact run cost")
        try:
            costs[currency] = Fraction(int(numerator), int(denominator))
        except (ValueError, ZeroDivisionError) as exc:
            raise RuntimeError("evaluation returned an invalid exact run cost") from exc
    return costs


def _exact_decimal(value: Fraction | None) -> str | None:
    if value is None:
        return None
    sign = "-" if value < 0 else ""
    scaled = abs(value.numerator) * 10**18 // value.denominator
    digits = str(scaled).rjust(19, "0")
    whole, fraction = digits[:-18], digits[-18:].rstrip("0")
    return sign + whole + ("." + fraction if fraction else "")


def _agent_files(system_prompt: object, settings: object) -> dict[str, Any]:
    if not isinstance(system_prompt, str):
        raise ValueError("system_prompt must be a string")
    if not isinstance(settings, dict):
        raise ValueError("settings must be a JSON object")
    return {"systemprompt.md": system_prompt, "agent.json": settings}


def _skill_files(files: object) -> dict[str, str]:
    if not isinstance(files, dict):
        raise ValueError("files must map relative file paths to text contents")
    entries = cast(dict[object, object], files)
    if not all(isinstance(path, str) and isinstance(content, str) for path, content in entries.items()):
        raise ValueError("files must map relative file paths to text contents")
    checked = cast(dict[str, str], entries)
    if "SKILL.md" not in checked:
        raise ValueError('files must include "SKILL.md"')
    return checked


REQUIREMENT = re.compile(r"\b(must|should|shall|needs?)\b", re.IGNORECASE)
WORD = re.compile(r"[A-Za-z0-9][A-Za-z0-9'_-]*")
CAPITALIZED = re.compile(r"^[A-Z][A-Za-z0-9_-]+$")
SENTENCE_END = re.compile(r"(?<=[.!?])\s+")
SESSION_ROOT = "user-sessions"
SESSION_FILE_NAME = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._-]{0,99}\.(md|txt|json)$")
TEAM_ROOT = "teams"
TEAM_FILE_NAME = re.compile(
    r"^[A-Za-z0-9][A-Za-z0-9._-]{0,99}\.(md|txt|json"
    r"|py|go|js|ts|tsx|jsx|java|kt|rs|c|h|cpp|cs|rb|php|sh|sql|html|css|yaml|yml|toml|xml)$"
)


def get_policy(policy_id: str, version: str = "latest") -> str:
    """Return the Markdown text of a policy from the policy registry.

    policy_id is the policy name, for example "coding-standards". version is a
    version such as "v3", or "latest" for the newest one. If the policy or
    version does not exist, a message saying so is returned instead.
    """
    try:
        policy = policies.fetch(policy_id, version)
    except NotFoundError:
        return f"Policy {policy_id!r} version {version!r} does not exist."
    text: str = policy["files"]["policy.md"]
    return text


def get_artifact(object_id: str) -> str:
    """Return the text content of an artifact stored in the blobstore.

    object_id is a slash-separated path such as "runs/42/task.md". Each segment
    may contain letters, digits, ".", "_" and "-", and must not start with ".".
    Fails if the artifact does not exist.
    """
    return blobstore.get(object_id)


def put_artifact(object_id: str, content: str) -> str:
    """Store text content in the blobstore under object_id and return the object_id.

    Use runs/<trace>/artifacts/<name> with the trace returned by list_artifacts.
    Existing objects cannot be overwritten. The assignment supplies creator and trace.
    """
    import runtime

    assignment = runtime.current.get()
    blobstore.put(object_id, content, assignment["agent"], assignment["trace"], create_only=True)
    return object_id


def list_artifacts(prefix: str = "") -> JsonObject:
    """List the immediate children of a prefix in the blobstore.

    Omit prefix to list the current run. Subdirectories must belong to that run.
    Returns {"prefix", "directories": [names], "objects": [{"id", "size",
    "created", "creator", "trace_id"}]}. Fails if the prefix does not exist.
    """
    if not prefix:
        import runtime

        prefix = f"runs/{runtime.current.get()['trace']}"
    return blobstore.list(prefix)


def analyze_task_complexity(object_id: str) -> JsonObject:
    """Estimate how complex the task described in a blobstore artifact is.

    The assessment is a deterministic heuristic, not a judgement of meaning:
    - words: number of words.
    - sentences: number of sentences (text split at ".", "!" or "?" and at line breaks).
    - requirements: sentences containing "must", "should", "shall", "need" or "needs".
    - components: distinct capitalized words that do not start a sentence,
      a rough proxy for the number of systems or components mentioned.
    - score from 1 to 5: starts at 1 and adds one point each for more than 200
      words, more than 800 words, 5 or more requirements, and 10 or more components.
    - reasons: one short string per point added, or one saying the task is small.
    """
    return {"object_id": object_id, **_assess(blobstore.get(object_id))}


def list_session_files(session: str) -> JsonObject:
    """List the files of an interactive chat session.

    session is the session path given in your instructions, for example
    "user-sessions/<trace-id>/<step-id>"; pass it unchanged. A team member
    passes its team path, for example "teams/<trace-id>/<step-id>", to list the
    workspace files that all members of the team share. Returns
    {"session", "files": [{"name", "size"}]} with size in bytes. The list is
    empty when the session has no files yet. Use the names with
    read_session_file, search_session_files and write_session_file.
    """
    return {"session": _session(session), "files": _session_files(session)}


def read_session_file(session: str, name: str, start_line: int = 0, end_line: int = 0) -> str:
    """Return a session file as numbered lines, like "cat -n".

    session is the session path (or team path) given in your instructions. name
    is a file name from list_session_files, for example "notes.md". Lines are
    numbered from 1.
    start_line and end_line select an inclusive range: start_line=10,
    end_line=20 returns lines 10 to 20. 0 means open: start_line=0 starts at the
    first line and end_line=0 reads to the last line, so leaving both at 0
    returns the whole file. An end_line past the end of the file stops at the
    last line. Each output line is the line number, a tab, then the text. If the
    range is outside the file, a message with the file's line count is returned
    instead. Fails if the file does not exist.
    """
    lines = blobstore.get(_session_file(session, name)).splitlines()
    total = len(lines)
    if start_line < 0 or end_line < 0:
        return f"Invalid range: start_line and end_line must be 0 or greater. {name} has {total} lines."
    if total == 0:
        return f"{name} is empty."
    first = start_line if start_line > 0 else 1
    last = min(end_line or total, total)
    if first > total:
        return f"Line {first} is outside {name}, which has {total} lines."
    if last < first:
        return f"Invalid range: end_line {end_line} is before start_line {first}. {name} has {total} lines."
    return "\n".join(f"{number:6d}\t{lines[number - 1]}" for number in range(first, last + 1))


def search_session_files(session: str, pattern: str, name: str = "") -> JsonObject:
    """Search the session files line by line with a regular expression.

    session is the session path (or team path) given in your instructions.
    pattern is a Python "re" regular expression matched anywhere in a line; it is case-sensitive
    unless it starts with "(?i)". name limits the search to one file from
    list_session_files; leave it "" to search every file of the session.
    Returns {"matches": [{"file", "line", "text"}], "truncated"}: line is the
    1-based line number, usable as start_line and end_line of read_session_file,
    and text is the matching line (shortened when very long). At most 200
    matches are returned; "truncated" is true when there were more, so narrow
    the pattern or search a single file. Fails with a message when pattern is
    not a valid regular expression.
    """
    try:
        regex = re.compile(pattern)
    except (re.error, OverflowError, RecursionError) as exc:
        raise ValueError(f"invalid regular expression {pattern!r}: {exc}") from exc
    names = [name] if name else [entry["name"] for entry in _session_files(session)]
    texts = [(file_name, blobstore.get(_session_file(session, file_name))) for file_name in names]
    return _within(_search_seconds(), lambda: _search(regex, texts), "the search took too long; simplify the pattern")


def _search(regex: re.Pattern[str], texts: list[tuple[str, str]]) -> dict[str, Any]:
    max_search_matches = config_int("max_search_matches")
    max_match_text = config_int("max_match_text")
    matches: list[dict[str, Any]] = []
    for file_name, text in texts:
        for number, line in enumerate(text.splitlines(), start=1):
            if not regex.search(line):
                continue
            if len(matches) == max_search_matches:
                return {"matches": matches, "truncated": True}
            matches.append({"file": file_name, "line": number, "text": line[:max_match_text]})
    return {"matches": matches, "truncated": False}


def _within[T](seconds: float, work: Callable[[], T], message: str) -> T:
    """Run work in a child process and stop it after seconds.

    Python's re has no timeout, and a pattern such as (a+)+$ can run for hours on
    one line; a child process is the only way to stop it.
    """
    context = multiprocessing.get_context("fork")
    receiver, sender = context.Pipe(duplex=False)

    def run() -> None:
        try:
            sender.send((True, work()))
        except Exception as exc:  # reported to the caller below
            sender.send((False, str(exc)))

    child = context.Process(target=run, daemon=True)
    child.start()
    sender.close()
    try:
        if not receiver.poll(seconds):
            raise ValueError(message)
        ok, value = receiver.recv()
    finally:
        if child.is_alive():
            child.terminate()
        child.join(1)
        receiver.close()
    if not ok:
        raise ValueError(value)
    result: T = value
    return result


def write_session_file(session: str, name: str, content: str) -> str:
    """Store text as a file of the session and return its object ID.

    session is the session path given in your instructions. name is the file
    name: it starts with a letter or digit, may contain letters, digits, ".",
    "_" and "-", and must end in ".md", ".txt" or ".json", for example
    "summary.md". No folders. content is the complete new text of the file; an
    existing file with that name is replaced, so to change a file read it first
    and write back the whole text.

    When session is a team path such as "teams/<trace-id>/<step-id>", the file
    goes into the workspace shared by all team members, and code files are
    allowed too: .py .go .js .ts .tsx .jsx .java .kt .rs .c .h .cpp .cs .rb .php
    .sh .sql .html .css .yaml .yml .toml .xml, for example
    write_session_file(session="teams/t1/build", name="main.py", content="print(1)").
    """
    object_id = _session_file(session, name)
    blobstore.put(object_id, content, "tool-gateway", session.split("/")[1], False)
    return object_id


def list_channels(team: str, member: str) -> JsonObject:
    """List your message channels in a team and how many unpulled messages are waiting.

    team is the team path given in your instructions, for example
    "teams/<trace-id>/<step-id>"; pass it unchanged. member is your own member
    name in the team, also given in your instructions, for example "coder".
    Example: list_channels(team="teams/t1/build", member="coder").
    Returns {"team", "member", "channels": [{"id", "members", "with", "description",
    "unread", "direction", "can_send"}]}. id is the channel ID to pass to send_message
    and pull_messages. members lists all participants on that channel (including group
    channels and human). unread is the count of unpulled messages from other members.
    direction is "both" when you and others may send, "send" when only you may send,
    and "receive" when you cannot send.
    """
    checked_team = _team_path(team)
    return orchestrator.list_team_channels(checked_team, member)


def send_message(team: str, member: str, channel: str, text: str) -> JsonObject:
    """Send a message to one of your team channels.

    team is the team path and member is your own member name, both given in
    your instructions. channel is a channel ID from list_channels, for example
    "coder--lead" or "planning". text is the complete message, at most 100000
    characters; it must not be empty. Put everything the recipients need into
    the text, or name the workspace file that holds it.
    Example: send_message(team="teams/t1/build", member="lead",
    channel="coder--lead", text="Write main.py as described in input-clarify.md.").
    Returns {"channel", "seq", "to", "recipients"}: seq is the message stream sequence
    and recipients are the other channel members who will receive it. Delivery
    happens asynchronously via JetStream; do not poll pull_messages in a loop.
    Fails with a message when the channel is not one of yours or you cannot send on it.
    """
    checked_team = _team_path(team)
    if not _is_text(text) or not text.strip():
        raise ValueError("text is empty: pass the complete message as text")
    max_message_text = config_int("max_message_text")
    if len(text) > max_message_text:
        raise ValueError(
            f"text has {len(text)} characters, the limit is {max_message_text}: write the content to a "
            "workspace file with write_session_file and send a short message naming the file"
        )
    return orchestrator.post_team_message(checked_team, member, channel, text)


def _checked_pull_limit(value: object) -> int:
    max_pull_limit = config_int("max_pull_limit")
    if isinstance(value, bool) or not isinstance(value, int) or not 1 <= value <= max_pull_limit:
        raise ValueError(f"limit must be an integer between 1 and {max_pull_limit}")
    return value


def pull_messages(team: str, member: str, channel: str, limit: int = 10) -> JsonObject:
    """Pull and acknowledge the next batch of unpulled messages from one of your team channels.

    team is the team path and member is your own member name, both given in your
    instructions. channel is a channel ID from list_channels, for example
    "coder--lead" or "planning". limit is how many messages to pull (1 to 100, default 10).
    Example: pull_messages(team="teams/t1/build", member="coder", channel="coder--lead").
    Returns {"channel", "messages": [{"seq", "from", "text", "sent"}], "remaining"}:
    each pulled message is acknowledged on JetStream so remaining drops accordingly.
    Do not call pull_messages in a tight loop when remaining is 0.
    """
    checked_team = _team_path(team)
    return orchestrator.pull_team_messages(checked_team, member, channel, _checked_pull_limit(limit))


def finish_team(team: str, member: str, files: list[str], summary: str) -> str:
    """Finish the team's work and name the workspace files that are its result. Only the lead may call this.

    team is the team path and member is your own member name, both given in
    your instructions. files is the list of workspace file names that are the
    result, for example ["main.py", "test_main.py"]; it must not be empty and
    every file must already exist in the workspace (check with
    list_session_files, passing the team path as session). summary is a short
    text saying what was built.
    Example: finish_team(team="teams/t1/build", member="lead",
    files=["main.py", "test_main.py"], summary="Calculator with unit tests.").
    Call it once, when all work is done and reviewed; the team stops after it.
    Returns a confirmation. Fails with a message when you are not the lead or
    when a file is missing.
    """
    info = _team(team)
    _team_member(info, member)
    if member != info.get("lead"):
        raise ValueError(f"only the lead {info.get('lead')!r} can finish the team: send your result to the lead with send_message instead")
    if not _is_text_list(files) or not files:
        raise ValueError('files is empty: pass the names of the result files, for example ["main.py"]')
    for name in files:
        _team_file(team, name)
    existing = sorted(entry["name"] for entry in _session_files(team))
    missing = [name for name in files if name not in existing]
    if missing:
        raise ValueError(
            f"these files do not exist in the workspace: {missing}. Existing files: {existing}. "
            "Write them with write_session_file or correct the names, then call finish_team again"
        )
    finished = {"summary": summary, "files": files, "finished_at": _now()}
    raw_trace = info.get("trace_id")
    blobstore.put(f"{team}/finished.json", json.dumps(finished), "tool-gateway", raw_trace if isinstance(raw_trace, str) else "", False)
    return f"Team finished. Result files: {', '.join(files)}."


def shutdown_run(
    trace_id: str,
    mode: str = "cooperative",
    step: str = "",
    reason: str = "",
) -> JsonObject:
    """Stop a running workflow run or step cooperatively or forcibly.

    Only agents explicitly granted factory/shutdown_run can call this tool.
    trace_id must be a 32-character lowercase hex trace ID.
    mode must be "cooperative" (default: stops pings cleanly and lets in-flight work finish
    into downstream steps) or "forced" (cancels immediately).
    """
    cleaned_trace = trace_id.strip()
    if len(cleaned_trace) != 32 or any(c not in "0123456789abcdef" for c in cleaned_trace):
        raise ValueError("trace_id must be 32 lowercase hex characters")
    cleaned_mode = (mode or "cooperative").strip()
    if cleaned_mode not in ("cooperative", "forced"):
        raise ValueError("mode must be 'cooperative' or 'forced'")
    cleaned_step = step.strip()
    if cleaned_step and not valid_id(cleaned_step):
        raise ValueError("step must be a valid step identifier")
    return orchestrator.shutdown_run(
        trace_id=cleaned_trace,
        mode=cleaned_mode,
        step=cleaned_step,
        reason=reason.strip(),
        requested_by="",
    )


def stop_devpod(pod: str) -> JsonObject:
    """Delete an active dev pod by ID. Idempotent when already gone.

    Only agents explicitly granted factory/stop_devpod can call this tool.
    """
    cleaned_pod = pod.strip()
    if not cleaned_pod or "/" in cleaned_pod or not valid_id(cleaned_pod):
        raise ValueError("pod must be a valid dev pod identifier")
    try:
        response = connectors.client.delete(f"/api/devpods/{cleaned_pod}")
    except Exception as exc:
        raise RuntimeError(f"connectors did not answer: {type(exc).__name__}") from exc
    if response.status_code == 404:
        return {"pod": cleaned_pod, "stopped": True, "already_gone": True}
    if response.is_error:
        raise RuntimeError(f"stop devpod {cleaned_pod!r}: HTTP {response.status_code}: {response.text.strip()}")
    return {"pod": cleaned_pod, "stopped": True}


def _is_text(value: object) -> bool:
    """Report whether an argument is a string; a direct call can pass any value."""
    return isinstance(value, str)


def _is_text_list(value: object) -> bool:
    """Report whether an argument is a list of strings; a direct call can pass any value."""
    return isinstance(value, list) and all(isinstance(item, str) for item in cast(list[object], value))


def _now() -> str:
    """Return the UTC time as RFC 3339 with microseconds, so messages of two queues order by it."""
    return datetime.now(UTC).strftime("%Y-%m-%dT%H:%M:%S.%fZ")


def _is_team(path: str) -> bool:
    return path.startswith(TEAM_ROOT + "/")


def _team_path(team: str) -> str:
    segments = team.split("/")
    if len(segments) < 3 or segments[0] != TEAM_ROOT or "\n" in team or not valid_id(team):
        raise ValueError(f'invalid team {team!r}: use the team path given in your instructions, such as "{TEAM_ROOT}/<trace-id>/<step-id>"')
    return team


def _team_file(team: str, name: str) -> str:
    if not TEAM_FILE_NAME.fullmatch(name):
        raise ValueError(
            f"invalid file name {name!r}: use letters, digits, '.', '_' and '-', start with a letter or "
            "digit, and end in .md, .txt, .json or a code extension such as .py, .go, .js, .ts, .html or .yaml"
        )
    return f"{_team_path(team)}/files/{name}"


def _team(team: str) -> dict[str, Any]:
    try:
        info: dict[str, Any] = json.loads(blobstore.get(f"{_team_path(team)}/team.json"))
        return info
    except NotFoundError:
        raise ValueError(f"team {team!r} does not exist: use the team path given in your instructions unchanged") from None


def _team_member(info: dict[str, Any], member: str) -> None:
    raw_members = info.get("members")
    entries = cast(list[dict[str, Any]], raw_members) if isinstance(raw_members, list) else []
    names = [str(entry["name"]) for entry in entries]
    if member not in names:
        raise ValueError(f"{member!r} is not a member of this team: pass your own member name as member. Members: {names}")


def _session(session: str) -> str:
    if _is_team(session):
        return _team_path(session)
    segments = session.split("/")
    # valid_id anchors with "$", which also matches before a trailing newline in a segment.
    if len(segments) < 3 or segments[0] != SESSION_ROOT or "\n" in session or not valid_id(session):
        raise ValueError(
            f'invalid session {session!r}: use the session path given in your instructions, such as "{SESSION_ROOT}/<trace-id>/<step-id>"'
        )
    return session


def _session_file(session: str, name: str) -> str:
    if _is_team(session):
        return _team_file(session, name)
    if not SESSION_FILE_NAME.fullmatch(name):
        raise ValueError(
            f"invalid file name {name!r}: use letters, digits, '.', '_' and '-', "
            "start with a letter or digit, and end in .md, .txt or .json"
        )
    return f"{_session(session)}/files/{name}"


def _session_files(session: str) -> list[dict[str, Any]]:
    try:
        listing = blobstore.list(f"{_session(session)}/files")
    except NotFoundError:
        return []
    files = [{"name": entry["id"].rsplit("/", 1)[-1], "size": entry.get("size")} for entry in listing["objects"]]
    pattern = TEAM_FILE_NAME if _is_team(session) else SESSION_FILE_NAME
    return [entry for entry in files if pattern.match(entry["name"])]


def _sentences(text: str) -> list[str]:
    return [s.strip() for line in text.splitlines() for s in SENTENCE_END.split(line) if s.strip()]


def _assess(text: str) -> dict[str, Any]:
    sentences = _sentences(text)
    words = len(WORD.findall(text))
    requirements = sum(1 for s in sentences if REQUIREMENT.search(s))
    components = {w for s in sentences for w in WORD.findall(s)[1:] if CAPITALIZED.match(w)}
    reasons: list[str] = []
    if words > 200:
        reasons.append(f"more than 200 words ({words})")
    if words > 800:
        reasons.append(f"more than 800 words ({words})")
    if requirements >= 5:
        reasons.append(f"5 or more requirements ({requirements})")
    if len(components) >= 10:
        reasons.append(f"10 or more components mentioned ({len(components)})")
    score = 1 + len(reasons)
    if not reasons:
        reasons.append("short text with few requirements and components")
    return {
        "words": words,
        "sentences": len(sentences),
        "requirements": requirements,
        "components": len(components),
        "score": score,
        "reasons": reasons,
    }
