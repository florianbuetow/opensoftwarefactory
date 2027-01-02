import assert from "node:assert/strict";
import fs from "node:fs";
import test from "node:test";
import vm from "node:vm";

const app = fs.readFileSync(new URL("web/app.js", import.meta.url), "utf8");
const helpers = app.slice(app.indexOf("async function pool"), app.indexOf("// Pending gates"));
const deferred = () => {
  let resolve, reject;
  const promise = new Promise((yes, no) => { resolve = yes; reject = no; });
  return { promise, resolve, reject };
};
function setup({ api, loadBlob = async () => ({ text: "{}" }) }) {
  const context = { api, loadBlob, atob, TextDecoder };
  vm.runInNewContext(`${helpers}\nglobalThis.testRunIndex = runIndex;\nglobalThis.testBatchBlobs = batchBlobs;`, context);
  return context.testRunIndex;
}

test("refresh removes cached runs absent from a successful server listing", async () => {
  const index = setup({ api: async () => ({ runs: [] }) });
  index.records.set("gone", { trace_id: "gone" });
  index.statuses.set("gone", { status: "Completed" });
  await index.refresh();
  assert.equal(index.records.has("gone"), false);
  assert.equal(index.statuses.has("gone"), false);
});

test("refresh loads runs and terminal statuses from sqldb in a single request", async () => {
  const asked = [];
  const index = setup({
    api: async (_method, path) => {
      asked.push(path);
      return {
        runs: [
          { trace_id: "done-1", workflow: "default/w", started: "2026-11-27T01:00:00Z", status: "Completed" },
          { trace_id: "live-1", workflow: "default/w", started: "2026-11-27T01:05:00Z", status: "Running" },
        ],
      };
    },
  });
  await index.refresh();
  assert.deepEqual(asked, ["/api/sqldb/runs"]);
  assert.equal(index.records.get("done-1")?.workflow, "default/w");
  assert.equal(index.statuses.get("done-1")?.status, "Completed");
  assert.equal(index.statuses.has("live-1"), false, "running runs keep live status polling");
});

test("refresh batch-fetches metadata.json once for failed and blocked runs", async () => {
  const b64 = (obj) => Buffer.from(JSON.stringify(obj), "utf8").toString("base64");
  const calls = [];
  const index = setup({
    api: async (method, path, body) => {
      calls.push({ method, path, body });
      if (path === "/api/sqldb/runs") {
        return {
          runs: [
            { trace_id: "ok-1", workflow: "default/w", started: "2026-11-27T01:00:00Z", status: "Completed" },
            { trace_id: "fail-1", workflow: "default/w", started: "2026-11-27T01:01:00Z", status: "Failed" },
            { trace_id: "block-1", workflow: "default/w", started: "2026-11-27T01:02:00Z", status: "Blocked" },
            { trace_id: "live-1", workflow: "default/w", started: "2026-11-27T01:05:00Z", status: "Running" },
          ],
        };
      }
      assert.equal(method, "POST");
      assert.equal(path, "/api/blobs/blobs/batch");
      return {
        items: {
          "runs/fail-1/metadata.json": { found: true, data: b64({ error: "step failed — timeout" }) },
          "runs/block-1/metadata.json": { found: true, data: b64({ error: "needs approval" }) },
        },
      };
    },
  });
  await index.refresh();
  assert.equal(calls.length, 2);
  assert.equal(calls[0].path, "/api/sqldb/runs");
  assert.equal(calls[1].path, "/api/blobs/blobs/batch");
  assert.deepEqual(Array.from(calls[1].body.ids), ["runs/fail-1/metadata.json", "runs/block-1/metadata.json"]);
  assert.equal(index.statuses.get("fail-1")?.error, "step failed — timeout");
  assert.equal(index.statuses.get("fail-1")?.blocked, "");
  assert.equal(index.statuses.get("block-1")?.error, "needs approval");
  assert.equal(index.statuses.get("block-1")?.blocked, "needs approval");

  // A second refresh does not re-fetch metadata.json for already-loaded terminal runs.
  calls.length = 0;
  await index.refresh();
  assert.deepEqual(calls.map((c) => c.path), ["/api/sqldb/runs"]);
});

