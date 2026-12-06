import assert from "node:assert/strict";
import fs from "node:fs";
import vm from "node:vm";
import test from "node:test";
const app = fs.readFileSync(new URL("web/app.js", import.meta.url), "utf8");
const helper = app.slice(app.indexOf("function h("), app.indexOf("// createTree"));
const dialogSection = app.slice(app.indexOf("// openDialog shows"), app.indexOf("// pool runs"));
const style = fs.readFileSync(new URL("web/style.css", import.meta.url), "utf8");
test("DOM helper sets datalist through attribute without assigning readonly input.list", () => {
  class Element {
    constructor(tag) { this.tagName = tag; this.attributes = {}; this.children = []; this.value = ""; }
    get list() { return null; }
    setAttribute(k, v) { this.attributes[k] = v; }
    append(v) { this.children.push(v); }
  }
  const ctx = { document: { createElement: (tag) => new Element(tag) }, Node: Element };
  vm.runInNewContext(`"use strict"; ${helper}`, ctx);
  for (const name of ["workflow", "agent"]) {
    const field = ctx.h("input", { list: `evaluation-${name}-options`, value: "test" });
    assert.equal(field.attributes.list, `evaluation-${name}-options`);
    assert.equal(field.value, "test");
  }
});
test("confirmAction separates the question title from warning/loss notes and auto-adjusts dialog overflow", async () => {
  class Element {
    constructor(tag) {
      this.tagName = tag;
      this.attributes = {};
      this.children = [];
      this.className = "";
      this.onclick = null;
      this.listeners = new Map();
    }
    setAttribute(k, v) { this.attributes[k] = v; }
    append(...nodes) { this.children.push(...nodes); }
    addEventListener(type, fn) { this.listeners.set(type, fn); }
    removeEventListener(type) { this.listeners.delete(type); }
    contains() { return false; }
    querySelectorAll() { return []; }
    focus() {}
    remove() {}
  }
  const appended = [];
  const ctx = {
    Node: Element,
    document: {
      createElement: (tag) => new Element(tag),
      body: { append: (el) => appended.push(el) },
    },
    window: { addEventListener() {}, removeEventListener() {} },
    requestAnimationFrame: (fn) => fn(),
    trapFocus: () => () => {},
    menu: {},
    closeMenu() {},
  };
  vm.runInNewContext(`"use strict"; ${helper}\n${dialogSection}`, ctx);

  const pending = ctx.confirmAction(
    "Destroy the dev pod on leetcode/01a23d71adfa7526be3ead4881fce206?\nWarning: a run still uses it (Leetcode / Solve · 2 min ago).\nWork that was not pushed is lost.",
    "Destroy",
  );
  const backdrop = appended.at(-1);
  const box = backdrop.children[0];
  assert.equal(box.className, "dialog confirm-dialog");
  assert.equal(box.attributes.style, undefined, "confirm-dialog leaves width to responsive CSS rules");
  const title = box.children[0].children[0];
  assert.deepEqual(title.children, ["Destroy the dev pod on leetcode/01a23d71adfa7526be3ead4881fce206?"]);
  const notes = box.children[1].children[0];
  assert.equal(notes.className, "confirm-notes");
  assert.equal(notes.children.length, 2);
  assert.equal(notes.children[0].className, "confirm-warning");
  assert.deepEqual(notes.children[0].children, ["Warning: a run still uses it (Leetcode / Solve · 2 min ago)."]);
  assert.deepEqual(notes.children[1].children, ["Work that was not pushed is lost."]);

  box.children[2].children[0].onclick();
  assert.equal(await pending, false);

  assert.match(style, /\.dialog\.confirm-dialog\s*\{\s*width:\s*fit-content;\s*min-width:\s*min\(440px,\s*calc\(100vw - 32px\)\);\s*max-width:\s*min\(680px,\s*calc\(100vw - 32px\)\);\s*\}/);
  assert.match(style, /\.dialog-title\s*\{[^}]*min-width:\s*0;[^}]*overflow-wrap:\s*anywhere;[^}]*\}/);
});

test("openDialog passes dismissal reason to beforeClose and blocks backdrop dismissal until confirmed", async () => {
  class Element {
    constructor(tag) {
      this.tagName = tag;
      this.attributes = {};
      this.children = [];
      this.className = "";
      this.onclick = null;
      this.listeners = new Map();
      this.removed = false;
    }
    setAttribute(k, v) { this.attributes[k] = v; }
    append(...nodes) { this.children.push(...nodes); }
    addEventListener(type, fn) { this.listeners.set(type, fn); }
    removeEventListener(type) { this.listeners.delete(type); }
    contains() { return false; }
    querySelectorAll() { return []; }
    focus() {}
    remove() { this.removed = true; }
  }
  const appended = [];
  const ctx = {
    Node: Element,
    document: {
      createElement: (tag) => new Element(tag),
      body: { append: (el) => appended.push(el) },
    },
    window: { addEventListener() {}, removeEventListener() {} },
    requestAnimationFrame: (fn) => fn(),
    trapFocus: () => () => {},
    menu: {},
    closeMenu() {},
  };
  vm.runInNewContext(`"use strict"; ${helper}\n${dialogSection}`, ctx);

  const reasons = [];
  let allow = false;
  ctx.openDialog({
    title: "Import",
    body: new Element("div"),
    beforeClose: async (reason) => { reasons.push(reason); return allow; },
  });
  const backdrop = appended.at(-1);
  backdrop.listeners.get("pointerdown")({ target: backdrop });
  await new Promise((r) => setTimeout(r, 0));
  assert.deepEqual(reasons, ["backdrop"]);
  assert.equal(backdrop.removed, false, "stays open when beforeClose rejects");

  allow = true;
  backdrop.listeners.get("keydown")({ key: "Escape", stopPropagation() {} });
  await new Promise((r) => setTimeout(r, 0));
  assert.deepEqual(reasons, ["backdrop", "escape"]);
  assert.equal(backdrop.removed, true, "closes once beforeClose confirms");
});
