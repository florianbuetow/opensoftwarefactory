from pathlib import Path
from types import ModuleType

import factory
import httpx
import pytest
import runtime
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

CATALOG = {
    "agent_list",
    "agent_get",
    "agent_validate",
    "agent_create",
    "agent_update",
    "agent_delete",
    "skill_list",
    "skill_get",
    "skill_validate",
    "skill_create",
    "skill_update",
    "skill_delete",
    "policy_list",
    "policy_get",
    "policy_validate",
    "policy_create",
    "policy_update",
    "policy_delete",
    "workflow_list",
    "workflow_get",
    "workflow_validate",
    "workflow_create",
    "workflow_update",
    "workflow_rename",
    "workflow_delete",
    "workflow_start",
    "get_dependencies",
    "get_dependents",
    "compare_versions",
    "list_available_tools",
    "list_available_models",
    "run_list",
    "run_get",
    "run_list_pending_gates",
    "shutdown_run",
    "read_trace",
    "read_trace_artifact",
    "run_rerun",
    "run_backtest",
    "run_delete",
    "list_measurements",
    "compare_runs",
    "evaluation_set_list",
    "evaluation_set_get",
    "evaluation_set_create",
    "evaluation_set_update",
    "schedule_list",
    "schedule_get",
    "schedule_create",
    "schedule_update",
    "schedule_delete",
    "schedule_run",
    "binding_list",
    "binding_get",
    "binding_create",
    "binding_update",
    "binding_delete",
}
LEGACY = {
    "workflow_get_status",
    "list_workflow_traces",
    "get_policy",
    "get_artifact",
    "put_artifact",
    "list_artifacts",
    "analyze_task_complexity",
    "list_session_files",
    "read_session_file",
    "search_session_files",
    "write_session_file",
    "list_channels",
    "send_message",
    "pull_messages",
    "finish_team",
    "stop_devpod",
}


@pytest.fixture
def tools() -> ModuleType:
    module = load_tools(TOOLS_FILE)
    assert module is not None
    return module


def test_complete_management_catalog_is_registered() -> None:
    with TestClient(build_app(TOOLS_DIR)) as client:
        response = client.post(
            "/mcp/factory",
            json={"jsonrpc": "2.0", "id": 1, "method": "tools/list", "params": {}},
            headers=HEADERS,
        )
    assert response.status_code == 200
    offered = {entry["name"] for entry in response.json()["result"]["tools"]}
    assert offered == CATALOG | LEGACY


def test_management_catalog_has_no_generic_backend_arguments() -> None:
    forbidden = {"url", "service_url", "registry_path", "sql", "method", "headers"}
    with TestClient(build_app(TOOLS_DIR)) as client:
        response = client.post(
            "/mcp/factory",
            json={"jsonrpc": "2.0", "id": 1, "method": "tools/list", "params": {}},
            headers=HEADERS,
        )
    by_name = {entry["name"]: entry for entry in response.json()["result"]["tools"]}
    for name in CATALOG:
        assert forbidden.isdisjoint(by_name[name]["inputSchema"].get("properties", {})), name
    put_schema = by_name["put_artifact"]["inputSchema"]
    assert set(put_schema["properties"]) == {"object_id", "content"}
    assert put_schema["required"] == ["object_id", "content"]


def test_registry_catalog_uses_keyed_purpose_specific_routes() -> None:
    seen: list[httpx.Request] = []

    def handle(request: httpx.Request) -> httpx.Response:
        seen.append(request)
        if request.method == "DELETE":
            return httpx.Response(204)
        if request.url.params.get("validate") == "true":
            return httpx.Response(200, json={"valid": True})
        return httpx.Response(200, json={"name": "review/coder", "version": "v1", "files": {}})

    registry = factory.VersionedRegistry("http://agent-registry", "agents", httpx.MockTransport(handle))
    assert registry.list("next", 25)["version"] == "v1"
    assert registry.fetch("review/coder", "v1")["version"] == "v1"
    assert registry.validate("review/coder", {"agent.json": {}}) == {"valid": True}
    assert registry.delete("review/coder", "v1")["deleted"] is True
    assert [request.url.path for request in seen] == [
        "/agents",
        "/agents/review/coder/v1",
        "/agents/review/coder",
        "/agents/review/coder/v1",
    ]
    assert dict(seen[0].url.params) == {"cursor": "next", "limit": "25"}
    assert seen[2].url.params["validate"] == "true"


