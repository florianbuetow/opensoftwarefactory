// Real JetStream + Temporal + Factory binaries (blobstore, evaluation, registry, llm-gateway,
// orchestrator, agent, connectors, mcp-gateway) exercised against an in-process fake GitHub API,
// smart-HTTP Git info/refs server, and streamable-http github-mcp-server.
import { startToolGateway } from "./integration-tools.js";
import assert from "node:assert/strict";
import { createHmac, generateKeyPairSync } from "node:crypto";
import { spawn, execFileSync } from "node:child_process";
import { mkdtemp, mkdir, writeFile, readFile, rm, access } from "node:fs/promises";
import { tmpdir } from "node:os";
import net from "node:net";
import http from "node:http";
import path from "node:path";
import { fileURLToPath } from "node:url";

const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const dir = await mkdtemp(path.join(tmpdir(), "factory-github-"));
const children = [];
const servers = [];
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
    body: body === undefined ? undefined : JSON.stringify(body),
    signal: AbortSignal.timeout(15000),
  });
  const text = await response.text();
  assert.equal(response.status, expected, `${method} ${route}: ${text}`);
  return text ? JSON.parse(text) : {};
}

function launch(name, binary, args, env = {}) {
  const child = spawn(binary, args, { env: { ...process.env, OTEL_EXPORTER_OTLP_TRACES_ENDPOINT: telemetryEndpoint, ...env }, stdio: ["ignore", "pipe", "pipe"] });
  child.output = "";
  child.label = name;
  for (const stream of [child.stdout, child.stderr]) {
    stream.on("data", (b) => { child.output = (child.output + b).slice(-12000); });
  }
  children.push(child);
  return child;
}

async function ready(child, url) {
  for (let i = 0; i < 300; i++) {
    if (child.exitCode !== null || child.signalCode) throw new Error(`${child.label} exited: ${child.output}`);
    try {
      if ((await fetch(url, { signal: AbortSignal.timeout(1000) })).ok) return;
    } catch { /* retrying startup */ }
    await sleep(200);
  }
  throw new Error(`${child.label} startup timeout: ${child.output}`);
}

async function assertPublishDenied(port, user, password, subject) {
  await new Promise((resolve, reject) => {
    const socket = net.connect(port, "127.0.0.1");
    let response = "";
    const timer = setTimeout(() => { socket.destroy(); reject(new Error(`publication to ${subject} was not denied`)); }, 3000);
    socket.on("connect", () => socket.write("CONNECT " + JSON.stringify({ user, pass: password, verbose: false }) + "\r\nPUB " + subject + " 2\r\n{}\r\nPING\r\n"));
    socket.on("data", (data) => {
      response += data;
      if (/Permissions Violation/i.test(response)) { clearTimeout(timer); socket.destroy(); resolve(); }
    });
    socket.on("error", (err) => { clearTimeout(timer); reject(err); });
  });
}

async function until(fn, description) {
  let last;
  for (let i = 0; i < 180; i++) {
    try {
      const result = await fn();
      if (result) return result;
    } catch (e) { last = e; }
    await sleep(300);
  }
  throw new Error(`${description}: ${last?.message || "timed out"}`);
}

