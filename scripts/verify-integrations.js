// Real JetStream + Temporal + Factory binaries (blobstore, evaluation, registry, llm-gateway,
// orchestrator, agent, mcp-gateway, integrations) exercised against in-process mock SaaS/MCP servers.
import { startToolGateway } from "./integration-tools.js";
import assert from "node:assert/strict";
import { createHash, createHmac } from "node:crypto";
import { spawn, execFileSync } from "node:child_process";
import { mkdtemp, mkdir, writeFile, rm, access, readFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import net from "node:net";
import http from "node:http";
import path from "node:path";
import { fileURLToPath } from "node:url";

const gitProviders = process.argv[2] === "git-providers";
const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const dir = await mkdtemp(path.join(tmpdir(), "factory-integrations-"));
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

  for (const service of ["blobstore", "sqldb", "evaluation", "registry", "llm-gateway", "orchestrator", "agent", "mcp-gateway", "integrations", "connectors"]) {
    execFileSync("go", ["build", "-o", path.join(dir, service), "."], {
      cwd: service === "integrations" ? path.join(root, "services", service, "cmd", "integrations") : path.join(root, "services", service),
      stdio: "inherit",
    });
  }

  const ports = {};
  for (const name of ["nats", "monitor", "temporal", "temporalHTTP", "tools", "blobstore", "sqldb", "evaluation", "registry", "llm-gateway", "orchestrator", "agent", "mcp-gateway", "integrations", "connectors", "provider", "fakeKube", "mockSaaS"]) {
    ports[name] = await freePort();
  }
  const url = (name) => `http://127.0.0.1:${ports[name]}`;

  // 1. In-memory Kubernetes Secret API supporting GET/POST/PUT/DELETE with base64 Secret data
  const secrets = new Map();
  const podRequests = [], toolRequests = [], released = [], modelInputs = [];
  const commit = "0123456789abcdef0123456789abcdef01234567";
  const fakeKube = http.createServer(async (req, res) => {
    let raw = "";
    for await (const chunk of req) raw += chunk;
    res.setHeader("Content-Type", "application/json");
    const prefix = "/api/v1/namespaces/opensoftwarefactory/secrets";
    const name = req.url.startsWith(prefix + "/") ? decodeURIComponent(req.url.slice(prefix.length + 1)) : "";
    if (gitProviders && req.url.startsWith("/api/devpods")) {
      const body = raw && JSON.parse(raw);
      if (req.url === "/api/devpods") {
        podRequests.push(body);
        res.end(JSON.stringify({ id: "provider-pod", start_commit: body.source_commit, checkouts: [{
          alias: "default", provider: "gitlab", instance: url("mockSaaS"), remote_id: "42",
          path: "/workspace", repository: body.repository, source_branch: body.source_branch,
          work_branch: body.work_branch, start_commit: body.source_commit, read_only: body.read_only,
        }] }));
      } else if (req.url === "/api/devpods/provider-pod/hold") res.end("{}");
      else if (req.url === "/api/devpods/provider-pod/tool") {
        toolRequests.push(body);
        res.end(JSON.stringify({ ok: true, result: { content: "provider-marker" } }));
      } else if (req.url.startsWith("/api/devpods/provider-pod/publish-requests?")) res.end("[]");
      else if (req.url === "/api/devpods/stop") { released.push(body); res.end("{}"); }
      else { res.statusCode = 404; res.end("{}"); }
      return;
    }
    if (req.method === "GET" && name) {
      if (!secrets.has(name)) { res.statusCode = 404; res.end(JSON.stringify({ message: "Not Found" })); return; }
      const strData = secrets.get(name);
      const data = {};
      for (const [k, v] of Object.entries(strData)) data[k] = Buffer.from(v, "utf8").toString("base64");
      res.end(JSON.stringify({ metadata: { name }, data }));
      return;
    }
    if ((req.method === "PUT" || req.method === "POST")) {
      const body = JSON.parse(raw || "{}");
      const target = name || body.metadata?.name;
      if (req.method === "PUT" && !secrets.has(target)) { res.statusCode = 404; res.end("{}"); return; }
      const decoded = {};
      for (const [key, value] of Object.entries(body.data || {})) decoded[key] = Buffer.from(value, "base64").toString("utf8");
      secrets.set(target, body.stringData || decoded);
      res.statusCode = req.method === "POST" ? 201 : 200;
      res.end(JSON.stringify({ metadata: { name: target } }));
      return;
    }
    if (req.method === "DELETE" && name) {
      if (!secrets.has(name)) { res.statusCode = 404; res.end("{}"); return; }
      secrets.delete(name);
      res.end("{}");
      return;
    }
    res.statusCode = 404; res.end("{}");
  });
  await new Promise((r, j) => { fakeKube.once("error", j); fakeKube.listen(ports.fakeKube, "127.0.0.1", r); });
  servers.push(fakeKube);

  // 2. Unified mock SaaS & upstream MCP server (tracks callback calls & multi-instance headers)
  const mcpCalls = [];
  const upstreamAuth = [];
  let trelloChallenge;
  const slackAuthHeaders = [];
  const providerPollTime = new Date().toISOString();
  const mockSaaS = http.createServer(async (req, res) => {
    let raw = "";
    for await (const chunk of req) raw += chunk;
    res.setHeader("Content-Type", "application/json");
    if (req.url.startsWith("/api/v4/projects/42/events")) {
      assert.equal(req.headers["private-token"], "gitlab-read-token");
      res.end(JSON.stringify([{
        id: 7001, project_id: 42, action_name: "pushed to", created_at: providerPollTime,
        author: { username: "fixture-user" }, push_data: { ref: "main", commit_to: commit },
      }]));
      return;
    }
    if (req.url === "/api/namespaces") {
      res.end('{"namespaces":[]}');
      return;
    }
    if (req.url === "/slack/auth.test") {
      slackAuthHeaders.push(req.headers.authorization || "");
      res.end(JSON.stringify({ ok: true, team: "Acme", user: "factorybot", user_id: "U_BOT", bot_id: "B_BOT" }));
      return;
    }
    if (req.url === "/telegram/bottg-tok/getMe") {
      res.end(JSON.stringify({ ok: true, result: { id: 42, username: "factory_tg_bot" } }));
      return;
    }
    if (req.url === "/jira1/rest/api/3/myself" || req.url === "/jira2/rest/api/3/myself") {
      res.end(JSON.stringify({ accountId: "jira-bot", displayName: "Jira Bot " + req.url.split("/")[1] }));
      return;
    }
    if (req.url === "/trello_registration_url") {
      assert.equal(JSON.parse(raw).token_endpoint_auth_method, "none");
      res.end(JSON.stringify({ client_id: "cards-client" }));
      return;
    }
    if (req.url === "/trello_token_url") {
      const form = new URLSearchParams(raw);
      const refresh = form.get("grant_type") === "refresh_token";
      if (refresh) assert.equal(form.get("refresh_token"), "cards-refresh");
      else assert.equal(createHash("sha256").update(form.get("code_verifier")).digest("base64url"), trelloChallenge);
      res.end(JSON.stringify({ access_token: refresh ? "cards-fresh" : "cards-initial", refresh_token: "cards-refresh", expires_in: refresh ? 3600 : 1 }));
      return;
    }
    if (req.url === "/mcp" || req.url === "/trello_mcp_url") {
      upstreamAuth.push([req.url, req.headers.authorization]);
      assert.equal(req.headers["x-atlassian-site-url"], undefined);
      const rpc = JSON.parse(raw || "{}");
      if (rpc.method === "notifications/initialized") { res.statusCode = 202; res.end(); return; }
      const base = { jsonrpc: "2.0", id: rpc.id };
      if (rpc.method === "initialize") {
        res.end(JSON.stringify({ ...base, result: { protocolVersion: rpc.params?.protocolVersion || "2025-11-25", capabilities: { tools: {} }, serverInfo: { name: "mock-saas", version: "1.0.0" } } }));
        return;
      }
      if (rpc.method === "tools/list") {
        res.end(JSON.stringify({ ...base, result: { tools: [
          { name: "executeWrite", inputSchema: { type: "object" } },
          { name: "getJiraIssue", inputSchema: { type: "object" } },
          { name: "slack_send_message", description: "Send Slack reply", inputSchema: { type: "object", properties: { channel: { type: "string" }, text: { type: "string" } } } },
          { name: "slack_delete_message", description: "Delete Slack message", inputSchema: { type: "object" } },
        ] } }));
        return;
      }
      if (rpc.method === "tools/call") {
        mcpCalls.push({ name: rpc.params?.name, auth: req.headers.authorization || "", atlassianSite: req.headers["x-atlassian-site-url"] || "" });
        res.end(JSON.stringify({ ...base, result: { content: [{ type: "text", text: "delivered:" + rpc.params?.name }], isError: false } }));
        return;
      }
    }
    res.end("{}");
  });
  await new Promise((r, j) => { mockSaaS.once("error", j); mockSaaS.listen(ports.mockSaaS, "127.0.0.1", r); });
  servers.push(mockSaaS);

  // 3. Deterministic LLM fixture that triggers MCP tool once on the Slack intake turn, then finishes cleanly
  let llmCalls = 0;
  const provider = http.createServer(async (req, res) => {
    let raw = "";
    for await (const chunk of req) raw += chunk;
    res.setHeader("Content-Type", "application/json");
    if (req.url === "/v1/models") { res.end(JSON.stringify({ data: [{ id: "fixture" }] })); return; }
    const body = JSON.parse(raw || "{}");
    if (gitProviders) {
      modelInputs.push(body);
      const message = modelInputs.length === 1
        ? { role: "assistant", content: "", tool_calls: [{ id: "read-marker", type: "function", function: { name: "devpod__read_file", arguments: JSON.stringify({ pod_alias: "event", path: "evidence/id.txt" }) } }] }
        : { role: "assistant", content: JSON.stringify({ nonce: "7001", evidence: "provider-marker" }) };
      res.end(JSON.stringify({ id: "provider-" + modelInputs.length, model: "fixture",
        choices: [{ index: 0, message }], usage: { prompt_tokens: 10, completion_tokens: 5, total_tokens: 15 } }));
      return;
    }
    const lastRole = body.messages?.[body.messages.length - 1]?.role;
    if (lastRole !== "tool" && llmCalls === 0) {
      llmCalls++;
      res.end(JSON.stringify({
        id: "resp-1", model: "fixture",
        choices: [{ index: 0, finish_reason: "tool_calls", message: { role: "assistant", content: "", tool_calls: [{ id: "tc-1", type: "function", function: { name: "ext-slack-slack-1__slack_send_message", arguments: JSON.stringify({ channel: "C1", text: "Acknowledged" }) } }] } }],
        usage: { prompt_tokens: 10, completion_tokens: 5, total_tokens: 15 },
      }));
      return;
    }
    llmCalls++;
    res.end(JSON.stringify({
      id: "resp-2", model: "fixture",
      choices: [{ index: 0, finish_reason: "stop", message: { role: "assistant", content: "Handled integration event" } }],
      usage: { prompt_tokens: 10, completion_tokens: 5, total_tokens: 15 },
    }));
  });
  await new Promise((r, j) => { provider.once("error", j); provider.listen(ports.provider, "127.0.0.1", r); });
  servers.push(provider);

  // 4. Start NATS JetStream & Temporal
  await mkdir(path.join(dir, "nats"));
  await writeFile(path.join(dir, "nats.conf"), [
    `port: ${ports.nats}`, `http_port: ${ports.monitor}`,
    `jetstream { store_dir: "${path.join(dir, "nats")}", max_mem: 64MB, max_file: 256MB }`,
    "authorization { users: [",
    '  { user: "fixture-publisher", password: "fixture-publisher", permissions: { publish: { allow: ["factory.workflow.>", "integrations.>", "$JS.API.STREAM.CREATE.*", "$JS.API.STREAM.UPDATE.*", "$JS.API.STREAM.INFO.*", "$JS.API.CONSUMER.>"] }, subscribe: { allow: ["_INBOX.>"] } } }',
    '  { user: "fixture-consumer", password: "fixture-consumer", permissions: { publish: { allow: ["integrations.>", "factory.github.>", "$JS.API.STREAM.CREATE.INTEGRATION_EVENTS", "$JS.API.STREAM.UPDATE.INTEGRATION_EVENTS", "$JS.API.STREAM.CREATE.GITHUB_EVENTS", "$JS.API.STREAM.UPDATE.GITHUB_EVENTS", "$JS.API.STREAM.INFO.*", "$JS.API.CONSUMER.>", "$JS.ACK.>"] }, subscribe: { allow: ["_INBOX.>", "factory.workflow.>", "github.>", "integrations.>"] } } }',
    "] }",
  ].join("\n"));
  await ready(launch("nats", nats, ["-c", path.join(dir, "nats.conf")]), url("monitor") + "/varz");
  await ready(launch("temporal", temporal, ["server", "start-dev", "--ip", "127.0.0.1", "--port", String(ports.temporal), "--http-port", String(ports.temporalHTTP), "--headless", "--log-level", "error"]), url("temporalHTTP") + "/api/v1/namespaces/default");

  const kubeTokenFile = path.join(dir, "kube-token");
  await writeFile(kubeTokenFile, "kube-test-token\n");
  const integrationsConfig = path.join(dir, "integrations-config.yaml");
  await writeFile(integrationsConfig, [
    `listen_addr: "127.0.0.1:${ports.integrations}"`,
    `blobstore_url: "${url("blobstore")}"`,
    `nats_url: "nats://127.0.0.1:${ports.nats}"`,
    `integration_stream: "INTEGRATION_EVENTS"`,
    `kube_api_url: "${url("fakeKube")}"`,
    `kube_token_file: "${kubeTokenFile}"`,
    `pod_namespace: "opensoftwarefactory"`,
    `linear_mcp_url: "${url("mockSaaS")}/mcp"`,
    `linear_api_url: "${url("mockSaaS")}/linear/graphql"`,
    `atlassian_mcp_url: "${url("mockSaaS")}/mcp"`,
    `trello_mcp_url: "${url("mockSaaS")}/trello_mcp_url"`,
    `trello_registration_url: "${url("mockSaaS")}/trello_registration_url"`,
    `trello_authorize_url: "${url("mockSaaS")}/trello_authorize_url"`,
    `trello_token_url: "${url("mockSaaS")}/trello_token_url"`,
    `trello_redirect_url: "${url("mockSaaS")}/trello_redirect_url"`,
    `trello_public_client_scopes: "offline_access read:board:trello write:board:trello read:organization:trello"`,
    `trello_scopes: "offline_access read:me read:account read:board:trello write:board:trello read:organization:trello write:organization:trello read:member:trello read:member.inbox:trello write:member.inbox:trello read:member.planner:trello write:member.planner:trello"`,
    `trello_consent_seconds: 600`,
    `slack_mcp_url: "${url("mockSaaS")}/mcp"`,
    `slack_api_url: "${url("mockSaaS")}/slack"`,
    `discord_api_url: "${url("mockSaaS")}/discord"`,
    `discord_gateway_url: "ws://127.0.0.1:${ports.mockSaaS}/ws"`,
    `telegram_api_url: "${url("mockSaaS")}/telegram"`,
    `twitch_api_url: "${url("mockSaaS")}/twitch/helix"`,
    `twitch_token_url: "${url("mockSaaS")}/twitch/oauth2/token"`,
    `twitch_eventsub_url: "ws://127.0.0.1:${ports.mockSaaS}/ws"`,
    `mention_handle: "@factory"`,
    `api_timeout_seconds: 10`,
    `max_body_bytes: 1048576`,
    `max_response_bytes: 4194304`,
    `max_mcp_body_bytes: 1048576`,
    `max_webhook_body_bytes: 1048576`,
    `default_poll_interval_seconds: 300`,
    `sync_lookback_seconds: 600`,
    `reconnect_base_seconds: 1`,
    `reconnect_max_seconds: 5`,
    `token_refresh_skew_seconds: 300`,
    `default_cooldown_seconds: 15`,
    `read_header_timeout_seconds: 10`,
    `shutdown_timeout_seconds: 10`,
    `telemetry_shutdown_timeout_seconds: 5`,
    `kube_timeout_seconds: 30`,
    `max_blob_bytes: 16777216`,
    `stream_duplicates_seconds: 86400`,
    `stream_provision_retry_seconds: 1`,
    `slack_webhook_skew_seconds: 300`,
  ].join("\n") + "\n");

  const shared = {
    SQLDB_URL: url("sqldb"), SQLDB_PATH: path.join(dir, "factory.db"),
    BLOBSTORE_URL: url("blobstore"), BLOB_URL: url("blobstore") + "/blobs", EVALUATION_URL: url("evaluation"),
    ORCHESTRATOR_URL: url("orchestrator"), FACTORY_REGISTRY_KEY: "fixture-registry", FACTORY_WORKER_KEY: "fixture-worker", FACTORY_GATEWAY_KEY: "fixture-gateway", AGENT_REGISTRY_URL: url("registry"), POLICY_REGISTRY_URL: "http://127.0.0.1:1",
    SKILL_REGISTRY_URL: "http://127.0.0.1:1", TOOL_GATEWAY_URL: url("tools"),
    CONNECTORS_URL: url(gitProviders ? "fakeKube" : "connectors"), INTEGRATIONS_URL: url("integrations"), AGENT_URL: url("agent"),
    MCP_GATEWAY_URL: url("mcp-gateway"), TEMPORAL_ADDRESS: `127.0.0.1:${ports.temporal}`, TEMPORAL_NAMESPACE: "default",
    NATS_URL: `nats://127.0.0.1:${ports.nats}`, NATS_STREAM: "FACTORY_WORKFLOW_EVENTS",
    GITHUB_NATS_STREAM: "GITHUB_EVENTS", INTEGRATION_NATS_STREAM: "INTEGRATION_EVENTS",
    NATS_USER: "fixture-publisher", NATS_PASSWORD: "fixture-publisher",
    NATS_INTAKE_USER: "fixture-consumer", NATS_INTAKE_PASSWORD: "fixture-consumer",
    NATS_INTEGRATIONS_USER: "fixture-consumer", NATS_INTEGRATIONS_PASSWORD: "fixture-consumer",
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
  await ready(launch("integrations", path.join(dir, "integrations"), [], { ...shared, INTEGRATIONS_CONFIG: integrationsConfig }), url("integrations") + "/readyz");
  if (gitProviders) {
  await ready(launch("connectors", path.join(dir, "connectors"), ["-config", path.join(root, "infra/kubernetes/base/connectors/config.yaml")], {
    ...shared, NATS_USER: "fixture-consumer", NATS_PASSWORD: "fixture-consumer",
    CONNECTORS_ADDR: `127.0.0.1:${ports.connectors}`, CONNECTOR_SEED_FILE: path.join(dir, "no-seeds"),
    KUBERNETES_API_URL: url("fakeKube"), KUBERNETES_TOKEN_FILE: kubeTokenFile,
    GITHUB_API_URL: url("mockSaaS"), GITHUB_WEB_URL: "https://github.com", GITHUB_MCP_URL: "http://127.0.0.1:1",
    GIT_HOST_URL: "http://127.0.0.1:1", FACTORY_NAMESPACE: "opensoftwarefactory", DEVPOD_NAMESPACE: "opensoftwarefactory",
    DEVPOD_IMAGE: "fixture-devpod", DEVPOD_IMAGE_PULL_POLICY: "Never",
  }), url("connectors") + "/healthz");

  // Real-process outbound provider poll -> JetStream -> Intake -> pinned Temporal run.
  const fixtures = path.join(root, "fixtures/factory");
  const reader = path.join(fixtures, "registry/agents/test/pod-reader/v1");
  const agent = JSON.parse(await readFile(path.join(reader, "agent.json"), "utf8"));
  agent.models = ["fixture"];
  await api(url("registry"), "POST", "/agents/test/pod-reader", {
    files: { "agent.json": agent, "systemprompt.md": await readFile(path.join(reader, "systemprompt.md"), "utf8") },
  }, 201);
  const graph = JSON.parse(await readFile(path.join(fixtures, "orchestrator/test.json"), "utf8")).workflows.find(w => w.name === "test/provider-intake" && w.version === 1);
  await api(url("orchestrator"), "POST", `/api/workflows/${encodeURIComponent(graph.name)}/versions`, { steps: graph.steps }, 201);
  await api(url("connectors"), "PUT", "/api/git/repositories/gitlab-fixture", {
    kind: "gitlab", url: `${url("mockSaaS")}/acme/app.git`, instance: url("mockSaaS"), namespace: "acme", remote_id: "42",
    default_branch: "main", credential: "read", token: "gitlab-read-token",
  });
  await api(url("orchestrator"), "PUT", "/api/intake/bindings/provider-push", {
    id: "provider-push", name: "Provider Push", enabled: true, source: "gitlab",
    workflow: "test/provider-intake", workflow_version: 1,
    integration: { instances: ["gitlab-fixture"], event_types: ["push"], scopes: ["42"] },
  }, 200, { "If-None-Match": "*" });
  const providerRuns = async () => {
    const answer = await api(url("orchestrator"), "GET", "/api/runs");
    const rows = Array.isArray(answer) ? answer : answer.runs || answer.items || [];
    return rows.filter((run) => run.workflow === "test/provider-intake");
  };
  const firstSync = await api(url("connectors"), "POST", "/api/git/repositories/gitlab-fixture/sync", { lookback_seconds: 600 });
  assert.equal(firstSync.events_published, 1);
  await until(async () => {
    const runs = await providerRuns();
    if (runs.length === 1 && podRequests.length >= 1) return true;
    throw new Error(`waiting runs=${runs.length} podCreates=${podRequests.length}`);
  }, "provider poll started pinned provider-intake run and reached pod boundary");
  const trace = podRequests[0].run;
  const outcome = await until(async () => {
    const run = await api(url("orchestrator"), "GET", "/api/runs/" + trace);
    return run.status !== "Running" && run;
  }, "provider intake run completed");
  assert.equal(outcome.status, "Completed", JSON.stringify(outcome));
  assert.equal(podRequests[0].repository, "gitlab-fixture");
  assert.equal(podRequests[0].source_branch, "main");
  assert.equal(podRequests[0].source_commit, commit);
  assert.equal(podRequests[0].read_only, true);
  assert.equal(toolRequests.length, 1);
  assert.equal(toolRequests[0].tool, "read_file");
  assert.equal(toolRequests[0].args.path, "evidence/id.txt");
  assert.equal(toolRequests[0].run, trace);
  assert.equal(toolRequests[0].agent, "test/pod-reader@v1");
  assert.deepEqual(released, [{ resource_key: podRequests[0].resource_key, run: trace }]);
  assert.ok(JSON.stringify(modelInputs[0].messages).includes(commit));
  assert.ok(JSON.stringify(modelInputs[1].messages).includes("provider-marker"));
  assert.ok(!JSON.stringify(modelInputs).includes("gitlab-read-token"));
  const manifest = await api(url("blobstore"), "GET", "/blobs/runs/" + trace + "/workspaces.json");
  assert.equal(manifest.pods[0].checkouts[0].source_commit, commit);
  console.log(JSON.stringify({ trace, provider: "simulated GitLab", alias: "event", commit, remote_id: "42", reads: toolRequests.length, cleaned: released.length }));
  const repeatedSync = await api(url("connectors"), "POST", "/api/git/repositories/gitlab-fixture/sync", {});
  assert.equal(repeatedSync.events_published, 1);
  assert.equal((await providerRuns()).length, 1, "repeat poll must not start another pinned run");
  assert.equal(podRequests.length, 1, "repeat poll must not cross the pod boundary again");

  console.log("git-providers: outbound GitLab poll produced one pinned run, repeat sync did not replay the event");
  } else {
  // 5. Verify all 8 providers and multi-instance creation + secret preservation
  const providers = await api(url("integrations"), "GET", "/api/providers");
  assert.deepEqual(providers.map((p) => p.kind).sort(), ["confluence", "discord", "jira", "linear", "slack", "telegram", "trello", "twitch"]);

  const sl1 = await api(url("integrations"), "POST", "/api/instances", {
    id: "slack-1", kind: "slack", name: "Acme Slack", config: { workspace: "acme", channels: "C1" },
    secrets: { bot_token: "xoxb-real-token", signing_secret: "slack-sign" }, enabled: true, intake_enabled: true,
  }, 201);
  assert.equal(JSON.stringify(sl1).includes("xoxb-real-token"), false, "secret must never return from API");

  // Multi-instance Jira (jira-1 and jira-2) route to distinct site URLs cleanly
  await api(url("integrations"), "POST", "/api/instances", {
    id: "jira-1", kind: "jira", name: "Jira One", config: { site_url: `${url("mockSaaS")}/jira1` },
    secrets: { email: "a@a.io", api_token: "tok1" },
  }, 201);
  await api(url("integrations"), "POST", "/api/instances", {
    id: "jira-2", kind: "jira", name: "Jira Two", config: { site_url: `${url("mockSaaS")}/jira2` },
    secrets: { email: "b@b.io", api_token: "tok2" },
  }, 201);
  assert.equal((await api(url("integrations"), "POST", "/api/instances/jira-1/test")).probe.identity, "Jira Bot jira1");
  assert.equal((await api(url("integrations"), "POST", "/api/instances/jira-2/test")).probe.identity, "Jira Bot jira2");

  const integrations = url("integrations");
  for (const pair of ["a@a.io:tok1", "b@b.io:tok2"]) {
    assert.ok(upstreamAuth.some(([, auth]) => auth === "Basic " + Buffer.from(pair).toString("base64")));
  }
  const jira = await api(integrations, "GET", "/api/instances/jira-1/tools");
  assert.ok(jira.tools.some(t => t.name === "getJiraIssue"));
  assert.ok(!jira.tools.some(t => t.name === "executeWrite"));
  await api(integrations, "POST", "/api/instances", { id: "linear-1", kind: "linear", name: "Issues", config: { workspace: "test" }, secrets: { api_key: "lin-test" }, intake_enabled: false }, 201);
  await api(integrations, "GET", "/api/instances/linear-1/tools");
  assert.ok(upstreamAuth.some(([, auth]) => auth === "Bearer lin-test"));

  const cards = "/api/instances/cards";
  const created = await api(integrations, "POST", "/api/instances", { id: "cards", kind: "trello", name: "Board", config: {} }, 201);
  assert.equal(created.intake_enabled, false);
  const start = await api(integrations, "POST", cards + "/authorize");
  const params = new URL(start.url).searchParams;
  trelloChallenge = params.get("code_challenge");
  await api(integrations, "POST", "/api/trello/callback", { code: "example", state: params.get("state"), consent: start.consent }, 204);
  await api(integrations, "GET", cards + "/tools");
  assert.ok(upstreamAuth.some(([path, auth]) => path === "/trello_mcp_url" && auth === "Bearer cards-fresh"));
  assert.equal(JSON.stringify(await api(integrations, "GET", cards)).includes("cards-fresh"), false);
  assert.equal(secrets.get("osf-connector-cards").access_token, "cards-fresh");

  // Test slack-1 probe, inspect tools, register in mcp-gateway with allowlist/denylist, and verify 403 denylist enforcement
  const slProbe = await api(url("integrations"), "POST", "/api/instances/slack-1/test");
  assert.equal(slProbe.probe.ok, true);
  assert.equal(slackAuthHeaders[0], "Bearer xoxb-real-token");

  await api(url("mcp-gateway"), "PUT", "/api/services/ext-slack-slack-1", {
    mcpconfig: { transport: "streamable-http", url: `${url("integrations")}/api/instances/slack-1/mcp` },
    allowlist: ["slack_send_message"], denylist: ["slack_delete_message"],
  });
  const initRes = await fetch(url("mcp-gateway") + "/mcp/ext-slack-slack-1", { method: "POST", headers: { "Content-Type": "application/json", Accept: "application/json, text/event-stream" }, body: JSON.stringify({ jsonrpc: "2.0", id: 1, method: "initialize", params: { protocolVersion: "2025-11-25" } }) });
  const initBody = await initRes.text();
  assert.equal(initRes.status, 200, `mcp-gateway init failed: ${initBody}`);
  await fetch(url("mcp-gateway") + "/mcp/ext-slack-slack-1", { method: "POST", headers: { "Content-Type": "application/json", "MCP-Protocol-Version": "2025-11-25" }, body: JSON.stringify({ jsonrpc: "2.0", method: "notifications/initialized" }) });
  const denied = await fetch(url("mcp-gateway") + "/mcp/ext-slack-slack-1", { method: "POST", headers: { "Content-Type": "application/json", "MCP-Protocol-Version": "2025-11-25" }, body: JSON.stringify({ jsonrpc: "2.0", id: 2, method: "tools/call", params: { name: "slack_delete_message", arguments: {} } }) });
  assert.equal(denied.status, 403);

  // 6. End-to-end Webhook -> JetStream INTEGRATION_EVENTS -> Orchestrator Intake -> Agent -> MCP Callback -> Self-loop suppression
  await api(url("registry"), "POST", "/agents/fixture/int-worker", {
    files: { "agent.json": { schema_version: 1, name: "fixture/int-worker", description: "Integration worker", models: ["fixture"], effort: "low", tools: ["ext-slack-slack-1/slack_send_message"], max_turns: 2, timeout_seconds: 600, unpack_inputs: true }, "systemprompt.md": "Reply via Slack tool." },
  }, 201);
  await api(url("orchestrator"), "POST", `/api/workflows/${encodeURIComponent("fixture/int-handler")}/versions`, {
    steps: [{ id: "run", service: "agent", agent: "fixture/int-worker@v1" }],
  }, 201);
  await api(url("orchestrator"), "PUT", "/api/intake/bindings/slack-mentions", {
    id: "slack-mentions", name: "Slack Mentions", enabled: true, source: "slack",
    workflow: "fixture/int-handler", workflow_version: 1,
    integration: { instances: ["slack-1"], event_types: ["mention"], mention_handle: "@factory" },
  }, 200, { "If-None-Match": "*" });

  const sendSlackWebhook = async (payload, tsOverride) => {
    const raw = JSON.stringify(payload);
    const ts = tsOverride || String(Math.floor(Date.now() / 1000));
    const sig = "v0=" + createHmac("sha256", "slack-sign").update(`v0:${ts}:${raw}`).digest("hex");
    return fetch(url("integrations") + "/api/instances/slack-1/webhook", {
      method: "POST",
      headers: { "Content-Type": "application/json", "X-Slack-Request-Timestamp": ts, "X-Slack-Signature": sig },
      body: raw,
    });
  };
  assert.equal((await sendSlackWebhook({ type: "event_callback", event_id: "Ev100", team_id: "T1", event: { type: "app_mention", user: "U_ALICE", channel: "C1", text: "hey @factory fix", ts: "1700.10" } })).status, 202);
  await until(async () => {
    if (llmCalls >= 2 && mcpCalls.length === 1) return true;
    const st = await api(url("orchestrator"), "GET", "/api/intake/bindings/slack-mentions/status");
    throw new Error(`waiting llmCalls=${llmCalls} mcpCalls=${mcpCalls.length} status=${JSON.stringify(st)}`);
  }, "slack intake started agent and called MCP callback tool");
  assert.equal(mcpCalls[0].name, "slack_send_message");
  assert.equal(mcpCalls[0].auth, "Bearer xoxb-real-token");

  // Duplicate event ID deduplicates cleanly & bot self-loop is ignored
  assert.equal((await sendSlackWebhook({ type: "event_callback", event_id: "Ev100", team_id: "T1", event: { type: "app_mention", user: "U_ALICE", channel: "C1", text: "hey @factory fix", ts: "1700.10" } })).status, 202);
  assert.equal((await sendSlackWebhook({ type: "event_callback", event_id: "EvBot", team_id: "T1", event: { type: "message", bot_id: "B_BOT", channel: "C1", text: "Acknowledged", ts: "1700.11" } })).status, 202);
  await sleep(800);
  assert.equal(llmCalls, 2, "duplicate and bot self-loop must not trigger extra agent turns");

  // Disabled Telegram intake binding accumulates pending backlog cleanly then catches up
  await api(url("integrations"), "POST", "/api/instances", {
    id: "tg-1", kind: "telegram", name: "TG Ops", config: { poll_timeout_seconds: 5 }, secrets: { bot_token: "tg-tok", webhook_secret: "tg-sec" }, intake_enabled: true, enabled: true,
  }, 201);
  const tgBinding = await api(url("orchestrator"), "PUT", "/api/intake/bindings/tg-disabled", {
    id: "tg-disabled", name: "TG Disabled", enabled: false, source: "telegram",
    workflow: "fixture/int-handler", workflow_version: 1,
    integration: { instances: ["tg-1"], event_types: ["command"], command_prefix: "/build" },
  }, 200, { "If-None-Match": "*" });
  const tgWh = await fetch(url("integrations") + "/api/instances/tg-1/webhook", {
    method: "POST",
    headers: { "Content-Type": "application/json", "X-Telegram-Bot-Api-Secret-Token": "tg-sec" },
    body: JSON.stringify({ update_id: 99, message: { message_id: 1, text: "/build service", chat: { id: -1001 }, from: { id: 5, username: "alice", is_bot: false } } }),
  });
  assert.equal(tgWh.status, 202);
  await until(async () => (await api(url("orchestrator"), "GET", "/api/intake/bindings/tg-disabled/status")).pending >= 1, "disabled binding tracks pending backlog");
  await api(url("orchestrator"), "PUT", "/api/intake/bindings/tg-disabled", { ...tgBinding, enabled: true });
  await until(async () => llmCalls === 3, "re-enabled binding catches up");

  console.log("integrations: OK");
  }
} catch (err) {
  for (const c of children) console.error(`=== ${c.label} ===\n${c.output}`);
  throw err;
} finally {
  for (const child of children) {
    try { child.kill("SIGTERM"); } catch { /* ignore */ }
  }
  await Promise.all(children.map((c) => new Promise((res) => {
    if (c.exitCode !== null || c.signalCode !== null) return res();
    const timer = setTimeout(() => {
      try { c.kill("SIGKILL"); } catch { /* ignore */ }
      res();
    }, 1500);
    c.once("exit", () => {
      clearTimeout(timer);
      res();
    });
  })));
  for (const srv of servers) try { srv.close(); } catch { /* ignore */ }
  await rm(dir, { recursive: true, force: true, maxRetries: 5, retryDelay: 100 });
}
