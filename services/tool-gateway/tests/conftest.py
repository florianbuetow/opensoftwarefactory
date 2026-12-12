import os
import sys
from pathlib import Path

import httpx
import pytest

sys.path.insert(0, str(Path(__file__).parent.parent))
os.environ.setdefault("CONFIG_PATH", str(Path(__file__).resolve().parents[3] / "infra/kubernetes/base/tool-gateway/config.yaml"))
for _env_key, _env_value in {
    "FACTORY_REGISTRY_KEY": "test-registry",
    "FACTORY_GATEWAY_KEY": "test-gateway",
    "FACTORY_WORKER_KEY": "test-worker",
    "BIND_HOST": "0.0.0.0",
    "EVALUATION_URL": "http://evaluation:8080",
    "LLM_GATEWAY_URL": "http://llm-gateway:8080",
    "BLOBSTORE_URL": "http://blobstore:8080",
    "POLICY_REGISTRY_URL": "http://policy-registry:8080",
    "AGENT_REGISTRY_URL": "http://agent-registry:8080",
    "SKILL_REGISTRY_URL": "http://skill-registry:8080",
    "ORCHESTRATOR_URL": "http://orchestrator:8080",
    "CONNECTORS_URL": "http://connectors:8080",
}.items():
    os.environ.setdefault(_env_key, _env_value)


@pytest.fixture
def granted_calls(monkeypatch: pytest.MonkeyPatch) -> None:
    """Issue only the grants used by transport and error-reporting tests."""
    import runtime

    def assigned(_request: object, _method: str) -> httpx.Response:
        return httpx.Response(
            200,
            json={
                "agent": "course/builder@v1",
                "trace": "run-1",
                "pod": "pod1",
                "execution": "e1",
                "step": "s1",
                "settings": {
                    "tools": ["alpha/shout", "sample/refuse", "sample/refuse_later", "sample/crash", "sample/works", "devpod/run_command"]
                },
            },
        )

    monkeypatch.setattr(runtime, "assignment", assigned)
