"use strict";
// LLM Gateway configuration: list configured providers, run live model discovery,
// inspect model capabilities and context windows, and choose which models are listed for agents.

const LLMGatewayLogic = (() => {
  const routeKeyFor = (model) => String(model?.alias || model?.id || "");

  function selectionFromModels(models) {
    const out = {};
    for (const model of Array.isArray(models) ? models : []) {
      if (!model?.enabled) continue;
      const key = routeKeyFor(model);
      if (key && model.id) out[key] = model.id;
    }
    return out;
  }

  function sameSelection(a, b) {
    const keysA = Object.keys(a || {}).sort();
    const keysB = Object.keys(b || {}).sort();
    if (keysA.length !== keysB.length) return false;
    return keysA.every((key, i) => key === keysB[i] && a[key] === b[key]);
  }

  function filterModels(models, query = "", freeOnly = false) {
    const needle = String(query || "").trim().toLowerCase();
    return (Array.isArray(models) ? models : []).filter((m) => {
      if (freeOnly && !m.free) return false;
      if (!needle) return true;
      const haystack = [
        m.name, m.id, m.alias, m.family, m.version, m.parameters,
        m.quantization, m.format, m.pricing, ...(Array.isArray(m.capabilities) ? m.capabilities : []),
      ].filter(Boolean).join(" ").toLowerCase();
      return haystack.includes(needle);
    });
  }

  function modelState(model) {
    if (model.available) return ["done", "Available", "Reported by upstream /models"];
    if (model.configured) return ["idle", "Configured", "Configured in config.yaml, not reported by discovery"];
    return ["failed", "Unavailable", "Not currently reported by upstream"];
  }

  function formatContext(tokens, maxOutput = 0) {
    const n = Number(tokens);
    if (!Number.isFinite(n) || n <= 0) return { text: "—", tip: "" };
    const text = n.toLocaleString("en-US");
    const out = Number(maxOutput);
    const tip = Number.isFinite(out) && out > 0
      ? `${text} context tokens, ${out.toLocaleString("en-US")} max output tokens`
      : `${text} context tokens`;
    return { text, tip };
  }

  const SORT_COLUMNS = [
    { key: "use", label: "Use", defaultDir: "desc", title: "Sorts by whether the model is enabled for agents" },
    { key: "model", label: "Model", name: true, defaultDir: "asc", title: "Sorts by model display name" },
    { key: "family", label: "Family", defaultDir: "asc", title: "Sorts by model family" },
    { key: "version", label: "Version", defaultDir: "asc", title: "Sorts by model version" },
    { key: "parameters", label: "Parameters", defaultDir: "desc", title: "Sorts by parameter count" },
    { key: "quantization", label: "Quantization", opt: true, defaultDir: "asc", title: "Sorts by quantization and format" },
    { key: "context", label: "Context", numeric: true, defaultDir: "desc", title: "Sorts by context window size" },
    { key: "capabilities", label: "Capabilities", opt: true, defaultDir: "asc", title: "Sorts by model capabilities" },
    { key: "pricing", label: "Pricing", opt: true, defaultDir: "asc", title: "Sorts by model price" },
    { key: "state", label: "State", defaultDir: "asc", title: "Sorts by availability state" },
  ];

  const cmpNatural = (a, b) => String(a).localeCompare(String(b), undefined, { numeric: true, sensitivity: "base" });
  const cmpModelName = (a, b) => cmpNatural(a?.name || a?.id || "", b?.name || b?.id || "") || cmpNatural(a?.id || "", b?.id || "");
  const isModelEnabled = (model, draft) => (draft ? Object.prototype.hasOwnProperty.call(draft, routeKeyFor(model)) : !!model?.enabled);
  const quantLabel = (model) => [model?.quantization, model?.format].filter(Boolean).join(" · ");
  const capsLabel = (model) => (Array.isArray(model?.capabilities) && model.capabilities.length ? model.capabilities.join(", ") : "");

  function parseParamCount(raw) {
    const s = String(raw || "").trim();
    if (!s) return null;
    const mult = (unit) => ({ K: 1e3, M: 1e6, B: 1e9, T: 1e12 })[String(unit || "").toUpperCase()] || 1;
    const moe = s.match(/^(\d+(?:\.\d+)?)\s*x\s*(\d+(?:\.\d+)?)\s*([KMBT])?\b/i);
    if (moe) return Number(moe[1]) * Number(moe[2]) * mult(moe[3]);
    const single = s.match(/(\d+(?:\.\d+)?)\s*([KMBT])\b/i);
    if (single) return Number(single[1]) * mult(single[2]);
    return null;
  }

  function parsePricing(model) {
    if (model?.free) return [0, 0];
    const s = String(model?.pricing || "").trim();
    if (!s) return null;
    if (/^free$/i.test(s)) return [0, 0];
    const nums = [];
    for (const m of s.matchAll(/\$\s*(\d+(?:\.\d+)?)/g)) nums.push(Number(m[1]));
    if (nums.length) return [nums[0], nums[1] ?? nums[0]];
    return null;
  }

  function defaultSortDir(key) {
    return SORT_COLUMNS.find((c) => c.key === key)?.defaultDir || "asc";
  }

  function compareField(a, b, key, { draft } = {}) {
    switch (key) {
      case "use":
        return (isModelEnabled(a, draft) ? 1 : 0) - (isModelEnabled(b, draft) ? 1 : 0);
      case "model":
        return cmpModelName(a, b);
      case "family": {
        const av = String(a?.family || "").trim();
        const bv = String(b?.family || "").trim();
        if (!av || !bv) return !av && !bv ? 0 : null;
        return cmpNatural(av, bv);
      }
      case "version": {
        const av = String(a?.version || "").trim();
        const bv = String(b?.version || "").trim();
        if (!av || !bv) return !av && !bv ? 0 : null;
        const norm = (v) => v.replace(/^v(?=\d)/i, "");
        return cmpNatural(norm(av), norm(bv)) || cmpNatural(av, bv);
      }
      case "parameters": {
        const as = String(a?.parameters || "").trim();
        const bs = String(b?.parameters || "").trim();
        if (!as || !bs) return !as && !bs ? 0 : null;
        const an = parseParamCount(as);
        const bn = parseParamCount(bs);
        if (an !== null && bn !== null) return an - bn || cmpNatural(as, bs);
        if (an !== null) return -1;
        if (bn !== null) return 1;
        return cmpNatural(as, bs);
      }
      case "quantization": {
        const av = quantLabel(a);
        const bv = quantLabel(b);
        if (!av || !bv) return !av && !bv ? 0 : null;
        return cmpNatural(av, bv);
      }
      case "context": {
        const an = Number(a?.context_window) || 0;
        const bn = Number(b?.context_window) || 0;
        if (an <= 0 || bn <= 0) return an <= 0 && bn <= 0 ? 0 : null;
        return an - bn || (Number(a?.max_output_tokens) || 0) - (Number(b?.max_output_tokens) || 0);
      }
      case "capabilities": {
        const av = capsLabel(a);
        const bv = capsLabel(b);
        if (!av || !bv) return !av && !bv ? 0 : null;
        return cmpNatural(av, bv);
      }
      case "pricing": {
        const as = String(a?.pricing || "").trim();
        const bs = String(b?.pricing || "").trim();
        const ap = parsePricing(a);
        const bp = parsePricing(b);
        if ((!as && !ap) || (!bs && !bp)) return (!as && !ap) && (!bs && !bp) ? 0 : null;
        if (ap && bp) return (ap[0] - bp[0]) || (ap[1] - bp[1]);
        if (ap) return -1;
        if (bp) return 1;
        return cmpNatural(as, bs);
      }
      case "state":
        return cmpNatural(modelState(a)[1], modelState(b)[1]);
      default:
        return 0;
    }
  }

  function hasSortValue(model, key) {
    switch (key) {
      case "family": return !!String(model?.family || "").trim();
      case "version": return !!String(model?.version || "").trim();
      case "parameters": return !!String(model?.parameters || "").trim();
      case "quantization": return !!quantLabel(model);
      case "context": return (Number(model?.context_window) || 0) > 0;
      case "capabilities": return !!capsLabel(model);
      case "pricing": return !!String(model?.pricing || "").trim() || !!model?.free;
      default: return true;
    }
  }

  function sortModels(models, sortKey = "", sortDir = "asc", opts = {}) {
    const list = Array.isArray(models) ? models.slice() : [];
    if (!sortKey) return list;
    const dir = sortDir === "desc" ? -1 : 1;
    return list.sort((a, b) => {
      const aHas = hasSortValue(a, sortKey);
      const bHas = hasSortValue(b, sortKey);
      if (!aHas && !bHas) return cmpModelName(a, b);
      if (!aHas) return 1; // keep missing values after populated rows in either direction
      if (!bHas) return -1;
      const cmp = compareField(a, b, sortKey, opts);
      return (cmp ? cmp * dir : 0) || cmpModelName(a, b);
    });
  }

  function formatSpeedMeta({ tokensPerSecond, completionTokens, generationMs, durationMs, streaming, elapsedMs } = {}) {
    if (streaming) {
      const s = Number(elapsedMs) > 0 ? `${(Number(elapsedMs) / 1000).toFixed(1)} s` : "0.0 s";
      return `Generating… ${s}`;
    }
    const secMs = Number(generationMs) > 0 ? Number(generationMs) : Number(durationMs) || 0;
    const secText = secMs > 0 ? `${(secMs / 1000).toFixed(2)} s` : "";
    const parts = [];
    if (Number.isFinite(Number(tokensPerSecond)) && Number(tokensPerSecond) > 0) {
      parts.push(`${Number(tokensPerSecond).toFixed(1)} tok/s`);
    }
    if (Number.isFinite(Number(completionTokens)) && Number(completionTokens) > 0) {
      parts.push(`${Number(completionTokens).toLocaleString("en-US")} tokens`);
    }
    if (secText) parts.push(secText);
    if (!parts.length) return "";
    if (!Number(tokensPerSecond) && secText) return `${secText} · tok/s unavailable`;
    return parts.join(" · ");
  }

  function formatConversationMarkdown({ providerName, modelName, modelId, messages, exportedAt } = {}) {
    const title = modelName || modelId || "Model";
    const lines = [
      `# Chat with ${title}`,
      "",
      `- Provider: ${providerName || "unknown"}`,
      `- Model: \`${modelId || title}\``,
      `- Exported: ${exportedAt || new Date().toISOString()}`,
    ];
    for (const msg of Array.isArray(messages) ? messages : []) {
      lines.push("", "---", "");
      if (msg.role === "user") {
        lines.push("## User", "", String(msg.content || ""));
        continue;
      }
      const stats = formatSpeedMeta(msg.meta);
      lines.push(stats ? `## Assistant (${stats})` : "## Assistant", "");
      if (msg.reasoning) {
        lines.push("<details>", "<summary>Reasoning</summary>", "", String(msg.reasoning), "", "</details>", "");
      }
      lines.push(String(msg.content || ""));
    }
    lines.push("");
    return lines.join("\n");
  }

  function conversationFilename(modelName, modelId) {
    const slug = String(modelName || modelId || "model")
      .toLowerCase()
      .replace(/[^a-z0-9]+/g, "-")
      .replace(/^-+|-+$/g, "") || "model";
    return `${slug}-chat.md`;
  }

  function parseSSEBuffer(buffer, onEvent) {
    const normalized = String(buffer || "").replace(/\r\n?/g, "\n");
    const blocks = normalized.split("\n\n");
    const remainder = blocks.pop() ?? "";
    for (const block of blocks) {
      const dataLines = [];
      for (const line of block.split("\n")) {
        if (!line || line.startsWith(":")) continue;
        if (line.startsWith("data:")) dataLines.push(line.slice(5).trimStart());
      }
      if (!dataLines.length) continue;
      const payload = dataLines.join("\n");
      if (payload === "[DONE]") continue;
      try { onEvent(JSON.parse(payload)); } catch { /* ignore malformed partial SSE JSON */ }
    }
    return remainder;
  }

  return {
    SORT_COLUMNS, routeKeyFor, selectionFromModels, sameSelection, filterModels, sortModels,
    defaultSortDir, modelState, formatContext, formatSpeedMeta, formatConversationMarkdown,
    conversationFilename, parseSSEBuffer,
  };
})();

