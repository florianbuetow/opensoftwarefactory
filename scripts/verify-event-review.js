import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { setTimeout as sleep } from "node:timers/promises";
import { api, checkTestBindings } from "./e2e-ui.js";

const reviewer = "test/review-run";
const model = "qwen/qwen3.6-35b-a3b";

// An operator may have swept the original run. The event and the immutable
// graph still identify the source and what a cancellation interrupted.
export async function verifyReview(event, original) {
  await checkTestBindings(api, [reviewer]);
  assert.ok(event.workflow.startsWith("test/"));
  const graph = await api("GET", "/api/orchestrator/workflows/" + encodeURIComponent(event.workflow) + "/versions/" + event.workflow_version);
  const definition = await api("GET", "/api/agents/agents/test/event-reviewer/v4");
  const settings = definition.files["agent.json"];
  assert.deepEqual(settings.models, [model]);
  const start = original
    ? await api("POST", "/api/orchestrator/runs/" + original + "/rerun", JSON.stringify({ workflow_name: reviewer, workflow_version: 4 }))
    : await api("POST", "/api/orchestrator/workflows/test%2Freview-run/runs?version=4", JSON.stringify(event));
  const trace = start.trace_id;
  assert.equal(start.workflow, reviewer);
  const deadline = Date.now() + settings.timeout_seconds * 1000;
  while (Date.now() < deadline) {
    const run = await api("GET", "/api/orchestrator/runs/" + trace);
    if (run.status === "Running") { await sleep(1000); continue; }
    assert.equal(run.status, "Completed", run.error || trace);
    const read = id => api("GET", "/api/blobs/blobs/runs/" + trace + "/" + id);
    assert.deepEqual(await read("input"), event);
    const record = await read("rate.run.json");
    assert.equal(record.model, model);
    for (const tool of ["factory__get_artifact", "factory__workflow_get"]) {
      assert.ok(record.events.some(e => e.kind === "tool_call" && e.name === tool && e.status === "completed"), tool);
    }
    const review = await read("rate");
    assert.equal(review.run_id, event.trace_id);
    assert.equal(review.status, event.status);
    assert.deepEqual(review.steps, graph.steps.map(step => step.id));
    assert.ok(graph.steps.some(step => review.reason.toLowerCase().includes(step.id.toLowerCase())), review.reason);
    console.log("PASS review", original || event.trace_id, "->", trace, event.workflow, event.status);
    return;
  }
  throw new Error("review timeout " + trace);
}

// workflowEventID in services/orchestrator/events.go uses UUIDv5 for the publication key.
export function finishedEventId(execution) {
  const namespace = Buffer.from("17972ed271165c0a883473ccf87a15ae", "hex");
  const bytes = createHash("sha1").update(namespace).update(execution + "\0workflow.finished").digest().subarray(0, 16);
  bytes[6] = (bytes[6] & 15) | 80;
  bytes[8] = (bytes[8] & 63) | 128;
  return bytes.toString("hex").replace(/^(.{8})(.{4})(.{4})(.{4})(.{12})$/, "$1-$2-$3-$4-$5");
}

export async function verifyCancelledReview(started, deadline) {
  const trace = started.trace_id;
  const eventId = finishedEventId(started.execution_id);
  await api("POST", "/api/orchestrator/runs/" + trace + "/shutdown", JSON.stringify({ mode: "forced", reason: "Test cancelled review" }));
  while (Date.now() < deadline) {
    const receipt = await fetch((process.env.FACTORY_UI || "http://localhost:8082") + "/api/blobs/blobs/workflow-event-publications/" + eventId + ".json");
    if (receipt.status === 404) { await sleep(1000); continue; }
    assert.ok(receipt.ok, "Cannot read the published event: " + receipt.status);
    const { event } = await receipt.json();
    assert.equal(event.trace_id, trace);
    assert.equal(event.status, "cancelled");
    const scope = new URLSearchParams({ trace_id: trace, execution_id: started.execution_id });
    const page = await api("GET", "/api/evaluations/evidence?" + scope + "&limit=100");
    assert.equal(page.execution_id, started.execution_id);
    assert.ok(page.spans.every(span => span.execution_id === started.execution_id));
    const artifact = await api("GET", "/api/evaluations/evidence/artifact?" + scope + "&artifact_id=runs/" + trace + "/inspect");
    assert.ok(artifact.content.includes(model));
    await verifyReview(event);
    return;
  }
  throw new Error("Missing cancellation event for " + trace);
}
