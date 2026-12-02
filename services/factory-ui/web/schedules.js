"use strict";
// Schedules page: recurring workflow triggers. Hash: #schedules. The sidebar lists the
// schedules, the content panel edits the selected one and shows its recent runs with
// clickable links into #runs/<trace_id>. Everything goes through /api/orchestrator/schedules.

// ---- Logic without the DOM (covered by schedules_ui_test.mjs) ----

const SchedulesLogic = (() => {
  // A schedule is edited as a repeat rule; the cron expression the orchestrator stores is
  // derived from it and never shown. A stored expression no rule can express is "custom".
  const REPEATS = [
    ["minutes", "Every few minutes"],
    ["hourly", "Every hour"],
    ["daily", "Every day"],
    ["weekdays", "Every weekday"],
    ["weekly", "Every week"],
    ["monthly", "Every month"],
  ];
  const MINUTE_STEPS = [5, 10, 15, 20, 30];
  const WEEKDAYS = [[1, "Mon"], [2, "Tue"], [3, "Wed"], [4, "Thu"], [5, "Fri"], [6, "Sat"], [0, "Sun"]];

  const pad2 = (n) => String(n).padStart(2, "0");
  const intIn = (text, min, max) => /^\d+$/.test(text) && Number(text) >= min && Number(text) <= max ? Number(text) : null;

  function defaultRule(repeat, from = {}) {
    return {
      repeat,
      every: from.every || 15,
      minute: from.minute ?? 0,
      time: from.time || "09:00",
      days: from.days?.length ? from.days : [1],
      day: from.day || 1,
    };
  }

  // ruleFromCron reads a five-field expression back into a rule, or null when no rule fits.
  function ruleFromCron(cron) {
    const parts = String(cron || "").trim().split(/\s+/);
    if (parts.length !== 5) return null;
    const [min, hour, dom, month, dow] = parts;
    if (month !== "*") return null;
    const step = /^\*\/(\d+)$/.exec(min);
    if (step && hour === "*" && dom === "*" && dow === "*" && MINUTE_STEPS.includes(Number(step[1]))) return defaultRule("minutes", { every: Number(step[1]) });
    const m = intIn(min, 0, 59);
    if (m === null) return null;
    if (hour === "*" && dom === "*" && dow === "*") return defaultRule("hourly", { minute: m });
    const hr = intIn(hour, 0, 23);
    if (hr === null) return null;
    const time = `${pad2(hr)}:${pad2(m)}`;
    if (dom === "*" && dow === "*") return defaultRule("daily", { time });
    if (dom === "*" && dow === "1-5") return defaultRule("weekdays", { time });
    if (dom === "*" && /^[0-6](,[0-6])*$/.test(dow)) {
      const days = [...new Set(dow.split(",").map(Number))];
      return defaultRule("weekly", { time, days });
    }
    const d = intIn(dom, 1, 31);
    if (d !== null && dow === "*") return defaultRule("monthly", { time, day: d });
    return null;
  }

  // cronFromRule writes the five-field expression for a rule.
  function cronFromRule(rule) {
    const [hr, m] = String(rule.time || "").split(":").map(Number);
    const at = `${Number.isInteger(m) ? m : 0} ${Number.isInteger(hr) ? hr : 0}`;
    switch (rule.repeat) {
      case "minutes": return `*/${rule.every} * * * *`;
      case "hourly": return `${rule.minute} * * * *`;
      case "daily": return `${at} * * *`;
      case "weekdays": return `${at} * * 1-5`;
      case "weekly": return `${at} * * ${[...rule.days].sort((a, b) => a - b).join(",")}`;
      case "monthly": return `${at} ${rule.day} * *`;
      default: return "";
    }
  }

  const MISSED_POLICIES = [
    ["skip", "Skip missed"],
    ["catchup_one", "One catch-up after restart"],
  ];
  const OVERLAP_POLICIES = [
    ["skip", "Skip while active"],
    ["allow", "Allow concurrent"],
  ];
  const COOLDOWN_FROM = [
    ["start", "Run start"],
    ["finish", "Run finish"],
  ];
  const COOLDOWN_SCOPE = [
    ["schedule", "This schedule"],
    ["workflow", "Any run of workflow"],
  ];
  const INPUT_MODES = [
    ["empty", "Empty"],
    ["prompt", "Prompt"],
    ["artifact", "Artifact"],
  ];
  const KIND_LABELS = {
    scheduled: "Scheduled",
    catchup: "Catch-up",
    manual: "Manual",
    skipped: "Skipped",
  };
  const DECISION_LABELS = {
    started: "Scheduled",
    catchup: "Catch-up",
    manual: "Manual",
    skipped_cooldown: "Skipped (cooldown)",
    skipped_overlap: "Skipped (active run)",
    skipped_missed: "Skipped (missed)",
    error: "Error",
  };
  function timezones() {
    let zones = [];
    try {
      if (typeof Intl.supportedValuesOf === "function") zones = Intl.supportedValuesOf("timeZone");
    } catch { /* fallback below */ }
    // The browser's IANA database is the only source: no zone is pinned, preferred, or assumed.
    return [...zones].sort((a, b) => a.localeCompare(b));
  }

  // isTimezone says whether the browser accepts a name as an IANA timezone.
  function isTimezone(name) {
    try { new Intl.DateTimeFormat(undefined, { timeZone: name }); return true; } catch { return false; }
  }

  // timezoneMatches filters the listed zones and also offers the typed name when the browser
  // accepts it but does not list it, such as UTC or Etc/GMT+1.
  function timezoneMatches(zones, query) {
    const matches = filterTimezones(zones, query);
    const typed = String(query || "").trim();
    if (typed && !matches.some((z) => z.toLowerCase() === typed.toLowerCase()) && isTimezone(typed)) matches.unshift(typed);
    return matches;
  }

  function filterTimezones(zones, query) {
    const q = String(query || "").trim().toLowerCase().replace(/\s+/g, "_");
    if (!q) return zones;
    const exactStart = [];
    const subMatch = [];
    for (const z of zones) {
      const lower = z.toLowerCase();
      if (lower.startsWith(q) || lower.split("/").some((part) => part.startsWith(q))) exactStart.push(z);
      else if (lower.includes(q)) subMatch.push(z);
    }
    return [...exactStart, ...subMatch];
  }

  function cooldownEnabled(raw) {
    const text = String(raw || "").trim();
    if (!text) return false;
    return !/^0+(?:ns|us|µs|ms|s|m|h)?$/.test(text);
  }

  function schedules(answer) {
    const rows = Array.isArray(answer) ? answer : answer?.schedules || answer?.items || [];
    return rows.filter((s) => s && s.id).sort((a, b) => String(a.name || "").localeCompare(String(b.name || "")));
  }

  function workflows(answer) {
    const rows = Array.isArray(answer) ? answer : answer?.workflows || [];
    const byName = new Map();
    for (const w of rows) {
      if (!w?.name) continue;
      const versions = (w.versions?.length ? w.versions : [w.version]).map((v) => Number(v?.version ?? v)).filter((v) => v > 0);
      byName.set(w.name, [...new Set([...(byName.get(w.name) || []), ...versions])].sort((a, b) => b - a));
    }
    return [...byName].map(([name, versions]) => ({ name, versions })).sort((a, b) => a.name.localeCompare(b.name));
  }

  function draft(s = {}) {
    const input = s.input || {};
    return {
      name: s.name || "",
      workflow: s.workflow || "",
      version: Number(s.workflow_version) || 0,
      cron: s.cron || "0 * * * *",
      timezone: s.timezone || "",
      missed_policy: s.missed_policy || "skip",
      overlap_policy: s.overlap_policy || "skip",
      cooldown: s.cooldown || "0s",
      cooldown_from: s.cooldown_from || "start",
      cooldown_scope: s.cooldown_scope || "schedule",
      cooldown_include_failed: s.cooldown_include_failed !== undefined ? !!s.cooldown_include_failed : true,
      input_mode: input.mode || "empty",
      prompt: input.prompt || "",
      artifact_id: input.artifact_id || "",
      template: input.template || "",
      enabled: !!s.enabled,
    };
  }

  const same = (a, b) => JSON.stringify(a) === JSON.stringify(b);

  function problems(d) {
    const out = [];
    if (!d.name.trim()) out.push("Enter a name.");
    if (!d.workflow || !d.version) out.push("Choose the workflow to start.");
    if (!d.cron.trim()) out.push("Choose when the schedule repeats.");
    if (!d.timezone.trim()) out.push("Choose a timezone.");
    if (d.input_mode === "prompt" && !d.prompt.trim()) out.push("Enter a prompt.");
    if (d.input_mode === "artifact" && !d.artifact_id.trim()) out.push("Choose an input artifact.");
    return out;
  }

  function body(s, d) {
    const input = { mode: d.input_mode };
    if (d.input_mode === "prompt") input.prompt = d.prompt;
    if (d.input_mode === "artifact") input.artifact_id = d.artifact_id.trim();
    if (d.input_mode !== "empty" && d.template) input.template = d.template;
    const out = {
      name: d.name.trim(),
      workflow: d.workflow,
      workflow_version: d.version,
      cron: d.cron.trim(),
      timezone: d.timezone.trim(),
      missed_policy: d.missed_policy,
      overlap_policy: d.overlap_policy,
      cooldown: d.cooldown.trim() || "0s",
      cooldown_from: d.cooldown_from,
      cooldown_scope: d.cooldown_scope,
      cooldown_include_failed: !!d.cooldown_include_failed,
      enabled: !!d.enabled,
      input,
    };
    if (s?.id) out.id = s.id;
    if (s?.revision) out.revision = s.revision;
    return out;
  }

  function shortTrace(trace) {
    if (!trace || trace.length <= 10) return trace || "";
    return `${trace.slice(0, 4)}…${trace.slice(-4)}`;
  }

  function statusParts(view = {}) {
    const st = view.state || {};
    const next = typeof view.next_due_at === "string" && !view.next_due_at.startsWith("0001") ? view.next_due_at : "";
    const lastRunAt = typeof st.last_run_at === "string" && !st.last_run_at.startsWith("0001") ? st.last_run_at : "";
    return {
      error: st.last_error || "",
      next,
      lastRunAt,
      lastTrace: st.last_run_trace_id || "",
      lastRunStatus: view.last_run_status || "",
      lastDecision: st.last_decision || "",
    };
  }

  function runRowView(item = {}) {
    const trace = item.trace_id || "";
    const status = item.status || "";
    const kind = DECISION_LABELS[item.decision] || KIND_LABELS[item.kind] || item.kind || "Scheduled";
    let chipState = "idle";
    let chipWord = status || "Unknown";
    if (status === "Skipped") {
      chipState = "idle";
      chipWord = "Skipped";
    } else if (status === "Error") {
      chipState = "failed";
      chipWord = "Error";
    } else if (status) {
      if (status === "Running") chipState = "running";
      else if (status === "Completed") chipState = "done";
      else if (status === "Blocked") chipState = "blocked";
      else chipState = "failed";
      chipWord = status;
    }
    const detail = item.error || item.reason || (trace ? shortTrace(trace) : "");
    return {
      trace,
      hash: trace ? `#runs/${encodeURIComponent(trace)}` : "",
      blobHash: trace ? `#artifacts?trace=${encodeURIComponent(trace)}` : "",
      kind,
      chipState,
      chipWord,
      detail,
      tooltip: item.error || item.reason || trace || "",
    };
  }

  return {
    REPEATS, MINUTE_STEPS, WEEKDAYS, defaultRule, ruleFromCron, cronFromRule, MISSED_POLICIES, OVERLAP_POLICIES, COOLDOWN_FROM, COOLDOWN_SCOPE, INPUT_MODES,
    timezones, filterTimezones, timezoneMatches, cooldownEnabled, schedules, workflows, draft, same, problems, body, shortTrace, statusParts, runRowView,
  };
})();

