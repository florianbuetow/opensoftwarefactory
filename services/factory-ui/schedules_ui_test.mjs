import test from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import vm from "node:vm";

const read = (file) => fs.readFileSync(new URL(`web/${file}`, import.meta.url), "utf8");
const source = read("schedules.js");
const context = vm.createContext({ Intl });
vm.runInContext(`${source.slice(0, source.indexOf("// ---- Schedules page ----"))}; globalThis.L = SchedulesLogic;`, context);
const L = context.L;
const plain = (value) => JSON.parse(JSON.stringify(value));

test("schedules and workflows are sorted consistently", () => {
  const list = L.schedules({ schedules: [{ id: "2", name: "Weekly" }, { id: "1", name: "Daily" }] });
  assert.deepEqual(plain(list.map((s) => s.id)), ["1", "2"]);
  const flows = L.workflows({ workflows: [{ name: "b/two", version: 1, versions: [1] }, { name: "a/one", version: 3, versions: [1, 2, 3] }] });
  assert.deepEqual(plain(flows), [{ name: "a/one", versions: [3, 2, 1] }, { name: "b/two", versions: [1] }]);
});

test("schedule draft round-trips across empty, prompt, artifact, and per-schedule cooldown settings", () => {
  const base = {
    id: "s1",
    revision: "rev-1",
    name: "Hourly triage",
    workflow: "ops/triage",
    workflow_version: 2,
    cron: "0 * * * *",
    timezone: "Europe/Berlin",
    missed_policy: "catchup_one",
    overlap_policy: "skip",
    cooldown: "30m",
    cooldown_from: "finish",
    cooldown_scope: "workflow",
    cooldown_include_failed: false,
    enabled: true,
    input: { mode: "prompt", prompt: "Check queue", template: "default" },
  };
  const d = L.draft(base);
  assert.deepEqual(plain(L.problems(d)), []);
  assert.deepEqual(plain(L.body(base, d)), base);

  d.input_mode = "artifact";
  d.artifact_id = "tasks/daily/audit.md";
  assert.deepEqual(plain(L.problems(d)), []);
  assert.deepEqual(plain(L.body(base, d).input), { mode: "artifact", artifact_id: "tasks/daily/audit.md", template: "default" });

  d.input_mode = "empty";
  d.template = "";
  assert.deepEqual(plain(L.problems(d)), []);
  assert.deepEqual(plain(L.body(base, d).input), { mode: "empty" });
});

test("schedule validation flags missing required fields per input mode", () => {
  const emptyDraft = L.draft({});
  assert.deepEqual(plain(L.problems(emptyDraft)), ["Enter a name.", "Choose the workflow to start.", "Choose a timezone."]);
  assert.equal(emptyDraft.timezone, "");

  emptyDraft.timezone = "Europe/Berlin";
  emptyDraft.name = "Test";
  emptyDraft.workflow = "ops/triage";
  emptyDraft.version = 1;
  emptyDraft.input_mode = "prompt";
  assert.deepEqual(plain(L.problems(emptyDraft)), ["Enter a prompt."]);

  emptyDraft.input_mode = "artifact";
  assert.deepEqual(plain(L.problems(emptyDraft)), ["Choose an input artifact."]);
});

test("statusParts and runRowView build trace links and state chips", () => {
  const parts = L.statusParts({
    next_due_at: "2026-12-02T10:00:00Z",
    last_run_status: "Failed",
    state: {
      last_run_at: "2026-12-02T09:00:00Z",
      last_run_trace_id: "01937c6d1234567890abcdef12345678",
      last_error: "",
    },
  });
  assert.equal(parts.next, "2026-12-02T10:00:00Z");
  assert.equal(parts.lastTrace, "01937c6d1234567890abcdef12345678");

  const failedRow = L.runRowView({
    trace_id: "01937c6d1234567890abcdef12345678",
    kind: "catchup",
    decision: "catchup",
    status: "Failed",
    error: "step timed out",
  });
  assert.equal(failedRow.hash, "#runs/01937c6d1234567890abcdef12345678");
  assert.equal(failedRow.blobHash, "#artifacts?trace=01937c6d1234567890abcdef12345678");
  assert.equal(failedRow.kind, "Catch-up");
  assert.equal(failedRow.chipState, "failed");
  assert.equal(failedRow.chipWord, "Failed");
  assert.equal(failedRow.detail, "step timed out");

  const skippedRow = L.runRowView({
    kind: "skipped",
    decision: "skipped_cooldown",
    status: "Skipped",
    reason: "Skipped due to 30m cooldown",
  });
  assert.equal(skippedRow.hash, "");
  assert.equal(skippedRow.kind, "Skipped (cooldown)");
  assert.equal(skippedRow.chipState, "idle");
  assert.equal(skippedRow.chipWord, "Skipped");
});

test("timezone list and typeahead filter match IANA timezones", () => {
  const zones = L.timezones();
  assert.ok(zones.includes("Europe/Amsterdam"));
  assert.deepEqual(plain(zones), plain([...zones].sort((a, b) => a.localeCompare(b))));
  assert.deepEqual(plain(L.timezoneMatches(zones, "UTC")).slice(0, 1), ["UTC"]);
  assert.deepEqual(plain(L.timezoneMatches(zones, "Not/AZone")), []);
  assert.deepEqual(plain(L.filterTimezones(["UTC", "Europe/Amsterdam", "Europe/Berlin", "America/New_York"], "amst")), ["Europe/Amsterdam"]);
  assert.deepEqual(plain(L.filterTimezones(["UTC", "Europe/Amsterdam", "America/New_York"], "new york")), ["America/New_York"]);
  assert.equal(L.cooldownEnabled("0s"), false);
  assert.equal(L.cooldownEnabled("30m"), true);
});

test("Schedules page is wired into index.html and app.js", () => {
  const html = read("index.html");
  assert.match(html, /id="tab-schedules"[^>]*>\s*<div class="panel list-panel">\s*<div class="panel-head"><h2>Schedules<\/h2><span id="schedule-new-slot">/);
  assert.match(html, /<script src="schedules\.js"><\/script>/);
  const app = read("app.js");
  assert.match(app, /name: "schedules", title: "Schedules"/);
  assert.match(app, /schedules: \[\{ column: "\.list-panel"/);
});

test("repeat rules round-trip through the stored cron expression", () => {
  const cases = [
    ["*/15 * * * *", { repeat: "minutes", every: 15 }],
    ["5 * * * *", { repeat: "hourly", minute: 5 }],
    ["30 9 * * *", { repeat: "daily", time: "09:30" }],
    ["0 8 * * 1-5", { repeat: "weekdays", time: "08:00" }],
    ["0 17 * * 1,3,5", { repeat: "weekly", time: "17:00", days: [1, 3, 5] }],
    ["15 6 28 * *", { repeat: "monthly", time: "06:15", day: 28 }],
  ];
  for (const [cron, expected] of cases) {
    const rule = L.ruleFromCron(cron);
    for (const [key, value] of Object.entries(expected)) assert.deepEqual(plain(rule[key]), value, `${cron} ${key}`);
    assert.equal(L.cronFromRule(rule), cron);
  }
  for (const custom of ["0 9 1 1 *", "*/7 * * * *", "0 9-17 * * *", "@daily", ""]) assert.equal(L.ruleFromCron(custom), null, custom);
  assert.equal(L.cronFromRule(L.defaultRule("weekly")), "0 9 * * 1");
});