test("batchBlobs chunks large ID lists and decodes UTF-8 text", async () => {
  const b64 = (text) => Buffer.from(text, "utf8").toString("base64");
  const chunks = [];
  const context = {
    atob,
    TextDecoder,
    api: async (method, path, body) => {
      assert.equal(method, "POST");
      assert.equal(path, "/api/blobs/blobs/batch");
      chunks.push(Array.from(body.ids));
      const items = {};
      for (const id of body.ids) items[id] = { found: true, data: b64(`val:${id}:✓`) };
      return { items };
    },
  };
  vm.runInNewContext(`${helpers}\nglobalThis.testBatchBlobs = batchBlobs;`, context);
  const ids = Array.from({ length: 205 }, (_, i) => `runs/t-${i}/metadata.json`);
  const res = await context.testBatchBlobs([...ids, ids[0]]);
  assert.deepEqual(chunks.map((c) => c.length), [200, 5]);
  assert.equal(res.size, 205);
  assert.equal(res.get("runs/t-0/metadata.json"), "val:runs/t-0/metadata.json:✓");
  assert.equal(res.get("runs/t-204/metadata.json"), "val:runs/t-204/metadata.json:✓");
});

function badgeSetup(api) {
  const badge = app.slice(app.indexOf("const runsState ="), app.indexOf("function showRunsBadge"));
  const context = { api, showRunsBadge() {} };
  vm.runInNewContext(`${helpers}\n${badge}\nglobalThis.state = runsState;`, context);
  return context;
}

test("the Runs badge publishes only a complete fresh count and recovers after failure", async () => {
  let phase;
  const context = badgeSetup(async (_method, path) => {
    if (path === "/api/sqldb/runs") {
      if (phase === "index failure") throw new Error("index unavailable");
      return { runs: ["live", "live", "missing"].map(trace_id => ({ trace_id, status: "Running" })) };
    }
    if (path.endsWith("/missing")) {
      if (phase === "status failure") throw Object.assign(new Error("upstream not found"), { status: 502 });
      throw Object.assign(new Error("run not found"), { status: 404 });
    }
    assert.equal(path, "/api/orchestrator/runs/live");
    // A workflow waiting at a human gate is still Running in the orchestrator.
    return { status: phase === "finished" ? "Completed" : "Running" };
  });
  for (const [step, loaded, active] of [
    ["running", true, 1], ["index failure", false, 0], ["waiting", true, 1],
    ["status failure", false, 0], ["waiting", true, 1], ["finished", true, 0],
  ]) {
    phase = step;
    await context.refreshRunsBadge();
    assert.deepEqual({ ...context.state }, { loaded, active }, phase);
  }
});

