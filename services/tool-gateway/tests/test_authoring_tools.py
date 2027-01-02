import json
from pathlib import Path
from types import ModuleType
from typing import Any
from urllib.parse import unquote

import factory
import httpx
import pytest
from server import build_app, load_tools
from starlette.testclient import TestClient

TOOLS_DIR = Path(__file__).parent.parent / "tools"
TOOLS_FILE = TOOLS_DIR / "factory.py"

HEADERS = {
    "Content-Type": "application/json",
    "Accept": "application/json, text/event-stream",
    "MCP-Protocol-Version": "2025-06-18",
}

TRACE = "01900000000070008000000000000001"


@pytest.fixture
def tools() -> ModuleType:
    module = load_tools(TOOLS_FILE)
    assert module is not None
    return module


def fake_registry(prefix: str) -> tuple[factory.VersionedRegistry, dict[str, dict[str, dict[str, Any]]], list[httpx.Request]]:
    """In-memory versioned registry implementing create and base_version preconditions."""
    store: dict[str, dict[str, dict[str, Any]]] = {}
    requests: list[httpx.Request] = []

    def handle(request: httpx.Request) -> httpx.Response:
        requests.append(request)
        name = request.url.path.removeprefix(f"/{prefix}/")
        payload: dict[str, Any] = json.loads(request.content.decode())
        files: dict[str, Any] = payload["files"]
        versions = store.get(name, {})
        if request.url.params.get("create") == "true":
            if versions:
                return httpx.Response(409, json={"error": f"{prefix} {name!r} already exists"})
            version = "v1"
        elif base := request.url.params.get("base_version"):
            if not versions:
                return httpx.Response(404, json={"error": f"{prefix} {name!r} does not exist"})
            latest = f"v{len(versions)}"
            if latest != base:
                return httpx.Response(409, json={"error": f"{prefix} {name!r} is at {latest}, not {base}"})
            version = f"v{len(versions) + 1}"
        else:
            version = f"v{len(versions) + 1}"
        if prefix == "agents" and "unpack_inputs" not in files.get("agent.json", {}):
            return httpx.Response(422, json={"error": "agent.json: unpack_inputs is required and must be true or false"})
        if prefix == "skills" and not str(files.get("SKILL.md", "")).startswith("---\n"):
            return httpx.Response(422, json={"error": 'file "SKILL.md" must start with YAML front matter'})
        store.setdefault(name, {})[version] = files
        return httpx.Response(201, json={"name": name, "version": version})

    return factory.VersionedRegistry(f"http://{prefix}-registry", prefix, transport=httpx.MockTransport(handle)), store, requests


def _save_workflow_version(store: dict[str, dict[int, dict[str, Any]]], name: str, request: httpx.Request) -> httpx.Response:
    definition: dict[str, Any] = json.loads(request.content.decode())
    versions = store.get(name, {})
    if request.url.params.get("create") == "true":
        if versions:
            return httpx.Response(409, json={"error": f"workflow {name!r} already exists"})
        version = 1
    elif base := request.url.params.get("base_version"):
        if not versions:
            return httpx.Response(404, json={"error": f"unknown workflow {name!r}"})
        latest = max(versions)
        if str(latest) != base:
            return httpx.Response(409, json={"error": f"workflow {name!r} is at version {latest}, not {base}"})
        version = latest + 1
    else:
        version = max(versions, default=0) + 1
    if not definition.get("steps"):
        return httpx.Response(422, json={"error": f"workflow {name!r} needs at least one step"})
    store.setdefault(name, {})[version] = definition
    return httpx.Response(201, json={"name": name, "version": version, "versions": sorted(store[name]), **definition})


def _start_workflow_run(
    store: dict[str, dict[int, dict[str, Any]]],
    runs: dict[str, dict[str, Any]],
    name: str,
    request: httpx.Request,
) -> httpx.Response:
    version = int(request.url.params["version"])
    input_id = request.url.params["input"]
    if name not in store or version not in store[name]:
        return httpx.Response(404, json={"error": "unknown workflow version"})
    if input_id == "tasks/missing.md":
        return httpx.Response(404, json={"error": 'input artifact "tasks/missing.md" not found'})
    runs[TRACE] = {
        "trace_id": TRACE,
        "workflow": name,
        "status": "Running",
        "artifacts": {"input": f"runs/{TRACE}/input"},
        "duration_known": False,
    }
    return httpx.Response(
        202,
        json={
            "trace_id": TRACE,
            "execution_id": "exec-1",
            "workflow": name,
            "workflow_version": version,
            "input_artifact": f"runs/{TRACE}/input",
        },
    )