// ---- Schedules page ----

(() => {
  const API = "/api/orchestrator/schedules";
  const L = SchedulesLogic;
  const enc = encodeURIComponent;
  const SELECTED_KEY = "factory.schedules.selected";
  const ALL_TIMEZONES = L.timezones();
  const state = {
    items: [], flows: [], templates: ["default"], tasks: [],
    current: null, form: null, stored: null,
    runs: [], preview: [], previewError: "",
    loaded: false, error: "", active: false, request: 0, saving: false, runningNow: false, problems: [],
    timer: null, previewTimer: null,
  };
  const rows = $("schedule-list"), main = $("schedule-main");

  const nameOf = (s) => s.name || "New schedule";
  const dirty = () => !!state.current && !L.same(state.form, state.stored);
  const remember = (id) => { try { localStorage.setItem(SELECTED_KEY, id); } catch { /* storage unavailable */ } };
  const remembered = () => { try { return localStorage.getItem(SELECTED_KEY) || ""; } catch { return ""; } };
  const field = (label, control, tip, extraClass = "") => h("div", { className: `field${extraClass ? ` ${extraClass}` : ""}` }, h("label", { htmlFor: control.id, title: tip }, label), control);

  function renderList() {
    const listed = state.current && !state.current.revision ? [state.current, ...state.items] : state.items;
    const empty = $("schedule-empty");
    if (state.error) { rows.replaceChildren(); fill(empty, errorPanel(state.error)); fill(main); return; }
    fill(empty, state.loaded && !listed.length ? emptyPanel("No schedules yet") : null);
    rows.replaceChildren(...listed.map((s) => {
      const li = h("li", {
        role: "option", tabIndex: 0,
        "aria-selected": String(s === state.current || (!!s.id && s.id === state.current?.id)),
      }, h("div", { className: s.enabled ? "row-title" : "row-title schedule-disabled", title: s.enabled ? undefined : "Disabled" }, nameOf(s)));
      li.onclick = () => select(s);
      li.onkeydown = (ev) => { if (ev.key === "Enter" || ev.key === " ") { ev.preventDefault(); select(s); } };
      li.oncontextmenu = (ev) => openMenu(ev, [
        ...(s.revision ? [
          ["Duplicate", () => duplicate(s), "", `Creates a copy of ${nameOf(s)}`],
          ["Delete", () => remove(s), "danger", `Deletes ${nameOf(s)}`],
          "-",
        ] : []),
        ["New schedule", create, "", "Adds a schedule"],
      ]);
      return li;
    }));
  }

  function statusLine() {
    const s = state.current, parts = L.statusParts(s);
    const sep = () => h("span", { className: "sep" }, "·");
    if (!s.revision) return h("div", { className: "run-meta" }, h("span", {}, "Not saved yet"));
    const chip = parts.error
      ? statusChip("failed", "Failing", parts.error)
      : s.enabled
        ? statusChip("done", "Enabled")
        : statusChip("idle", "Disabled");
    const items = [chip];
    if (parts.next) items.push(sep(), h("span", {}, "Next ", timeEl(parts.next)));
    if (parts.lastRunAt && parts.lastTrace) {
      items.push(sep(), h("a", {
        className: "inline-link",
        href: `#runs/${enc(parts.lastTrace)}`,
        title: `Open last run (${parts.lastTrace})`,
      }, "Last run ", timeEl(parts.lastRunAt)));
    }
    return h("div", { className: "run-meta" }, ...items);
  }

  function previewText() {
    if (state.previewError) return h("span", { className: "error-text" }, state.previewError);
    if (!state.preview.length) return h("span", { className: "muted" }, "Preview unavailable");
    const tz = state.form?.timezone;
    if (!tz) return h("span", { className: "muted" }, "Preview unavailable");
    const formatted = state.preview.slice(0, 3).map((iso) => {
      try {
        return new Intl.DateTimeFormat(undefined, { timeZone: tz, dateStyle: "short", timeStyle: "short" }).format(new Date(iso));
      } catch {
        return iso;
      }
    });
    return h("span", { className: "muted", title: state.preview.join("\n") }, `Next: ${formatted.join(" · ")}`);
  }

  async function refreshPreview() {
    const d = state.form;
    if (!d || !d.cron.trim() || !d.timezone.trim()) {
      state.preview = []; state.previewError = "";
      $("schedule-preview")?.replaceChildren(previewText());
      return;
    }
    try {
      const res = await api("POST", `${API}/preview`, { cron: d.cron, timezone: d.timezone, count: 5 });
      if (state.form !== d) return;
      state.preview = Array.isArray(res.next) ? res.next : [];
      state.previewError = "";
    } catch (err) {
      if (state.form !== d) return;
      state.preview = [];
      state.previewError = err.message || "Invalid schedule";
    }
    $("schedule-preview")?.replaceChildren(previewText());
  }

  function schedulePreview() {
    clearTimeout(state.previewTimer);
    state.previewTimer = setTimeout(refreshPreview, 250);
  }

  // Searchable typeahead picker backed by openPopover, used for timezones and task artifacts.
  function searchablePicker(id, value, options, placeholder, emptyLabel, onSelect, match = L.filterTimezones) {
    const trigger = h("button", {
      type: "button",
      id,
      className: "multi-select-trigger",
      "aria-haspopup": "listbox",
      title: value || placeholder,
    }, value || placeholder);

    const open = () => {
      const search = h("input", {
        type: "search",
        className: "typeahead-search",
        placeholder,
        "aria-label": placeholder,
        autocomplete: "off",
        spellcheck: "false",
      });
      const list = h("div", { className: "typeahead-list", role: "listbox" });
      let matches = [];
      let activeIndex = 0;

      const choose = (chosen) => {
        popover.close();
        onSelect(chosen);
        $(id)?.focus();
      };

      const renderOptions = () => {
        matches = match(options, search.value).slice(0, 80);
        if (activeIndex >= matches.length) activeIndex = Math.max(0, matches.length - 1);
        if (!matches.length) {
          list.replaceChildren(h("div", { className: "typeahead-empty muted" }, emptyLabel));
          return;
        }
        list.replaceChildren(...matches.map((opt, idx) => {
          const btn = h("button", {
            type: "button",
            role: "option",
            "aria-selected": String(opt === value),
            className: idx === activeIndex ? "typeahead-active" : "",
            onclick: () => choose(opt),
          }, opt);
          return btn;
        }));
      };

      search.oninput = () => { activeIndex = 0; renderOptions(); };
      search.onkeydown = (ev) => {
        if (!matches.length) return;
        if (ev.key === "ArrowDown") {
          ev.preventDefault();
          activeIndex = (activeIndex + 1) % matches.length;
          renderOptions();
          list.children[activeIndex]?.scrollIntoView({ block: "nearest" });
        } else if (ev.key === "ArrowUp") {
          ev.preventDefault();
          activeIndex = (activeIndex - 1 + matches.length) % matches.length;
          renderOptions();
          list.children[activeIndex]?.scrollIntoView({ block: "nearest" });
        } else if (ev.key === "Enter") {
          ev.preventDefault();
          choose(matches[activeIndex]);
        }
      };

      renderOptions();
      const popover = openPopover(trigger, h("div", { className: "typeahead-popover" },
        h("div", { className: "typeahead-search-wrap" }, search),
        list), () => $(id)?.focus());
    };

    trigger.onclick = open;
    trigger.onkeydown = (ev) => {
      if (ev.key === "ArrowDown") { ev.preventDefault(); open(); }
    };
    return trigger;
  }

  function renderRunsSection() {
    const box = $("schedule-runs-box");
    if (!box) return;
    if (!state.current?.revision) { box.hidden = true; box.replaceChildren(); return; }
    box.hidden = false;
    if (!state.runs.length) {
      box.replaceChildren(h("h3", { className: "section-title" }, "Recent runs"), h("div", { className: "muted" }, "No runs yet"));
      return;
    }
    const body = h("tbody", {}, ...state.runs.map((item) => {
      const row = L.runRowView(item);
      const tr = h("tr", {
        className: row.trace ? "schedule-run-row clickable" : "schedule-run-row",
        tabIndex: row.trace ? 0 : -1,
        title: row.tooltip || undefined,
      },
      h("td", {}, item.time ? timeEl(item.time) : ""),
      h("td", {}, row.kind),
      h("td", {}, statusChip(row.chipState, row.chipWord, item.error || item.reason || "")),
      h("td", { className: row.trace && !item.error ? "mono" : "" }, row.detail));
      if (row.trace) {
        tr.onclick = () => { location.hash = row.hash; };
        tr.onkeydown = (ev) => {
          if (ev.key === "Enter" || ev.key === " ") { ev.preventDefault(); location.hash = row.hash; }
        };
        tr.oncontextmenu = (ev) => openMenu(ev, [
          ["Open run", () => { location.hash = row.hash; }, "", "Opens the run graph, outputs, and trace"],
          ["View in Blobstore", () => { location.hash = row.blobHash; }, "", "Opens the run objects in Blobstore"],
        ]);
      }
      return tr;
    }));
    const table = h("table", { className: "data-table schedule-runs-table" },
      h("thead", {}, h("tr", {},
        h("th", {}, "Time"), h("th", {}, "Trigger"), h("th", {}, "Status"), h("th", {}, "Run / Reason"))),
      body);
    box.replaceChildren(h("h3", { className: "section-title" }, "Recent runs"), table);
  }

  function renderForm() {
    if (state.error) return;
    const s = state.current, d = state.form;
    if (!s || !d) { fill(main); return; }

    const names = state.flows.map((w) => w.name);
    const name = h("input", { id: "schedule-name", value: d.name, placeholder: "Not set" });
    name.oninput = () => { d.name = name.value; sync(); };

    const gone = d.workflow && !names.includes(d.workflow);
    const workflow = h("select", { id: "schedule-workflow" }, h("option", { value: "" }, "Not set"),
      ...names.map((value) => h("option", { value, selected: value === d.workflow }, titleCase(value))),
      gone ? h("option", { value: d.workflow, selected: true }, `${titleCase(d.workflow)} (missing)`) : null);
    const versions = state.flows.find((w) => w.name === d.workflow)?.versions || [];
    const lost = d.version && !versions.includes(d.version);
    const version = h("select", { id: "schedule-version", disabled: !d.workflow, title: d.workflow ? undefined : "Needs a workflow" },
      ...versions.map((v, i) => h("option", { value: String(v), selected: v === d.version }, i ? `v${v}` : `v${v} (newest)`)),
      lost ? h("option", { value: String(d.version), selected: true }, `v${d.version} (missing)`) : null,
      d.workflow ? null : h("option", { value: "" }, "Not set"));
    workflow.onchange = () => {
      d.workflow = workflow.value;
      d.version = state.flows.find((w) => w.name === d.workflow)?.versions[0] || 0;
      renderForm(); $("schedule-workflow")?.focus();
    };
    version.onchange = () => { d.version = Number(version.value) || 0; fitWidth(version); sync(); };

    const enabled = h("input", { id: "schedule-enabled", type: "checkbox", checked: d.enabled });
    enabled.onchange = () => { d.enabled = enabled.checked; sync(); };

    // The schedule is chosen as a repeat rule; the cron expression is derived and never shown.
    const stored = L.ruleFromCron(d.cron);
    const rule = stored || L.defaultRule("custom");
    const applyRule = () => {
      d.cron = rule.repeat === "weekly" && !rule.days.length ? "" : L.cronFromRule(rule);
      sync();
      schedulePreview();
    };
    const repeat = h("select", { id: "schedule-repeat" },
      stored ? null : h("option", { value: "custom", selected: true }, "Custom"),
      ...L.REPEATS.map(([v, label]) => h("option", { value: v, selected: v === rule.repeat }, label)));
    repeat.onchange = () => {
      Object.assign(rule, L.defaultRule(repeat.value, rule));
      applyRule();
      renderForm(); $("schedule-repeat")?.focus();
    };
    const every = h("select", { id: "schedule-every" },
      ...L.MINUTE_STEPS.map((n) => h("option", { value: String(n), selected: n === rule.every }, `${n} minutes`)));
    every.onchange = () => { rule.every = Number(every.value); fitWidth(every); applyRule(); };
    const minutes = [...new Set([...Array.from({ length: 12 }, (_, i) => i * 5), rule.minute])].sort((a, b) => a - b);
    const minute = h("select", { id: "schedule-minute" },
      ...minutes.map((n) => h("option", { value: String(n), selected: n === rule.minute }, `:${String(n).padStart(2, "0")}`)));
    minute.onchange = () => { rule.minute = Number(minute.value); fitWidth(minute); applyRule(); };
    const time = h("input", { id: "schedule-time", type: "time", value: rule.time, required: true });
    time.onchange = () => { if (time.value) { rule.time = time.value; applyRule(); } };
    const day = h("select", { id: "schedule-day" },
      ...Array.from({ length: 31 }, (_, i) => i + 1).map((n) => h("option", { value: String(n), selected: n === rule.day }, String(n))));
    day.onchange = () => { rule.day = Number(day.value); fitWidth(day); applyRule(); };
    const weekdays = L.WEEKDAYS.map(([n, label]) => {
      const box = h("input", { id: `schedule-day-${n}`, type: "checkbox", checked: rule.days.includes(n) });
      box.onchange = () => {
        rule.days = box.checked ? [...rule.days, n] : rule.days.filter((x) => x !== n);
        applyRule();
      };
      return h("label", { htmlFor: box.id }, box, label);
    });
    const days = h("div", { id: "schedule-days", className: "schedule-days", role: "group", "aria-label": "Days of the week" }, ...weekdays);
    // Built only for the chosen repeat: a control can sit in one field at a time.
    const repeatFields = ({
      custom: () => [],
      minutes: () => [field("Every", every, "How often the schedule runs")],
      hourly: () => [field("At minute", minute, "Minutes past each hour")],
      daily: () => [field("At", time, "Time of day in the schedule's timezone")],
      weekdays: () => [field("At", time, "Time of day in the schedule's timezone, Monday to Friday")],
      weekly: () => [field("On", days, "Days of the week the schedule runs"), field("At", time, "Time of day in the schedule's timezone")],
      monthly: () => [field("On day", day, "Day of the month; months without this day are skipped"), field("At", time, "Time of day in the schedule's timezone")],
    })[rule.repeat]();

    const timezone = searchablePicker("schedule-timezone", d.timezone, ALL_TIMEZONES, "Search timezone", "No matching timezone", (next) => {
      d.timezone = next;
      renderForm();
    }, L.timezoneMatches);

    const missed = h("select", { id: "schedule-missed" },
      ...L.MISSED_POLICIES.map(([v, label]) => h("option", { value: v, selected: v === d.missed_policy }, label)));
    missed.onchange = () => { d.missed_policy = missed.value; fitWidth(missed); sync(); };

    const overlap = h("select", { id: "schedule-overlap" },
      ...L.OVERLAP_POLICIES.map(([v, label]) => h("option", { value: v, selected: v === d.overlap_policy }, label)));
    overlap.onchange = () => { d.overlap_policy = overlap.value; fitWidth(overlap); sync(); };

    const hasCooldown = L.cooldownEnabled(d.cooldown);
    const cdTip = hasCooldown ? undefined : "Needs a cooldown duration above 0s";
    const cooldown = h("input", { id: "schedule-cooldown", value: d.cooldown, placeholder: "0s" });
    cooldown.oninput = () => { d.cooldown = cooldown.value; sync(); };

    const cooldownFrom = h("select", { id: "schedule-cooldown-from", disabled: !hasCooldown, title: cdTip },
      ...L.COOLDOWN_FROM.map(([v, label]) => h("option", { value: v, selected: v === d.cooldown_from }, label)));
    cooldownFrom.onchange = () => { d.cooldown_from = cooldownFrom.value; fitWidth(cooldownFrom); sync(); };

    const cooldownScope = h("select", { id: "schedule-cooldown-scope", disabled: !hasCooldown, title: cdTip },
      ...L.COOLDOWN_SCOPE.map(([v, label]) => h("option", { value: v, selected: v === d.cooldown_scope }, label)));
    cooldownScope.onchange = () => { d.cooldown_scope = cooldownScope.value; fitWidth(cooldownScope); sync(); };

    const cooldownFailed = h("input", { id: "schedule-cooldown-failed", type: "checkbox", checked: d.cooldown_include_failed, disabled: !hasCooldown });
    cooldownFailed.onchange = () => { d.cooldown_include_failed = cooldownFailed.checked; sync(); };

    const inputMode = h("div", { className: "segmented", role: "radiogroup", "aria-label": "Input mode" },
      ...L.INPUT_MODES.map(([mode, label]) => h("button", {
        type: "button",
        role: "radio",
        "aria-checked": String(d.input_mode === mode),
        onclick: () => { d.input_mode = mode; renderForm(); },
      }, label)));

    const template = h("select", { id: "schedule-template" },
      h("option", { value: "" }, "No template"),
      ...state.templates.map((t) => h("option", { value: t, selected: t === d.template }, titleCase(t))));
    template.onchange = () => { d.template = template.value; fitWidth(template); sync(); };

    let inputDetail = null;
    if (d.input_mode === "prompt") {
      const prompt = h("textarea", {
        id: "schedule-prompt",
        className: "schedule-prompt",
        rows: 4,
        value: d.prompt,
        placeholder: "Prompt text passed to the workflow",
      });
      prompt.oninput = () => { d.prompt = prompt.value; sync(); };
      inputDetail = h("div", { className: "field" }, h("label", { htmlFor: prompt.id }, "Prompt"), prompt);
    } else if (d.input_mode === "artifact") {
      const artifact = h("input", {
        id: "schedule-artifact",
        value: d.artifact_id,
        placeholder: "tasks/collection/task.md",
      });
      artifact.oninput = () => { d.artifact_id = artifact.value; sync(); };
      const browse = state.tasks.length
        ? searchablePicker("schedule-artifact-browse", "Browse tasks", state.tasks, "Filter task files", "No matching task file", (chosen) => {
          d.artifact_id = chosen;
          renderForm();
        })
        : null;
      inputDetail = h("div", { className: "field" },
        h("label", { htmlFor: artifact.id, title: "Blobstore object ID read at trigger time and copied into runs/<trace>/input" }, "Artifact path"),
        h("div", { className: "schedule-artifact-row" }, artifact, browse));
    }

    const runNowBtn = h("button", { type: "button", id: "schedule-run-now", onclick: runNow }, "Run now");
    const cancel = h("button", { type: "button", id: "schedule-cancel", onclick: discard }, "Cancel");
    const save = h("button", { type: "submit", id: "schedule-save", className: "primary" }, "Save");

    const form = h("form", {
      className: "step-form schedule-form",
      noValidate: true,
      onsubmit: (ev) => { ev.preventDefault(); store(); },
    },
    h("div", { className: "schedule-group" },
      h("div", { className: "field-row" },
        field("Name", name, undefined, "field-grow"),
        field("Workflow", workflow, "The workflow this schedule starts"),
        field("Version", version, "Pinned workflow version"),
        h("div", { className: "field check-field" },
          h("label", { htmlFor: enabled.id, title: "Unticked, the schedule does not trigger runs" }, enabled, "Enabled")))),

    h("div", { className: "schedule-group" },
      h("h3", { className: "schedule-group-title" }, "Schedule"),
      h("div", { className: "field-row" },
        field("Repeat", repeat, stored ? "How often the schedule runs" : "Set outside this form; choose a repeat to replace it"),
        ...repeatFields,
        field("Timezone", timezone, "IANA timezone the times are in")),
      h("div", { id: "schedule-preview", className: "schedule-preview" }, previewText())),

    h("div", { className: "schedule-group" },
      h("h3", { className: "schedule-group-title" }, "Input"),
      h("div", { className: "schedule-input-head" },
        h("div", { className: "field" }, inputMode),
        d.input_mode !== "empty" ? field("Template", template, "Optional task template from templates/tasks/") : null),
      inputDetail),

    h("div", { className: "schedule-group" },
      h("h3", { className: "schedule-group-title" }, "Policies"),
      h("div", { className: "field-row" },
        field("Missed due dates", missed, "Whether missed runs after downtime are skipped or trigger one catch-up run"),
        field("Overlap", overlap, "Whether a new scheduled run is skipped while an earlier run is still active")),
      h("div", { className: "field-row" },
        field("Cooldown", cooldown, "Minimum time between runs (such as 30m, or 0s to disable)"),
        field("Measure from", cooldownFrom, cdTip || "Anchor timestamp for cooldown"),
        field("Scope", cooldownScope, cdTip || "Whether cooldown checks only this schedule's runs or any run of the workflow"),
        h("div", { className: "field check-field" },
          h("label", { htmlFor: cooldownFailed.id, title: cdTip || "Count failed or cancelled runs when checking cooldown" }, cooldownFailed, "Count failed runs")))),

    h("div", { className: "intake-problems error-text", id: "schedule-problems", role: "alert" }),
    h("div", { className: "schedule-actions" },
      runNowBtn,
      h("div", { className: "schedule-actions-end" }, cancel, save)));

    const runsBox = h("div", { id: "schedule-runs-box", className: "section schedule-runs-box", hidden: !s.revision });
    fill(main, h("div", { className: "section" }, statusLine(), form), runsBox);
    for (const control of [workflow, version, repeat, every, minute, day, missed, overlap, cooldown, cooldownFrom, cooldownScope, template]) {
      if (control) fitWidth(control);
    }
    sync();
    renderRunsSection();
    schedulePreview();
  }

  function sync() {
    const box = $("schedule-problems"), save = $("schedule-save"), cancel = $("schedule-cancel"), runNowBtn = $("schedule-run-now");
    if (!box) return;
    const hasCd = L.cooldownEnabled(state.form?.cooldown);
    const cdFrom = $("schedule-cooldown-from"), cdScope = $("schedule-cooldown-scope"), cdFailed = $("schedule-cooldown-failed");
    if (cdFrom) cdFrom.disabled = !hasCd;
    if (cdScope) cdScope.disabled = !hasCd;
    if (cdFailed) cdFailed.disabled = !hasCd;

    if (state.problems.length) state.problems = L.problems(state.form);
    box.replaceChildren(...state.problems.map((text) => h("p", {}, text)));
    const edited = dirty();
    save.disabled = !edited || state.saving;
    save.title = edited ? "Stores the schedule" : "No unsaved edits";
    cancel.disabled = !edited && !!state.current.revision;
    cancel.title = cancel.disabled ? "No unsaved edits" : state.current.revision ? "Discards the unsaved edits" : "Discards the new schedule";
    if (runNowBtn) {
      runNowBtn.disabled = !state.current?.revision || edited || state.runningNow;
      runNowBtn.title = !state.current?.revision ? "Save the schedule first" : edited ? "Save unsaved edits before running" : "Starts one run now";
    }
  }

  async function loadRuns() {
    const s = state.current;
    if (!s?.revision) { state.runs = []; renderRunsSection(); return; }
    try {
      const [detail, runsRes] = await Promise.all([
        api("GET", `${API}/${enc(s.id)}`),
        api("GET", `${API}/${enc(s.id)}/runs`),
      ]);
      if (state.current?.id !== s.id || !state.active) return;
      if (!dirty()) {
        state.current = detail;
        main.querySelector(".run-meta")?.replaceWith(statusLine());
      }
      state.runs = Array.isArray(runsRes.runs) ? runsRes.runs : [];
      renderRunsSection();
    } catch { /* keep current runs on transient poll error */ }
  }

  function open(s) {
    state.current = s;
    state.form = s ? L.draft(s) : null;
    state.stored = s ? L.draft(s) : null;
    state.runs = [];
    state.preview = [];
    state.previewError = "";
    state.problems = [];
    if (s?.revision) remember(s.id);
    renderList();
    renderForm();
    loadRuns();
  }

  async function leave() {
    if (!dirty()) return true;
    return confirmAction("Discard your unsaved changes?", "Discard");
  }

  async function select(s) {
    if (s === state.current || (s.id && s.id === state.current?.id) || !(await leave())) return;
    open(s);
  }

  async function create() {
    if (state.current && !state.current.revision && !dirty()) { $("schedule-name")?.focus(); return; }
    if (!(await leave())) return;
    open({ enabled: false });
    $("schedule-name")?.focus();
  }

  async function duplicate(s) {
    if (!(await leave())) return;
    const copy = L.body(null, L.draft({ ...s, name: `${s.name}-copy`, enabled: false }));
    try {
      const saved = await api("POST", API, copy, creatorHeaders());
      notify("Duplicated");
      await load(saved?.id || "");
    } catch (err) { notify(`Not duplicated: ${err.message}`, "error"); }
  }

  function discard() {
    if (state.current?.revision) { open(state.current); return; }
    open(state.items.find((s) => s.id === remembered()) || state.items[0] || null);
  }

  async function store() {
    if (state.saving || !state.current || !dirty()) return;
    state.problems = L.problems(state.form);
    if (state.problems.length) { sync(); return; }
    const value = L.body(state.current, state.form);
    state.saving = true; sync();
    try {
      const saved = state.current.revision
        ? await api("PUT", `${API}/${enc(value.id)}`, value, { ...creatorHeaders(), "If-Match": `"${value.revision}"` })
        : await api("POST", API, value, creatorHeaders());
      const id = saved?.id || value.id;
      state.stored = L.draft(saved || value);
      if (id) remember(id);
      notify("Saved");
      await load(id);
    } catch (err) { notify(`Not saved: ${err.message}`, "error"); }
    finally { state.saving = false; sync(); }
  }

  async function runNow() {
    const s = state.current;
    if (!s?.revision || dirty() || state.runningNow) return;
    state.runningNow = true; sync();
    try {
      const res = await api("POST", `${API}/${enc(s.id)}/run`, undefined, creatorHeaders());
      notify(`Started ${L.shortTrace(res.trace_id)}`);
      await loadRuns();
    } catch (err) { notify(`Not started: ${err.message}`, "error"); }
    finally { state.runningNow = false; sync(); }
  }

  async function remove(s) {
    if (!(await confirmAction(`Delete ${nameOf(s)}?`, "Delete"))) return;
    try {
      await api("DELETE", `${API}/${enc(s.id)}`);
      notify("Deleted");
      const at = state.items.findIndex((x) => x.id === s.id);
      const next = state.current?.id === s.id ? (state.items[at + 1] || state.items[at - 1])?.id || "" : state.current?.id;
      if (state.current?.id === s.id) state.current = null;
      await load(next);
    } catch (err) { notify(`Not deleted: ${err.message}`, "error"); }
  }

  async function loadInputCatalogs() {
    try {
      const [tmpls, cols] = await Promise.all([Inputs.templates(), Inputs.collections()]);
      state.templates = tmpls;
      state.tasks = cols.flatMap((c) => c.files || []);
    } catch { /* fallback to empty catalogs */ }
  }

  async function load(want = "") {
    const request = ++state.request;
    try {
      const [schedRes, flows] = await Promise.all([
        api("GET", API),
        api("GET", "/api/orchestrator/workflows"),
        loadInputCatalogs(),
      ]);
      if (!state.active || request !== state.request) return;
      state.items = L.schedules(schedRes);
      state.flows = L.workflows(flows);
      state.error = "";
      state.loaded = true;
    } catch (err) {
      if (!state.active || request !== state.request) return;
      state.error = `Cannot load the schedules: ${err.message}`;
      state.loaded = true;
      renderList();
      return;
    }
    if (!want && dirty()) { renderList(); renderForm(); return; }
    const id = want || state.current?.id || remembered();
    open(state.items.find((s) => s.id === id) || (state.current && !state.current.revision ? state.current : state.items[0]) || null);
  }

  $("schedule-new-slot").append(iconButton("plus", "New schedule", create));
  rows.parentElement.addEventListener("contextmenu", (ev) => {
    if (ev.target.closest?.("li")) return;
    openMenu(ev, [["New schedule", create, "", "Adds a schedule"]]);
  });

  tabs.schedules = {
    show() {
      state.active = true;
      load();
      clearInterval(state.timer);
      state.timer = setInterval(() => { if (!document.hidden && state.active) loadRuns(); }, 5000);
    },
    hide() {
      state.active = false;
      ++state.request;
      clearInterval(state.timer);
      clearTimeout(state.previewTimer);
    },
  };
})();
