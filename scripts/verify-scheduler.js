// Real Blobstore + SQLite + Temporal + Orchestrator + Agent + LLM Gateway processes.
// Verifies restart catch-up, cooldown skip without double runs, artifact/empty inputs, and /api/schedules/{id}/runs.
import { startToolGateway } from "./integration-tools.js";
import assert from "node:assert/strict";
import { spawn, execFileSync } from "node:child_process";
import { mkdtemp, mkdir, writeFile, readFile, rm, access } from "node:fs/promises";
import { tmpdir } from "node:os";
import net from "node:net";
import http from "node:http";
import path from "node:path";
import { fileURLToPath } from "node:url";

const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const dir = await mkdtemp(path.join(tmpdir(), "factory-scheduler-"));
const children = [];
let provider;
let telemetryCollector;
let telemetryEndpoint = "";
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

async function freePort() {
  const s = net.createServer();
  await new Promise((r, j) => { s.once("error", j); s.listen(0, "127.0.0.1", r); });
  const p = s.address().port;
  await new Promise((r) => s.close(r));
  return p;
}

async function api(base, method, route, body, expected = 200, headers = {}) {
  if (/^\/(agents|skills|policies)\//.test(route)) headers["X-Factory-Registry-Key"] = "fixture-registry";
  const response = await fetch(base + route, {
    method,
    headers: { "Content-Type": "application/json", "X-Creator": "integration-test", ...headers },
    body: body === undefined ? undefined : (typeof body === "string" ? body : JSON.stringify(body)),
    signal: AbortSignal.timeout(15000),
  });
  const text = await response.text();
  assert.equal(response.status, expected, `${method} ${route}: ${text}`);
  return text ? JSON.parse(text) : {};
}

function launch(name, binary, args, env = {}) {
  const child = spawn(binary, args, {
    env: { ...process.env, OTEL_EXPORTER_OTLP_TRACES_ENDPOINT: telemetryEndpoint, ...env },
    stdio: ["ignore", "pipe", "pipe"],
  });
  child.output = "";
  child.label = name;
  for (const stream of [child.stdout, child.stderr]) {
    stream.on("data", (b) => { child.output = (child.output + b).slice(-12000); });
  }
  children.push(child);
  return child;
}

async function stopChild(child) {
  if (!child || child.exitCode !== null || child.signalCode) return;
  child.kill("SIGTERM");
  await Promise.race([new Promise((r) => child.once("exit", r)), sleep(5000)]);
  if (child.exitCode === null && !child.signalCode) {
    child.kill("SIGKILL");
    await new Promise((r) => child.once("exit", r));
  }
}

async function ready(child, url) {
  for (let i = 0; i < 300; i++) {
    if (child.exitCode !== null || child.signalCode) throw new Error(`${child.label} exited: ${child.output}`);
    try { if ((await fetch(url, { signal: AbortSignal.timeout(1000) })).ok) return; } catch {}
    await sleep(200);
  }
  throw new Error(`${child.label} startup timeout: ${child.output}`);
}

async function until(fn, description) {
  let last;
  for (let i = 0; i < 180; i++) {
    try {
      const result = await fn();
      if (result) return result;
    } catch (e) { last = e; }
    await sleep(500);
  }
  throw new Error(`${description}: ${last?.message || "timed out"}`);
}

try {
  telemetryCollector = http.createServer((req, res) => { req.resume(); res.on("end", () => { res.writeHead(200); res.end(); }); });
  await new Promise((resolve, reject) => { telemetryCollector.once("error", reject); telemetryCollector.listen(0, "127.0.0.1", resolve); });
  telemetryEndpoint = `http://127.0.0.1:${telemetryCollector.address().port}/v1/traces`;
  const nats = process.env.NATS_SERVER_BIN || path.join(root, "scratch/measurements/bin/nats-server");
  await access(nats);
  let temporal = process.env.TEMPORAL_BIN;
  if (!temporal) {
    const location = execFileSync("mise", ["where", "aqua:temporalio/cli@1.5.1"], { encoding: "utf8" }).trim();
    temporal = path.join(location, "temporal");
  }
  await access(temporal);
  for (const service of ["blobstore", "sqldb", "evaluation", "registry", "llm-gateway", "orchestrator", "agent"]) {
    execFileSync("go", ["build", "-o", path.join(dir, service), "."], { cwd: path.join(root, "services", service), stdio: "inherit" });
  }
  const ports = {};
  for (const name of ["nats", "monitor", "temporal", "temporalHTTP", "tools", "blobstore", "sqldb", "evaluation", "registry", "llm-gateway", "orchestrator", "agent", "provider"]) {
    ports[name] = await freePort();
  }
  const url = (name) => `http://127.0.0.1:${ports[name]}`;
  let calls = 0;
  provider = http.createServer(async (req, res) => {
    for await (const _ of req) {}
    res.setHeader("Content-Type", "application/json");
    if (req.method === "GET") {
      res.end(JSON.stringify(req.url.endsWith("/models") ? { object: "list", data: [{ id: "fixture-model", object: "model" }] } : { id: "fixture-model", object: "model" }));
      return;
    }
    calls++;
    res.end(JSON.stringify({
      id: `completion-${calls}`, object: "chat.completion", model: "fixture-model",
      choices: [{ index: 0, message: { role: "assistant", content: "Scheduled check passed" }, finish_reason: "stop" }],
      usage: { prompt_tokens: 12, completion_tokens: 4, total_tokens: 16 },
    }));
  });
  await new Promise((r) => provider.listen(ports.provider, "127.0.0.1", r));

  const natsConfig = (await readFile(path.join(root, "infra/kubernetes/base/jetstream/nats.conf"), "utf8"))
    .replace("port: 4222", `port: ${ports.nats}`)
    .replace("http_port: 8222", `http_port: ${ports.monitor}`)
    .replace("store_dir: /data", `store_dir: ${JSON.stringify(path.join(dir, "nats-data"))}`) + "\nhost: 127.0.0.1\n";
  await writeFile(path.join(dir, "nats.conf"), natsConfig);
  const broker = launch("nats", nats, ["-c", path.join(dir, "nats.conf")], {
    NATS_PUBLISHER_USER: "fixture-publisher", NATS_PUBLISHER_PASSWORD: "fixture-publisher",
    NATS_CONSUMER_USER: "fixture-consumer", NATS_CONSUMER_PASSWORD: "fixture-consumer",
  });
  await ready(broker, url("monitor") + "/healthz");

  const temporalProcess = launch("temporal", temporal, [
    "server", "start-dev", "--ip", "127.0.0.1", "--port", String(ports.temporal),
    "--http-port", String(ports.temporalHTTP), "--headless", "--db-filename", path.join(dir, "temporal.db"),
  ]);
  await until(async () => {
    if (temporalProcess.exitCode !== null) throw new Error(temporalProcess.output);
    return new Promise((resolve) => {
      const socket = net.connect(ports.temporal, "127.0.0.1");
      socket.on("connect", () => { socket.destroy(); resolve(true); });
      socket.on("error", () => resolve(false));
    });
  }, "Temporal startup");

  const shared = {
    BLOBSTORE_URL: url("blobstore"), BLOB_URL: url("blobstore") + "/blobs",
    SQLDB_URL: url("sqldb"), SQLDB_PATH: path.join(dir, "factory.db"),
    EVALUATION_URL: url("evaluation"), ORCHESTRATOR_URL: url("orchestrator"),
    FACTORY_REGISTRY_KEY: "fixture-registry", FACTORY_WORKER_KEY: "fixture-worker", FACTORY_GATEWAY_KEY: "fixture-gateway", AGENT_REGISTRY_URL: url("registry"), POLICY_REGISTRY_URL: "http://127.0.0.1:1",
    SKILL_REGISTRY_URL: "http://127.0.0.1:1", TOOL_GATEWAY_URL: url("tools"),
    CONNECTORS_URL: "http://127.0.0.1:1", INTEGRATIONS_URL: "http://127.0.0.1:1", AGENT_URL: url("agent"),
    MCP_GATEWAY_URL: "http://127.0.0.1:1", TEMPORAL_ADDRESS: `127.0.0.1:${ports.temporal}`,
    TEMPORAL_NAMESPACE: "default", NATS_URL: `nats://127.0.0.1:${ports.nats}`,
    NATS_STREAM: "FACTORY_WORKFLOW_EVENTS",
    GITHUB_NATS_STREAM: "GITHUB_EVENTS",
    INTEGRATION_NATS_STREAM: "INTEGRATION_EVENTS",
    NATS_USER: "fixture-publisher", NATS_PASSWORD: "fixture-publisher",
    NATS_INTAKE_USER: "fixture-consumer", NATS_INTAKE_PASSWORD: "fixture-consumer",
  };

  await ready(launch("blobstore", path.join(dir, "blobstore"), [
    "-config", path.join(root, "infra/kubernetes/base/blobstore/config.yaml"),
    "-data", path.join(dir, "blobs"), "-addr", `127.0.0.1:${ports.blobstore}`,
  ], shared), url("blobstore") + "/healthz");
  await ready(launch("sqldb", path.join(dir, "sqldb"), [
    "-config", path.join(root, "infra/kubernetes/base/sqldb/config.yaml"),
  ], { ...shared, SQLDB_ADDR: `127.0.0.1:${ports.sqldb}` }), url("sqldb") + "/healthz");
  await mkdir(path.join(dir, "state"));
  await ready(launch("evaluation", path.join(dir, "evaluation"), [
    "-config", path.join(root, "infra/kubernetes/base/evaluation/config.yaml"),
  ], {
    ...shared, EVALUATION_ADDR: `127.0.0.1:${ports.evaluation}`,
    EVALUATION_LOCK_PATH: path.join(dir, "state/writer.lock"),
    EVALUATION_PROJECTION_STREAM: "factory_measurements",
    OPENOBSERVE_CONFIG: path.join(dir, "absent.env"), OPENOBSERVE_URL: "http://127.0.0.1:1",
  }), url("evaluation") + "/healthz");
  await ready(launch("registry", path.join(dir, "registry"), [
    "-config", path.join(root, "infra/kubernetes/base/registries/config.yaml"),
    "-addr", `127.0.0.1:${ports.registry}`,
  ], { ...shared, OTEL_SERVICE_NAME: "agent-registry" }), url("registry") + "/healthz");

  const gatewayCfg = {
    telemetry: { queue_size: 512, batch_size: 128, shutdown_timeout_seconds: 5 },
    usage_replay_limit: 100,
    server: { read_header_timeout_seconds: 10, idle_timeout_seconds: 60, shutdown_timeout_seconds: 10 },
    timeouts: { evidence_client_seconds: 10, model_list_seconds: 3, discovery_seconds: 8, selection_wait_seconds: 120, selection_poll_interval_seconds: 1, startup_replay_seconds: 30, usage_delivery_seconds: 10, usage_replay_interval_seconds: 30, usage_replay_seconds: 20 },
    limits: { max_request_body_bytes: 4194304, max_list_response_bytes: 4194304, max_provider_response_bytes: 16777216, max_evidence_response_bytes: 2097152, max_drain_bytes: 65536, max_error_snippet_bytes: 512 },
    transport: { max_idle_conns: 100, max_idle_conns_per_host: 16, disable_compression: true },
    log_level: "ERROR",
    blobstore_url: url("blobstore"),
    evaluation_url: url("evaluation"),
    providers: [{ name: "fixture", base_url: url("provider") + "/v1", auth: { type: "none" }, streaming: false, models: { fixture: "fixture-model" } }],
  };
  await writeFile(path.join(dir, "gateway.yaml"), JSON.stringify(gatewayCfg));
  await ready(launch("gateway", path.join(dir, "llm-gateway"), [
    "-config", path.join(dir, "gateway.yaml"), "-logs", path.join(dir, "gateway-logs"),
  ], { ...shared, GATEWAY_ADDR: `127.0.0.1:${ports["llm-gateway"]}` }), url("llm-gateway") + "/v1/models");

  const orchCfg = (await readFile(path.join(root, "infra/kubernetes/base/orchestrator/config.yaml"), "utf8"))
    .replace("tick_interval: 10", "tick_interval: 1")
    .replace("due_grace_window: 60", "due_grace_window: 2");
  const orchCfgPath = path.join(dir, "orchestrator.yaml");
  await writeFile(orchCfgPath, orchCfg);

  let orch = launch("orchestrator", path.join(dir, "orchestrator"), [
    "-config", orchCfgPath, "-addr", `127.0.0.1:${ports.orchestrator}`,
  ], shared);
  await ready(orch, url("orchestrator") + "/healthz");
  const workerEnv = await startToolGateway({ root, dir, launch, ready, shared, ports, url });
  await ready(launch("agent", path.join(dir, "agent"), [
    "-config", path.join(root, "infra/kubernetes/base/agent/config.yaml"),
  ], { ...workerEnv, LLM_URL: url("llm-gateway") + "/v1", CHAT_ADDR: `127.0.0.1:${ports.agent}` }), url("agent") + "/healthz");

  const agentDef = {
    schema_version: 1, name: "fixture/worker", description: "Scheduler integration fixture",
    models: ["fixture"], effort: "low", tools: [], max_turns: 1, timeout_seconds: 600, unpack_inputs: true,
  };
  await api(url("registry"), "POST", "/agents/fixture/worker", {
    files: { "agent.json": agentDef, "systemprompt.md": "Acknowledge the check." },
  }, 201);
  await api(url("orchestrator"), "POST", `/api/workflows/${encodeURIComponent("fixture/scheduled")}/versions`, {
    steps: [{ id: "run", service: "agent", agent: "fixture/worker@v1" }],
  }, 201);
  await api(url("blobstore"), "PUT", "/blobs/tasks/daily/check.md", "Run scheduled check", 204);

  const created = await api(url("orchestrator"), "POST", "/api/schedules", {
    name: "Daily check",
    enabled: true,
    workflow: "fixture/scheduled",
    workflow_version: 1,
    cron: "* * * * *",
    timezone: "UTC",
    missed_policy: "catchup_one",
    overlap_policy: "skip",
    cooldown: "30m",
    cooldown_from: "start",
    cooldown_scope: "schedule",
    cooldown_include_failed: true,
    input: { mode: "artifact", artifact_id: "tasks/daily/check.md" },
  }, 201);

  // Simulate 3 hours of downtime by stopping orchestrator and moving last_checked_at back 3h.
  await stopChild(orch);
  // Keep restart away from the :00 minute boundary so the missed slot is outside due_grace_window (2s)
  // and classified as catchup rather than an on-time scheduled tick.
  while (new Date().getUTCSeconds() < 4 || new Date().getUTCSeconds() > 50) {
    await sleep(250);
  }
  const statePath = `/blobs/schedule-state/${created.id}.json`;
  const st = await api(url("blobstore"), "GET", statePath);
  st.last_checked_at = new Date(Date.now() - 3 * 3600 * 1000).toISOString();
  await api(url("blobstore"), "PUT", statePath, JSON.stringify(st), 204);

  orch = launch("orchestrator-restarted-1", path.join(dir, "orchestrator"), [
    "-config", orchCfgPath, "-addr", `127.0.0.1:${ports.orchestrator}`,
  ], shared);
  await ready(orch, url("orchestrator") + "/healthz");

  const catchupRun = await until(async () => {
    const res = await api(url("orchestrator"), "GET", `/api/schedules/${created.id}/runs`);
    const found = (res.runs || []).find((r) => r.kind === "catchup" && r.status === "Completed");
    return found || null;
  }, "catchup run completion");
  assert.equal(calls, 1, "expected exactly 1 catchup model call");

  const inputRes = await fetch(`${url("blobstore")}/blobs/runs/${catchupRun.trace_id}/input`);
  assert.equal(await inputRes.text(), "Run scheduled check");

  const dbRes = await api(url("sqldb"), "GET", `/api/runs?source=${encodeURIComponent("schedule:" + created.id)}`);
  assert.equal(dbRes.runs.length, 1);
  assert.equal(dbRes.runs[0].trace_id, catchupRun.trace_id);
  assert.equal(dbRes.runs[0].started_by, "scheduler");

  // Simulate another missed minute inside the 30m cooldown window -> must skip without starting a second run.
  await stopChild(orch);
  const stAfter = await api(url("blobstore"), "GET", statePath);
  stAfter.last_checked_at = new Date(Date.now() - 2 * 60 * 1000).toISOString();
  await api(url("blobstore"), "PUT", statePath, JSON.stringify(stAfter), 204);

  orch = launch("orchestrator-restarted-2", path.join(dir, "orchestrator"), [
    "-config", orchCfgPath, "-addr", `127.0.0.1:${ports.orchestrator}`,
  ], shared);
  await ready(orch, url("orchestrator") + "/healthz");

  const skippedTick = await until(async () => {
    const res = await api(url("orchestrator"), "GET", `/api/schedules/${created.id}/runs`);
    return (res.runs || []).find((r) => r.decision === "skipped_cooldown") || null;
  }, "cooldown skip record");
  assert.ok(skippedTick.reason.includes("cooldown"));
  assert.equal(calls, 1, "cooldown skip must not trigger a second provider call");

  // Manual trigger via Run now with an empty-input schedule.
  const emptySched = await api(url("orchestrator"), "POST", "/api/schedules", {
    name: "Empty trigger", enabled: false, workflow: "fixture/scheduled", workflow_version: 1,
    cron: "0 0 * * *", timezone: "UTC", missed_policy: "skip", overlap_policy: "skip",
    cooldown: "0s", cooldown_from: "start", cooldown_scope: "schedule", cooldown_include_failed: true,
    input: { mode: "empty" },
  }, 201);
  const manual = await api(url("orchestrator"), "POST", `/api/schedules/${emptySched.id}/run`, undefined, 202);
  await until(async () => {
    const res = await api(url("orchestrator"), "GET", `/api/schedules/${emptySched.id}/runs`);
    return (res.runs || []).find((r) => r.trace_id === manual.trace_id && r.status === "Completed") || null;
  }, "manual empty-input run completion");
  const emptyInputRes = await fetch(`${url("blobstore")}/blobs/runs/${manual.trace_id}/input`);
  assert.equal(await emptyInputRes.text(), "");

  console.log("PASS: scheduler catchup_one after downtime -> cooldown skip without duplicate run -> sqldb source filter -> empty/artifact inputs -> manual Run now.");
} catch (error) {
  for (const c of children) console.error(`--- ${c.label} ---\n${c.output}`);
  throw error;
} finally {
  for (const c of children.reverse()) await stopChild(c);
  if (provider) await new Promise((r) => provider.close(r));
  if (telemetryCollector) await new Promise((r) => telemetryCollector.close(r));
  await rm(dir, { recursive: true, force: true });
}
