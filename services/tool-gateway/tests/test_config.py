from pathlib import Path

import factory
import httpx
import pytest


def test_load_config_validates_required_and_positive_depth(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.delenv("CONFIG_PATH", raising=False)
    with pytest.raises(ValueError, match="CONFIG_PATH is required"):
        factory.load_config()

    for label, content, match in [
        ("missing key", "# comment only\n", "max_name_depth.*missing"),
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
    cfg.write_text("max_name_depth: 2\n", encoding="utf-8")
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
