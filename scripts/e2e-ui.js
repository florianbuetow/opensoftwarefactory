// End-to-end test of the running factory through the factory UI's API, with the factory's own test
// fixtures only (fixtures/factory: the group "test"). It starts its own runs, checks what the UI
// shows of them, and removes every run it started, also when a check fails. It never touches
// another workflow. preflight fails unless the factory is fully up.
import assert from "node:assert/strict";
import { createHash, createHmac } from "node:crypto";
import { fileURLToPath } from "node:url";
import path from "node:path";

const BASE = process.env.FACTORY_UI || "http://localhost:8082";
const CREATOR = "factory-test";
const workflowsUnderTest = [
  "test/e2e-one-step",
  "test/e2e-waits-for-person",
  "test/team-turn-timeout",
  "test/persistent-shutdown",
  "test/github-issue-to-pr",
  "test/github-pr-review",
  "test/devpod-timeout",
];

// Never start a test that would trigger an operator workflow, even indirectly.
export async function checkTestBindings(call, sources) {
  const bindings = await call("GET", "/api/orchestrator/intake/bindings");
  for (const binding of bindings) {
    if (!binding.enabled || binding.source !== "factory") continue;
    const watched = binding.source_workflows || [];
    if (!watched.length || sources.some(name => watched.includes(name))) {
      throw new Error(`The enabled binding ${binding.name} would start ${binding.workflow} from test runs`);
    }
  }
}

export async function api(method, route, body, base = BASE, extraHeaders = {}) {
  const res = await fetch(`${base}${route}`, {
    method, headers: { "Content-Type": "text/plain", "X-Creator": CREATOR, ...extraHeaders }, body,
  });
  const text = await res.text();
  if (!res.ok) throw new Error(`${method} ${route}: ${res.status} ${text.slice(0, 200)}`);
  return text ? JSON.parse(text) : null;
}

const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms));

// preflight fails, naming what is missing, unless the factory is fully up: the UI answers, every
// deployment has all its replicas ready, and the test fixtures are published.
export async function preflight({ call = api, base = BASE } = {}) {
  try { await call("GET", "/healthz"); }
  catch (e) { throw new Error(`The factory UI at ${base} does not answer (${e.message}): start the factory with just start`); }
  const deployments = (await call("GET", "/api/cluster/deployments")).items || [];
  assert.ok(deployments.length > 0, "The cluster reports no deployments: start the factory with just start");
  const notReady = deployments.filter((d) => (d.status?.readyReplicas || 0) < (d.spec?.replicas ?? 1)).map((d) => `${d.metadata?.name} (${d.status?.readyReplicas || 0}/${d.spec?.replicas ?? 1})`);
  assert.deepEqual(notReady, [], `The factory is not fully up; not ready: ${notReady.join(", ")}`);
  const names = ((await call("GET", "/api/orchestrator/workflows")).workflows || []).map((w) => w.name);
  const missing = workflowsUnderTest.filter((n) => !names.includes(n));
  assert.deepEqual(missing, [], `The test fixtures are not published (${missing.join(", ")}): run just deploy`);
}

// waitFor polls until check returns a value, or fails after timeoutMs with what it saw last.
async function waitFor(what, check, timeoutMs = 180000) {
  const until = Date.now() + timeoutMs;
  let last;
  while (Date.now() < until) {
    try { last = await check(); if (last?.done) return last; } catch (e) { last = e.message; }
    await sleep(2000);
  }
  throw new Error(`${what}: still ${JSON.stringify(last)} after ${timeoutMs / 1000} s`);
}

// sweep removes every run of a test workflow, however it was started (this check, a browser, a
// person), and fails unless none is left: a test never leaves a run behind.
export async function sweep({ call = api, log = console.log } = {}) {
  // An empty store has no runs prefix at all, as after the last run is removed.
  const listRuns = async () => ((await call("GET", "/api/blobs/list/runs").catch((e) => { if (/404/.test(e.message)) return { directories: [] }; throw e; })).directories || []);
  const traces = await listRuns();
  const ofTest = async (trace) => {
    try { return String((await call("GET", `/api/blobs/blobs/runs/${trace}/run.json`))?.workflow || "").startsWith("test/"); } catch { return false; }
  };
  const found = [];
  for (const trace of traces) if (await ofTest(trace)) found.push(trace);
  for (const trace of found) { await call("DELETE", `/api/orchestrator/runs/${trace}`); log(`removed ${trace}`); }
  const left = [];
  for (const trace of await listRuns()) if (await ofTest(trace)) left.push(trace);
  assert.deepEqual(left, [], `test runs are left behind: ${left.join(", ")}`);
  const sessions = ((await call("GET", "/api/orchestrator/sessions")).sessions || []).filter((s) => found.some((t) => String(s.session || "").includes(`/${t}/`)));
  assert.deepEqual(sessions, [], "a removed test run still has a waiting session");
  return found;
}