try {
  const telemetryCollector = http.createServer((req, res) => { req.resume(); res.on("end", () => { res.writeHead(200); res.end(); }); });
  await new Promise((resolve, reject) => { telemetryCollector.once("error", reject); telemetryCollector.listen(0, "127.0.0.1", resolve); });
  servers.push(telemetryCollector);
  telemetryEndpoint = `http://127.0.0.1:${telemetryCollector.address().port}/v1/traces`;

  const nats = process.env.NATS_SERVER_BIN || path.join(root, "scratch/measurements/bin/nats-server");
  await access(nats);
  let temporal = process.env.TEMPORAL_BIN;
  if (!temporal) {
    const location = execFileSync("mise", ["where", "aqua:temporalio/cli@1.5.1"], { encoding: "utf8" }).trim();
    temporal = path.join(location, "temporal");
  }
  await access(temporal);

  for (const service of ["blobstore", "sqldb", "evaluation", "registry", "llm-gateway", "orchestrator", "agent", "connectors", "mcp-gateway"]) {
    execFileSync("go", ["build", "-o", path.join(dir, service), "."], { cwd: path.join(root, "services", service), stdio: "inherit" });
  }

  const { privateKey } = generateKeyPairSync("rsa", { modulusLength: 2048 });
  const privatePEM = privateKey.export({ type: "pkcs1", format: "pem" });
  const webhookSecret = "integration-webhook-secret";

  const ports = {};
  for (const name of ["nats", "monitor", "temporal", "temporalHTTP", "tools", "blobstore", "sqldb", "evaluation", "registry", "llm-gateway", "orchestrator", "agent", "connectors", "mcp-gateway", "provider", "fakeKube", "fakeGitHub", "fakeMCP"]) {
    ports[name] = await freePort();
  }
  const url = (name) => `http://127.0.0.1:${ports[name]}`;

  // 1. Minimal fake Kubernetes API (in-memory secrets & pods for empty cluster-less run)
  const secrets = new Map();
  const fakeKube = http.createServer(async (req, res) => {
    let raw = "";
    for await (const chunk of req) raw += chunk;
    res.setHeader("Content-Type", "application/json");
    if (req.url.includes("/secrets")) {
      const name = req.url.split("/secrets/")[1];
      if (req.method === "GET") {
        if (!name) {
          res.end(JSON.stringify({ items: [...secrets.values()] }));
          return;
        }
        if (!secrets.has(name)) { res.statusCode = 404; res.end(JSON.stringify({ message: "Not Found" })); return; }
        res.end(JSON.stringify(secrets.get(name)));
        return;
      }
      if (req.method === "DELETE") {
        secrets.delete(name);
        res.end(JSON.stringify({}));
        return;
      }
    }
    if (req.url.includes("/pods") && req.method === "GET") {
      res.end(JSON.stringify({ items: [] }));
      return;
    }
    res.end(JSON.stringify({ items: [] }));
  });
  await new Promise((r) => fakeKube.listen(ports.fakeKube, "127.0.0.1", r));
  servers.push(fakeKube);

  // 2. Fake LLM provider
  let llmCalls = 0;
  const provider = http.createServer(async (req, res) => {
    for await (const _ of req) {}
    res.setHeader("Content-Type", "application/json");
    if (req.method === "GET") {
      res.end(JSON.stringify(req.url.endsWith("/models") ? { object: "list", data: [{ id: "fixture-model", object: "model" }] } : { id: "fixture-model", object: "model" }));
      return;
    }
    llmCalls++;
    res.end(JSON.stringify({
      id: `completion-${llmCalls}`, object: "chat.completion", model: "fixture-model",
      choices: [{ index: 0, message: { role: "assistant", content: '{"ok":true}' }, finish_reason: "stop" }],
      usage: { prompt_tokens: 10, completion_tokens: 5, total_tokens: 15 },
    }));
  });
  await new Promise((r) => provider.listen(ports.provider, "127.0.0.1", r));
  servers.push(provider);

  // 3. Fake GitHub REST API + smart-HTTP upload-pack server
  let currentInstallToken = "";
  let mintCount = 0;
  const comments = [];
  const fakeGitHub = http.createServer(async (req, res) => {
    for await (const _ of req) {}
    if (req.url.endsWith("/info/refs?service=git-upload-pack")) {
      const wantBasic = "Basic " + Buffer.from(`x-access-token:${currentInstallToken}`).toString("base64");
      assert.equal(req.headers.authorization, wantBasic);
      res.setHeader("Content-Type", "application/x-git-upload-pack-advertisement");
      const pkt = "# service=git-upload-pack\n";
      res.end(`${(pkt.length + 4).toString(16).padStart(4, "0")}${pkt}0000`);
      return;
    }
    res.setHeader("Content-Type", "application/json");
    const pathname = req.url.split("?")[0];
    if (req.method === "GET" && pathname === "/app/installations/42") {
      res.end(JSON.stringify({ id: 42, account: { login: "acme" } }));
      return;
    }
    if (req.method === "POST" && pathname === "/app/installations/42/access_tokens") {
      mintCount++;
      currentInstallToken = `ghs_integ_token_${mintCount}`;
      res.end(JSON.stringify({ token: currentInstallToken, expires_at: new Date(Date.now() + 3600_000).toISOString() }));
      return;
    }
    if (req.method === "GET" && pathname === "/installation/repositories") {
      res.end(JSON.stringify({ repositories: [{ id: 9001, name: "claims", full_name: "acme/claims", default_branch: "main", private: true, permissions: { pull: true, push: true } }] }));
      return;
    }
    if (req.method === "GET" && pathname === "/repos/acme/claims") {
      res.end(JSON.stringify({ id: 9001, name: "claims", full_name: "acme/claims", default_branch: "main", private: true, permissions: { pull: true, push: true } }));
      return;
    }
    if (req.method === "GET" && pathname === "/repos/acme/claims/branches/main") {
      res.end(JSON.stringify({ name: "main" }));
      return;
    }
    if (req.method === "GET" && pathname === "/repos/acme/claims/issues/comments") {
      res.end(JSON.stringify(comments));
      return;
    }
    if (req.method === "GET" && pathname.startsWith("/repos/acme/claims/")) {
      res.end(JSON.stringify([]));
      return;
    }
    res.statusCode = 404;
    res.end(JSON.stringify({ message: "Not Found" }));
  });
  await new Promise((r) => fakeGitHub.listen(ports.fakeGitHub, "127.0.0.1", r));
  servers.push(fakeGitHub);

  // 4. Fake streamable-http github-mcp-server
  const mcpCalls = [];
  const fakeMCP = http.createServer(async (req, res) => {
    let raw = "";
    for await (const chunk of req) raw += chunk;
    assert.equal(req.headers.authorization, `Bearer ${currentInstallToken}`);
    const rpc = raw ? JSON.parse(raw) : {};
    if (rpc.method === "notifications/initialized") {
      res.statusCode = 202;
      res.end();
      return;
    }
    res.setHeader("Content-Type", "application/json");
    if (rpc.method === "initialize") {
      res.end(JSON.stringify({ jsonrpc: "2.0", id: rpc.id, result: { protocolVersion: "2025-11-25", capabilities: { tools: {} } } }));
      return;
    }
    if (rpc.method === "tools/list") {
      res.end(JSON.stringify({ jsonrpc: "2.0", id: rpc.id, result: { tools: [{ name: "get_issue" }, { name: "merge_pull_request" }] } }));
      return;
    }
    if (rpc.method === "tools/call") {
      mcpCalls.push(rpc.params?.name);
      res.end(JSON.stringify({ jsonrpc: "2.0", id: rpc.id, result: { content: [{ type: "text", text: "issue-12" }] } }));
      return;
    }
    res.end(JSON.stringify({ jsonrpc: "2.0", id: rpc.id, result: {} }));
  });
  await new Promise((r) => fakeMCP.listen(ports.fakeMCP, "127.0.0.1", r));
  servers.push(fakeMCP);

  // 5. Start NATS with JetStream ACLs and verify negative ACLs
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
  await assertPublishDenied(ports.nats, "fixture-consumer", "fixture-consumer", "factory.workflow.finished");
  await assertPublishDenied(ports.nats, "fixture-publisher", "fixture-publisher", "factory.github.claims.issue.opened");

  // 6. Start Temporal + factory services
  const temporalProcess = launch("temporal", temporal, [
    "server", "start-dev", "--ip", "127.0.0.1", "--port", String(ports.temporal),
    "--http-port", String(ports.temporalHTTP), "--headless", "--db-filename", path.join(dir, "temporal.db"),
  ]);
  await until(async () => {
    if (temporalProcess.exitCode !== null) throw new Error(temporalProcess.output);
    return new Promise((resolve) => {
      const sock = net.connect(ports.temporal, "127.0.0.1");
      sock.on("connect", () => { sock.destroy(); resolve(true); });
      sock.on("error", () => resolve(false));
    });
  }, "Temporal startup");

  const kubeTokenFile = path.join(dir, "kube-token");
  await writeFile(kubeTokenFile, "kube-test-token\n");
  const shared = {
    SQLDB_URL: url("sqldb"), SQLDB_PATH: path.join(dir, "factory.db"),
    BLOBSTORE_URL: url("blobstore"), BLOB_URL: url("blobstore") + "/blobs", EVALUATION_URL: url("evaluation"),
    ORCHESTRATOR_URL: url("orchestrator"), FACTORY_REGISTRY_KEY: "fixture-registry", FACTORY_WORKER_KEY: "fixture-worker", FACTORY_GATEWAY_KEY: "fixture-gateway", AGENT_REGISTRY_URL: url("registry"), POLICY_REGISTRY_URL: "http://127.0.0.1:1",
    SKILL_REGISTRY_URL: "http://127.0.0.1:1", TOOL_GATEWAY_URL: url("tools"),
    CONNECTORS_URL: url("connectors"), INTEGRATIONS_URL: "http://127.0.0.1:1", AGENT_URL: url("agent"),
    MCP_GATEWAY_URL: url("mcp-gateway"), TEMPORAL_ADDRESS: `127.0.0.1:${ports.temporal}`, TEMPORAL_NAMESPACE: "default",
    NATS_URL: `nats://127.0.0.1:${ports.nats}`, NATS_STREAM: "FACTORY_WORKFLOW_EVENTS",
    GITHUB_NATS_STREAM: "GITHUB_EVENTS", INTEGRATION_NATS_STREAM: "INTEGRATION_EVENTS",
    NATS_USER: "fixture-publisher", NATS_PASSWORD: "fixture-publisher",
    NATS_INTAKE_USER: "fixture-consumer", NATS_INTAKE_PASSWORD: "fixture-consumer",
  };

  await ready(launch("blobstore", path.join(dir, "blobstore"), ["-config", path.join(root, "infra/kubernetes/base/blobstore/config.yaml"), "-data", path.join(dir, "blobs"), "-addr", `127.0.0.1:${ports.blobstore}`], shared), url("blobstore") + "/healthz");
  await ready(launch("sqldb", path.join(dir, "sqldb"), [
    "-config", path.join(root, "infra/kubernetes/base/sqldb/config.yaml"),
  ], { ...shared, SQLDB_ADDR: `127.0.0.1:${ports.sqldb}` }), url("sqldb") + "/healthz");
  await mkdir(path.join(dir, "state"));
  await ready(launch("evaluation", path.join(dir, "evaluation"), ["-config", path.join(root, "infra/kubernetes/base/evaluation/config.yaml")], { ...shared, EVALUATION_ADDR: `127.0.0.1:${ports.evaluation}`, EVALUATION_LOCK_PATH: path.join(dir, "state/writer.lock"), EVALUATION_PROJECTION_STREAM: "factory_measurements", OPENOBSERVE_CONFIG: path.join(dir, "absent.env"), OPENOBSERVE_URL: "http://127.0.0.1:1" }), url("evaluation") + "/healthz");
  await ready(launch("registry", path.join(dir, "registry"), ["-config", path.join(root, "infra/kubernetes/base/registries/config.yaml"), "-addr", `127.0.0.1:${ports.registry}`], { ...shared, OTEL_SERVICE_NAME: "agent-registry" }), url("registry") + "/healthz");
  await writeFile(path.join(dir, "gateway.yaml"), JSON.stringify({
    telemetry: { queue_size: 512, batch_size: 128, shutdown_timeout_seconds: 5 }, usage_replay_limit: 100,
    server: { read_header_timeout_seconds: 10, idle_timeout_seconds: 60, shutdown_timeout_seconds: 10 },
    timeouts: { evidence_client_seconds: 10, model_list_seconds: 3, discovery_seconds: 8, selection_wait_seconds: 120, selection_poll_interval_seconds: 1, startup_replay_seconds: 30, usage_delivery_seconds: 10, usage_replay_interval_seconds: 30, usage_replay_seconds: 20 },
    limits: { max_request_body_bytes: 4194304, max_list_response_bytes: 4194304, max_provider_response_bytes: 16777216, max_evidence_response_bytes: 2097152, max_drain_bytes: 65536, max_error_snippet_bytes: 512 },
    transport: { max_idle_conns: 100, max_idle_conns_per_host: 16, disable_compression: true },
    log_level: "ERROR", blobstore_url: url("blobstore"), evaluation_url: url("evaluation"),
    providers: [{ name: "fixture", base_url: url("provider") + "/v1", auth: { type: "none" }, streaming: false, models: { fixture: "fixture-model" } }],
  }));
  await ready(launch("gateway", path.join(dir, "llm-gateway"), ["-config", path.join(dir, "gateway.yaml"), "-logs", path.join(dir, "gateway-logs")], { ...shared, GATEWAY_ADDR: `127.0.0.1:${ports["llm-gateway"]}` }), url("llm-gateway") + "/v1/models");
  await ready(launch("mcp-gateway", path.join(dir, "mcp-gateway"), ["-config", path.join(root, "infra/kubernetes/base/mcp-gateway/config.yaml"), "-addr", `127.0.0.1:${ports["mcp-gateway"]}`], shared), url("mcp-gateway") + "/healthz");
  await ready(launch("orchestrator", path.join(dir, "orchestrator"), ["-config", path.join(root, "infra/kubernetes/base/orchestrator/config.yaml"), "-addr", `127.0.0.1:${ports.orchestrator}`], shared), url("orchestrator") + "/healthz");
  const workerEnv = await startToolGateway({ root, dir, launch, ready, shared, ports, url });
  await ready(launch("agent", path.join(dir, "agent"), ["-config", path.join(root, "infra/kubernetes/base/agent/config.yaml")], { ...workerEnv, LLM_URL: url("llm-gateway") + "/v1", CHAT_ADDR: `127.0.0.1:${ports.agent}` }), url("agent") + "/healthz");
  await ready(launch("connectors", path.join(dir, "connectors"), ["-config", path.join(root, "infra/kubernetes/base/connectors/config.yaml")], {
    ...shared, NATS_USER: "fixture-consumer", NATS_PASSWORD: "fixture-consumer",
    GITHUB_NATS_STREAM: "GITHUB_EVENTS",
    CONNECTORS_ADDR: `127.0.0.1:${ports.connectors}`, CONNECTOR_SEED_FILE: path.join(dir, "no-seeds"),
    KUBERNETES_API_URL: url("fakeKube"), KUBERNETES_TOKEN_FILE: kubeTokenFile,
    GITHUB_API_URL: url("fakeGitHub"), GITHUB_WEB_URL: "https://github.com",
    GITHUB_GIT_BASE_URL: url("fakeGitHub"), GITHUB_MCP_URL: url("fakeMCP"),
    GIT_HOST_URL: "http://127.0.0.1:1",
    FACTORY_NAMESPACE: "opensoftwarefactory", DEVPOD_NAMESPACE: "opensoftwarefactory-devpods",
    DEVPOD_IMAGE: "opensoftwarefactory-devpod:local", DEVPOD_IMAGE_PULL_POLICY: "Never",
    GITHUB_APP_ID: "12345", GITHUB_APP_SLUG: "factory-bot",
    GITHUB_APP_PRIVATE_KEY: privatePEM, GITHUB_WEBHOOK_SECRET: webhookSecret,
  }), url("connectors") + "/healthz");

  // 7. Onboard repository via GitHub App state + callback + select
  const startRes = await fetch(url("connectors") + "/api/git/github/app/start", { method: "POST" });
  assert.equal(startRes.status, 200);
  const startBody = await startRes.json();
  const stateParam = new URL(startBody.url).searchParams.get("state");
  const cookie = startRes.headers.get("set-cookie").split(";")[0];
  const cbRes = await fetch(url("connectors") + `/api/git/github/app/callback?state=${encodeURIComponent(stateParam)}&installation_id=42`, {
    headers: { Cookie: cookie }, redirect: "manual",
  });
  assert.equal(cbRes.status, 303);
  assert.equal(cbRes.headers.get("location"), "/#connectors?github_installation_id=42");

  const selectOut = await api(url("connectors"), "POST", "/api/git/github/app/select", { name: "claims", installation_id: 42, full_name: "acme/claims" });
  assert.equal(selectOut.github_installation_id, 42);
  assert.equal(secrets.size, 0, "GitHub App repo creates no legacy static token Secret");

  // 8. Register & test GitHub MCP server through mcp-gateway with allowlist/denylist
  await api(url("mcp-gateway"), "PUT", "/api/services/github-claims", {
    mcpconfig: { transport: "streamable-http", url: `${url("connectors")}/api/github/mcp/claims` },
    allowlist: ["get_issue"], denylist: ["merge_pull_request"],
  });
  const mcpPost = async (payload, withProto = true) => {
    const hdrs = { "Content-Type": "application/json" };
    if (withProto) hdrs["MCP-Protocol-Version"] = "2025-11-25";
    const r = await fetch(url("mcp-gateway") + "/mcp/github-claims", { method: "POST", headers: hdrs, body: JSON.stringify(payload) });
    return { status: r.status, body: r.status === 202 ? null : await r.json() };
  };
  assert.equal((await mcpPost({ jsonrpc: "2.0", id: 1, method: "initialize", params: { protocolVersion: "2025-11-25" } }, false)).status, 200);
  assert.equal((await mcpPost({ jsonrpc: "2.0", method: "notifications/initialized" })).status, 202);
  const toolsList = await mcpPost({ jsonrpc: "2.0", id: 2, method: "tools/list" });
  assert.deepEqual(toolsList.body.result.tools.map((t) => t.name), ["get_issue"]);
  const deniedCall = await mcpPost({ jsonrpc: "2.0", id: 3, method: "tools/call", params: { name: "merge_pull_request", arguments: {} } });
  assert.equal(deniedCall.status, 403);
  const okCall = await mcpPost({ jsonrpc: "2.0", id: 4, method: "tools/call", params: { name: "get_issue", arguments: {} } });
  assert.equal(okCall.status, 200);
  assert.deepEqual(mcpCalls, ["get_issue"]);

  // 9. Register agent, workflow, and source:"github" Intake binding, then test poll + webhook dedupe + self-loop suppression
  await api(url("registry"), "POST", "/agents/fixture/gh-worker", {
    files: { "agent.json": { schema_version: 1, name: "fixture/gh-worker", description: "GitHub integration worker", models: ["fixture"], effort: "low", tools: [], max_turns: 1, timeout_seconds: 600, unpack_inputs: true }, "systemprompt.md": "Reply ok." },
  }, 201);
  await api(url("orchestrator"), "POST", `/api/workflows/${encodeURIComponent("fixture/gh-handler")}/versions`, {
    steps: [{ id: "run", service: "agent", agent: "fixture/gh-worker@v1" }],
  }, 201);
  await api(url("orchestrator"), "PUT", "/api/intake/bindings/gh-mentions", {
    id: "gh-mentions", name: "GH Mentions", enabled: true, source: "github",
    workflow: "fixture/gh-handler", workflow_version: 1,
    github: { repositories: ["claims"], event_types: ["mention.factory"] },
  }, 200, { "If-None-Match": "*" });

  // Cold start cursor + new @factory comment sync
  await api(url("connectors"), "POST", "/api/git/repositories/claims/sync", {});
  const commentTime = new Date(Date.now() + 5000).toISOString();
  comments.push({
    id: 701, body: "@factory please handle this", html_url: "https://github.com/acme/claims/issues/99#issuecomment-701",
    issue_url: "https://api.github.com/repos/acme/claims/issues/99",
    user: { login: "alice", type: "User" }, created_at: commentTime, updated_at: commentTime,
  });
  await api(url("connectors"), "POST", "/api/git/repositories/claims/sync", { lookback_seconds: 60 });

  await until(async () => llmCalls === 1, "intake triggered real workflow run");
  assert.equal(llmCalls, 1);

  // Exact same comment via signed webhook must deduplicate (still 1 run), and bot self-loop is ignored
  const sendWebhook = async (eventType, payload, sigOverride) => {
    const raw = JSON.stringify(payload);
    const sig = sigOverride || ("sha256=" + createHmac("sha256", webhookSecret).update(raw).digest("hex"));
    return fetch(url("connectors") + "/api/github/webhook", {
      method: "POST",
      headers: { "Content-Type": "application/json", "X-GitHub-Event": eventType, "X-Hub-Signature-256": sig },
      body: raw,
    });
  };
  assert.equal((await sendWebhook("issue_comment", { action: "created" }, "sha256=bad")).status, 401);
  assert.equal((await sendWebhook("issue_comment", {
    action: "created", repository: { id: 9001, full_name: "acme/claims" },
    issue: { number: 99, title: "Fix" },
    comment: comments[0],
  })).status, 202);
  assert.equal((await sendWebhook("issue_comment", {
    action: "created", repository: { id: 9001, full_name: "acme/claims" },
    issue: { number: 99, title: "Fix" },
    comment: { id: 702, body: "@factory loop", html_url: "https://github.com/acme/claims/issues/99#issuecomment-702", user: { login: "factory-bot[bot]", type: "Bot" }, created_at: commentTime, updated_at: commentTime },
  })).status, 202);
  await sleep(1500);
  assert.equal(llmCalls, 1, "webhook duplicate and bot self-comment must not start extra runs");

  console.log("PASS: GitHub App onboarding -> installation token MCP pass-through -> JetStream GITHUB_EVENTS + poller + webhook dedupe -> Temporal intake run.");
} catch (error) {
  for (const c of children) console.error(`--- ${c.label} ---\n${c.output}`);
  throw error;
} finally {
  for (const c of children.reverse()) {
    if (c.exitCode !== null || c.signalCode) continue;
    c.kill("SIGTERM");
    await Promise.race([new Promise((r) => c.once("exit", r)), sleep(5000)]);
    if (c.exitCode === null && !c.signalCode) { c.kill("SIGKILL"); await new Promise((r) => c.once("exit", r)); }
  }
  for (const s of servers) await new Promise((r) => s.close(r));
  await rm(dir, { recursive: true, force: true });
}
