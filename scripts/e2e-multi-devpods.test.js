import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import { acceptanceFailure, runCase, verifyManifest, verifyOverlap, verifyScopedManifest } from "./e2e-multi-devpods.js";

const trace = "01900000000070008000000000000001";
const manifest = {
  schema_version: 1, trace_id: trace, creator: "orchestrator", execution: "root", step: "reader", generation: 1,
  pods: [
    { alias: "web", pod_id: "pod-web", access: "write", checkouts: [{ alias: "default", path: "/workspace", repository: "test-web", source_commit: "a".repeat(40) }] },
    { alias: "api", pod_id: "pod-api", access: "read", checkouts: [{ alias: "default", path: "/workspace", repository: "test-api", source_commit: "b".repeat(40) }] },
  ],
};
const emptyManifest = { ...manifest, pods: manifest.pods.map((pod) => ({ ...pod, checkouts: [] })) };

test("shared-empty fixtures are pinned repository-free variants with pre-stop file checks", () => {
  const fixture = JSON.parse(readFileSync(new URL("../fixtures/factory/orchestrator/test.json", import.meta.url), "utf8"));
  const byName = new Map(fixture.workflows.map((workflow) => [workflow.name, workflow]));
  for (const [name, expectedVersion] of [["test/pod-empty-sequential", 6], ["test/pod-empty-team", 4], ["test/pod-empty-child", 4], ["test/pod-empty-parent", 5]]) {
    assert.equal(byName.get(name)?.version, expectedVersion, `${name} is pinned`);
  }
  for (const name of ["test/pod-empty-sequential", "test/pod-empty-team", "test/pod-empty-parent"]) {
    const workflow = byName.get(name);
    const pods = workflow.steps.filter((step) => step.service === "devpod");
    assert.equal(pods.length, 2);
    assert.ok(pods.every((pod) => pod.stop_on_exit && !("repository" in pod)));
    assert.equal(workflow.steps.filter((step) => step.command?.includes("/proc/sys/kernel/random/uuid")).length, 2);
    assert.ok(workflow.steps.some((step) => step.command === "cat evidence/receipt.txt"), `${name} verifies a receipt before stop`);
  }
  assert.equal(byName.get("test/pod-empty-parent").steps.find((step) => step.id === "child").workflow, "test/pod-empty-child@v4");
  const source = readFileSync(new URL("e2e-multi-devpods.js", import.meta.url), "utf8");
  assert.match(source, /process\.argv\[2\] === "shared-empty" \? sharedEmpty/);
});

test("manifest evidence requires distinct physical pods and complete source identities", () => {
  assert.equal(verifyManifest(manifest, ["web", "api"]).length, 2);
  assert.throws(() => verifyManifest({ ...manifest, pods: manifest.pods.map((pod) => ({ ...pod, pod_id: "same" })) }, ["web", "api"]), /distinct physical IDs/);
  assert.throws(() => verifyManifest({ ...manifest, pods: [{ ...manifest.pods[0], checkouts: [{ ...manifest.pods[0].checkouts[0], source_commit: "short" }] }] }, ["web"]), /resolved SHA/);
});

test("scoped manifests keep exact alias order, access and recorded physical targets", () => {
  verifyScopedManifest({ ...manifest, pods: [manifest.pods[1]] }, manifest, ["api"], "reader");
  assert.throws(() => verifyScopedManifest({ ...manifest, pods: [{ ...manifest.pods[0], pod_id: "forged" }] }, manifest, ["web"], "probe"), /recorded physical pod/);
  assert.throws(() => verifyScopedManifest({ ...manifest, pods: [manifest.pods[0]] }, manifest, ["api"], "peer"), /exact ordered aliases/);
});

test("parallel reader evidence requires overlapping closed run intervals", () => {
  const records = new Map([
    ["reader", { started: "2026-12-15T12:00:00Z", finished: "2026-12-15T12:00:05Z" }],
    ["reviewer", { started: "2026-12-15T12:00:01Z", finished: "2026-12-15T12:00:04Z" }],
  ]);
  verifyOverlap(records, ["reader", "reviewer"]);
  records.set("reviewer", { started: "2026-12-15T12:00:06Z", finished: "2026-12-15T12:00:07Z" });
  assert.throws(() => verifyOverlap(records, ["reader", "reviewer"]), /overlapped/);
});

