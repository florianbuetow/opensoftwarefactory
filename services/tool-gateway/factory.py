"""HTTP clients for the factory services that tools call."""

import os
import re
from pathlib import Path
from typing import Any, cast
from urllib.parse import quote

import httpx

SEGMENT = re.compile(r"^[A-Za-z0-9_-][A-Za-z0-9._-]*$")
REGISTRY_SEGMENT = re.compile(r"^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$")
REGISTRY_VERSION = re.compile(r"^v[1-9][0-9]*$")
WORKFLOW_SEGMENT = re.compile(r"^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$")
WORKFLOW_VERSION_SEGMENT = re.compile(r"^v\d+$")
TRACE_ID_PATTERN = re.compile(r"^[0-9a-f]{32}$")
TIMEOUT = 10.0


CONFIG_KEYS = (
    "max_name_depth",
    "watch_interval_seconds",
    "max_error_text",
    "search_seconds",
    "max_message_text",
    "max_pull_limit",
    "max_search_matches",
    "max_match_text",
)


def _parse_config_line(raw_line: str, lineno: int) -> tuple[str, int] | None:
    line = raw_line.split("#", 1)[0].strip()
    if not line:
        return None
    if ":" not in line:
        raise ValueError(f"invalid tool-gateway config line {lineno}: {raw_line!r}")
    key, raw_value = (part.strip() for part in line.split(":", 1))
    if key not in CONFIG_KEYS:
        raise ValueError(f"unknown tool-gateway configuration key {key!r}")
    try:
        parsed = int(raw_value, 10)
    except ValueError as exc:
        raise ValueError(f"tool-gateway configuration key {key!r} must be a positive integer") from exc
    if parsed <= 0:
        raise ValueError(f"tool-gateway configuration key {key!r} must be positive")
    return key, parsed


def load_config(path: str | Path) -> dict[str, int]:
    """Load and validate the tool-gateway YAML configuration file."""
    raw_path = str(path)
    try:
        text = Path(raw_path).read_text(encoding="utf-8")
    except OSError as exc:
        raise ValueError(f"cannot read tool-gateway config {raw_path!r}: {exc}") from exc
    values: dict[str, int] = {}
    for lineno, raw_line in enumerate(text.splitlines(), start=1):
        entry = _parse_config_line(raw_line, lineno)
        if entry is None:
            continue
        key, parsed = entry
        if key in values:
            raise ValueError(f"duplicate tool-gateway configuration key {key!r}")
        values[key] = parsed
    for key in CONFIG_KEYS:
        if key not in values:
            raise ValueError(f"required tool-gateway configuration key {key!r} is missing")
    return values


def load_env_config() -> dict[str, int]:
    """Load and validate the tool-gateway YAML configuration referenced by CONFIG_PATH."""
    return load_config(required_env("CONFIG_PATH"))


def config_int(key: str) -> int:
    """Return one required positive integer value from the tool-gateway configuration."""
    return load_env_config()[key]


def max_name_depth() -> int:
    """Return the configured maximum slash-separated name depth."""
    return config_int("max_name_depth")


class NotFoundError(LookupError):
    """The requested object, prefix or policy does not exist."""


def valid_id(object_id: str) -> bool:
    """Report whether object_id is a slash-separated ID the blobstore accepts."""
    if not object_id or len(object_id) > 512:
        return False
    return all(SEGMENT.match(segment) for segment in object_id.split("/"))


def _check_id(object_id: str) -> str:
    if not valid_id(object_id):
        raise ValueError(f"invalid object id {object_id!r}: use slash-separated segments of letters, digits, '.', '_' and '-'")
    return object_id


def _is_int(value: object) -> bool:
    """Report whether a value that arrived from outside is an integer and not a boolean."""
    return isinstance(value, int) and not isinstance(value, bool)


def _raise_for_status(response: httpx.Response, what: str) -> None:
    if response.status_code == 404:
        raise NotFoundError(f"{what} not found")
    if response.is_error:
        raise RuntimeError(f"{what}: HTTP {response.status_code}: {response.text.strip()}")


def _error_message(response: httpx.Response) -> str:
    try:
        payload: Any = response.json()
    except ValueError:
        payload = None
    if isinstance(payload, dict):
        data = cast(dict[str, Any], payload)
        error = data.get("error")
        if isinstance(error, str) and error.strip():
            return error.strip()
    text = response.text.strip()
    return text or f"HTTP {response.status_code}"