def fake_orchestrator() -> tuple[factory.Orchestrator, dict[str, dict[int, dict[str, Any]]], list[httpx.Request]]:
    """In-memory workflow store implementing create, update, start, and status."""
    store: dict[str, dict[int, dict[str, Any]]] = {}
    runs: dict[str, dict[str, Any]] = {}
    requests: list[httpx.Request] = []

    def handle(request: httpx.Request) -> httpx.Response:
        requests.append(request)
        raw_path = request.url.raw_path.decode().split("?", 1)[0]
        if request.method == "GET" and raw_path.startswith("/api/runs/"):
            trace_id = raw_path.removeprefix("/api/runs/")
            return httpx.Response(200, json=runs[trace_id]) if trace_id in runs else httpx.Response(404, json={"error": "run not found"})
        if request.method == "POST" and raw_path.endswith("/runs"):
            name = unquote(raw_path.removeprefix("/api/workflows/").removesuffix("/runs"))
            return _start_workflow_run(store, runs, name, request)
        name = unquote(raw_path.removeprefix("/api/workflows/").removesuffix("/versions"))
        return _save_workflow_version(store, name, request)

    return factory.Orchestrator("http://orchestrator", transport=httpx.MockTransport(handle)), store, requests


def test_agent_create_and_update_lifecycle(tools: ModuleType, monkeypatch: pytest.MonkeyPatch) -> None:
    registry, store, requests = fake_registry("agents")
    monkeypatch.setattr(tools, "agents", registry)
    v1_settings = {"unpack_inputs": True, "timeout_seconds": 600, "models": ["m1"], "skills": ["git@v1"]}
    v2_settings = {"unpack_inputs": False, "timeout_seconds": 600, "models": ["m2"], "skills": ["git@v2"]}

    created = tools.agent_create("review/coder", "You are v1.", v1_settings)
    assert created == {"name": "review/coder", "version": "v1"}
    assert requests[0].url.path == "/agents/review/coder"
    assert requests[0].url.params["create"] == "true"
    assert requests[0].headers["X-Creator"] == "tool-gateway"

    with pytest.raises(ValueError, match="already exists"):
        tools.agent_create("review/coder", "Duplicate.", v1_settings)

    with pytest.raises(ValueError, match="does not exist"):
        tools.agent_update("missing", "v1", "Prompt.", v1_settings)

    updated = tools.agent_update("review/coder", "v1", "You are v2.", v2_settings)
    assert updated == {"name": "review/coder", "version": "v2"}
    assert store["review/coder"]["v1"] == {"systemprompt.md": "You are v1.", "agent.json": v1_settings}
    assert store["review/coder"]["v2"] == {"systemprompt.md": "You are v2.", "agent.json": v2_settings}

    with pytest.raises(ValueError, match="is at v2, not v1"):
        tools.agent_update("review/coder", "v1", "Stale.", v2_settings)

    with pytest.raises(ValueError, match="unpack_inputs"):
        tools.agent_update("review/coder", "v2", "Invalid.", {"models": ["m1"]})


def test_skill_create_and_update_lifecycle(tools: ModuleType, monkeypatch: pytest.MonkeyPatch) -> None:
    registry, store, requests = fake_registry("skills")
    monkeypatch.setattr(tools, "skills", registry)
    v1_files = {"SKILL.md": "---\nname: lint\ndescription: Lint rules\n---\n# v1\n"}
    v2_files = {"SKILL.md": "---\nname: lint\ndescription: Lint rules\n---\n# v2\n", "scripts/check.sh": "#!/bin/sh\n"}

    created = tools.skill_create("ci/lint", v1_files)
    assert created == {"name": "ci/lint", "version": "v1"}
    assert requests[0].url.path == "/skills/ci/lint"
    assert requests[0].url.params["create"] == "true"

    with pytest.raises(ValueError, match="already exists"):
        tools.skill_create("ci/lint", v1_files)

    with pytest.raises(ValueError, match="does not exist"):
        tools.skill_update("missing", "v1", v1_files)

    updated = tools.skill_update("ci/lint", "v1", v2_files)
    assert updated == {"name": "ci/lint", "version": "v2"}
    assert store["ci/lint"]["v1"] == v1_files
    assert store["ci/lint"]["v2"] == v2_files

    with pytest.raises(ValueError, match="is at v2, not v1"):
        tools.skill_update("ci/lint", "v1", v2_files)

    with pytest.raises(ValueError, match="YAML front matter"):
        tools.skill_update("ci/lint", "v2", {"SKILL.md": "no front matter"})


