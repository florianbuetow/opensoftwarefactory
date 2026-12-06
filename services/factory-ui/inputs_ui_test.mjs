import assert from "node:assert/strict";
import fs from "node:fs";
import test from "node:test";
import vm from "node:vm";

const source = fs.readFileSync(new URL("web/inputs.js", import.meta.url), "utf8");

// Select Inputs with a remembered text input, so Run again starts a run at once.
function setup({ remembered = { mode: "text", text: "Fix the bug", template: "default" }, blobs = {} } = {}) {
  const calls = [];
  const context = {
    api: async (...args) => { calls.push(args); return { trace_id: "t1", workflow_version: 2 }; },
    loadBlob: async (id) => {
      if (id === "templates/tasks/default.md") return { text: "{{task}}" };
      if (id in blobs) {
        const value = blobs[id];
        if (value instanceof Error) throw value;
        return { text: value };
      }
      throw new Error(`not found: ${id}`);
    },
    creatorHeaders: () => ({ "X-Creator": "ada" }),
    runIndex: { refresh: async () => {} },
    location: { hash: "#workflows/demo" },
    setSaveState() {}, setStatus(message) { context.error = message; },
    document: { dispatchEvent() {} }, CustomEvent: class { constructor(type, init) { Object.assign(this, { type }, init); } },
    localStorage: { getItem: () => JSON.stringify(remembered), setItem() {} },
  };
  vm.runInNewContext(`${source}\nglobalThis.out = Inputs;`, context);
  return { Inputs: context.out, calls, context };
}

const ORIGINAL_RUN = "01a22a215b507df7bdd397b202632937";
const EVENT_RUN = "01a22a2176227f2aae2ece9d89f5bf3a";
const CHAIN_RUN = "01a22a2a6b697787838b39e688e6913b";

function lifecycleEvent(type, traceID, executionID, id) {
  return JSON.stringify({
    id, type, trace_id: traceID, execution_id: executionID, workflow: "test/one-step",
    occurred_at: "2026-11-30T01:45:59.438601011Z", status: type === "workflow.started" ? "started" : "completed",
    schema_version: 1, workflow_version: 1,
  });
}

function history(blobs) {
  const context = {
    loadBlob: async (id) => {
      if (!(id in blobs)) throw new Error(`not found: ${id}`);
      return { text: blobs[id] };
    },
  };
  const exposed = source.replace("  return {\n    open,", "  globalThis.history = { eventInputRun, previousInput, resolve };\n\n  return {\n    open,");
  vm.runInNewContext(exposed, context);
  return context.history;
}

test("a run from the editor names the version on the canvas; without one it runs the newest", async () => {
  const { Inputs, calls } = setup();
  await Inputs.runAgain("team demo", 2);
  assert.equal(calls[0][0], "POST");
  assert.equal(calls[0][1], "/api/orchestrator/workflows/team%20demo/runs?version=2");
  assert.equal(calls[0][2], "Fix the bug");
  assert.deepEqual({ ...calls[0][3] }, { "X-Creator": "ada" });
  await Inputs.runAgain("team demo");
  assert.equal(calls[1][1], "/api/orchestrator/workflows/team%20demo/runs");
  // A grouped name is one part of the path.
  await Inputs.runAgain("ecc/ECC-plan", 3);
  assert.equal(calls[2][1], "/api/orchestrator/workflows/ecc%2FECC-plan/runs?version=3");
});

test("a run is refused while the editor has unsaved edits", async () => {
  const { Inputs, calls, context } = setup();
  Inputs.setBlocker(() => "Needs the workflow saved first: a run uses a saved version");
  await Inputs.runAgain("demo", 3);
  assert.equal(calls.length, 0);
  assert.match(context.error, /saved first/);
});

