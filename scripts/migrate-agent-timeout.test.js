import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { mkdir, mkdtemp, readFile, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import path from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";

const script = path.join(path.dirname(fileURLToPath(import.meta.url)), "migrate-agent-timeout.js");
const run = (data) => execFileSync(process.execPath, [script, data], { encoding: "utf8" });

async function store(data, id, body, meta) {
  const obj = path.join(data, "objects", id);
  await mkdir(path.dirname(obj), { recursive: true });
  await writeFile(obj, body);
  if (meta !== undefined) {
    const metaFile = path.join(data, "meta", id + ".json");
    await mkdir(path.dirname(metaFile), { recursive: true });
    await writeFile(metaFile, meta);
  }
}

const metaOf = (id, size) => JSON.stringify({ id, size, created: "2026-11-15T10:00:00Z", creator: "seed" });

test("adds timeout_seconds to agent.json and removes timeout from agent workflow steps", async () => {
  const data = await mkdtemp(path.join(tmpdir(), "factory-timeout-migration-"));
  try {
    const agent = '{\n  "schema_version": 1,\n  "name": "ex",\n  "unpack_inputs": true\n}\n';
    const doneAgent = '{\n  "name": "done",\n  "timeout_seconds": 300\n}\n';
    const workflow = JSON.stringify({
      name: "demo",
      version: 1,
      steps: [
        { id: "plan", service: "agent", agent: "ex@v1", timeout: "10m" },
        { id: "run", service: "command", command: "make test", timeout: "5m" },
      ],
    }, null, 2) + "\n";

    await store(data, "agents/ex/v1/agent.json", agent, metaOf("agents/ex/v1/agent.json", Buffer.byteLength(agent)));
    await store(data, "agents/done/v1/agent.json", doneAgent, metaOf("agents/done/v1/agent.json", Buffer.byteLength(doneAgent)));
    await store(data, "workflows/demo/v1/workflow.json", workflow, metaOf("workflows/demo/v1/workflow.json", Buffer.byteLength(workflow)));

    const out = run(data);
    assert.match(out, /agents\/ex\/v1\/agent\.json: added "timeout_seconds": 600/);
    assert.match(out, /workflows\/demo\/v1\/workflow\.json: removed step timeout on 1 agent step\(s\)/);

    const updatedAgent = JSON.parse(await readFile(path.join(data, "objects/agents/ex/v1/agent.json"), "utf8"));
    assert.equal(updatedAgent.timeout_seconds, 600);
    const updatedWorkflow = JSON.parse(await readFile(path.join(data, "objects/workflows/demo/v1/workflow.json"), "utf8"));
    assert.equal("timeout" in updatedWorkflow.steps[0], false);
    assert.equal(updatedWorkflow.steps[1].timeout, "5m");

    const agentMeta = JSON.parse(await readFile(path.join(data, "meta/agents/ex/v1/agent.json.json"), "utf8"));
    assert.equal(agentMeta.size, Buffer.byteLength(await readFile(path.join(data, "objects/agents/ex/v1/agent.json"))));
    const wfMeta = JSON.parse(await readFile(path.join(data, "meta/workflows/demo/v1/workflow.json.json"), "utf8"));
    assert.equal(wfMeta.size, Buffer.byteLength(await readFile(path.join(data, "objects/workflows/demo/v1/workflow.json"))));

    // Idempotent second run.
    assert.match(run(data), /0 files changed, 0 metadata sizes corrected, 3 already up to date/);
  } finally {
    await rm(data, { recursive: true, force: true });
  }
});