@pytest.mark.parametrize(
    ("prefix", "list_name", "get_name", "validate_name", "delete_name"),
    [
        ("agents", "agent_list", "agent_get", "agent_validate", "agent_delete"),
        ("skills", "skill_list", "skill_get", "skill_validate", "skill_delete"),
    ],
)
def test_agent_and_skill_catalog_tools_reach_their_typed_registry_contracts(
    tools: ModuleType,
    monkeypatch: pytest.MonkeyPatch,
    prefix: str,
    list_name: str,
    get_name: str,
    validate_name: str,
    delete_name: str,
) -> None:
    seen: list[httpx.Request] = []

    def handle(request: httpx.Request) -> httpx.Response:
        seen.append(request)
        if request.method == "DELETE":
            return httpx.Response(204)
        if request.url.params.get("validate") == "true":
            return httpx.Response(200, json={"valid": True})
        if request.url.path == f"/{prefix}":
            return httpx.Response(200, json={"entries": [], "next_cursor": "", "query_complete": True})
        version = request.url.path.rsplit("/", 1)[1]
        return httpx.Response(200, json={"name": "test/item", "version": version, "files": {}})

    registry = factory.VersionedRegistry(f"http://{prefix}-registry", prefix, httpx.MockTransport(handle))
    monkeypatch.setattr(tools, "agents" if prefix == "agents" else "skills", registry)
    assert getattr(tools, list_name)("", 10)["query_complete"] is True
    assert getattr(tools, get_name)("test/item", "v1")["version"] == "v1"
    if prefix == "agents":
        assert getattr(tools, validate_name)("test/item", "prompt", {"unpack_inputs": True}) == {"valid": True}
    else:
        assert getattr(tools, validate_name)("test/item", {"SKILL.md": "---\nname: item\ndescription: d\n---\n"}) == {"valid": True}
    assert getattr(tools, delete_name)("test/item", "v1")["deleted"] is True
    assert [request.method for request in seen] == ["GET", "GET", "POST", "DELETE"]


def test_compare_versions_uses_two_exact_keyed_reads(tools: ModuleType, monkeypatch: pytest.MonkeyPatch) -> None:
    seen: list[httpx.Request] = []

    def handle(request: httpx.Request) -> httpx.Response:
        seen.append(request)
        version = request.url.path.rsplit("/", 1)[1]
        return httpx.Response(200, json={"name": "test/item", "version": version, "files": {"agent.json": {"effort": version}}})

    monkeypatch.setattr(tools, "agents", factory.VersionedRegistry("http://agent-registry", "agents", httpx.MockTransport(handle)))
    result = tools.compare_versions("agent", "test/item", "v1", "v2")
    assert result["changed"] is True
    assert [request.url.path for request in seen] == ["/agents/test/item/v1", "/agents/test/item/v2"]


def test_orchestrator_catalog_routes_are_bounded_and_attributed() -> None:
    seen: list[httpx.Request] = []

    def handle(request: httpx.Request) -> httpx.Response:
        seen.append(request)
        if request.method == "DELETE":
            return httpx.Response(204)
        return httpx.Response(200, json={"ok": True})

    client = factory.Orchestrator("http://orchestrator", httpx.MockTransport(handle))
    assert client.list_runs("test/demo", 2, "Running", "2026-01-01T00:00:00Z", "2027-01-01T00:00:00Z", 20) == {"ok": True}
    assert client.repeat_run(TRACE, "backtest", {"workflow_name": "test/demo", "workflow_version": 2}) == {"ok": True}
    assert client.automation("schedules", "update", "nightly", {"workflow": "test/demo", "version": 2}) == {"ok": True}
    assert client.delete_run(TRACE)["deleted"] is True
    assert [request.url.path for request in seen] == [
        "/api/runs",
        f"/api/runs/{TRACE}/backtest",
        "/api/schedules/nightly",
        f"/api/runs/{TRACE}",
    ]
    assert seen[0].url.params["started_after"] == "2026-01-01T00:00:00Z"
    assert seen[0].url.params["started_before"] == "2027-01-01T00:00:00Z"
    assert all(request.headers["X-Creator"] == "tool-gateway" for request in seen)


