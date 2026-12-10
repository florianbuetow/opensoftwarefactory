import assert from "node:assert/strict";
import fs from "node:fs";
import test from "node:test";
import vm from "node:vm";

const html = fs.readFileSync(new URL("web/index.html", import.meta.url), "utf8");
const style = fs.readFileSync(new URL("web/style.css", import.meta.url), "utf8");
const appJS = fs.readFileSync(new URL("web/app.js", import.meta.url), "utf8");
const chatsJS = fs.readFileSync(new URL("web/chats.js", import.meta.url), "utf8");
const runsJS = fs.readFileSync(new URL("web/runs.js", import.meta.url), "utf8");
const teamsJS = fs.readFileSync(new URL("web/teams.js", import.meta.url), "utf8");

test("index.html and style.css define Human > Chats page and orange .badge-chats styling", () => {
  assert.match(html, /id="tab-chats"/);
  assert.match(html, /src="chats\.js"/);
  assert.match(style, /\.badge-chats\s*\{\s*background:\s*#e06c1f/);
  assert.match(appJS, /name:\s*"Human"[\s\S]*?pages:\s*\["decisions",\s*"sessions",\s*"chats"\]/);
  assert.match(appJS, /badge-chats/);
});

test("refreshChats updates chatsState unreadTotal cleanly", async () => {
  const badge = { hidden: true, textContent: "", title: "" };
  let chatsResponse = { unread_total: 4, chats: [{ team: "teams/t1/s", unread: 4 }] };
  let navUpdated = 0;
  const context = {
    document: { addEventListener: () => {}, dispatchEvent: () => {} },
    Event: class { constructor(name) { this.type = name; } },
    api: async (_m, url) => {
      assert.equal(url, "/api/orchestrator/chats");
      return chatsResponse;
    },
    $: (id) => (id === "chats-badge" ? badge : null),
    activeTab: "metrics",
    tabs: {},
    updateNavCounts: () => { navUpdated++; },
    fitMenu: () => {},
  };
  vm.createContext(context);
  const start = appJS.indexOf("const chatsState =");
  const end = appJS.indexOf("// The factory's services");
  assert.ok(start >= 0 && end > start, "chatsState slice found in app.js");
  vm.runInContext(`${appJS.slice(start, end)}\nglobalThis.__chats = { chatsState, refreshChats };`, context);

  await context.__chats.refreshChats();
  assert.equal(context.__chats.chatsState.unreadTotal, 4);
  assert.equal(badge.hidden, false);
  assert.equal(badge.textContent, 4);
  assert.ok(navUpdated >= 1);

  chatsResponse = { unread_total: 0, chats: [] };
  await context.__chats.refreshChats();
  assert.equal(context.__chats.chatsState.unreadTotal, 0);
  assert.equal(badge.hidden, true);
  assert.equal(badge.textContent, "");

  chatsResponse = { unread_total: 2, chats: [{ team: "teams/t1/s", unread: 2 }] };
  await context.__chats.refreshChats();
  assert.equal(context.__chats.chatsState.unreadTotal, 2);
  context.api = async () => { throw new Error("orchestrator unavailable"); };
  await context.__chats.refreshChats();
  assert.equal(context.__chats.chatsState.loaded, false);
  assert.equal(context.__chats.chatsState.unreadTotal, 0);
  assert.equal(context.__chats.chatsState.chats.length, 0);
  assert.equal(badge.hidden, true);
  assert.equal(badge.textContent, "");
});

test("chats.js and teams.js expose Stop and Force stop buttons calling step shutdown", () => {
  for (const src of [chatsJS, teamsJS]) {
    assert.match(src, /\/api\/orchestrator\/runs\/\$\{encodeURIComponent\(trace\)\}\/steps\/\$\{encodeURIComponent\(step\)\}\/shutdown/);
    assert.match(src, /stopStep\("cooperative"\)/);
    assert.match(src, /stopStep\("forced"\)/);
  }
});

test("runs.js exposes Stop and Force stop buttons calling run shutdown endpoint", () => {
  assert.match(runsJS, /\/api\/orchestrator\/runs\/\$\{encodeURIComponent\(trace\)\}\/shutdown/);
  assert.match(runsJS, /stopRun\(trace, "cooperative"\)/);
  assert.match(runsJS, /stopRun\(trace, "forced"\)/);
});
