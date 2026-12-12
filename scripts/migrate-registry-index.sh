#!/usr/bin/env bash
# Keep the authority inside the gateway pod and publish no registry port.
set -euo pipefail
: "${KUBE_CONTEXT:?KUBE_CONTEXT is required}"
: "${FACTORY_NAMESPACE:?FACTORY_NAMESPACE is required}"
kubectl --context "$KUBE_CONTEXT" --namespace "$FACTORY_NAMESPACE" exec -i deployment/tool-gateway -- python - <<'PY'
import os
import httpx
from factory import config_int

targets = (
    ("POLICY_REGISTRY_URL", "/internal/migrate-index"),
    ("SKILL_REGISTRY_URL", "/internal/migrate-index"),
    ("AGENT_REGISTRY_URL", "/internal/migrate-index"),
    ("ORCHESTRATOR_URL", "/internal/config-references/migrate"),
)
headers = {"X-Factory-Registry-Key": os.environ["FACTORY_REGISTRY_KEY"]}
with httpx.Client(timeout=config_int("migration_timeout_seconds"), headers=headers) as client:
    for name, path in targets:
        response = client.post(os.environ[name].rstrip("/") + path)
        response.raise_for_status()
        print(name, response.text.strip(), flush=True)
        result = response.json()
        issues = ("errors", "unavailable") if name == "ORCHESTRATOR_URL" else ("reference_warnings",)
        for field in issues:
            if result[field] != []:
                raise RuntimeError(f"{name} reported unresolved {field}")
PY