def test_all_orchestrator_management_contracts_have_positive_routes(tools: ModuleType, monkeypatch: pytest.MonkeyPatch) -> None:
    seen: list[httpx.Request] = []

    def handle(request: httpx.Request) -> httpx.Response:
        seen.append(request)
        if request.method == "DELETE":
            return httpx.Response(204)
        return httpx.Response(200, json={"ok": True, "trace_id": TRACE})

    monkeypatch.setattr(tools, "orchestrator", factory.Orchestrator("http://orchestrator", httpx.MockTransport(handle)))
    definition = {"steps": [{"id": "one", "service": "agent", "agent": "test/echo@v1"}]}
    calls = [
        (tools.workflow_list, (), "GET", "/api/workflows"),
        (tools.workflow_get, ("test/demo", 2), "GET", "/api/workflows/test/demo/versions/2"),
        (tools.workflow_validate, ("test/demo", definition), "POST", "/api/workflows/test/demo/validate"),
        (tools.workflow_rename, ("test/demo", "test/renamed"), "POST", "/api/workflows/test/demo/rename"),
        (tools.workflow_delete, ("test/demo",), "DELETE", "/api/workflows/test/demo"),
        (tools.get_dependencies, ("workflow", "test/demo", "v2"), "GET", "/api/configuration/workflow/test/demo/versions/v2/dependencies"),
        (tools.get_dependents, ("skill", "test/docs", "v1"), "GET", "/api/configuration/skill/test/docs/versions/v1/dependents"),
        (tools.run_get, (TRACE,), "GET", f"/api/runs/{TRACE}"),
        (tools.run_list_pending_gates, (), "GET", "/api/decisions"),
        (tools.run_rerun, (TRACE, {"workflow_name": "test/demo", "workflow_version": 2}), "POST", f"/api/runs/{TRACE}/rerun"),
        (tools.run_backtest, (TRACE, "test/demo", 2), "POST", f"/api/runs/{TRACE}/backtest"),
        (tools.run_delete, (TRACE,), "DELETE", f"/api/runs/{TRACE}"),
        (tools.schedule_list, (), "GET", "/api/schedules"),
        (tools.schedule_get, ("nightly",), "GET", "/api/schedules/nightly"),
        (tools.schedule_create, ({"id": "nightly"},), "POST", "/api/schedules"),
        (tools.schedule_update, ("nightly", {"id": "nightly"}), "PUT", "/api/schedules/nightly"),
        (tools.schedule_delete, ("nightly",), "DELETE", "/api/schedules/nightly"),
        (tools.schedule_run, ("nightly",), "POST", "/api/schedules/nightly/run"),
        (tools.binding_list, (), "GET", "/api/intake/bindings"),
        (tools.binding_get, ("github",), "GET", "/api/intake/bindings/github"),
        (tools.binding_create, ({"id": "github"},), "POST", "/api/intake/bindings"),
        (tools.binding_update, ("github", {"id": "github"}), "PUT", "/api/intake/bindings/github"),
        (tools.binding_delete, ("github",), "DELETE", "/api/intake/bindings/github"),
    ]
    for call, arguments, method, path in calls:
        call(*arguments)
        assert (seen[-1].method, seen[-1].url.path) == (method, path)