// mcpTools lists the tools of one namespace/service through tool-gateway or mcp-gateway, the way
// the Tools page and the agent editor do: initialize, tools/list, then the session is closed.
export async function mcpTools(service, base = BASE, gateway = "tool-gateway") {
  const url = `${base}/api/${gateway}/mcp/${encodeURIComponent(service)}`, version = "2025-11-25";
  const headers = (session) => ({ "Content-Type": "application/json", Accept: "application/json, text/event-stream", "MCP-Protocol-Version": version, ...(session ? { "Mcp-Session-Id": session } : {}) });
  const rpc = async (id, method, params, session) => {
    const res = await fetch(url, { method: "POST", headers: headers(session), body: JSON.stringify({ jsonrpc: "2.0", ...(id ? { id } : {}), method, ...(params ? { params } : {}) }) });
    const text = await res.text();
    if (!res.ok) throw new Error(`${service} ${method}: ${res.status} ${text.slice(0, 200)}`);
    if (!id) return { session };
    // An answer is JSON, or an event stream whose data lines hold the JSON message.
    const messages = (res.headers.get("Content-Type") || "").startsWith("text/event-stream")
      ? text.split(/\r?\n/).filter((line) => line.startsWith("data:")).map((line) => JSON.parse(line.slice(5)))
      : [JSON.parse(text)];
    const message = messages.find((m) => m.id === id);
    if (!message || message.error) throw new Error(`${service} ${method}: ${message?.error?.message || "no result"}`);
    return { result: message.result, session: res.headers.get("Mcp-Session-Id") || session };
  };
  const { session } = await rpc(1, "initialize", { protocolVersion: version, capabilities: {}, clientInfo: { name: "factory-e2e", version: "1" } });
  try {
    await rpc(0, "notifications/initialized", undefined, session);
    return (await rpc(2, "tools/list", {}, session)).result?.tools || [];
  } finally {
    if (session) await fetch(url, { method: "DELETE", headers: headers(session) }).catch(() => {});
  }
}

