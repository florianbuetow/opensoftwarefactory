from pathlib import Path
from typing import Any

import factory
import httpx
import pytest
import runtime
from server import build_app
from starlette.testclient import TestClient

TOOLS = Path(__file__).parent.parent / "tools"
TRACE = "01900000000070008000000000000001"
ACTOR = "test/reader@v1"
IDENTITY = {"X-Trace-Id": TRACE, "X-Agent-Ref": ACTOR, "X-Step-Id": "read", "X-Execution-Id": "exec"}
HEADERS = {**IDENTITY, "Authorization": "Bearer lease", "Accept": "application/json, text/event-stream"}
SETTINGS = {"tools": ["factory/agent_get"], "skills": {"test/docs": "v1"}, "policies": {"test/review": "v2"}}
CALLER = {"agent": ACTOR, "trace": TRACE, "execution": "exec", "step": "read", "settings": SETTINGS}


@pytest.fixture
def requests_seen(monkeypatch: pytest.MonkeyPatch) -> list[httpx.Request]:
    seen: list[httpx.Request] = []

    def backend(req: httpx.Request) -> httpx.Response:
        seen.append(req)
        if req.url.path == "/internal/assignment":
            assert req.headers["Authorization"] == "Bearer test-gateway"
            assert "X-Factory-Registry-Key" not in req.headers
            if req.method != "POST" and req.headers.get("X-Factory-Assignment") != "lease":
                return httpx.Response(403)
            if req.method == "DELETE":
                return httpx.Response(204)
            return httpx.Response(200, json=CALLER, headers={"X-Factory-Assignment": "lease"})
        assert req.headers["X-Factory-Registry-Key"] == "test-registry"
        assert not {"authorization", "x-factory-assignment", "x-factory-gateway-key", "x-factory-caller"}.intersection(req.headers)
        return httpx.Response(200, json={"version": req.url.path.split("/")[-1], "files": {"agent.json": SETTINGS}})

    for service in (factory.agents, factory.skills, factory.policies, factory.orchestrator):
        monkeypatch.setattr(service, "client", httpx.Client(base_url="http://fixture", transport=httpx.MockTransport(backend)))
    return seen


def test_private_resolver_and_pins(requests_seen: list[httpx.Request]) -> None:
    with TestClient(build_app(TOOLS)) as client:
        for headers in ({}, HEADERS):
            assert client.post("/internal/runtime", headers=headers).status_code == 403
        assert not requests_seen
        opened = client.post("/internal/runtime", headers={**IDENTITY, "Authorization": "Bearer test-worker"})
        assert opened.headers["X-Factory-Assignment"] == "lease"
        assert requests_seen[-1].url.path == "/agents/test/reader/v1"
        assert client.get("/internal/runtime/policy/test/review", headers=HEADERS).json()["version"] == "v2"
        assert requests_seen[-1].url.path == "/policies/test/review/v2"
        assert client.get("/internal/runtime/skill/test/docs/v1", headers=HEADERS).json()["version"] == "v1"
        assert requests_seen[-1].url.path == "/skills/test/docs/v1"
        for path in ["skill/test/docs/v2", "policy/test/other", "agent/test/reader/v1"]:
            assert client.get("/internal/runtime/" + path, headers=HEADERS).status_code == 403
            assert requests_seen[-1].url.path == "/internal/assignment"
        assert client.delete("/internal/runtime", headers=HEADERS).status_code == 204


def test_cannot_invoke_without_live_grant(requests_seen: list[httpx.Request]) -> None:
    body = {
        "jsonrpc": "2.0",
        "id": 1,
        "method": "tools/call",
        "params": {"name": "agent_get", "arguments": {"name": "test/reader", "version": "v1"}},
    }
    with TestClient(build_app(TOOLS)) as client:
        assert client.post("/mcp/factory", json=body).status_code == 403
        assert not requests_seen
        assert client.post("/mcp/factory", json=body, headers={**HEADERS, "Authorization": "Bearer expired"}).status_code == 403
        assert len(requests_seen) == 1
        response = client.post("/mcp/factory", json=body, headers=HEADERS)
        assert not response.json()["result"]["isError"]
        assert requests_seen[-1].headers["X-Creator"] == "agent:" + ACTOR
        assert requests_seen[-1].headers["X-Factory-Caller-Trace"] == TRACE
        assert requests_seen[-1].headers["X-Factory-Tool"] == "factory/agent_get"
        assert runtime.current.get(None) is None
        invalid: tuple[Any, ...] = ([], {"method": "tools/call", "params": []}, {"method": "tools/call", "params": {"arguments": []}})
        for bad in invalid:
            assert client.post("/mcp/factory", json=bad).status_code == 400
        assert client.post("/mcp/factory", content=b"{").status_code == 400
        assert client.post("/mcp/factory", json={"method": "custom"}).status_code == 403


