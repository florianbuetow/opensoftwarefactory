"""PyTestArch smoke test for the Factory's Python services."""

from pathlib import Path

import pytest
from pytestarch import EvaluableArchitecture, get_evaluable_architecture


@pytest.fixture(scope="module")
def evaluable() -> EvaluableArchitecture:
    """Build the Python services import graph."""
    services = Path(__file__).resolve().parents[3] / "services"
    return get_evaluable_architecture(
        str(services),
        str(services),
        ("*__pycache__", "*.venv*"),
    )


def test_evaluable_is_configured(evaluable: EvaluableArchitecture) -> None:
    """Verify that PyTestArch can scan the Factory's Python services."""
    assert evaluable is not None


def check_agent_source(source: str) -> None:
    """Catch direct clients, endpoint construction and registry credentials."""
    import re

    forbidden = r'(?i)registryurl|registry_url|registry_key|x-factory-registry-key|(?:agent|skill|policy)-registry|(?:[uU][rR][lL]|host|endpoint|base)\s*\+\s*"/(?:agents|skills|policies)/'
    assert not re.search(forbidden, source), "worker contains a direct registry dependency"


def check_tool_source(source: str) -> None:
    """Only purpose-specific backend clients may be used in mounted tools."""
    import ast

    for node in ast.walk(ast.parse(source)):
        if isinstance(node, ast.Import | ast.ImportFrom):
            modules = [node.module] if isinstance(node, ast.ImportFrom) else [item.name for item in node.names]
            assert not any((mod or "").split(".")[0] in {"http", "httpx", "requests", "socket", "urllib", "sqlite3"} for mod in modules)
        if isinstance(node, (ast.FunctionDef, ast.AsyncFunctionDef)) and not node.name.startswith("_"):
            fields = {a.arg for a in node.args.args + node.args.kwonlyargs + node.args.posonlyargs}
            assert fields.isdisjoint({"url", "endpoint", "registry_path", "sql", "headers", "authorization", "creator"})
            assert node.args.kwarg is None and node.args.vararg is None


def check_worker_pod(spec: dict) -> None:
    """An agent never receives registry credentials or mounts to backing storage."""
    import json

    check_agent_source(json.dumps(spec))
    for container in spec["containers"] + spec.get("initContainers", []):
        assert not container.get("envFrom")
        for entry in container.get("env", []):
            secret = entry.get("valueFrom", {}).get("secretKeyRef")
            if secret:
                assert (secret["name"], secret["key"]) == ("factory-assignments", "worker")
    assert all("hostPath" not in v and "secret" not in v for v in spec.get("volumes", []))


def test_factory_boundaries() -> None:
    import subprocess

    import yaml

    root = Path(__file__).resolve().parents[3]
    for path in (root / "services/agent").rglob("*.go"):
        if not path.name.endswith("_test.go"):
            check_agent_source(path.read_text())
    for path in (root / "services/tool-gateway/tools").glob("*.py"):
        check_tool_source(path.read_text())
    rendered = subprocess.check_output(["kubectl", "kustomize", str(root / "infra/kubernetes/overlays/local")], text=True)
    resources = {(doc["kind"], doc["metadata"]["name"]): doc for doc in yaml.safe_load_all(rendered)}
    worker = resources["Deployment", "agent"]["spec"]["template"]["spec"]
    check_worker_pod(worker)
    assert worker["automountServiceAccountToken"] is False
    runtime = resources["NetworkPolicy", "agent-runtime"]["spec"]
    labels = resources["Deployment", "agent"]["spec"]["template"]["metadata"]["labels"]
    assert runtime["podSelector"]["matchLabels"].items() <= labels.items()
    assert set(runtime["policyTypes"]) == {"Ingress", "Egress"}
    destinations = set()
    for rule in runtime["egress"]:
        assert rule["ports"]
        for peer in rule["to"]:
            if "namespaceSelector" in peer:
                assert peer["namespaceSelector"]["matchLabels"]["kubernetes.io/metadata.name"] == "kube-system"
                assert all(port["port"] == 53 for port in rule["ports"])
            else:
                selector = peer["podSelector"]
                if "matchLabels" in selector:
                    destinations.add(selector["matchLabels"]["app.kubernetes.io/name"])
                else:
                    [expression] = selector["matchExpressions"]
                    assert expression["operator"] == "In" and expression["key"] == "app.kubernetes.io/name"
                    destinations.update(expression["values"])
    assert destinations == {"tool-gateway", "llm-gateway", "mcp-gateway", "evaluation", "blobstore", "temporal", "telemetry-collector"}
    env = {e["name"]: e for e in worker["containers"][0]["env"]}
    assert env["TOOL_GATEWAY_URL"]["value"] == "http://tool-gateway:8080"
    assert env["FACTORY_WORKER_KEY"]["valueFrom"]["secretKeyRef"]["key"] == "worker"
    policy = resources["NetworkPolicy", "registry-callers"]["spec"]
    assert set(policy["podSelector"]["matchExpressions"][0]["values"]) == {"agent-registry", "skill-registry", "policy-registry"}
    assert policy["policyTypes"] == ["Ingress"]
    assert len(policy["ingress"]) == len(policy["ingress"][0]["from"]) == 1
    selector = policy["ingress"][0]["from"][0]["podSelector"]["matchExpressions"][0]
    assert selector["operator"] == "In"
    assert set(selector["values"]) == {"tool-gateway", "agent-registry", "orchestrator", "connectors", "factory-ui", "function-runner"}
    for service in ("agent-registry", "policy-registry", "skill-registry", "tool-gateway"):
        container = resources["Deployment", service]["spec"]["template"]["spec"]["containers"][0]
        keys = {e["name"]: e for e in container["env"]}
        assert keys["FACTORY_REGISTRY_KEY"]["valueFrom"]["secretKeyRef"]["key"] == "registry"


def test_invalid_boundaries_are_rejected() -> None:
    for source in ('os.Getenv("SKILL_REGISTRY_URL")', 'host + "/agents/" + name', 'import "factory/policy-registry"'):
        with pytest.raises(AssertionError):
            check_agent_source(source)
    for source in ("import httpx", "def execute(sql): pass", "def proxy(**kwargs): pass"):
        with pytest.raises(AssertionError):
            check_tool_source(source)
    with pytest.raises(AssertionError):
        check_worker_pod({"containers": [{"envFrom": [{"secretRef": {"name": "credentials"}}]}]})
    with pytest.raises(AssertionError):
        check_worker_pod({"containers": [], "volumes": [{"hostPath": {"path": "/data"}}]})
