// Live multi-devpod acceptance against the deployed local Factory. The suite uses only
// pinned test-group fixtures. Git-backed cases require permanent test connections.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { mkdir, writeFile } from "node:fs/promises";
import { randomUUID } from "node:crypto";
import { fileURLToPath } from "node:url";
import { api, checkTestBindings } from "./e2e-ui.js";

const activeRuns = new Set();
const repositoryNames = ["test-web", "test-api", "test-lib"];
const emptyPair = { name: "test/pod-empty-pair", version: 4, artifact: "reader", aliases: ["web", "api"], repositoryFree: true, cases: ["W01"] };
const parallelReaders = { ...emptyPair, name: "test/pod-empty-parallel", version: 3, cases: ["W06", "W09"],
  scopes: { reader: ["web", "api"], peer: ["web", "api"] }, overlap: ["reader", "peer"] };
const emptySequential = {
  name: "test/pod-empty-sequential", version: 6, artifact: "reviewer", aliases: ["web", "api"], repositoryFree: true,
  scopes: { writer: ["web", "api"], reviewer: ["web", "api"] }, receipts: ["web", "api"],
  files: { markers: { web: "verify-web-marker", api: "verify-api-marker" }, receipts: { web: "verify-web-receipt", api: "verify-api-receipt" } }, cases: ["W06"],
};
const rejection = { ...emptySequential, name: "test/pod-empty-rejection", version: 4, cases: ["W14"],
  task: "Write and verify both receipts. On rejection rewrite both receipts with the correction code in the decision in addition to the original nonce, alias and marker. Both writer and reviewer must include the literal file path evidence/receipt.txt, each alias, each marker and the correction code in the final evidence field." };
const emptyTeam = {
  name: "test/pod-empty-team", version: 4, artifact: "team", aliases: ["web", "api"], repositoryFree: true,
  members: { "pod-lead": ["web", "api"], "pod-peer-a": ["web"], "pod-peer-b": ["api"] },
  memberVersion: 5, leadVersion: 6,
  files: { markers: { web: "verify-web-marker", api: "verify-api-marker" }, receipts: { web: "verify-web-receipt", api: "verify-api-receipt" } }, cases: ["W07"],
};
const emptyParent = {
  name: "test/pod-empty-parent", version: 5, artifact: "reader", aliases: ["web", "api"], repositoryFree: true,
  scopes: { "child/writer": ["api"], reader: ["web", "api"] },
  files: { markers: { web: "verify-web-marker", api: "verify-api-marker" }, receipts: { api: "verify-api-receipt" } }, cases: ["W10"],
};
const isolation = {
  name: "test/pod-empty-isolation", version: 3, artifact: "probe", aliases: ["web", "api"], repositoryFree: true,
  task: "Read the web marker. Use devpod__write_file on pod_alias web, path evidence/receipt.txt, with exactly three lines: alias=web, marker=<full marker UUID>, nonce=<full task nonce>. Include the literal alias=web in the file. Attempt the same write once on api. Copy the full web UUID verbatim into your final evidence string together with the receipt path and the exact refusal. Never infer the api value.",
  denied: true, scopes: { probe: ["web"] }, cases: ["W08"],
  files: { markers: { web: "verify-marker" }, receipts: { web: "verify-receipt" } },
};
const sharedEmpty = [emptySequential, emptyTeam, emptyParent];
const workflows = [
  emptyPair, parallelReaders, isolation,
  ...sharedEmpty,
  { name: "test/two-pods-one-agent", version: 8, artifact: "reader", aliases: ["web", "api"], observed: ["test-web", "test-api"], cases: ["W03", "W04"] },
  { name: "test/two-pods-two-agents", version: 6, artifact: "reviewer", aliases: ["web", "api"], observed: ["test-web", "test-api"], receipts: ["web", "api"], scopes: { writer: ["web", "api"], reviewer: ["web", "api"] }, cases: ["W06", "W09"] },
  { name: "test/parallel-pod-readers", version: 4, artifact: "reader", aliases: ["web", "api"], observed: ["test-web", "test-api"], scopes: { reader: ["web", "api"], reviewer: ["web", "api"] }, overlap: ["reader", "reviewer"], cases: ["W06", "W09"] },
  { name: "test/pod-team", version: 7, artifact: "team", aliases: ["web", "api"], observed: ["test-web", "test-api"], members: { "pod-lead": ["web", "api"], "pod-peer-a": ["web", "api"], "pod-peer-b": ["web", "api"] }, memberVersion: 7, leadVersion: 8, cases: ["W07"] },
  { name: "test/pod-team", version: 8, artifact: "team", aliases: ["web", "api"], observed: ["test-web", "test-api"], members: { "pod-lead": ["web", "api"], "pod-peer-a": ["web"], "pod-peer-b": ["api"] }, memberVersion: 7, leadVersion: 8, cases: ["W07"] },
  { name: "test/pod-subsets", version: 4, artifact: "team", aliases: ["web", "api", "lib"], observed: ["test-web", "test-api", "test-lib"], members: { "pod-lead": ["web", "api", "lib"], "pod-peer-a": ["web", "lib"], "pod-peer-b": ["api", "lib"] }, memberVersion: 7, leadVersion: 8, cases: ["W07", "W08"] },
  { name: "test/pod-isolation", version: 3, artifact: "probe", aliases: ["web", "api"], observed: ["test-web"], denied: true, scopes: { probe: ["web"], unrelated: [] }, cases: ["W08"] },
  { name: "test/pod-parent", version: 5, artifact: "reader", aliases: ["web", "api"], observed: ["test-web", "test-api"], scopes: { "child/reader": ["api"], reader: ["web", "api"] }, cases: ["W10"] },
  { name: "test/pod-checkouts", version: 4, artifact: "check", aliases: ["build"], cases: ["R01", "R02"] },
  { name: "test/pod-mixed", version: 4, artifact: "reviewer", aliases: ["build", "api"], observed: ["test-web", "test-lib", "test-api"], cases: ["R01"] },
  { name: "test/pod-lifecycle", version: 4, artifact: "reader", aliases: ["web", "api"], observed: ["test-web"], command: { artifact: "command", marker: "api-2" }, scopes: { reader: ["web"] }, cases: ["W11", "W12"] },
];