@pytest.mark.parametrize(
    ("tool", "arguments"),
    [
        ("factory/get_artifact", {"object_id": "agents/test/reader/v1/agent.json"}),
        ("factory/list_artifacts", {"prefix": "agents"}),
        ("factory/analyze_task_complexity", {"object_id": "policies/review/v2/policy.md"}),
        ("factory/workflow_start", {"input_artifact_id": "skills/test/docs/v1/SKILL.md"}),
        ("factory/put_artifact", {"object_id": f"runs/{TRACE}/metadata.json"}),
        ("factory/put_artifact", {"object_id": f"runs/{TRACE}/artifacts/result", "creator": "spoof"}),
        ("factory/write_session_file", {"session": "user-sessions/another/step"}),
        ("factory/send_message", {"team": "teams/another/step"}),
        ("factory/agent_update", {"settings": {"tools": ["factory/agent_delete"]}}),
        ("factory/agent_create", {"settings": {"Tools": ["factory/agent_delete"]}}),
        ("factory/agent_create", {"settings": {"skills": ["test/docs@v2"]}}),
        ("factory/agent_update", {"settings": {"commands": ["*"]}}),
        ("factory/agent_create", {"settings": {"delegable_skills": ["test/docs@v2"]}}),
        ("devpod/run_command", {"agent": ACTOR, "run": "another"}),
        ("skills/read_skill", {"agent": ACTOR, "run": TRACE, "skill": "test/docs", "version": "v2"}),
    ],
)
def test_cross_scope_request_rejected(tool: str, arguments: dict[str, Any]) -> None:
    with pytest.raises(PermissionError):
        runtime.check_arguments(CALLER, tool, arguments)


def test_scoped_artifact_and_successor() -> None:
    runtime.check_arguments(CALLER, "factory/list_artifacts", {})
    runtime.check_arguments(CALLER, "factory/put_artifact", {"object_id": f"runs/{TRACE}/artifacts/result"})
    runtime.check_arguments(CALLER, "factory/agent_create", {"settings": {"tools": ["factory/agent_get"]}})
    runtime.check_arguments(CALLER, "skills/read_skill", {"agent": ACTOR, "run": TRACE, "skill": "test/docs", "version": "v1", "pod": ""})
    with_pod = {**CALLER, "pod": "pod-123"}
    runtime.check_arguments(with_pod, "skills/read_skill", {"agent": ACTOR, "run": TRACE, "skill": "test/docs", "version": "v1", "pod": ""})
    with pytest.raises(PermissionError):
        runtime.check_arguments(
            with_pod,
            "skills/read_skill",
            {"agent": ACTOR, "run": TRACE, "skill": "test/docs", "version": "v1", "pod": "other"},
        )


def test_workspace_alias_checkout_and_access_are_bound_to_assignment() -> None:
    caller = {
        **CALLER,
        "pods": [
            {
                "alias": "web",
                "pod_id": "physical-web",
                "access": "write",
                "checkouts": [{"alias": "ui"}, {"alias": "lib", "read_only": True}],
            },
            {"alias": "api", "pod_id": "physical-api", "access": "read", "checkouts": [{"alias": "default"}]},
        ],
    }
    runtime.check_arguments(
        caller,
        "devpod/read_file",
        {"agent": ACTOR, "run": TRACE, "pod": "physical-web", "pod_alias": "web", "checkout": "lib"},
    )
    runtime.check_arguments(
        caller,
        "devpod/write_file",
        {"agent": ACTOR, "run": TRACE, "pod": "physical-web", "pod_alias": "web", "checkout": "ui"},
    )
    denied = [
        {"pod": "physical-api", "pod_alias": "api", "checkout": "default"},
        {"pod": "physical-web", "pod_alias": "web", "checkout": "lib"},
        {"pod": "physical-web", "pod_alias": "api", "checkout": "ui"},
        {"pod": "other", "pod_alias": "web", "checkout": "ui"},
        {"pod": "physical-web", "pod_alias": "web", "checkout": "other"},
    ]
    for target in denied:
        with pytest.raises(PermissionError):
            runtime.check_arguments(caller, "devpod/write_file", {"agent": ACTOR, "run": TRACE, **target})


def test_author_can_only_delegate_explicit_pinned_skills_and_commands() -> None:
    caller = {**CALLER, "settings": {**SETTINGS, "commands": ["git status"], "delegable_skills": ["test/docs@v2"]}}
    for pin in ("test/docs@v1", "test/docs@v2"):
        runtime.check_arguments(caller, "factory/agent_create", {"settings": {"skills": [pin], "commands": ["git status"]}})
    with pytest.raises(PermissionError):
        runtime.check_arguments(caller, "factory/agent_update", {"settings": {"skills": ["test/docs@v3"]}})