def _raise_for_write(response: httpx.Response, what: str) -> None:
    if 400 <= response.status_code < 500:
        raise ValueError(_error_message(response))
    if response.is_error:
        raise RuntimeError(f"{what}: HTTP {response.status_code}: {_error_message(response)}")


def _check_registry_name(name: object, kind: str) -> str:
    limit = max_name_depth()
    err = f"invalid {kind} name {name!r}: use up to {limit} lowercase segments of letters, digits, and dashes separated by /"
    if not isinstance(name, str) or not name or "\n" in name:
        raise ValueError(err)
    parts = name.split("/")
    if len(parts) > limit or any(
        not REGISTRY_SEGMENT.fullmatch(part) or part == "latest" or REGISTRY_VERSION.fullmatch(part) for part in parts
    ):
        raise ValueError(err)
    return name


def _check_registry_version(version: object) -> str:
    if not isinstance(version, str) or not REGISTRY_VERSION.fullmatch(version):
        raise ValueError(f"invalid base_version {version!r}: expected a version such as 'v1'")
    return version


def _check_workflow_name(name: object) -> str:
    limit = max_name_depth()
    if not isinstance(name, str) or not name or "\n" in name:
        raise ValueError(f"invalid workflow name {name!r}: use up to {limit} segments of letters, digits, and dashes separated by /")
    parts = name.split("/")
    if len(parts) > limit or any(not WORKFLOW_SEGMENT.fullmatch(part) or WORKFLOW_VERSION_SEGMENT.fullmatch(part) for part in parts):
        raise ValueError(f"invalid workflow name {name!r}: use up to {limit} segments of letters, digits, and dashes separated by /")
    return name


def _check_workflow_version(version: object) -> int:
    if isinstance(version, bool) or not isinstance(version, int) or version < 1:
        raise ValueError(f"invalid workflow_version {version!r}: expected a positive integer such as 1")
    return version


def _check_trace_id(trace_id: object) -> str:
    if not isinstance(trace_id, str) or not TRACE_ID_PATTERN.fullmatch(trace_id):
        raise ValueError("trace_id must be 32 lowercase hexadecimal characters")
    return trace_id


class Blobstore:
    """The blobstore service, which keeps artifacts as text under slash-separated IDs."""

    def __init__(self, base_url: str, transport: httpx.BaseTransport | None) -> None:
        self.client = httpx.Client(base_url=base_url, timeout=TIMEOUT, transport=transport)

    def get(self, object_id: str) -> str:
        """Return the text of an object; NotFoundError if it does not exist."""
        response = self.client.get(f"/blobs/{_check_id(object_id)}")
        _raise_for_status(response, f"object {object_id!r}")
        return response.text

    def put(self, object_id: str, content: str, creator: str, trace_id: str) -> None:
        """Store content under object_id with its creator and trace ID as metadata."""
        headers = {"X-Creator": creator, "X-Trace-Id": trace_id}
        response = self.client.put(f"/blobs/{_check_id(object_id)}", content=content.encode(), headers=headers)
        _raise_for_status(response, f"object {object_id!r}")

    def list(self, prefix: str) -> dict[str, Any]:
        """Return the immediate children of a prefix; NotFoundError if it does not exist."""
        prefix = prefix.strip("/")
        if prefix:
            _check_id(prefix)
        response = self.client.get(f"/list/{prefix}")
        _raise_for_status(response, f"prefix {prefix!r}")
        listing: dict[str, Any] = response.json()
        return listing

    def meta(self, object_id: str) -> dict[str, Any]:
        """Return the metadata of an object; NotFoundError if it does not exist."""
        response = self.client.get(f"/meta/{_check_id(object_id)}")
        _raise_for_status(response, f"object {object_id!r}")
        metadata: dict[str, Any] = response.json()
        return metadata


class PolicyRegistry:
    """The policy registry service, which keeps versioned policies."""

    def __init__(self, base_url: str, transport: httpx.BaseTransport | None) -> None:
        self.client = httpx.Client(base_url=base_url, timeout=TIMEOUT, transport=transport)

    def fetch(self, policy_id: str, version: str) -> dict[str, Any]:
        """Return {"name","version","created","creator","files":{"policy.md": ...}}."""
        if not SEGMENT.match(policy_id) or not SEGMENT.match(version):
            raise ValueError(f"invalid policy id or version: {policy_id!r} {version!r}")
        response = self.client.get(f"/policies/{quote(policy_id)}/{quote(version)}")
        _raise_for_status(response, f"policy {policy_id!r} version {version!r}")
        policy: dict[str, Any] = response.json()
        return policy


