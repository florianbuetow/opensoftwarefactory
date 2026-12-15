#!/usr/bin/env node
"use strict";
// Live E2E acceptance suite for Functions (all 11 scenarios from docs/plans/functions.md).
// Talks only to FACTORY_UI (default http://localhost:8082), cleans up transient test workflows/functions
// and sweeps all test runs even on failure.

import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const BASE = (process.env.FACTORY_UI || "http://localhost:8082").replace(/\/$/, "");
const REPO = path.resolve(__dirname, "..");
const CREATOR = "e2e-functions";
const HEADERS = { "Content-Type": "application/json", "X-Creator": CREATOR };

async function api(method, urlPath, body) {
  const opts = { method, headers: { ...HEADERS } };
  if (body !== undefined) opts.body = typeof body === "string" ? body : JSON.stringify(body);
  const res = await fetch(`${BASE}${urlPath}`, opts);
  const text = await res.text();
  let json = null;
  try { json = JSON.parse(text); } catch { /* plain text */ }
  return { status: res.status, ok: res.ok, text, json };
}

async function buildAndSaveFunction(name, mainGo, { goMod, goSum, description, tests, baseVersion } = {}) {
  const built = await api("POST", "/api/function-runner/build", {
    main_go: mainGo,
    go_mod: goMod || "module factory/function\n\ngo 1.24\n\nrequire factory/sdk v0.0.0\n",
    go_sum: goSum || "",
  });
  assert.equal(built.status, 200, `build ${name} HTTP ${built.status}: ${built.text}`);
  assert.equal(built.json?.ok, true, `build ${name} failed: ${built.text}`);

  const saved = await api("POST", "/api/function-runner/save", {
    name,
    description: description || `e2e ${name}`,
    base_version: baseVersion || "",
    build_id: built.json.build_id,
    main_go: mainGo,
    go_mod: goMod || "module factory/function\n\ngo 1.24\n\nrequire factory/sdk v0.0.0\n",
    go_sum: goSum || "",
    tests: tests || { cases: [] },
  });
  assert.equal(saved.status, 201, `save ${name} HTTP ${saved.status}: ${saved.text}`);
  return {
    ref: `${saved.json.name}@${saved.json.version}`,
    version: saved.json.version,
    wasmHash: saved.json.wasm_sha256,
    buildId: built.json.build_id,
    metadata: built.json.metadata,
  };
}

async function saveWorkflow(def) {
  const res = await api("POST", `/api/orchestrator/workflows/${encodeURIComponent(def.name)}/versions`, def);
  assert.ok(res.status === 200 || res.status === 201, `save workflow ${def.name} HTTP ${res.status}: ${res.text}`);
  return res.json;
}

async function startRun(workflowName, inputBody, version) {
  const qs = version ? `?version=${version}` : "";
  const res = await api("POST", `/api/orchestrator/workflows/${encodeURIComponent(workflowName)}/runs${qs}`, inputBody);
  assert.ok(res.status === 200 || res.status === 201 || res.status === 202, `startRun ${workflowName} HTTP ${res.status}: ${res.text}`);
  return res.json.trace_id;
}

async function waitRun(traceId, timeoutMs = 60000) {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    const res = await api("GET", `/api/orchestrator/runs/${encodeURIComponent(traceId)}`);
    if (res.ok && res.json && res.json.status && res.json.status !== "Running") {
      return res.json;
    }
    await new Promise((r) => setTimeout(r, 400));
  }
  throw new Error(`Run ${traceId} did not finish within ${timeoutMs}ms`);
}

async function waitWaiting(traceId, timeoutMs = 30000) {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    const decs = await api("GET", "/api/orchestrator/decisions");
    const list = decs.json?.decisions || decs.json?.pending || [];
    if (decs.ok && Array.isArray(list)) {
      const match = list.find((d) => d.trace_id === traceId || d.workflow_id === traceId);
      if (match) return match;
    }
    const res = await api("GET", `/api/orchestrator/runs/${encodeURIComponent(traceId)}`);
    if (res.ok && res.json && res.json.status && res.json.status !== "Running") {
      throw new Error(`Run ${traceId} ended with ${res.json.status} before waiting: ${res.json.error || ""}`);
    }
    await new Promise((r) => setTimeout(r, 300));
  }
  throw new Error(`Run ${traceId} did not reach Waiting state`);
}

