import json
from pathlib import Path
from typing import Any

import pytest
from server import build_app, load_tools, public_functions
from starlette.testclient import TestClient

HEADERS = {
    "Content-Type": "application/json",
    "Accept": "application/json, text/event-stream",
    "MCP-Protocol-Version": "2025-06-18",
}

TOOLS = '''
def _helper(text: str) -> str:
    return text.upper()


def shout(text: str) -> str:
    """Return text in upper case."""
    return _helper(text)
'''


def write(tmp_path: Path, source: str, name: str = "sample.py") -> Path:
    path = tmp_path / name
    path.write_text(source)
    return path


def rpc(client: TestClient, method: str, params: dict[str, Any] | None = None, id: int | None = 1, namespace: str = "sample"):
    body: dict[str, Any] = {"jsonrpc": "2.0", "method": method, "params": params or {}}
    if id is not None:
        body["id"] = id
    headers = {**HEADERS, "Authorization": "Bearer test"} if method == "tools/call" else HEADERS
    return client.post(f"/mcp/{namespace}", json=body, headers=headers)


def test_loader_registers_public_functions_only(tmp_path: Path) -> None:
    module = load_tools(write(tmp_path, "from pathlib import Path\n" + TOOLS))
    assert module is not None
    assert [fn.__name__ for fn in public_functions(module)] == ["shout"]


def test_syntax_error_still_serves_http(tmp_path: Path) -> None:
    write(tmp_path, "def broken(:\n")
    with TestClient(build_app(tmp_path)) as client:
        assert client.get("/healthz").status_code == 200
        assert client.get("/readyz").status_code == 503
        assert client.get("/api/namespaces").json() == {"namespaces": ["sample"]}
        assert rpc(client, "tools/list").json()["result"]["tools"] == []


def test_empty_directory_is_unready(tmp_path: Path) -> None:
    with TestClient(build_app(tmp_path)) as client:
        assert client.get("/healthz").status_code == 200
        assert client.get("/readyz").status_code == 503
        assert client.get("/api/namespaces").json() == {"namespaces": []}


@pytest.mark.usefixtures("granted_calls")
def test_mcp_stateless_json(tmp_path: Path) -> None:
    write(tmp_path, TOOLS, "alpha.py")
    write(tmp_path, 'def ping() -> str:\n    """Ping."""\n    return "pong"\n', "beta.py")
    write(tmp_path, "def ignored() -> str:\n    return 'no'\n", "_private.py")
    with TestClient(build_app(tmp_path)) as client:
        assert client.get("/readyz").status_code == 200
        assert client.get("/api/namespaces").json() == {"namespaces": ["alpha", "beta"]}
        init = rpc(
            client,
            "initialize",
            {"protocolVersion": "2025-06-18", "capabilities": {}, "clientInfo": {"name": "test", "version": "0"}},
            namespace="alpha",
        )
        assert init.status_code == 200
        assert init.headers["content-type"].startswith("application/json")
        assert init.json()["result"]["protocolVersion"] == "2025-06-18"

        assert rpc(client, "notifications/initialized", id=None, namespace="alpha").status_code == 202

        listed = rpc(client, "tools/list", id=2, namespace="alpha").json()
        assert [t["name"] for t in listed["result"]["tools"]] == ["shout"]
        tool = listed["result"]["tools"][0]
        assert tool["description"] == "Return text in upper case."
        assert tool["inputSchema"]["required"] == ["text"]

        called = rpc(client, "tools/call", {"name": "shout", "arguments": {"text": "hi"}}, id=3, namespace="alpha").json()
        assert called["id"] == 3
        assert called["result"]["isError"] is False
        assert called["result"]["content"] == [{"type": "text", "text": "HI"}]

        beta_listed = rpc(client, "tools/list", id=4, namespace="beta").json()
        assert [t["name"] for t in beta_listed["result"]["tools"]] == ["ping"]


def test_registration_failure_keeps_gateway_unready(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    original = __import__("server").MCPServer.add_tool

    def add_tool(server: object, tool: object) -> None:
        if getattr(tool, "__name__", "") == "shout":
            raise TypeError("invalid schema")
        original(server, tool)

    monkeypatch.setattr("server.MCPServer.add_tool", add_tool)
    write(tmp_path, TOOLS)
    with TestClient(build_app(tmp_path)) as client:
        assert client.get("/healthz").status_code == 200
        assert client.get("/readyz").status_code == 503
        assert rpc(client, "tools/list").json()["result"]["tools"] == []


FAILING_TOOLS = '''
def refuse(member: str) -> dict:
    """Refuse the call."""
    raise ValueError(f"only the lead can finish the team, not {member!r}: send your result to the lead")


async def refuse_later(member: str) -> str:
    """Refuse the call from a coroutine."""
    raise ValueError("not now")


def crash(member: str) -> str:
    """Fail unexpectedly."""
    raise RuntimeError("object 'runs/1/x': HTTP 500\\nTraceback (most recent call last): secret")


def works(member: str) -> dict:
    """Return a value."""
    return {"member": member}
'''


@pytest.mark.usefixtures("granted_calls")
def test_a_failed_tool_call_returns_the_message_the_tool_raised(tmp_path: Path, capsys: pytest.CaptureFixture[str]) -> None:
    write(tmp_path, FAILING_TOOLS)
    with TestClient(build_app(tmp_path)) as client:

        def call(name: str, arguments: dict[str, Any]) -> dict[str, Any]:
            return rpc(client, "tools/call", {"name": name, "arguments": arguments}).json()["result"]

        refused = call("refuse", {"member": "coder"})
        assert refused["isError"] is True
        assert refused["content"] == [
            {"type": "text", "text": "only the lead can finish the team, not 'coder': send your result to the lead"}
        ]
        assert call("refuse_later", {"member": "coder"})["content"][0]["text"] == "not now"

        # An unexpected exception gives its type and first line, and no traceback.
        crashed = call("crash", {"member": "coder"})
        assert crashed["isError"] is True
        assert crashed["content"] == [{"type": "text", "text": "RuntimeError: object 'runs/1/x': HTTP 500"}]
        assert "tool failed" in capsys.readouterr().out

        # Arguments that do not match the schema name the argument.
        invalid = call("refuse", {})
        assert invalid["isError"] is True and "member" in invalid["content"][0]["text"]

        # A wrapped tool keeps its schema and its result.
        listed = rpc(client, "tools/list").json()["result"]["tools"]
        assert [tool["inputSchema"]["required"] for tool in listed] == [["member"]] * 4
        ok = call("works", {"member": "lead"})
        assert ok["isError"] is False and json.loads(ok["content"][0]["text"]) == {"member": "lead"}