class Connectors:
    """The connector service, which checks and runs every tool call on a dev pod."""

    # A command in a dev pod may run for ten minutes; the call must outlast it.
    TOOL_TIMEOUT = 660.0

    def __init__(self, base_url: str, transport: httpx.BaseTransport | None) -> None:
        self.client = httpx.Client(base_url=base_url, timeout=self.TOOL_TIMEOUT, transport=transport)

    def tool(self, pod: str, tool: str, args: dict[str, Any], agent: str, run: str) -> object:
        """Run one dev pod tool and return its result.

        A call the connector service refuses raises ValueError with the message
        written for the agent: what was refused, why, and what to do instead.
        """
        if not SEGMENT.match(pod or ""):
            raise ValueError(
                "this run has no dev pod, so the dev pod tools cannot be used: the workflow needs a devpod step before this step"
            )
        try:
            response = self.client.post(f"/api/devpods/{quote(pod)}/tool", json={"tool": tool, "args": args, "agent": agent, "run": run})
        except httpx.HTTPError as exc:
            raise RuntimeError(f"the connector service did not answer {tool}: {type(exc).__name__}") from exc
        if response.is_error:
            raise RuntimeError(f"connector service: HTTP {response.status_code}: {response.text.strip()}")
        answer: dict[str, Any] = response.json()
        if not answer.get("ok"):
            raise ValueError(answer.get("error") or f"{tool} was refused without a reason")
        return answer.get("result")

    def skill(self, pod: str, agent: str, run: str, version: str, skill: str, tool: str, args: dict[str, Any]) -> object:
        """Read or run a carried skill through the connector service."""
        try:
            response = self.client.post(
                "/api/skills/tool",
                json={"tool": tool, "pod": pod, "agent": agent, "run": run, "version": version, "skill": skill, "args": args},
                timeout=None,
            )
        except httpx.HTTPError as exc:
            raise RuntimeError(f"the connector service did not answer {tool}: {type(exc).__name__}") from exc
        if response.is_error:
            raise RuntimeError(f"connector service: HTTP {response.status_code}: {response.text.strip()}")
        answer: dict[str, Any] = response.json()
        if not answer.get("ok"):
            raise ValueError(answer.get("error") or f"{tool} was refused without a reason")
        return answer.get("result")


class TraceEvidence:
    """Read-only, bounded access to execution evidence; never accepts arbitrary URLs or SQL."""

    def __init__(self, base_url: str, transport: httpx.BaseTransport | None) -> None:
        self.client = httpx.Client(base_url=base_url, timeout=TIMEOUT, transport=transport)

    def read(self, trace_id: str, execution_id: str, cursor: str, limit: int) -> dict[str, Any]:
        """Return one page of the spans and artifact references of a workflow execution."""
        self._validate_scope(trace_id, execution_id)
        if not _is_int(limit) or not 1 <= limit <= 500:
            raise ValueError("limit must be between 1 and 500")
        if len(cursor) > 2048:
            raise ValueError("cursor is too long")
        response = self.client.get(
            "/api/evidence", params={"trace_id": trace_id, "execution_id": execution_id, "cursor": cursor, "limit": limit}
        )
        _raise_for_status(response, "trace evidence")
        page: dict[str, Any] = response.json()
        return page

    @staticmethod
    def _validate_scope(trace_id: str, execution_id: str) -> None:
        if not re.fullmatch(r"[0-9a-f]{32}", trace_id):
            raise ValueError("trace_id must be 32 lowercase hexadecimal characters")
        if not execution_id or len(execution_id) > 255 or any(ord(c) < 32 for c in execution_id):
            raise ValueError("execution_id must identify the target workflow execution")

    def artifact(self, trace_id: str, execution_id: str, artifact_id: str) -> dict[str, Any]:
        """Return an artifact that belongs to the evidence of a workflow execution."""
        self._validate_scope(trace_id, execution_id)
        _check_id(artifact_id)
        response = self.client.get(
            "/api/evidence/artifact", params={"trace_id": trace_id, "execution_id": execution_id, "artifact_id": artifact_id}
        )
        _raise_for_status(response, "execution artifact")
        artifact: dict[str, Any] = response.json()
        return artifact

    def list_workflow_traces(self, workflow_name: str, workflow_version: int) -> dict[str, Any]:
        """Return completed execution traces for a pinned workflow version."""
        checked_name = _check_workflow_name(workflow_name)
        checked_version = _check_workflow_version(workflow_version)
        try:
            response = self.client.get("/api/evidence/traces", params={"workflow": checked_name, "workflow_version": str(checked_version)})
        except httpx.HTTPError as exc:
            raise RuntimeError(f"evaluation service did not answer: {type(exc).__name__}") from exc
        _raise_for_write(response, f"workflow traces for {checked_name!r} v{checked_version}")
        result: dict[str, Any] = response.json()
        return result