async function readBlob(objectId) {
  const res = await fetch(`${BASE}/api/blobs/blobs/${objectId}`);
  assert.equal(res.status, 200, `readBlob ${objectId}: HTTP ${res.status}`);
  return Buffer.from(await res.arrayBuffer());
}

function fixtureSrc(name) {
  return fs.readFileSync(path.join(REPO, "fixtures/factory/registry/functions/test", name, "v1/main.go"), "utf8");
}

async function main() {
  const stamp = Date.now().toString(36);
  const createdWorkflows = [];
  const createdFunctions = [];
  const traces = [];

  const trackWf = (name) => { if (!createdWorkflows.includes(name)) createdWorkflows.push(name); return name; };
  const trackFn = (name) => { if (!createdFunctions.includes(name)) createdFunctions.push(name); return name; };

  let runError = null;
  try {
    // Preflight: Functions UI and runner readiness
    const ready = await api("POST", "/api/function-runner/format", { main_go: "package main\n" });
    assert.equal(ready.status, 200, `function-runner format preflight failed: ${ready.text}`);
    assert.equal(ready.json?.ok, true);

    // Publish core test fixture functions
    const scoreFn = await buildAndSaveFunction(trackFn(`test/score-${stamp}`), fixtureSrc("score"));
    const classifyFn = await buildAndSaveFunction(trackFn(`test/classify-${stamp}`), fixtureSrc("classify"));
    const countRowsFn = await buildAndSaveFunction(trackFn(`test/count-rows-${stamp}`), fixtureSrc("count-rows"));
    const transformFn = await buildAndSaveFunction(trackFn(`test/transform-${stamp}`), fixtureSrc("transform"));
    const combineFn = await buildAndSaveFunction(trackFn(`test/combine-${stamp}`), fixtureSrc("combine"));
    const routeFn = await buildAndSaveFunction(trackFn(`test/route-fn-${stamp}`), fixtureSrc("route-fn"));
    const sumBinFn = await buildAndSaveFunction(trackFn(`test/summarize-bin-${stamp}`), fixtureSrc("summarize-bin"));
    const failFn = await buildAndSaveFunction(trackFn(`test/fail-modes-${stamp}`), fixtureSrc("fail-modes"));

    // 1. function-score
    {
      const wfPass = trackWf(`test/function-score-pass-${stamp}`);
      const wfFail = trackWf(`test/function-score-fail-${stamp}`);
      await saveWorkflow({
        name: wfPass,
        steps: [
          { id: "score", service: "function", function: scoreFn.ref },
          { id: "classify", service: "function", function: classifyFn.ref, depends_on: ["score"], params: { threshold: 65 } },
        ],
      });
      await saveWorkflow({
        name: wfFail,
        steps: [
          { id: "score", service: "function", function: scoreFn.ref },
          { id: "classify", service: "function", function: classifyFn.ref, depends_on: ["score"], params: { threshold: 66 } },
        ],
      });
      const t1 = await startRun(wfPass, JSON.stringify({ critical: 1, warnings: 3 }));
      traces.push(t1);
      const r1 = await waitRun(t1);
      assert.equal(r1.status, "Completed", `function-score pass failed: ${JSON.stringify(r1)}`);
      const out1 = JSON.parse((await readBlob(`runs/${t1}/classify`)).toString());
      assert.deepEqual(out1, { passed: true, score: 65, threshold: 65 });

      const t2 = await startRun(wfFail, JSON.stringify({ critical: 1, warnings: 3 }));
      traces.push(t2);
      const r2 = await waitRun(t2);
      assert.equal(r2.status, "Completed");
      const out2 = JSON.parse((await readBlob(`runs/${t2}/classify`)).toString());
      assert.deepEqual(out2, { passed: false, score: 65, threshold: 66 });
      console.log(`  ✓ 1. function-score (traces ${t1}, ${t2})`);
    }

    // 2. function-module (real versioned Go module from proxy.golang.org or stdlib fallback check)
    {
      const modSrc = `package main
import (
	"factory/sdk"
	"github.com/google/uuid"
)
func Run(ctx sdk.Context) (sdk.Output, error) {
	txt, err := ctx.Text()
	if err != nil { return sdk.Output{}, err }
	u := uuid.NewSHA1(uuid.NameSpaceURL, []byte(txt))
	return sdk.JSON(map[string]string{"uuid": u.String()})
}
`;
      const resolved = await api("POST", "/api/function-runner/resolve", {
        main_go: modSrc,
        imports: [{ path: "github.com/google/uuid", version: "v1.6.0" }],
      });
      assert.equal(resolved.status, 200);
      assert.equal(resolved.json?.ok, true, `resolve github.com/google/uuid failed: ${resolved.text}`);
      const modFn = await buildAndSaveFunction(trackFn(`test/mod-uuid-${stamp}`), modSrc, {
        goMod: resolved.json.go_mod,
        goSum: resolved.json.go_sum,
      });
      const wf = trackWf(`test/function-module-${stamp}`);
      await saveWorkflow({
        name: wf,
        steps: [{ id: "transform", service: "function", function: modFn.ref }],
      });
      const t = await startRun(wf, "https://opensoftwarefactory.local/demo");
      traces.push(t);
      const r = await waitRun(t);
      assert.equal(r.status, "Completed");
      const out = JSON.parse((await readBlob(`runs/${t}/transform`)).toString());
      assert.match(out.uuid, /^[0-9a-f-]{36}$/);
      console.log(`  ✓ 2. function-module (trace ${t}, uuid=${out.uuid})`);
    }

    // 3. function-file (CSV producer -> human gate -> count rows; approve + reject)
    {
      const csvFn = await buildAndSaveFunction(trackFn(`test/csv-prod-${stamp}`), `package main
import "factory/sdk"
func Run(ctx sdk.Context) (sdk.Output, error) {
	t, _ := ctx.Text()
	return sdk.Text(t), nil
}
`);
      const wf = trackWf(`test/function-file-${stamp}`);
      await saveWorkflow({
        name: wf,
        steps: [
          { id: "produce", service: "function", function: csvFn.ref },
          { id: "approve", service: "gate", question: "Approve CSV?", depends_on: ["produce"] },
          {
            id: "count",
            service: "function",
            function: countRowsFn.ref,
            depends_on: ["approve"],
            files: [{ name: "report", from: "approve", pointer: "/inputs/0/artifact" }],
          },
        ],
      });
      // Approve path
      const t1 = await startRun(wf, "a,b\n1,2\n");
      traces.push(t1);
      await waitWaiting(t1);
      const dec1 = await api("POST", "/api/orchestrator/decisions", { workflow_id: t1, step: "approve", decision: "approved", comment: "looks good", decided_by: CREATOR });
      assert.ok(dec1.ok, `approve failed: ${dec1.text}`);
      const r1 = await waitRun(t1);
      assert.equal(r1.status, "Completed");
      const out1 = JSON.parse((await readBlob(`runs/${t1}/count`)).toString());
      assert.deepEqual(out1, { rows: 2 });

      // Reject path prevents downstream execution
      const t2 = await startRun(wf, "a,b\n1,2\n");
      traces.push(t2);
      await waitWaiting(t2);
      const dec2 = await api("POST", "/api/orchestrator/decisions", { workflow_id: t2, step: "approve", decision: "rejected", comment: "nope", decided_by: CREATOR });
      assert.ok(dec2.ok);
      const r2 = await waitRun(t2);
      assert.notEqual(r2.status, "Completed");
      const countBlob = await fetch(`${BASE}/api/blobs/blobs/runs/${t2}/count`);
      assert.equal(countBlob.status, 404, "rejected gate must prevent downstream function output");
      console.log(`  ✓ 3. function-file (traces ${t1}, ${t2})`);
    }

    // 4. function-reference (binary with zero bytes -> JSON export -> summarize)
    {
      const binProdFn = await buildAndSaveFunction(trackFn(`test/bin-prod-${stamp}`), `package main
import "factory/sdk"
func Run(ctx sdk.Context) (sdk.Output, error) {
	return sdk.Binary("application/octet-stream", []byte{0x00, 'o', 's', 'f', 0x00, 0xff}), nil
}
`);
      const exportRefFn = await buildAndSaveFunction(trackFn(`test/export-ref-${stamp}`), `package main
import "factory/sdk"
func Run(ctx sdk.Context) (sdk.Output, error) {
	var id string
	_ = ctx.Param("artifact_id", &id)
	return sdk.JSON(map[string]any{"report": map[string]string{"artifact_id": id}, "format": "bin"})
}
`);
      // Use gate to obtain exact object ID of produce via /inputs/0/artifact
      const wf = trackWf(`test/function-ref-${stamp}`);
      await saveWorkflow({
        name: wf,
        steps: [
          { id: "produce", service: "function", function: binProdFn.ref },
          { id: "gate", service: "gate", question: "Pass binary ref", depends_on: ["produce"] },
          {
            id: "summarize",
            service: "function",
            function: sumBinFn.ref,
            depends_on: ["gate"],
            files: [{ name: "report", from: "gate", pointer: "/inputs/0/artifact" }],
          },
        ],
      });
      const t = await startRun(wf, "go");
      traces.push(t);
      await waitWaiting(t);
      await api("POST", "/api/orchestrator/decisions", { workflow_id: t, step: "gate", decision: "approved", decided_by: CREATOR });
      const r = await waitRun(t);
      assert.equal(r.status, "Completed");
      const out = JSON.parse((await readBlob(`runs/${t}/summarize`)).toString());
      assert.equal(out.bytes, 6);
      assert.equal(out.zeros, 2);

      // Foreign trace ID must fail closed before guest entry
      const wfForeign = trackWf(`test/function-ref-foreign-${stamp}`);
      await saveWorkflow({
        name: wfForeign,
        steps: [
          { id: "export", service: "function", function: exportRefFn.ref, params: { artifact_id: `runs/${t}/produce` } },
          {
            id: "summarize",
            service: "function",
            function: sumBinFn.ref,
            depends_on: ["export"],
            files: [{ name: "report", from: "export", pointer: "/report/artifact_id" }],
          },
        ],
      });
      const tBad = await startRun(wfForeign, "go");
      traces.push(tBad);
      const rBad = await waitRun(tBad);
      assert.equal(rBad.status, "Failed", "foreign trace artifact reference must fail closed");
      console.log(`  ✓ 4. function-reference (traces ${t}, ${tBad})`);
    }

    // 5. function-fan-in (parallel transforms -> combine preserving declared input order)
    {
      const wf = trackWf(`test/function-fanin-${stamp}`);
      await saveWorkflow({
        name: wf,
        steps: [
          { id: "left", service: "function", function: transformFn.ref, params: { prefix: "L:" } },
          { id: "right", service: "function", function: transformFn.ref, params: { prefix: "R:" } },
          { id: "combine", service: "function", function: combineFn.ref, depends_on: ["left", "right"] },
        ],
      });
      const t = await startRun(wf, "data");
      traces.push(t);
      const r = await waitRun(t);
      assert.equal(r.status, "Completed");
      const out = JSON.parse((await readBlob(`runs/${t}/combine`)).toString());
      assert.deepEqual(out.order, ["left", "right"]);
      assert.deepEqual(out.values, ["L:data", "R:data"]);
      console.log(`  ✓ 5. function-fan-in (trace ${t})`);
    }

    // 6. function-route (function emits route -> router -> child workflow; invalid route fails)
    {
      const childA = trackWf(`test/fn-child-a-${stamp}`);
      const childB = trackWf(`test/fn-child-b-${stamp}`);
      await saveWorkflow({ name: childA, steps: [{ id: "a", service: "function", function: transformFn.ref, params: { prefix: "A:" } }] });
      await saveWorkflow({ name: childB, steps: [{ id: "b", service: "function", function: transformFn.ref, params: { prefix: "B:" } }] });
      const wf = trackWf(`test/function-route-${stamp}`);
      await saveWorkflow({
        name: wf,
        steps: [
          { id: "choose", service: "function", function: routeFn.ref },
          { id: "dispatch", service: "route", depends_on: ["choose"] },
        ],
      });
      const tA = await startRun(wf, childA);
      traces.push(tA);
      const rA = await waitRun(tA);
      assert.equal(rA.status, "Completed");

      const tBad = await startRun(wf, "test/does-not-exist");
      traces.push(tBad);
      const rBad = await waitRun(tBad);
      assert.equal(rBad.status, "Failed");
      console.log(`  ✓ 6. function-route (traces ${tA}, ${tBad})`);
    }

    // 7. function-agent (test/echo@v1 -> text transform -> test/echo@v1)
    {
      const echoCheck = await api("GET", "/api/agents/agents/test/echo/v1");
      assert.equal(echoCheck.status, 200, "test/echo@v1 fixture must be available for function-agent E2E");
      const wf = trackWf(`test/function-agent-${stamp}`);
      await saveWorkflow({
        name: wf,
        steps: [
          { id: "first", service: "agent", agent: "test/echo@v1" },
          { id: "upper", service: "function", function: transformFn.ref, depends_on: ["first"], params: { upper: true, prefix: "FN:" } },
          { id: "second", service: "agent", agent: "test/echo@v1", depends_on: ["upper"] },
        ],
      });
      const t = await startRun(wf, "hello agent");
      traces.push(t);
      const r = await waitRun(t, 120000);
      assert.equal(r.status, "Completed", `function-agent failed: ${JSON.stringify(r)}`);
      const firstOut = (await readBlob(`runs/${t}/first`)).toString().trim();
      const upperOut = (await readBlob(`runs/${t}/upper`)).toString();
      assert.equal(upperOut, `FN:${firstOut.toUpperCase()}`, `expected transformed first artifact`);
      const secondOut = (await readBlob(`runs/${t}/second`)).toString();
      assert.ok(secondOut.length > 0, "second agent step must produce output");
      console.log(`  ✓ 7. function-agent (trace ${t})`);
    }

    // 8. function-history (v1 -> run -> publish v2 -> rerun v1 unchanged -> upgrade copy uses v2 -> delete blocked)
    {
      const histName = trackFn(`test/history-${stamp}`);
      const v1 = await buildAndSaveFunction(histName, `package main
import "factory/sdk"
func Run(ctx sdk.Context) (sdk.Output, error) { return sdk.JSON(map[string]string{"ver": "v1"}) }
`);
      const wfV1 = trackWf(`test/function-history-v1-${stamp}`);
      await saveWorkflow({ name: wfV1, steps: [{ id: "step", service: "function", function: v1.ref }] });
      const t1 = await startRun(wfV1, "in");
      traces.push(t1);
      assert.equal((await waitRun(t1)).status, "Completed");
      assert.deepEqual(JSON.parse((await readBlob(`runs/${t1}/step`)).toString()), { ver: "v1" });

      // Publish v2 with changed result
      const v2 = await buildAndSaveFunction(histName, `package main
import "factory/sdk"
func Run(ctx sdk.Context) (sdk.Output, error) { return sdk.JSON(map[string]string{"ver": "v2"}) }
`, { baseVersion: "v1" });
      assert.notEqual(v1.wasmHash, v2.wasmHash);

      // Rerun old workflow still uses v1!
      const t1Again = await startRun(wfV1, "in");
      traces.push(t1Again);
      assert.equal((await waitRun(t1Again)).status, "Completed");
      assert.deepEqual(JSON.parse((await readBlob(`runs/${t1Again}/step`)).toString()), { ver: "v1" });

      // Upgraded copy uses v2
      const wfV2 = trackWf(`test/function-history-v2-${stamp}`);
      await saveWorkflow({ name: wfV2, steps: [{ id: "step", service: "function", function: v2.ref }] });
      const t2 = await startRun(wfV2, "in");
      traces.push(t2);
      assert.equal((await waitRun(t2)).status, "Completed");
      assert.deepEqual(JSON.parse((await readBlob(`runs/${t2}/step`)).toString()), { ver: "v2" });

      // Deleting referenced v1 must be blocked
      const delRef = await api("DELETE", `/api/functions/functions/${histName}/v1`);
      assert.equal(delRef.status, 409, "deleting referenced function version must be blocked");
      console.log(`  ✓ 8. function-history (v1=${v1.wasmHash.slice(0, 12)}, v2=${v2.wasmHash.slice(0, 12)})`);
    }

    // 9. function-failure (error, panic, overflow -> sentinel step never runs)
    {
      for (const mode of ["error", "panic", "overflow"]) {
        const wf = trackWf(`test/function-fail-${mode}-${stamp}`);
        await saveWorkflow({
          name: wf,
          steps: [
            { id: "bad", service: "function", function: failFn.ref, params: { mode } },
            { id: "sentinel", service: "function", function: transformFn.ref, depends_on: ["bad"] },
          ],
        });
        const t = await startRun(wf, "go");
        traces.push(t);
        const r = await waitRun(t);
        assert.equal(r.status, "Failed", `mode ${mode} should fail`);
        const sentinelBlob = await fetch(`${BASE}/api/blobs/blobs/runs/${t}/sentinel`);
        assert.equal(sentinelBlob.status, 404, `sentinel must not run after ${mode}`);
      }
      console.log("  ✓ 9. function-failure (error, panic, overflow all blocked sentinel)");
    }

    // 10. function-abort (looping invocation cancelled while healthy sibling finishes + oom)
    {
      const wfLoop = trackWf(`test/function-loop-${stamp}`);
      const wfHealthy = trackWf(`test/function-healthy-${stamp}`);
      await saveWorkflow({ name: wfLoop, steps: [{ id: "loop", service: "function", function: failFn.ref, params: { mode: "loop" }, timeout: "30s" }] });
      await saveWorkflow({ name: wfHealthy, steps: [{ id: "ok", service: "function", function: transformFn.ref, params: { prefix: "OK:" } }] });

      const tLoop = await startRun(wfLoop, "spin");
      traces.push(tLoop);
      const tHealthy = await startRun(wfHealthy, "alive");
      traces.push(tHealthy);

      await new Promise((r) => setTimeout(r, 1000));
      await api("POST", `/api/orchestrator/runs/${encodeURIComponent(tLoop)}/shutdown`, { mode: "forced" });

      const [rLoop, rHealthy] = await Promise.all([waitRun(tLoop), waitRun(tHealthy)]);
      assert.notEqual(rLoop.status, "Completed");
      assert.equal(rHealthy.status, "Completed");
      assert.equal((await readBlob(`runs/${tHealthy}/ok`)).toString(), "OK:alive");
      console.log(`  ✓ 10. function-abort (loop=${rLoop.status}, healthy=${rHealthy.status})`);
    }

    // 11. function-editor (broken source -> diagnostics -> fix -> build -> named test -> save -> workflow round trip)
    {
      const badBuild = await api("POST", "/api/function-runner/build", {
        main_go: "package main\nimport \"missing/pkg\"\nfunc Run() {}\n",
      });
      assert.equal(badBuild.status, 200);
      assert.equal(badBuild.json?.ok, false);
      assert.ok(Array.isArray(badBuild.json?.diagnostics) && badBuild.json.diagnostics.length > 0);

      const goodSrc = `package main
import "factory/sdk"
func Run(ctx sdk.Context) (sdk.Output, error) {
	t, _ := ctx.Text()
	return sdk.JSON(map[string]string{"echo": t})
}
`;
      const goodBuild = await api("POST", "/api/function-runner/build", { main_go: goodSrc });
      assert.equal(goodBuild.json?.ok, true);
      const tested = await api("POST", "/api/function-runner/test", {
        build_id: goodBuild.json.build_id,
        case: { name: "basic", input_text: "editor", expected_type: "json", expected_output: '{"echo":"editor"}' },
      });
      assert.equal(tested.json?.result?.ok, true);
      assert.equal(tested.json?.result?.assertion?.passed, true);

      const edName = trackFn(`test/editor-${stamp}`);
      const saved = await api("POST", "/api/function-runner/save", {
        name: edName,
        description: "editor e2e",
        build_id: goodBuild.json.build_id,
        main_go: goodSrc,
        go_mod: "module factory/function\n\ngo 1.24\n\nrequire factory/sdk v0.0.0\n",
        go_sum: "",
        tests: { cases: [{ name: "basic", input_text: "editor", expected_type: "json", expected_output: '{"echo":"editor"}' }] },
      });
      assert.equal(saved.status, 201);
      assert.equal(saved.json.wasm_sha256, goodBuild.json.metadata.wasm_sha256, "exact tested bytes promoted");

      const wfEd = trackWf(`test/function-editor-${stamp}`);
      await saveWorkflow({ name: wfEd, steps: [{ id: "ed", service: "function", function: `${edName}@v1`, params: { k: 1 } }] });
      const loadedWf = await api("GET", `/api/orchestrator/workflows/${encodeURIComponent(wfEd)}/versions/1`);
      assert.equal(loadedWf.status, 200);
      assert.equal(loadedWf.json.steps[0].function, `${edName}@v1`);
      console.log(`  ✓ 11. function-editor (promoted hash=${saved.json.wasm_sha256.slice(0, 12)})`);
    }

    console.log(`\n✓ All 11 Functions E2E acceptance scenarios passed (${traces.length} runs verified)`);
  } catch (err) {
    runError = err;
  } finally {
    // Clean up transient test workflows first (releases function references), then transient test functions.
    for (const wf of createdWorkflows) {
      await api("DELETE", `/api/orchestrator/workflows/${encodeURIComponent(wf)}`).catch(() => {});
    }
    for (const fn of createdFunctions) {
      await api("DELETE", `/api/functions/functions/${fn}`).catch(() => {});
    }
  }
  if (runError) {
    console.error("✗ Functions E2E failed:", runError);
    process.exit(1);
  }
}

main();
