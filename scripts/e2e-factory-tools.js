// Exercise a real read-only assignment and leave the human decision untouched.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { setTimeout as sleep } from "node:timers/promises";
import { verifyCancelledReview } from "./verify-event-review.js";
import { api, checkTestBindings, mcpTools } from "./e2e-ui.js";

const model = "qwen/qwen3.6-35b-a3b";
const base = process.env.FACTORY_UI || "http://localhost:8082";

async function verify() {
  await checkTestBindings(api, ["test/factory-tools", "test/review-run"]);
  const available = await api("GET", "/api/llm/api/providers/lm-studio/models");
  assert.ok(available.models.some(m => m.id === model && m.enabled && m.available), "LM Studio must offer the assigned model");
  const tools = await mcpTools("factory");
  assert.ok(tools.some(t => t.name === "agent_get"));
  assert.ok(!tools.some(t => /^(approve|reject|submit_decision)$/.test(t.name)));
  const definition = await api("GET", "/api/agents/agents/test/catalog-reader/v1");
  assert.deepEqual(definition.files["agent.json"].tools, ["factory/agent_get"]);
  assert.deepEqual(definition.files["agent.json"].models, [model]);
  const before = await api("GET", "/api/agents/agents/test/echo/v2");
  const denial = await fetch(base + "/api/tool-gateway/mcp/factory", {
    method: "POST",
    headers: { "Content-Type": "application/json", Accept: "application/json, text/event-stream" },
    body: JSON.stringify({ jsonrpc: "2.0", id: 1, method: "tools/call", params: {
      name: "agent_update", arguments: { name: "test/echo", base_version: "v2", settings: before.files["agent.json"], system_prompt: "Denied" },
    } }),
  });
  assert.equal(denial.status, 403, "direct calls must be denied before dispatch");
  assert.deepEqual(await api("GET", "/api/agents/agents/test/echo/v2"), before);
  const started = await api("POST", "/api/orchestrator/workflows/test%2Ffactory-tools/runs?version=1", "Inspect test/echo@v2.");
  const trace = started.trace_id;
  console.log("Checking Factory tool execution", trace);
  const deadline = Date.now() + definition.files["agent.json"].timeout_seconds * 1000;
  while (Date.now() < deadline) {
    const status = await api("GET", "/api/orchestrator/runs/" + trace);
    assert.equal(status.status, "Running", status.error || "run must wait for human approval");
    const { decisions } = await api("GET", "/api/orchestrator/decisions");
    if (decisions.some(d => d.trace_id === trace && d.step === "review")) {
      const record = await api("GET", "/api/blobs/blobs/runs/" + trace + "/inspect.run.json");
      assert.equal(record.model, model);
      assert.equal(record.agent, "test/catalog-reader@v1");
      assert.ok(record.events.some(e => e.kind === "tool_call" && e.name === "factory__agent_get" && e.status === "completed"));
      const answer = await fetch(base + "/api/blobs/blobs/runs/" + trace + "/inspect");
      assert.ok(answer.ok);
      assert.ok((await answer.text()).includes(model));
      console.log("PASS: LM Studio, pinned read-only assignment, agent_get, denied mutation, human gate", trace);
      await verifyCancelledReview(started, deadline);
      return;
    }
    await sleep(1000);
  }
  throw new Error("test/factory-tools did not reach its human gate");
}

try {
  await verify();
} finally {
  execFileSync("./scripts/e2e.sh", ["ui-sweep"], { stdio: "inherit" });
}
execFileSync("just", ["_verify-registry-isolation"], { stdio: "inherit" });