test("decisions, sessions, dev pods, and cluster health reset stale badge state on failure and count only active pods", async () => {
  const slice = app.slice(app.indexOf("// Pending gates"), app.indexOf("// runWorkflow loads"));
  const clusterSlice = app.slice(app.indexOf("async function refreshClusterHealth"), app.indexOf("// A run waits"));
  const badges = {
    "decisions-badge": { textContent: "", hidden: true, title: "" },
    "sessions-badge": { textContent: "", hidden: true, title: "" },
    "chats-badge": { textContent: "", hidden: true, title: "" },
    "runs-badge": { textContent: "", hidden: true, title: "" },
    "devpods-badge": { textContent: "", hidden: true, title: "" },
  };
  let fail = false;
  const context = {
    $: (id) => badges[id] || null,
    updateNavCounts() {},
    fitMenu() {},
    setNavCount(badge, name) {
      const n = name === "devpods" ? context.devPodsState.pods.length : 0;
      badge.textContent = n ? String(n) : "";
      badge.hidden = !n;
    },
    document: { dispatchEvent() {} },
    Event: class { constructor(type) { this.type = type; } },
    api: async (_method, path) => {
      if (fail) throw new Error("backend unavailable");
      if (path === "/api/orchestrator/decisions") return { decisions: [{ workflow_id: "w1", step: "review" }] };
      if (path === "/api/orchestrator/sessions") return { sessions: [{ session: "user-sessions/t1/s" }] };
      if (path === "/api/connectors/devpods") {
        return [
          { id: "p-run", phase: "Running" },
          { id: "p-pend", phase: "Pending" },
          { id: "p-create", phase: "Creating" },
          { id: "p-miss", phase: "Missing" },
          { id: "p-unk", phase: "Unknown" },
          { id: "p-fail", phase: "Failed" },
          { id: "p-done", phase: "Succeeded" },
          { id: "p-term", phase: "Terminating" },
        ];
      }
      if (path === "/api/cluster/deployments") return { items: [{ metadata: { name: "orchestrator" }, spec: { replicas: 1 }, status: { readyReplicas: 1 } }] };
      return {};
    },
  };
  vm.runInNewContext(`${helpers}\n${slice}\n${clusterSlice}\nglobalThis.out = { decisionsState, sessionsState, devPodsState, clusterHealth, refreshDecisions, refreshSessions, refreshDevPods, refreshClusterHealth };`, context);
  context.devPodsState = context.out.devPodsState;

  await context.out.refreshDecisions();
  await context.out.refreshSessions();
  await context.out.refreshDevPods();
  await context.out.refreshClusterHealth();
  assert.equal(context.out.decisionsState.pending.length, 1);
  assert.equal(badges["decisions-badge"].hidden, false);
  assert.equal(context.out.sessionsState.pending.length, 1);
  assert.equal(badges["sessions-badge"].hidden, false);
  assert.deepEqual(Array.from(context.out.devPodsState.pods, (p) => p.id), ["p-run", "p-pend", "p-create"]);
  assert.equal(badges["devpods-badge"].textContent, "3");
  assert.equal(context.out.clusterHealth.services.length, 1);

  fail = true;
  await context.out.refreshDecisions();
  await context.out.refreshSessions();
  await context.out.refreshDevPods();
  await context.out.refreshClusterHealth();
  assert.equal(context.out.decisionsState.loaded, false);
  assert.equal(context.out.decisionsState.pending.length, 0);
  assert.equal(badges["decisions-badge"].hidden, true);
  assert.equal(context.out.sessionsState.loaded, false);
  assert.equal(context.out.sessionsState.pending.length, 0);
  assert.equal(badges["sessions-badge"].hidden, true);
  assert.equal(context.out.devPodsState.loaded, false);
  assert.equal(context.out.devPodsState.pods.length, 0);
  assert.equal(badges["devpods-badge"].hidden, true);
  assert.equal(context.out.clusterHealth.loaded, false);
  assert.equal(context.out.clusterHealth.services.length, 0);
});