test("run harness cross-checks status, manifests, marker output, records and denial evidence", async () => {
  let nonce = "";
  const calls = [];
  const call = async (method, route, body) => {
    calls.push(`${method} ${route}`);
    if (method === "POST") {
      nonce = String(body).match(/Nonce: ([^.]+)/)?.[1] || "";
      return { trace_id: trace, execution_id: "root" };
    }
    if (route === `/api/orchestrator/runs/${trace}`) return { status: "Completed" };
    const prefix = `/api/blobs/blobs/runs/${trace}/`;
    if (route === prefix + "metadata.json") return { trace_id: trace, workflow: { name: "test/pod-isolation" }, workspaces: `runs/${trace}/workspaces.json` };
    if (route === prefix + "workspaces.json") return manifest;
    if (route === `/api/blobs/list/runs/${trace}`) return { objects: [
      { id: `runs/${trace}/probe.workspace-1` }, { id: `runs/${trace}/probe.workspace-1.input` },
      { id: `runs/${trace}/probe.run.json` }, { id: `runs/${trace}/probe` },
    ] };
    if (route === prefix + "probe.workspace-1") return { ...manifest, pods: [manifest.pods[0]] };
    if (route === prefix + "probe") return { nonce, evidence: "web default web-2; api refused" };
    if (route === prefix + "probe.run.json") return { status: "completed", finished: "2026-12-15T12:00:00Z", events: [{ kind: "tool_call", status: "failed", tool_call_id: "call-denied" }] };
    throw new Error(`unexpected controlled request ${method} ${route}`);
  };
  const evidence = await runCase({ name: "test/pod-isolation", version: 1, artifact: "probe", aliases: ["web", "api"], observed: ["test-web"], denied: true, cases: ["W08"] }, call);
  assert.equal(evidence.result, "passed");
  assert.deepEqual(evidence.scoped_manifests, [`runs/${trace}/probe.workspace-1`]);
  assert.ok(calls.some((entry) => entry.startsWith("POST /api/orchestrator/workflows/test%2Fpod-isolation/runs")));
});

test("team evidence proves exact member subsets, replies, nonce and closure", async () => {
  let nonce = "";
  const markers = { web: "33333333-3333-4333-8333-333333333333", api: "44444444-4444-4444-8444-444444444444" };
  const memberPods = { "pod-lead": emptyManifest.pods, "pod-peer-a": [emptyManifest.pods[0]], "pod-peer-b": [emptyManifest.pods[1]] };
  const call = async (method, route, body) => {
    if (method === "POST") {
      nonce = String(body).match(/Nonce: ([^.]+)/)?.[1] || "";
      return { trace_id: trace, execution_id: "root" };
    }
    if (route === `/api/orchestrator/runs/${trace}`) return { status: "Completed" };
    const prefix = `/api/blobs/blobs/runs/${trace}/`;
    if (route === prefix + "metadata.json") return { trace_id: trace, workflow: { name: "test/pod-empty-team" }, workspaces: `runs/${trace}/workspaces.json` };
    if (route === prefix + "workspaces.json") return emptyManifest;
    if (route === `/api/blobs/list/runs/${trace}`) return { objects: Object.keys(memberPods).flatMap((member) => [
      { id: `runs/${trace}/team.workspace-0-${member}` }, { id: `runs/${trace}/team.workspace-0-${member}.input` },
    ]) };
    for (const [member, pods] of Object.entries(memberPods)) if (route === prefix + `team.workspace-0-${member}`) return { ...emptyManifest, member, pods };
    if (route === prefix + "team") return { nonce, evidence: `${markers.web} ${markers.api} replies pod-peer-a pod-peer-b receipts` };
    for (const alias of ["web", "api"]) {
      if (route === prefix + `verify-${alias}-marker`) return { exit_code: 0, stdout: `${markers[alias]}\n` };
      if (route === prefix + `verify-${alias}-receipt`) return { exit_code: 0, stdout: `${alias} ${nonce} ${markers[alias]}\n` };
    }
    const teamPrefix = `/api/blobs/blobs/teams/${trace}/team/`;
    if (route === teamPrefix + "team.json") return { trace_id: trace, members: Object.keys(memberPods).map((name) => ({ name, kind: "agent", ref: `test/${name}@v1` })) };
    if (route === teamPrefix + "finished.json") return { summary: `${nonce} finished` };
    const member = route.match(new RegExp(`^${teamPrefix}members/(.+)\\.json$`))?.[1];
    if (member) return { member, agent: `test/${member}@v2`, messages: [{ role: "system" }, { role: "assistant", content: `${nonce} reply` }] };
    throw new Error(`unexpected controlled request ${method} ${route}`);
  };
  const evidence = await runCase({
    name: "test/pod-empty-team", version: 1, artifact: "team", aliases: ["web", "api"], repositoryFree: true, memberVersion: 2,
    members: { "pod-lead": ["web", "api"], "pod-peer-a": ["web"], "pod-peer-b": ["api"] },
    files: { markers: { web: "verify-web-marker", api: "verify-api-marker" }, receipts: { web: "verify-web-receipt", api: "verify-api-receipt" } }, cases: ["W07"],
  }, call);
  assert.equal(evidence.result, "passed");
  assert.equal(evidence.scoped_manifests.length, 3);
});

