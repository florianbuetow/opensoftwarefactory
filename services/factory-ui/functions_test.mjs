import test from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import vm from "node:vm";

function loadScript(path, ctx) {
  const code = fs.readFileSync(path, "utf8");
  return vm.runInNewContext(code + "\n;FunctionsLogic;", ctx, { filename: path });
}

test("FunctionsLogic highlights Go safely, escapes HTML, parses go.mod imports and computes line offsets", () => {
  const ctx = {};
  const L = loadScript("services/factory-ui/web/functions.js", ctx);
  assert.ok(L, "FunctionsLogic should be exposed");

  const highlighted = L.highlightGo('package main\n// <script>alert(1)</script>\nfunc Run() { return "ok" }');
  assert.ok(highlighted.includes('<span class="go-kw">package</span>'));
  assert.ok(highlighted.includes('<span class="go-kw">func</span>'));
  assert.ok(!highlighted.includes("<script>"), "must escape HTML in comments/code");
  assert.ok(highlighted.includes("&lt;script&gt;"));

  const imports = L.parseImportsFromGoMod(`module factory/function
go 1.24
require (
  factory/sdk v0.0.0
  example.com/greeter v1.0.0
  example.com/indirect v0.1.0 // indirect
)`);
  assert.deepEqual(JSON.parse(JSON.stringify(imports)), [{ path: "example.com/greeter", version: "v1.0.0" }]);

  assert.equal(L.buildStatusText({ buildStatus: "not_built" }), "Not built");
  assert.equal(L.buildStatusText({ buildStatus: "building" }), "Building");
  assert.equal(L.buildStatusText({ buildStatus: "failed" }), "Failed");
  assert.equal(L.buildStatusText({ buildStatus: "built", buildDurationMS: 420, wasmSize: 2 * 1024 * 1024 }), "Built · 420 ms · 2.00 MB");

  assert.equal(L.lineToOffset("a\nbb\nccc", 1), 0);
  assert.equal(L.lineToOffset("a\nbb\nccc", 2), 2);
  assert.equal(L.lineToOffset("a\nbb\nccc", 3), 5);

  assert.equal(L.parseDescriptionFromYAML('description: "Counts CSV rows"\nsdk_version: "v1"'), "Counts CSV rows");
  assert.deepEqual(JSON.parse(JSON.stringify(L.parseTestsFile('{"cases":[{"name":"c1"}]}'))), [{ name: "c1" }]);
});

test("Navigation places Functions after Agents in Factory group and G then F shortcut works", () => {
  const appSrc = fs.readFileSync("services/factory-ui/web/app.js", "utf8");
  const navMatch = appSrc.match(/name:\s*"Factory"[^\n]+pages:\s*\[([^\]]+)\]/);
  assert.ok(navMatch, "Factory nav group should exist");
  const pages = navMatch[1].split(",").map((s) => s.trim().replace(/"/g, ""));
  const agentIdx = pages.indexOf("agents");
  const fnIdx = pages.indexOf("functions");
  assert.ok(agentIdx >= 0 && fnIdx === agentIdx + 1, `Expected functions right after agents, got ${pages}`);

  const scSrc = fs.readFileSync("services/factory-ui/web/shortcuts.js", "utf8");
  assert.ok(scSrc.includes('["f", "functions", "Functions"]'), "G then F shortcut should be registered");
});
