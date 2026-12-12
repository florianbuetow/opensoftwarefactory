import assert from "node:assert/strict";
import test from "node:test";
import { checkTestBindings, preflight, run, sweep } from "./e2e-ui.js";

// A fake factory: the test workflows exist, runs complete or wait at once. It starts with a test
// run someone started in a browser and a run of an operator's workflow.
function factory({ failOneStep = false, deleteFails = false } = {}) {
  const calls = [];
  const runs = new Map([["stray", "test/e2e-waits-for-person"], ["theirs", "default/workflow-1"]]);
  const shutdowns = new Map();
  let next = 0;
  const call = async (method, route, body) => {
    calls.push(`${method} ${route}`);
    if (method === "GET" && route === "/api/orchestrator/intake/bindings") return [];
    if (route === "/api/orchestrator/workflows") return { workflows: [
      { name: "test/e2e-one-step" },
      { name: "test/e2e-waits-for-person" },
      { name: "test/team-turn-timeout" },
      { name: "test/persistent-shutdown" },
      { name: "test/github-issue-to-pr" },
      { name: "test/github-pr-review" },
      { name: "test/devpod-timeout" },
      { name: "default/workflow-1" },
    ] };
    const start = /^\/api\/orchestrator\/workflows\/(.+)\/runs\?version=2$/.exec(route);
    if (method === "POST" && start) { const trace = `t${++next}`; runs.set(trace, decodeURIComponent(start[1])); return { trace_id: trace }; }
    if (method === "POST" && route === "/api/orchestrator/intake/runs") {
      const trace = `t${++next}`;
      runs.set(trace, JSON.parse(body).workflow);
      return { trace_id: trace };
    }
    if (method === "GET" && route === "/api/connectors/git/repositories") return [{ name: "claims-build", default_branch: "main" }];
    const sd = /^\/api\/orchestrator\/runs\/(.+)\/shutdown$/.exec(route);
    if (method === "POST" && sd) {
      const mode = body ? JSON.parse(body).mode : "cooperative";
      shutdowns.set(sd[1], mode);
      return { ok: true, mode };
    }
    const status = /^\/api\/orchestrator\/runs\/(.+)$/.exec(route);
    if (method === "GET" && status) {
      const workflow = runs.get(status[1]);
      if (shutdowns.get(status[1]) === "forced") return { status: "Cancelled" };
      if (shutdowns.get(status[1]) === "cooperative") return { status: "Completed" };
      if (workflow === "test/team-turn-timeout") return { status: "Failed" };
      const completed = ["test/e2e-one-step", "test/github-issue-to-pr", "test/github-pr-review", "test/devpod-timeout"].includes(workflow);
      return { status: completed ? (failOneStep ? "Failed" : "Completed") : "Running" };
    }
    if (method === "DELETE" && status) { if (!deleteFails) runs.delete(status[1]); return null; }
    if (route === "/api/orchestrator/sessions") return { sessions: [...runs].filter(([, w]) => w === "test/e2e-waits-for-person").map(([t]) => ({ session: `user-sessions/${t}/talk` })) };
    if (route === "/api/blobs/blobs/runs/t8/pod") return { pod: "pod-timeout-1" };
    if (route === "/api/connectors/devpods") return [];
    if (route === "/api/blobs/list/runs") return { directories: [...runs.keys()] };
    const record = /^\/api\/blobs\/blobs\/runs\/(.+)\/run\.json$/.exec(route);
    if (record) return { workflow: runs.get(record[1]) };
    const metadata = /^\/api\/blobs\/blobs\/runs\/(.+)\/metadata\.json$/.exec(route);
    if (metadata && runs.get(metadata[1]) === "test/team-turn-timeout")
      return { failed_step: "review", failed_team_member: "echo", failed_agent: "test/echo@v2" };
    const list = /^\/api\/blobs\/list\/runs\/(.+)$/.exec(route);
    if (list) return { objects: [
      { id: `runs/${list[1]}/answer` },
      { id: `runs/${list[1]}/watch` },
      { id: `runs/${list[1]}/implement` },
      { id: `runs/${list[1]}/review` },
      ...(shutdowns.get(list[1]) === "cooperative" ? [{ id: `runs/${list[1]}/cleanup` }] : []),
    ] };
    if (method === "POST" && route === "/api/orchestrator/schedules") return { id: "sched-1" };
    if (method === "POST" && route === "/api/orchestrator/schedules/sched-1/run") { const trace = `t${++next}`; runs.set(trace, "test/e2e-one-step"); return { trace_id: trace }; }
    if (method === "GET" && route === "/api/orchestrator/schedules/sched-1/runs") {
      const trace = [...runs.entries()].filter(([, w]) => w === "test/e2e-one-step").pop()?.[0] || "t1";
      return { runs: [{ trace_id: trace, status: failOneStep ? "Failed" : "Completed" }] };
    }
    if (method === "DELETE" && route === "/api/orchestrator/schedules/sched-1") return null;
    if (method === "DELETE" && route === "/api/integrations/instances/e2e-slack-intake") return null;
    if (method === "POST" && route === "/api/integrations/instances") return { id: "e2e-slack-intake", revision: "r1" };
    if (method === "POST" && route === "/api/orchestrator/intake/bindings") return { id: "bind-slack-1", revision: "r1" };
    if (method === "DELETE" && route === "/api/orchestrator/intake/bindings/bind-slack-1") return null;
    if (method === "POST" && route === "/api/integrations/instances/e2e-slack-intake/webhook") {
      const trace = `t${++next}`;
      runs.set(trace, "test/e2e-one-step");
      return { accepted: 1 };
    }
    if (method === "GET" && route.startsWith("/api/blobs/blobs/intake-claims/")) {
      const trace = [...runs.entries()].filter(([, w]) => w === "test/e2e-one-step").pop()?.[0] || "t1";
      return { trace_id: trace };
    }
    if (method === "GET" && /^\/api\/blobs\/blobs\/runs\/.+\/input$/.test(route)) {
      return { kind: "slack", instance_id: "e2e-slack-intake", target: { channel_or_chat: "C_E2E" } };
    }
    throw new Error(`unexpected ${method} ${route}`);
  };
  return { call, calls, runs };
}