// pages checks, on the running factory and without starting a run, that every page has what it
// shows: its files are served and the requests it sends are answered. A page that only works
// against a stand-in fails here.
export async function pages({ call = api, tools = mcpTools, text = async (route) => (await fetch(`${BASE}${route}`)).text(), log = console.log } = {}) {
  // Tools (Connectors menu): the page is served, the gateway lists its services, and each of the
  // factory's own services answers tools/list with named, described tools.
  const html = await text("/");
  assert.match(html, /id="tab-tools"/, "the Tools page is not in the served index.html: run just update-ui");
  assert.match(html, /src="tools\.js"/, "tools.js is not loaded by the served index.html: run just update-ui");
  assert.match(html, /id="tab-llm-gateway"/, "the LLM Gateway page is not in the served index.html: run just update-ui");
  assert.match(html, /src="llm-gateway\.js"/, "llm-gateway.js is not loaded by the served index.html: run just update-ui");
  assert.match(html, /id="tab-schedules"/, "the Schedules page is not in the served index.html: run just update-ui");
  assert.match(html, /src="schedules\.js"/, "schedules.js is not loaded by the served index.html: run just update-ui");
  assert.match(html, /id="tab-chats"/, "the Chats page is not in the served index.html: run just update-ui");
  assert.match(html, /src="chats\.js"/, "chats.js is not loaded by the served index.html: run just update-ui");
  const appJs = await text("/app.js");
  assert.match(appJs, /name: "Connectors"[^\n]*pages: \[[^\]]*"llm-gateway"/, "the Connectors menu is missing llm-gateway in app.js: run just update-ui");
  assert.match(await text("/llm-gateway.js"), /LLMGatewayLogic/, "llm-gateway.js is not served: run just update-ui");
  const llmProviders = await call("GET", "/api/llm/api/providers");
  assert.ok(Array.isArray(llmProviders?.providers) && llmProviders.providers.length > 0, "the LLM gateway providers endpoint returned no providers");
  assert.ok(!JSON.stringify(llmProviders).includes("sk-or-v1"), "the LLM gateway providers endpoint must never expose tokens");
  const firstProvider = llmProviders.providers[0].name;
  const discovered = await call("GET", `/api/llm/api/providers/${encodeURIComponent(firstProvider)}/models`);
  assert.ok(Array.isArray(discovered?.models), "the LLM gateway provider discovery endpoint did not return models");
  await assert.rejects(
    () => call("PUT", "/api/llm/api/providers/nonexistent-e2e-probe/models", JSON.stringify({ models: {} })),
    /404/,
    "unknown LLM provider selection update must return 404",
  );
  log(`llm-gateway: ${llmProviders.providers.length} providers listed and ${firstProvider} discovery answered`);
  assert.match(appJs, /name: "Automation"[^\n]*pages: \["intake", "schedules", "events"\]/, "the Automation menu is not served in app.js: run just update-ui");
  assert.match(appJs, /name: "Human"[^\n]*pages: \["decisions", "sessions", "chats"\]/, "the Human menu is not served in app.js: run just update-ui");
  assert.match(appJs, /name: "intake", title: "Triggers"/, "Triggers menu rename is not served in app.js: run just update-ui");
  assert.match(appJs, /name: "events", title: "Eventlog"/, "Eventlog menu rename is not served in app.js: run just update-ui");
  assert.match(appJs, /\/api\/orchestrator\/chats/, "chats endpoint polling is not served in app.js: run just update-ui");
  assert.match(await text("/chats.js"), /tabs\.chats\s*=|refreshChats/, "chats.js is not served: run just update-ui");
  assert.match(await text("/style.css"), /\.badge-chats/, "orange .badge-chats CSS is not served: run just update-ui");
  const chats = await call("GET", "/api/orchestrator/chats");
  assert.ok(typeof chats?.unread_total === "number" && Array.isArray(chats?.chats), "the chats endpoint did not return unread_total and chats");
  const schedules = (await call("GET", "/api/orchestrator/schedules")).schedules;
  assert.ok(Array.isArray(schedules), "the schedules endpoint did not return a schedules list");
  const preview = await call("POST", "/api/orchestrator/schedules/preview", JSON.stringify({ cron: "0 9 * * *", timezone: "Europe/Amsterdam", count: 3 }));
  assert.equal((preview.next || []).length, 3, "the schedule preview did not return 3 timestamps");
  // System Diagram (Main menu): titled by its name, drawn by the page itself from the stored
  // source, in which the LLM gateway reaches its LLM providers.
  assert.match(html, /id="tab-system-diagram"[\s\S]*?<h2>System Diagram<\/h2>/, "the System Diagram page is not titled System Diagram: run just update-ui");
  assert.match(await text("/system-diagram.js"), /SystemDiagramLogic/, "the served system-diagram.js does not draw the diagram itself: run just update-ui");
  const diagram = await text("/system-diagram.mmd");
  assert.match(diagram, /subgraph providers\[LLM providers\]/, "the diagram source has no LLM providers group");
  assert.match(diagram, /^\s*llm --> \w+$/m, "the diagram source connects the LLM gateway to no provider");
  log("system diagram: served with its LLM providers");
  const namespaces = (await call("GET", "/api/tool-gateway/api/namespaces")).namespaces || [];
  for (const namespace of ["devpod", "factory", "skills"]) {
    assert.ok(namespaces.includes(namespace), `the tool gateway does not list the namespace ${namespace}`);
    const listed = await tools(namespace);
    assert.ok(listed.length > 0, `the tool namespace ${namespace} lists no tools`);
    for (const tool of listed) assert.ok(tool.name && tool.description, `a tool of ${namespace} has no name or description: ${JSON.stringify(tool).slice(0, 120)}`);
    if (namespace === "factory") {
      const names = new Set(listed.map((t) => t.name));
      for (const want of ["list_channels", "send_message", "pull_messages", "finish_team", "shutdown_run", "stop_devpod"]) {
        assert.ok(names.has(want), `factory tool ${want} is missing from tool-gateway: run just update`);
      }
      assert.ok(!names.has("read_messages"), "legacy read_messages should be replaced by pull_messages");
    }
    log(`tools: ${namespace} lists ${listed.length}`);
  }
  const mcpServices = (await call("GET", "/api/mcp-gateway/api/services")).services;
  assert.ok(Array.isArray(mcpServices), "the MCP gateway did not return a services list");
  for (const builtin of ["devpod", "factory", "skills"]) {
    assert.ok(!mcpServices.some((s) => (typeof s === "string" ? s : s.name) === builtin), `the MCP gateway should not list built-in namespace ${builtin}`);
  }
  // MCP Gateway: register a disposable service pointing at a live MCP endpoint, verify unfiltered
  // upstream tool visibility + allow/deny status + filtered tools/list, then remove it.
  const probeService = "e2e-mcp-probe";
  await call("PUT", `/api/mcp-gateway/api/services/${probeService}`, JSON.stringify({
    mcpconfig: { transport: "streamable-http", url: "http://tool-gateway:8080/mcp/skills" },
    allowlist: ["read_skill"],
    denylist: [],
  }));
  try {
    const upstream = (await call("GET", `/api/mcp-gateway/api/services/${probeService}/tools`)).tools || [];
    const byName = Object.fromEntries(upstream.map((t) => [t.name, t.status]));
    assert.equal(byName.read_skill, "allowed", `expected read_skill allowed, got ${JSON.stringify(byName)}`);
    assert.equal(byName.run_skill_script, "unlisted", `expected run_skill_script unlisted, got ${JSON.stringify(byName)}`);
    const filtered = await tools(probeService, BASE, "mcp-gateway");
    assert.deepEqual(filtered.map((t) => t.name), ["read_skill"], "MCP gateway tools/list must return only allowed tools");
    await call("PUT", `/api/mcp-gateway/api/services/${probeService}`, JSON.stringify({
      mcpconfig: { transport: "streamable-http", url: "http://tool-gateway:8080/mcp/skills" },
      allowlist: ["read_skill"],
      denylist: ["read_skill"],
    }));
    const deniedUpstream = (await call("GET", `/api/mcp-gateway/api/services/${probeService}/tools`)).tools || [];
    const deniedByName = Object.fromEntries(deniedUpstream.map((t) => [t.name, t.status]));
    assert.equal(deniedByName.read_skill, "denied", `expected read_skill denied, got ${JSON.stringify(deniedByName)}`);
    const deniedFiltered = await tools(probeService, BASE, "mcp-gateway");
    assert.deepEqual(deniedFiltered, [], "denylist must override allowlist on MCP gateway tools/list");
    log("mcp-gateway: unfiltered upstream discovery and allow/deny gating verified live");
  } finally {
    await call("DELETE", `/api/mcp-gateway/api/services/${probeService}`).catch(() => {});
  }
  // GitHub Connector & MCP: verify UI bundles, GitHub status, github-mcp allow/deny gating, and GitHub Intake binding lifecycle.
  assert.match(await text("/connectors.js"), /Sync now/, "connectors.js is missing GitHub sync controls: run just update-ui");
  assert.match(await text("/intake.js"), /GITHUB_EVENTS/, "intake.js is missing GitHub trigger support: run just update-ui");
  assert.match(await text("/workflows.js"), /\{event\.repository\}/, "workflows.js is missing event DevPod templates: run just update-ui");
  const ghStatus = await call("GET", "/api/connectors/git/github/status");
  assert.equal(typeof ghStatus?.configured, "boolean", "GitHub status endpoint must report configured flag");
  const ghRepos = await call("GET", "/api/connectors/git/repositories");
  assert.ok(Array.isArray(ghRepos), "connectors repositories endpoint must return a list");
  const probeRepo = ghRepos.find((r) => r.name)?.name || "claims-build";
  const ghBinding = await call("POST", "/api/orchestrator/intake/bindings", JSON.stringify({
    name: "E2E GitHub probe",
    source: "github",
    workflow: "test/github-issue-to-pr",
    workflow_version: 2,
    enabled: false,
    github: { repositories: [probeRepo], event_types: ["mention.factory"] },
  }));
  assert.ok(ghBinding?.id, "GitHub Intake binding creation did not return an id");
  try {
    const bindingStatus = await call("GET", `/api/orchestrator/intake/bindings/${encodeURIComponent(ghBinding.id)}/status`);
    assert.equal(typeof bindingStatus?.pending, "number", "GitHub Intake binding status must return JetStream pending count");
  } finally {
    await call("DELETE", `/api/orchestrator/intake/bindings/${encodeURIComponent(ghBinding.id)}`).catch(() => {});
  }
  const ghMcpService = "e2e-github-mcp-probe";
  await call("PUT", `/api/mcp-gateway/api/services/${ghMcpService}`, JSON.stringify({
    mcpconfig: {
      transport: "streamable-http",
      url: "http://github-mcp:8082/mcp",
      headers: { Authorization: "Bearer ghs_e2e_probe_000000000000000000000000" },
    },
    allowlist: ["issue_read"],
    denylist: ["merge_pull_request", "delete_file"],
  }));
  try {
    const upstream = (await call("GET", `/api/mcp-gateway/api/services/${ghMcpService}/tools`)).tools || [];
    const byName = Object.fromEntries(upstream.map((t) => [t.name, t.status]));
    assert.equal(byName.issue_read, "allowed", `expected github-mcp issue_read allowed, got ${JSON.stringify(byName)}`);
    assert.equal(byName.pull_request_read, "unlisted", `expected github-mcp pull_request_read unlisted, got ${JSON.stringify(byName)}`);
    assert.equal(byName.merge_pull_request, "denied", `expected github-mcp merge_pull_request denied, got ${JSON.stringify(byName)}`);
    assert.equal(byName.delete_file, "denied", `expected github-mcp delete_file denied, got ${JSON.stringify(byName)}`);
    const filtered = await tools(ghMcpService, BASE, "mcp-gateway");
    assert.deepEqual(filtered.map((t) => t.name), ["issue_read"], "MCP gateway tools/list must expose only allowed github-mcp tools");
    log("github-mcp: live github-mcp tool discovery and allow/deny gating verified");
  } finally {
    await call("DELETE", `/api/mcp-gateway/api/services/${ghMcpService}`).catch(() => {});
  }

  // External Integrations: verify 8 provider schemas, instance lifecycle without secret leakage, native MCP tools/list, gateway registration, and Intake binding creation.
  assert.match(await text("/connectors.js"), /EXTERNAL_KINDS/, "connectors.js is missing external connector kinds: run just update-ui");
  assert.match(await text("/intake.js"), /INTEGRATION_EVENTS/, "intake.js is missing external connector triggers: run just update-ui");
  const intProviders = await call("GET", "/api/integrations/providers");
  assert.deepEqual(intProviders.map((p) => p.kind).sort(), ["confluence", "discord", "jira", "linear", "slack", "telegram", "trello", "twitch"]);
  for (const kind of ["jira", "confluence", "linear", "trello"]) {
    const provider = intProviders.find(p => p.kind === kind);
    assert.equal(provider.mode, "proxy");
    assert.ok(!(provider.config_fields || []).some(f => f.name === "mcp_url"));
  }
  const trello = intProviders.find(p => p.kind === "trello");
  assert.deepEqual(trello.allowlist, []);
  const cards = "e2e-trello-" + Date.now();
  const createdCards = await call("POST", "/api/integrations/instances", JSON.stringify({ id: cards, kind: "trello", name: "E2E Trello", config: {} }));
  try {
    assert.equal(createdCards.intake_enabled, false);
    await assert.rejects(() => call("GET", "/api/integrations/instances/" + cards + "/tools"), /missing Trello OAuth authorization/);
  } finally {
    await call("DELETE", "/api/integrations/instances/" + cards);
  }
  const probeConnId = "e2e-tg-probe";
  await call("DELETE", `/api/integrations/instances/${probeConnId}`).catch(() => {});
  const createdConn = await call("POST", "/api/integrations/instances", JSON.stringify({
    id: probeConnId, kind: "telegram", name: "E2E Telegram Probe", config: { poll_timeout_seconds: 5 },
    secrets: { bot_token: "000000:e2e-secret-token", webhook_secret: "e2e-wh-sec" }, enabled: true, intake_enabled: false,
  }));
  try {
    assert.ok(createdConn?.revision, "created connector instance must return ETag revision");
    assert.equal(JSON.stringify(createdConn).includes("e2e-secret-token"), false, "connector API must never expose secrets");
    const toolsRes = await call("GET", `/api/integrations/instances/${probeConnId}/tools`);
    assert.equal(toolsRes?.mode, "native");
    assert.ok(toolsRes.tools.some((t) => t.name === "telegram_send_message"));
    const intGatewaySvc = "e2e-ext-telegram-probe";
    await call("PUT", `/api/mcp-gateway/api/services/${intGatewaySvc}`, JSON.stringify({
      mcpconfig: { transport: "streamable-http", url: `http://integrations:8080/api/instances/${probeConnId}/mcp` },
      allowlist: ["telegram_send_message"], denylist: ["telegram_edit_message"],
    }));
    try {
      const filteredTools = await tools(intGatewaySvc, BASE, "mcp-gateway");
      assert.deepEqual(filteredTools.map((t) => t.name), ["telegram_send_message"]);
    } finally {
      await call("DELETE", `/api/mcp-gateway/api/services/${intGatewaySvc}`).catch(() => {});
    }
    const slackBinding = await call("POST", "/api/orchestrator/intake/bindings", JSON.stringify({
      name: "E2E Slack probe", source: "slack", workflow: "test/e2e-one-step", workflow_version: 2, enabled: false,
      integration: { instances: [probeConnId], event_types: ["mention"] },
    }));
    assert.ok(slackBinding?.id, "Integration Intake binding creation did not return an id");
    try {
      const st = await call("GET", `/api/orchestrator/intake/bindings/${encodeURIComponent(slackBinding.id)}/status`);
      assert.equal(typeof st?.pending, "number");
    } finally {
      await call("DELETE", `/api/orchestrator/intake/bindings/${encodeURIComponent(slackBinding.id)}`).catch(() => {});
    }
    log("integrations: 8 providers, secret isolation, native MCP gateway gating, and Intake binding lifecycle verified");
  } finally {
    await call("DELETE", `/api/integrations/instances/${probeConnId}`).catch(() => {});
  }
  // Runs: the trace of an event is read from the telemetry store; a trace that is not there is
  // an empty answer, never an error.
  const hourAgo = new Date(Date.now() - 3600000).toISOString(), nowISO = new Date().toISOString();
  const timed = await call("GET", `/api/observability/spans?${new URLSearchParams({ trace_id: "0".repeat(32), start: hourAgo, end: nowISO })}`);
  assert.ok(Array.isArray(timed?.spans), "the trace search of a run's own time returned no span list");
  log("runs: the trace search of a run's own time answers");
  // Prices and Metrics: the price table and one series of the last day.
  const prices = await call("GET", "/api/evaluations/prices");
  assert.ok(Array.isArray(prices) || Array.isArray(prices?.prices) || Array.isArray(prices?.items), "the price list is not a list");
  const to = new Date(), from = new Date(+to - 86400000);
  const series = await call("GET", `/api/evaluations/series?${new URLSearchParams({ metric: "duration_ms", group_by: "workflow", from: from.toISOString(), to: to.toISOString() })}`);
  assert.ok(Array.isArray(series?.series), "the runtime series has no series list");
  log("metrics: prices and the runtime series answer");
  // Dev Pods and Events: the lists and default timeout config these pages open with.
  const podCfg = await call("GET", "/api/connectors/devpods/config");
  assert.ok(Number.isInteger(podCfg?.default_timeout_seconds) && podCfg.default_timeout_seconds > 0, "devpods/config missing positive default_timeout_seconds");
  assert.ok(["since_last_usage", "after_start"].includes(podCfg?.default_timeout_mode), `devpods/config invalid default_timeout_mode: ${podCfg?.default_timeout_mode}`);
  assert.match(await text("/connectors.js"), /Timeout \(minutes\)/, "connectors.js is missing dev pod timeout controls: run just update-ui");
  assert.match(await text("/workflows.js"), /timeout_seconds/, "workflows.js is missing dev pod timeout fields: run just update-ui");
  const pods = await call("GET", "/api/connectors/devpods");
  assert.ok(Array.isArray(pods) || Array.isArray(pods?.devpods), "the dev pod list is not a list");
  const viewer = await call("POST", "/api/connectors/events/sessions", JSON.stringify({ query: "" }));
  const id = viewer?.id || viewer?.session_id;
  assert.ok(id, "the event viewer opened no session");
  try { assert.ok(Array.isArray((await call("GET", `/api/connectors/events/sessions/${encodeURIComponent(id)}?limit=10`)).events), "the event viewer returned no event list"); }
  finally { await call("DELETE", `/api/connectors/events/sessions/${encodeURIComponent(id)}`).catch(() => {}); }
  log("dev pods and events answer");
}

