"use strict";
// Select Inputs: the dialog that starts runs of a workflow. The input is either text, a
// task collection (one run per file under tasks/<collection>/), or a previous run's
// input. A template from templates/tasks/ wraps every input: {{task}} is replaced by the
// input, or the input is appended after a blank line when the template has no {{task}}.
// The last choice is remembered per workflow so "Run workflow" can repeat it.

const Inputs = (() => {
  const TASKS = "tasks";
  const TEMPLATES = "templates/tasks/";
  const DEFAULT_TEMPLATE = "default";
  const LAST_KEY = "factory.lastInput.";
  const VALID_COMMIT = /^(HEAD|[0-9a-f]{7,64})$/i;
  const TEXT_EXTENSIONS = /\.(txt|md|markdown|json|ya?ml|toml|ini|cfg|conf|csv|tsv|log|xml|html?|css|js|mjs|ts|tsx|jsx|go|py|rb|rs|java|kt|c|h|cpp|hpp|cs|sh|bash|zsh|sql|diff|patch|env|properties|gradle|tf|proto|graphql|rst|adoc|tex)$/i;

  // blocker is set by the Workflows page: a reason runs cannot start now, or "".
  let blocker = () => "";

  const sanitize = (name) => name.trim().replace(/[^A-Za-z0-9._-]/g, "-").replace(/^[.-]+/, "");
  const templateId = (name) => `${TEMPLATES}${name}.md`;

  function isText(file) {
    const t = file.type;
    return t.startsWith("text/") || /^application\/(json|.*\+json|xml|.*\+xml|x-yaml|yaml|javascript|x-sh|toml|sql)$/.test(t)
      || ((!t || t === "application/octet-stream") && TEXT_EXTENSIONS.test(file.name));
  }

  function last(workflow) {
    try { return JSON.parse(localStorage.getItem(LAST_KEY + workflow)) || null; } catch { return null; }
  }
  function remember(workflow, choice) {
    try { localStorage.setItem(LAST_KEY + workflow, JSON.stringify(choice)); } catch { /* storage unavailable */ }
  }

  // compose wraps one input in the template; both are trimmed.
  function compose(template, input) {
    const t = template.trim(), body = input.trim();
    if (!t) return body;
    if (t.includes("{{task}}")) return t.split("{{task}}").join(body).trim();
    return `${t}\n\n${body}`;
  }

  // collections lists tasks/<collection>/ folders with their files.
  async function collections() {
    let root;
    try { root = await api("GET", `/api/blobs/list/${TASKS}`); } catch (e) {
      if (/not found/i.test(e.message)) return [];
      throw e;
    }
    const out = await pool(root.directories, 6, async (name) => {
      const l = await api("GET", `/api/blobs/list/${TASKS}/${name}`).catch(() => ({ objects: [] }));
      return { name, files: l.objects.map((o) => o.id).sort() };
    });
    return out;
  }

  async function templates() {
    try {
      const l = await api("GET", `/api/blobs/list/${TEMPLATES.slice(0, -1)}`);
      return l.objects.map((o) => o.id.slice(TEMPLATES.length).replace(/\.md$/, ""))
        .sort((a, b) => (a === DEFAULT_TEMPLATE ? -1 : b === DEFAULT_TEMPLATE ? 1 : a.localeCompare(b)));
    } catch (e) {
      if (/not found/i.test(e.message)) return [DEFAULT_TEMPLATE];
      throw e;
    }
  }

  async function templateText(name) {
    try { return (await loadBlob(templateId(name))).text; } catch { return name === DEFAULT_TEMPLATE ? "{{task}}" : ""; }
  }

  // A factory lifecycle event points to the run whose input the operator supplied.
  // Match the event schema so a task that happens to be JSON keeps its original text.
  const isUUID = (value) => typeof value === "string" && /^[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}$/i.test(value);
  const isTraceID = (value) => typeof value === "string" && /^[0-9a-f]{32}$/.test(value);
  function eventInputRun(text) {
    if (!text.trimStart().startsWith("{")) return "";
    let event;
    try { event = JSON.parse(text); } catch { return ""; }
    if (event.schema_version !== 1 || !["workflow.started", "workflow.finished"].includes(event.type)
      || !isUUID(event.id) || !isUUID(event.execution_id) || !isTraceID(event.trace_id)
      || typeof event.workflow !== "string" || !Number.isInteger(event.workflow_version) || event.workflow_version < 1
      || typeof event.status !== "string" || typeof event.occurred_at !== "string") return "";
    return event.trace_id;
  }

  async function previousInput(trace, reads = new Map()) {
    const seen = new Set();
    while (!seen.has(trace)) {
      seen.add(trace);
      if (!reads.has(trace)) reads.set(trace, loadBlob(`runs/${trace}/input`));
      const { text } = await reads.get(trace);
      const origin = eventInputRun(text);
      if (!origin) return text;
      trace = origin;
    }
    throw new Error("The previous input contains a cycle of workflow events");
  }

  // resolve turns a choice into the list of inputs to run: [{ text }].
  async function resolve(choice) {
    if (choice.mode === "text") return [{ text: choice.text || "" }];
    if (choice.mode === "previous") return [{ text: await previousInput(choice.previous) }];
    const all = await collections();
    const c = all.find((x) => x.name === choice.collection);
    if (!c) throw new Error(`There is no task collection named ${choice.collection}`);
    return pool(c.files, 6, async (id) => ({ text: (await loadBlob(id)).text }));
  }

  // start runs the workflow once per input, records how each run was started, and
  // remembers the choice. Returns the number of runs started.
  // version is the workflow version to run; 0 runs the newest.
  async function start(workflow, choice, template, version = 0) {
    if (choice.replay) {
      const route = choice.sourceMode === "backtest" ? "backtest" : "rerun";
      const body = { workflow_name: workflow, workflow_version: version };
      if (route === "rerun") body.source_overrides = choice.sourceOverrides;
      const run = await api("POST", `/api/orchestrator/runs/${encodeURIComponent(choice.previous)}/${route}`, body, creatorHeaders());
      remember(workflow, choice);
      await runIndex.refresh();
      location.hash = `#runs/${encodeURIComponent(run.trace_id)}`;
      return 1;
    }
    const inputs = await resolve(choice);
    const bodies = inputs.map((i) => ({ ...i, body: compose(template, i.text) })).filter((i) => i.body);
    if (!bodies.length) throw new Error("The input is empty");
    const params = [];
    if (version > 0) params.push(`version=${version}`);
    if (choice.repository) params.push(`repository=${encodeURIComponent(choice.repository)}`);
    if (choice.sourceBranch) params.push(`source_branch=${encodeURIComponent(choice.sourceBranch)}`);
    if (choice.sourceCommit) params.push(`source_commit=${encodeURIComponent(choice.sourceCommit)}`);
    const url = `/api/orchestrator/workflows/${encodeURIComponent(workflow)}/runs${params.length ? `?${params.join("&")}` : ""}`;
    let started = 0, last = "";
    for (const i of bodies) {
      const run = await api("POST", url, i.body, creatorHeaders());
      if (run?.trace_id) last = run.trace_id;
      started++;
    }
    remember(workflow, choice);
    runIndex.refresh().catch(() => {});
    setSaveState(started === 1 ? "Started" : `Started ${started} runs`);
    document.dispatchEvent(new CustomEvent("runsstarted", { detail: { workflow } }));
    // Whatever is created opens: one run opens on Runs, several open as the workflow's runs.
    location.hash = started === 1 && last ? `#runs/${encodeURIComponent(last)}` : `#runs?workflow=${encodeURIComponent(workflow)}`;
    return started;
  }

  // describe says what "Run workflow" will do, for its tooltip.
  function describe(workflow) {
    const c = last(workflow);
    if (!c) return "Opens Select Inputs";
    const what = c.mode === "collection" ? `collection ${c.collection}` : c.mode === "previous" ? "the same previous input" : "the same text";
    return `Runs again with ${what} and template ${c.template || DEFAULT_TEMPLATE}`;
  }

  // runAgain repeats the remembered choice, or opens the dialog when there is none.
  async function runAgain(workflow, version = 0) {
    const c = last(workflow);
    if (!c) { open(workflow, version); return; }
    if (blocker()) { setStatus(blocker(), "error"); return; }
    try {
      await start(workflow, c, await templateText(c.template || DEFAULT_TEMPLATE), version);
    } catch (e) { setStatus(`Not started: ${e.message}`, "error"); }
  }

  // uploadFiles asks which collection to add text files to, then stores them there.
  async function uploadFiles(files, existing, onDone, preselect = "") {
    const refused = files.filter((f) => !isText(f)).map((f) => f.name);
    const texts = files.filter(isText);
    if (refused.length) setStatus(`Not added: ${refused.map((n) => `${n} (not a text file)`).join(", ")}`, "error");
    if (!texts.length) return;
    const names = existing.map((c) => c.name);
    const NEW = "\u0000new";
    let chosen = names.includes(preselect) ? preselect : names[0] || NEW;
    const newName = h("input", { id: "new-collection-name", autocomplete: "off" });
    const problem = h("p", { className: "error-text", role: "alert" });
    const newField = h("div", { className: "field", hidden: chosen !== NEW }, h("label", { htmlFor: newName.id }, "Name"), newName, problem);
    const list = h("ul", { className: "pick-list", role: "radiogroup", "aria-label": "Collection" });
    const renderChoices = () => list.replaceChildren(...[...names, NEW].map((n) => {
      const li = h("li", { role: "radio", tabIndex: 0, "aria-checked": String(n === chosen) },
        h("span", { className: "grow" }, n === NEW ? "New collection…" : n));
      const pick = () => { chosen = n; newField.hidden = n !== NEW; renderChoices(); if (n === NEW) newName.focus(); };
      li.addEventListener("click", pick);
      li.addEventListener("keydown", (ev) => { if (ev.key === "Enter" || ev.key === " ") { ev.preventDefault(); pick(); } });
      return li;
    }));
    renderChoices();
    const upload = h("button", { type: "button", className: "primary", title: `Uploads ${texts.length} file${texts.length === 1 ? "" : "s"}` }, "Upload");
    const dlg = openDialog({
      title: "Add to collection",
      body: h("div", { className: "choose-collection" }, list, newField),
      footer: [h("button", { type: "button", onclick: () => dlg.close() }, "Cancel"), upload],
    });
    newName.addEventListener("keydown", (ev) => { if (ev.key === "Enter") upload.click(); });
    upload.onclick = async () => {
      const collection = chosen === NEW ? sanitize(newName.value) : chosen;
      if (!collection) { problem.textContent = "Enter a name."; newName.focus(); return; }
      upload.disabled = true;
      const failed = [], stored = [];
      for (const file of texts) {
        const id = `${TASKS}/${collection}/${sanitize(file.name) || "task.txt"}`;
        try {
          const res = await fetch(`/api/blobs/blobs/${id}`, { method: "PUT", headers: { ...creatorHeaders(), "Content-Type": "text/plain" }, body: file });
          if (!res.ok) throw new Error(errorMessage(await res.text(), res));
          stored.push(id);
        } catch (e) { failed.push(`${file.name} (${e.message})`); }
      }
      dlg.close();
      if (failed.length) setStatus(`Not added: ${failed.join(", ")}`, "error");
      else setSaveState(texts.length === 1 ? "Added" : `Added ${texts.length} files`);
      onDone(collection, stored);
    };
  }

  // open shows Select Inputs for a workflow; its runs use that version (0: the newest).
  function open(workflow, version = 0) {
    const remembered = last(workflow) || {};
    const st = {
      mode: remembered.mode || "text",
      text: remembered.mode === "text" ? remembered.text || "" : "",
      collection: remembered.collection || "",
      previous: remembered.previous || "",
      template: remembered.template || DEFAULT_TEMPLATE,
      sourceMode: remembered.sourceMode || "custom",
      repository: remembered.repository || "",
      sourceBranch: remembered.sourceBranch || "",
      sourceCommit: remembered.sourceCommit || "",
      collections: null,
      devpodStep: null,
      repos: [],
      busy: false,
    };
    const prevSources = new Map(); // trace -> { repository, sourceBranch, sourceCommit }

    // Mode control.
    const modes = [["text", "Text"], ["collection", "Task collection"], ["previous", "Previous input"]];
    const segmented = h("div", { className: "segmented inputs-mode", role: "radiogroup", "aria-label": "Input" });
    const panes = {
      text: h("div"),
      collection: h("div"),
      previous: h("div"),
    };
    const renderMode = () => {
      segmented.replaceChildren(...modes.map(([m, label]) => h("button", {
        type: "button", role: "radio", "aria-checked": String(st.mode === m), onclick: () => { st.mode = m; renderMode(); segmented.querySelector("[aria-checked=true]").focus(); },
      }, label)));
      for (const [m, pane] of Object.entries(panes)) pane.hidden = m !== st.mode;
      if (st.mode === "previous" && st.previous) loadPreviousSource(st.previous);
      renderSource();
      update();
    };

    // Text.
    const text = h("textarea", { className: "inputs-text", "aria-label": "Input text", value: st.text });
    text.addEventListener("input", () => { st.text = text.value; update(); });
    // Upload file opens the file dialog and puts the text of the chosen file in the field; a
    // file dropped on the field does the same.
    const takeFile = async (file) => {
      if (!file) return;
      if (!isText(file)) { setStatus(`Not added: ${file.name} (not a text file)`, "error"); return; }
      try {
        text.value = st.text = await file.text();
        update();
        text.focus();
      } catch (e) { setStatus(`Cannot read ${file.name}: ${e.message}`, "error"); }
    };
    const textPicker = h("input", { type: "file", hidden: true });
    const textUpload = h("button", { type: "button", title: "Replaces the input text with the text of a file; a file dropped on the field does the same" }, icon("upload"), " Upload file");
    textUpload.onclick = () => textPicker.click();
    textPicker.onchange = () => { const file = textPicker.files[0]; textPicker.value = ""; takeFile(file); };
    // Only a dragged file is taken over: dragged text still drops into the field as usual.
    const dragsFile = (ev) => [...(ev.dataTransfer?.types || [])].includes("Files");
    text.addEventListener("dragover", (ev) => { if (!dragsFile(ev)) return; ev.preventDefault(); text.classList.add("drop"); });
    text.addEventListener("dragleave", () => text.classList.remove("drop"));
    text.addEventListener("drop", (ev) => {
      if (!dragsFile(ev)) return;
      ev.preventDefault();
      text.classList.remove("drop");
      takeFile(ev.dataTransfer.files[0]);
    });
    panes.text.append(text, h("div", { className: "row pane-actions" }, textUpload, textPicker));

    // Task collection.
    const collectionList = h("ul", { className: "pick-list", role: "radiogroup", "aria-label": "Task collections" });
    const files = h("div", { className: "pick-files" });
    const picker = h("input", { type: "file", multiple: true, hidden: true });
    const uploadButton = h("button", { type: "button", title: "Uploads text files into a collection under tasks/" }, icon("upload"), " Upload files");
    uploadButton.onclick = () => picker.click();
    const afterUpload = async (name) => { st.collection = name; await loadCollections(); };
    picker.onchange = () => { const list = [...picker.files]; picker.value = ""; uploadFiles(list, st.collections || [], afterUpload); };
    collectionList.addEventListener("dragover", (ev) => { ev.preventDefault(); collectionList.classList.add("drop"); });
    collectionList.addEventListener("dragleave", () => collectionList.classList.remove("drop"));
    collectionList.addEventListener("drop", (ev) => {
      ev.preventDefault();
      collectionList.classList.remove("drop");
      uploadFiles([...ev.dataTransfer.files], st.collections || [], afterUpload);
    });
    // The secondary action sits under what it adds to, left-aligned, like Save as… under the template.
    panes.collection.append(collectionList, files, h("div", { className: "row pane-actions" }, uploadButton, picker));

    const renderCollections = () => {
      if (!st.collections) { collectionList.replaceChildren(); return; }
      if (!st.collections.length) {
        collectionList.replaceChildren(h("li", { className: "muted" }, "No collections yet"));
        files.replaceChildren();
        return;
      }
      collectionList.replaceChildren(...st.collections.map((c) => {
        const li = h("li", { role: "radio", tabIndex: 0, "aria-checked": String(c.name === st.collection) },
          h("span", { className: "grow row-title" }, c.name));
        const pick = () => { st.collection = c.name; renderCollections(); update(); }; // a radio: a second click keeps it chosen
        li.addEventListener("click", pick);
        li.addEventListener("keydown", (ev) => { if (ev.key === "Enter" || ev.key === " ") { ev.preventDefault(); pick(); } });
        return li;
      }));
      const c = st.collections.find((x) => x.name === st.collection);
      files.replaceChildren(...(c ? c.files.map((id) => h("span", {}, id.split("/").pop())) : []));
    };
    async function loadCollections() {
      st.collections = null;
      renderCollections();
      try {
        st.collections = await collections();
        if (!st.collections.some((c) => c.name === st.collection)) st.collection = "";
      } catch (e) {
        st.collections = [];
        collectionList.replaceChildren(h("li", {}, errorState(e.message, loadCollections)));
        return;
      }
      renderCollections();
      update();
    }

    // Previous input.
    const previousList = h("ul", { className: "pick-list", role: "radiogroup", "aria-label": "Previous inputs" });
    panes.previous.append(previousList);
    const inputReads = new Map(); // several events can refer to the same original input
    const previews = new Map(); // trace -> preview text; null when the run has no input to repeat
    const inputs = new Map(); // trace -> its input once loaded: an input run again is listed once, at its newest run
    const renderPrevious = () => {
      const newest = new Map(); // input -> the newest listed run of it
      const runs = runIndex.list().slice(0, 50).filter((r) => {
        if (previews.get(r.trace_id) === null) return false;
        const input = inputs.get(r.trace_id);
        if (input === undefined) return true;
        if (newest.has(input)) { if (st.previous === r.trace_id) st.previous = newest.get(input); return false; }
        newest.set(input, r.trace_id);
        return true;
      });
      if (!runs.length) { previousList.replaceChildren(h("li", { className: "muted" }, "No runs yet")); return; }
      previousList.replaceChildren(...runs.map((r) => {
        // One line of the input; cut off, it shows in full on hover.
        const preview = h("span", { className: "meta preview", dataset: { trace: r.trace_id, full: previews.get(r.trace_id) ?? "" } }, previews.get(r.trace_id) ?? "");
        const li = h("li", { role: "radio", tabIndex: 0, "aria-checked": String(r.trace_id === st.previous) },
          h("span", { className: "grow" },
            h("span", { className: "row-title" }, titleCase(r.workflow) || midTruncate(r.trace_id, 13), h("span", { className: "meta" }, " · ", timeEl(r.started))),
            preview));
        const pick = () => {
          st.previous = r.trace_id;
          renderPrevious();
          loadPreviousSource(r.trace_id);
          update();
        };
        li.addEventListener("click", pick);
        li.addEventListener("keydown", (ev) => { if (ev.key === "Enter" || ev.key === " ") { ev.preventDefault(); pick(); } });
        li.addEventListener("contextmenu", (ev) => {
          const input = inputs.get(r.trace_id);
          openMenu(ev, [["Copy", () => copyText(input), "", input === undefined ? "Input is loading" : "Copies the full input text", input === undefined]]);
        });
        if (!previews.has(r.trace_id)) {
          previews.set(r.trace_id, "");
          const drop = () => {
            previews.set(r.trace_id, null);
            if (st.previous === r.trace_id) st.previous = "";
            renderPrevious();
            update();
          };
          previousInput(r.trace_id, inputReads).then((text) => {
            const t = text.replace(/\s+/g, " ").trim();
            if (!t) { drop(); return; } // an empty input cannot start a run
            previews.set(r.trace_id, t.length > 600 ? `${t.slice(0, 600)}…` : t); // a task file can be long
            const repeated = [...inputs.values()].includes(text);
            inputs.set(r.trace_id, text);
            if (st.previous === r.trace_id) update();
            if (repeated) { renderPrevious(); return; }
            // The list may have been redrawn while this loaded: fill the row that shows it now.
            const shown = [...previousList.querySelectorAll(".meta[data-trace]")].find((e) => e.dataset.trace === r.trace_id);
            if (shown) shown.textContent = shown.dataset.full = previews.get(r.trace_id);
          }, drop);
        }
        return li;
      }));
    };

    // Template.
    const templateToggle = h("button", { type: "button", className: "template-toggle", "aria-expanded": "false" }, icon("triangle", 12), h("span"));
    const templateSelect = h("select", { "aria-label": "Template", className: "fit" });
    const templateEditor = h("textarea", { "aria-label": "Template text", spellcheck: false });
    const saveAs = h("button", { type: "button", title: "Saves the template text under a new name" }, "Save as…");
    const templateBody = h("div", { className: "template-body", hidden: true }, templateSelect, templateEditor, h("div", { className: "row" }, saveAs));
    // Closed, the toggle names the template; open, the select below names it.
    const setToggleLabel = () => { templateToggle.lastChild.textContent = templateBody.hidden ? `Template: ${st.template}` : "Template"; };
    templateToggle.onclick = () => {
      const openNow = templateBody.hidden;
      templateBody.hidden = !openNow;
      templateToggle.setAttribute("aria-expanded", String(openNow));
      setToggleLabel();
    };
    const loadTemplate = async (name) => {
      st.template = name;
      setToggleLabel();
      templateEditor.value = await templateText(name);
    };
    templateSelect.onchange = () => loadTemplate(templateSelect.value);
    const refreshTemplates = async () => {
      let names = [DEFAULT_TEMPLATE];
      try { names = await templates(); } catch (e) { setStatus(`Cannot list templates: ${e.message}`, "error"); }
      if (!names.includes(st.template)) st.template = DEFAULT_TEMPLATE;
      templateSelect.replaceChildren(...names.map((n) => h("option", { value: n, selected: n === st.template }, n)));
      return names;
    };
    saveAs.onclick = () => {
      const name = h("input", { id: "template-name", autocomplete: "off", value: st.template === DEFAULT_TEMPLATE ? "" : st.template });
      const save = h("button", { type: "button", className: "primary" }, "Save");
      const problem = h("p", { className: "error-text", role: "alert" });
      const d = openDialog({ title: "Save template", body: h("div", { className: "field" }, h("label", { htmlFor: name.id }, "Name"), name, problem), footer: [h("button", { type: "button", onclick: () => d.close() }, "Cancel"), save] });
      name.addEventListener("keydown", (ev) => { if (ev.key === "Enter") save.click(); });
      save.onclick = async () => {
        const n = sanitize(name.value).replace(/\.md$/, "");
        if (!n) { problem.textContent = "Enter a name."; name.focus(); return; }
        const names = await refreshTemplates();
        if (names.includes(n)) { problem.textContent = `${n} already exists.`; name.focus(); return; }
        try {
          const res = await fetch(`/api/blobs/blobs/${templateId(n)}`, { method: "PUT", headers: { ...creatorHeaders(), "Content-Type": "text/plain" }, body: templateEditor.value.trim() });
          if (!res.ok) throw new Error(errorMessage(await res.text(), res));
        } catch (e) { setStatus(`Not saved: ${e.message}`, "error"); return; }
        d.close();
        st.template = n;
        await refreshTemplates();
        setToggleLabel();
        setSaveState("Saved");
      };
    };

    // Source (repository, branch, commit override for workflows with a devpod step).
    const sourceModeBar = h("div", { className: "segmented source-mode", role: "radiogroup", "aria-label": "Source mode", hidden: true });
    const repoSelect = h("select", { id: "inputs-repository" });
    const branchInput = h("input", { id: "inputs-branch", value: st.sourceBranch, placeholder: "Workflow default", spellcheck: false });
    const commitInput = h("input", { id: "inputs-commit", value: st.sourceCommit, placeholder: "HEAD", spellcheck: false });
    const sourceFields = h("div", { className: "source-fields" },
      h("div", { className: "field" }, h("label", { htmlFor: repoSelect.id }, "Repository"), repoSelect),
      h("div", { className: "field" }, h("label", { htmlFor: branchInput.id }, "Source branch"), branchInput),
      h("div", { className: "field" }, h("label", { htmlFor: commitInput.id }, "Source commit"), commitInput),
    );
    const workspaceFields = h("div", { hidden: true });
    let workspace;
    const sourceSection = h("div", { className: "source-section", hidden: true }, sourceModeBar, sourceFields, workspaceFields);

    const activePrevSource = () => (st.mode === "previous" && st.previous ? prevSources.get(st.previous) || null : null);
    const isBacktestLocked = () => {
      const prev = activePrevSource();
      return st.mode === "previous" && st.sourceMode === "backtest" && !!(prev && (prev.repository || prev.sourceBranch || prev.sourceCommit));
    };

    const renderSource = () => {
      const prev = activePrevSource();
      sourceSection.hidden = !st.devpodStep && !prev?.sources && !st.sources?.length;
      workspace = null;
      workspaceFields.hidden = true;
      sourceFields.hidden = !st.devpodStep || !!prev?.sources;
      if (sourceSection.hidden) return;
      if (prev?.sources || st.sources?.length) {
        const locked = !prev?.sources || st.sourceMode === "backtest";
        workspace = workspaceEditor(prev?.sources || st.sources, locked, st.repos);
        workspaceFields.hidden = false;
        workspaceFields.replaceChildren(...workspace.elements);
        sourceModeBar.hidden = !prev?.sources;
        if (prev?.sources) sourceModeBar.replaceChildren(...[["backtest", "Backtest"], ["custom", "Re-run"]].map(([key, text]) =>
          h("button", { type: "button", role: "radio", "aria-checked": String(st.sourceMode === key), onclick: () => { st.sourceMode = key; renderSource(); update(); } }, text)));
        return;
      }
      const hasPrevSource = !!(prev && (prev.repository || prev.sourceBranch || prev.sourceCommit));
      sourceModeBar.hidden = !(st.mode === "previous" && hasPrevSource);
      if (!sourceModeBar.hidden) {
        const opts = [["backtest", "Backtest"], ["custom", "Re-run"]];
        sourceModeBar.replaceChildren(...opts.map(([m, label]) => h("button", {
          type: "button", role: "radio", "aria-checked": String(st.sourceMode === m),
          title: m === "backtest" ? "Uses the selected run's recorded repository, branch, and commit" : "Lets you change repository, branch, or commit",
          onclick: () => {
            st.sourceMode = m;
            if (m === "backtest" && prev) {
              st.repository = prev.repository;
              st.sourceBranch = prev.sourceBranch;
              st.sourceCommit = prev.sourceCommit;
            }
            renderSource();
            update();
          },
        }, label)));
      }
      const locked = isBacktestLocked();
      const dispRepo = locked ? prev.repository : st.repository;
      const dispBranch = locked ? prev.sourceBranch : st.sourceBranch;
      const dispCommit = locked ? prev.sourceCommit : st.sourceCommit;
      const names = [...st.repos];
      if (dispRepo && !names.includes(dispRepo)) names.unshift(dispRepo);
      const stepRepo = st.devpodStep.repository && !st.devpodStep.repository.includes("{event.") ? st.devpodStep.repository : "";
      repoSelect.replaceChildren(
        h("option", { value: "", selected: !dispRepo }, stepRepo ? `Default (${stepRepo})` : "Workflow default"),
        ...names.map((n) => h("option", { value: n, selected: n === dispRepo }, n)),
      );
      repoSelect.disabled = locked;
      branchInput.disabled = locked;
      commitInput.disabled = locked;
      if (branchInput.value !== dispBranch) branchInput.value = dispBranch;
      if (commitInput.value !== dispCommit) commitInput.value = dispCommit;
      branchInput.placeholder = st.devpodStep.source_branch && !st.devpodStep.source_branch.includes("{event.") ? st.devpodStep.source_branch : "main";
      commitInput.placeholder = st.devpodStep.source_commit && !st.devpodStep.source_commit.includes("{event.") ? st.devpodStep.source_commit : "HEAD";
    };

    async function loadPreviousSource(trace) {
      if (!trace || prevSources.has(trace)) { renderSource(); return; }
      const rec = runIndex.records?.get(trace);
      let pod = runIndex.statuses?.get(trace)?.dev_pod || null;
      if (!pod) {
        try {
          const { text: raw } = await loadBlob(`runs/${trace}/metadata.json`);
          const meta = JSON.parse(raw);
          if (meta.workspaces) {
            const manifest = JSON.parse((await loadBlob(meta.workspaces)).text);
            prevSources.set(trace, { sources: workspaceSources(manifest) });
            if (st.previous === trace) { st.sourceMode = "backtest"; renderSource(); update(); }
            return;
          }
          pod = meta.dev_pod || null;
        } catch (error) { if (st.sources?.length) setStatus(error.message, "error"); }
      }
      const ov = rec?.dev_pod_override || null;
      const src = {
        repository: String(pod?.repository || ov?.repository || "").trim(),
        sourceBranch: String(pod?.source_branch || ov?.source_branch || "").trim(),
        sourceCommit: String(pod?.source_commit || ov?.source_commit || "").trim(),
      };
      prevSources.set(trace, src);
      if (st.previous === trace && (src.repository || src.sourceBranch || src.sourceCommit)) {
        if (st.sourceMode === "backtest" || (!st.repository && !st.sourceBranch && !st.sourceCommit)) {
          st.sourceMode = "backtest";
          st.repository = src.repository;
          st.sourceBranch = src.sourceBranch;
          st.sourceCommit = src.sourceCommit;
        }
        renderSource();
        update();
      }
    }

    async function loadWorkflowAndRepos() {
      const wfUrl = version > 0
        ? `/api/orchestrator/workflows/${encodeURIComponent(workflow)}/versions/${version}`
        : `/api/orchestrator/workflows`;
      const [wfRes, reposRes] = await Promise.all([
        api("GET", wfUrl).catch(() => null),
        api("GET", "/api/connectors/git/repositories").catch(() => ({ repositories: [] })),
      ]);
      const def = version > 0 ? wfRes : (wfRes?.workflows || []).find((w) => w.name === workflow);
      const pods = (def?.steps || []).filter(s => s.service === "devpod");
      st.devpodStep = pods.length === 1 && !pods[0].checkouts ? pods[0] : null;
      st.sources = st.devpodStep ? [] : pods.flatMap(p => (p.checkouts || (p.repository ? [{ ...p, alias: "default" }] : [])).map(c => ({
        ...c, source_commit: c.source_commit || "HEAD", execution: "root", pod_alias: p.id, checkout: c.alias,
      })));
      st.repos = (Array.isArray(reposRes) ? reposRes : reposRes?.repositories || []).map((r) => r.name).filter(Boolean);
      renderSource();
      if (st.mode === "previous" && st.previous) loadPreviousSource(st.previous);
      update();
    }

    repoSelect.onchange = () => { st.repository = repoSelect.value; update(); };
    branchInput.addEventListener("input", () => { st.sourceBranch = branchInput.value; update(); });
    commitInput.addEventListener("input", () => { st.sourceCommit = commitInput.value; update(); });

    // Footer.
    const runButton = h("button", { type: "button", className: "primary" }, "Run");
    const cancel = h("button", { type: "button" }, "Cancel");

    function count() {
      if (st.mode === "text") return st.text.trim() ? 1 : 0;
      if (st.mode === "previous") return inputs.has(st.previous) ? 1 : 0;
      return st.collections?.find((c) => c.name === st.collection)?.files.length || 0;
    }
    function sourceProblem() {
      if (!st.devpodStep || isBacktestLocked()) return "";
      const c = st.sourceCommit.trim();
      if (c && !VALID_COMMIT.test(c)) return "Source commit must be HEAD or a 7–64 character hex hash";
      const effectiveRepo = st.repository.trim() || (st.devpodStep.repository && !st.devpodStep.repository.includes("{event.") ? st.devpodStep.repository : "");
      if ((st.sourceBranch.trim() || c) && !effectiveRepo) return "Source branch and commit require a repository";
      return "";
    }
    function update() {
      const n = count();
      const why = blocker()
        || sourceProblem()
        || (n ? "" : st.mode === "text" ? "Needs an input text"
          : st.mode === "collection" ? (st.collection ? "This collection has no files" : "Needs a task collection")
            : "Needs a previous input");
      runButton.disabled = !!why || st.busy;
      runButton.title = why || `Starts ${n} run${n === 1 ? "" : "s"}`;
    }

    const dialog = openDialog({
      title: "Select Inputs",
      width: 720,
      body: h("div", {}, segmented, panes.text, panes.collection, panes.previous, sourceSection, h("div", { className: "template-section" }, templateToggle, templateBody)),
      footer: [cancel, runButton],
      // Closed without running (Cancel, Escape, a click outside), the choice stays as a draft, so
      // typed text is never lost; it only fills the dialog the next time.
      onClose: () => { if (!st.busy) remember(workflow, { mode: st.mode, template: st.template, text: st.text, collection: st.collection, previous: st.previous, sourceMode: st.sourceMode, repository: st.repository, sourceBranch: st.sourceBranch, sourceCommit: st.sourceCommit }); },
    });
    cancel.onclick = () => dialog.close();
    runButton.onclick = async () => {
      if (runButton.disabled) return;
      st.busy = true;
      update();
      const locked = isBacktestLocked();
      const prev = activePrevSource();
      const repo = st.devpodStep ? (locked ? prev.repository : st.repository.trim()) : "";
      const branch = st.devpodStep ? (locked ? prev.sourceBranch : st.sourceBranch.trim()) : "";
      const commit = st.devpodStep ? (locked ? prev.sourceCommit : st.sourceCommit.trim()) : "";
      const choice = {
        mode: st.mode, template: st.template,
        text: st.mode === "text" ? st.text : undefined,
        collection: st.mode === "collection" ? st.collection : undefined,
        previous: st.mode === "previous" ? st.previous : undefined,
        sourceMode: st.devpodStep ? st.sourceMode : undefined,
        repository: repo || undefined,
        sourceBranch: branch || undefined,
        sourceCommit: commit || undefined,
      };
      try {
        if (prev?.sources) {
          choice.replay = true;
          choice.sourceMode = st.sourceMode;
          choice.sourceOverrides = workspace.changes();
        }
        await start(workflow, choice, templateEditor.value, version);
        dialog.close();
      } catch (e) {
        setStatus(`Not started: ${e.message}`, "error");
      } finally {
        st.busy = false;
        update();
      }
    };
    text.addEventListener("keydown", (ev) => { if (ev.key === "Enter" && (ev.metaKey || ev.ctrlKey)) runButton.click(); });

    setToggleLabel();
    renderMode();
    loadCollections();
    renderPrevious();
    loadWorkflowAndRepos();
    runIndex.refresh().then(renderPrevious, () => {});
    refreshTemplates().then(() => loadTemplate(st.template));
  }

  return {
    open,
    runAgain,
    describe,
    compose,
    collections,
    uploadFiles,
    setBlocker(fn) { blocker = fn; },
  };
})();
