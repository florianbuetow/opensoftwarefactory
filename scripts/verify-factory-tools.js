// Isolated real services. The deterministic provider only requests tools.
// Every result and side effect has to come from the actual Factory gateway.
import assert from "node:assert/strict";

const agent = "test/catalog-candidate";
const author = "test/catalog-author";
const workflow = "test/catalog-cycle";
const base = { schema_version: 1, name: agent, description: "Test candidate", models: ["fixture"], effort: "low", tools: [], max_turns: 1, timeout_seconds: 600, unpack_inputs: true };
const prompt = "Report one. {{policy::test/review}}";
const skill = { "SKILL.md": "---\nname: docs\ndescription: Check documentation.\n---\nCheck every example.", "guide.md": "Version one" };
const definition = { steps: [{ id: "answer", service: "agent", agent: agent + "@v1" }] };
const candidate = { steps: [{ id: "answer", service: "agent", agent: agent + "@v2" }] };

export function catalogFixture() {
  const calls = [
    ["skill_create", { name: "test/docs", files: skill }],
    ["skill_get", { name: "test/docs", version: "v1" }],
    ["skill_update", { name: "test/docs", base_version: "v1", files: { ...skill, "guide.md": "Version two" } }],
    ["policy_create", { name: "test/review", content: "Review policy one." }],
    ["policy_get", { name: "test/review", version: "v1" }],
    ["agent_create", { name: agent, system_prompt: prompt, settings: { ...base, skills: ["test/docs@v1"] } }],
    ["agent_get", { name: agent, version: "v1" }],
    ["agent_update", { name: agent, base_version: "v1", system_prompt: "Report two. {{policy::test/review}}", settings: { ...base, skills: ["test/docs@v2"] } }],
    ["workflow_create", { name: workflow, definition }],
    ["workflow_update", { name: workflow, base_version: 1, definition: candidate }],
    ["workflow_get", { name: workflow, version: 2 }],
  ];
  const observed = [];
  function reply(body) {
    if (!body.tools?.some(t => t.function.name === "factory__agent_create")) return null;
    const toolResults = body.messages.filter(m => m.role === "tool");
    const i = toolResults.length;
    if (i) observed.push(toolResults.at(-1).content);
    if (i === calls.length) return { role: "assistant", content: "Catalog cycle finished" };
    const [name, args] = calls[i];
    return { role: "assistant", content: null, tool_calls: [{ id: "call_" + i, type: "function", function: { name: "factory__" + name, arguments: JSON.stringify(args) } }] };
  }
  async function verify({ api, url, until }) {
    const registry = url("registry"), orchestrator = url("orchestrator");
    const settings = { ...base, name: author, delegable_skills: ["test/docs@v1", "test/docs@v2"], tools: calls.map(([name]) => "factory/" + name), max_turns: calls.length + 1 };
    await api(registry, "POST", "/agents/" + author, { files: { "agent.json": settings, "systemprompt.md": "Execute the catalog cycle." } }, 201);
    const target = "/api/workflows/" + encodeURIComponent("test/catalog-author");
    await api(orchestrator, "POST", target + "/versions", { steps: [{ id: "manage", service: "agent", agent: author + "@v1" }] }, 201);
    const denied = await fetch(url("tools") + "/mcp/factory", { method: "POST", headers: { "Content-Type": "application/json", Accept: "application/json, text/event-stream" }, body: JSON.stringify({ jsonrpc: "2.0", id: 1, method: "tools/call", params: { name: "agent_delete", arguments: { name: author } } }) });
    assert.equal(denied.status, 403);
    assert.equal((await fetch(registry + "/agents/" + author + "/v1")).status, 401);
    const completed = async trace => {
      const result = await until(async () => {
        const run = await api(orchestrator, "GET", "/api/runs/" + trace);
        return run.status !== "Running" && run;
      }, "completion " + trace);
      assert.equal(result.status, "Completed", JSON.stringify(result));
    };
    const started = await api(orchestrator, "POST", target + "/runs?version=1", { task: "catalog" }, 202);
    await completed(started.trace_id);
    assert.equal(observed.length, calls.length, JSON.stringify(observed));
    assert.match(observed[1], /Version one/);
    assert.match(observed[4], /Review policy one/);
    assert.match(observed[6], /Report one/);
    const read = version => api(registry, "GET", "/agents/" + agent + "/" + version);
    const original = await read("v1");
    assert.equal(original.files["systemprompt.md"], prompt);
    assert.match((await read("v2")).files["systemprompt.md"], /Report two/);
    assert.equal(original.creator, "agent:" + author + "@v1");
    const flow = "/api/workflows/" + encodeURIComponent(workflow);
    const baseline = await api(orchestrator, "POST", flow + "/runs?version=1", { task: "fixed" }, 202);
    await completed(baseline.trace_id);
    await api(url("policies"), "POST", "/policies/test/review?base_version=v1", { files: { "policy.md": "Review policy two." } }, 201);
    const repeat = await api(orchestrator, "POST", "/api/runs/" + baseline.trace_id + "/rerun", {}, 202);
    await completed(repeat.trace_id);
    const replay = await api(orchestrator, "POST", "/api/runs/" + baseline.trace_id + "/backtest", { workflow_name: workflow, workflow_version: 2 }, 202);
    assert.notEqual(replay.trace_id, baseline.trace_id);
    await completed(replay.trace_id);
    for (const [run, expectedSkill] of [[baseline, "v1"], [repeat, "v1"], [replay, "v2"]]) {
      const metadata = await api(url("blobstore"), "GET", "/blobs/runs/" + run.trace_id + "/metadata.json");
      assert.equal(metadata.agents[agent + "@" + expectedSkill].policies["test/review"], expectedSkill);
      assert.equal(metadata.agents[agent + "@" + expectedSkill].skills["test/docs"], expectedSkill);
      const record = await api(url("blobstore"), "GET", "/blobs/runs/" + run.trace_id + "/answer.run.json");
      assert.ok(record.events.some(e => e.kind === "policy_compilation" && e.policies.includes("test/review@" + expectedSkill)));
      assert.match(JSON.stringify(record.messages), expectedSkill === "v1" ? /Review policy one/ : /Review policy two/);
    }
    const input = trace => api(url("blobstore"), "GET", "/blobs/runs/" + trace + "/input");
    assert.deepEqual(await input(baseline.trace_id), await input(replay.trace_id));
    assert.deepEqual(await read("v1"), original);
    console.log("PASS: authenticated Factory authoring, immutable pins, direct-access denials and candidate backtest", started.trace_id, baseline.trace_id, replay.trace_id);
  }
  return { reply, verify };
}