def test_workflow_create_update_start_and_status(tools: ModuleType, monkeypatch: pytest.MonkeyPatch) -> None:
    orch, store, requests = fake_orchestrator()
    monkeypatch.setattr(tools, "orchestrator", orch)
    v1_def = {"description": "first", "steps": [{"id": "plan", "service": "agent", "agent": "intake@v1"}]}
    v2_def = {"description": "second", "steps": [{"id": "plan", "service": "agent", "agent": "intake@v2"}]}

    created = tools.workflow_create("test/Sample-A", v1_def)
    assert created == {"name": "test/Sample-A", "version": 1}
    assert requests[0].url.raw_path == b"/api/workflows/test%2FSample-A/versions?create=true"
    assert requests[0].headers["X-Creator"] == "tool-gateway"

    with pytest.raises(ValueError, match="already exists"):
        tools.workflow_create("test/Sample-A", v1_def)

    with pytest.raises(ValueError, match="unknown workflow"):
        tools.workflow_update("missing", 1, v1_def)

    updated = tools.workflow_update("test/Sample-A", 1, v2_def)
    assert updated == {"name": "test/Sample-A", "version": 2}
    assert store["test/Sample-A"][1] == v1_def
    assert store["test/Sample-A"][2] == v2_def

    with pytest.raises(ValueError, match="is at version 2, not 1"):
        tools.workflow_update("test/Sample-A", 1, v2_def)

    with pytest.raises(ValueError, match="at least one step"):
        tools.workflow_update("test/Sample-A", 2, {"steps": []})

    started = tools.workflow_start("test/Sample-A", 2, "tasks/spec.md")
    assert started == {"trace_id": TRACE, "execution_id": "exec-1"}

    with pytest.raises(ValueError, match="not found"):
        tools.workflow_start("test/Sample-A", 2, "tasks/missing.md")

    status = tools.workflow_get_status(TRACE)
    assert status["trace_id"] == TRACE
    assert status["status"] == "Running"

    with pytest.raises(ValueError, match="not found"):
        tools.workflow_get_status("01900000000070008000000000000099")


def test_list_workflow_traces(tools: ModuleType, monkeypatch: pytest.MonkeyPatch) -> None:
    seen: list[httpx.Request] = []

    def handle(request: httpx.Request) -> httpx.Response:
        seen.append(request)
        return httpx.Response(
            200,
            json={"traces": [{"trace_id": TRACE, "execution_id": "exec-1", "input_artifact_id": f"runs/{TRACE}/input"}]},
        )

    monkeypatch.setattr(tools, "evidence", factory.TraceEvidence("http://evaluation", httpx.MockTransport(handle)))
    result = tools.list_workflow_traces("test/Sample-A", 2)
    assert seen[0].url.path == "/api/evidence/traces"
    assert seen[0].url.params["workflow"] == "test/Sample-A"
    assert seen[0].url.params["workflow_version"] == "2"
    assert result == {"traces": [{"trace_id": TRACE, "execution_id": "exec-1", "input_artifact_id": f"runs/{TRACE}/input"}]}


@pytest.mark.parametrize("bad_name", ["", "Upper", "a/v1", "a/latest", "a/b/c/d/e", "../escape"])
def test_invalid_registry_names_never_reach_backend(bad_name: str, tools: ModuleType, monkeypatch: pytest.MonkeyPatch) -> None:
    def unexpected(request: httpx.Request) -> httpx.Response:
        raise AssertionError(f"unexpected request {request.url}")

    monkeypatch.setattr(tools, "agents", factory.VersionedRegistry("http://agent-registry", "agents", httpx.MockTransport(unexpected)))
    monkeypatch.setattr(tools, "skills", factory.VersionedRegistry("http://skill-registry", "skills", httpx.MockTransport(unexpected)))
    with pytest.raises(ValueError):
        tools.agent_create(bad_name, "prompt", {"unpack_inputs": True})
    with pytest.raises(ValueError):
        tools.skill_create(bad_name, {"SKILL.md": "---\nname: x\ndescription: d\n---\n"})


@pytest.mark.parametrize("bad_version", ["", "latest", "v0", "1", "v-1"])
def test_invalid_registry_base_version_never_reaches_backend(bad_version: str, tools: ModuleType, monkeypatch: pytest.MonkeyPatch) -> None:
    def unexpected(request: httpx.Request) -> httpx.Response:
        raise AssertionError(f"unexpected request {request.url}")

    monkeypatch.setattr(tools, "agents", factory.VersionedRegistry("http://agent-registry", "agents", httpx.MockTransport(unexpected)))
    with pytest.raises(ValueError, match="base_version"):
        tools.agent_update("coder", bad_version, "prompt", {"unpack_inputs": True})


