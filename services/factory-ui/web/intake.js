"use strict";
// Intake page: event triggers. A trigger starts one workflow version whenever a run of one of
// its source workflows ends with one of its outcomes. Hash: #intake. The sidebar lists the
// triggers, the content panel edits the selected one. Everything goes through
// /api/connectors/intake/..., the factory UI's proxy to the connector service.

// ---- Logic without the DOM (covered by intake_ui_test.mjs) ----

const IntakeLogic = (() => {
  const OUTCOMES = [["completed", "Completed"], ["failed", "Failed"], ["cancelled", "Cancelled"], ["blocked", "Blocked"], ["terminated", "Terminated"], ["timed_out", "Timed out"]];
  const GITHUB_EVENTS = [
    ["mention.factory", "@factory mention"], ["issue.opened", "Issue opened"], ["issue.labeled", "Issue labeled"],
    ["comment.created", "Comment created"], ["pr.opened", "PR opened"], ["pr.synchronized", "PR synchronized"],
    ["pr.review_requested", "PR review requested"], ["pr.merged", "PR merged"], ["push", "Push"],
    ["check_run.completed", "Check run completed"],
  ];
  const INTEGRATION_EVENTS = {
    gitlab: ["push", "change_request.opened", "change_request.updated", "comment.created"],
    forgejo: ["push", "change_request.opened", "change_request.updated", "comment.created"],
    gitea: ["push", "change_request.opened", "change_request.updated", "comment.created"],
    bitbucket: ["push", "change_request.opened", "change_request.updated", "comment.created"],
    azure: ["push", "change_request.opened", "change_request.updated", "comment.created"],
    linear: ["issue.created", "issue.updated", "comment.created", "mention"],
    jira: ["issue.created", "issue.updated", "comment.created", "mention"],
    confluence: ["page.created", "page.updated", "comment.created", "mention"],
    slack: ["mention", "message", "reaction_added"],
    telegram: ["message", "command", "mention", "channel_post"],
    discord: ["mention", "message", "thread_message"],
    twitch: ["chat.command", "chat.mention", "chat.message"],
  };
  const SOURCES = [
    { id: "factory", name: "Factory events", tip: "Runs of the factory's workflows, as they end", available: true },
    { id: "github", name: "GitHub events", tip: "Issues, pull requests, mentions, pushes, and checks from connected repositories", available: true },
    { id: "gitlab", name: "GitLab events", tip: "Pushes, merge requests, and comments from connected GitLab repositories", available: true },
    { id: "forgejo", name: "Forgejo / Codeberg events", tip: "Pushes, pull requests, and comments from connected Forgejo repositories", available: true },
    { id: "gitea", name: "Gitea events", tip: "Pushes, pull requests, and comments from connected Gitea repositories", available: true },
    { id: "bitbucket", name: "Bitbucket Cloud events", tip: "Pushes, pull requests, and comments from connected Bitbucket repositories", available: true },
    { id: "azure", name: "Azure DevOps events", tip: "Pushes, pull requests, and comments from connected Azure repositories", available: true },
    { id: "linear", name: "Linear", tip: "Issues, comments, and @mentions from connected Linear instances", available: true },
    { id: "jira", name: "Jira", tip: "Issues, comments, and @mentions from connected Jira instances", available: true },
    { id: "confluence", name: "Confluence", tip: "Pages, comments, and @mentions from connected Confluence instances", available: true },
    { id: "slack", name: "Slack", tip: "Messages, @mentions, and reactions from connected Slack workspaces", available: true },
    { id: "telegram", name: "Telegram", tip: "Messages, commands, and group posts from connected Telegram bots", available: true },
    { id: "discord", name: "Discord", tip: "Messages, threads, and @mentions from connected Discord servers", available: true },
    { id: "twitch", name: "Twitch Chat", tip: "Chat commands and @mentions from connected Twitch channels", available: true },
  ];
  const isIntegrationSource = (source) => Object.prototype.hasOwnProperty.call(INTEGRATION_EVENTS, source);
  const sourceName = (id) => SOURCES.find((s) => s.id === id)?.name || String(id || "");
  const list = (value) => (Array.isArray(value) ? value.filter((x) => typeof x === "string" && x) : []);
  const csv = (value) => String(value || "").split(",").map((x) => x.trim()).filter(Boolean);

  // triggers reads GET /api/orchestrator/intake/bindings: an array (or { bindings: [...] }) of
  //   { id, name, source, workflow, workflow_version, source_workflows, outcomes, enabled, revision }
  // Sorted by name.
  function triggers(answer) {
    const rows = Array.isArray(answer) ? answer : answer?.bindings || answer?.items || [];
    return rows.filter((b) => b && b.id).sort((a, b) => String(a.name || "").localeCompare(String(b.name || "")));
  }

  // workflows reads GET /api/orchestrator/workflows into [{ name, versions: [newest first] }], by name.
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

  // draft is what the form edits: the fields of a trigger as plain values.
  const draft = (t = {}) => ({
    name: t.name || "", sources: list(t.source_workflows), outcomes: list(t.outcomes),
    workflow: t.workflow || "", version: Number(t.workflow_version) || 0, enabled: !!t.enabled,
    ghRepos: list(t.github?.repositories), ghEvents: list(t.github?.event_types),
    ghLabels: list(t.github?.labels).join(", "), ghBranches: list(t.github?.branches).join(", "),
    ghMention: typeof t.github?.mention_handle === "string" ? t.github.mention_handle : "",
    ghIgnoreBots: t.github?.ignore_bots !== false, ghIgnoreDrafts: t.github?.ignore_drafts !== false,
    intInstances: list(t.integration?.instances), intEvents: list(t.integration?.event_types),
    intScopes: list(t.integration?.scopes).join(", "), intLabels: list(t.integration?.labels).join(", "),
    intStates: list(t.integration?.states).join(", "),
    intMention: typeof t.integration?.mention_handle === "string" ? t.integration.mention_handle : "",
    intPrefix: typeof t.integration?.command_prefix === "string" ? t.integration.command_prefix : "",
    intRoles: list(t.integration?.allowed_roles).join(", "),
    intIgnoreBots: t.integration?.ignore_bots !== false,
  });
  const same = (a, b) => JSON.stringify(a) === JSON.stringify(b);

  // problems says what Save would be refused for, one sentence each; empty when fine.
  function problems(d, source = "factory") {
    const out = [];
    if (!d.name.trim()) out.push("Enter a name.");
    if (source === "github") {
      if (!d.ghRepos.length) out.push("Choose a GitHub repository.");
      if (!d.ghEvents.length) out.push("Choose a GitHub event.");
    } else if (isIntegrationSource(source)) {
      if (!d.intInstances.length) out.push(`Choose a ${sourceName(source)} connector instance.`);
      if (!d.intEvents.length) out.push(`Choose a ${sourceName(source)} event.`);
    } else {
      if (!d.sources.length) out.push("Choose a source workflow.");
      if (!d.outcomes.length) out.push("Choose an outcome.");
    }
    if (!d.workflow || !d.version) out.push("Choose the workflow to start.");
    return out;
  }

  // body is what PUT /api/orchestrator/intake/bindings/<id> takes.
  function body(t, d) {
    const source = t.source || "factory";
    if (source === "github") {
      const gh = {
        repositories: d.ghRepos, event_types: d.ghEvents,
        ignore_bots: !!d.ghIgnoreBots, ignore_drafts: !!d.ghIgnoreDrafts,
      };
      const labels = csv(d.ghLabels), branches = csv(d.ghBranches), mention = String(d.ghMention || "").trim();
      if (labels.length) gh.labels = labels;
      if (branches.length) gh.branches = branches;
      if (mention) gh.mention_handle = mention;
      return { ...t, name: d.name.trim(), source, workflow: d.workflow, workflow_version: d.version, github: gh, enabled: d.enabled };
    }
    if (isIntegrationSource(source)) {
      const integration = {
        instances: d.intInstances, event_types: d.intEvents, ignore_bots: !!d.intIgnoreBots,
      };
      const scopes = csv(d.intScopes), labels = csv(d.intLabels), states = csv(d.intStates), roles = csv(d.intRoles);
      const mention = String(d.intMention || "").trim(), prefix = String(d.intPrefix || "").trim();
      if (scopes.length) integration.scopes = scopes;
      if (labels.length) integration.labels = labels;
      if (states.length) integration.states = states;
      if (mention) integration.mention_handle = mention;
      if (prefix) integration.command_prefix = prefix;
      if (roles.length) integration.allowed_roles = roles;
      return { ...t, name: d.name.trim(), source, workflow: d.workflow, workflow_version: d.version, integration, enabled: d.enabled };
    }
    return {
      ...t, name: d.name.trim(), source, workflow: d.workflow, workflow_version: d.version,
      source_workflows: d.sources, outcomes: d.outcomes, enabled: d.enabled,
    };
  }

  // chosen is the text of a multi-select: the one choice by its name, more as a count.
  function chosen(values, label, noun, none, options = []) {
    if (!values.length) return none;
    if (options.length && options.every((value) => values.includes(value))) return `All ${noun}`;
    return values.length === 1 ? label(values[0]) : `${values.length} ${noun}`;
  }

  // statusParts reads GET .../bindings/<id>/status ({ pending, last_error, last_accepted }) into
  // the words of the status line.
  function statusParts(status = {}) {
    const pending = Number(status.pending) || 0;
    const accepted = typeof status.last_accepted === "string" && !status.last_accepted.startsWith("0001") ? status.last_accepted : "";
    return { pending: pending ? `${pending} event${pending === 1 ? "" : "s"} waiting` : "", accepted, error: status.last_error || "" };
  }

  return { OUTCOMES, GITHUB_EVENTS, INTEGRATION_EVENTS, isIntegrationSource, SOURCES, sourceName, triggers, workflows, draft, same, problems, body, chosen, statusParts };
})();

