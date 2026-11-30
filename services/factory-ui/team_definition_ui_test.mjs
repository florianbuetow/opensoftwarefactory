import assert from "node:assert/strict";
import fs from "node:fs";
import test from "node:test";
import vm from "node:vm";

const source = fs.readFileSync(new URL("web/team-definition.js", import.meta.url), "utf8");

function node(tag, props = {}, ...children) {
  const result = {
    tag, ...props, children: [],
    append(...items) {
      for (const item of items.flat()) {
        if (item && typeof item === "object") item.parentNode = this;
        this.children.push(item);
      }
    },
    replaceChildren(...items) {
      for (const child of this.children) if (child && typeof child === "object") child.parentNode = null;
      this.children = [];
      this.append(...items);
    },
  };
  result.append(...children.flat().filter((value) => value !== null && value !== undefined && value !== false));
  return result;
}

function setup(responder) {
  const calls = [];
  const context = {
    h: node,
    api: async (method, path) => { calls.push([method, path]); return responder(path); },
    textView(text) { return { body: node("div", { text }), toggle: node("button", {}, "TXT") }; },
    errorPanel(message) { return node("div", { className: "error", message }); },
  };
  vm.runInNewContext(`${source}\nglobalThis.out = TeamDefinition;`, context);
  return { definition: context.out, calls };
}

const serialized = (value) => JSON.stringify(value, (key, child) => key === "parentNode" ? undefined : child);

test("the selected pinned agent definition is appended beneath files", async () => {
  const filesBox = node("aside", {}, node("div", {}, "Files"));
  const { definition, calls } = setup(async () => ({ files: {
    "systemprompt.md": "# Foreman\n\nCoordinate the team.",
    "agent.json": { models: ["qwen"] },
  } }));
  await definition.show(filesBox, { name: "foreman", kind: "agent", ref: "leetcode/foreman@v6" });
  assert.equal(filesBox.children.length, 2, "the Files content stays in place");
  const section = filesBox.children[1];
  assert.equal(section.hidden, false);
  assert.deepEqual(calls, [["GET", "/api/agents/agents/leetcode/foreman/v6"]]);
  assert.match(serialized(section), /Coordinate the team/);
  assert.match(serialized(section), /qwen/);
  assert.match(serialized(section), /#agents\/leetcode\/foreman\/v6/);
});

test("a later selection wins when an earlier definition finishes loading last", async () => {
  const waits = new Map();
  const filesBox = node("aside");
  const { definition } = setup((path) => new Promise((resolve) => waits.set(path, resolve)));
  const first = definition.show(filesBox, { kind: "agent", ref: "team/first@v1" });
  const second = definition.show(filesBox, { kind: "agent", ref: "team/second@v2" });
  waits.get("/api/agents/agents/team/second/v2")({ files: { "systemprompt.md": "Second" } });
  await second;
  waits.get("/api/agents/agents/team/first/v1")({ files: { "systemprompt.md": "First" } });
  await first;
  assert.match(serialized(filesBox.children[0]), /Second/);
  assert.doesNotMatch(serialized(filesBox.children[0]), /First/);
});

test("clearing the member hides the definition and a failed read is visible", async () => {
  const filesBox = node("aside");
  const { definition } = setup(async () => { throw new Error("gone"); });
  await definition.show(filesBox, { kind: "agent", ref: "team/missing@v3" });
  assert.match(serialized(filesBox.children[0]), /Cannot load team\/missing@v3: gone/);
  await definition.show(filesBox, null);
  assert.equal(filesBox.children[0].hidden, true);
});

test("the definition is reattached after the Files sidebar is rebuilt for another team", async () => {
  const filesBox = node("aside", {}, node("div", {}, "Files"));
  const { definition } = setup(async (path) => ({ files: { "systemprompt.md": path.includes("second") ? "Second" : "First" } }));
  await definition.show(filesBox, { kind: "agent", ref: "team/first@v1" });
  const definitionSection = filesBox.children[1];
  filesBox.replaceChildren(node("div", {}, "New team files"));
  assert.equal(definitionSection.parentNode, null);
  await definition.show(filesBox, { kind: "agent", ref: "team/second@v2" });
  assert.equal(filesBox.children[1], definitionSection, "the cached section returns below the rebuilt Files content");
  assert.match(serialized(definitionSection), /Second/);
});
