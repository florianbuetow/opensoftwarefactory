import { test } from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import vm from "node:vm";

const read = (name) => fs.readFileSync(new URL(`web/${name}`, import.meta.url), "utf8");

// A minimal SVG document: elements with attributes, children and text.
function fakeDocument() {
  const make = (tag) => {
    const node = {
      tag, attrs: {}, children: [], listeners: {}, textContent: "", innerHTML: "", parentElement: { clientWidth: 800 },
      setAttribute(k, v) { this.attrs[k] = String(v); },
      getAttribute(k) { return this.attrs[k]; },
      appendChild(c) { this.children.push(c); return c; },
      replaceChildren(...c) { this.children = c.filter((x) => x && typeof x === "object"); },
      addEventListener(type, fn) { (this.listeners[type] ||= []).push(fn); },
    };
    return node;
  };
  return { createElementNS: (_ns, tag) => make(tag), make };
}

const all = (n) => [n, ...n.children.flatMap(all)];

function graph() {
  const document = fakeDocument();
  const app = read("app.js");
  const context = { document, console };
  const icons = app.slice(app.indexOf("const ICONS = {"), app.indexOf("};", app.indexOf("const ICONS = {")) + 2);
  const workflows = read("workflows.js");
  vm.runInNewContext(`${icons}\n${app.slice(app.indexOf("const titleCase"), app.indexOf("// midTruncate"))}\n${read("workflowref.js")}\n${workflows.slice(0, workflows.indexOf("// ---- Page ----"))}\n${read("graph.js")}\nglobalThis.G = WorkflowGraph;`, context);
  return { G: context.G, document, logic: vm.runInContext("WorkflowLogic", context) };
}

const demo = {
  name: "demo",
  steps: [
    { id: "plan", service: "agent", agent: "planner@v1", position: { x: 0, y: 40 } },
    { id: "approve", service: "gate", question: "Ship it?", depends_on: ["plan"], on_reject: "plan", position: { x: 0, y: 176 } },
    { id: "build", service: "agent", agent: "builder@v1", depends_on: ["approve"], position: { x: 0, y: 312 } },
  ],
};

test("drawGraph draws tiles and arrows without editing, and a run's states as dot and word", () => {
  const { G, document } = graph();
  const svg = document.make("svg");
  const states = { plan: "done", approve: "waiting", build: "idle" };
  G.drawGraph(svg, demo, { stateOf: (id) => states[id], idPrefix: "run-" });
  const nodes = all(svg);
  const tiles = nodes.filter((n) => /\btile\b/.test(n.attrs.class || ""));
  assert.deepEqual(tiles.map((t) => t.attrs["data-step"]), ["plan", "approve", "build"]);
  assert.match(tiles[1].attrs.class, /kind-gate/);
  assert.match(tiles[1].attrs.class, /state-waiting/, "the tile carries its state for the state colour");
  assert.equal(tiles[1].attrs["aria-label"], "Step Approve: Ship it?, Waiting");
  // The state is a dot and a word on the second line, never colour alone.
  const words = nodes.filter((n) => n.attrs.class === "sub state-word").map((n) => n.textContent);
  assert.deepEqual(words, ["Completed", "Waiting", "Idle"], "the words of the Steps list");
  assert.equal(nodes.filter((n) => /^state-dot/.test(n.attrs.class || "")).length, 3);
  // Two arrows and the gate's back edge; markers named by the prefix, so two graphs on one page never share them.
  assert.equal(nodes.filter((n) => n.attrs.class === "edge").length, 2);
  assert.equal(nodes.filter((n) => n.attrs.class === "back-edge").length, 1);
  assert.ok(nodes.some((n) => n.tag === "marker" && n.attrs.id === "run-arrow"));
  // Nothing edits: no listeners anywhere, no Input node unless asked for.
  assert.ok(nodes.every((n) => !Object.keys(n.listeners).length && !n.onclick && !n.onpointerdown));
  assert.ok(!nodes.some((n) => /input-tile/.test(n.attrs.class || "")));
});