test("the live check runs only the test workflows and leaves no test run behind", async () => {
  const f = factory();
  await run({ call: f.call, log: () => {} });
  const started = f.calls.filter((c) => c.startsWith("POST "));
  assert.deepEqual(started, [
    "POST /api/orchestrator/workflows/test%2Fe2e-one-step/runs?version=2",
    "POST /api/orchestrator/workflows/test%2Fe2e-waits-for-person/runs?version=2",
    "POST /api/orchestrator/runs/t2/shutdown",
    "POST /api/orchestrator/workflows/test%2Fpersistent-shutdown/runs?version=2",
    "POST /api/orchestrator/runs/t3/shutdown",
    "POST /api/orchestrator/workflows/test%2Fteam-turn-timeout/runs?version=2",
    "POST /api/orchestrator/schedules",
    "POST /api/orchestrator/schedules/sched-1/run",
    "POST /api/orchestrator/intake/runs",
    "POST /api/orchestrator/intake/runs",
    "POST /api/orchestrator/workflows/test%2Fdevpod-timeout/runs?version=2",
    "POST /api/integrations/instances",
    "POST /api/orchestrator/intake/bindings",
    "POST /api/integrations/instances/e2e-slack-intake/webhook",
  ]);
  assert.deepEqual([...f.runs.keys()], ["theirs"], "its own runs and the stray test run are gone; the operator's run stays");
  assert.ok(!f.calls.some((c) => c.startsWith("POST ") && c.includes("default")), "it never starts another workflow");
  assert.ok(!f.calls.includes("DELETE /api/orchestrator/runs/theirs"), "it never removes another workflow's run");
});

test("a failing check still removes every test run", async () => {
  const f = factory({ failOneStep: true });
  await assert.rejects(run({ call: f.call, log: () => {} }), /test\/e2e-one-step ended Failed/);
  assert.deepEqual([...f.runs.keys()], ["theirs"]);
});

test("the sweep fails while a test run is still there", async () => {
  const f = factory({ deleteFails: true });
  await assert.rejects(sweep({ call: f.call, log: () => {} }), /test runs are left behind: stray/);
});

test("preflight fails unless the factory is fully up, naming what is missing", async () => {
  const up = (overrides = {}) => async (method, route) => {
    if (route in overrides) { const v = overrides[route]; if (v instanceof Error) throw v; return v; }
    if (route === "/healthz") return { status: "ok" };
    if (route === "/api/cluster/deployments") return { items: [{ metadata: { name: "orchestrator" }, spec: { replicas: 1 }, status: { readyReplicas: 1 } }] };
    if (route === "/api/orchestrator/workflows") return { workflows: [
      { name: "test/e2e-one-step" },
      { name: "test/e2e-waits-for-person" },
      { name: "test/team-turn-timeout" },
      { name: "test/persistent-shutdown" },
      { name: "test/github-issue-to-pr" },
      { name: "test/github-pr-review" },
      { name: "test/devpod-timeout" },
    ] };
    throw new Error(`unexpected ${method} ${route}`);
  };
  await preflight({ call: up() });
  await assert.rejects(preflight({ call: up({ "/healthz": new Error("fetch failed") }) }), /does not answer \(fetch failed\): start the factory with just start/);
  await assert.rejects(preflight({ call: up({ "/api/cluster/deployments": { items: [] } }) }), /reports no deployments/);
  await assert.rejects(preflight({ call: up({ "/api/cluster/deployments": { items: [{ metadata: { name: "agent" }, spec: { replicas: 1 }, status: {} }] } }) }), /not fully up; not ready: agent \(0\/1\)/);
  await assert.rejects(preflight({ call: up({ "/api/orchestrator/workflows": { workflows: [{ name: "test/e2e-one-step" }] } }) }), /fixtures are not published \(test\/e2e-waits-for-person, test\/team-turn-timeout, test\/persistent-shutdown, test\/github-issue-to-pr, test\/github-pr-review, test\/devpod-timeout\): run just deploy/);
});

test("test runs cannot start an operator workflow through a matching event binding", async () => {
  const source = "test/e2e-one-step";
  const rule = { name: "review", enabled: true, source: "factory", workflow: "operator/reviewer" };
  for (const watched of [[], [source]]) {
    await assert.rejects(checkTestBindings(async () => [{ ...rule, source_workflows: watched }], [source]), /would start operator/);
  }
  await checkTestBindings(async () => [{ ...rule, source_workflows: ["test/one-step"] }], [source]);
});


test("review lookup uses the orchestrator's canonical finished event ID", async () => {
  const { finishedEventId } = await import("./verify-event-review.js");
  assert.equal(finishedEventId("550e8400-e29b-41d4-a716-446655440000"), "94d4b292-bc24-5c64-83b0-fd41a3f6c979");
});
