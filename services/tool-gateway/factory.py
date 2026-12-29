"""HTTP clients for the factory services that tools call."""

import hashlib
import json
import os
import re
from collections.abc import Mapping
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
type QueryValue = str | int | float | bool | None
CONFIG_KEYS = (
    "max_name_depth",
    "watch_interval_seconds",
    "max_error_text",
    "search_seconds",
    "max_message_text",
    "max_pull_limit",
    "max_search_matches",
    "max_match_text",
    "http_timeout_seconds",
    "connector_tool_timeout_seconds",
    "migration_timeout_seconds",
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


def http_timeout() -> float:
    """Return the configured timeout for calls to Factory services."""
    return float(config_int("http_timeout_seconds"))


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


def _check_registry_read_version(version: object) -> str:
    if version == "latest":
        return "latest"
    return _check_registry_version(version)


def _check_resource_id(value: object, kind: str) -> str:
    if not isinstance(value, str) or not SEGMENT.fullmatch(value):
        raise ValueError(f"invalid {kind} id {value!r}")
    return value


def _catalog_params(cursor: str, limit: int) -> dict[str, QueryValue]:
    if len(cursor) > 2048:
        raise ValueError("cursor is too long")
    if not _is_int(limit) or not 1 <= limit <= 500:
        raise ValueError("limit must be between 1 and 500")
    return {"cursor": cursor, "limit": limit}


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
        self.client = httpx.Client(base_url=base_url, timeout=http_timeout(), transport=transport)

    def get(self, object_id: str) -> str:
        """Return the text of an object; NotFoundError if it does not exist."""
        response = self.client.get(f"/blobs/{_check_id(object_id)}")
        _raise_for_status(response, f"object {object_id!r}")
        return response.text

    def put(self, object_id: str, content: str, creator: str, trace_id: str, create_only: bool) -> None:
        """Store content under object_id with its creator and trace ID as metadata."""
        headers = {"X-Creator": creator, "X-Trace-Id": trace_id}
        if create_only:
            headers["If-None-Match"] = "*"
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
        self.client = httpx.Client(base_url=base_url, timeout=http_timeout(), transport=transport)

    def fetch(self, policy_id: str, version: str) -> dict[str, Any]:
        """Return {"name","version","created","creator","files":{"policy.md": ...}}."""
        checked_name = _check_registry_name(policy_id, "policy")
        checked_version = _check_registry_read_version(version)
        path = "/policies/" + "/".join(quote(segment, safe="") for segment in checked_name.split("/"))
        response = self.client.get(f"{path}/{quote(checked_version, safe='')}")
        _raise_for_status(response, f"policy {policy_id!r} version {version!r}")
        policy: dict[str, Any] = response.json()
        return policy

    def list(self, cursor: str, limit: int) -> dict[str, Any]:
        """List policy names and versions."""
        response = self.client.get("/policies", params=_catalog_params(cursor, limit))
        _raise_for_status(response, "policies")
        result: dict[str, Any] = response.json()
        return result

    def create(self, name: str, files: dict[str, Any]) -> dict[str, Any]:
        """Create the first version of a policy."""
        return self._post(name, files, {"create": "true"})

    def update(self, name: str, base_version: str, files: dict[str, Any]) -> dict[str, Any]:
        """Create the next policy version with an optimistic precondition."""
        return self._post(name, files, {"base_version": _check_registry_version(base_version)})

    def validate(self, name: str, files: dict[str, Any]) -> dict[str, Any]:
        """Validate policy files without storing them."""
        return self._post(name, files, {"validate": "true"})

    def delete(self, name: str, version: str) -> dict[str, Any]:
        """Delete an unreferenced policy or version."""
        checked_name = _check_registry_name(name, "policy")
        path = "/policies/" + "/".join(quote(segment, safe="") for segment in checked_name.split("/"))
        if version:
            path += "/" + quote(_check_registry_version(version), safe="")
        response = self.client.delete(path, headers={"X-Creator": "tool-gateway"})
        _raise_for_write(response, f"policy {checked_name!r}")
        return {"deleted": True, "name": checked_name, **({"version": version} if version else {})}

    def _post(self, name: str, files: dict[str, Any], params: dict[str, str]) -> dict[str, Any]:
        checked_name = _check_registry_name(name, "policy")
        path = "/policies/" + "/".join(quote(segment, safe="") for segment in checked_name.split("/"))
        response = self.client.post(path, params=params, json={"files": files}, headers={"X-Creator": "tool-gateway"})
        _raise_for_write(response, f"policy {checked_name!r}")
        result: dict[str, Any] = response.json()
        return result


class Connectors:
    """The connector service, which checks and runs every tool call on a dev pod."""

    def __init__(self, base_url: str, transport: httpx.BaseTransport | None) -> None:
        self.client = httpx.Client(base_url=base_url, timeout=float(config_int("connector_tool_timeout_seconds")), transport=transport)

    def tool(self, pod: str, tool: str, args: dict[str, Any], agent: str, run: str) -> object:
        """Run one dev pod tool and return its result.

        A call the connector service refuses raises ValueError with the message
        written for the agent: what was refused, why, and what to do instead.
        """
        if not SEGMENT.match(pod or ""):
            raise ValueError(
                "this run has no dev pod, so the dev pod tools cannot be used: the workflow needs a devpod step before this step"
            )
        forwarded = dict(args)
        checkout = forwarded.pop("checkout", "")
        logical_operation = forwarded.pop("operation", "")
        forwarded.pop("pod_alias", None)
        operation_bytes = json.dumps(
            [run, agent, pod, tool, logical_operation, checkout, forwarded], sort_keys=True, separators=(",", ":")
        ).encode()
        operation = hashlib.sha256(operation_bytes).hexdigest()
        try:
            response = self.client.post(
                f"/api/devpods/{quote(pod)}/tool",
                json={"tool": tool, "args": forwarded, "agent": agent, "run": run, "checkout": checkout, "operation_id": operation},
            )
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
        forwarded = dict(args)
        checkout = forwarded.pop("checkout", "")
        logical_operation = forwarded.pop("operation", "")
        forwarded.pop("pod_alias", None)
        payload: dict[str, Any] = {
            "tool": tool,
            "pod": pod,
            "agent": agent,
            "run": run,
            "version": version,
            "skill": skill,
            "args": forwarded,
        }
        if tool == "run_skill_script":
            operation_bytes = json.dumps(
                [run, agent, pod, tool, skill, version, logical_operation, checkout, forwarded], sort_keys=True, separators=(",", ":")
            ).encode()
            payload.update({"checkout": checkout, "operation_id": hashlib.sha256(operation_bytes).hexdigest()})
        try:
            response = self.client.post(
                "/api/skills/tool",
                json=payload,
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
        self.client = httpx.Client(base_url=base_url, timeout=http_timeout(), transport=transport)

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
        self.client = httpx.Client(base_url=base_url, timeout=http_timeout(), transport=transport)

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

    def list(self, cursor: str, limit: int) -> dict[str, Any]:
        """List registry entries and versions."""
        response = self.client.get(f"/{self.prefix}", params=_catalog_params(cursor, limit))
        _raise_for_status(response, self.prefix)
        result: dict[str, Any] = response.json()
        return result

    def fetch(self, name: str, version: str) -> dict[str, Any]:
        """Get one complete registry version."""
        checked_name = _check_registry_name(name, self.prefix)
        checked_version = _check_registry_read_version(version)
        path = f"/{self.prefix}/" + "/".join(quote(segment, safe="") for segment in checked_name.split("/"))
        response = self.client.get(f"{path}/{quote(checked_version, safe='')}")
        _raise_for_status(response, f"{self.prefix} {checked_name!r} {checked_version}")
        result: dict[str, Any] = response.json()
        return result

    def validate(self, name: str, files: dict[str, Any]) -> dict[str, Any]:
        """Validate files without storing a registry version."""
        checked_name = _check_registry_name(name, self.prefix)
        path = f"/{self.prefix}/" + "/".join(quote(segment, safe="") for segment in checked_name.split("/"))
        response = self.client.post(
            path,
            params={"validate": "true"},
            json={"files": files},
            headers={"X-Creator": "tool-gateway"},
        )
        _raise_for_write(response, f"{self.prefix} {checked_name!r}")
        result: dict[str, Any] = response.json()
        return result

    def delete(self, name: str, version: str) -> dict[str, Any]:
        """Delete an unreferenced entry or version."""
        checked_name = _check_registry_name(name, self.prefix)
        path = f"/{self.prefix}/" + "/".join(quote(segment, safe="") for segment in checked_name.split("/"))
        if version:
            path += "/" + quote(_check_registry_version(version), safe="")
        response = self.client.delete(path, headers={"X-Creator": "tool-gateway"})
        _raise_for_write(response, f"{self.prefix} {checked_name!r}")
        return {"deleted": True, "name": checked_name, **({"version": version} if version else {})}


class Orchestrator:
    """Client for the orchestrator service's versioned workflow API."""

    def __init__(self, base_url: str, transport: httpx.BaseTransport | None) -> None:
        self.client = httpx.Client(base_url=base_url, timeout=http_timeout(), transport=transport)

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

    def list_workflows(self) -> dict[str, Any]:
        """List workflow names and versions."""
        return self._json("GET", "/api/workflows", params=None, json=None, what="workflows", allow_empty=False)

    def get_workflow(self, name: str, version: int) -> dict[str, Any]:
        """Get one complete workflow version."""
        checked_name = _check_workflow_name(name)
        checked_version = _check_workflow_version(version)
        path = f"/api/workflows/{quote(checked_name, safe='')}/versions/{checked_version}"
        return self._json(
            "GET", path, params=None, json=None, what=f"workflow {checked_name!r} version {checked_version}", allow_empty=False
        )

    def validate_workflow(self, name: str, definition: dict[str, Any]) -> dict[str, Any]:
        """Validate a workflow without storing it."""
        checked_name = _check_workflow_name(name)
        path = f"/api/workflows/{quote(checked_name, safe='')}/validate"
        return self._json("POST", path, params=None, json=definition, what=f"workflow {checked_name!r}", allow_empty=False)

    def rename_workflow(self, name: str, new_name: str) -> dict[str, Any]:
        """Rename a workflow across all versions."""
        checked_name = _check_workflow_name(name)
        checked_new_name = _check_workflow_name(new_name)
        path = f"/api/workflows/{quote(checked_name, safe='')}/rename"
        return self._json("POST", path, params=None, json={"name": checked_new_name}, what=f"workflow {checked_name!r}", allow_empty=False)

    def delete_workflow(self, name: str) -> dict[str, Any]:
        """Delete an unreferenced workflow."""
        checked_name = _check_workflow_name(name)
        path = f"/api/workflows/{quote(checked_name, safe='')}"
        self._json("DELETE", path, params=None, json=None, what=f"workflow {checked_name!r}", allow_empty=True)
        return {"deleted": True, "name": checked_name}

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

    def list_runs(
        self,
        workflow: str,
        version: int,
        status: str,
        started_after: str,
        started_before: str,
        limit: int,
    ) -> dict[str, Any]:
        """List a bounded page of runs."""
        if workflow:
            _check_workflow_name(workflow)
        if version and not _is_int(version):
            raise ValueError("version must be a positive integer or zero")
        if version < 0 or not _is_int(limit) or not 1 <= limit <= 500:
            raise ValueError("limit must be between 1 and 500 and version cannot be negative")
        params: dict[str, QueryValue] = {"limit": limit}
        if workflow:
            params["workflow"] = workflow
        if version:
            params["version"] = version
        if status:
            params["status"] = status
        if started_after:
            params["started_after"] = started_after
        if started_before:
            params["started_before"] = started_before
        return self._json("GET", "/api/runs", params=params, json=None, what="workflow runs", allow_empty=False)

    def delete_run(self, trace_id: str) -> dict[str, Any]:
        """Delete one disposable run."""
        checked_trace = _check_trace_id(trace_id)
        self._json("DELETE", f"/api/runs/{checked_trace}", params=None, json=None, what=f"workflow run {checked_trace!r}", allow_empty=True)
        return {"deleted": True, "trace_id": checked_trace}

    def repeat_run(self, trace_id: str, mode: str, options: dict[str, Any]) -> dict[str, Any]:
        """Rerun or backtest a recorded run."""
        checked_trace = _check_trace_id(trace_id)
        if mode not in {"rerun", "backtest"}:
            raise ValueError("mode must be rerun or backtest")
        return self._json(
            "POST", f"/api/runs/{checked_trace}/{mode}", params=None, json=options, what=f"{mode} {checked_trace!r}", allow_empty=False
        )

    def list_pending_gates(self) -> dict[str, Any]:
        """List pending human gate decisions."""
        return self._json("GET", "/api/decisions", params=None, json=None, what="pending workflow gates", allow_empty=False)

    def automation(self, resource: str, action: str, resource_id: str, definition: dict[str, Any] | None) -> dict[str, Any]:
        """Perform one typed schedule or Intake binding operation."""
        if resource not in {"schedules", "intake/bindings"}:
            raise ValueError("unknown automation resource")
        path = f"/api/{resource}"
        if resource_id:
            path += f"/{quote(_check_resource_id(resource_id, resource), safe='')}"
        if action == "list" or action == "get":
            return self._json("GET", path, params=None, json=None, what=resource, allow_empty=False)
        if action == "create":
            return self._json("POST", path, params=None, json=definition or {}, what=resource, allow_empty=False)
        if action == "update":
            return self._json("PUT", path, params=None, json=definition or {}, what=resource, allow_empty=False)
        if action == "delete":
            self._json("DELETE", path, params=None, json=None, what=resource, allow_empty=True)
            return {"deleted": True, "id": resource_id}
        if action == "run" and resource == "schedules":
            return self._json("POST", path + "/run", params=None, json={}, what="schedule run", allow_empty=False)
        raise ValueError(f"unsupported {resource} action {action}")

    def configuration_references(self, kind: str, name: str, version: str, direction: str) -> dict[str, Any]:
        """Read an indexed configuration dependency relationship."""
        if kind not in {"agent", "skill", "policy", "workflow"} or direction not in {"dependencies", "dependents"}:
            raise ValueError("invalid configuration kind or reference direction")
        checked_name = _check_registry_name(name, kind) if kind != "workflow" else _check_workflow_name(name)
        if kind == "workflow":
            try:
                workflow_version = int(version.removeprefix("v"))
            except ValueError as exc:
                raise ValueError("workflow versions must be positive integers") from exc
            checked_version = f"v{_check_workflow_version(workflow_version)}"
        else:
            checked_version = _check_registry_version(version)
        path = f"/api/configuration/{kind}/{quote(checked_name, safe='')}/versions/{checked_version}/{direction}"
        return self._json("GET", path, params=None, json=None, what=f"{kind} {direction}", allow_empty=False)

    def _json(
        self,
        method: str,
        path: str,
        *,
        params: Mapping[str, QueryValue] | None,
        json: object | None,
        what: str,
        allow_empty: bool,
    ) -> dict[str, Any]:
        try:
            response = self.client.request(method, path, params=params, json=json, headers={"X-Creator": "tool-gateway"})
        except httpx.HTTPError as exc:
            raise RuntimeError(f"orchestrator did not answer: {type(exc).__name__}") from exc
        _raise_for_write(response, what)
        if allow_empty and not response.content:
            return {}
        result: dict[str, Any] = response.json()
        return result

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
        return self._json(
            "POST",
            "/internal/teams/pull",
            params=None,
            json={"team": checked_team, "member": member, "channel": channel, "limit": limit},
            what=f"pull messages {checked_team!r}/{channel!r}",
            allow_empty=False,
        )

    def post_team_message(self, team: str, member: str, channel: str, text: str) -> dict[str, Any]:
        """Publish a message from a team member to a team channel via JetStream."""
        checked_team = _check_id(team)
        return self._json(
            "POST",
            "/api/teams/messages",
            params=None,
            json={"team": checked_team, "channel": channel, "from": member, "text": text},
            what=f"send message {checked_team!r}/{channel!r}",
            allow_empty=False,
        )

    def shutdown_run(self, trace_id: str, mode: str, step: str, reason: str, requested_by: str) -> dict[str, Any]:
        """Request cooperative or forced shutdown of a run or step."""
        path = f"/api/runs/{trace_id}/steps/{step}/shutdown" if step else f"/api/runs/{trace_id}/shutdown"
        payload: dict[str, Any] = {"mode": mode}
        if reason:
            payload["reason"] = reason
        if requested_by:
            payload["requested_by"] = requested_by
        return self._json("POST", path, params=None, json=payload, what=f"shutdown {trace_id!r}", allow_empty=False)


class Evaluation:
    """Purpose-specific access to evaluation sets and measurements."""

    def __init__(self, base_url: str, transport: httpx.BaseTransport | None) -> None:
        self.client = httpx.Client(base_url=base_url, timeout=http_timeout(), transport=transport)

    def request(self, method: str, path: str, *, params: Mapping[str, QueryValue] | None, payload: object | None) -> dict[str, Any]:
        """Call one fixed evaluation resource path selected by a tool wrapper."""
        response = self.client.request(method, path, params=params, json=payload, headers={"X-Creator": "tool-gateway"})
        _raise_for_write(response, "evaluation")
        result: dict[str, Any] = response.json()
        return result

    def run_measurements(self, trace_id: str) -> dict[str, Any]:
        """Return the indexed numeric aggregate for one run."""
        checked_trace = _check_trace_id(trace_id)
        return self.request("GET", f"/api/run-measurements/{checked_trace}", params=None, payload=None)


class LLMGateway:
    """Read-only model catalog exposed by llm-gateway."""

    def __init__(self, base_url: str, transport: httpx.BaseTransport | None) -> None:
        self.client = httpx.Client(base_url=base_url, timeout=http_timeout(), transport=transport)

    def list_models(self) -> dict[str, Any]:
        """List configured models."""
        response = self.client.get("/v1/models")
        _raise_for_status(response, "models")
        result: dict[str, Any] = response.json()
        return result


def required_env(name: str) -> str:
    """Return the value of a required environment variable or raise ValueError."""
    value = os.environ.get(name)
    if value is None or not value.strip():
        raise ValueError(f"{name} is required")
    return value.strip()


evidence = TraceEvidence(required_env("EVALUATION_URL"), None)
evaluation = Evaluation(required_env("EVALUATION_URL"), None)
blobstore = Blobstore(required_env("BLOBSTORE_URL"), None)
policies = PolicyRegistry(required_env("POLICY_REGISTRY_URL"), None)
agents = VersionedRegistry(required_env("AGENT_REGISTRY_URL"), "agents", None)
skills = VersionedRegistry(required_env("SKILL_REGISTRY_URL"), "skills", None)
orchestrator = Orchestrator(required_env("ORCHESTRATOR_URL"), None)
connectors = Connectors(required_env("CONNECTORS_URL"), None)
llm_gateway = LLMGateway(required_env("LLM_GATEWAY_URL"), None)
tool_catalog: set[str] = set()