// ---- Intake page ----

(() => {
  const API = "/api/orchestrator/intake/bindings";
  const L = IntakeLogic;
  const enc = encodeURIComponent;
  const SELECTED_KEY = "factory.intake.selected";
  // current is the trigger being edited (a stored one, or a new one without a revision);
  // form is its draft and stored is what the draft started from.
  const state = { items: [], flows: [], repos: [], instances: [], current: null, form: null, stored: null, status: null, loaded: false, error: "", active: false, request: 0, saving: false, problems: [] };
  const rows = $("intake-list"), main = $("intake-main");

  const nameOf = (t) => t.name || "New trigger";
  const dirty = () => !!state.current && !L.same(state.form, state.stored);
  const outcomeWord = (value) => (L.OUTCOMES.find(([v]) => v === value) || [])[1] || value;
  const ghEventWord = (value) => (L.GITHUB_EVENTS.find(([v]) => v === value) || [])[1] || value;
  const remember = (id) => { try { localStorage.setItem(SELECTED_KEY, id); } catch { /* storage unavailable */ } };
  const remembered = () => { try { return localStorage.getItem(SELECTED_KEY) || ""; } catch { return ""; } };

  // ---- Sidebar ----

  function renderList() {
    const listed = state.current && !state.current.revision ? [state.current, ...state.items] : state.items;
    const empty = $("intake-empty");
    if (state.error) { rows.replaceChildren(); fill(empty, errorPanel(state.error)); fill(main); return; }
    fill(empty, state.loaded && !listed.length ? emptyPanel("No event triggers yet") : null);
    rows.replaceChildren(...listed.map((t) => {
      const li = h("li", { role: "option", tabIndex: 0, "aria-selected": String(t === state.current || (!!t.id && t.id === state.current?.id)) }, h("div", { className: "row-title" }, nameOf(t)));
      li.onclick = () => select(t);
      li.onkeydown = (ev) => { if (ev.key === "Enter" || ev.key === " ") { ev.preventDefault(); select(t); } };
      li.oncontextmenu = (ev) => openMenu(ev, [
        ...(t.revision ? [["Delete", () => remove(t), "danger", `Removes ${nameOf(t)}; events that wait for it are dropped`], "-"] : []),
        ["New trigger", create, "", "Adds an event trigger"],
      ]);
      return li;
    }));
  }

  // ---- Content ----

  // picker is a compact multi-select like Policies on Agents: the trigger names the choice and
  // opens a list of tickboxes; Apply stores it.
  function picker(id, values, options, label, noun, none, apply) {
    const trigger = h("button", { type: "button", id, className: "multi-select-trigger", "aria-haspopup": "dialog" }, L.chosen(values, label, noun, none, options));
    if (values.length > 1) trigger.title = values.map(label).join("\n");
    trigger.onclick = () => {
      const selected = new Set(values);
      const all = [...new Set([...options, ...values])];
      const ok = h("button", { type: "button", className: "primary" }, "Apply"), cancel = h("button", { type: "button" }, "Cancel");
      const allCheck = h("input", { type: "checkbox", disabled: !all.length, "aria-label": `All ${noun}` });
      const checks = all.map((value) => {
        const check = h("input", { type: "checkbox", value, checked: selected.has(value) });
        check.addEventListener("change", () => {
          if (check.checked) selected.add(value); else selected.delete(value);
          syncAll();
        });
        return check;
      });
      const syncAll = () => {
        allCheck.checked = all.length > 0 && all.every((value) => selected.has(value));
        allCheck.indeterminate = selected.size > 0 && !allCheck.checked;
      };
      allCheck.addEventListener("change", () => {
        selected.clear();
        for (const check of checks) {
          check.checked = allCheck.checked;
          if (check.checked) selected.add(check.value);
        }
        syncAll();
      });
      syncAll();
      const popover = openPopover(trigger, h("div", {},
        h("div", { className: "agent-policy-popover-list" }, h("div", { className: "agent-tool-picker-list", role: "group" },
          h("label", { className: "agent-tool-picker-item" }, allCheck, h("span", { className: "agent-tool-picker-name" }, `All ${noun}`)),
          ...all.map((value, index) => h("label", { className: "agent-tool-picker-item" }, checks[index], h("span", { className: "agent-tool-picker-name" }, options.includes(value) ? label(value) : `${label(value)} (missing)`))))),
        h("div", { className: "picker-actions" }, cancel, ok)));
      cancel.onclick = () => popover.close();
      ok.onclick = () => { popover.close(); apply(all.filter((value) => selected.has(value))); renderForm(); $(id)?.focus(); };
    };
    return trigger;
  }

  const field = (label, control, tip) => h("div", { className: "field" }, h("label", { htmlFor: control.id, title: tip }, label), control);

  function statusLine() {
    const t = state.current, parts = L.statusParts(state.status || {});
    const sep = () => h("span", { className: "sep" }, "·");
    const source = h("span", { title: "The input connector this trigger listens to" }, L.sourceName(t.source));
    if (!t.revision) return h("div", { className: "run-meta" }, h("span", {}, "Not saved yet"), sep(), source);
    const chip = parts.error ? statusChip("failed", "Failing", parts.error) : t.enabled ? statusChip("done", "Enabled") : statusChip("idle", "Disabled");
    return h("div", { className: "run-meta" }, chip, sep(), source,
      ...(parts.pending ? [sep(), h("span", {}, parts.pending)] : []),
      ...(parts.accepted ? [sep(), h("span", {}, "Last start "), timeEl(parts.accepted)] : []));
  }

  function renderForm() {
    if (state.error) return;
    const t = state.current, d = state.form;
    if (!t) { fill(main); return; }
    const names = state.flows.map((w) => w.name);
    const name = h("input", { id: "intake-name", value: d.name, placeholder: "Not set" });
    name.style.minWidth = "200px";
    name.oninput = () => { d.name = name.value; fitWidth(name); sync(); };
    const isGitHub = (t.source || "factory") === "github";
    const src = t.source || "factory";
    const isInt = L.isIntegrationSource(src);
    const kindInstances = state.instances.filter((x) => x.kind === src);
    const intInstanceLabel = (id) => { const found = kindInstances.find((x) => x.id === id); return found ? `${found.name} (${id})` : id; };
    const intInstances = picker("intake-int-instances", d.intInstances, kindInstances.map((x) => x.id), intInstanceLabel, "instances", "No instances", (next) => { d.intInstances = next; });
    const intEvents = picker("intake-int-events", d.intEvents, L.INTEGRATION_EVENTS[src] || [], (v) => v, "events", "No events", (next) => { d.intEvents = next; });
    const intScopes = h("input", { id: "intake-int-scopes", value: d.intScopes, placeholder: "Any scope (comma-separated)" });
    intScopes.oninput = () => { d.intScopes = intScopes.value; sync(); };
    const intLabels = h("input", { id: "intake-int-labels", value: d.intLabels, placeholder: "Any labels (comma-separated)" });
    intLabels.oninput = () => { d.intLabels = intLabels.value; sync(); };
    const intStates = h("input", { id: "intake-int-states", value: d.intStates, placeholder: "Any states (comma-separated)" });
    intStates.oninput = () => { d.intStates = intStates.value; sync(); };
    const intMention = h("input", { id: "intake-int-mention", value: d.intMention, placeholder: "@factory" });
    intMention.oninput = () => { d.intMention = intMention.value; sync(); };
    const intPrefix = h("input", { id: "intake-int-prefix", value: d.intPrefix, placeholder: "!factory or /build" });
    intPrefix.oninput = () => { d.intPrefix = intPrefix.value; sync(); };
    const intRoles = h("input", { id: "intake-int-roles", value: d.intRoles, placeholder: "broadcaster, moderator" });
    intRoles.oninput = () => { d.intRoles = intRoles.value; sync(); };
    const intIgnoreBots = h("input", { id: "intake-int-bots", type: "checkbox", checked: d.intIgnoreBots });
    intIgnoreBots.onchange = () => { d.intIgnoreBots = intIgnoreBots.checked; sync(); };
    const ghRepos = picker("intake-gh-repos", d.ghRepos, state.repos, (v) => v, "repositories", "No repositories", (next) => { d.ghRepos = next; });
    const ghEvents = picker("intake-gh-events", d.ghEvents, L.GITHUB_EVENTS.map(([v]) => v), ghEventWord, "events", "No events", (next) => { d.ghEvents = next; });
    const ghLabels = h("input", { id: "intake-gh-labels", value: d.ghLabels, placeholder: "Any labels (comma-separated)" });
    ghLabels.oninput = () => { d.ghLabels = ghLabels.value; sync(); };
    const ghBranches = h("input", { id: "intake-gh-branches", value: d.ghBranches, placeholder: "Any branches (comma-separated)" });
    ghBranches.oninput = () => { d.ghBranches = ghBranches.value; sync(); };
    const ghMention = h("input", { id: "intake-gh-mention", value: d.ghMention, placeholder: "@factory" });
    ghMention.oninput = () => { d.ghMention = ghMention.value; sync(); };
    const ghIgnoreBots = h("input", { id: "intake-gh-bots", type: "checkbox", checked: d.ghIgnoreBots });
    ghIgnoreBots.onchange = () => { d.ghIgnoreBots = ghIgnoreBots.checked; sync(); };
    const ghIgnoreDrafts = h("input", { id: "intake-gh-drafts", type: "checkbox", checked: d.ghIgnoreDrafts });
    ghIgnoreDrafts.onchange = () => { d.ghIgnoreDrafts = ghIgnoreDrafts.checked; sync(); };
    const sources = picker("intake-sources", d.sources, names.filter((value) => value !== d.workflow), titleCase, "workflows", "No workflows", (next) => { d.sources = next; });
    const outcomes = picker("intake-outcomes", d.outcomes, L.OUTCOMES.map(([v]) => v), outcomeWord, "outcomes", "No outcomes", (next) => { d.outcomes = next; });
    const gone = d.workflow && !names.includes(d.workflow);
    const workflow = h("select", { id: "intake-workflow" }, h("option", { value: "" }, "Not set"),
      ...names.map((value) => h("option", { value, selected: value === d.workflow }, titleCase(value))),
      gone ? h("option", { value: d.workflow, selected: true }, `${titleCase(d.workflow)} (missing)`) : null);
    const versions = state.flows.find((w) => w.name === d.workflow)?.versions || [];
    const lost = d.version && !versions.includes(d.version);
    const version = h("select", { id: "intake-version", disabled: !d.workflow, title: d.workflow ? undefined : "Needs a workflow" },
      ...versions.map((v, i) => h("option", { value: String(v), selected: v === d.version }, i ? `v${v}` : `v${v} (newest)`)),
      lost ? h("option", { value: String(d.version), selected: true }, `v${d.version} (missing)`) : null,
      d.workflow ? null : h("option", { value: "" }, "Not set"));
    // A newly chosen workflow starts at its newest version, as a workflow step does.
    workflow.onchange = () => {
      d.workflow = workflow.value;
      d.version = state.flows.find((w) => w.name === d.workflow)?.versions[0] || 0;
      d.sources = d.sources.filter((value) => value !== d.workflow);
      renderForm(); $("intake-workflow")?.focus();
    };
    version.onchange = () => { d.version = Number(version.value) || 0; fitWidth(version); sync(); };
    const enabled = h("input", { id: "intake-enabled", type: "checkbox", checked: d.enabled });
    enabled.onchange = () => { d.enabled = enabled.checked; sync(); };
    const cancel = h("button", { type: "button", id: "intake-cancel", onclick: discard }, "Cancel");
    const save = h("button", { type: "submit", id: "intake-save", className: "primary" }, "Save");
    const filterFields = isGitHub
      ? [
          field("Repositories", ghRepos, "Connected GitHub repositories to watch"),
          field("GitHub events", ghEvents, "Normalized GitHub events that start the workflow"),
          field("Labels", ghLabels, "Optional comma-separated issue or pull request labels"),
          field("Branches", ghBranches, "Optional comma-separated target or source branches"),
          field("Mention handle", ghMention, "Handle matched for mention.factory events (default @factory)"),
        ]
      : isInt
        ? [
            field("Connectors", intInstances, `Configured ${L.sourceName(src)} instances to listen to`),
            field("Events", intEvents, `Normalized ${L.sourceName(src)} events that start the workflow`),
            field("Scopes", intScopes, "Optional comma-separated team keys, project keys, spaces, or channel IDs"),
            field("Labels", intLabels, "Optional comma-separated labels"),
            field("States", intStates, "Optional comma-separated issue or page states"),
            field("Mention handle", intMention, "Optional handle matched in titles or message text"),
            field("Command prefix", intPrefix, "Optional command prefix matched at start of message"),
            field("Allowed roles", intRoles, "Optional comma-separated actor roles permitted to trigger runs"),
          ]
        : [
            field("Source workflows", sources, "A matching run starts the selected workflow; that destination is excluded to prevent self-triggering"),
            field("Outcomes", outcomes, "The ways a source run can end that start the workflow"),
          ];
    const extraChecks = isGitHub
      ? [
          h("div", { className: "field check-field" }, h("label", { htmlFor: ghIgnoreBots.id, title: "Skip automated bot accounts" }, ghIgnoreBots, "Ignore bots")),
          h("div", { className: "field check-field" }, h("label", { htmlFor: ghIgnoreDrafts.id, title: "Skip draft pull requests" }, ghIgnoreDrafts, "Ignore drafts")),
        ]
      : isInt
        ? [
            h("div", { className: "field check-field" }, h("label", { htmlFor: intIgnoreBots.id, title: "Skip events emitted by bots or automated accounts" }, intIgnoreBots, "Ignore bots")),
          ]
        : [];
    const form = h("form", { className: "step-form intake-form", noValidate: true, onsubmit: (ev) => { ev.preventDefault(); store(); } },
      h("div", { className: "field-row" },
        field("Name", name),
        ...filterFields,
        field("Starts workflow", workflow, "The workflow a matching event starts"),
        field("Version", version, "The version that is started; it stays pinned when newer versions are saved"),
        ...extraChecks,
        h("div", { className: "field check-field" },
          h("label", { htmlFor: enabled.id, title: "Unticked, the trigger starts nothing and its events are kept; ticked again, it catches up on the events kept since" }, enabled, "Enabled"))),
      h("div", { className: "intake-problems error-text", id: "intake-problems", role: "alert" }),
      h("div", { className: "intake-actions" }, cancel, save));
    fill(main, h("div", { className: "section" }, statusLine(), form));
    for (const control of [name, workflow, version]) fitWidth(control);
    sync();
  }

  // sync shows the form's state without redrawing it: the problems Save found, and Save and
  // Cancel enabled only with unsaved edits.
  function sync() {
    const box = $("intake-problems"), save = $("intake-save"), cancel = $("intake-cancel");
    if (!box) return;
    if (state.problems.length) state.problems = L.problems(state.form, state.current?.source || "factory"); // a fixed field clears its sentence
    box.replaceChildren(...state.problems.map((text) => h("p", {}, text)));
    const edited = dirty();
    save.disabled = !edited || state.saving;
    save.title = edited ? "Stores the trigger" : "No unsaved edits";
    cancel.disabled = !edited && !!state.current.revision;
    cancel.title = cancel.disabled ? "No unsaved edits" : state.current.revision ? "Discards the unsaved edits" : "Discards the new trigger";
  }

  async function loadStatus() {
    const t = state.current;
    if (!t?.revision) return;
    try {
      const status = await api("GET", `${API}/${enc(t.id)}/status`);
      if (state.current?.id !== t.id || !state.active) return;
      const changed = !L.same(status, state.status);
      state.status = status;
      // Only the status line is redrawn, so a field being edited keeps its focus.
      if (changed) main.querySelector(".run-meta")?.replaceWith(statusLine());
    } catch { /* the status line keeps what it has */ }
  }

  // open shows a trigger without asking; select asks first when edits would be lost.
  function open(t) {
    state.current = t; state.form = t ? L.draft(t) : null; state.stored = t ? L.draft(t) : null;
    state.status = null; state.problems = [];
    if (t?.revision) remember(t.id);
    renderList(); renderForm(); loadStatus();
  }

  async function leave() {
    if (!dirty()) return true; // an untouched new trigger is gone without a question
    return confirmAction("Discard your unsaved changes?", "Discard");
  }

  async function select(t) {
    if (t === state.current || (t.id && t.id === state.current?.id) || !(await leave())) return;
    open(t);
  }

  // chooseSource asks which input connector a new trigger listens to. The connectors that do
  // not exist yet are listed greyed out; it resolves the chosen one, or "" when cancelled.
  function chooseSource() {
    return new Promise((resolve) => {
      let chosen = L.SOURCES.find((s) => s.available).id, answer = "";
      const items = L.SOURCES.map((s) => {
        const li = h("li", { role: "radio", tabIndex: s.available ? 0 : -1, "aria-checked": String(s.id === chosen), "aria-disabled": String(!s.available), title: s.tip, className: s.available ? "" : "muted unavailable" },
          h("div", { className: "row-title" }, s.name));
        if (s.available) {
          const pick = () => { chosen = s.id; for (const other of items) other.setAttribute("aria-checked", String(other === li)); };
          li.onclick = pick;
          li.onkeydown = (ev) => { if (ev.key === " " || ev.key === "Enter") { ev.preventDefault(); pick(); } };
        }
        return li;
      });
      const create = h("button", { type: "button", className: "primary", onclick: () => { answer = chosen; dlg.close(); } }, "Create");
      const dlg = openDialog({ title: "New trigger",
        body: h("div", {}, h("label", { id: "intake-source-label" }, "Input connector"), h("ul", { className: "pick-list", role: "radiogroup", "aria-labelledby": "intake-source-label" }, ...items)),
        footer: [h("button", { type: "button", onclick: () => dlg.close() }, "Cancel"), create],
        onClose: () => resolve(answer) });
    });
  }

  async function create() {
    if (state.current && !state.current.revision && !dirty()) { $("intake-name")?.focus(); return; }
    if (!(await leave())) return;
    const source = await chooseSource();
    if (!source) return;
    open({ source, enabled: false });
    $("intake-name")?.focus();
  }

  function discard() {
    if (state.current?.revision) { open(state.current); return; }
    open(state.items.find((t) => t.id === remembered()) || state.items[0] || null);
  }

  async function store() {
    if (state.saving || !state.current || !dirty()) return;
    state.problems = L.problems(state.form, state.current?.source || "factory");
    if (state.problems.length) { sync(); return; }
    const value = L.body(state.current, state.form);
    state.saving = true; sync();
    try {
      const saved = state.current.revision
        ? await measurementUI.write(`${API}/${enc(value.id)}`, value, value.revision)
        : await api("POST", API, value);
      const id = saved?.id || value.id;
      state.stored = L.draft(saved || value); // nothing is unsaved while the list is read again
      if (id) remember(id);
      notify("Saved");
      await load(id);
    } catch (error) { notify(`Not saved: ${error.message}`, "error"); }
    finally { state.saving = false; sync(); }
  }

  async function remove(t) {
    if (!(await confirmAction(`Delete ${nameOf(t)}?`, "Delete"))) return;
    try {
      await api("DELETE", `${API}/${enc(t.id)}`);
      notify("Deleted");
      // Deleting the selected trigger selects its neighbour: the next one, else the previous one.
      const at = state.items.findIndex((x) => x.id === t.id);
      const next = state.current?.id === t.id ? (state.items[at + 1] || state.items[at - 1])?.id || "" : state.current?.id;
      if (state.current?.id === t.id) state.current = null;
      await load(next);
    } catch (error) { notify(`Not deleted: ${error.message}`, "error"); }
  }

  // load reads the triggers and the workflows; an edit in progress is never overwritten.
  async function load(want = "") {
    const request = ++state.request;
    try {
      const [bindings, flows, repos, extInstances] = await Promise.all([
        api("GET", API),
        api("GET", "/api/orchestrator/workflows"),
        api("GET", "/api/connectors/git/repositories").catch(() => []),
        api("GET", "/api/integrations/instances").catch(() => []),
      ]);
      if (!state.active || request !== state.request) return;
      const repositoryRows = Array.isArray(repos) ? repos : repos?.repositories || [];
      const ghRepos = repositoryRows.filter((r) => r?.kind === "github" && r.name).map((r) => r.name).sort();
      state.items = L.triggers(bindings); state.flows = L.workflows(flows); state.repos = ghRepos;
      const providerInstances = repositoryRows.filter((r) => L.isIntegrationSource(r?.kind) && r.name).map((r) => ({ id: r.name, name: r.name, kind: r.kind }));
      state.instances = [...providerInstances, ...(Array.isArray(extInstances) ? extInstances : [])].filter((x) => x && x.id && x.kind).sort((a, b) => String(a.name || a.id).localeCompare(String(b.name || b.id)));
      state.error = ""; state.loaded = true;
    } catch (error) {
      if (!state.active || request !== state.request) return;
      state.error = `Cannot load the event triggers: ${error.message}`; state.loaded = true;
      renderList(); return;
    }
    if (!want && dirty()) { renderList(); renderForm(); return; }
    const id = want || state.current?.id || remembered();
    open(state.items.find((t) => t.id === id) || (state.current && !state.current.revision ? state.current : state.items[0]) || null);
  }

  $("intake-new-slot").append(iconButton("plus", "New trigger", create));
  rows.parentElement.addEventListener("contextmenu", (ev) => {
    if (ev.target.closest?.("li")) return;
    openMenu(ev, [["New trigger", create, "", "Adds an event trigger"]]);
  });

  tabs.intake = { show() { state.active = true; load(); }, hide() { state.active = false; ++state.request; } };
})();
