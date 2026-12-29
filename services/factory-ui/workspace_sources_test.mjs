import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import vm from "node:vm";

function form(locked) {
  const script = readFileSync(new URL("web/app.js", import.meta.url), "utf8");
  const ctx = { h(tag, props, ...children) {
    return { tag, ...props, children, value: tag === "select" ? children[0].value : props.value };
  } };
  vm.runInNewContext(script.slice(script.indexOf("function workspaceSources(")), ctx);
  const manifest = { pods: ["web", "api"].map(alias => ({
    execution: alias === "web" ? "root/child" : "root", alias,
    checkouts: [{ alias: "default", repository: "test-" + alias, source_branch: "main", source_commit: "a".repeat(40) }],
  })) };
  return ctx.workspaceEditor(ctx.workspaceSources(manifest), locked, []);
}

const plain = value => JSON.parse(JSON.stringify(value));

test("backtest locks every remote, branch and SHA but allows a bijective target rename", () => {
  const editor = form(true);
  for (const row of editor.elements) {
    assert.ok(row.children.slice(-3).every(label => label.children[1].disabled));
  }
  editor.setRemap(true);
  const mapping = editor.elements[0].children[2];
  assert.equal(mapping.hidden, false);
  mapping.children[1].children[1].value = "client";
  assert.deepEqual(plain(editor.mapping()), [{
    from: { execution: "root/child", pod_alias: "web", checkout: "default" },
    to: { execution: "root/child", pod_alias: "client", checkout: "default" },
  }]);
  assert.deepEqual(plain(editor.changes()), []);
  editor.setRemap(false);
  assert.deepEqual(plain(editor.mapping()), []);
});

test("rerun submits exactly the edited source, using the destination key", () => {
  const editor = form(false);
  editor.setRemap(true);
  const row = editor.elements[1];
  row.children[2].children[1].children[1].value = "backend";
  const commit = row.children.at(-1).children[1];
  commit.value = "HEAD";
  assert.deepEqual(plain(editor.changes()), [{ execution: "root", pod_alias: "backend", checkout: "default", source_commit: "HEAD" }]);
  commit.value = "";
  assert.throws(() => editor.changes(), /commit hash/);
});
