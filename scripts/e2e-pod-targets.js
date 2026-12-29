// Repository-free real-pod acceptance for target routing, explicit stop and forced cleanup.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { mkdir, writeFile } from "node:fs/promises";
import { randomUUID } from "node:crypto";
import { fileURLToPath } from "node:url";
import { api, checkTestBindings } from "./e2e-ui.js";

const workflows = {
  targets: { name: "test/pod-empty-targets", version: 6 },
  reverse: { name: "test/pod-empty-targets", version: 7 },
  lifecycle: { name: "test/pod-empty-lifecycle", version: 3 },
  cancel: { name: "test/pod-empty-cancel", version: 3 },
};
const terminal = new Set(["Completed", "Failed", "Canceled", "Cancelled", "Blocked", "Terminated", "TimedOut", "Timed out"]);
const ownedRuns = new Set();
const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms));
const uuid = /^[0-9a-f]{8}-[0-9a-f]{4}-[1-5][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/;

async function waitFor(label, check, timeoutMs = 600000) {
  const deadline = Date.now() + timeoutMs;
  let last;
  while (Date.now() < deadline) {
    last = await check();
    if (last?.done) return last.value;
    await sleep(1000);
  }
  throw new Error(`${label} did not finish: ${JSON.stringify(last)}`);
}

async function blob(call, id) {
  return call("GET", `/api/blobs/blobs/${id.split("/").map(encodeURIComponent).join("/")}`);
}

async function start(call, spec, task) {
  const started = await call("POST", `/api/orchestrator/workflows/${encodeURIComponent(spec.name)}/runs?version=${spec.version}`, task);
  assert.ok(started.trace_id && started.execution_id, `${spec.name} returned trace and execution IDs`);
  ownedRuns.add(started.trace_id);
  console.log("Checking", spec.name, started.trace_id);
  return started;
}

async function completed(call, trace) {
  return waitFor(`run ${trace}`, async () => {
    const status = await call("GET", `/api/orchestrator/runs/${trace}`);
    return { done: terminal.has(status.status) || status.status !== "Running", value: status };
  });
}

async function waitingSession(call, trace, step) {
  return waitFor(`session ${trace}/${step}`, async () => {
    const sessions = (await call("GET", "/api/orchestrator/sessions")).sessions || [];
    const found = sessions.find((session) => session.trace_id === trace && session.step === step);
    if (!found && call === api) {
      const current = await call("GET", "/api/orchestrator/runs/" + trace);
      assert.equal(current.status, "Running", current.error || "run ended before opening session");
    }
    return { done: Boolean(found), value: found };
  });
}

async function manifest(call, trace) {
  const metadata = await blob(call, `runs/${trace}/metadata.json`);
  const value = await blob(call, metadata.workspaces);
  assert.deepEqual(value.pods.map((pod) => pod.alias), ["web", "api"]);
  assert.equal(new Set(value.pods.map((pod) => pod.pod_id)).size, 2);
  assert.ok(value.pods.every((pod) => pod.checkouts.length === 0));
  return value;
}

function sessionPods(session, expectedAliases, label) {
  const pods = session.pods || [];
  assert.deepEqual(pods.map((pod) => pod.alias), expectedAliases, `${label} carries the exact scoped aliases while waiting`);
  assert.equal(new Set(pods.map((pod) => pod.pod_id)).size, pods.length, `${label} carries distinct physical pod IDs`);
  return pods;
}

function marker(command, label) {
  assert.equal(command.exit_code, 0, `${label} command succeeded`);
  const value = String(command.stdout).trim();
  assert.match(value, uuid, `${label} is an unpredictable marker`);
  return value;
}

export async function verifyTargets(call = api, put = call, reverse = false) {
  const commandAlias = reverse ? "web" : "api", skillAlias = reverse ? "api" : "web";
  const nonce = `targets-${randomUUID()}`;
  const started = await start(call, reverse ? workflows.reverse : workflows.targets, `Nonce: ${nonce}. Read evidence/id.txt in ${skillAlias} with devpod__read_file. Compare it to the output of the carried test/pod-marker skill using skills__run_skill_script. Preserve the exact nonce and marker.`);
  const session = await waitingSession(call, started.trace_id, "reader");
  const waitingPods = sessionPods(session, [commandAlias], "interactive target session");
  const commandMarker = marker(await blob(call, `runs/${started.trace_id}/command`), `${commandAlias} command target`);
  const script = await blob(call, `runs/${started.trace_id}/script`);
  const record = await blob(call, `runs/${started.trace_id}/script.run.json`);
  const effects = record.events.filter(e => e.kind === "tool_call").map(({ name, status, tool_call_id }) => ({ name, status, tool_call_id }));
  if (call === api) {
    await mkdir("tmp/acceptance", { recursive: true });
    await writeFile(`tmp/acceptance/${started.trace_id}-skill.json`, JSON.stringify({ trace: started.trace_id, effects, script }, null, 2));
  }
  for (const name of ["devpod__read_file", "skills__run_skill_script"]) assert.ok(effects.some(e => e.name === name && e.status === "completed"), `${name} must succeed on ${skillAlias}`);
  assert.ok(JSON.stringify(script).includes(nonce), "skill result preserves nonce");

  const chat = await call("POST", "/api/orchestrator/sessions/chat", JSON.stringify({
    workflow_id: session.workflow_id, trace_id: started.trace_id, step_id: "reader", session: session.session,
    tab: "pod-reader", agent: "test/pod-reader@v8", created_by: "factory-test",
    message: `Nonce: ${nonce}. Read evidence/id.txt from your assigned ${commandAlias} pod_alias. Return the exact marker in JSON.`,
  }));
  assert.ok(String(chat.reply).includes(commandMarker), "interactive read matches the command target");
  const history = await blob(call, `${session.session}/chats/pod-reader.json`);
  assert.equal(history.trace_id, started.trace_id);
  const chatRead = history.events.find(e => e.name === "devpod__read_file" && e.status === "completed");
  assert.ok(chatRead, "chat must read the marker using its assigned tool");
  assert.ok(history.messages.some(m => m.role === "tool" && m.content.includes(commandMarker)), "chat tool returned the verified marker");
  await put("PUT", `/api/blobs/blobs/${session.session}/files/result.txt`, String(chat.reply));
  await call("POST", "/api/orchestrator/sessions/complete", JSON.stringify({ workflow_id: session.workflow_id, step: "reader", file: "result.txt", completed_by: "factory-test" }));
  const status = await completed(call, started.trace_id);
  assert.equal(status.status, "Completed", status.error || status.status);
  const workspaces = await manifest(call, started.trace_id);
  const completedTargets = workspaces.pods.filter((pod) => waitingPods.some((waiting) => waiting.alias === pod.alias));
  assert.deepEqual(completedTargets.map((pod) => pod.pod_id), waitingPods.map((pod) => pod.pod_id), "completed manifest keeps the waiting session target");

  const webMarker = marker(await blob(call, `runs/${started.trace_id}/verify-web`), "web skill target");
  const apiMarker = marker(await blob(call, `runs/${started.trace_id}/verify-api`), "api chat target");
  assert.notEqual(webMarker, apiMarker);
  const expected = { web: webMarker, api: apiMarker };
  assert.equal(expected[commandAlias], commandMarker);
  for (const effect of effects.filter(e => ["devpod__read_file", "skills__run_skill_script"].includes(e.name))) {
    assert.ok(record.messages.some(m => m.role === "tool" && m.tool_call_id === effect.tool_call_id && m.content.includes(expected[skillAlias])), `${effect.name} returned the correct marker`);
  }
  assert.ok(JSON.stringify(script).includes(expected[skillAlias]), `skill script and direct read reached ${skillAlias}`);
  await assert.rejects(
    call("POST", "/api/orchestrator/sessions/chat", JSON.stringify({ workflow_id: session.workflow_id, step_id: "reader", session: session.session, tab: "stale", agent: "test/pod-reader@v8", message: "stale", created_by: "factory-test" })),
    /404|no such waiting session/,
  );
  const open = (await call("GET", "/api/orchestrator/sessions")).sessions || [];
  assert.ok(!open.some((candidate) => candidate.trace_id === started.trace_id), "completed session is closed");
  return { trace_id: started.trace_id, nonce, command: { alias: commandAlias, marker: commandMarker }, skill: { alias: skillAlias, marker: expected[skillAlias] }, chat: { alias: commandAlias, marker: commandMarker, tool: chatRead.name, status: chatRead.status }, pods: workspaces.pods.map((pod) => ({ alias: pod.alias, pod_id: pod.pod_id })) };
}

export async function verifyLifecycle(call = api) {
  const nonce = `lifecycle-${randomUUID()}`;
  const started = await start(call, workflows.lifecycle, `Nonce: ${nonce}. Read the remaining authorized marker after api is explicitly stopped.`);
  const status = await completed(call, started.trace_id);
  assert.equal(status.status, "Completed", status.error || status.status);
  const workspaces = await manifest(call, started.trace_id);
  const api = marker(await blob(call, `runs/${started.trace_id}/use-api`), "api before stop");
  const stopped = await blob(call, `runs/${started.trace_id}/stop-api`);
  assert.equal(stopped.stopped, true);
  assert.equal(stopped.pod, workspaces.pods.find((pod) => pod.alias === "api").pod_id);
  const web = marker(await blob(call, `runs/${started.trace_id}/verify-web`), "web after api stop");
  const reader = await blob(call, `runs/${started.trace_id}/read-web`);
  assert.ok(JSON.stringify(reader).includes(nonce) && JSON.stringify(reader).includes(web));
  assert.notEqual(web, api);
  return { trace_id: started.trace_id, nonce, stopped: { alias: "api", pod_id: stopped.pod }, retained: { alias: "web", marker: web } };
}

export async function verifyForcedShutdown(call = api) {
  const nonce = `cancel-${randomUUID()}`;
  const baseline = await call("GET", "/api/connectors/devpods");
  const before = Array.isArray(baseline) ? baseline : baseline.devpods || [];
  const started = await start(call, workflows.cancel, `Nonce: ${nonce}. Wait for the person after reading both assigned markers.`);
  const session = await waitingSession(call, started.trace_id, "wait");
  const waitingPods = sessionPods(session, ["web", "api"], "forced-shutdown session");
  await call("POST", `/api/orchestrator/runs/${started.trace_id}/shutdown`, JSON.stringify({ mode: "forced", reason: "repository-free W13 forced shutdown" }));
  const status = await completed(call, started.trace_id);
  assert.ok(["Canceled", "Cancelled", "Terminated", "Failed"].includes(status.status), `forced shutdown ended ${status.status}`);
  await waitFor("forced cleanup", async () => {
    const response = await call("GET", "/api/connectors/devpods");
    const pods = Array.isArray(response) ? response : response.devpods || [];
    const created = new Set(waitingPods.map((pod) => pod.pod_id));
    return { done: pods.every((pod) => !created.has(pod.id)), value: pods };
  }, 120000);
  const sessions = (await call("GET", "/api/orchestrator/sessions")).sessions || [];
  assert.ok(!sessions.some((candidate) => candidate.trace_id === started.trace_id), "forced shutdown closes the waiting session");
  await assert.rejects(call("POST", "/api/orchestrator/sessions/chat", JSON.stringify({ workflow_id: session.workflow_id, step_id: "wait", session: session.session, tab: "stale", agent: "test/pod-reader@v8", message: "stale", created_by: "factory-test" })), /404|no such waiting session/);
  const afterResponse = await call("GET", "/api/connectors/devpods");
  const after = Array.isArray(afterResponse) ? afterResponse : afterResponse.devpods || [];
  assert.deepEqual(after.map((pod) => pod.id).sort(), before.map((pod) => pod.id).sort(), "forced shutdown restores pod inventory");
  return { trace_id: started.trace_id, nonce, status: status.status, cleaned: waitingPods.map((pod) => pod.pod_id) };
}

export async function shutdownOwnedRuns(call = api) {
  const failures = [];
  for (const trace of ownedRuns) {
    try {
      const status = await call("GET", `/api/orchestrator/runs/${trace}`);
      if (status.status === "Running") {
        await call("POST", `/api/orchestrator/runs/${trace}/shutdown`, JSON.stringify({ mode: "forced", reason: "pod target acceptance cleanup" }));
        await completed(call, trace);
      }
    } catch (error) {
      failures.push(new Error(`cleanup of run ${trace}: ${error.message}`, { cause: error }));
    }
  }
  ownedRuns.clear();
  return failures;
}

export function combinedFailure(primary, cleanup) {
  const failures = [...(primary ? [primary] : []), ...cleanup];
  return failures.length ? new AggregateError(failures, "pod target acceptance or cleanup failed") : null;
}

async function verify() {
  const specs = Object.values(workflows);
  await checkTestBindings(api, specs.map((spec) => spec.name));
  const baseline = await api("GET", "/api/orchestrator/runs?limit=10000");
  assert.ok(!baseline.runs.some((run) => run.workflow.startsWith("test/")), "a pre-existing test run would be removed by the sweep");
  const available = new Map(((await api("GET", "/api/orchestrator/workflows")).workflows || []).map((workflow) => [workflow.name, workflow.versions || []]));
  for (const spec of specs) assert.ok(available.get(spec.name)?.includes(spec.version), `${spec.name}@v${spec.version} must be deployed`);
  const podIDs = async () => {
    const current = await api("GET", "/api/connectors/devpods");
    return (Array.isArray(current) ? current : current.devpods).map(p => p.id).sort();
  };
  const initialPods = await podIDs();
  let primary;
  const evidence = {};
  try {
    const errors = [];
    for (const [name, run] of Object.entries({ targets: verifyTargets, reverse: () => verifyTargets(api, api, true), lifecycle: verifyLifecycle, cancel: verifyForcedShutdown })) {
      try { evidence[name] = await run(); }
      catch (error) {
        errors.push(error);
        evidence[name] = { result: "failed" };
        errors.push(...await shutdownOwnedRuns());
      }
    }
    await mkdir("tmp/acceptance", { recursive: true });
    await writeFile("tmp/acceptance/pod-targets-e2e.json", JSON.stringify({ schema_version: 1, created: new Date().toISOString(), evidence }, null, 2));
    if (errors.length) throw new AggregateError(errors, "target checks failed");
  } catch (error) {
    primary = error;
  } finally {
    const cleanup = await shutdownOwnedRuns();
    try { assert.deepEqual(await podIDs(), initialPods, "target suite restores the original pod inventory"); }
    catch (error) { cleanup.push(error); }
    try { execFileSync("./scripts/e2e.sh", ["ui-sweep"], { stdio: "inherit" }); } catch (error) { cleanup.push(error); }
    const failure = combinedFailure(primary, cleanup);
    if (failure) throw failure;
  }
  console.log("PASS pod targets: W11 command/skill/chat, W12 explicit stop, W13 forced cleanup");
}

if (process.argv[1] === fileURLToPath(import.meta.url)) await verify();