class VersionedRegistry:
    """Client for the versioned registry service (agents or skills)."""

    def __init__(self, base_url: str, prefix: str, transport: httpx.BaseTransport | None) -> None:
        self.prefix = prefix
        self.client = httpx.Client(base_url=base_url, timeout=TIMEOUT, transport=transport)

    def _post(self, name: str, files: dict[str, Any], params: dict[str, str]) -> dict[str, Any]:
        checked_name = _check_registry_name(name, self.prefix)
        path = f"/{self.prefix}/" + "/".join(quote(segment, safe="") for segment in checked_name.split("/"))
        try:
            response = self.client.post(path, params=params, json={"files": files}, headers={"X-Creator": "tool-gateway"})
        except httpx.HTTPError as exc:
            raise RuntimeError(f"{self.prefix} registry did not answer: {type(exc).__name__}") from exc
        _raise_for_write(response, f"{self.prefix} {checked_name!r}")
        stored: dict[str, Any] = response.json()
        return {"name": stored["name"], "version": stored["version"]}

    def create(self, name: str, files: dict[str, Any]) -> dict[str, Any]:
        """Store the first version of a new entry; fails if the name already exists."""
        return self._post(name, files, {"create": "true"})

    def update(self, name: str, base_version: str, files: dict[str, Any]) -> dict[str, Any]:
        """Store the next version of an existing entry when latest matches base_version."""
        checked_version = _check_registry_version(base_version)
        return self._post(name, files, {"base_version": checked_version})