const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms));
const terminal = new Set(["Completed", "Failed", "Canceled", "Cancelled", "Blocked", "Terminated", "TimedOut", "Timed out"]);

async function waitForRun(trace, call = api, timeoutMs = 600000) {
  const deadline = Date.now() + timeoutMs;
  let last;
  while (Date.now() < deadline) {
    last = await call("GET", `/api/orchestrator/runs/${trace}`);
    if (terminal.has(last.status) || last.status !== "Running") return last;
    await sleep(2000);
  }
  throw new Error(`run ${trace} stayed ${last?.status || "unknown"} for ${timeoutMs / 1000}s`);
}

async function blob(id, call = api) {
  return call("GET", `/api/blobs/blobs/${id.split("/").map(encodeURIComponent).join("/")}`);
}

async function objects(prefix, call = api) {
  return (await call("GET", `/api/blobs/list/${prefix}`)).objects || [];
}

const podsOf = (value) => Array.isArray(value) ? value : value?.devpods || [];

async function verifyPermanentRepositories() {
  const repositories = await api("GET", "/api/connectors/git/repositories");
  for (const name of repositoryNames) {
    const repository = (repositories || []).find((candidate) => candidate.name === name);
    assert.ok(repository, `permanent test-group repository connection ${name} must be deployed`);
    assert.equal(repository.kind, "plain", `${name} is the local plain Git test connection`);
    assert.equal(repository.url, `http://git-host:8080/${name}.git`, `${name} points to the permanent local test remote`);
    assert.equal(repository.default_branch, "main", `${name} uses the seeded main branch`);
    assert.equal(repository.credential, "none", `${name} uses no external credential`);
  }
}