def test_policy_evaluation_and_model_contracts_have_positive_routes(tools: ModuleType, monkeypatch: pytest.MonkeyPatch) -> None:
    policy_seen: list[httpx.Request] = []
    evaluation_seen: list[httpx.Request] = []

    def policy_backend(request: httpx.Request) -> httpx.Response:
        policy_seen.append(request)
        if request.method == "DELETE":
            return httpx.Response(204)
        if request.url.params.get("validate") == "true":
            return httpx.Response(200, json={"valid": True})
        return httpx.Response(200, json={"name": "review/rules", "version": "v1", "files": {"policy.md": "# Rules"}})

    def evaluation_backend(request: httpx.Request) -> httpx.Response:
        evaluation_seen.append(request)
        if request.url.path.startswith("/api/run-measurements/"):
            return httpx.Response(200, json={"trace_id": TRACE, "measurement_count": 0, "values": {}, "costs": {}, "missing": []})
        return httpx.Response(200, json={"sets": [], "measurements": []})

    monkeypatch.setattr(tools, "policies", factory.PolicyRegistry("http://policy-registry", httpx.MockTransport(policy_backend)))
    monkeypatch.setattr(factory, "evaluation", factory.Evaluation("http://evaluation", httpx.MockTransport(evaluation_backend)))
    monkeypatch.setattr(
        factory,
        "llm_gateway",
        factory.LLMGateway("http://llm-gateway", httpx.MockTransport(lambda request: httpx.Response(200, json={"data": []}))),
    )
    tools.policy_list("", 10)
    tools.policy_get("review/rules", "v1")
    tools.policy_create("review/rules", "# Rules")
    tools.policy_update("review/rules", "v1", "# Rules v2")
    tools.policy_validate("review/rules", "# Rules")
    tools.policy_delete("review/rules", "v1")
    assert [request.method for request in policy_seen] == ["GET", "GET", "POST", "POST", "POST", "DELETE"]

    tools.list_measurements(TRACE, "judge", 10)
    tools.evaluation_set_list()
    tools.evaluation_set_get("set-1")
    tools.evaluation_set_create({"name": "Regression", "run_ids": [TRACE]})
    tools.evaluation_set_update("set-1", {"name": "Regression", "run_ids": [TRACE]})
    tools.compare_runs(TRACE, TRACE)
    assert [request.url.path for request in evaluation_seen] == [
        "/api/indexed-measurements",
        "/api/sets",
        "/api/sets/set-1",
        "/api/sets",
        "/api/sets/set-1",
        f"/api/run-measurements/{TRACE}",
        f"/api/run-measurements/{TRACE}",
    ]
    assert tools.list_available_models() == {"data": []}


