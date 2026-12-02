from typing import Any

import httpx
import pytest
from factory import TraceEvidence

TRACE = "12345678123412341234123456789abc"


def test_read_only_scoped_request_and_unknown_evidence() -> None:
    seen: list[httpx.Request] = []

    def handle(request: httpx.Request) -> httpx.Response:
        seen.append(request)
        return httpx.Response(200, json={"spans": [], "source_status": "unknown", "query_complete": True, "next_cursor": "page2"})

    client = TraceEvidence("http://evaluation", httpx.MockTransport(handle))
    result = client.read(TRACE, "child-execution", "", 50)
    assert seen[0].method == "GET"
    assert seen[0].url.path == "/api/evidence"
    assert seen[0].url.params["trace_id"] == TRACE
    assert seen[0].url.params["execution_id"] == "child-execution"
    assert result["source_status"] == "unknown"
    assert result["next_cursor"] == "page2"


@pytest.mark.parametrize(
    "args",
    [
        dict(trace_id="bad", execution_id="x", cursor="", limit=100),
        dict(trace_id="12345678-1234-1234-1234-123456789abc", execution_id="x", cursor="", limit=100),
        dict(trace_id=TRACE, execution_id="", cursor="", limit=100),
        dict(trace_id=TRACE, execution_id="x", cursor="", limit=501),
    ],
)
def test_invalid_scope_never_reaches_backend(args: dict[str, Any]) -> None:
    def unexpected(request: httpx.Request) -> httpx.Response:
        raise AssertionError("invalid request reached backend")

    client = TraceEvidence("http://evaluation", httpx.MockTransport(unexpected))
    with pytest.raises(ValueError):
        client.read(**args)


def test_artifact_reads_use_scoped_endpoint_and_preserve_denial() -> None:
    seen: list[httpx.Request] = []

    def handle(request: httpx.Request) -> httpx.Response:
        seen.append(request)
        return httpx.Response(403, text="artifact outside target execution")

    client = TraceEvidence("http://evaluation", httpx.MockTransport(handle))
    with pytest.raises(RuntimeError, match="outside target execution"):
        client.artifact(TRACE, "child-execution", "runs/another/result.json")
    assert seen[0].url.path == "/api/evidence/artifact"
    assert seen[0].url.params["trace_id"] == TRACE
    assert seen[0].url.params["execution_id"] == "child-execution"