@pytest.mark.parametrize("bad_name", ["", "a/v1", "a/b/c/d/e", "../escape", "bad space"])
def test_invalid_workflow_names_never_reach_backend(bad_name: str, tools: ModuleType, monkeypatch: pytest.MonkeyPatch) -> None:
    def unexpected(request: httpx.Request) -> httpx.Response:
        raise AssertionError(f"unexpected request {request.url}")

    monkeypatch.setattr(tools, "orchestrator", factory.Orchestrator("http://orchestrator", httpx.MockTransport(unexpected)))
    monkeypatch.setattr(tools, "evidence", factory.TraceEvidence("http://evaluation", httpx.MockTransport(unexpected)))
    with pytest.raises(ValueError):
        tools.workflow_create(bad_name, {"steps": []})
    with pytest.raises(ValueError):
        tools.workflow_start(bad_name, 1, "tasks/spec.md")
    with pytest.raises(ValueError):
        tools.list_workflow_traces(bad_name, 1)


@pytest.mark.parametrize("bad_version", [0, -1, True, "1"])
def test_invalid_workflow_versions_never_reach_backend(bad_version: Any, tools: ModuleType, monkeypatch: pytest.MonkeyPatch) -> None:
    def unexpected(request: httpx.Request) -> httpx.Response:
        raise AssertionError(f"unexpected request {request.url}")

    monkeypatch.setattr(tools, "orchestrator", factory.Orchestrator("http://orchestrator", httpx.MockTransport(unexpected)))
    monkeypatch.setattr(tools, "evidence", factory.TraceEvidence("http://evaluation", httpx.MockTransport(unexpected)))
    with pytest.raises(ValueError, match="workflow_version"):
        tools.workflow_update("demo", bad_version, {"steps": []})
    with pytest.raises(ValueError, match="workflow_version"):
        tools.workflow_start("demo", bad_version, "tasks/spec.md")
    with pytest.raises(ValueError, match="workflow_version"):
        tools.list_workflow_traces("demo", bad_version)


@pytest.mark.parametrize("bad_trace", ["", "12345678-1234-1234-1234-123456789abc", "ABCDEF01234567890123456789012345", "short"])
def test_invalid_trace_id_never_reaches_backend(bad_trace: str, tools: ModuleType, monkeypatch: pytest.MonkeyPatch) -> None:
    def unexpected(request: httpx.Request) -> httpx.Response:
        raise AssertionError(f"unexpected request {request.url}")

    monkeypatch.setattr(tools, "orchestrator", factory.Orchestrator("http://orchestrator", httpx.MockTransport(unexpected)))
    with pytest.raises(ValueError, match="trace_id"):
        tools.workflow_get_status(bad_trace)


def test_skill_files_validation_and_server_errors(tools: ModuleType, monkeypatch: pytest.MonkeyPatch) -> None:
    def failing(request: httpx.Request) -> httpx.Response:
        return httpx.Response(502, json={"error": "blobstore down"})

    monkeypatch.setattr(tools, "skills", factory.VersionedRegistry("http://skill-registry", "skills", httpx.MockTransport(failing)))
    with pytest.raises(ValueError, match="SKILL.md"):
        tools.skill_create("lint", {"notes.md": "missing root"})
    with pytest.raises(RuntimeError, match="502"):
        tools.skill_create("lint", {"SKILL.md": "---\nname: lint\ndescription: d\n---\n"})


def test_nine_new_factory_tools_are_registered_with_expected_required_inputs() -> None:
    expected = {
        "agent_create": ["name", "system_prompt", "settings"],
        "agent_update": ["name", "base_version", "system_prompt", "settings"],
        "skill_create": ["name", "files"],
        "skill_update": ["name", "base_version", "files"],
        "workflow_create": ["name", "definition"],
        "workflow_update": ["name", "base_version", "definition"],
        "workflow_start": ["workflow_name", "workflow_version", "input_artifact_id"],
        "workflow_get_status": ["trace_id"],
        "list_workflow_traces": ["workflow_name", "workflow_version"],
    }
    with TestClient(build_app(TOOLS_DIR)) as client:
        response = client.post("/mcp/factory", json={"jsonrpc": "2.0", "id": 1, "method": "tools/list", "params": {}}, headers=HEADERS)
        assert response.status_code == 200
        by_name = {tool["name"]: tool for tool in response.json()["result"]["tools"]}
        for name, required in expected.items():
            assert name in by_name
            assert by_name[name]["inputSchema"]["required"] == required
