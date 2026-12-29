// Read-only live-provider preflight. It uses existing non-disposable repositories and makes
// GET requests only. It never creates projects, branches, requests, hooks, or callbacks.
import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";

const factory = (process.env.FACTORY_UI || "http://localhost:8082").replace(/\/$/, "");
const configPath = process.env.GIT_PROVIDERS_LIVE_CONFIG;
const requested = (process.env.GIT_PROVIDERS_LIVE_TARGETS || "").split(",").map((v) => v.trim()).filter(Boolean);
if (!configPath) throw new Error("GIT_PROVIDERS_LIVE_CONFIG must name an untracked JSON file");
if (!requested.length) throw new Error("GIT_PROVIDERS_LIVE_TARGETS must explicitly select existing targets");
const config = JSON.parse(await readFile(configPath, "utf8"));
assert.equal(config.schema_version, 1);
assert.ok(Array.isArray(config.targets));

async function get(url, headers = {}) {
  const response = await fetch(url, { method: "GET", headers, redirect: "error", signal: AbortSignal.timeout(30000) });
  const body = await response.text();
  assert.equal(response.ok, true, `GET ${new URL(url).origin} failed with ${response.status}: ${body.slice(0, 200)}`);
  return body ? JSON.parse(body) : {};
}

const results = [];
for (const id of requested) {
  const target = config.targets.find((candidate) => candidate.id === id);
  assert.ok(target, `requested target ${id} is missing`);
  for (const field of ["provider", "repository_name", "instance", "namespace", "remote_id", "probe_url", "authorization"]) assert.ok(target[field], `${id}.${field} is required`);
  assert.equal(target.disposable, false, `${id} must explicitly declare disposable:false`);
  const stored = await get(`${factory}/api/connectors/git/repositories/${encodeURIComponent(target.repository_name)}`);
  assert.equal(stored.kind, target.provider);
  assert.equal(stored.instance, target.instance);
  assert.equal(stored.namespace, target.namespace);
  assert.equal(stored.remote_id, target.remote_id);
  assert.equal(new URL(target.probe_url).origin, new URL(target.instance).origin, `${id}.probe_url must stay on the configured provider host`);
  await get(target.probe_url, { Authorization: target.authorization });
  results.push({ id, provider: target.provider, repository: target.repository_name, remote_id: target.remote_id, result: "readable" });
}
console.log(JSON.stringify({ schema_version: 1, mode: "read-only-preflight", results }, null, 2));
