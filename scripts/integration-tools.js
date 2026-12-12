// Start the same private assignment and MCP paths used in the cluster.
import { cp } from "node:fs/promises";
import path from "node:path";

export async function startToolGateway({ root, dir, launch, ready, shared, ports, url }) {
  const tools = path.join(root, "services/tool-gateway");
  const snapshot = path.join(dir, "tools");
  await cp(path.join(tools, "tools"), snapshot, { recursive: true });
  const worker = { ...shared };
  await ready(launch("tool-gateway", "uv", ["run", "--project", tools, "--locked", "python", path.join(tools, "server.py")], {
    ...worker, LLM_GATEWAY_URL: url("llm-gateway"), TOOLS_DIR: snapshot,
    CONFIG_PATH: path.join(root, "infra/kubernetes/base/tool-gateway/config.yaml"),
    PORT: String(ports.tools), BIND_HOST: "127.0.0.1",
  }), url("tools") + "/readyz");
  for (const key of ["AGENT_REGISTRY_URL", "POLICY_REGISTRY_URL", "SKILL_REGISTRY_URL", "FACTORY_GATEWAY_KEY", "FACTORY_REGISTRY_KEY"]) delete worker[key];
  return worker;
}