class Orchestrator:
    """Client for the orchestrator service's versioned workflow API."""

    def __init__(self, base_url: str, transport: httpx.BaseTransport | None) -> None:
        self.client = httpx.Client(base_url=base_url, timeout=TIMEOUT, transport=transport)

    def _post_workflow(self, name: str, definition: object, params: dict[str, str]) -> dict[str, Any]:
        checked_name = _check_workflow_name(name)
        if not isinstance(definition, dict):
            raise ValueError("definition must be a JSON object")
        payload = cast(dict[str, Any], definition)
        path = f"/api/workflows/{quote(checked_name, safe='')}/versions"
        try:
            response = self.client.post(path, params=params, json=payload, headers={"X-Creator": "tool-gateway"})
        except httpx.HTTPError as exc:
            raise RuntimeError(f"orchestrator did not answer: {type(exc).__name__}") from exc
        _raise_for_write(response, f"workflow {checked_name!r}")
        stored: dict[str, Any] = response.json()
        return {"name": stored["name"], "version": stored["version"]}

    def create_workflow(self, name: str, definition: dict[str, Any]) -> dict[str, Any]:
        """Store version 1 of a new workflow; fails if the name already exists."""
        return self._post_workflow(name, definition, {"create": "true"})

    def update_workflow(self, name: str, base_version: int, definition: dict[str, Any]) -> dict[str, Any]:
        """Store the next version of an existing workflow when latest matches base_version."""
        checked_version = _check_workflow_version(base_version)
        return self._post_workflow(name, definition, {"base_version": str(checked_version)})

    def start_workflow(self, workflow_name: str, workflow_version: int, input_artifact_id: str) -> dict[str, Any]:
        """Start a pinned workflow version asynchronously with an existing input artifact."""
        checked_name = _check_workflow_name(workflow_name)
        checked_version = _check_workflow_version(workflow_version)
        checked_input = _check_id(input_artifact_id)
        path = f"/api/workflows/{quote(checked_name, safe='')}/runs"
        try:
            response = self.client.post(
                path,
                params={"version": str(checked_version), "input": checked_input},
                headers={"X-Creator": "tool-gateway"},
            )
        except httpx.HTTPError as exc:
            raise RuntimeError(f"orchestrator did not answer: {type(exc).__name__}") from exc
        _raise_for_write(response, f"workflow {checked_name!r}")
        started: dict[str, Any] = response.json()
        trace_id = started.get("trace_id")
        execution_id = started.get("execution_id")
        valid_trace = isinstance(trace_id, str) and bool(TRACE_ID_PATTERN.fullmatch(trace_id))
        if not valid_trace or not isinstance(execution_id, str) or not execution_id:
            raise RuntimeError("orchestrator did not return trace_id and execution_id")
        return {"trace_id": trace_id, "execution_id": execution_id}

    def workflow_status(self, trace_id: str) -> dict[str, Any]:
        """Return the current or terminal status of a workflow run."""
        checked_trace = _check_trace_id(trace_id)
        try:
            response = self.client.get(f"/api/runs/{checked_trace}")
        except httpx.HTTPError as exc:
            raise RuntimeError(f"orchestrator did not answer: {type(exc).__name__}") from exc
        _raise_for_write(response, f"workflow run {checked_trace!r}")
        status: dict[str, Any] = response.json()
        return status

    def list_team_channels(self, team: str, member: str) -> dict[str, Any]:
        """List channels and unread counts for a team member via the orchestrator."""
        checked_team = _check_id(team)
        try:
            response = self.client.get("/internal/teams/channels", params={"team": checked_team, "member": member})
        except httpx.HTTPError as exc:
            raise RuntimeError(f"orchestrator did not answer: {type(exc).__name__}") from exc
        _raise_for_write(response, f"team channels {checked_team!r}")
        result: dict[str, Any] = response.json()
        return result

    def pull_team_messages(self, team: str, member: str, channel: str, limit: int) -> dict[str, Any]:
        """Pull and acknowledge unread messages for a member on one team channel."""
        checked_team = _check_id(team)
        try:
            response = self.client.post(
                "/internal/teams/pull",
                json={"team": checked_team, "member": member, "channel": channel, "limit": limit},
            )
        except httpx.HTTPError as exc:
            raise RuntimeError(f"orchestrator did not answer: {type(exc).__name__}") from exc
        _raise_for_write(response, f"pull messages {checked_team!r}/{channel!r}")
        result: dict[str, Any] = response.json()
        return result

    def post_team_message(self, team: str, member: str, channel: str, text: str) -> dict[str, Any]:
        """Publish a message from a team member to a team channel via JetStream."""
        checked_team = _check_id(team)
        try:
            response = self.client.post(
                "/api/teams/messages",
                json={"team": checked_team, "channel": channel, "from": member, "text": text},
            )
        except httpx.HTTPError as exc:
            raise RuntimeError(f"orchestrator did not answer: {type(exc).__name__}") from exc
        _raise_for_write(response, f"send message {checked_team!r}/{channel!r}")
        result: dict[str, Any] = response.json()
        return result

    def shutdown_run(
        self,
        trace_id: str,
        mode: str,
        step: str,
        reason: str,
        requested_by: str,
    ) -> dict[str, Any]:
        """Request cooperative or forced shutdown of a run or step."""
        path = f"/api/runs/{trace_id}/steps/{step}/shutdown" if step else f"/api/runs/{trace_id}/shutdown"
        payload: dict[str, Any] = {"mode": mode}
        if reason:
            payload["reason"] = reason
        if requested_by:
            payload["requested_by"] = requested_by
        try:
            response = self.client.post(path, json=payload)
        except httpx.HTTPError as exc:
            raise RuntimeError(f"orchestrator did not answer: {type(exc).__name__}") from exc
        _raise_for_write(response, f"shutdown {trace_id!r}")
        result: dict[str, Any] = response.json()
        return result


def required_env(name: str) -> str:
    """Return the value of a required environment variable or raise ValueError."""
    value = os.environ.get(name)
    if value is None or not value.strip():
        raise ValueError(f"{name} is required")
    return value.strip()


evidence = TraceEvidence(required_env("EVALUATION_URL"), None)
blobstore = Blobstore(required_env("BLOBSTORE_URL"), None)
policies = PolicyRegistry(required_env("POLICY_REGISTRY_URL"), None)
agents = VersionedRegistry(required_env("AGENT_REGISTRY_URL"), "agents", None)
skills = VersionedRegistry(required_env("SKILL_REGISTRY_URL"), "skills", None)
orchestrator = Orchestrator(required_env("ORCHESTRATOR_URL"), None)
connectors = Connectors(required_env("CONNECTORS_URL"), None)