(() => {
  const L = LLMGatewayLogic;
  const API = "/api/llm/api/providers";
  const state = {
    providers: [],
    selected: "",
    provider: null,
    models: [],
    discoveryError: "",
    saved: {},
    draft: {},
    filter: "",
    freeOnly: false,
    sortKey: "",
    sortDir: "asc",
    seq: 0,
    healthSeq: 0,
    loading: false,
    saving: false,
    loaded: false,
  };

  const list = $("llm-providers");
  const empty = $("llm-providers-empty");
  const main = $("llm-gateway-main");
  const title = $("llm-gateway-title");
  const actions = $("llm-gateway-actions");
  const health = new Map();
  const dots = new Map();

  const enc = encodeURIComponent;
  const selectedHash = (name) => `#llm-gateway/${enc(name)}`;
  const pageIsActive = () => typeof activeTab === "undefined" || activeTab === "llm-gateway";
  const hasEdits = () => !!state.selected && !L.sameSelection(state.draft, state.saved);

  function paintDot(dot, name) {
    const status = health.get(name);
    const kind = !status ? "unknown" : status.ok ? "ok" : "bad";
    const label = !status ? "Checking provider…" : status.label;
    dot.className = `mcp-health ${kind}`;
    dot.title = label;
    dot.ariaLabel = label;
  }

  function renderList() {
    dots.clear();
    list.replaceChildren(...state.providers.map((p) => {
      const dot = h("span", { role: "img" });
      paintDot(dot, p.name);
      dots.set(p.name, dot);
      const li = h("li", { role: "option", tabIndex: 0, "aria-selected": String(p.name === state.selected) },
        h("span", { className: "row-title", dataset: { full: p.name } }, p.name), dot);
      const choose = () => { if (p.name !== state.selected) location.hash = selectedHash(p.name); };
      li.addEventListener("click", choose);
      li.addEventListener("keydown", (ev) => { if (ev.key === "Enter" || ev.key === " ") { ev.preventDefault(); choose(); } });
      return li;
    }));
    empty.replaceChildren(...(state.providers.length ? [] : [emptyPanel("No LLM providers configured")]));
  }

  function updateHeaderActions() {
    const saveBtn = actions.querySelector(".llm-save-btn");
    const refreshBtn = actions.querySelector(".llm-refresh-btn");
    if (refreshBtn) refreshBtn.disabled = !state.selected || state.loading || state.saving;
    if (saveBtn) {
      const dirty = hasEdits();
      saveBtn.disabled = !state.selected || state.loading || state.saving || !dirty;
      saveBtn.title = !state.selected ? "Needs a selected provider"
        : state.saving ? "Saving model selection"
          : dirty ? "Saves the checked models as available for agents"
            : "No unsaved edits";
    }
    const countNode = main.querySelector(".llm-enabled-count");
    if (countNode) {
      const enabledCount = Object.keys(state.draft).length;
      countNode.textContent = `${enabledCount} enabled · ${state.models.length} ${state.models.length === 1 ? "model" : "models"}`;
    }
  }

  function toggleSort(key) {
    if (state.sortKey === key) state.sortDir = state.sortDir === "asc" ? "desc" : "asc";
    else {
      state.sortKey = key;
      state.sortDir = L.defaultSortDir(key);
    }
    renderBody();
  }

  function renderHeader() {
    title.textContent = state.selected || "";
    if (!state.selected) {
      actions.replaceChildren();
      return;
    }
    const search = h("input", {
      id: "llm-model-search",
      className: "list-filter llm-search-input",
      type: "search",
      placeholder: "Search",
      value: state.filter,
      "aria-label": "Search models",
      title: "Searches models by name, ID, family, parameters, quantization, capabilities, or pricing",
      autocomplete: "off",
      spellcheck: false,
      oninput: () => { state.filter = search.value; renderBody(); },
      onkeydown: (ev) => { if (ev.key === "Escape" && search.value) { ev.stopPropagation(); state.filter = search.value = ""; renderBody(); } },
    });
    const refreshBtn = iconButton("refresh", "Discover models", () => discoverSelected(true), { className: "icon-button llm-refresh-btn" });
    const saveBtn = h("button", {
      type: "button",
      className: "primary llm-save-btn",
      onclick: () => saveSelection(),
    }, "Save");
    actions.replaceChildren(search, refreshBtn, saveBtn);
    updateHeaderActions();
  }

  function renderBody() {
    if (!state.providers.length) {
      main.replaceChildren(emptyPanel("No LLM providers configured"));
      return;
    }
    if (!state.selected || state.loading && !state.provider) {
      main.replaceChildren(emptyPanel("Discovering models…"));
      return;
    }
    const provider = state.provider || state.providers.find((p) => p.name === state.selected);
    const hasFree = state.models.some((m) => m.free);
    if (!hasFree) state.freeOnly = false;

    const metaParts = [
      h("span", { className: "mono", dataset: { full: provider.base_url } }, provider.base_url),
      h("span", { className: "llm-meta-sep", "aria-hidden": "true" }, "·"),
      h("span", {}, `Auth: ${provider.auth_type || "none"}`),
      h("span", { className: "llm-meta-sep", "aria-hidden": "true" }, "·"),
      h("span", {}, provider.streaming ? "Streaming" : "Buffered"),
      h("span", { className: "llm-meta-sep", "aria-hidden": "true" }, "·"),
      h("span", { className: "llm-enabled-count" }, `${Object.keys(state.draft).length} enabled · ${state.models.length} ${state.models.length === 1 ? "model" : "models"}`),
    ];

    let freeToggle = null;
    if (hasFree) {
      const box = h("input", {
        id: "llm-free-only",
        type: "checkbox",
        checked: state.freeOnly,
        onchange: () => { state.freeOnly = box.checked; renderBody(); },
      });
      freeToggle = h("label", { className: "check", htmlFor: "llm-free-only", title: "Shows only zero-cost models" }, box, "Free only");
    }

    const metaBar = h("div", { className: "llm-meta-bar" },
      h("div", { className: "llm-meta-items" }, ...metaParts),
      freeToggle);

    const errBanner = state.discoveryError
      ? h("p", { className: "error-text llm-discovery-error", role: "alert" }, `Cannot discover models: ${state.discoveryError}`)
      : null;

    const visible = L.sortModels(
      L.filterModels(state.models, state.filter, state.freeOnly),
      state.sortKey,
      state.sortDir,
      { draft: state.draft },
    );
    let content;
    if (!state.models.length) {
      content = emptyPanel("No models found");
    } else if (!visible.length) {
      content = emptyPanel("No matching models");
    } else {
      const rows = visible.map((m) => {
        const key = L.routeKeyFor(m);
        const checked = Object.prototype.hasOwnProperty.call(state.draft, key);
        const checkbox = h("input", {
          type: "checkbox",
          checked,
          "aria-label": `Enable ${m.name || m.id}`,
          title: "Checked models are listed as available for agents",
          onchange: () => {
            if (checkbox.checked) state.draft[key] = m.id;
            else delete state.draft[key];
            updateHeaderActions();
            if (state.sortKey === "use") renderBody();
          },
        });
        const displayName = m.name || m.id;
        const idText = m.alias && m.alias !== m.id ? `${m.alias} → ${m.id}` : m.id;
        const showIDLine = idText !== displayName;
        const modelCell = h("td", { className: "llm-model-cell name-cell" },
          h("div", { className: "llm-model-name", dataset: { full: displayName } }, displayName),
          showIDLine ? h("div", { className: "llm-model-id mono", dataset: { full: idText } }, idText) : null);
        const quantText = [m.quantization, m.format].filter(Boolean).join(" · ");
        const ctx = L.formatContext(m.context_window, m.max_output_tokens);
        const capsText = Array.isArray(m.capabilities) && m.capabilities.length ? m.capabilities.join(", ") : "";
        const [chipKind, chipWord, chipTip] = L.modelState(m);
        const valOrDash = (v, extraClass = "", withFull = false) => h("td", {
          className: [extraClass, v ? "" : "muted"].filter(Boolean).join(" "),
          dataset: withFull && v ? { full: v } : undefined,
        }, v || "—");

        const tr = h("tr", {},
          h("td", { className: "llm-check-cell" }, checkbox),
          modelCell,
          valOrDash(m.family, "llm-family-cell", true),
          valOrDash(m.version),
          valOrDash(m.parameters),
          valOrDash(quantText, "opt"),
          h("td", { className: ctx.text === "—" ? "num muted" : "num", title: ctx.tip || undefined }, ctx.text),
          valOrDash(capsText, "opt llm-caps-cell", true),
          valOrDash(m.pricing, "opt llm-pricing-cell", true),
          h("td", { className: "fit" }, statusChip(chipKind, chipWord, chipTip)));
        tr.addEventListener("contextmenu", (ev) => openMenu(ev, [
          ["Chat with model…", () => openModelChat(m), "", `Opens an ephemeral test chat with ${displayName}`],
        ]));
        return tr;
      });
      const thead = h("thead", {},
        h("tr", {}, ...L.SORT_COLUMNS.map((col) => {
          const active = state.sortKey === col.key;
          const ariaSort = active ? (state.sortDir === "asc" ? "ascending" : "descending") : "none";
          const thClass = [
            col.numeric ? "num" : "",
            col.opt ? "opt" : "",
            col.name ? "name-cell llm-model-cell" : "",
            col.key === "use" ? "llm-check-cell" : "",
          ].filter(Boolean).join(" ");
          const indicator = h("span", { className: "llm-sort-ind", "aria-hidden": "true" },
            active ? (state.sortDir === "asc" ? "▲" : "▼") : "");
          const btn = h("button", {
            type: "button",
            className: active ? "llm-sort-btn active" : "llm-sort-btn",
            dataset: col.name ? { full: col.label } : undefined,
            title: col.title,
            onclick: () => toggleSort(col.key),
          }, h("span", {}, col.label), indicator);
          return h("th", { scope: "col", className: thClass, "aria-sort": ariaSort }, btn);
        })));
      content = h("table", { className: "data-table" }, thead, h("tbody", {}, ...rows));
    }

    main.replaceChildren(...[metaBar, errBanner, content].filter(Boolean));
  }

  let chatFieldSeq = 0;

  function renderFormattedMarkdown(text, resized = () => {}) {
    if (typeof InteractiveSession !== "undefined" && typeof InteractiveSession.renderRich === "function") {
      return InteractiveSession.renderRich(text, resized);
    }
    if (typeof renderMarkdown === "function") return renderMarkdown(text);
    return h("div", { className: "markdown-body" }, String(text || ""));
  }

  function downloadTextFile(filename, content) {
    const blob = new Blob([content], { type: "text/markdown;charset=utf-8" });
    const url = URL.createObjectURL(blob);
    const link = h("a", { href: url, download: filename, hidden: true });
    document.body.append(link);
    link.click();
    link.remove();
    setTimeout(() => URL.revokeObjectURL(url), 1000);
  }

  function openModelChat(model) {
    const providerName = state.selected;
    if (!providerName || !model?.id) return;
    const displayName = model.name || model.id;
    const messages = [];
    let sending = false;
    let abortCtrl = null;
    let timerId = null;
    let renderPending = false;
    let atEnd = true;

    const history = h("div", { className: "chat-history", role: "log", tabIndex: 0, "aria-label": `Test chat with ${displayName}` });
    history.addEventListener("scroll", () => {
      if (history.clientHeight) atEnd = history.scrollHeight - history.scrollTop - history.clientHeight < 48;
    });
    const scrollToBottom = () => {
      if (!atEnd) return;
      history.scrollTop = history.scrollHeight;
    };

    const errorBox = h("p", { className: "error-line chat-error", role: "alert", hidden: true });
    const inputId = `llm-chat-input-${++chatFieldSeq}`;
    const input = h("textarea", { id: inputId, className: "chat-input", rows: 1, autocomplete: "off" });
    const sendBtn = h("button", { type: "button", className: "primary", onclick: () => sendTurn() }, "Send");
    const composer = h("div", { className: "chat-composer" }, errorBox,
      h("div", { className: "actions" },
        h("div", { className: "field" }, h("label", { htmlFor: inputId }, "Message"), input),
        sendBtn));

    const downloadBtn = h("button", {
      type: "button",
      className: "llm-chat-download",
      onclick: () => downloadTextFile(
        L.conversationFilename(displayName, model.id),
        L.formatConversationMarkdown({ providerName, modelName: displayName, modelId: model.id, messages }),
      ),
    }, "Download");
    const closeBtn = h("button", { type: "button", onclick: () => dlg.attemptClose() }, "Close");

    const grow = () => {
      input.style.height = "auto";
      input.style.height = `${Math.min(200, input.scrollHeight + 2)}px`;
    };
    const updateControls = () => {
      const sendReason = sending ? "Waits for the answer" : input.value.trim() ? "" : "Needs a message";
      sendBtn.disabled = !!sendReason;
      sendBtn.title = sendReason || `Sends the message to ${displayName}`;
      downloadBtn.disabled = messages.length === 0;
      downloadBtn.title = messages.length === 0
        ? "Needs at least one message"
        : "Downloads the entire conversation as Markdown";
    };

    const renderHistory = () => {
      if (!messages.length) {
        history.replaceChildren(emptyPanel("Send a message to test this model"));
        updateControls();
        return;
      }
      const nodes = messages.map((msg) => {
        if (msg.role === "user") {
          return h("div", { className: "chat-message user" },
            h("div", { className: "chat-author" }, "You"),
            h("div", { className: "chat-bubble llm-chat-user-text" }, msg.content));
        }
        const statsText = L.formatSpeedMeta(msg.meta);
        const statsNode = statsText ? h("span", { className: "llm-chat-stats" }, statsText) : null;
        const copyTextValue = () => msg.content || msg.reasoning || "";
        const copyBtn = msg.meta?.streaming || !copyTextValue()
          ? null
          : copyButton(copyTextValue, "response");
        const reasoningNode = msg.reasoning
          ? h("details", { className: "chat-detail llm-chat-reasoning", open: !!msg.meta?.streaming && !msg.content },
            h("summary", {}, "Reasoning"),
            h("pre", { className: "file-block prose" }, msg.reasoning))
          : null;
        const bodyNode = msg.content
          ? renderFormattedMarkdown(msg.content, scrollToBottom)
          : msg.meta?.streaming
            ? h("div", { className: "chat-busy" }, msg.reasoning ? "Generating answer…" : "Waiting for first token…")
            : h("p", { className: "muted" }, "Empty response");
        return h("div", { className: "chat-message assistant" },
          h("div", { className: "chat-author" }, h("span", {}, displayName), statsNode, copyBtn),
          reasoningNode,
          bodyNode);
      });
      history.replaceChildren(...nodes);
      updateControls();
      scrollToBottom();
    };

    const scheduleRender = () => {
      if (renderPending) return;
      renderPending = true;
      const run = () => { renderPending = false; renderHistory(); };
      if (typeof requestAnimationFrame === "function") requestAnimationFrame(run);
      else run();
    };

    const stopTimer = () => {
      if (timerId !== null) { clearInterval(timerId); timerId = null; }
    };

    async function sendTurn() {
      const text = input.value.trim();
      if (!text || sending) return;
      errorBox.hidden = true;
      errorBox.textContent = "";
      messages.push({ role: "user", content: text });
      const reqMessages = messages.map((m) => ({ role: m.role, content: m.content }));
      const started = Date.now();
      const assistantMsg = {
        role: "assistant",
        content: "",
        reasoning: "",
        meta: { streaming: true, elapsedMs: 0 },
      };
      messages.push(assistantMsg);
      input.value = "";
      grow();
      sending = true;
      atEnd = true;
      renderHistory();

      stopTimer();
      timerId = setInterval(() => {
        if (!assistantMsg.meta.streaming) return;
        assistantMsg.meta.elapsedMs = Date.now() - started;
        const live = history.querySelector(".chat-message.assistant:last-child .llm-chat-stats");
        if (live) live.textContent = L.formatSpeedMeta(assistantMsg.meta);
      }, 100);

      abortCtrl = new AbortController();
      try {
        const res = await fetch(`${API}/${enc(providerName)}/chat`, {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ model: model.id, messages: reqMessages }),
          signal: abortCtrl.signal,
        });
        if (!res.ok) {
          const errMsg = typeof errorMessage === "function" ? errorMessage(await res.text(), res) : `HTTP ${res.status}`;
          throw new Error(errMsg);
        }
        const ctype = String(res.headers?.get("content-type") || "").toLowerCase();
        if (ctype.includes("text/event-stream") && res.body?.getReader) {
          const reader = res.body.getReader();
          const decoder = new TextDecoder();
          let sseBuf = "";
          let terminalError = "";
          const handleEvent = (ev) => {
            if (ev.error) {
              terminalError = errorDetail(ev.error) || "The provider stopped the reply without giving a reason.";
              return;
            }
            if (ev.delta) assistantMsg.content += ev.delta;
            if (ev.reasoning) assistantMsg.reasoning += ev.reasoning;
            if (typeof ev.elapsed_ms === "number") assistantMsg.meta.elapsedMs = ev.elapsed_ms;
            if (ev.done) {
              if (ev.message?.content) assistantMsg.content = ev.message.content;
              if (ev.message?.reasoning) assistantMsg.reasoning = ev.message.reasoning;
              assistantMsg.meta = {
                streaming: false,
                tokensPerSecond: ev.tokens_per_second ?? null,
                completionTokens: ev.usage?.completion_tokens ?? null,
                generationMs: ev.generation_ms ?? ev.duration_ms ?? (Date.now() - started),
                durationMs: ev.duration_ms ?? (Date.now() - started),
              };
            }
          };
          while (true) {
            const { value, done } = await reader.read();
            if (done) break;
            sseBuf = L.parseSSEBuffer(sseBuf + decoder.decode(value, { stream: true }), handleEvent);
            if (!terminalError) scheduleRender();
          }
          if (sseBuf.trim()) L.parseSSEBuffer(`${sseBuf}\n\n`, handleEvent);
          if (terminalError) throw new Error(terminalError);
          if (assistantMsg.meta.streaming) {
            assistantMsg.meta = {
              streaming: false,
              tokensPerSecond: null,
              completionTokens: null,
              durationMs: Math.max(1, Date.now() - started),
            };
          }
        } else {
          const data = await res.json();
          assistantMsg.content = data?.message?.content || "";
          assistantMsg.reasoning = data?.message?.reasoning || "";
          assistantMsg.meta = {
            streaming: false,
            tokensPerSecond: data?.tokens_per_second ?? null,
            completionTokens: data?.usage?.completion_tokens ?? null,
            generationMs: data?.generation_ms ?? data?.duration_ms ?? (Date.now() - started),
            durationMs: data?.duration_ms ?? (Date.now() - started),
          };
        }
      } catch (e) {
        if (e?.name === "AbortError") return;
        if (!assistantMsg.content && !assistantMsg.reasoning) {
          messages.pop();
          messages.pop();
          input.value = text;
          grow();
        } else {
          assistantMsg.meta = {
            streaming: false,
            tokensPerSecond: null,
            completionTokens: null,
            durationMs: Math.max(1, Date.now() - started),
          };
        }
        errorBox.textContent = `Chat failed: ${e.message}`;
        errorBox.hidden = false;
      } finally {
        stopTimer();
        sending = false;
        abortCtrl = null;
        renderHistory();
      }
    }

    input.addEventListener("input", () => { grow(); updateControls(); });
    input.addEventListener("keydown", (ev) => {
      if (ev.key !== "Enter" || ev.shiftKey || ev.isComposing || ev.keyCode === 229) return;
      ev.preventDefault();
      void sendTurn();
    });

    const meta = h("div", { className: "llm-chat-meta" },
      h("span", {}, providerName),
      h("span", { className: "llm-meta-sep", "aria-hidden": "true" }, "·"),
      h("span", { className: "mono", dataset: { full: model.id } }, model.id),
      h("span", { className: "llm-meta-sep", "aria-hidden": "true" }, "·"),
      h("span", {}, "Test chat is not saved; closing discards the conversation"));

    const shell = h("div", { className: "llm-chat-shell chat-main" }, meta, history, composer);
    const dlg = openDialog({
      title: `Chat with ${displayName}`,
      width: 820,
      className: "llm-chat-dialog",
      body: shell,
      footer: [downloadBtn, closeBtn],
      beforeClose: async () => {
        if (!messages.length && !sending && !input.value.trim()) return true;
        return confirmAction("Close this chat? Everything in this conversation will be lost.", "Close chat");
      },
      onClose: () => {
        stopTimer();
        if (abortCtrl) abortCtrl.abort();
      },
    });
    renderHistory();
    requestAnimationFrame(() => input.focus());
  }

  function updateProviderHealth(name, models, discoveryError) {
    const enabledCount = (models || []).filter((m) => m.enabled).length;
    const status = discoveryError
      ? { ok: false, label: `Cannot discover models: ${discoveryError}` }
      : { ok: true, label: `Connected, ${models.length} discovered, ${enabledCount} enabled` };
    health.set(name, status);
    const dot = dots.get(name);
    if (dot) paintDot(dot, name);
  }

  async function discoverSelected(preserveDraft = false) {
    const name = state.selected;
    if (!name) return;
    const seq = ++state.seq;
    const prevDraft = preserveDraft && hasEdits() ? { ...state.draft } : null;
    state.loading = true;
    updateHeaderActions();
    if (!preserveDraft) {
      state.provider = state.providers.find((p) => p.name === name) || null;
      state.models = [];
      state.discoveryError = "";
      renderBody();
    }
    try {
      const res = await api("GET", `${API}/${enc(name)}/models`);
      if (seq !== state.seq || name !== state.selected || !pageIsActive()) return;
      state.provider = res.provider || state.provider;
      state.models = Array.isArray(res.models) ? res.models : [];
      state.discoveryError = res.discovery_error || "";
      state.saved = L.selectionFromModels(state.models);
      state.draft = prevDraft || { ...state.saved };
      updateProviderHealth(name, state.models, state.discoveryError);
      if (preserveDraft && !state.discoveryError) setSaveState("Discovered");
    } catch (e) {
      if (seq !== state.seq || name !== state.selected || !pageIsActive()) return;
      state.discoveryError = e.message;
      health.set(name, { ok: false, label: `Cannot discover models: ${e.message}` });
      const dot = dots.get(name);
      if (dot) paintDot(dot, name);
    } finally {
      if (seq === state.seq && name === state.selected) {
        state.loading = false;
        renderHeader();
        renderBody();
      }
    }
  }

  async function saveSelection() {
    const name = state.selected;
    if (!name || state.saving) return;
    const seq = state.seq;
    const submitted = { ...state.draft };
    state.saving = true;
    updateHeaderActions();
    try {
      const res = await api("PUT", `${API}/${enc(name)}/models`, { models: submitted });
      if (name !== state.selected) return;
      state.saved = submitted;
      state.models = state.models.map((m) => ({
        ...m,
        enabled: Object.prototype.hasOwnProperty.call(submitted, L.routeKeyFor(m)),
      }));
      if (res.provider) {
        state.provider = res.provider;
        const idx = state.providers.findIndex((p) => p.name === name);
        if (idx >= 0) state.providers[idx] = res.provider;
      }
      updateProviderHealth(name, state.models, state.discoveryError);
      if (typeof loadGatewayModels === "function") void loadGatewayModels();
      if (seq === state.seq && pageIsActive()) setSaveState();
    } catch (e) {
      if (seq === state.seq && name === state.selected && pageIsActive()) {
        setStatus(`Not saved: ${e.message}`, "error");
      }
    } finally {
      state.saving = false;
      if (name === state.selected && pageIsActive()) updateHeaderActions();
    }
  }

  async function probeAllProviders(providers) {
    const run = ++state.healthSeq;
    await Promise.all(providers.map(async (p) => {
      if (p.name === state.selected) return;
      try {
        const res = await api("GET", `${API}/${enc(p.name)}/models`);
        if (run !== state.healthSeq) return;
        updateProviderHealth(p.name, Array.isArray(res.models) ? res.models : [], res.discovery_error || "");
      } catch (e) {
        if (run !== state.healthSeq) return;
        health.set(p.name, { ok: false, label: `Cannot discover models: ${e.message}` });
        const dot = dots.get(p.name);
        if (dot) paintDot(dot, p.name);
      }
    }));
  }

  async function selectProvider(name) {
    if (name && name !== state.selected && hasEdits()) {
      const discard = await confirmAction("Discard your unsaved changes?", "Discard");
      if (!discard) {
        if (pageIsActive() && state.selected) history.replaceState(null, "", selectedHash(state.selected));
        return;
      }
    }
    state.selected = name;
    state.filter = "";
    state.freeOnly = false;
    state.saved = {};
    state.draft = {};
    renderList();
    renderHeader();
    if (name && pageIsActive()) history.replaceState(null, "", selectedHash(name));
    if (name) await discoverSelected(false);
    else renderBody();
  }

  async function load(requested) {
    const seq = ++state.seq;
    if (state.loaded && (!requested || requested === state.selected) && state.provider) {
      renderList();
      renderHeader();
      renderBody();
      if (state.selected) history.replaceState(null, "", selectedHash(state.selected));
      return;
    }
    if (state.loaded && requested && requested !== state.selected) {
      await selectProvider(state.providers.some((p) => p.name === requested) ? requested : state.providers[0]?.name || "");
      return;
    }
    try {
      const res = await api("GET", API);
      if (seq !== state.seq || !pageIsActive()) return;
      state.providers = Array.isArray(res.providers) ? res.providers : [];
      state.loaded = true;
      const target = state.providers.some((p) => p.name === requested) ? requested : state.providers[0]?.name || "";
      await selectProvider(target);
      if (pageIsActive() && state.providers.length > 1) void probeAllProviders(state.providers);
    } catch (e) {
      if (seq !== state.seq || !pageIsActive()) return;
      state.providers = [];
      state.selected = "";
      renderList();
      renderHeader();
      main.replaceChildren(errorPanel(`Cannot load LLM gateway providers: ${e.message}`, () => void load(requested)));
    }
  }

  tabs["llm-gateway"] = {
    show(rest) {
      let requested = rest.replace(/^\/+/, "").split("?")[0];
      try { requested = decodeURIComponent(requested); } catch { /* ignore invalid encoding */ }
      return load(requested);
    },
    hide() {
      state.seq++;
      state.healthSeq++;
    },
  };
})();
