from pathlib import Path

import factory
import httpx
import pytest

_BASE_CONFIG = (
    "max_name_depth: 2\n"
    "watch_interval_seconds: 2\n"
    "max_error_text: 2000\n"
    "search_seconds: 5\n"
    "max_message_text: 100000\n"
    "max_pull_limit: 100\n"
    "max_search_matches: 200\n"
    "max_match_text: 500\n"
    "http_timeout_seconds: 10\n"
    "connector_tool_timeout_seconds: 660\n"
    "migration_timeout_seconds: 900\n"
)


def test_load_config_validates_required_and_positive_depth(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.delenv("CONFIG_PATH", raising=False)
    with pytest.raises(ValueError, match="CONFIG_PATH is required"):
        factory.load_env_config()

    for label, content, match in [
        ("missing key", "# comment only\n", "max_name_depth.*missing"),
        ("missing second key", "max_name_depth: 4\n", "watch_interval_seconds.*missing"),
        ("zero", "max_name_depth: 0\n", "must be positive"),
        ("negative", "max_name_depth: -2\n", "must be positive"),
        ("non-int", "max_name_depth: four\n", "positive integer"),
        ("unknown key", "max_name_depth: 4\nextra: 1\n", "unknown"),
        ("duplicate key", "max_name_depth: 4\nmax_name_depth: 2\n", "duplicate"),
        ("malformed line", "not-a-key-value\n", "invalid tool-gateway config line"),
    ]:
        cfg = tmp_path / f"{label.replace(' ', '_')}.yaml"
        cfg.write_text(content, encoding="utf-8")
        with pytest.raises(ValueError, match=match):
            factory.load_config(cfg)


def test_name_depth_comes_from_config(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    cfg = tmp_path / "config.yaml"
    cfg.write_text(_BASE_CONFIG, encoding="utf-8")
    monkeypatch.setenv("CONFIG_PATH", str(cfg))

    def store(request: httpx.Request) -> httpx.Response:
        names = {"/agents/group/agent": "group/agent", "/api/workflows/group/flow/versions": "group/flow"}
        return httpx.Response(201, json={"name": names[request.url.path], "version": 1})

    registry = factory.VersionedRegistry("http://agent-registry", "agents", httpx.MockTransport(store))
    orchestrator = factory.Orchestrator("http://orchestrator", httpx.MockTransport(store))

    assert factory.max_name_depth() == 2
    assert registry.create("group/agent", {})["name"] == "group/agent"
    with pytest.raises(ValueError, match="up to 2 lowercase segments"):
        registry.create("a/b/c", {})

    assert orchestrator.create_workflow("group/flow", {})["name"] == "group/flow"
    with pytest.raises(ValueError, match="up to 2 segments"):
        orchestrator.create_workflow("a/b/c", {})


def test_service_timeouts_come_from_config(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    cfg = tmp_path / "config.yaml"
    cfg.write_text(_BASE_CONFIG.replace("http_timeout_seconds: 10", "http_timeout_seconds: 17"), encoding="utf-8")
    monkeypatch.setenv("CONFIG_PATH", str(cfg))

    registry = factory.VersionedRegistry("http://agent-registry", "agents", None)
    connectors = factory.Connectors("http://connectors", None)

    assert registry.client.timeout.connect == 17
    assert connectors.client.timeout.connect == 660


def test_required_env_fails_when_missing_or_blank(monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.delenv("TOOL_GATEWAY_TEST_URL", raising=False)
    with pytest.raises(ValueError, match="TOOL_GATEWAY_TEST_URL is required"):
        factory.required_env("TOOL_GATEWAY_TEST_URL")

    monkeypatch.setenv("TOOL_GATEWAY_TEST_URL", "   ")
    with pytest.raises(ValueError, match="TOOL_GATEWAY_TEST_URL is required"):
        factory.required_env("TOOL_GATEWAY_TEST_URL")

    monkeypatch.setenv("TOOL_GATEWAY_TEST_URL", " http://example.test ")
    assert factory.required_env("TOOL_GATEWAY_TEST_URL") == "http://example.test"
