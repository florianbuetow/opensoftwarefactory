import assert from "node:assert/strict";
import fs from "node:fs";
import test from "node:test";
import vm from "node:vm";

const source = fs.readFileSync(new URL("web/tools.js", import.meta.url), "utf8");
const appSource = fs.readFileSync(new URL("web/app.js", import.meta.url), "utf8");
const elements = new Map();
const element = (tag = "div", props = {}, ...children) => {
  const node = {
    tag, props, className: props.className || "", children: children.flat().filter(Boolean), textContent: "",
    append(...items) { this.children.push(...items.flat().filter(Boolean)); },
    replaceChildren(...items) { this.children = items.flat().filter(Boolean); },
    addEventListener() {},
    classList: { add() {} },
    setAttribute() {},
    querySelector() { return null; },
  };
  if (props.id) elements.set(props.id, node);
  return node;
};
const text = (node) => typeof node === "string" ? node : [node.textContent, ...node.children.map(text)].join(" ");
// The tree stand-in records what the page hands the real createTree of app.js.
const tree = { roots: [], revealed: [], selected: null, onSelect: null };
const defaultApi = async (_method, path) => {
  if (path === "/api/tool-gateway/api/namespaces") return { namespaces: ["devpod", "factory"] };
  return { services: [{ name: "docs" }, { name: "broken", error: "down" }, { name: "dead" }] };
};
const context = {
  $: (id) => { if (!elements.has(id)) elements.set(id, element()); return elements.get(id); },
  h: element,
  emptyPanel: (title) => element("div", {}, title),
  errorPanel: (message) => element("div", { className: "empty-panel" }, element("p", { className: "error-text" }, message)),
  dataTable: (headings, rows) => element("table", {}, ...headings, ...rows),
  createTree: (_container, { onSelect }) => {
    tree.onSelect = onSelect;
    return {
      setRoots(nodes) { tree.roots = nodes; },
      async reveal(ids) { tree.revealed = ids; },
      async select(id) { tree.selected = id; },
    };
  },
  api: defaultApi,
  location: { hash: "#tools" },
  activeTab: "tools",
  tabs: {},
  window: {
    discoverFactoryToolNamespace: async (ns) => (
      ns === "devpod"
        ? [{ name: "run_command", description: "Runs a command" }, { name: "read_file", description: "Reads a file", inputSchema: { type: "object" } }]
        : [{ name: "read_trace", description: "Reads a trace" }]
    ),
    discoverMcpServiceTools: async (service) => {
      if (service === "dead") throw new Error("unreachable");
      return [{ name: "search", description: "Searches docs" }];
    },
  },
  AbortController, setTimeout, clearTimeout,
};
vm.runInNewContext(source, context);
const plain = (value) => JSON.parse(JSON.stringify(value));

test("the sidebar lists failing services with a red dot and keeps errors out of the left sidebar", async () => {
  await context.tabs.tools.show("");
  assert.deepEqual(plain(tree.roots.map((n) => [n.label, n.children.map((c) => c.label)])),
    [["broken", []], ["dead", []], ["devpod", ["read_file", "run_command"]], ["docs", ["search"]], ["factory", ["read_trace"]]]);
  assert.deepEqual(plain(tree.roots.find((n) => n.label === "broken").dot),
    { kind: "bad", label: "Cannot list tools from broken: down" });
  assert.deepEqual(plain(tree.roots.find((n) => n.label === "dead").dot),
    { kind: "bad", label: "Cannot list tools from dead: unreachable" });
  assert.equal(tree.roots.find((n) => n.label === "devpod").dot, null);
  assert.equal(text(context.$("tools-empty")).trim(), "");
});

test("without a tool in the URL the first service is selected and shows its error in the detail area", async () => {
  assert.equal(context.location.hash, "#tools/broken");
  assert.equal(tree.selected, "s:broken");
  assert.equal(context.$("tools-detail-title").textContent, "broken");
  assert.match(text(context.$("tools-detail")), /Cannot list tools from broken: down/);

  await context.tabs.tools.show("/dead");
  assert.equal(context.$("tools-detail-title").textContent, "dead");
  assert.match(text(context.$("tools-detail")), /Cannot list tools from dead: unreachable/);

  await context.tabs.tools.show("/devpod");
  assert.equal(context.$("tools-detail-title").textContent, "devpod");
  const detail = text(context.$("tools-detail"));
  assert.match(detail, /read_file/);
  assert.match(detail, /Runs a command/);
});

test("a tool opens its service folder and shows its description and input schema", async () => {
  await context.tabs.tools.show("/devpod/read_file");
  assert.deepEqual(plain(tree.revealed), ["s:devpod"]);
  assert.equal(tree.selected, "t:devpod/read_file");
  assert.equal(context.$("tools-detail-title").textContent, "read_file");
  const detail = text(context.$("tools-detail"));
  assert.match(detail, /Reads a file/);
  assert.match(detail, /"type": "object"/);
});

test("a click in the tree moves the URL to the clicked service or tool", () => {
  tree.onSelect({ ref: "factory/read_trace" });
  assert.equal(context.location.hash, "#tools/factory/read_trace");
  tree.onSelect({ ref: "factory" });
  assert.equal(context.location.hash, "#tools/factory");
});

test("an unknown tool falls back to the first service", async () => {
  context.location.hash = "#tools/nope";
  await context.tabs.tools.show("/nope");
  assert.equal(context.location.hash, "#tools/broken");
});

test("a tool without an input schema still renders", async () => {
  await context.tabs.tools.show("/factory/read_trace");
  const detail = text(context.$("tools-detail"));
  assert.match(detail, /Reads a trace/);
  assert.match(detail, /\{\}/);
});

test("gateway listing errors show in the detail area instead of the left sidebar", async () => {
  context.tabs.tools.hide();
  context.api = async () => { throw new Error("gateway down"); };
  await context.tabs.tools.show("");
  assert.equal(text(context.$("tools-empty")).trim(), "No tools available");
  assert.match(text(context.$("tools-detail")), /Cannot list tools from the tool gateway, the MCP gateway/);

  context.tabs.tools.hide();
  context.api = defaultApi;
  await context.tabs.tools.show("");
});

test("createTree renders a red dot for nodes with dot.kind bad", () => {
  const treeSnippet = appSource.slice(appSource.indexOf("// createTree renders"), appSource.indexOf("// ---- Groups:"));
  const container = element("ul");
  const treeContext = {
    h: element,
    icon: (name) => element("span", { name }),
    setStatus() {},
  };
  vm.runInNewContext(treeSnippet, treeContext);
  const ctl = treeContext.createTree(container);
  ctl.setRoots([
    { id: "s:atlassian", label: "atlassian", dot: { kind: "bad", label: "Cannot list tools from atlassian: HTTP 401" }, children: [] },
    { id: "s:devpod", label: "devpod", dot: null, children: [] },
  ]);
  const dot = container.children[0].children[0].children.find((c) => c.className.includes("tree-dot"));
  assert.equal(dot.className, "tree-dot bad");
  assert.equal(dot.props.title, "Cannot list tools from atlassian: HTTP 401");
  assert.equal(dot.props["aria-label"], "Cannot list tools from atlassian: HTTP 401");
  const cleanDot = container.children[1].children[0].children.find((c) => c.className.includes("tree-dot"));
  assert.equal(cleanDot, undefined);
});
