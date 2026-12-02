import os
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).parent.parent))
os.environ.setdefault("CONFIG_PATH", str(Path(__file__).resolve().parents[3] / "infra/kubernetes/base/tool-gateway/config.yaml"))
for _env_key, _env_value in {
    "BIND_HOST": "0.0.0.0",
    "EVALUATION_URL": "http://evaluation:8080",
    "BLOBSTORE_URL": "http://blobstore:8080",
    "POLICY_REGISTRY_URL": "http://policy-registry:8080",
    "AGENT_REGISTRY_URL": "http://agent-registry:8080",
    "SKILL_REGISTRY_URL": "http://skill-registry:8080",
    "ORCHESTRATOR_URL": "http://orchestrator:8080",
    "CONNECTORS_URL": "http://connectors:8080",
}.items():
    os.environ.setdefault(_env_key, _env_value)
