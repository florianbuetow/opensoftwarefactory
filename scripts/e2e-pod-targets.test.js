import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import { combinedFailure, shutdownOwnedRuns, verifyForcedShutdown, verifyLifecycle, verifyTargets } from "./e2e-pod-targets.js";

const trace = "01900000000070008000000000000011";
const webMarker = "77777777-7777-4777-8777-777777777777";
const apiMarker = "88888888-8888-4888-8888-888888888888";
const workspaceManifest = {
  schema_version: 1, trace_id: trace, creator: "orchestrator", execution: "root", step: "", generation: 1,
  pods: [{ alias: "web", pod_id: "pod-web", access: "write", checkouts: [] }, { alias: "api", pod_id: "pod-api", access: "write", checkouts: [] }],
};
const session = { workflow_id: "wf-run", trace_id: trace, step: "reader", session: `user-sessions/${trace}/reader`, pods: workspaceManifest.pods };

const metadata = (workflow) => ({ trace_id: trace, workflow: { name: workflow, version: 1 }, workspaces: `runs/${trace}/workspaces.json` });

test("target, lifecycle and cancellation fixtures are pinned repository-free workflows", () => {
  const fixture = JSON.parse(readFileSync(new URL("../fixtures/factory/orchestrator/test.json", import.meta.url), "utf8"));
  const names = ["test/pod-empty-targets", "test/pod-empty-lifecycle", "test/pod-empty-cancel"];
  for (const name of names) {
    const workflow = fixture.workflows.find((candidate) => candidate.name === name);
    assert.equal(workflow?.version, 1);
    const pods = workflow.steps.filter((step) => step.service === "devpod");
    assert.equal(pods.length, 2);
    assert.ok(pods.every((pod) => pod.stop_on_exit && !("repository" in pod)));
  }
  const targets = fixture.workflows.find((workflow) => workflow.name === names[0]);
  assert.equal(targets.steps.find((step) => step.id === "command").pod_alias, "api");
  assert.deepEqual(targets.steps.find((step) => step.id === "script").pods, ["web"]);
  assert.deepEqual(targets.steps.find((step) => step.id === "reader").pods, ["api"]);
  const lifecycle = fixture.workflows.find((workflow) => workflow.name === names[1]);
  assert.equal(lifecycle.steps.find((step) => step.id === "stop-api").pod_alias, "api");
});

test("W11 verifies command, skill and chat targets, closes the session and denies stale chat", async () => {
  let completed = false;
  let nonce = "";
  const writes = [];
  const call = async (method, route, body) => {
    if (method === "POST" && route.includes("/workflows/")) { nonce = String(body).match(/Nonce: ([^.]+)/)?.[1] || ""; return { trace_id: trace, execution_id: "root" }; }
    if (route === "/api/orchestrator/sessions") return { sessions: completed ? [] : [{ ...session, pods: [workspaceManifest.pods[1]] }] };
    if (route === `/api/orchestrator/runs/${trace}`) return { status: completed ? "Completed" : "Running" };
    if (route.endsWith("/metadata.json")) return metadata("test/pod-empty-targets");
    if (route.endsWith("/workspaces.json")) return workspaceManifest;
    if (route.endsWith("/command")) return { exit_code: 0, stdout: apiMarker };
    if (route.endsWith("/script")) return { nonce, evidence: webMarker };
    if (route.endsWith("/script.run.json")) return {
      events: ["devpod__read_file", "skills__run_skill_script"].map((name, i) => ({ kind: "tool_call", name, status: "completed", tool_call_id: String(i) })),
      messages: [0, 1].map(i => ({ role: "tool", tool_call_id: String(i), content: webMarker })),
    };
    if (route.endsWith("/chats/pod-reader.json")) return { trace_id: trace, events: [{ name: "devpod__read_file", status: "completed" }], messages: [{ role: "tool", content: apiMarker }] };
    if (route.endsWith("/verify-web")) return { exit_code: 0, stdout: webMarker };
    if (route.endsWith("/verify-api")) return { exit_code: 0, stdout: apiMarker };
    if (method === "POST" && route === "/api/orchestrator/sessions/chat") {
      if (completed) throw new Error("404 no such waiting session");
      return { reply: JSON.stringify({ nonce: "targets", evidence: apiMarker }) };
    }
    if (method === "POST" && route === "/api/orchestrator/sessions/complete") { completed = true; return {}; }
    throw new Error(`unexpected ${method} ${route} ${body || ""}`);
  };
  const put = async (method, route, body) => { writes.push({ method, route, body }); return null; };
  const evidence = await verifyTargets(call, put);
  assert.equal(evidence.command.marker, apiMarker);
  assert.equal(evidence.skill.marker, webMarker);
  assert.equal(evidence.chat.marker, apiMarker);
  assert.equal(writes.length, 1);
  assert.match(writes[0].route, /files\/result\.txt$/);
});

