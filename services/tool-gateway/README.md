# tool-gateway

An MCP server that gives factory agents their built-in Factory tools. Every non-underscore `.py` file in `TOOLS_DIR` (default `/tools`) becomes a namespace served over streamable HTTP, stateless with JSON responses, at `POST /mcp/{namespace}` (for example `POST /mcp/factory`, `POST /mcp/devpod`, `POST /mcp/skills`). `GET /api/namespaces` returns the sorted list of namespaces, `GET /healthz` checks process liveness, and `GET /readyz` checks that every namespace loaded and registered cleanly.

Tools are plain Python functions in [`tools/factory.py`](tools/factory.py), [`tools/devpod.py`](tools/devpod.py), and [`tools/skills.py`](tools/skills.py), host-mounted into the pod at `/tools`. Every public module-level function becomes a tool: its docstring is the description and its type hints are the input schema. Helpers whose names start with `_` are not exposed. `factory.py` provides `blobstore`, `policies`, `agents`, `skills`, `orchestrator`, `connectors`, and `evidence` clients for tools to use.

Adding, removing, or saving any `.py` file in `tools/` makes the server exit within 2 seconds so Kubernetes restarts it with the updated tools. If a file fails to import or a tool fails registration, the server logs the error and returns 503 from `/readyz`. When a mounted tool needs a change to the bundled `factory.py` client, rebuild and deploy both with `just _update-tool-gateway`.

| Variable | Default |
| --- | --- |
| `PORT` | `8080` |
| `TOOLS_DIR` | `/tools` |
| `BLOBSTORE_URL` | `http://blobstore:8080` |
| `POLICY_REGISTRY_URL` | `http://policy-registry:8080` |
| `AGENT_REGISTRY_URL` | `http://agent-registry:8080` |
| `SKILL_REGISTRY_URL` | `http://skill-registry:8080` |
| `ORCHESTRATOR_URL` | `http://orchestrator:8080` |
| `CONNECTORS_URL` | `http://connectors:8080` |
| `EVALUATION_URL` | `http://evaluation:8080` |

Run the tests from the repository root:

```sh
uv run --project services/tool-gateway pytest
```