export async function run({ call = api, log = console.log } = {}) {
  await checkTestBindings(call, workflowsUnderTest);
  const started = [];
  let createdPodId = "";
  const start = async (workflow, input) => {
    const r = await call("POST", `/api/orchestrator/workflows/${encodeURIComponent(workflow)}/runs?version=2`, input);
    started.push(r.trace_id);
    log(`started ${workflow}: ${r.trace_id}`);
    return r.trace_id;
  };
  try {
    // The fixtures are there: published by just sync-seeds, never an operator seed.
    const names = ((await call("GET", "/api/orchestrator/workflows")).workflows || []).map((w) => w.name);
    for (const name of workflowsUnderTest) assert.ok(names.includes(name), `${name} is missing: run just deploy to publish the test fixtures`);

    // One agent step: the run completes and stores the step's output.
    const one = await start("test/e2e-one-step", "A cat who reviews pull requests.");
    const done = await waitFor("test/e2e-one-step", async () => {
      const st = await call("GET", `/api/orchestrator/runs/${one}`);
      return { done: st.status !== "Running", status: st.status, artifacts: st.artifacts };
    });
    assert.equal(done.status, "Completed", `test/e2e-one-step ended ${done.status}`);
    const listing = await call("GET", `/api/blobs/list/runs/${one}`);
    assert.ok((listing.objects || []).some((o) => o.id === `runs/${one}/answer`), "the answer step stored its output");
    log("test/e2e-one-step: Completed, answer stored");

    // An interactive step: the run waits for a person, with its session listed as waiting.
    const waits = await start("test/e2e-waits-for-person", "A cat who reviews pull requests.");
    const waiting = await waitFor("test/e2e-waits-for-person", async () => {
      const sessions = (await call("GET", "/api/orchestrator/sessions")).sessions || [];
      const mine = sessions.find((s) => String(s.session || "").startsWith(`user-sessions/${waits}/`));
      const st = await call("GET", `/api/orchestrator/runs/${waits}`);
      return { done: !!mine || st.status !== "Running", status: st.status, session: mine?.session || "" };
    });
    assert.equal(waiting.status, "Running", `test/e2e-waits-for-person ended ${waiting.status} instead of waiting`);
    assert.equal(waiting.session, `user-sessions/${waits}/talk`, "the talk step waits for a person");
    const answer = await call("GET", `/api/blobs/list/runs/${waits}`);
    assert.ok((answer.objects || []).some((o) => o.id === `runs/${waits}/answer`), "the step before the person finished first");
    log("test/e2e-waits-for-person: waits at talk after answer");

    // Forced shutdown cancels a waiting run cleanly.
    await call("POST", `/api/orchestrator/runs/${waits}/shutdown`, JSON.stringify({ mode: "forced", reason: "e2e forced shutdown check" }));
    const forced = await waitFor("forced shutdown test/e2e-waits-for-person", async () => {
      const st = await call("GET", `/api/orchestrator/runs/${waits}`);
      return { done: st.status !== "Running", status: st.status };
    });
    assert.ok(["Canceled", "Cancelled", "Terminated", "Failed"].includes(forced.status), `forced shutdown ended ${forced.status}`);
    log(`forced shutdown: test/e2e-waits-for-person ended ${forced.status}`);

    // Persistent agent cooperative shutdown stops recurring pings and runs downstream cleanup.
    const persistent = await start("test/persistent-shutdown", "Monitor briefly then wrap up.");
    await waitFor("test/persistent-shutdown watch output", async () => {
      const list = await call("GET", `/api/blobs/list/runs/${persistent}`);
      return { done: (list.objects || []).some((o) => o.id === `runs/${persistent}/watch`) };
    });
    await call("POST", `/api/orchestrator/runs/${persistent}/shutdown`, JSON.stringify({ mode: "cooperative", reason: "e2e cooperative shutdown check" }));
    const coop = await waitFor("test/persistent-shutdown cleanup", async () => {
      const st = await call("GET", `/api/orchestrator/runs/${persistent}`);
      return { done: st.status !== "Running", status: st.status };
    });
    assert.equal(coop.status, "Completed", `cooperative shutdown ended ${coop.status}`);
    const persistentList = await call("GET", `/api/blobs/list/runs/${persistent}`);
    assert.ok((persistentList.objects || []).some((o) => o.id === `runs/${persistent}/cleanup`), "cleanup agent ran after cooperative shutdown");
    log("cooperative shutdown: persistent watcher yielded cleanly to cleanup");

    const timeout = await start("test/team-turn-timeout", "Check the team turn timeout.");
    const failed = await waitFor("test/team-turn-timeout", async () => {
      const st = await call("GET", `/api/orchestrator/runs/${timeout}`);
      return { done: st.status !== "Running", status: st.status };
    });
    assert.equal(failed.status, "Failed", "the test turn must time out");
    const metadata = await call("GET", `/api/blobs/blobs/runs/${timeout}/metadata.json`);
    assert.equal(metadata.failed_step, "review");
    assert.equal(metadata.failed_team_member, "echo");
    assert.equal(metadata.failed_agent, "test/echo@v2");
    log("test/team-turn-timeout: review failed in the turn of test/echo@v2");

    // Scheduled run: create a disabled schedule for test/e2e-one-step, trigger Run now, verify run history & completion.
    const sched = await call("POST", "/api/orchestrator/schedules", JSON.stringify({
      name: "E2E schedule probe",
      enabled: false,
      workflow: "test/e2e-one-step",
      workflow_version: 2,
      cron: "0 0 * * *",
      timezone: "UTC",
      missed_policy: "skip",
      overlap_policy: "skip",
      cooldown: "15m",
      cooldown_from: "start",
      cooldown_scope: "schedule",
      cooldown_include_failed: true,
      input: { mode: "prompt", prompt: "A cat who reviews pull requests." },
    }));
    try {
      const triggered = await call("POST", `/api/orchestrator/schedules/${encodeURIComponent(sched.id)}/run`);
      started.push(triggered.trace_id);
      const schedDone = await waitFor("scheduled test/e2e-one-step", async () => {
        const res = await call("GET", `/api/orchestrator/schedules/${encodeURIComponent(sched.id)}/runs`);
        const match = (res.runs || []).find((r) => r.trace_id === triggered.trace_id);
        return match && match.status !== "Running" ? { done: true, status: match.status } : { done: false, status: match?.status || "" };
      });
      assert.equal(schedDone.status, "Completed", `scheduled test/e2e-one-step ended ${schedDone.status}`);
      log(`scheduler: Run now completed (${triggered.trace_id})`);
    } finally {
      await call("DELETE", `/api/orchestrator/schedules/${encodeURIComponent(sched.id)}`).catch(() => {});
    }

    // Dynamic DevPod workflows triggered from an event payload ({event.*} templates and read_only mode).
    const repos = await call("GET", "/api/connectors/git/repositories");
    const repo = (repos || []).find((r) => r.name === "claims-build") || (repos || []).find((r) => r.name);
    assert.ok(repo?.name, "a connected repository is required for GitHub dynamic DevPod E2E checks");
    const branch = repo.default_branch || "main";
    const startEventWorkflow = async (workflow, eventPayload, expectedArtifact) => {
      const eventId = `e2e-gh-${workflow.replace(/[^a-z0-9]/gi, "-")}-${Date.now()}`;
      const binding = { id: "e2e-github-trigger", revision: "e2e-1", source: "github", workflow, workflow_version: 2 };
      const r = await call("POST", "/api/orchestrator/intake/runs", JSON.stringify({
        binding_id: binding.id,
        binding_revision: binding.revision,
        event_id: eventId,
        workflow,
        workflow_version: 2,
        binding,
        event: eventPayload,
      }));
      started.push(r.trace_id);
      log(`started ${workflow} (intake): ${r.trace_id}`);
      const res = await waitFor(workflow, async () => {
        const st = await call("GET", `/api/orchestrator/runs/${r.trace_id}`);
        return { done: st.status !== "Running", status: st.status };
      });
      assert.equal(res.status, "Completed", `${workflow} ended ${res.status}`);
      const objs = await call("GET", `/api/blobs/list/runs/${r.trace_id}`);
      assert.ok((objs.objects || []).some((o) => o.id === `runs/${r.trace_id}/${expectedArtifact}`), `${workflow} stored ${expectedArtifact}`);
      log(`${workflow}: Completed with DevPod checkout on ${repo.name}:${branch}`);
    };
    await startEventWorkflow("test/github-issue-to-pr", { repository: repo.name, source_branch: branch, issue_number: 1 }, "implement");
    await startEventWorkflow("test/github-pr-review", { repository: repo.name, head_branch: branch, head_sha: "" }, "review");

    // DevPod timeout: after_start expires and automatically deletes the live pod without devpod-stop.
    const timeoutTrace = await start("test/devpod-timeout", "Run briefly and let the dev pod expire.");
    const timeoutDone = await waitFor("test/devpod-timeout", async () => {
      const st = await call("GET", `/api/orchestrator/runs/${timeoutTrace}`);
      return { done: st.status !== "Running", status: st.status };
    });
    assert.equal(timeoutDone.status, "Completed", `test/devpod-timeout ended ${timeoutDone.status}`);
    const podArtifact = await call("GET", `/api/blobs/blobs/runs/${timeoutTrace}/pod`);
    createdPodId = podArtifact?.pod || "";
    assert.ok(createdPodId, "test/devpod-timeout recorded its dev pod id");
    const livePods = await call("GET", "/api/connectors/devpods");
    const livePod = (Array.isArray(livePods) ? livePods : livePods?.devpods || []).find((p) => p.id === createdPodId);
    if (livePod) {
      assert.equal(livePod.timeout_seconds, 15, "devpod recorded timeout_seconds from workflow step");
      assert.equal(livePod.timeout_mode, "after_start", "devpod recorded timeout_mode from workflow step");
    }
    await waitFor("test/devpod-timeout auto-shutdown", async () => {
      const cur = await call("GET", "/api/connectors/devpods");
      const list = Array.isArray(cur) ? cur : cur?.devpods || [];
      return { done: !list.some((p) => p.id === createdPodId), remaining: list.length };
    }, 90000);
    createdPodId = "";
    log("test/devpod-timeout: dev pod auto-shut down after expiry");

    // In-cluster external integration event: Slack signed webhook -> INTEGRATION_EVENTS -> orchestrator Intake -> test/e2e-one-step run + callback metadata.
    const slackIntId = "e2e-slack-intake";
    const slackSecret = "e2e-slack-signing-secret";
    await call("DELETE", `/api/integrations/instances/${slackIntId}`).catch(() => {});
    await call("POST", "/api/integrations/instances", JSON.stringify({
      id: slackIntId,
      kind: "slack",
      name: "E2E Slack Intake",
      config: { workspace: "e2e-ws", channels: "C_E2E" },
      secrets: { bot_token: "xoxb-e2e-dummy", signing_secret: slackSecret },
      enabled: true,
      intake_enabled: true,
    }));
    let intBindingId = "";
    try {
      const binding = await call("POST", "/api/orchestrator/intake/bindings", JSON.stringify({
        name: "E2E Slack Intake Trigger",
        source: "slack",
        workflow: "test/e2e-one-step",
        workflow_version: 2,
        enabled: true,
        integration: { instances: [slackIntId], event_types: ["mention"], scopes: ["C_E2E"] },
      }));
      intBindingId = binding.id;
      const eventId = `e2e-slack-${Date.now()}`;
      const ts = String(Math.floor(Date.now() / 1000));
      const whBody = JSON.stringify({
        type: "event_callback",
        event_id: eventId,
        team_id: "T_E2E",
        event: { type: "app_mention", user: "U_E2E", channel: "C_E2E", text: "hey @factory summarize", ts: `${ts}.1` },
      });
      const sig = `v0=${createHmac("sha256", slackSecret).update(`v0:${ts}:${whBody}`).digest("hex")}`;
      const whRes = await call("POST", `/api/integrations/instances/${slackIntId}/webhook`, whBody, undefined, {
        "Content-Type": "application/json",
        "X-Slack-Request-Timestamp": ts,
        "X-Slack-Signature": sig,
      });
      assert.equal(whRes?.accepted, 1, `slack webhook accepted=${whRes?.accepted}`);

      const claimHash = createHash("sha256").update(JSON.stringify([intBindingId, eventId])).digest("hex");
      const claimed = await waitFor("slack intake claim", async () => {
        const c = await call("GET", `/api/blobs/blobs/intake-claims/${claimHash}.json`);
        return c?.trace_id ? { done: true, trace_id: c.trace_id } : { done: false };
      }, 60000);
      started.push(claimed.trace_id);
      const intDone = await waitFor("slack intake test/e2e-one-step", async () => {
        const st = await call("GET", `/api/orchestrator/runs/${claimed.trace_id}`);
        return { done: st.status !== "Running", status: st.status };
      });
      assert.equal(intDone.status, "Completed", `slack intake test/e2e-one-step ended ${intDone.status}`);
      const intObjs = await call("GET", `/api/blobs/list/runs/${claimed.trace_id}`);
      assert.ok((intObjs.objects || []).some((o) => o.id === `runs/${claimed.trace_id}/answer`), "slack intake run stored its answer");
      const intInput = await call("GET", `/api/blobs/blobs/runs/${claimed.trace_id}/input`);
      assert.equal(intInput?.kind, "slack");
      assert.equal(intInput?.instance_id, slackIntId);
      assert.equal(intInput?.target?.channel_or_chat, "C_E2E");
      log(`integrations intake -> run completed (${claimed.trace_id})`);
    } finally {
      if (intBindingId) {
        await call("DELETE", `/api/orchestrator/intake/bindings/${encodeURIComponent(intBindingId)}`).catch(() => {});
      }
      await call("DELETE", `/api/integrations/instances/${slackIntId}`).catch(() => {});
    }
  } finally {
    if (createdPodId) {
      try { await call("DELETE", `/api/connectors/devpods/${encodeURIComponent(createdPodId)}`); log(`removed pod ${createdPodId}`); }
      catch (e) { log(`could not remove pod ${createdPodId}: ${e.message}`); }
    }
    // Tear down: every run this check started is removed, whatever happened above.
    for (const trace of started) {
      try { await call("DELETE", `/api/orchestrator/runs/${trace}`); log(`removed ${trace}`); }
      catch (e) { log(`could not remove ${trace}: ${e.message}`); }
    }
    // Then every other run of a test workflow, and the proof that none is left.
    await sweep({ call, log });
  }
}

if (process.argv[1] && path.resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  const what = process.argv[2] || "";
  try {
    if (what === "preflight") { await preflight(); console.log("The factory is fully up."); }
    else if (what === "sweep") { await sweep(); console.log("No test run is left."); }
    else if (what === "pages") { await pages(); console.log("Every page has what it shows."); }
    else { await pages(); await run(); console.log("End-to-end UI test passed; no test run is left."); }
  } catch (e) {
    // The reason alone, never a stack trace: it says what is wrong and what to do.
    console.error(`FAIL: ${e.message}`);
    process.exit(1);
  }
}