def test_available_tools_reports_catalog_without_granting(tools: ModuleType, monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setattr(factory, "tool_catalog", {"factory/agent_get", "factory/skill_get"})
    assert tools.list_available_tools() == {"tools": ["factory/agent_get", "factory/skill_get"]}


def test_compare_runs_reports_numeric_deltas_and_preserves_missing(tools: ModuleType, monkeypatch: pytest.MonkeyPatch) -> None:
    left = "01900000000070008000000000000001"
    right = "01900000000070008000000000000002"

    def handle(request: httpx.Request) -> httpx.Response:
        trace = request.url.path.rsplit("/", 1)[1]
        values = {"duration_ms": 10, "judge.quality": 0.7} if trace == left else {"duration_ms": 14, "input_tokens": 30}
        costs = (
            {
                "EUR": {"amount_numerator": "6", "amount_denominator": "5", "amount": "1.2", "missing": False},
                "USD": {"amount_numerator": "2", "amount_denominator": "1", "amount": "2", "missing": False},
            }
            if trace == left
            else {"EUR": {"amount_numerator": "3", "amount_denominator": "2", "amount": "1.5", "missing": False}}
        )
        return httpx.Response(200, json={"trace_id": trace, "measurement_count": 2, "values": values, "costs": costs, "missing": []})

    monkeypatch.setattr(factory, "evaluation", factory.Evaluation("http://evaluation", httpx.MockTransport(handle)))
    result = tools.compare_runs(left, right)
    assert result["metrics"] == {
        "cost.EUR": {"left": "1.2", "right": "1.5", "delta": "0.3"},
        "cost.USD": {"left": "2", "right": None, "delta": None},
        "duration_ms": {"left": 10.0, "right": 14.0, "delta": 4.0},
        "input_tokens": {"left": None, "right": 30.0, "delta": None},
        "judge.quality": {"left": 0.7, "right": None, "delta": None},
    }
    assert result["changed"] is True


def test_compare_runs_refuses_non_numeric_aggregate_values(tools: ModuleType, monkeypatch: pytest.MonkeyPatch) -> None:
    def handle(request: httpx.Request) -> httpx.Response:
        return httpx.Response(
            200, json={"trace_id": TRACE, "measurement_count": 1, "values": {"quality": "high"}, "costs": {}, "missing": []}
        )

    monkeypatch.setattr(factory, "evaluation", factory.Evaluation("http://evaluation", httpx.MockTransport(handle)))
    with pytest.raises(RuntimeError, match="non-numeric"):
        tools.compare_runs(TRACE, TRACE)


def test_real_mcp_enforces_per_tool_assignment_before_backend(monkeypatch: pytest.MonkeyPatch) -> None:
    backend_calls: list[httpx.Request] = []

    def registry_backend(request: httpx.Request) -> httpx.Response:
        backend_calls.append(request)
        return httpx.Response(200, json={"entries": []})

    monkeypatch.setattr(
        factory, "agents", factory.VersionedRegistry("http://agent-registry", "agents", httpx.MockTransport(registry_backend))
    )
    granted: list[str] = []

    def assigned(_request: object, _method: str) -> httpx.Response:
        return httpx.Response(
            200,
            json={
                "agent": "test/manager@v1",
                "trace": TRACE,
                "execution": "exec-1",
                "step": "manage",
                "settings": {"tools": granted},
            },
        )

    monkeypatch.setattr(runtime, "assignment", assigned)
    headers = {**HEADERS, "Authorization": "Bearer assignment"}
    call: dict[str, object] = {
        "jsonrpc": "2.0",
        "id": 1,
        "method": "tools/call",
        "params": {"name": "agent_list", "arguments": {}},
    }
    with TestClient(build_app(TOOLS_DIR)) as client:
        denied = client.post("/mcp/factory", json=call, headers=headers)
        assert denied.status_code == 403
        assert backend_calls == []

        granted.append("factory/agent_list")
        permitted = client.post("/mcp/factory", json=call, headers=headers)
        assert permitted.status_code == 200
        assert permitted.json()["result"]["isError"] is False
        assert len(backend_calls) == 1


def test_every_management_tool_is_individually_granted_and_denied(monkeypatch: pytest.MonkeyPatch) -> None:
    granted: list[str] = []

    def assigned(_request: object, _method: str) -> httpx.Response:
        return httpx.Response(
            200,
            json={
                "agent": "test/manager@v1",
                "trace": TRACE,
                "execution": "exec-1",
                "step": "manage",
                "settings": {"tools": granted},
            },
        )

    monkeypatch.setattr(runtime, "assignment", assigned)
    headers = {**HEADERS, "Authorization": "Bearer assignment"}
    with TestClient(build_app(TOOLS_DIR)) as client:
        for name in sorted(CATALOG):
            granted[:] = [f"factory/{name}"]
            listed = client.post(
                "/mcp/factory",
                json={"jsonrpc": "2.0", "id": 1, "method": "tools/list", "params": {}},
                headers=headers,
            )
            assert [entry["name"] for entry in listed.json()["result"]["tools"]] == [name]

        granted.clear()
        for name in sorted(CATALOG):
            denied = client.post(
                "/mcp/factory",
                json={"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": {"name": name, "arguments": {}}},
                headers=headers,
            )
            assert denied.status_code == 403, name


@pytest.mark.parametrize("bad_id", ["../escape", "two/segments", "space here", ""])
def test_evaluation_ids_reject_path_injection(tools: ModuleType, bad_id: str) -> None:
    with pytest.raises(ValueError, match="resource id"):
        tools.evaluation_set_get(bad_id)