test("the Text input takes a file from the file dialog or a drop, and only a text file", () => {
  assert.match(source, /textUpload = h\("button", \{ type: "button", title: "[^"]+" \}, icon\("upload"\), " Upload file"\)/);
  assert.match(source, /textUpload\.onclick = \(\) => textPicker\.click\(\)/, "the button opens the file dialog");
  assert.match(source, /text\.addEventListener\("drop", \(ev\) => \{\s*if \(!dragsFile\(ev\)\) return;\s*ev\.preventDefault\(\);/, "a dropped file is taken, dragged text is left alone");
  assert.match(source, /takeFile = async \(file\) => \{\s*if \(!file\) return;\s*if \(!isText\(file\)\) \{ setStatus\(`Not added: \$\{file\.name\} \(not a text file\)`, "error"\); return; \}/);
  const css = fs.readFileSync(new URL("web/style.css", import.meta.url), "utf8");
  assert.match(css, /\.inputs-text\.drop \{ outline: 2px dashed var\(--accent\)/);
});

test("a started run opens on Runs, as whatever is created opens", async () => {
  const { Inputs, context } = setup();
  await Inputs.runAgain("ecc/ECC-plan", 3);
  assert.equal(context.error, undefined);
  assert.equal(context.location.hash, "#runs/t1", "the new run, by the trace ID the orchestrator returned");
  assert.match(source, /location\.hash = started === 1 && last \? `#runs\/\$\{encodeURIComponent\(last\)\}` : `#runs\?workflow=\$\{encodeURIComponent\(workflow\)\}`;/, "several runs open as the workflow's runs");
});

test("factory lifecycle inputs resolve to the originating task while ordinary JSON remains verbatim", async () => {
  const actual = "Original task\r\n\r\nUnicode: café 東京 🧪\nfinal line";
  const finished = lifecycleEvent("workflow.finished", ORIGINAL_RUN, "01a22a21-5b74-722a-81cf-abcc7feef1f7", "dd639079-ec70-5a96-9039-5f279286fdce");
  const started = lifecycleEvent("workflow.started", EVENT_RUN, "01a22a21-75f2-7db5-a8cf-6fd63e2dfc5a", "a2cb16f5-5772-5264-a96c-b1e9c10ff9cb");
  const ordinary = JSON.stringify({ trace_id: ORIGINAL_RUN, prompt: "Keep this JSON as the task" });
  const blobs = {
    [`runs/${ORIGINAL_RUN}/input`]: actual,
    [`runs/${EVENT_RUN}/input`]: finished,
    [`runs/${CHAIN_RUN}/input`]: started,
    "runs/ordinary/input": ordinary,
  };
  const logic = history(blobs);

  assert.deepEqual(JSON.parse(JSON.stringify(await logic.resolve({ mode: "previous", previous: CHAIN_RUN }))), [{ text: actual }], "a started event may lead through a finished event to the original task");
  assert.deepEqual(JSON.parse(JSON.stringify(await logic.resolve({ mode: "previous", previous: "ordinary" }))), [{ text: ordinary }], "user-authored JSON is copied and rerun unchanged");

  const { Inputs, calls } = setup({ remembered: { mode: "previous", previous: CHAIN_RUN, template: "default" }, blobs });
  await Inputs.runAgain("test/one-step", 1);
  assert.equal(calls[0][0], "POST");
  assert.equal(calls[0][1], "/api/orchestrator/workflows/test%2Fone-step/runs?version=1");
  assert.equal(calls[0][2], actual, "Run again submits the original task text without the lifecycle envelope");
});

test("factory lifecycle inputs with a missing source or a cycle cannot be copied or rerun", async () => {
  const missing = lifecycleEvent("workflow.finished", "01a22a2b000070008000000000000001", "01a22a2b-0000-7000-8000-000000000002", "0d8cbf5c-fd2a-58d5-93ad-8ebf4072278c");
  const cycleA = lifecycleEvent("workflow.finished", "01a22a2b000070008000000000000004", "01a22a2b-0000-7000-8000-000000000005", "d0b35f46-b0f5-576e-b79d-a68d9f669929");
  const cycleB = lifecycleEvent("workflow.started", "01a22a2b000070008000000000000003", "01a22a2b-0000-7000-8000-000000000006", "c1243ce9-c851-5935-b499-847450ca0a62");
  const logic = history({
    "runs/missing/input": missing,
    "runs/01a22a2b000070008000000000000003/input": cycleA,
    "runs/01a22a2b000070008000000000000004/input": cycleB,
  });

  await assert.rejects(logic.resolve({ mode: "previous", previous: "missing" }), /not found/i);
  await assert.rejects(logic.resolve({ mode: "previous", previous: "01a22a2b000070008000000000000003" }), /cycle|circular/i);
});

test("a previous input's menu copies the resolved original task exactly", async () => {
  const start = source.indexOf("    // Previous input.");
  const end = source.indexOf("    // Template.", start);
  assert.ok(start >= 0 && end > start, "the Previous input renderer is present");

  const exact = `  Keep both spaces.\r\n\r\nUnicode: café 東京 🧪\n${"x".repeat(700)}\nfinal line\t `;
  const finished = lifecycleEvent("workflow.finished", ORIGINAL_RUN, "01a22a21-5b74-722a-81cf-abcc7feef1f7", "dd639079-ec70-5a96-9039-5f279286fdce");
  const started = lifecycleEvent("workflow.started", EVENT_RUN, "01a22a21-75f2-7db5-a8cf-6fd63e2dfc5a", "a2cb16f5-5772-5264-a96c-b1e9c10ff9cb");
  const missingOrigin = "01a22a2b000070008000000000000001";
  const cycleA = "01a22a2b000070008000000000000003", cycleB = "01a22a2b000070008000000000000004";
  const blobs = {
    [`runs/${ORIGINAL_RUN}/input`]: exact,
    [`runs/${EVENT_RUN}/input`]: finished,
    [`runs/${CHAIN_RUN}/input`]: started,
    "runs/trace-selected/input": "selected input",
    "runs/trace-missing/input": lifecycleEvent("workflow.finished", missingOrigin, "01a22a2b-0000-7000-8000-000000000002", "0d8cbf5c-fd2a-58d5-93ad-8ebf4072278c"),
    [`runs/${cycleA}/input`]: lifecycleEvent("workflow.finished", cycleB, "01a22a2b-0000-7000-8000-000000000005", "d0b35f46-b0f5-576e-b79d-a68d9f669929"),
    [`runs/${cycleB}/input`]: lifecycleEvent("workflow.started", cycleA, "01a22a2b-0000-7000-8000-000000000006", "c1243ce9-c851-5935-b499-847450ca0a62"),
  };
  const logic = history(blobs);
  const copied = [], menus = [], apiCalls = [];
  const runs = [
    { trace_id: CHAIN_RUN, workflow: "test/one-step", started: "2026-11-30T10:00:00Z" },
    { trace_id: "trace-selected", workflow: "test/one-step", started: "2026-11-30T09:00:00Z" },
    { trace_id: "trace-loading", workflow: "test/one-step", started: "2026-11-30T08:00:00Z" },
    { trace_id: "trace-missing", workflow: "test/one-step", started: "2026-11-30T07:00:00Z" },
    { trace_id: cycleA, workflow: "test/one-step", started: "2026-11-30T06:00:00Z" },
  ];
  const node = (tag, props = {}, ...children) => ({
    tag, ...props, children: children.flat(), listeners: {},
    append(...items) { this.children.push(...items); },
    replaceChildren(...items) { this.children = items; },
    addEventListener(type, listener) { this.listeners[type] = listener; },
    querySelectorAll() { return []; },
  });
  const context = {
    h: node, panes: { previous: node("div") },
    st: { previous: "trace-selected" },
    runIndex: { list: () => runs },
    titleCase: (value) => value, midTruncate: (value) => value, timeEl: (value) => value,
    loadBlob: async (id) => ({ text: blobs[id] }),
    previousInput: (trace) => trace === "trace-loading" ? new Promise(() => {}) : logic.previousInput(trace),
    update() {},
    copyText: async (value) => copied.push(value),
    openMenu: (_event, items) => menus.push(items),
    api: (...args) => apiCalls.push(args),
  };
  vm.runInNewContext(`${source.slice(start, end)}\nrenderPrevious();`, context);
  for (let i = 0; i < 4; i++) await new Promise(setImmediate);
  const rows = context.panes.previous.children[0].children;
  assert.equal(rows.length, 3, "events whose original task is missing or cyclic are not offered");

  rows[0].listeners.contextmenu({});
  const copy = menus.at(-1)[0];
  assert.equal(copy[0], "Copy");
  assert.equal(copy[4], false);
  await copy[1]();
  assert.equal(copied[0], exact, "whitespace, line endings, Unicode and text beyond the preview are unchanged");
  assert.equal(context.st.previous, "trace-selected", "opening another row's menu does not select it");
  assert.deepEqual(apiCalls, [], "copying does not start a run");

  rows[2].listeners.contextmenu({});
  const loading = menus.at(-1)[0];
  assert.equal(loading[0], "Copy");
  assert.equal(loading[4], true, "Copy is unavailable until the full input has loaded");
  assert.equal(loading[3], "Input is loading");
});

test("Select Inputs forwards repository, source_branch, and source_commit (including HEAD) when set", async () => {
  const { Inputs, calls } = setup({
    remembered: {
      mode: "text",
      text: "Backtest task",
      template: "default",
      repository: "claims-build",
      sourceBranch: "release/v2",
      sourceCommit: "0123456",
    },
  });
  await Inputs.runAgain("demo", 2);
  assert.equal(
    calls[0][1],
    "/api/orchestrator/workflows/demo/runs?version=2&repository=claims-build&source_branch=release%2Fv2&source_commit=0123456",
  );
  const headRun = setup({
    remembered: {
      mode: "text",
      text: "Re-run task",
      template: "default",
      repository: "claims-build",
      sourceBranch: "main",
      sourceCommit: "HEAD",
    },
  });
  await headRun.Inputs.runAgain("demo");
  assert.equal(
    headRun.calls[0][1],
    "/api/orchestrator/workflows/demo/runs?repository=claims-build&source_branch=main&source_commit=HEAD",
  );
});