test("W12 verifies explicit api stop after use while web remains readable", async () => {
  let nonce = "";
  const call = async (method, route, body) => {
    if (method === "POST") { nonce = String(body).match(/Nonce: ([^.]+)/)?.[1] || ""; return { trace_id: trace, execution_id: "root" }; }
    if (route === `/api/orchestrator/runs/${trace}`) return { status: "Completed" };
    if (route.endsWith("/metadata.json")) return metadata("test/pod-empty-lifecycle");
    if (route.endsWith("/workspaces.json")) return workspaceManifest;
    if (route.endsWith("/use-api")) return { exit_code: 0, stdout: apiMarker };
    if (route.endsWith("/stop-api")) return { stopped: true, pod: "pod-api" };
    if (route.endsWith("/verify-web")) return { exit_code: 0, stdout: webMarker };
    if (route.endsWith("/read-web")) return { nonce, evidence: webMarker };
    throw new Error(`unexpected ${method} ${route}`);
  };
  const evidence = await verifyLifecycle(call);
  assert.equal(evidence.stopped.pod_id, "pod-api");
  assert.equal(evidence.retained.marker, webMarker);
});

test("W13 forces a waiting session closed and restores pod inventory", async () => {
  let canceled = false;
  const call = async (method, route) => {
    if (method === "POST" && route.includes("/workflows/")) return { trace_id: trace, execution_id: "root" };
    if (method === "POST" && route.endsWith("/shutdown")) { canceled = true; return {}; }
    if (method === "POST" && route === "/api/orchestrator/sessions/chat") throw new Error("404 no such waiting session");
    if (route === "/api/orchestrator/sessions") return { sessions: canceled ? [] : [{ ...session, step: "wait", session: `user-sessions/${trace}/wait` }] };
    if (route === "/api/connectors/devpods") return canceled ? [{ id: "baseline" }] : [{ id: "baseline" }];
    if (route === `/api/orchestrator/runs/${trace}`) return { status: canceled ? "Canceled" : "Running" };
    if (route.endsWith("/metadata.json")) return metadata("test/pod-empty-cancel");
    if (route.endsWith("/workspaces.json")) return workspaceManifest;
    throw new Error(`unexpected ${method} ${route}`);
  };
  const evidence = await verifyForcedShutdown(call);
  assert.equal(evidence.status, "Canceled");
  assert.deepEqual(evidence.cleaned, ["pod-web", "pod-api"]);
});

test("cleanup aggregation retains primary and cleanup failures", () => {
  const primary = new Error("assertion"), cleanup = new Error("sweep");
  const failure = combinedFailure(primary, [cleanup]);
  assert.deepEqual(failure.errors, [primary, cleanup]);
  assert.equal(combinedFailure(undefined, []), null);
});

test("failure cleanup force-stops every owned running trace before sweep", async () => {
  let stopped = false;
  const calls = [];
  const failures = await shutdownOwnedRuns(async (method, route) => {
    calls.push(`${method} ${route}`);
    if (method === "POST" && route.endsWith("/shutdown")) { stopped = true; return {}; }
    if (method === "GET" && route.includes("/runs/")) return { status: stopped ? "Canceled" : "Running" };
    throw new Error(`unexpected cleanup request ${method} ${route}`);
  });
  assert.deepEqual(failures, []);
  assert.ok(calls.some((call) => call.endsWith("/shutdown")));
});