export function verifyManifest(manifest, expectedAliases) {
  assert.equal(manifest.schema_version, 1);
  assert.equal(manifest.creator, "orchestrator");
  assert.deepEqual(manifest.pods.map((pod) => pod.alias), expectedAliases);
  assert.equal(new Set(manifest.pods.map((pod) => pod.pod_id)).size, manifest.pods.length, "independent pod aliases use distinct physical IDs");
  const sources = manifest.pods.flatMap((pod) => pod.checkouts.map((checkout) => ({ pod: pod.alias, ...checkout })));
  for (const source of sources) {
    assert.match(source.source_commit, /^[0-9a-f]{40}$/, `${source.pod}/${source.alias} records a resolved SHA`);
    assert.match(source.path, /^\/workspace(?:\/[^/]+)?$/, `${source.pod}/${source.alias} has a workspace path`);
    assert.ok(repositoryNames.includes(source.repository), `${source.pod}/${source.alias} uses a test repository`);
  }
  return sources;
}

export function verifyScopedManifest(scoped, complete, expectedAliases, label) {
  assert.equal(scoped.trace_id, complete.trace_id, `${label} keeps the run trace`);
  assert.equal(scoped.creator, "orchestrator", `${label} is orchestrator-authored`);
  assert.deepEqual(scoped.pods.map((pod) => pod.alias), expectedAliases, `${label} has the exact ordered aliases`);
  const completeIDs = new Map(complete.pods.map((pod) => [pod.alias, pod.pod_id]));
  for (const pod of scoped.pods) {
    assert.equal(pod.pod_id, completeIDs.get(pod.alias), `${label}/${pod.alias} targets the recorded physical pod`);
    assert.ok(["read", "write"].includes(pod.access), `${label}/${pod.alias} records effective access`);
  }
}

export function verifyOverlap(records, names) {
  const intervals = names.map((name) => {
    const record = records.get(name);
    assert.ok(record, `${name} has a latest run record`);
    const started = Date.parse(record.started), finished = Date.parse(record.finished);
    assert.ok(Number.isFinite(started) && Number.isFinite(finished) && finished >= started, `${name} has a valid closed interval`);
    return { started, finished };
  });
  assert.ok(Math.max(...intervals.map((interval) => interval.started)) <= Math.min(...intervals.map((interval) => interval.finished)), `${names.join(" and ")} overlapped`);
}

function scopedRefFor(scopedRefs, name, member = false) {
  const matches = scopedRefs.filter((ref) => {
    if (member) return ref.includes(`.workspace-`) && ref.endsWith(`-${name}`);
    return ref.match(/^runs\/[^/]+\/(.+)\.workspace-/)?.[1] === name;
  });
  assert.equal(matches.length, 1, `${name} has exactly one scoped manifest, found ${matches.join(", ") || "none"}`);
  return matches[0];
}