test("api and loadBlob disable browser caching and startApp refreshes state on tab return and pageshow", () => {
  const apiSrc = app.slice(app.indexOf("async function api("), app.indexOf("// Factory services return"));
  const blobSrc = app.slice(app.indexOf("async function loadBlob("), app.indexOf("// downloadBlob saves"));
  const startSrc = app.slice(app.indexOf("function startApp()"));
  assert.match(apiSrc, /cache:\s*"no-store"/);
  assert.match(blobSrc, /cache:\s*"no-store"/);
  assert.match(startSrc, /addEventListener\("visibilitychange"/);
  assert.match(startSrc, /addEventListener\("pageshow"/);
  assert.match(startSrc, /addEventListener\("online"/);
});

test("a stale runs response overlapping removal is listed again", async () => {
  const first = deferred();
  let listings = 0;
  const index = setup({
    api: async (_method, path) => {
      assert.equal(path, "/api/sqldb/runs");
      listings++;
      return listings === 1 ? first.promise : { runs: [] };
    },
  });
  index.records.set("gone", { trace_id: "gone" });
  const refreshing = index.refresh();
  index.forget("gone");
  first.resolve({ runs: [{ trace_id: "gone", workflow: "default/w", status: "Completed" }] });
  await refreshing;
  assert.equal(listings, 2);
  assert.equal(index.records.has("gone"), false);
});

test("a delayed status response cannot restore a locally removed status", async () => {
  const status = deferred(), requested = deferred();
  const index = setup({ api: async (_method, path) => {
    if (path.startsWith("/api/orchestrator/runs/")) { requested.resolve(); return status.promise; }
    return { objects: [] };
  } });
  const checking = index.status("gone");
  await requested.promise;
  index.forget("gone");
  status.resolve({ status: "Completed", artifacts: {} });
  await checking;
  assert.equal(index.statuses.has("gone"), false);
});

test("a failed server listing retains the last good run cache", async () => {
  const index = setup({ api: async () => { throw new Error("gateway unavailable"); } });
  index.records.set("known", { trace_id: "known" });
  index.statuses.set("known", { status: "Completed" });
  await assert.rejects(index.refresh(), /gateway unavailable/);
  assert.equal(index.records.has("known"), true);
  assert.equal(index.statuses.has("known"), true);
});

test("attempt records are trace metadata, not visible step artifacts", async () => {
  const index = setup({ api: async (_method, path) => {
    assert.equal(path, "/api/blobs/trace/run-1");
    return { objects: [
      { id: "runs/run-1/research.attempt-2.run.json", created: "2026-01-02" },
      { id: "runs/run-1/research.attempt-1.run.json", created: "2026-01-01" },
      { id: "runs/run-1/research.run.json", created: "2026-01-02" },
    ] };
  } });
  const out = await index.outputs("run-1");
  assert.equal(out.records.has("research"), true);
  assert.deepEqual(Array.from(out.attemptRecords.get("research")), [
    "runs/run-1/research.attempt-1.run.json",
    "runs/run-1/research.attempt-2.run.json",
  ]);
  assert.deepEqual(Object.keys(out.artifacts), []);
});

test("routed child execution records remain timeline metadata", async () => {
  const index = setup({ api: async () => ({ objects: [
    { id: "runs/run-1/route/research.attempt-2.run.json", created: "2026-01-02" },
    { id: "runs/run-1/route/research.attempt-1.run.json", created: "2026-01-01" },
    { id: "runs/run-1/route/research.run.json", created: "2026-01-02" },
    { id: "runs/run-1/route/research", created: "2026-01-02" },
  ] }) });
  const out = await index.outputs("run-1");
  assert.equal(out.records.has("route/research"), true);
  assert.deepEqual(Array.from(out.attemptRecords.get("route/research")), [
    "runs/run-1/route/research.attempt-1.run.json",
    "runs/run-1/route/research.attempt-2.run.json",
  ]);
  assert.equal(out.nested.has("route"), true);
  assert.equal("route/research.run.json" in out.artifacts, false);
});

// ---- The queue for trace listings ----

function queueSetup(limit = 2) {
  const context = { api: async () => ({}), loadBlob: async () => ({ text: "{}" }) };
  vm.runInNewContext(`${helpers}\nglobalThis.testQueue = traceQueue;`, context);
  const started = [], jobs = new Map();
  const queue = context.testQueue((key) => { started.push(key); const job = deferred(); jobs.set(key, job); return job.promise; }, limit);
  const tick = () => new Promise((done) => { setTimeout(done, 0); });
  return { queue, started, jobs, tick };
}

test("at most two trace listings are in flight, and one request per trace is shared", async () => {
  const { queue, started, jobs, tick } = queueSetup();
  const a = queue.ask("a"), again = queue.ask("a"), b = queue.ask("b"), c = queue.ask("c"), cAgain = queue.ask("c");
  await tick();
  assert.deepEqual(started, ["a", "b"]);
  assert.equal(a, again, "in flight: shared");
  assert.equal(c, cAgain, "waiting: shared");
  assert.deepEqual({ ...queue.size() }, { flying: 2, waiting: 1, kept: 0 });
  jobs.get("a").resolve({ objects: [1] });
  assert.deepEqual(await a, { objects: [1] });
  await tick();
  assert.deepEqual(started, ["a", "b", "c"]);
  jobs.get("b").reject(new Error("gateway"));
  await assert.rejects(b, /gateway/);
  jobs.get("c").resolve({});
  await c;
  await tick();
  assert.deepEqual({ ...queue.size() }, { flying: 0, waiting: 0, kept: 0 });
});

test("the listing asked for last is served first, and one asked again moves to the front", async () => {
  const { queue, started, jobs, tick } = queueSetup();
  for (const key of ["a", "b", "row-1", "row-2", "row-3", "opened"]) queue.ask(key);
  queue.ask("row-1"); // the person opened this run
  await tick();
  jobs.get("a").resolve({});
  await tick();
  jobs.get("b").resolve({});
  await tick();
  assert.deepEqual(started, ["a", "b", "row-1", "opened"]);
  jobs.get("row-1").resolve({});
  jobs.get("opened").resolve({});
  await tick();
  assert.deepEqual(started.slice(4), ["row-3", "row-2"]);
});

test("the shown page goes first, and what only a page left behind waits for is dropped", async () => {
  const { queue, started, jobs, tick } = queueSetup();
  queue.show("runs");
  queue.ask("a", { owner: "runs" });
  queue.ask("b", { owner: "runs" });
  const mine = queue.ask("shown", { owner: "runs" });
  queue.ask("background", { owner: "decisions" }); // asked later by a page that is not shown
  await tick();
  jobs.get("a").resolve({});
  await tick();
  assert.deepEqual(started, ["a", "b", "shown"], "the shown page's request before a later one of another page");

  const left = queue.ask("left", { owner: "runs" });
  const both = queue.ask("both", { owner: "runs" });
  queue.ask("both", { owner: "decisions" });
  queue.show("decisions");
  await assert.rejects(left, (e) => e.dropped === true);
  assert.deepEqual({ ...queue.size() }, { flying: 2, waiting: 2, kept: 0 }, "background and both stay");
  jobs.get("b").resolve({});
  jobs.get("shown").resolve({});
  await mine;
  await tick();
  assert.deepEqual(started.slice(3).sort(), ["background", "both"]);
  jobs.get("both").resolve({ objects: [] });
  assert.deepEqual(await both, { objects: [] });
});

test("the listing of a finished run is kept and never asked for again", async () => {
  const { queue, started, jobs, tick } = queueSetup();
  const first = queue.ask("done", { final: true });
  await tick();
  jobs.get("done").resolve({ objects: ["x"] });
  await first;
  assert.deepEqual(await queue.ask("done"), { objects: ["x"] });
  assert.deepEqual(await queue.ask("done", { fresh: true }), { objects: ["x"] });
  assert.deepEqual(started, ["done"]);
  // A running run is asked again each time.
  const running = queue.ask("running");
  await tick();
  jobs.get("running").resolve({});
  await running;
  queue.ask("running");
  await tick();
  assert.deepEqual(started, ["done", "running", "running"]);
  // A removed run is no longer kept.
  queue.forget("done");
  queue.ask("done");
  await tick();
  assert.equal(started.filter((k) => k === "done").length, 2);
});

test("a listing that started before the run finished is not taken for the final one", async () => {
  const { queue, started, jobs, tick } = queueSetup();
  const early = queue.ask("run"); // asked while the run was running
  await tick();
  const final = queue.ask("run", { final: true });
  const fresh = queue.ask("run", { fresh: true });
  assert.notEqual(final, early);
  jobs.get("run").resolve({ objects: ["old"] });
  assert.deepEqual(await early, { objects: ["old"] });
  await tick();
  assert.deepEqual(started, ["run", "run"], "asked once more, shared by both");
  jobs.get("run").resolve({ objects: ["old", "last"] });
  assert.deepEqual(await final, { objects: ["old", "last"] });
  assert.deepEqual(await fresh, { objects: ["old", "last"] });
  assert.deepEqual(await queue.ask("run"), { objects: ["old", "last"] });
  assert.equal(started.length, 2, "and that one is kept");
});

test("a row's status never asks for the trace listing; the opened run is listed once when finished", async () => {
  const asked = [];
  let status = "Running";
  const index = setup({ api: async (_method, path) => {
    asked.push(path);
    if (path.startsWith("/api/orchestrator/runs/")) return { status, artifacts: {} };
    return { objects: [{ id: "runs/run-1/build", created: "2026-01-01" }] };
  } });
  const listings = () => asked.filter((p) => p.startsWith("/api/blobs/trace/")).length;
  const row = await index.status("run-1", 0, "");
  assert.equal(listings(), 0);
  assert.equal(row.status, "Running");
  assert.equal(index.statuses.get("run-1").status, "Running", "the row's status is cached without the listing");
  // The detail lists the run; a running one again at the next poll.
  assert.deepEqual(Object.keys((await index.status("run-1", 0)).artifacts), ["build"]);
  await index.status("run-1", 0);
  assert.equal(listings(), 2);
  // Finished: the row learns it first, the detail then lists it once more, and never again.
  status = "Completed";
  await index.status("run-1", 0, "");
  assert.equal(listings(), 2);
  const done = await index.status("run-1", 0);
  assert.equal(listings(), 3);
  assert.deepEqual(Array.from(done.order), ["build"]);
  await index.status("run-1", 0);
  await index.status("run-1", 0, "");
  assert.equal(listings(), 3);
  assert.equal(asked.filter((p) => p.startsWith("/api/orchestrator/runs/")).length, 4);
});

test("a listing that fails is asked again instead of being cached as a run without steps", async () => {
  let fail = true, listings = 0;
  const index = setup({ api: async (_method, path) => {
    if (path.startsWith("/api/orchestrator/runs/")) return { status: "Completed", artifacts: {} };
    listings++;
    if (fail) throw new Error("gateway");
    return { objects: [{ id: "runs/run-1/build", created: "2026-01-01" }] };
  } });
  assert.deepEqual(Object.keys((await index.status("run-1")).artifacts), []);
  fail = false;
  assert.deepEqual(Object.keys((await index.status("run-1")).artifacts), ["build"]);
  await index.status("run-1");
  assert.equal(listings, 2);
});

test("the run metadata is noted, never listed as a step", async () => {
  const index = setup({ api: async () => ({ objects: [
    { id: "runs/run-1/metadata.json", created: "2026-01-01" },
    { id: "runs/run-1/run.json", created: "2026-01-01" },
    { id: "runs/run-1/input", created: "2026-01-01" },
    { id: "runs/run-1/research", created: "2026-01-02" },
  ] }) });
  const out = await index.outputs("run-1");
  assert.deepEqual(Object.keys(out.artifacts), ["research"]);
  assert.deepEqual(Array.from(out.order), ["research"]);
  assert.equal(out.metadata, true);
  const older = setup({ api: async () => ({ objects: [{ id: "runs/run-2/research", created: "2026-01-02" }] }) });
  assert.equal((await older.outputs("run-2")).metadata, false, "a run from before the metadata");
});

// A step after a merge or batch node runs once per message the node forwards.
test("the objects of a pass belong to their step and pass; they are no steps of their own", async () => {
  const index = setup({ api: async () => ({ objects: [
    { id: "runs/run-1/intake", created: "2026-01-01" },
    { id: "runs/run-1/compare.pass-2", created: "2026-01-04" },
    { id: "runs/run-1/compare.pass-1", created: "2026-01-02" },
    { id: "runs/run-1/compare.pass-1.run.json", created: "2026-01-02" },
    { id: "runs/run-1/compare.pass-2.run.json", created: "2026-01-04" },
    { id: "runs/run-1/compare.pass-2.attempt-2.run.json", created: "2026-01-04" },
    { id: "runs/run-1/compare.pass-2.attempt-1.run.json", created: "2026-01-03" },
    { id: "runs/run-1/compare.pass-3.run.json", created: "2026-01-05" },
    { id: "runs/run-1/review.1", created: "2026-01-06" },
  ] }) });
  const out = await index.outputs("run-1");
  assert.deepEqual(Object.keys(out.artifacts).sort(), ["compare", "intake", "review.1"], "compare.pass-2 is not a step");
  assert.equal(out.artifacts.compare, "runs/run-1/compare.pass-2", "the step shows the output of its newest pass");
  assert.deepEqual(Array.from(out.order), ["intake", "compare", "review.1"], "ordered by its first pass");
  assert.deepEqual(JSON.parse(JSON.stringify(out.passes)), { compare: [
    { pass: 1, artifact: "runs/run-1/compare.pass-1", record: "compare.pass-1" },
    { pass: 2, artifact: "runs/run-1/compare.pass-2", record: "compare.pass-2" },
    { pass: 3, artifact: "", record: "compare.pass-3" },
  ] });
  // Records keep the pass in their key, so each pass has its own execution record and attempts.
  assert.deepEqual([...out.records].sort(), ["compare.pass-1", "compare.pass-2", "compare.pass-3"]);
  assert.deepEqual(Array.from(out.attemptRecords.get("compare.pass-2")), [
    "runs/run-1/compare.pass-2.attempt-1.run.json", "runs/run-1/compare.pass-2.attempt-2.run.json",
  ]);
});

test("a pass of a nested step is attributed to its path under the workflow node", async () => {
  const index = setup({ api: async () => ({ objects: [
    { id: "runs/run-1/build/write.pass-1", created: "2026-01-02" },
    { id: "runs/run-1/build/write.pass-2", created: "2026-01-03" },
    { id: "runs/run-1/build/write.pass-2.run.json", created: "2026-01-03" },
    { id: "runs/run-1/build/plan", created: "2026-01-01" },
  ] }) });
  const out = await index.outputs("run-1");
  assert.deepEqual(Object.keys(out.artifacts), []);
  assert.deepEqual(JSON.parse(JSON.stringify(out.nestedArtifacts)), { "build/plan": "runs/run-1/build/plan", "build/write": "runs/run-1/build/write.pass-2" });
  assert.deepEqual(Array.from(out.passes["build/write"], (p) => p.pass), [1, 2]);
  assert.equal(out.passes["build/write"][1].record, "build/write.pass-2");
  assert.deepEqual([...out.nested], ["build"]);
  const status = await index.status("run-1");
  assert.equal(status.passes["build/write"].length, 2, "the status carries the passes");
});

test("a run from before its workflow moved into a group is listed, filtered and named with that workflow", async () => {
  const groupedName = app.slice(app.indexOf("function groupedName("), app.indexOf("\n}\n", app.indexOf("function groupedName(")) + 3);
  const context = {
    titleCase: (s) => String(s || ""), midTruncate: (s) => s,
    api: async (_m, path) => (path === "/api/orchestrator/workflows" ? { workflows: [{ name: "default/workflow-1" }, { name: "a/dup" }, { name: "b/dup" }] } : { directories: [] }),
    loadBlob: async () => ({ text: "{}" }),
  };
  vm.runInNewContext(`${helpers}\n${groupedName}\nglobalThis.testRunIndex = runIndex;`, context);
  const index = context.testRunIndex;
  await index.loadWorkflowNames();
  index.records.set("old", { trace_id: "old", workflow: "workflow-1", started: "2026-11-16T00:00:00Z" });
  index.records.set("new", { trace_id: "new", workflow: "default/workflow-1", started: "2026-11-23T00:00:00Z" });
  index.records.set("odd", { trace_id: "odd", workflow: "dup", started: "2026-11-20T00:00:00Z" });
  assert.equal(index.workflowOf(index.records.get("old")), "default/workflow-1");
  assert.deepEqual([...index.list("default/workflow-1").map((r) => r.trace_id)], ["new", "old"], "one filter holds both");
  assert.equal(index.name("old"), "default/workflow-1");
  assert.equal(index.workflowOf(index.records.get("odd")), "dup", "two groups hold that name: no guess");
  assert.equal(index.records.get("old").workflow, "workflow-1", "the record itself never changes");
});

test("registry discovery follows bounded pages and rejects a repeated cursor", async () => {
  const source = app.slice(app.indexOf("async function api("), app.indexOf("// Factory services return"));
  const seen = [];
  const pages = [
    { entries: [{ name: "test/a" }], query_complete: false, next_cursor: "test/a" },
    { entries: [{ name: "test/b" }], query_complete: true },
  ];
  const context = { fetch: async path => {
    seen.push(path);
    return { ok: true, text: async () => JSON.stringify(pages.shift()) };
  } };
  vm.runInNewContext(source, context);
  const result = await context.api("GET", "/api/agents/agents");
  assert.deepEqual(Array.from(result.entries, e => e.name), ["test/a", "test/b"]);
  assert.deepEqual(seen, ["/api/agents/agents", "/api/agents/agents?cursor=test%2Fa"]);
  assert.equal(result.query_complete, true);
  pages.push(...Array(2).fill({ entries: [], query_complete: false, next_cursor: "test/a" }));
  await assert.rejects(context.api("GET", "/api/skills/skills"), /cursor/);
});

test("outputs records the run input artifact without listing input as a workflow step", async () => {
  const index = setup({
    api: async (_method, path) => {
      if (path === "/api/orchestrator/runs/run-in") return { status: "Completed" };
      return {
        objects: [
          { id: "runs/run-in/input", created: "2026-01-01T00:00:00Z" },
          { id: "runs/run-in/run.json", created: "2026-01-01T00:00:01Z" },
          { id: "runs/run-in/rate", created: "2026-01-01T00:00:02Z" },
        ],
      };
    },
  });
  const out = await index.outputs("run-in");
  assert.equal(out.inputArtifact, "runs/run-in/input");
  assert.deepEqual([...out.order], ["rate"]);
  assert.deepEqual(Object.keys(out.artifacts), ["rate"]);
  const status = await index.status("run-in");
  assert.equal(status.inputArtifact, "runs/run-in/input");
});

test("agent metrics use only the selected run's top-level team logs across passes", async () => {
  const ids = ["teams/t/solve.pass-1/members/foreman.json", "teams/t/solve.pass-2/members/foreman.json",
    "teams/t/child/solve/members/foreman.json", "teams/other/solve/members/foreman.json", "teams/t/solve/team.json"];
  const index = setup({ api: async () => ({ objects: ids.map(id => ({ id, revision: "v1" })) }) });
  const out = await index.outputs("t");
  assert.deepEqual([...out.memberRecords.keys()], ["solve/foreman"]);
  assert.deepEqual(Array.from(out.memberRecords.get("solve/foreman"), f => f.id), ids.slice(0, 2));
  assert.equal(out.records.size, 0);
});