test("two-agent evidence proves shared targets, attributed receipts and closed records", async () => {
  let nonce = "";
  const records = ["writer", "reviewer"];
  const call = async (method, route, body) => {
    if (method === "POST") { nonce = String(body).match(/Nonce: ([^.]+)/)?.[1] || ""; return { trace_id: trace, execution_id: "root" }; }
    if (route === `/api/orchestrator/runs/${trace}`) return { status: "Completed" };
    const prefix = `/api/blobs/blobs/runs/${trace}/`;
    if (route === prefix + "metadata.json") return { trace_id: trace, workflow: { name: "test/two-pods-two-agents" }, workspaces: `runs/${trace}/workspaces.json` };
    if (route === prefix + "workspaces.json") return manifest;
    if (route === `/api/blobs/list/runs/${trace}`) return { objects: records.flatMap((name) => [
      { id: `runs/${trace}/${name}.workspace-1` }, { id: `runs/${trace}/${name}.run.json` },
    ]) };
    for (const name of records) {
      if (route === prefix + `${name}.workspace-1`) return manifest;
      if (route === prefix + `${name}.run.json`) return { status: "completed", finished: "2026-12-15T12:00:00Z", events: [{ kind: "tool_call", status: "completed", tool_call_id: `${name}-read` }] };
    }
    if (route === prefix + "reviewer") return { nonce, evidence: "web-2 api-2 web evidence/receipt.txt api evidence/receipt.txt" };
    throw new Error(`unexpected controlled request ${method} ${route}`);
  };
  const evidence = await runCase({
    name: "test/two-pods-two-agents", version: 1, artifact: "reviewer", aliases: ["web", "api"], observed: ["test-web", "test-api"],
    receipts: ["web", "api"], scopes: { writer: ["web", "api"], reviewer: ["web", "api"] }, cases: ["W06", "W09"],
  }, call);
  assert.deepEqual(evidence.aliases, [{ alias: "web", pod_id: "pod-web" }, { alias: "api", pod_id: "pod-api" }]);
});

test("repository-free sequential evidence independently binds random markers to receipts", async () => {
  let nonce = "";
  const markers = { web: "11111111-1111-4111-8111-111111111111", api: "22222222-2222-4222-8222-222222222222" };
  const call = async (method, route, body) => {
    if (method === "POST") { nonce = String(body).match(/Nonce: ([^.]+)/)?.[1] || ""; return { trace_id: trace, execution_id: "root" }; }
    if (route === `/api/orchestrator/runs/${trace}`) return { status: "Completed" };
    const prefix = `/api/blobs/blobs/runs/${trace}/`;
    if (route === prefix + "metadata.json") return { trace_id: trace, workflow: { name: "test/pod-empty-sequential" }, workspaces: `runs/${trace}/workspaces.json` };
    if (route === prefix + "workspaces.json") return emptyManifest;
    if (route === `/api/blobs/list/runs/${trace}`) return { objects: ["writer", "reviewer"].flatMap((name) => [
      { id: `runs/${trace}/${name}.workspace-1` }, { id: `runs/${trace}/${name}.run.json` },
    ]) };
    for (const name of ["writer", "reviewer"]) {
      if (route === prefix + `${name}.workspace-1`) return emptyManifest;
      if (route === prefix + `${name}.run.json`) return { status: "completed", started: "2026-12-15T12:00:00Z", finished: "2026-12-15T12:00:01Z", events: [{ kind: "tool_call", status: "completed", tool_call_id: `${name}-tool` }] };
    }
    if (route === prefix + "reviewer") return { nonce, evidence: `web=${markers.web} api=${markers.api} web receipt.txt api receipt.txt` };
    for (const alias of ["web", "api"]) {
      if (route === prefix + `verify-${alias}-marker`) return { exit_code: 0, stdout: `${markers[alias]}\n` };
      if (route === prefix + `verify-${alias}-receipt`) return { exit_code: 0, stdout: `${alias} ${nonce} ${markers[alias]}\n` };
    }
    throw new Error(`unexpected controlled request ${method} ${route}`);
  };
  await runCase({
    name: "test/pod-empty-sequential", version: 1, artifact: "reviewer", aliases: ["web", "api"], repositoryFree: true,
    scopes: { writer: ["web", "api"], reviewer: ["web", "api"] }, receipts: ["web", "api"],
    files: { markers: { web: "verify-web-marker", api: "verify-api-marker" }, receipts: { web: "verify-web-receipt", api: "verify-api-receipt" } }, cases: ["W06"],
  }, call);
});