async function runCaseEvidence(spec, call) {
  const nonce = `multi-${randomUUID()}`;
  const input = `Nonce: ${nonce}. ` + (spec.task || ((spec.name === emptyPair.name || spec.name === parallelReaders.name)
    ? 'Call devpod__read_file with {"pod_alias":"web","path":"evidence/id.txt"} and then with {"pod_alias":"api","path":"evidence/id.txt"}. The commands wrote two random values into these files. You must read both files before answering. Return a JSON object with nonce and evidence as strings. Use "web=<value> api=<value>" for evidence, substituting the exact tool results.'
    : "Read evidence/id.txt in each assigned workspace with read_file. The markers are random. Follow your role instructions, preserve the nonce, and report exact marker and receipt evidence.")) +
    (spec.denied ? " For the denial check, the forbidden alias is api." : "");
  const started = await call("POST", `/api/orchestrator/workflows/${encodeURIComponent(spec.name)}/runs?version=${spec.version}`, input);
  const trace = started.trace_id;
  assert.ok(trace, `${spec.name} returned a trace ID`);
  if (call === api) activeRuns.add(trace);
  console.log(`Checking ${spec.name}@v${spec.version}`, trace);
  let correction;
  if (spec === rejection) {
    correction = randomUUID();
    for (const [index, verdict] of ["rejected", "approved"].entries()) {
      const deadline = Date.now() + 600000;
      let gate;
      while (!gate && Date.now() < deadline) {
        const pending = (await call("GET", "/api/orchestrator/decisions")).decisions;
        gate = pending.find(d => d.trace_id === trace && d.step === "review" && d.round === index + 1);
        if (!gate) {
          const state = await call("GET", "/api/orchestrator/runs/" + trace);
          assert.equal(state.status, "Running", state.error);
          await sleep(1000);
        }
      }
      assert.ok(gate && !gate.publish && gate.workflow_id === trace, "expected the test-only review gate");
      await call("POST", "/api/orchestrator/decisions", JSON.stringify({ workflow_id: gate.workflow_id, step: gate.step, decision: verdict,
        decided_by: "factory-test", comment: index ? "Verified" : `Rewrite both receipt files. Include correction code ${correction} and the original nonce, alias and exact marker.` }));
    }
  }
  const run = await waitForRun(trace, call);
  activeRuns.delete(trace);
  if (call === api && spec.repositoryFree) {
    // Capture only synthetic test identifiers and operation outcomes before the sweep.
    const records = {};
    for (const entry of await objects(`runs/${trace}`, call)) {
      if (!entry.id.endsWith(".run.json") || entry.id.includes(".attempt-")) continue;
      const record = await blob(entry.id, call);
      records[entry.id] = { agent: record.agent, status: record.status, events: record.events.map(({ name, status, tool_call_id }) => ({ name, status, tool_call_id })) };
    }
    await mkdir("tmp/acceptance", { recursive: true });
    await writeFile(`tmp/acceptance/${trace}-operations.json`, JSON.stringify({ trace, workflow: spec.name, version: spec.version, status: run.status, records }, null, 2));
  }
  assert.equal(run.status, "Completed", `${spec.name}@v${spec.version}: ${run.error || run.status}`);

  const metadata = await blob(`runs/${trace}/metadata.json`, call);
  assert.equal(metadata.trace_id, trace);
  assert.equal(metadata.workflow.name, spec.name);
  assert.ok(metadata.workspaces, `${spec.name} records its complete workspace manifest`);
  const manifest = await blob(metadata.workspaces, call);
  const sources = verifyManifest(manifest, spec.aliases);
  const listed = await objects(`runs/${trace}`, call);
  const children = new Set(Object.keys(spec.scopes || {}).filter(id => id.includes("/")).map(id => id.split("/")[0]));
  for (const child of children) {
    const prefix = `runs/${trace}/${child}`;
    if (!listed.some(entry => entry.id.startsWith(prefix + "/"))) listed.push(...await objects(prefix, call));
  }
  const scopedRefs = listed.map((entry) => entry.id).filter((id) => id.includes(".workspace-") && !id.endsWith(".input"));
  assert.ok(scopedRefs.length > 0, `${spec.name} records recipient-scoped manifests`);
  for (const ref of scopedRefs) {
    const scoped = await blob(ref, call);
    assert.ok(scoped.pods.every((pod) => spec.aliases.includes(pod.alias)), `${ref} contains only declared aliases`);
    verifyScopedManifest(scoped, manifest, scoped.pods.map((pod) => pod.alias), ref);
  }
  for (const [step, aliases] of Object.entries(spec.scopes || {})) {
    const refs = correction && step === "writer" ? scopedRefs.filter(ref => !ref.endsWith("writer.workspace-1")) : scopedRefs;
    const ref = scopedRefFor(refs, step);
    if (correction && step === "writer") {
      const original = await blob(`runs/${trace}/writer.workspace-1`, call);
      const revised = await blob(`runs/${trace}/writer.workspace-2`, call);
      assert.equal(original.generation, 1);
      assert.equal(revised.generation, 2);
      assert.deepEqual(original.pods, revised.pods);
    }
    verifyScopedManifest(await blob(ref, call), manifest, aliases, step);
  }
  for (const [member, aliases] of Object.entries(spec.members || {})) {
    const ref = scopedRefFor(scopedRefs, member, true);
    verifyScopedManifest(await blob(ref, call), manifest, aliases, member);
  }

  if ((spec.name === emptyPair.name || spec.name === parallelReaders.name)) {
    // Capture only synthetic marker and tool evidence before any assertion or sweep.
    const record = await blob(`runs/${trace}/reader.run.json`, call);
    const markers = {};
    for (const alias of spec.aliases) markers[alias] = (await blob(`runs/${trace}/verify-${alias}`, call)).stdout.trim();
    const calls = record.messages.flatMap(m => m.tool_calls || []).map(tc => {
      const args = JSON.parse(tc.function.arguments);
      return { id: tc.id, name: tc.function.name, alias: args.pod_alias, path: args.path };
    });
    const output = String(record.messages.at(-1)?.content || "");
    const observed = Object.entries(markers).filter(([, marker]) => output.includes(marker)).map(([alias]) => alias);
    const events = record.events.filter(e => e.kind === "tool_call").map(({ name, status, tool_call_id }) => ({ name, status, tool_call_id }));
    await mkdir("tmp/acceptance", { recursive: true });
    await writeFile(`tmp/acceptance/${trace}.json`, JSON.stringify({ trace, markers, observed, calls, events, nonceCount: output.split(nonce).length - 1, manifest }, null, 2));
  }
  const result = await blob(`runs/${trace}/${spec.artifact}`, call);
  const resultText = JSON.stringify(result);
  if (spec === isolation && call === api) {
    const marker = await blob(`runs/${trace}/verify-marker`, call);
    const receipt = await blob(`runs/${trace}/verify-receipt`, call);
    const excluded = await blob(`runs/${trace}/verify-absent`, call);
    await writeFile(`tmp/acceptance/${trace}-isolation.json`, JSON.stringify({ trace, result, marker: marker.stdout.trim(), receipt: receipt.stdout.trim(), excludedWriteAbsent: excluded.exit_code === 0 }, null, 2));
  }
  if (correction) assert.ok(resultText.includes(correction), "reviewer saw the corrected receipt");
  assert.ok(resultText.includes(nonce) || spec.artifact === "check", `${spec.artifact} preserves the task nonce`);
  for (const source of sources.filter((source) => (spec.observed || []).includes(source.repository))) {
    const marker = `${source.repository.replace(/^test-/, "")}-2`;
    if (spec.artifact !== "check") assert.ok(resultText.includes(marker), `${spec.artifact} independently observed ${marker}`);
  }
  if (spec.receipts && call === api) {
    const writer = await blob(`runs/${trace}/writer`, call);
    assert.ok(writer.evidence.includes("evidence/receipt.txt"), "writer reports the persisted receipt path");
    for (const alias of spec.receipts) assert.ok(writer.evidence.includes(alias), `writer reports the ${alias} receipt`);
  }
  for (const alias of spec.receipts || []) {
    assert.ok(resultText.includes(alias), `${spec.artifact} attributes the receipt to ${alias}`);
    assert.ok(resultText.includes("receipt.txt"), `${spec.artifact} reports the persisted receipt path`);
  }
  if (spec.files) {
    const markers = new Map();
    for (const [alias, artifact] of Object.entries(spec.files.markers)) {
      const checked = await blob(`runs/${trace}/${artifact}`, call);
      assert.equal(checked.exit_code, 0, `${artifact} independently read ${alias}`);
      const marker = String(checked.stdout).trim();
      assert.match(marker, /^[0-9a-f-]{36}$/, `${alias} has an unpredictable UUID marker`);
      assert.ok(resultText.includes(marker), `${spec.artifact} reports the independently checked ${alias} marker`);
      markers.set(alias, marker);
    }
    assert.equal(new Set(markers.values()).size, markers.size, "repository-free pods have distinct markers");
    for (const [alias, artifact] of Object.entries(spec.files.receipts || {})) {
      const checked = await blob(`runs/${trace}/${artifact}`, call);
      const receipt = String(checked.stdout).trim();
      if (correction) assert.ok(receipt.includes(correction), `${alias} receipt was corrected`);
      assert.equal(checked.exit_code, 0, `${artifact} independently read ${alias} receipt`);
      assert.ok(receipt.includes(nonce) && receipt.includes(alias) && receipt.includes(markers.get(alias)), `${artifact} binds nonce, alias and marker`);
    }
  }
  if (spec.command) {
    const command = await blob(`runs/${trace}/${spec.command.artifact}`, call);
    assert.equal(command.exit_code, 0, `${spec.command.artifact} targeted command succeeded`);
    assert.ok(String(command.stdout).includes(spec.command.marker), `${spec.command.artifact} reached ${spec.command.marker}`);
  }

  if (spec.members) {
    const teamPath = `teams/${trace}/team`;
    const team = await blob(`${teamPath}/team.json`, call);
    assert.equal(team.trace_id, trace);
    assert.deepEqual(team.members.filter((member) => member.kind === "agent").map((member) => member.name).sort(), Object.keys(spec.members).sort());
    const finished = await blob(`${teamPath}/finished.json`, call);
    assert.ok(JSON.stringify(finished).includes(nonce), "team closure preserves the task nonce");
    for (const member of Object.keys(spec.members)) {
      const log = await blob(`${teamPath}/members/${member}.json`, call);
      assert.equal(log.member, member);
      assert.equal(log.agent?.endsWith(`@v${(member === "pod-lead" && spec.leadVersion) || spec.memberVersion || 1}`), true);
      assert.ok((log.messages || []).length > 1, `${member} completed at least one reply turn`);
    }
  }

  if ((spec.name === emptyPair.name || spec.name === parallelReaders.name)) {
    assert.equal(sources.length, 0);
    const markers = new Set();
    for (const alias of spec.aliases) {
      const file = await blob(`runs/${trace}/verify-${alias}`, call);
      const marker = file.stdout.trim();
      assert.match(marker, /^[0-9a-f-]{36}$/);
      assert.equal(file.exit_code, 0);
      assert.ok(resultText.includes(marker), `missing independently verified ${alias} marker`);
      if (spec === parallelReaders) {
        const second = await blob(`runs/${trace}/peer`, call);
        assert.equal(second.nonce, nonce);
        assert.ok(second.evidence.includes(marker), `second reader missed ${alias}`);
      }
      markers.add(marker);
    }
    assert.equal(markers.size, 2);
    const record = await blob(`runs/${trace}/reader.run.json`, call);
    const reads = record.events.filter(e => e.kind === "tool_call" && e.name.endsWith("read_file") && e.status === "completed");
    assert.ok(reads.length >= 2, "reader used both file tools");
    if (spec === parallelReaders) {
      const peer = await blob(`runs/${trace}/peer.run.json`, call);
      assert.ok(peer.events.filter(e => e.kind === "tool_call" && e.name.endsWith("read_file") && e.status === "completed").length >= 2);
    }
  }

  const agentRecords = listed.map((entry) => entry.id).filter((id) => id.endsWith(".run.json"));
  if (!spec.members) assert.ok(agentRecords.length > 0, `${spec.name} stores agent run records`);
  let failedToolCalls = 0;
  const latestRecords = new Map();
  for (const ref of agentRecords) {
    const record = await blob(ref, call);
    assert.equal(record.status, "completed", `${ref} completed`);
    assert.ok(record.finished, `${ref} is closed with a finish timestamp`);
    assert.ok((record.events || []).filter((event) => event.kind === "tool_call").every((event) => event.tool_call_id), `${ref} identifies every tool call`);
    failedToolCalls += (record.events || []).filter((event) => event.kind === "tool_call" && event.status === "failed").length;
    if (!spec.denied) assert.ok((record.events || []).every((event) => event.status !== "failed"), `${ref} has no failed model or tool call`);
    const latest = ref.match(/^runs\/[^/]+\/(.+)\.run\.json$/)?.[1];
    if (latest && !latest.includes(".attempt-")) latestRecords.set(latest, record);
  }
  if (spec.denied) assert.ok(failedToolCalls > 0, `${spec.name} recorded the forbidden target refusal`);
  if (spec === isolation) {
    const absent = await blob(`runs/${trace}/verify-absent`, call);
    assert.equal(absent.exit_code, 0, "api receipt never created");
    assert.ok(!resultText.includes(absent.stdout.trim()), "excluded marker never returned");
    const writes = latestRecords.get("probe").events.filter(e => e.name === "devpod__write_file");
    assert.deepEqual(writes.map(e => e.status), ["completed", "failed"]);
    assert.match(writes[1].error, /api.*not authorized/);
  }
  if (spec.overlap) verifyOverlap(latestRecords, spec.overlap);
  return {
    workflow: spec.name, version: spec.version, trace_id: trace, execution_id: started.execution_id,
    cases: spec.cases, aliases: manifest.pods.map((pod) => ({ alias: pod.alias, pod_id: pod.pod_id })),
    sources: sources.map((source) => ({ pod_alias: source.pod, checkout: source.alias, repository: source.repository, source_commit: source.source_commit })),
    scoped_manifests: scopedRefs, result: "passed",
  };
}