test("drawGraph hands each tile and its ports to onTile, and fitView keeps the whole graph in view", () => {
  const { G, document } = graph();
  const seen = [];
  G.drawGraph(document.make("svg"), demo, { onTile: (s, parts) => seen.push([s.id, !!parts.out, !!parts.rejected]) });
  assert.deepEqual(seen, [["plan", true, false], ["approve", true, true], ["build", true, false]]);
  const view = G.fitView(demo, 400, { input: false, height: 300, minScale: 0.1 });
  const b = G.bounds(demo, false);
  assert.ok(b.minX * view.scale + view.ox >= 0 && b.maxX * view.scale + view.ox <= 400, "fits the width");
  assert.ok(b.minY * view.scale + view.oy >= 0 && b.maxY * view.scale + view.oy <= 300, "fits the height");
});

test("the Runs detail draws the run's workflow version above its steps, in the states of the Steps list", () => {
  const runs = read("runs.js"), html = read("index.html"), style = read("style.css");
  assert.ok(html.indexOf('src="graph.js"') < html.indexOf('src="workflows.js"') && html.indexOf('src="graph.js"') < html.indexOf('src="runs.js"'), "loaded before its users");
  // One source of truth: the graph's tiles take their state from the same stepState as the rows.
  assert.match(runs, /const graph = runGraph\(graphDef, stepState, \(id\) => \{/);
  assert.match(runs, /const wrap = WorkflowGraph\.viewer\(def, \{/, "drawn by the shared viewer");
  assert.match(runs, /stateOf, selected, onTile, onEnlarge: opts\.onEnlarge,/);
  // A waiting gate opens its decision; any other tile picks out its row, which keeps the pick across redraws.
  assert.match(runs, /if \(gate\) \{ location\.hash = `#decisions\/\$\{encodeURIComponent\(`p:\$\{gate\.workflow_id\}\|\$\{gate\.step\}`\)\}`; return; \}/);
  assert.match(runs, /dataset: \{ step: id \} \}, statusChip\(stepState\(id\)\)/);
  assert.match(runs, /focusedStep = \{ trace, id \};/);
  // Above the dev pod and the Steps, under the run's error line.
  assert.ok(runs.indexOf("        graph,\n        podSection(") > runs.indexOf('h("p", { className: "error-line"'));
  // The states read as a dot and a word in the state colour; a running dot pulses unless motion is reduced.
  assert.match(style, /\.tile\.state-failed \.body \{ stroke: var\(--failed\); stroke-width: 2; \}/);
  assert.match(style, /\.tile\.state-waiting \.state-dot \{ fill: var\(--waiting\); \}/);
  assert.match(style.slice(style.lastIndexOf("@media (prefers-reduced-motion: reduce)")), /\.tile\.state-running \.state-dot/);
});

test("the run's graph pans, zooms, marks the steps the run is at, and opens nearly full screen", () => {
  const runs = read("runs.js"), style = read("style.css"), app = read("app.js"), viewer = read("graph.js"), workflows = read("workflows.js");
  // One component for both pages: the viewer and the enlarged dialog live in graph.js, and
  // neither page has a pan, a zoom or an enlarged dialog of its own.
  assert.match(viewer, /\n  function viewer\(def, opts = \{\}\) \{/);
  assert.match(viewer, /\n  function openLarge\(\{ title, def, stateOf = null, onTile = \(\) => \{\}, viewKey = "", label = "", graph = \{\}, onOpen = null, openLabel = "", openTip = "" \}\) \{/);
  // A run leads to its workflow three ways (bug report, 26 Nov: the jump was only inside the
  // enlarged view): the workflow link in its status line, a double-click on a tile, and
  // Open workflow beside Close in the enlarged view. All open the version the run used.
  assert.match(runs, /const workflowHash = \(step = ""\) => WorkflowLogic\.formatHash\(\{ workflow: workflowName, step, version: version \|\| 0 \}\);/);
  assert.match(runs, /h\("a", \{ className: "run-version", href: workflowHash\(\),/);
  assert.match(runs, /onOpen: workflowName \? \(id\) => \{ location\.hash = workflowHash\(id\); \} : null \}\);/);
  assert.match(viewer, /if \(onOpen\) g\.addEventListener\("dblclick", \(ev\) => \{ ev\.stopPropagation\(\); onOpen\(s\.id\); \}\);/);
  assert.match(runs, /openLabel: "Open workflow", openTip: "Opens this version of the workflow on Workflows",/);
  assert.match(viewer, /footer: \[onOpen \? h\("button", \{ type: "button", title: openTip, onclick: \(\) => onOpen\(\) \}, openLabel\) : null,/);
  assert.match(runs, /WorkflowGraph\.openLarge\(\{/);
  assert.match(workflows, /G\.openLarge\(\{/);
  for (const page of [runs, workflows.slice(workflows.indexOf("G.openLarge({"))]) assert.doesNotMatch(page, /graph-dialog|run-graph-large/, "the dialog is the shared one");
  assert.doesNotMatch(runs, /addEventListener\("wheel"/);
  // Pan by a drag and zoom by the wheel, kept per run and size across the 3 s redraws.
  assert.match(viewer, /const views = new Map\(\);/);
  assert.match(viewer, /svg\.addEventListener\("wheel", \(ev\) => \{\s+ev\.preventDefault\(\);/);
  assert.match(viewer, /if \(!moved && Math\.hypot\(dx, dy\) < 4\) return;/, "a click is not a pan");
  assert.match(viewer, /if \(kept\) view = \{ \.\.\.view, \.\.\.kept \};/);
  assert.match(runs, /if \(WorkflowGraph\.dragging\(\)\) return; \/\/ a pan is in progress/, "no redraw under the pointer");
  // The steps the run is at now are active: red, with the state still a word on the tile.
  assert.match(viewer, /const ACTIVE_STATES = \["running", "waiting"\];/);
  assert.match(viewer, /if \(!member && stateOf && ACTIVE_STATES\.includes\(stateOf\(s\.id\)\)\) g\.classList\.add\("active"\);/);
  assert.match(style, /\.run-detail-graph \.tile\.active \.body \{ stroke: var\(--failed\); stroke-width: 3; \}/);
  // A click on the empty graph, or its Enlarge button, opens it nearly full screen.
  assert.match(viewer, /if \(onEnlarge && !ev\.target\.closest\?\.\("\.tile"\)\) onEnlarge\(\);/);
  assert.match(viewer, /iconButton\("expand", "Enlarge graph"/);
  assert.match(app, /\n  expand: '<path /);
  assert.match(style, /\.dialog-backdrop\.graph-backdrop \{ align-items: stretch; padding: 24px; \}/);
  // Enlarged from a run: a tile opens its step on the Workflows page in the run's version, and says what it is on hover.
  assert.match(runs, /location\.hash = WorkflowLogic\.formatHash\(\{ workflow, step: id, version: version \|\| 0 \}\);/);
  assert.match(viewer, /large: true, stateOf: states, describe: describeStep,/);
  assert.match(viewer, /text = typeof config\?\.description === "string" \? config\.description : "";/);
  // Enlarged from the Workflows page: a double-click on the empty canvas; a tile closes it and selects that node.
  assert.match(workflows, /if \(!s && w\?\.steps\.length && !state\.teamOpen && !ev\.target\.closest\?\.\("\.tile, \.edge, \.edge-hit, \.back-edge, \.step-group-label"\)\) \{/);
  assert.match(workflows, /onTile: \(id, close\) => \{ close\(\); state\.selected = id; render\(\); \},/);
});

test("the Runs detail says a run is loading instead of going blank, and announces when it is ready", () => {
  const runs = read("runs.js");
  assert.match(runs, /if \(detail\.dataset\.trace !== trace\) \{\s+detail\.dataset\.trace = trace;\s+detail\.setAttribute\("aria-busy", "true"\);/);
  assert.match(runs, /h\("p", \{ className: "muted loading-line", role: "status" \}, `Loading \$\{titleCase\(r\?\.workflow \|\| "the run"\)\}…`\)/);
  // The loading line comes before the first await, so nothing is blank while the status loads.
  assert.ok(runs.indexOf('className: "muted loading-line"') < runs.indexOf("const st = await runIndex.status(trace);"));
  assert.match(runs, /detail\.setAttribute\("aria-busy", "false"\);\n[^]*?\n    detail\.replaceChildren\(/, "announced as ready, then drawn");
});

test("a tile is read by the name it shows, and the keyboard sees a ring around it, apart from the selection", () => {
  const { G, document } = graph();
  const svg = document.make("svg");
  G.drawGraph(svg, demo, {});
  const nodes = all(svg);
  const plan = nodes.find((n) => n.attrs["data-step"] === "plan");
  assert.equal(plan.attrs["aria-label"], "Step Plan: planner@v1", "title case, as on the tile");
  const ring = plan.children.find((n) => n.attrs.class === "focus-ring");
  assert.deepEqual([ring.attrs.x, ring.attrs.y, ring.attrs.width, ring.attrs.height], ["-4", "-4", "228", "72"]);
  const style = read("style.css");
  assert.match(style, /\.tile:focus-visible \.focus-ring \{ stroke: var\(--accent\); \}/);
  assert.match(style, /\.tile \.focus-ring \{ fill: none; stroke: transparent; stroke-width: 2; pointer-events: none; \}/);
  assert.match(read("workflows.js"), /t\.getAttribute\("data-step"\) === id/, "the editor finds a tile by its step, not its label");
});

test("an arrow to a step more than a column aside turns along the gap, and the editor's fit never cuts a tile off", () => {
  const { G } = graph();
  // Baseline (top right) feeds Develop (next row, far left).
  const w = { steps: [
    { id: "plan", service: "agent", position: { x: 260, y: 30 } }, { id: "architecture", service: "agent", depends_on: ["plan"], position: { x: 528, y: 30 } },
    { id: "baseline", service: "command", position: { x: 1332, y: 30 } },
    { id: "develop", service: "team", depends_on: ["plan", "architecture", "baseline"], position: { x: 260, y: 210 } },
  ] };
  const step = (id) => w.steps.find((s) => s.id === id);
  const path = G.dependencyPath(w, step("baseline"), step("develop"));
  assert.doesNotMatch(path, /C/, "no curve across the gap");
  // Down from Baseline, a rounded turn, along the gap at one height, a rounded turn, down into Develop.
  const shape = /^M(\d+),94 L\1,\d+ Q\1,(\d+) \d+,\2 L\d+,\2 Q370,\2 370,\d+ L370,196$/.exec(path);
  assert.ok(shape, path);
  assert.ok(Number(shape[2]) > 30 + 64 && Number(shape[2]) < 210, "it runs along the gap between the rows");
  // Plan stands right above Develop: its arrow stays straight down.
  assert.match(G.dependencyPath(w, step("plan"), step("develop")), /^M370,94 C/);
  // The editor fits the whole graph however narrow the canvas, down to a quarter size.
  const view = G.fitView(w, 900, { minScale: 0.25 });
  const b = G.bounds(w);
  assert.ok(b.maxX * view.scale + view.ox <= 900, "the right-most tile is in view");
  const narrow = G.fitView(w, 300, { height: 180, minScale: 0 });
  assert.ok(b.maxX * narrow.scale + narrow.ox <= 300);
  assert.ok(b.maxY * narrow.scale + narrow.oy <= 180);
});

test("a run from before its workflow moved into a group still finds its graph under the group's name", () => {
  const app = read("app.js"), runs = read("runs.js");
  const context = {};
  vm.runInNewContext(`${app.slice(app.indexOf("function groupedName("), app.indexOf("async function refreshClusterHealth("))}\nglobalThis.f = groupedName;`, context);
  const names = ["api/API-review", "api/API-plan", "default/workflow-1", "other/workflow-1"];
  assert.equal(context.f(names, "API-review"), "api/API-review");
  assert.equal(context.f(names, "api-review"), "api/API-review", "case aside");
  assert.equal(context.f(names, "workflow-1"), "", "two groups hold that name: no guess");
  assert.equal(context.f(names, "gone"), "");
  assert.match(runs, /const graphDef = def\?\.steps\?\.length \? def : await runWorkflow\(r\?\.workflow \|\| st\.workflow \|\| "", version\);/);
  assert.match(read("overview.js"), /live\.map\(\(r\) => runWorkflow\(r\.workflow, Number\(r\.workflow_version\) \|\| 0\)\)/);
});

test("the run detail keeps its scroll position across the 3 s redraws", () => {
  // Bug report, 26 Nov: every redraw built a new scrolling panel, so the detail jumped to the top.
  const runs = read("runs.js");
  const at = runs.indexOf('const scrolledTo = detail.querySelector(":scope > .panel-body")?.scrollTop || 0;');
  assert.ok(at > 0, "reads the scroll position before the redraw");
  assert.ok(at < runs.indexOf("detail.replaceChildren(\n      h(\"div\", { className: \"panel-head\" }),\n      h(\"div\", { className: \"panel-body\" },\n        h(\"div\", { className: \"section\" },\n          h(\"div\", { className: \"run-meta\" },"), "before the full redraw");
  assert.match(runs, /if \(body && detail\.dataset\.trace === trace\) body\.scrollTop = scrolledTo;/, "puts it back for the same run only");
});

test("two step groups whose frames start at the same corner never draw their labels on each other", () => {
  const { G, document } = graph();
  const svg = document.make("svg");
  const w = {
    name: "overlap",
    groups: [
      { label: "Plan & G1", nodes: ["plan", "g1"] },
      { label: "Build, Review & PR (G2)", nodes: ["build", "pr", "g2"] },
    ],
    steps: [
      { id: "plan", service: "agent", agent: "a@v1", position: { x: 260, y: 210 } },
      { id: "g1", service: "gate", question: "Ok?", depends_on: ["plan"], position: { x: 540, y: 210 } },
      { id: "build", service: "agent", agent: "a@v1", depends_on: ["g1"], position: { x: 820, y: 210 } },
      { id: "pr", service: "agent", agent: "a@v1", depends_on: ["build"], position: { x: 260, y: 380 } },
      { id: "g2", service: "gate", question: "Merge?", depends_on: ["pr"], position: { x: 540, y: 380 } },
    ],
  };
  G.drawGraph(svg, w, {});
  const labels = all(svg).filter((n) => n.attrs.class === "step-group-label");
  assert.equal(labels.length, 2);
  const box = (n) => ({ x: Number(n.attrs.x), y: Number(n.attrs.y), w: n.textContent.length * 7 });
  const [a, b] = labels.map(box);
  const apart = a.y !== b.y || a.x + a.w <= b.x || b.x + b.w <= a.x;
  assert.ok(apart, `labels overlap: ${JSON.stringify([a, b])}`);
});

test("tiles share pinned description requests and keep overrides separate from source text", async () => {
  const { G, document } = graph();
  const calls = [];
  G.setDescriptionLoaders(async (ref) => {
    calls.push(ref);
    return { files: { "agent.json": JSON.stringify({ description: "  Checks\n  changes  " }) } };
  }, async (name, version) => {
    calls.push([name, version]);
    return { description: "😀".repeat(65) };
  });
  const steps = [
    { id: "a", service: "agent", agent: "test/check@v1" },
    { id: "b", service: "agent", agent: "test/check@v1" },
    { id: "c", service: "workflow", workflow: "test/check@v1" },
    { id: "d", service: "agent", agent: "test/other@v2", description: "<check> & verify" },
    { id: "e", service: "gate", question: "OK?" },
  ].map((s, i) => ({ ...s, position: { x: 0, y: i * 120 } }));
  G.setWorkflowDescription("test/check", 2, "Newer");
  const svg = document.make("svg");
  const tips = () => all(svg).filter((n) => n.attrs["data-step"]).map((n) => n.children.filter((c) => c.tag === "title").map((c) => c.textContent));
  G.drawGraph(svg, { steps });
  await G.loadDescriptions({ steps });
  const shortened = "😀".repeat(63) + "…";
  assert.deepEqual(tips(), [["Checks changes"], ["Checks changes"], [shortened], ["<check> & verify"], []]);
  assert.equal(steps[0].description, undefined);
  assert.match(G.describeStep(steps[2]), /😀…$/u);
  G.setWorkflowDescription("test/check", 1, "Edited");
  G.drawGraph(svg, { steps }, { stateOf: () => "idle" });
  assert.match(tips()[2][0], /Test|Check/);
  assert.ok(tips()[2][0].endsWith("\nEdited"));
  assert.deepEqual(calls, ["test/check@v1", ["test/check", 1]]);
});

test("one tile title retains warnings, clipped labels and enlarged graph details", () => {
  const { G, document } = graph();
  const svg = document.make("svg");
  const step = { ...demo.steps[0], description: "Checks changes" };
  const tip = (opts) => {
    G.drawGraph(svg, { steps: [step] }, opts);
    return all(svg).filter((n) => n.tag === "title").map((n) => n.textContent);
  };
  assert.deepEqual(tip({ missing: () => "planner@v1" }), ["Plan: planner@v1 no longer exists\nChecks changes"]);
  const long = "A".repeat(50);
  assert.deepEqual(tip({ subtitle: () => long }), ["Plan: " + long + "\nChecks changes"]);
  assert.deepEqual(tip({ describe: G.describeStep }), ["Plan: planner@v1\nChecks changes"]);
});

test("node distances take the longest forward path even when a shorter path reaches a join first", () => {
  const { logic } = graph();
  const steps = [
    { id: "join", depends_on: ["a", "c", "start"] },
    { id: "a" }, { id: "start" },
    { id: "c", depends_on: ["b"] }, { id: "b", depends_on: ["a"] },
    { id: "end", depends_on: ["join"] },
  ];
  const result = logic.nodeAnnotations(steps);
  assert.deepEqual(steps.map(s => result.get(s.id).depth), [4, 1, 1, 3, 2, 5]);
  assert.ok(steps.every(s => !result.get(s.id).cycles.length));
});

test("rejection loops color only their forward paths, including shared steps, without adding distance", () => {
  const { logic } = graph();
  const steps = [
    { id: "start" }, { id: "left", depends_on: ["start"] }, { id: "right", depends_on: ["start"] },
    { id: "side", depends_on: ["start"] }, { id: "other" },
    { id: "review", service: "gate", depends_on: ["left", "right", "other"], on_reject: "start" },
    { id: "accept", service: "gate", depends_on: ["review"], on_reject: "left" },
    { id: "finish", depends_on: ["accept"] },
  ];
  const result = logic.nodeAnnotations(steps);
  assert.deepEqual(steps.map(s => result.get(s.id).depth), [1, 2, 2, 2, 1, 3, 4, 5]);
  assert.deepEqual(steps.map(s => [...result.get(s.id).cycles]), [[0], [0, 1], [0], [], [], [0, 1], [1], []]);
});

test("an invalid dependency cycle stops numbering but does not color blocked descendants or interrupt independent paths", () => {
  const { logic } = graph();
  const steps = [
    { id: "start" }, { id: "a", depends_on: ["start", "b"] }, { id: "b", depends_on: ["a"] },
    { id: "blocked", depends_on: ["start", "b"] }, { id: "self", depends_on: ["self"] },
    { id: "valid", depends_on: ["start"] },
  ];
  const result = logic.nodeAnnotations(steps);
  assert.deepEqual(steps.map(s => result.get(s.id).depth), [1, null, null, null, null, 2]);
  assert.deepEqual(steps.map(s => [...result.get(s.id).cycles]), [[], [0], [0], [], [1], []]);
});

test("incoming run arrows follow the active destination, including joins, waits and rejection paths", () => {
  const { G, document } = graph();
  const svg = document.make("svg");
  const w = { steps: [...demo.steps, { id: "join", service: "agent", depends_on: ["plan", "build"], position: { x: 0, y: 448 } }] };
  const incoming = (states) => {
    G.drawGraph(svg, w, states ? { stateOf: id => states[id] || "done" } : {});
    return all(svg).filter(n => n.attrs["data-incoming"]).map(n => [n.attrs.class, n.attrs["data-incoming"]]);
  };
  assert.deepEqual(incoming({ join: "running" }), [["edge", "join"], ["edge", "join"]]);
  assert.deepEqual(incoming({ join: "running", build: "idle" }), [["edge", "join"]]);
  assert.deepEqual(incoming({ join: "waiting", plan: "idle", build: "idle" }), []);
  assert.deepEqual(incoming({ plan: "running", approve: "idle" }), []);
  assert.deepEqual(incoming({ approve: "waiting", build: "running" }), [["edge", "approve"], ["edge", "build"]]);
  assert.deepEqual(incoming({ plan: "running" }), [["back-edge", "plan"]]);
  assert.deepEqual(incoming({ build: "failed", join: "idle" }), []);
  assert.deepEqual(incoming(), []);
  const css = read("style.css");
  assert.ok(css.includes(".run-detail-graph .edge[data-incoming] { animation: incoming-flow"));
  assert.doesNotMatch(css, /data-run-motion|graph-motion/);
  assert.doesNotMatch(read("graph.js"), /factory\.runMotion|graph-motion|motionButton/);
});

test("active run outlines breathe over five seconds without fading the tile", () => {
  const css = read("style.css");
  const motion = css.slice(css.indexOf("/* Move one dash"), css.indexOf(".dialog-backdrop.graph-backdrop"));
  assert.doesNotMatch(motion, /prefers-reduced-motion/);
  assert.match(motion, /\.run-detail-graph \.tile\.active \.body \{ animation: active-outline 5s ease-in-out infinite; \}/);
  assert.ok(motion.includes("0%, 100% { stroke-opacity: 1; stroke-width: 5px; filter: drop-shadow(0 0 9px var(--failed))"));
  assert.ok(motion.includes("50% { stroke-opacity: .6; stroke-width: 2px; filter: drop-shadow(0 0 0 transparent)"));
});

test("reversed rows, upward dependencies and rejection loops keep incoming and outgoing connectors separate", () => {
  const { G } = graph();
  for (const [x, y] of [[268, 0], [-268, 0], [0, -136], [268, -136], [-268, -136], [-268, 136], [0, 136], [0, 408]]) {
    const from = { id: "from", service: "gate", on_reject: "to", position: { x: 0, y: 0 } };
    const to = { id: "to", service: "agent", depends_on: ["from"], position: { x, y } };
    const w = { steps: [from, to] };
    for (const d of [G.dependencyPath(w, from, to), G.backEdge(w, from).d]) {
      const pairs = [...d.matchAll(/(-?[\d.]+),(-?[\d.]+)/g)].map(m => [Number(m[1]), Number(m[2])]);
      const [[sx, sy], [nextX, nextY]] = pairs;
      const [ex, ey] = pairs.at(-1), [prevX, prevY] = pairs.at(-2);
      assert.ok(sx === 220 && nextX > sx && nextY === sy || sy === 64 && nextY > sy && nextX === sx, d);
      assert.ok(ex === x - 9 && prevX < ex && prevY === ey || ey === y - 14 && prevY < ey && prevX === ex, d);
      const bounds = G.bounds(w, false);
      for (const [px, py] of pairs) assert.ok(px >= bounds.minX && px <= bounds.maxX && py >= bounds.minY && py <= bounds.maxY, d);
    }
  }
});

test("the expanded team includes every member and respects one-way, default and group channels", () => {
  const { G } = graph();
  const team = { agent: "test/echo@v1", agents: ["test/chat@v1"], workflows: ["test/one-step@v1"], human: true };
  const links = step => Object.fromEntries(G.memberGraph(step).steps.map(s => [s.id, [...s.depends_on]]));
  assert.deepEqual(links(team), { echo: ["chat", "one-step", "human"], chat: ["echo"], "one-step": ["echo"], human: ["echo"] });
  const channels = [["echo", "chat", "one-way"], { id: "group", members: ["human", "chat", "one-step"], senders: ["human"] }];
  assert.deepEqual(links({ ...team, channels }), { echo: [], chat: ["echo", "human"], "one-step": ["human"], human: [] });
});

test("expanded team activity is scoped to the displayed run or workflow version and step", () => {
  const { G } = graph();
  const def = { name: "test/team-inspector", version: 1 };
  const team = { workflow: def.name, workflow_version: 1, step: "team", trace_id: "a", team: "teams/a/team", active_members: ["echo", "chat"] };
  const other = { ...team, trace_id: "b", team: "teams/b/team.pass-2" };
  const teams = [team, other, { ...team, step: "other" }, { ...team, workflow_version: 2, team: "teams/a/sub/team" }];
  assert.deepEqual(G.matchingTeams(teams, def, "team"), [team, other]);
  assert.deepEqual(G.matchingTeams(teams, def, "team", "a"), [team]);
  assert.deepEqual(G.matchingTeams(teams, def, "team", "b"), [other]);
});

test("Fit enlarges the measured graph to the limiting dimension, including negative origins", () => {
  const { G } = graph();
  const root = { getBBox: () => ({ x: -50, y: -20, width: 200, height: 100 }) };
  for (const [width, height, toolbar, scale] of [[1000, 800, 0, 5], [1200, 448, 48, 4], [100, 500, 0, 0.5]]) {
    const view = G.fitDrawing(root, width, height, toolbar);
    assert.equal(view.scale, scale);
    assert.equal(view.ox + 50 * scale, width / 2);
    assert.equal(view.oy + 30 * scale, (height + toolbar) / 2);
  }
});

test("expanded Rows packs ordinary steps on either side of the team and routes the bypass outside it", () => {
  const { G } = graph();
  const ids = ["pod", "load", "prepare", "solve", "review", "deliver", "stop"];
  const steps = ids.map((id, i) => ({ id, service: "agent", depends_on: i ? [ids[i - 1]] : [] }));
  Object.assign(steps[3], { service: "team", agent: "test/foreman@v1", agents: ["test/echo@v1", "test/chat@v1", "test/subagent@v1"] });
  Object.assign(steps[4], { service: "gate", on_reject: "solve" });
  steps[6].depends_on.push("load");
  const size = { width: 1520, height: 740 };
  const saved = G.layoutGraph({ steps }, "rows", size);
  steps.forEach(s => { s.position = saved[s.id]; });
  const w = G.withTeams({ steps }, "rows", size);
  const team = w.teamBoxes.get("solve");
  const [pod, load, prepare, solve, review, deliver, stop] = w.steps;
  for (const row of [[pod, load, prepare], [review, deliver, stop]]) {
    for (let i = 1; i < row.length; i++) {
      assert.equal(row[i].position.y, row[0].position.y);
      assert.equal(row[i].position.x - row[i - 1].position.x, G.COL_W);
    }
  }
  assert.ok(team.y >= prepare.position.y + G.TILE_H + 24);
  assert.ok(review.position.y >= team.y + team.h + 24);
  assert.equal(G.outPort(solve, w).y, team.y + team.h);
  assert.ok(G.backEdge(w, review).clear);
  const path = G.dependencyPath(w, load, stop);
  const points = [...path.matchAll(/(-?[\d.]+),(-?[\d.]+)/g)].map(m => [Number(m[1]), Number(m[2])]);
  assert.ok(points.some(([x]) => x > team.x + team.w), path);
  for (const [x, y] of points) assert.ok(x <= team.x || x >= team.x + team.w || y <= team.y || y >= team.y + team.h, path);
  assert.deepEqual(steps.map(s => s.position), ids.map(id => saved[id]));
});

test("Runs places three readings inside each agent tile without changing the graph size", () => {
  const { G, document } = graph();
  const svg = document.make("svg");
  G.drawGraph(svg, demo, { stateOf: () => "done", metrics: id => id === "plan" ? ["3k", "~4m", "12"] : undefined });
  const tiles = all(svg).filter(n => n.attrs["data-step"]);
  const rows = tile => tile.children.find(n => n.attrs.class === "agent-stats")?.children;
  assert.deepEqual(rows(tiles[0]).map(n => n.textContent), ["Tokens:", "3k", "Runtime:", "~4m", "Token/s:", "12"]);
  assert.equal(rows(tiles[1]), undefined, "a gate has no agent readings");
  assert.deepEqual(rows(tiles[2]).filter(n => n.attrs["text-anchor"]).map(n => n.textContent), ["—", "—", "—"]);
  assert.ok(rows(tiles[0]).every(n => Number(n.attrs.x) > G.TILE_W / 2 && Number(n.attrs.y) < G.TILE_H));
  assert.equal(G.TILE_H, 64);
  G.drawGraph(svg, demo);
  assert.ok(!all(svg).some(n => n.attrs.class === "agent-stats"), "the workflow editor has no run data");
});
