"use strict";
// Functions page: group/version tree, Go WASI editor with local syntax highlighting,
// Go module resolver, compiler diagnostics, test runner, and Debug-with-this-input replay.

const FunctionsLogic = (() => {
  const DEFAULT_MAIN_GO = `package main

import (
\t"factory/sdk"
)

func Run(ctx sdk.Context) (sdk.Output, error) {
\ttext, err := ctx.Text()
\tif err != nil {
\t\treturn sdk.Output{}, err
\t}
\treturn sdk.JSON(map[string]any{
\t\t"length": len(text),
\t\t"text":   text,
\t})
}
`;

  const DEFAULT_GO_MOD = `module factory/function

go 1.24

require factory/sdk v0.0.0
`;

  const GO_KEYWORDS = new Set([
    "break", "case", "chan", "const", "continue", "default", "defer", "else",
    "fallthrough", "for", "func", "go", "goto", "if", "import", "interface",
    "map", "package", "range", "return", "select", "struct", "switch", "type", "var",
  ]);

  const GO_TYPES = new Set([
    "any", "bool", "byte", "error", "float32", "float64", "int", "int8", "int16",
    "int32", "int64", "rune", "string", "uint", "uint8", "uint16", "uint32", "uint64", "nil", "true", "false",
  ]);

  function escapeHTML(str) {
    return String(str ?? "")
      .replace(/&/g, "&amp;")
      .replace(/</g, "&lt;")
      .replace(/>/g, "&gt;")
      .replace(/"/g, "&quot;");
  }

  // Local Go syntax highlighter producing escaped HTML spans (no external dependencies).
  function highlightGo(src) {
    const s = String(src ?? "");
    let out = "";
    let i = 0;
    const n = s.length;
    while (i < n) {
      const ch = s[i];
      // Line comment
      if (ch === "/" && s[i + 1] === "/") {
        let end = s.indexOf("\n", i);
        if (end < 0) end = n;
        out += `<span class="go-comment">${escapeHTML(s.slice(i, end))}</span>`;
        i = end;
        continue;
      }
      // Block comment
      if (ch === "/" && s[i + 1] === "*") {
        let end = s.indexOf("*/", i + 2);
        end = end < 0 ? n : end + 2;
        out += `<span class="go-comment">${escapeHTML(s.slice(i, end))}</span>`;
        i = end;
        continue;
      }
      // Quoted string or raw string
      if (ch === '"' || ch === "`" || ch === "'") {
        const quote = ch;
        let j = i + 1;
        while (j < n) {
          if (quote !== "`" && s[j] === "\\") { j += 2; continue; }
          if (s[j] === quote) { j++; break; }
          j++;
        }
        out += `<span class="go-string">${escapeHTML(s.slice(i, j))}</span>`;
        i = j;
        continue;
      }
      // Number
      if (ch >= "0" && ch <= "9") {
        let j = i + 1;
        while (j < n && /[0-9a-fA-FxX._]/.test(s[j])) j++;
        out += `<span class="go-number">${escapeHTML(s.slice(i, j))}</span>`;
        i = j;
        continue;
      }
      // Identifier / keyword / builtin type
      if (/[A-Za-z_]/.test(ch)) {
        let j = i + 1;
        while (j < n && /[A-Za-z0-9_]/.test(s[j])) j++;
        const word = s.slice(i, j);
        if (GO_KEYWORDS.has(word)) {
          out += `<span class="go-kw">${word}</span>`;
        } else if (GO_TYPES.has(word)) {
          out += `<span class="go-type">${word}</span>`;
        } else {
          out += escapeHTML(word);
        }
        i = j;
        continue;
      }
      out += escapeHTML(ch);
      i++;
    }
    return out + "\n";
  }

  function buildStatusText(state) {
    switch (state.buildStatus) {
      case "building": return "Building";
      case "failed": return "Failed";
      case "built": {
        const parts = ["Built"];
        if (state.buildDurationMS != null) parts.push(`${state.buildDurationMS} ms`);
        if (state.wasmSize) parts.push(`${(state.wasmSize / (1024 * 1024)).toFixed(2)} MB`);
        return parts.join(" · ");
      }
      default: return "Not built";
    }
  }

  function draftKey(draft) {
    return `${draft.mainGo || ""}\0${draft.goMod || ""}\0${draft.goSum || ""}`;
  }

  function parseImportsFromGoMod(goMod) {
    const out = [];
    const lines = String(goMod || "").split("\n");
    let inBlock = false;
    for (const raw of lines) {
      const line = raw.trim();
      if (!line || line.startsWith("//")) continue;
      if (line.startsWith("require (")) { inBlock = true; continue; }
      if (inBlock && line === ")") { inBlock = false; continue; }
      let cand = line;
      if (!inBlock) {
        if (!line.startsWith("require ")) continue;
        cand = line.slice("require ".length).trim();
      }
      const m = cand.match(/^([A-Za-z0-9._~/-]+)\s+(v[^\s]+)(.*)$/);
      if (!m || m[1] === "factory/sdk") continue;
      if (m[3].includes("// indirect")) continue;
      out.push({ path: m[1], version: m[2] });
    }
    return out;
  }

  function parseDescriptionFromYAML(yamlText) {
    const m = String(yamlText || "").match(/^description:\s*(.*)$/m);
    if (!m) return "";
    let v = m[1].trim();
    if ((v.startsWith('"') && v.endsWith('"')) || (v.startsWith("'") && v.endsWith("'"))) {
      try { v = JSON.parse(v); } catch { v = v.slice(1, -1); }
    }
    return v;
  }

  function formatBytes(n) {
    if (!n || n <= 0) return "0 B";
    if (n < 1024) return `${n} B`;
    if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KiB`;
    return `${(n / (1024 * 1024)).toFixed(2)} MiB`;
  }

  function lineToOffset(text, lineNum) {
    const lines = String(text || "").split("\n");
    const target = Math.max(1, Math.min(lineNum || 1, lines.length));
    let offset = 0;
    for (let i = 0; i < target - 1; i++) offset += lines[i].length + 1;
    return offset;
  }

  function parseTestsFile(raw) {
    if (!raw) return [];
    try {
      const parsed = typeof raw === "string" ? JSON.parse(raw) : raw;
      if (Array.isArray(parsed)) return parsed;
      if (parsed && Array.isArray(parsed.cases)) return parsed.cases;
    } catch { /* ignore */ }
    return [];
  }

  return {
    DEFAULT_MAIN_GO,
    DEFAULT_GO_MOD,
    escapeHTML,
    highlightGo,
    buildStatusText,
    draftKey,
    parseImportsFromGoMod,
    parseDescriptionFromYAML,
    formatBytes,
    lineToOffset,
    parseTestsFile,
  };
})();

if (typeof tabs !== "undefined") {
  (() => {
    const L = FunctionsLogic;
    const API_REG = "/api/functions/functions";
    const API_RUN = "/api/function-runner";

    const state = {
      entries: [],
      openGroups: new Set(),
      openEntries: new Set(),
      selected: null, // { name, version, isNew, baseVersion }
      draft: null,    // { name, description, mainGo, goMod, goSum, imports, tests, dirty, buildStatus, buildId, buildDraftKey, buildDurationMS, wasmSize, wasmHash, diagnostics, diagnosticsOpen, importsOpen, activeOpId, activeTestOpId, testInput, testParams, testFiles, testExpectedType, testExpectedOutput, testExpectedErrorCode, lastTestResult, allTestResults, debugSource }
      loading: false,
      loadError: "",
      saving: false,
    };

    function newDraft(opts = {}) {
      const mainGo = opts.mainGo ?? L.DEFAULT_MAIN_GO;
      const goMod = opts.goMod ?? L.DEFAULT_GO_MOD;
      const goSum = opts.goSum ?? "";
      return {
        name: opts.name || "",
        description: opts.description || "",
        mainGo,
        goMod,
        goSum,
        imports: L.parseImportsFromGoMod(goMod),
        tests: Array.isArray(opts.tests) ? opts.tests.map((c) => ({ ...c })) : [],
        dirty: !!opts.dirty,
        buildStatus: opts.buildStatus || "not_built",
        buildId: opts.buildId || "",
        buildDraftKey: opts.buildDraftKey || "",
        buildDurationMS: opts.buildDurationMS ?? null,
        wasmSize: opts.wasmSize || 0,
        wasmHash: opts.wasmHash || "",
        diagnostics: [],
        diagnosticsOpen: false,
        importsOpen: false,
        activeOpId: "",
        activeTestOpId: "",
        testInput: opts.testInput || "",
        testParams: opts.testParams || "{}",
        testFiles: opts.testFiles || [], // [{ name, text, base64 }]
        testExpectedType: "",
        testExpectedOutput: "",
        testExpectedErrorCode: "",
        selectedCaseIdx: -1,
        lastTestResult: null,
        allTestResults: null,
        debugSource: opts.debugSource || null,
      };
    }

    function invalidateBuildIfChanged() {
      const d = state.draft;
      if (!d) return;
      d.dirty = true;
      if (d.buildStatus === "built" && d.buildDraftKey !== L.draftKey(d)) {
        d.buildStatus = "not_built";
        d.buildId = "";
        d.lastTestResult = null;
        d.allTestResults = null;
      }
    }

    async function confirmDiscard() {
      if (!state.draft || !state.draft.dirty) return true;
      return new Promise((resolve) => {
        const cancel = h("button", { type: "button", onclick: () => { dlg.close(); resolve(false); } }, "Cancel");
        const discard = h("button", { type: "button", className: "danger", onclick: () => { dlg.close(); resolve(true); } }, "Discard");
        const dlg = openDialog({
          title: "Discard your unsaved changes?",
          width: 440,
          body: h("p", {}, "Your draft edits to this function will be lost."),
          footer: [cancel, discard],
          onClose: () => resolve(false),
        });
      });
    }

    async function fetchEntries() {
      const res = await fetch(API_REG);
      if (!res.ok) throw new Error(`HTTP ${res.status}`);
      const data = await res.json();
      state.entries = Array.isArray(data) ? data : (data.entries || []);
    }

    async function openVersion(name, version, debugQuery) {
      state.selected = { name, version, isNew: false, baseVersion: version };
      const res = await fetch(`${API_REG}/${name}/${version}`);
      if (!res.ok) {
        state.loadError = `Cannot load ${name}@${version}: HTTP ${res.status}`;
        render();
        return;
      }
      const data = await res.json();
      const files = data.files || {};
      const parseStr = (v) => (typeof v === "string" ? v : (v ? JSON.stringify(v, null, 2) : ""));
      const mainGo = parseStr(files["main.go"]) || L.DEFAULT_MAIN_GO;
      const goMod = parseStr(files["go.mod"]) || L.DEFAULT_GO_MOD;
      const goSum = parseStr(files["go.sum"]) || "";
      const fnYaml = parseStr(files["function.yaml"]);
      const buildMeta = typeof files["build.json"] === "object" && files["build.json"] ? files["build.json"] : {};
      const tests = L.parseTestsFile(files["tests.json"]);

      state.draft = newDraft({
        name,
        description: L.parseDescriptionFromYAML(fnYaml),
        mainGo,
        goMod,
        goSum,
        tests,
        dirty: false,
        buildStatus: "built",
        buildDurationMS: buildMeta.build_duration_ms ?? null,
        wasmSize: buildMeta.wasm_size || 0,
        wasmHash: buildMeta.wasm_sha256 || "",
      });
      state.draft.buildDraftKey = L.draftKey(state.draft);

      // Expand parent groups in tree
      const parts = name.split("/");
      for (let i = 1; i < parts.length; i++) {
        state.openGroups.add(parts.slice(0, i).join("/"));
      }
      state.openEntries.add(name);

      if (debugQuery && debugQuery.trace && debugQuery.step) {
        await loadDebugInvocation(debugQuery.trace, debugQuery.step, debugQuery.attempt || "1");
      }
      render();
    }

    async function loadDebugInvocation(trace, step, attempt) {
      try {
        const url = `/api/blobs/blobs/runs/${encodeURIComponent(trace)}/_evidence/function-${encodeURIComponent(step)}-attempt-${encodeURIComponent(attempt)}.json`;
        const res = await fetch(url);
        if (!res.ok) {
          notify(`Cannot load recorded input: HTTP ${res.status}`, true);
          return;
        }
        const ev = await res.json();
        const d = state.draft;
        d.debugSource = { trace, step, attempt };
        d.testParams = ev.params ? JSON.stringify(ev.params, null, 2) : "{}";
        // Load first recorded input text if available
        const manifest = ev.manifest || {};
        if (Array.isArray(manifest.inputs) && manifest.inputs.length > 0) {
          const firstObj = manifest.inputs[0].object_id;
          if (firstObj) {
            const r = await fetch(`/api/blobs/blobs/${firstObj}`);
            if (r.ok) d.testInput = await r.text();
          }
        }
        d.testFiles = [];
        if (Array.isArray(manifest.files)) {
          for (const f of manifest.files) {
            if (!f.object_id) continue;
            const r = await fetch(`/api/blobs/blobs/${f.object_id}`);
            if (r.ok) {
              const txt = await r.text();
              d.testFiles.push({ name: f.alias || "file", text: txt });
            }
          }
        }
        notify(`Loaded recorded input from ${trace.slice(0, 8)}…`);
      } catch (err) {
        notify(`Cannot load recorded input: ${err.message}`, true);
      }
    }

    function openNewFunctionDialog(defaultGroup = "") {
      const groupInput = h("input", { value: defaultGroup, placeholder: "test", autocomplete: "off" });
      const nameInput = h("input", { placeholder: "score", autocomplete: "off" });
      const errEl = h("div", { className: "field-error" });
      const submit = () => {
        const g = groupInput.value.trim().toLowerCase().replace(/\s+/g, "-");
        const n = nameInput.value.trim().toLowerCase().replace(/\s+/g, "-");
        if (!n) { errEl.textContent = "Enter a name."; return; }
        const fullName = g ? `${g}/${n}` : n;
        dlg.close();
        state.selected = { name: fullName, version: "draft", isNew: true, baseVersion: "" };
        state.draft = newDraft({ name: fullName, dirty: true });
        render();
      };
      const cancel = h("button", { type: "button", onclick: () => dlg.close() }, "Cancel");
      const create = h("button", { type: "button", className: "primary", onclick: submit }, "Create");
      const dlg = openDialog({
        title: "New function",
        width: 440,
        body: h("div", { className: "dialog-fields" },
          h("label", {}, "Group", groupInput),
          h("label", {}, "Name", nameInput),
          errEl,
        ),
        footer: [cancel, create],
      });
    }

    async function doFormat() {
      const d = state.draft;
      if (!d) return;
      const res = await fetch(`${API_RUN}/format`, {
        method: "POST",
        headers: { "Content-Type": "application/json", ...creatorHeaders() },
        body: JSON.stringify({ main_go: d.mainGo }),
      });
      const data = await res.json();
      if (data.ok) {
        d.mainGo = data.main_go;
        invalidateBuildIfChanged();
        notify("Formatted");
      } else {
        d.diagnostics = data.diagnostics || [];
        d.diagnosticsOpen = true;
        notify("Format failed", true);
      }
      render();
    }

    async function doResolveImports() {
      const d = state.draft;
      if (!d) return;
      const opId = `resolve-${Date.now()}-${Math.random().toString(36).slice(2, 8)}`;
      d.activeOpId = opId;
      d.buildStatus = "building";
      render();
      try {
        const res = await fetch(`${API_RUN}/resolve`, {
          method: "POST",
          headers: { "Content-Type": "application/json", ...creatorHeaders() },
          body: JSON.stringify({
            operation_id: opId,
            main_go: d.mainGo,
            go_mod: d.goMod,
            go_sum: d.goSum,
            imports: d.imports,
          }),
        });
        const data = await res.json();
        if (d.activeOpId !== opId) return; // Ignore stale response
        d.activeOpId = "";
        if (data.ok) {
          d.goMod = data.go_mod;
          d.goSum = data.go_sum;
          d.buildStatus = "not_built";
          d.buildId = "";
          d.dirty = true;
          d.diagnostics = [];
          notify("Dependencies resolved");
        } else {
          d.buildStatus = "failed";
          d.diagnostics = data.diagnostics || [];
          d.diagnosticsOpen = true;
          notify("Module resolution failed", true);
        }
      } catch (err) {
        if (d.activeOpId !== opId) return;
        d.activeOpId = "";
        d.buildStatus = "failed";
        d.diagnostics = [{ phase: "resolve", severity: "error", message: err.message }];
        d.diagnosticsOpen = true;
      }
      render();
    }

    async function doBuild() {
      const d = state.draft;
      if (!d) return;
      const opId = `build-${Date.now()}-${Math.random().toString(36).slice(2, 8)}`;
      const snapKey = L.draftKey(d);
      const prevBuildId = d.buildId;
      d.activeOpId = opId;
      d.buildStatus = "building";
      d.diagnostics = [];
      render();
      try {
        const res = await fetch(`${API_RUN}/build`, {
          method: "POST",
          headers: { "Content-Type": "application/json", ...creatorHeaders() },
          body: JSON.stringify({
            operation_id: opId,
            previous_build_id: prevBuildId,
            main_go: d.mainGo,
            go_mod: d.goMod,
            go_sum: d.goSum,
          }),
        });
        const data = await res.json();
        if (d.activeOpId !== opId) return; // Stale build response ignored
        d.activeOpId = "";
        if (data.ok) {
          if (L.draftKey(d) !== snapKey) {
            d.buildStatus = "not_built";
            d.buildId = "";
            notify("Draft edited during build; rebuild required", true);
          } else {
            d.buildStatus = "built";
            d.buildId = data.build_id;
            d.buildDraftKey = snapKey;
            d.buildDurationMS = data.duration_ms;
            d.wasmSize = data.metadata?.wasm_size || 0;
            d.wasmHash = data.metadata?.wasm_sha256 || "";
            d.diagnostics = [];
            notify("Built");
          }
        } else {
          d.buildStatus = "failed";
          d.buildId = "";
          d.diagnostics = data.diagnostics || [];
          d.diagnosticsOpen = true;
          notify("Build failed", true);
        }
      } catch (err) {
        if (d.activeOpId !== opId) return;
        d.activeOpId = "";
        d.buildStatus = "failed";
        d.diagnostics = [{ phase: "build", severity: "error", message: err.message }];
        d.diagnosticsOpen = true;
      }
      render();
    }

    async function doAbort(opId) {
      if (!opId) return;
      await fetch(`${API_RUN}/abort/${encodeURIComponent(opId)}`, { method: "POST" });
      notify("Cancelled");
    }

    function currentTestCasePayload() {
      const d = state.draft;
      let params = {};
      if (d.testParams && d.testParams.trim()) {
        params = JSON.parse(d.testParams);
      }
      const files = {};
      const filesBase64 = {};
      for (const f of d.testFiles) {
        if (!f.name || !f.name.trim()) continue;
        if (f.base64) filesBase64[f.name.trim()] = f.base64;
        else files[f.name.trim()] = f.text || "";
      }
      return {
        name: d.selectedCaseIdx >= 0 && d.tests[d.selectedCaseIdx] ? d.tests[d.selectedCaseIdx].name : "ad-hoc",
        input_text: d.testInput,
        params,
        files,
        files_base64: filesBase64,
        expected_type: d.testExpectedType,
        expected_output: d.testExpectedOutput,
        expected_error_code: d.testExpectedErrorCode,
      };
    }

    async function doRunTest() {
      const d = state.draft;
      if (!d) return;
      if (d.buildStatus !== "built") {
        await doBuild();
        if (d.buildStatus !== "built") return;
      }
      let tc;
      try {
        tc = currentTestCasePayload();
      } catch (err) {
        notify(`Invalid parameters JSON: ${err.message}`, true);
        return;
      }
      const opId = `test-${Date.now()}-${Math.random().toString(36).slice(2, 8)}`;
      d.activeTestOpId = opId;
      d.lastTestResult = null;
      render();
      try {
        const body = { operation_id: opId, case: tc };
        if (d.buildId) body.build_id = d.buildId;
        else if (state.selected && !state.selected.isNew) body.function_ref = `${state.selected.name}@${state.selected.version}`;

        const res = await fetch(`${API_RUN}/test`, {
          method: "POST",
          headers: { "Content-Type": "application/json", ...creatorHeaders() },
          body: JSON.stringify(body),
        });
        const data = await res.json();
        if (d.activeTestOpId !== opId) return;
        d.activeTestOpId = "";
        if (!res.ok) {
          notify(data.error || `Test failed: HTTP ${res.status}`, true);
        } else {
          d.lastTestResult = data.result;
        }
      } catch (err) {
        if (d.activeTestOpId !== opId) return;
        d.activeTestOpId = "";
        notify(`Test failed: ${err.message}`, true);
      }
      render();
    }

    async function doRunAllTests() {
      const d = state.draft;
      if (!d || !d.tests.length) return;
      if (d.buildStatus !== "built") {
        await doBuild();
        if (d.buildStatus !== "built") return;
      }
      const opId = `testall-${Date.now()}-${Math.random().toString(36).slice(2, 8)}`;
      d.activeTestOpId = opId;
      d.allTestResults = null;
      render();
      try {
        const body = { operation_id: opId, cases: d.tests };
        if (d.buildId) body.build_id = d.buildId;
        else if (state.selected && !state.selected.isNew) body.function_ref = `${state.selected.name}@${state.selected.version}`;
        const res = await fetch(`${API_RUN}/test-all`, {
          method: "POST",
          headers: { "Content-Type": "application/json", ...creatorHeaders() },
          body: JSON.stringify(body),
        });
        const data = await res.json();
        if (d.activeTestOpId !== opId) return;
        d.activeTestOpId = "";
        if (!res.ok) notify(data.error || `Run all failed`, true);
        else d.allTestResults = data;
      } catch (err) {
        if (d.activeTestOpId !== opId) return;
        d.activeTestOpId = "";
        notify(`Run all failed: ${err.message}`, true);
      }
      render();
    }

    async function doSaveVersion() {
      const d = state.draft;
      if (!d || state.saving) return;
      if (!creator()) {
        notify("Not saved: needs your name in the top bar", true);
        return;
      }
      if (d.buildStatus !== "built" || !d.buildId) {
        await doBuild();
        if (d.buildStatus !== "built" || !d.buildId) return;
      }
      state.saving = true;
      render();
      try {
        const res = await fetch(`${API_RUN}/save`, {
          method: "POST",
          headers: { "Content-Type": "application/json", ...creatorHeaders() },
          body: JSON.stringify({
            name: d.name,
            description: d.description,
            base_version: state.selected?.baseVersion || "",
            build_id: d.buildId,
            main_go: d.mainGo,
            go_mod: d.goMod,
            go_sum: d.goSum,
            tests: { cases: d.tests },
          }),
        });
        const data = await res.json();
        if (!res.ok) {
          notify(`Not saved: ${data.error || `HTTP ${res.status}`}`, true);
        } else {
          notify(`Saved ${data.version}`);
          await fetchEntries();
          await openVersion(data.name, data.version);
          location.hash = `#functions/${data.name}/${data.version}`;
        }
      } catch (err) {
        notify(`Not saved: ${err.message}`, true);
      } finally {
        state.saving = false;
        render();
      }
    }

    async function doSaveDescriptionOnly() {
      const d = state.draft;
      const sel = state.selected;
      if (!d || !sel || sel.isNew) return;
      const res = await fetch(`${API_REG}/${sel.name}/${sel.version}/description`, {
        method: "PATCH",
        headers: { "Content-Type": "application/json", ...creatorHeaders() },
        body: JSON.stringify({ description: d.description }),
      });
      if (res.ok) notify("Saved description");
      else notify(`Not saved: HTTP ${res.status}`, true);
    }

    async function showUsedBy(name, version) {
      const res = await fetch(`${API_REG}/${name}/${version}/dependents`);
      const data = res.ok ? await res.json() : { dependents: [] };
      const deps = data.dependents || [];
      const body = deps.length
        ? h("ul", { className: "used-by-list" }, ...deps.map((r) =>
          h("li", {}, h("a", { href: `#workflows/${r.source.name}?version=${r.source.version.replace(/^v/, "")}` }, `${titleCase(r.source.name)} ${r.source.version}`)),
        ))
        : h("p", { className: "muted" }, "No workflows reference this function version.");
      const close = h("button", { type: "button", className: "primary", onclick: () => dlg.close() }, "Close");
      const dlg = openDialog({ title: `Used by · ${titleCase(name)} ${version}`, width: 440, body, footer: [close] });
    }

    async function deleteEntryOrVersion(name, version) {
      const target = version ? `${titleCase(name)} ${version}` : `${titleCase(name)} with all its versions`;
      const ok = await new Promise((resolve) => {
        const cancel = h("button", { type: "button", onclick: () => { dlg.close(); resolve(false); } }, "Cancel");
        const del = h("button", { type: "button", className: "danger", onclick: () => { dlg.close(); resolve(true); } }, "Delete");
        const dlg = openDialog({
          title: `Delete ${target}?`,
          width: 440,
          body: h("p", {}, "Referenced function versions cannot be deleted while active workflows pin them."),
          footer: [cancel, del],
          onClose: () => resolve(false),
        });
      });
      if (!ok) return;
      const url = version ? `${API_REG}/${name}/${version}` : `${API_REG}/${name}`;
      const res = await fetch(url, { method: "DELETE", headers: creatorHeaders() });
      if (!res.ok) {
        const err = await res.json().catch(() => ({}));
        notify(`Not deleted: ${err.error || `HTTP ${res.status}`}`, true);
        return;
      }
      notify("Deleted");
      state.draft = null;
      state.selected = null;
      await fetchEntries();
      if (state.entries.length > 0) {
        const first = state.entries[0];
        await openVersion(first.name, first.latest || first.versions[first.versions.length - 1]);
      } else {
        render();
      }
    }

    function renderTree() {
      const ul = $("fn-tree");
      ul.innerHTML = "";
      const slot = $("fn-new-slot");
      slot.innerHTML = "";
      slot.append(iconButton("plus", "New function", async () => {
        if (await confirmDiscard()) openNewFunctionDialog();
      }));

      if (!state.entries.length && !state.selected?.isNew) {
        ul.append(emptyPanel("No functions yet", {
          label: "New function",
          run: () => openNewFunctionDialog(),
        }));
        return;
      }

      // Build group -> entries map
      const groups = new Map();
      for (const e of state.entries) {
        const idx = e.name.lastIndexOf("/");
        const group = idx > 0 ? e.name.slice(0, idx) : "";
        if (!groups.has(group)) groups.set(group, []);
        groups.get(group).push(e);
      }

      for (const [group, items] of [...groups.entries()].sort((a, b) => a[0].localeCompare(b[0]))) {
        let container = ul;
        if (group) {
          const isOpen = state.openGroups.has(group);
          const row = h("li", { className: "tree-row tree-folder" + (isOpen ? " open" : ""), tabIndex: 0 },
            h("span", { className: "tree-tri" }, icon("triangle", 12)),
            h("span", { className: "tree-label", title: group }, titleCase(group)),
          );
          row.onclick = () => {
            if (state.openGroups.has(group)) state.openGroups.delete(group);
            else state.openGroups.add(group);
            renderTree();
          };
          row.oncontextmenu = (ev) => {
            ev.preventDefault();
            showMenu(ev.clientX, ev.clientY, [
              ["New function", async () => { if (await confirmDiscard()) openNewFunctionDialog(group); }],
            ]);
          };
          ul.append(row);
          if (!isOpen) continue;
          const sub = h("ul", { className: "tree-children" });
          ul.append(sub);
          container = sub;
        }

        for (const entry of items) {
          const shortName = entry.name.split("/").pop();
          const isOpen = state.openEntries.has(entry.name);
          const versions = [...(entry.versions || [])].reverse(); // newest first
          const row = h("li", {
            className: "tree-row tree-entry" + (isOpen ? " open" : "") + (state.selected?.name === entry.name ? " selected" : ""),
            tabIndex: 0,
            title: entry.name,
          },
            h("span", { className: "tree-tri" }, icon("triangle", 12)),
            h("span", { className: "tree-label" }, titleCase(shortName)),
          );
          row.onclick = async () => {
            if (state.openEntries.has(entry.name)) {
              state.openEntries.delete(entry.name);
              renderTree();
            } else {
              state.openEntries.add(entry.name);
              if (versions.length && (state.selected?.name !== entry.name)) {
                if (await confirmDiscard()) {
                  await openVersion(entry.name, versions[0]);
                  location.hash = `#functions/${entry.name}/${versions[0]}`;
                }
              } else {
                renderTree();
              }
            }
          };
          row.oncontextmenu = (ev) => {
            ev.preventDefault();
            const latest = versions[0] || "v1";
            showMenu(ev.clientX, ev.clientY, [
              ["New version", async () => {
                if (await confirmDiscard()) {
                  await openVersion(entry.name, latest);
                  state.draft.dirty = true;
                  state.draft.buildId = "";
                  state.draft.buildStatus = "not_built";
                  render();
                }
              }],
              ["Used by", () => showUsedBy(entry.name, latest)],
              "---",
              ["Delete function", () => deleteEntryOrVersion(entry.name, "")],
              "---",
              ["New function", async () => { if (await confirmDiscard()) openNewFunctionDialog(group); }],
            ]);
          };
          container.append(row);

          if (isOpen) {
            const vList = h("ul", { className: "tree-children" });
            for (const v of versions) {
              const vRow = h("li", {
                className: "tree-row tree-version" + (state.selected?.name === entry.name && state.selected?.version === v ? " selected" : ""),
                tabIndex: 0,
              }, h("span", { className: "tree-label" }, v));
              vRow.onclick = async () => {
                if (state.selected?.name === entry.name && state.selected?.version === v) return;
                if (await confirmDiscard()) {
                  await openVersion(entry.name, v);
                  location.hash = `#functions/${entry.name}/${v}`;
                }
              };
              vRow.oncontextmenu = (ev) => {
                ev.preventDefault();
                showMenu(ev.clientX, ev.clientY, [
                  ["New version from " + v, async () => {
                    if (await confirmDiscard()) {
                      await openVersion(entry.name, v);
                      state.selected.baseVersion = versions[0];
                      state.draft.dirty = true;
                      state.draft.buildId = "";
                      state.draft.buildStatus = "not_built";
                      render();
                    }
                  }],
                  ["Used by", () => showUsedBy(entry.name, v)],
                  "---",
                  ...(versions.length > 1 ? [["Delete " + v, () => deleteEntryOrVersion(entry.name, v)]] : []),
                  ["Delete function", () => deleteEntryOrVersion(entry.name, "")],
                ]);
              };
              vList.append(vRow);
            }
            container.append(vList);
          }
        }
      }
    }

    function renderEditor() {
      const head = $("fn-editor-head");
      const body = $("fn-editor-body");
      head.innerHTML = "";
      body.innerHTML = "";

      if (state.loadError) {
        body.append(h("div", { className: "load-error" }, state.loadError));
        return;
      }
      const d = state.draft;
      if (!d) {
        body.append(emptyPanel("No function selected"));
        return;
      }

      const sel = state.selected;
      const titleText = sel?.isNew ? `${titleCase(d.name)} · Not saved yet` : `${titleCase(d.name)} · ${sel?.version || ""}`;
      const statusChipClass = d.buildStatus === "built" ? "done" : d.buildStatus === "failed" ? "failed" : d.buildStatus === "building" ? "running" : "idle";
      const statusChip = h("span", { className: `chip ${statusChipClass}` }, h("span", { className: "dot" }), L.buildStatusText(d));

      const fmtBtn = h("button", { type: "button", onclick: doFormat, disabled: d.buildStatus === "building" }, "Format");
      const impBtn = h("button", { type: "button", onclick: () => { d.importsOpen = !d.importsOpen; renderEditor(); } }, `Imports (${d.imports.length})`);
      const buildBtn = h("button", { type: "button", onclick: doBuild, disabled: d.buildStatus === "building" }, "Build");
      const abortBtn = d.activeOpId ? h("button", { type: "button", className: "danger", onclick: () => doAbort(d.activeOpId) }, "Abort") : null;

      const canSave = !state.saving && d.buildStatus === "built" && !!d.buildId && !!creator();
      const saveTip = !creator()
        ? "Needs your name in the top bar"
        : d.buildStatus !== "built" || !d.buildId
          ? "Build the current draft before saving a new immutable version"
          : "Stores the exact built WASM binary as the next immutable version";
      const saveBtn = h("button", {
        type: "button",
        className: "primary",
        disabled: !canSave,
        title: saveTip,
        onclick: doSaveVersion,
      }, state.saving ? "Saving…" : "Save version");

      head.append(
        h("h2", { title: d.name }, titleText),
        statusChip,
        h("span", { className: "panel-actions" }, fmtBtn, impBtn, buildBtn, ...(abortBtn ? [abortBtn] : []), saveBtn),
      );

      // Description row
      const descInput = h("input", {
        className: "fn-desc-input",
        value: d.description,
        placeholder: "Short description of what this function does",
        oninput: (e) => { d.description = e.target.value; },
      });
      const descSaveBtn = (!sel?.isNew && !d.dirty)
        ? h("button", { type: "button", onclick: doSaveDescriptionOnly, title: "Updates description in place without creating a new version" }, "Save description")
        : null;
      body.append(h("div", { className: "fn-desc-row" },
        h("label", { className: "fn-field-label" }, "Description"),
        descInput,
        ...(descSaveBtn ? [descSaveBtn] : []),
      ));

      // Collapsible Imports panel
      if (d.importsOpen) {
        const impSection = h("div", { className: "fn-imports-box" });
        const rows = d.imports.map((imp, idx) => {
          const pIn = h("input", { value: imp.path, placeholder: "github.com/example/pkg", oninput: (e) => { imp.path = e.target.value; invalidateBuildIfChanged(); } });
          const vIn = h("input", { value: imp.version, placeholder: "v1.0.0", className: "fn-ver-input", oninput: (e) => { imp.version = e.target.value; invalidateBuildIfChanged(); } });
          const rm = h("button", { type: "button", className: "danger", onclick: () => { d.imports.splice(idx, 1); invalidateBuildIfChanged(); renderEditor(); } }, "Remove");
          return h("div", { className: "fn-import-row" }, pIn, vIn, rm);
        });
        const addImp = h("button", { type: "button", onclick: () => { d.imports.push({ path: "", version: "" }); renderEditor(); } }, "Add import");
        const resolveBtn = h("button", { type: "button", onclick: doResolveImports, disabled: d.buildStatus === "building" }, "Resolve modules");
        impSection.append(
          h("div", { className: "fn-section-bar" }, h("strong", {}, "Go module imports"), h("span", { className: "panel-actions" }, addImp, resolveBtn)),
          ...(rows.length ? rows : [h("div", { className: "muted" }, "No external module imports (standard library and factory/sdk are built in).")]),
          h("details", { className: "fn-gomod-details" },
            h("summary", {}, "go.mod / go.sum"),
            h("pre", { className: "code-block" }, d.goMod),
            ...(d.goSum ? [h("pre", { className: "code-block" }, d.goSum)] : []),
          ),
        );
        body.append(impSection);
      }

      // Go code editor with line numbers + local syntax highlight overlay
      const linesCount = Math.max(1, d.mainGo.split("\n").length);
      const gutter = h("div", { className: "fn-gutter", "aria-hidden": "true" },
        Array.from({ length: linesCount }, (_, i) => String(i + 1)).join("\n"),
      );
      const highlightEl = h("pre", { className: "fn-highlight", "aria-hidden": "true" });
      highlightEl.innerHTML = L.highlightGo(d.mainGo);
      const textarea = h("textarea", {
        id: "fn-code-editor",
        className: "fn-code-input",
        spellcheck: false,
        autocomplete: "off",
        "aria-label": "main.go source code",
        value: d.mainGo,
      });
      textarea.value = d.mainGo;
      textarea.addEventListener("input", () => {
        d.mainGo = textarea.value;
        highlightEl.innerHTML = L.highlightGo(d.mainGo);
        const lc = Math.max(1, d.mainGo.split("\n").length);
        gutter.textContent = Array.from({ length: lc }, (_, i) => String(i + 1)).join("\n");
        invalidateBuildIfChanged();
        // Update Save button state without rebuilding editor DOM
        const sb = head.querySelector("button.primary");
        if (sb) sb.disabled = true;
      });
      textarea.addEventListener("scroll", () => {
        highlightEl.scrollTop = textarea.scrollTop;
        highlightEl.scrollLeft = textarea.scrollLeft;
        gutter.scrollTop = textarea.scrollTop;
      });
      textarea.addEventListener("keydown", (ev) => {
        if (ev.key === "Tab") {
          ev.preventDefault();
          const start = textarea.selectionStart;
          const end = textarea.selectionEnd;
          textarea.value = textarea.value.slice(0, start) + "\t" + textarea.value.slice(end);
          textarea.selectionStart = textarea.selectionEnd = start + 1;
          textarea.dispatchEvent(new Event("input"));
        }
      });

      const editorWrap = h("div", { className: "fn-editor-wrap" },
        gutter,
        h("div", { className: "fn-editor-stage" }, highlightEl, textarea),
      );
      body.append(editorWrap);

      // Collapsible Diagnostics panel
      const diagDetails = h("details", { className: "fn-diagnostics", open: d.diagnosticsOpen || d.diagnostics.length > 0 });
      diagDetails.ontoggle = () => { d.diagnosticsOpen = diagDetails.open; };
      diagDetails.append(h("summary", {}, `Diagnostics (${d.diagnostics.length})`));
      if (d.diagnostics.length === 0) {
        diagDetails.append(h("div", { className: "muted" }, "No compiler or validation diagnostics."));
      } else {
        const list = h("ul", { className: "fn-diag-list" });
        for (const diag of d.diagnostics) {
          const loc = diag.file ? `${diag.file}${diag.line ? `:${diag.line}` : ""}${diag.column ? `:${diag.column}` : ""}` : diag.phase;
          const li = h("li", { className: `fn-diag-item ${diag.severity || "error"}`, tabIndex: 0 },
            h("span", { className: "fn-diag-loc" }, loc),
            h("span", { className: "fn-diag-msg" }, diag.message),
          );
          if (diag.line > 0 && (!diag.file || diag.file === "main.go")) {
            li.onclick = () => {
              const pos = L.lineToOffset(d.mainGo, diag.line);
              textarea.focus();
              textarea.setSelectionRange(pos, pos);
            };
          }
          list.append(li);
        }
        diagDetails.append(list);
      }
      body.append(diagDetails);
    }

    function renderTestPanel() {
      const actions = $("fn-test-actions");
      const body = $("fn-test-body");
      actions.innerHTML = "";
      body.innerHTML = "";

      const d = state.draft;
      if (!d) return;

      const runBtn = h("button", { type: "button", onclick: doRunTest, disabled: !!d.activeTestOpId }, "Run test");
      const runAllBtn = h("button", { type: "button", onclick: doRunAllTests, disabled: !!d.activeTestOpId || d.tests.length === 0 }, "Run all");
      const abortBtn = d.activeTestOpId ? h("button", { type: "button", className: "danger", onclick: () => doAbort(d.activeTestOpId) }, "Abort") : null;
      actions.append(runBtn, runAllBtn, ...(abortBtn ? [abortBtn] : []));

      if (d.debugSource) {
        body.append(h("div", { className: "fn-debug-banner" },
          `Debugging recorded input from ${d.debugSource.trace.slice(0, 8)}… · step ${d.debugSource.step}`,
        ));
      }

      // Saved test cases bar
      const casesBar = h("div", { className: "fn-cases-bar" });
      const caseSelect = h("select", {
        "aria-label": "Saved test cases",
        onchange: (e) => {
          const idx = Number(e.target.value);
          d.selectedCaseIdx = idx;
          if (idx >= 0 && d.tests[idx]) {
            const c = d.tests[idx];
            d.testInput = c.input_text || "";
            d.testParams = c.params ? JSON.stringify(c.params, null, 2) : "{}";
            d.testFiles = Object.entries(c.files || {}).map(([name, text]) => ({ name, text }));
            d.testExpectedType = c.expected_type || "";
            d.testExpectedOutput = c.expected_output || "";
            d.testExpectedErrorCode = c.expected_error_code || "";
            renderTestPanel();
          }
        },
      },
        h("option", { value: "-1", selected: d.selectedCaseIdx < 0 }, "Ad-hoc test"),
        ...d.tests.map((c, i) => h("option", { value: String(i), selected: d.selectedCaseIdx === i }, c.name || `Case ${i + 1}`)),
      );
      const saveCaseBtn = h("button", {
        type: "button",
        onclick: () => {
          let tc;
          try { tc = currentTestCasePayload(); } catch (err) { notify(`Invalid params JSON: ${err.message}`, true); return; }
          const nameInput = h("input", { value: d.selectedCaseIdx >= 0 ? d.tests[d.selectedCaseIdx].name : `case-${d.tests.length + 1}` });
          const cancel = h("button", { type: "button", onclick: () => dlg.close() }, "Cancel");
          const ok = h("button", {
            type: "button",
            className: "primary",
            onclick: () => {
              tc.name = nameInput.value.trim() || `case-${d.tests.length + 1}`;
              if (d.selectedCaseIdx >= 0) d.tests[d.selectedCaseIdx] = tc;
              else { d.tests.push(tc); d.selectedCaseIdx = d.tests.length - 1; }
              dlg.close();
              notify("Saved test case");
              renderTestPanel();
            },
          }, "Save case");
          const dlg = openDialog({ title: "Save test case", width: 440, body: h("label", {}, "Case name", nameInput), footer: [cancel, ok] });
        },
      }, "Save case");
      casesBar.append(caseSelect, saveCaseBtn);
      body.append(casesBar);

      // Input textarea
      const inputArea = h("textarea", {
        className: "fn-mono-area",
        rows: 4,
        placeholder: "JSON or text input",
        "aria-label": "Test input",
        oninput: (e) => { d.testInput = e.target.value; },
      });
      inputArea.value = d.testInput;
      body.append(h("label", { className: "fn-block-label" }, "Input", inputArea));

      // Params textarea
      const paramsArea = h("textarea", {
        className: "fn-mono-area",
        rows: 2,
        placeholder: "{}",
        "aria-label": "Parameters JSON",
        oninput: (e) => { d.testParams = e.target.value; },
      });
      paramsArea.value = d.testParams;
      body.append(h("label", { className: "fn-block-label" }, "Parameters (JSON)", paramsArea));

      // Bound files
      const filesBox = h("div", { className: "fn-files-box" });
      const addFileBtn = h("button", { type: "button", onclick: () => { d.testFiles.push({ name: "report", text: "" }); renderTestPanel(); } }, "Add file");
      filesBox.append(h("div", { className: "fn-section-bar" }, h("span", { className: "fn-field-label" }, "Bound files"), addFileBtn));
      d.testFiles.forEach((f, idx) => {
        const nameInput = h("input", { value: f.name, placeholder: "report", oninput: (e) => { f.name = e.target.value; } });
        const tIn = h("textarea", { className: "fn-mono-area", rows: 2, placeholder: "File content", oninput: (e) => { f.text = e.target.value; delete f.base64; } });
        tIn.value = f.text || "";
        const rm = h("button", { type: "button", className: "danger", onclick: () => { d.testFiles.splice(idx, 1); renderTestPanel(); } }, "Remove");
        filesBox.append(h("div", { className: "fn-file-item" }, h("div", { className: "fn-file-head" }, nameInput, rm), tIn));
      });
      body.append(filesBox);

      // Expected assertion
      const expType = h("select", {
        "aria-label": "Expected assertion type",
        onchange: (e) => { d.testExpectedType = e.target.value; renderTestPanel(); },
      },
        h("option", { value: "", selected: !d.testExpectedType }, "No assertion"),
        h("option", { value: "json", selected: d.testExpectedType === "json" }, "JSON match"),
        h("option", { value: "exact", selected: d.testExpectedType === "exact" }, "Exact text"),
        h("option", { value: "error", selected: d.testExpectedType === "error" }, "Expected error code"),
      );
      const expVal = h("input", {
        value: d.testExpectedType === "error" ? d.testExpectedErrorCode : d.testExpectedOutput,
        placeholder: d.testExpectedType === "error" ? "guest_error" : "Expected output",
        oninput: (e) => {
          if (d.testExpectedType === "error") d.testExpectedErrorCode = e.target.value;
          else d.testExpectedOutput = e.target.value;
        },
      });
      body.append(h("div", { className: "fn-expected-row" }, expType, ...(d.testExpectedType ? [expVal] : [])));

      // Single test result
      if (d.lastTestResult) {
        body.append(renderOneTestResult(d.lastTestResult));
      }
      // Run-all results
      if (d.allTestResults && Array.isArray(d.allTestResults.results)) {
        const wrap = h("div", { className: "fn-all-results" },
          h("h3", {}, d.allTestResults.all_passed ? "All tests passed" : "Some tests failed"),
          ...d.allTestResults.results.map((r) => renderOneTestResult(r)),
        );
        body.append(wrap);
      }
    }

    function renderOneTestResult(r) {
      const box = h("div", { className: "fn-result-box" });
      const chipKind = r.ok ? (r.assertion && !r.assertion.passed ? "failed" : "done") : "failed";
      const chipLabel = r.ok ? (r.assertion ? (r.assertion.passed ? "Passed" : "Assertion failed") : "Completed") : (r.error_code || "Failed");
      box.append(h("div", { className: "fn-result-meta" },
        h("span", { className: `chip ${chipKind}` }, h("span", { className: "dot" }), chipLabel),
        h("span", { className: "muted" }, `load ${r.load_duration_ms} ms · exec ${r.exec_duration_ms} ms · ${L.formatBytes(r.memory_bytes)}`),
      ));
      if (r.assertion && !r.assertion.passed) {
        box.append(h("div", { className: "fn-assertion-diff" },
          h("div", { className: "field-error" }, r.assertion.message),
          h("pre", { className: "code-block" }, `Expected: ${r.assertion.expected}\nActual:   ${r.assertion.actual}`),
        ));
      }
      if (r.ok) {
        let shown = r.output_text || "";
        if (r.content_type && r.content_type.includes("json")) {
          try { shown = JSON.stringify(JSON.parse(shown), null, 2); } catch { /* keep raw */ }
        }
        box.append(h("pre", { className: "code-block fn-output-pre" }, shown));
      } else {
        box.append(h("div", { className: "field-error" }, `${r.error_code || "error"}: ${r.error_message || ""}`));
        if (r.error_stack) box.append(h("pre", { className: "code-block" }, r.error_stack));
      }
      if (r.logs && r.logs.length) {
        const logLines = r.logs.map((lg) => `[${lg.level}] ${lg.message}${lg.fields ? " " + JSON.stringify(lg.fields) : ""}`);
        if (r.logs_truncated) logLines.push(`(truncated: ${r.logs_omitted} omitted)`);
        box.append(h("details", { open: true }, h("summary", {}, `Logs (${r.logs.length})`), h("pre", { className: "code-block" }, logLines.join("\n"))));
      }
      if (r.stderr) {
        box.append(h("details", {}, h("summary", {}, "Stderr"), h("pre", { className: "code-block" }, r.stderr)));
      }
      return box;
    }

    function render() {
      renderTree();
      renderEditor();
      renderTestPanel();
    }

    async function show(rest) {
      state.loadError = "";
      try {
        await fetchEntries();
      } catch (err) {
        state.loadError = `Cannot list functions: ${err.message}`;
        render();
        return;
      }

      const [pathPart = "", queryPart = ""] = String(rest || "").replace(/^\//, "").split("?");
      const params = new URLSearchParams(queryPart);
      const debugQuery = params.get("debug") ? { trace: params.get("debug"), step: params.get("step"), attempt: params.get("attempt") || "1" } : null;

      if (pathPart) {
        const idx = pathPart.lastIndexOf("/");
        if (idx > 0 && /^v\d+$/.test(pathPart.slice(idx + 1))) {
          const name = pathPart.slice(0, idx);
          const version = pathPart.slice(idx + 1);
          if (!state.draft || !state.draft.dirty || debugQuery) {
            await openVersion(name, version, debugQuery);
            return;
          }
        }
      }

      // Preserve unsaved draft across navigation!
      if (state.draft && state.draft.dirty) {
        render();
        return;
      }

      if (!state.selected && state.entries.length > 0) {
        const first = state.entries[0];
        const latest = first.latest || first.versions[first.versions.length - 1];
        await openVersion(first.name, latest, debugQuery);
        return;
      }
      render();
    }

    function hide() {
      // Keep draft alive across page switches!
    }

    tabs.functions = { show, hide };
  })();
}