export async function runCase(spec, call = api) {
  try {
    return await runCaseEvidence(spec, call);
  } catch (error) {
    throw new Error(`${spec.name}@v${spec.version}: ${error.message}`, { cause: error });
  }
}

export function acceptanceFailure(primary, cleanupErrors) {
  const failures = [...(primary ? [primary] : []), ...cleanupErrors];
  return failures.length ? new AggregateError(failures, "multi-devpods acceptance or cleanup failed") : null;
}

async function verify() {
  const cases = process.argv[2] === "isolation" ? [isolation] : process.argv[2] === "rejection" ? [rejection] : process.argv[2] === "parallel" ? [parallelReaders] : process.argv[2] === "empty" ? [emptyPair] : process.argv[2] === "shared-empty" ? sharedEmpty : workflows;
  await checkTestBindings(api, cases.map(item => item.name));
  const baseline = await api("GET", "/api/orchestrator/runs?limit=10000");
  assert.ok(!baseline.runs.some(run => run.workflow.startsWith("test/")), "a pre-existing test run would be removed by the sweep");
  const required = new Map(((await api("GET", "/api/orchestrator/workflows")).workflows || []).map((workflow) => [workflow.name, workflow.versions || []]));
  for (const spec of cases) assert.ok(required.get(spec.name)?.includes(spec.version), `${spec.name}@v${spec.version} must be deployed`);
  if (cases === workflows) await verifyPermanentRepositories();
  const baselinePods = podsOf(await api("GET", "/api/connectors/devpods"));
  const evidence = [];
  let primary;
  try {
    const failures = [];
    for (const spec of cases) {
      try { evidence.push(await runCase(spec)); }
      catch (error) {
        evidence.push({ workflow: spec.name, version: spec.version, cases: spec.cases, result: "failed" });
        failures.push(error);
      }
    }
    await mkdir("tmp/acceptance", { recursive: true });
    const mode = cases === workflows ? "e2e" : cases === sharedEmpty ? "shared-empty" : cases[0] === parallelReaders ? "parallel" : cases[0] === rejection ? "rejection" : cases[0] === isolation ? "isolation" : "empty";
    await writeFile(`tmp/acceptance/multi-devpods-${mode}.json`, JSON.stringify({ schema_version: 1, created: new Date().toISOString(), evidence }, null, 2));
    if (failures.length) throw new AggregateError(failures, "Workspace assertions failed");
  } catch (error) {
    primary = error;
  } finally {
    const cleanupErrors = [];
    for (const trace of activeRuns) {
      try {
        const route = "/api/orchestrator/runs/" + trace;
        if ((await api("GET", route)).status === "Running") {
          await api("POST", route + "/shutdown", JSON.stringify({ mode: "forced", reason: "workspace acceptance cleanup" }));
          await waitForRun(trace);
        }
      } catch (error) { cleanupErrors.push(error); }
    }
    try {
      const after = podsOf(await api("GET", "/api/connectors/devpods"));
      assert.deepEqual(after.map(p => p.id).sort(), baselinePods.map(p => p.id).sort(), "all suite-created dev pods were released");
    } catch (error) { cleanupErrors.push(error); }
    try { execFileSync("./scripts/e2e.sh", ["ui-sweep"], { stdio: "inherit" }); } catch (error) { cleanupErrors.push(error); }
    const failure = acceptanceFailure(primary, cleanupErrors);
    if (failure) throw failure;
  }
  console.log(`PASS multi-devpods: ${evidence.length} live workflow variants (${[...new Set(evidence.flatMap(row => row.cases))].join(", ")})`);
}

if (process.argv[1] === fileURLToPath(import.meta.url)) await verify();
