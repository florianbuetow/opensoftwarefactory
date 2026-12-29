// The connector boundary is controlled. Temporal, storage, the agent and both
// gateways run as processes. Release the second checkout only after the first
// reader has reached the model.
import assert from "node:assert/strict";
import http from "node:http";
import { readFile } from "node:fs/promises";
import { randomUUID } from "node:crypto";
import { execFileSync } from "node:child_process";

const fixtures = new URL("../fixtures/factory/", import.meta.url);
const data = file => readFile(new URL(file, fixtures), "utf8");
const sha = alias => (alias === "web" ? "a" : "b").repeat(40);

export function podFixture() {
  let round;
  const server = http.createServer(async (req, res) => {
    let raw = "";
    for await (const chunk of req) raw += chunk;
    const body = raw && JSON.parse(raw);
    const send = value => {
      res.setHeader("Content-Type", "application/json");
      res.end(JSON.stringify(value));
    };
    const [, , , id, op] = req.url.split(/[/?]/);
    if (req.url === "/api/devpods") {
      const alias = body.repository.slice(5);
      round.created.push(alias);
      const ready = () => {
        if (alias === "api" && ["health", "clone", "setup", "protection", "policy"].includes(round.fault)) {
          res.statusCode = 422;
          send({ error: "api " + round.fault + " failed" });
          return;
        }
        send({
        id: "physical-" + alias, start_commit: sha(alias),
        checkouts: [{ alias: "default", provider: "plain", instance: "https://git.example", remote_id: body.repository,
          repository: body.repository, path: "/workspace", source_branch: body.source_branch, work_branch: body.work_branch, start_commit: sha(alias) }],
        });
      };
      if (alias === round.delayed) round.release = ready;
      else ready();
    } else if (op === "hold") {
      if (round.fault === "hold" && id === "physical-api") {
        res.statusCode = 409;
        send({ error: "api hold failed" });
      } else {
        round.held.push(id);
        send({});
      }
    } else if (op === "tool") {
      round.tools.push({ id, tool: body.tool, path: body.args.path, run: body.run });
      send({ ok: true, result: "marker-" + id });
    } else if (op === "publish-requests") send([]);
    else if (req.url === "/api/devpods/stop") {
      const match = body.resource_key.match(/^([^/]+)\/root\/(web|api)\/1$/);
      assert.equal(match?.[1], body.run);
      round.deleted.push("physical-" + match[2]);
      if (round.cleanupFault && match[2] === "web") {
        res.statusCode = 409;
        send({ error: "web cleanup failed" });
      } else send({});
    } else {
      res.statusCode = 404;
      send({ error: "Unexpected fixture request " + req.url });
    }
  });

  function reply(body) {
    const done = body.messages.filter(m => m.role === "tool");
    const prompt = JSON.stringify(body.messages.filter(m => m.role !== "tool"));
    const aliases = ["web", "api"].filter(a => prompt.includes(sha(a)));
    if (!done.length) {
      round.first.push({ aliases, count: prompt.split(round.nonce).length - 1, raw: prompt.includes("physical-") });
    }
    const alias = aliases[done.length];
    if (alias) return { role: "assistant", content: null, tool_calls: [{ id: "read_" + alias, type: "function", function: { name: "devpod__read_file", arguments: JSON.stringify({ pod_alias: alias, path: "evidence/id.txt" }) } }] };
    return { role: "assistant", content: JSON.stringify({ nonce: round.nonce, evidence: done.map(m => m.content).join(" ") }) };
  }

  async function verify({ api, url, until, temporal, ports }) {
    const folder = "registry/agents/test/pod-reader/v1/";
    const agent = JSON.parse(await data(folder + "agent.json"));
    agent.models = ["fixture"];
    await api(url("registry"), "POST", "/agents/test/pod-reader", { files: { "agent.json": agent, "systemprompt.md": await data(folder + "systemprompt.md") } }, 201);
    const workflows = JSON.parse(await data("orchestrator/test.json")).workflows;
    const pair = workflows.find(w => w.name === "test/two-pods-one-agent" && w.version === 1);
    const graph = workflows.find(w => w.name === pair.name && w.version === 2);
    const base = "/api/workflows/" + encodeURIComponent(graph.name);
    await api(url("orchestrator"), "POST", base + "/versions", { steps: pair.steps }, 201);
    for (const [i, delayed] of ["api", "web"].entries()) {
      const first = delayed === "api" ? "web" : "api";
      const steps = structuredClone(graph.steps);
      const independent = steps.find(s => s.id === "independent");
      independent.depends_on = independent.pods = [first];
      round = { delayed, nonce: randomUUID(), first: [], tools: [], created: [], held: [], deleted: [] };
      await api(url("orchestrator"), "POST", base + "/versions", { steps }, 201);
      const { trace_id: trace } = await api(url("orchestrator"), "POST", base + "/runs?version=" + (i + 2), { nonce: round.nonce }, 202);
      const status = () => api(url("orchestrator"), "GET", "/api/runs/" + trace);
      const history = () => JSON.parse(execFileSync(temporal, ["workflow", "show", "--workflow-id", trace, "--address", "127.0.0.1:" + ports.temporal, "--output", "json"], { encoding: "utf8" })).events;
      const scheduled = events => events.filter(e => e.activityTaskScheduledEventAttributes?.activityType?.name === "Process");
      const checkpoint = await until(async () => round.release && (round.tools.length || round.first.length && !round.first[0].aliases.length) || (await status()).status !== "Running", "independent reader");
      assert.ok(checkpoint);
      assert.deepEqual(round.created.sort(), ["api", "web"]);
      assert.deepEqual(round.held, ["physical-" + first]);
      assert.deepEqual(round.first, [{ aliases: [first], count: 1, raw: false }]);
      assert.equal(scheduled(history()).length, 1);
      round.release();
      const result = await until(async () => { const r = await status(); return r.status !== "Running" && r; }, "joined reader");
      assert.equal(result.status, "Completed", JSON.stringify(result));
      assert.deepEqual(round.first[1], { aliases: ["web", "api"], count: 1, raw: false });
      assert.equal(round.first.length, 2);
      assert.deepEqual(round.tools, [first, "web", "api"].map(a => ({ id: "physical-" + a, tool: "read_file", path: "evidence/id.txt", run: trace })));
      assert.deepEqual(round.deleted.sort(), ["physical-api", "physical-web"]);
      const events = history();
      const creates = events.filter(e => e.activityTaskScheduledEventAttributes?.activityType?.name === "CreateDevPod").map(e => e.eventId);
      const completed = events.filter(e => creates.includes(e.activityTaskCompletedEventAttributes?.scheduledEventId)).map(e => e.eventId);
      const starts = scheduled(events).map(e => e.eventId);
      assert.equal(completed.length, 2);
      assert.equal(starts.length, 2);
      assert.ok(Number(starts[0]) < Number(completed[1]) && Number(starts[1]) > Number(completed[1]));
      console.log(JSON.stringify({ trace, delayed, creates, completed, starts, tools: round.tools, first: round.first, cleanup: round.deleted }));
    }
    for (const fault of ["health", "clone", "setup", "protection", "policy", "hold", "setup+cleanup"]) {
      round = { delayed: "api", nonce: randomUUID(), first: [], tools: [], created: [], held: [], deleted: [],
        fault: fault.split("+")[0], cleanupFault: fault.includes("+") };
      const { trace_id: trace } = await api(url("orchestrator"), "POST", base + "/runs?version=1", { nonce: round.nonce }, 202);
      const status = () => api(url("orchestrator"), "GET", "/api/runs/" + trace);
      await until(async () => round.release && round.held.includes("physical-web"), "first pod held before injected failure");
      assert.deepEqual(round.first, []);
      round.release();
      const result = await until(async () => { const r = await status(); return r.status !== "Running" && r; }, "partial readiness failure");
      assert.equal(result.status, "Failed", JSON.stringify(result));
      assert.ok(result.error.includes("api " + round.fault + " failed"), result.error);
      if (round.cleanupFault) assert.ok(result.error.includes("web cleanup failed"), result.error);
      const events = JSON.parse(execFileSync(temporal, ["workflow", "show", "--workflow-id", trace, "--address", "127.0.0.1:" + ports.temporal, "--output", "json"], { encoding: "utf8" })).events;
      const starts = events.filter(e => e.activityTaskScheduledEventAttributes?.activityType?.name === "Process");
      assert.deepEqual(starts, []);
      assert.deepEqual(round.first, []);
      assert.deepEqual(round.tools, []);
      assert.deepEqual([...new Set(round.deleted)].sort(), ["physical-api", "physical-web"]);
      console.log(JSON.stringify({ trace, fault, starts, modelCalls: 0, cleanupAttempts: round.deleted, cleanupFailed: round.cleanupFault }));
    }
  }
  return { server, reply, verify };
}