test("targeted command evidence proves W11 reached the selected alias", async () => {
  let nonce = "";
  const call = async (method, route, body) => {
    if (method === "POST") { nonce = String(body).match(/Nonce: ([^.]+)/)?.[1] || ""; return { trace_id: trace, execution_id: "root" }; }
    if (route === `/api/orchestrator/runs/${trace}`) return { status: "Completed" };
    const prefix = `/api/blobs/blobs/runs/${trace}/`;
    if (route === prefix + "metadata.json") return { trace_id: trace, workflow: { name: "test/pod-lifecycle" }, workspaces: `runs/${trace}/workspaces.json` };
    if (route === prefix + "workspaces.json") return manifest;
    if (route === `/api/blobs/list/runs/${trace}`) return { objects: [{ id: `runs/${trace}/reader.workspace-1` }, { id: `runs/${trace}/reader.run.json` }] };
    if (route === prefix + "reader.workspace-1") return { ...manifest, pods: [manifest.pods[0]] };
    if (route === prefix + "reader") return { nonce, evidence: "web-2" };
    if (route === prefix + "command") return { exit_code: 0, stdout: "api-2\n", stderr: "" };
    if (route === prefix + "reader.run.json") return { status: "completed", finished: "2026-12-15T12:00:00Z", events: [{ kind: "tool_call", status: "completed", tool_call_id: "reader-web" }] };
    throw new Error(`unexpected controlled request ${method} ${route}`);
  };
  await runCase({
    name: "test/pod-lifecycle", version: 1, artifact: "reader", aliases: ["web", "api"], observed: ["test-web"],
    command: { artifact: "command", marker: "api-2" }, scopes: { reader: ["web"] }, cases: ["W11"],
  }, call);
});

test("nested workflow evidence proves child-only and parent-retained aliases", async () => {
  let nonce = "";
  const markers = { web: "55555555-5555-4555-8555-555555555555", api: "66666666-6666-4666-8666-666666666666" };
  const call = async (method, route, body) => {
    if (method === "POST") { nonce = String(body).match(/Nonce: ([^.]+)/)?.[1] || ""; return { trace_id: trace, execution_id: "root" }; }
    if (route === `/api/orchestrator/runs/${trace}`) return { status: "Completed" };
    const prefix = `/api/blobs/blobs/runs/${trace}/`;
    if (route === prefix + "metadata.json") return { trace_id: trace, workflow: { name: "test/pod-empty-parent" }, workspaces: `runs/${trace}/workspaces.json` };
    if (route === prefix + "workspaces.json") return emptyManifest;
    if (route === `/api/blobs/list/runs/${trace}`) return { objects: [
      { id: `runs/${trace}/child/writer.workspace-1` }, { id: `runs/${trace}/reader.workspace-1` }, { id: `runs/${trace}/reader.run.json` },
    ] };
    if (route === prefix + "child/writer.workspace-1") return { ...emptyManifest, execution: "root/child", pods: [emptyManifest.pods[1]] };
    if (route === prefix + "reader.workspace-1") return emptyManifest;
    if (route === prefix + "reader") return { nonce, evidence: `parent ${markers.web} ${markers.api}` };
    for (const alias of ["web", "api"]) if (route === prefix + `verify-${alias}-marker`) return { exit_code: 0, stdout: `${markers[alias]}\n` };
    if (route === prefix + "verify-api-receipt") return { exit_code: 0, stdout: `api ${nonce} ${markers.api}\n` };
    if (route === prefix + "reader.run.json") return { status: "completed", finished: "2026-12-15T12:00:00Z", events: [{ kind: "tool_call", status: "completed", tool_call_id: "parent-read" }] };
    throw new Error(`unexpected controlled request ${method} ${route}`);
  };
  await runCase({
    name: "test/pod-empty-parent", version: 1, artifact: "reader", aliases: ["web", "api"], repositoryFree: true,
    scopes: { "child/writer": ["api"], reader: ["web", "api"] },
    files: { markers: { web: "verify-web-marker", api: "verify-api-marker" }, receipts: { api: "verify-api-receipt" } }, cases: ["W10"],
  }, call);
});

test("diagnostics name the workflow and preserve primary plus cleanup failures", async () => {
  await assert.rejects(
    runCase({ name: "test/broken", version: 3, artifact: "answer", aliases: [] }, async (method) => method === "POST" ? { trace_id: trace } : { status: "Failed", error: "clone failed" }),
    /test\/broken@v3: test\/broken@v3: clone failed/,
  );
  const primary = new Error("assertion failed"), cleanup = new Error("sweep failed");
  const combined = acceptanceFailure(primary, [cleanup]);
  assert.equal(combined.errors[0], primary);
  assert.equal(combined.errors[1], cleanup);
  assert.equal(acceptanceFailure(undefined, []), null);
});
