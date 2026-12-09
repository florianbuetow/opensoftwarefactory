import assert from "node:assert/strict";
import fs from "node:fs";
import test from "node:test";
import vm from "node:vm";

const read = (name) => fs.readFileSync(new URL(`web/${name}`, import.meta.url), "utf8");
const source = read("llm-gateway.js")
  .replace(/\}\)\(\);\s*$/, "globalThis.__test = { state, load, selectProvider, discoverSelected, saveSelection, hasEdits, openModelChat }; })();");

function setup() {
  const elements = new Map();
  const makeEl = (tag = "div", props = {}, ...children) => {
    const cls = new Set(String(props.className || "").split(/\s+/).filter(Boolean));
    const node = {
      tag,
      props,
      id: props.id || "",
      type: props.type || "",
      value: props.value ?? "",
      checked: !!props.checked,
      disabled: !!props.disabled,
      className: props.className || "",
      classList: {
        add: (...names) => { names.forEach((n) => cls.add(n)); node.className = [...cls].join(" "); },
      },
      style: {},
      scrollHeight: 24,
      scrollTop: 0,
      clientHeight: 200,
      title: props.title || "",
      placeholder: props.placeholder || "",
      children: children.flat().filter((c) => c !== null && c !== undefined && c !== false),
      events: {},
      textContent: "",
      dataset: props.dataset || {},
      focus() {},
      click() { this.events.click?.(); this.props.onclick?.(); },
      remove() {},
      append(...items) { this.children.push(...items.flat().filter((c) => c !== null && c !== undefined && c !== false)); },
      replaceChildren(...items) { this.children = items.flat().filter((c) => c !== null && c !== undefined && c !== false); },
      addEventListener(type, fn) { this.events[type] = fn; },
      querySelector(sel) {
        if (sel.startsWith(".")) {
          const target = sel.slice(1);
          const find = (n) => {
            if (!n || typeof n !== "object") return null;
            if (String(n.className || "").split(/\s+/).includes(target)) return n;
            for (const c of n.children || []) { const hit = find(c); if (hit) return hit; }
            return null;
          };
          return find(this);
        }
        return null;
      },
    };
    if (props.id) elements.set(props.id, node);
    return node;
  };

  const notices = [];
  const copied = [];
  const downloads = [];
  let openedDialog = null;
  let openedMenu = null;
  const context = {
    $: (id) => { if (!elements.has(id)) elements.set(id, makeEl("div", { id })); return elements.get(id); },
    h: makeEl,
    dataTable: (headings, rows, opts) => makeEl("table", { headings, opts }, ...rows),
    iconButton: (iconName, label, onclick, extra = {}) => makeEl("button", { iconName, title: label, "aria-label": label, onclick, ...extra }),
    icon: (name) => makeEl("span", { name }),
    statusChip: (kind, word, title) => makeEl("span", { className: `chip chip-${kind}`, title }, word),
    emptyPanel: (title) => makeEl("div", { className: "empty-panel" }, title),
    errorPanel: (title, retry) => makeEl("div", { className: "empty-panel" }, title, retry),
    copyButton: (text, what) => makeEl("button", { className: "copy-button", title: `Copy ${what}`, onclick: () => copied.push(typeof text === "function" ? text() : text) }, "Copy"),
    renderMarkdown: (text) => makeEl("div", { className: "markdown-body", rendered: true }, text),
    openMenu: (_ev, items) => { openedMenu = items; },
    openDialog: (opts) => {
      let closed = false;
      const box = makeEl("div", { className: opts.className || "" }, opts.body, ...(opts.footer || []));
      const dlg = {
        box,
        get closed() { return closed; },
        close() { if (closed) return; closed = true; opts.onClose?.(); },
        async attemptClose() { if (closed) return; if (!opts.beforeClose || (await opts.beforeClose())) dlg.close(); },
      };
      openedDialog = { ...opts, dlg };
      return dlg;
    },
    requestAnimationFrame: (fn) => fn(),
    confirmAction: async () => true,
    setSaveState: (msg = "Saved") => notices.push({ kind: "ok", msg }),
    setStatus: (msg, kind = "") => notices.push({ kind, msg }),
    loadGatewayModels: async () => { context.__reloadedAgents++; },
    __reloadedAgents: 0,
    document: { body: { append(node) { context.__lastAppended = node; if (node?.tag === "a" && node?.props?.download) downloads.push({ filename: node.props.download, href: node.props.href }); } } },
    Blob: class { constructor(parts, opts) { this.parts = parts; this.type = opts?.type; } },
    URL: {
      createObjectURL: (blob) => { context.__lastBlob = blob; return "blob:test-chat"; },
      revokeObjectURL: () => {},
    },
    AbortController: globalThis.AbortController,
    TextDecoder: globalThis.TextDecoder,
    TextEncoder: globalThis.TextEncoder,
    setInterval: globalThis.setInterval,
    clearInterval: globalThis.clearInterval,
    setTimeout: globalThis.setTimeout,
    activeTab: "llm-gateway",
    tabs: {},
    history: { replaceState(_s, _t, path) { context.location.hash = path; } },
    location: { hash: "#llm-gateway" },
    encodeURIComponent,
    decodeURIComponent,
    Map,
    Array,
    Object,
    String,
    Number,
    Set,
  };
  vm.runInNewContext(source, context);
  return {
    context, elements, notices, copied, downloads,
    getMenu: () => openedMenu,
    getDialog: () => openedDialog,
  };
}

const textOf = (node) => (typeof node === "string" ? node : (node?.children || []).map(textOf).join(" "));
const findAll = (node, pred) => {
  if (!node || typeof node !== "object") return [];
  return [...(pred(node) ? [node] : []), ...(node.children || []).flatMap((c) => findAll(c, pred))];
};

test("LLM Gateway is placed in Connectors navigation and serves its section", () => {
  const app = read("app.js");
  assert.match(app, /name: "Connectors"[^\n]*pages: \[[^\]]*"llm-gateway"/);
  assert.match(read("index.html"), /id="tab-llm-gateway"/);
  assert.match(read("index.html"), /<script src="llm-gateway\.js"><\/script>/);
});

test("model table shows metadata in order and checkmarks update enabled models on Save", async () => {
  const { context, elements, notices } = setup();
  let savedPayload = null;
  context.api = async (method, path, body) => {
    if (method === "GET" && path === "/api/llm/api/providers") {
      return {
        providers: [
          { name: "openrouter", base_url: "https://openrouter.ai/api/v1", auth_type: "bearer", streaming: true, enabled_count: 1 },
          { name: "lm-studio", base_url: "http://host.lima.internal:1234/v1", auth_type: "none", streaming: true, enabled_count: 1 },
        ],
      };
    }
    if (method === "GET" && path === "/api/llm/api/providers/openrouter/models") {
      return {
        provider: { name: "openrouter", base_url: "https://openrouter.ai/api/v1", auth_type: "bearer", streaming: true },
        discovery_error: "",
        models: [
          { id: "nvidia/nemotron-3-ultra:free", name: "Nemotron 3 Ultra", family: "nvidia", version: "3", parameters: "253B", context_window: 131072, max_output_tokens: 16384, capabilities: ["tools", "reasoning"], pricing: "Free", free: true, enabled: true, available: true },
          { id: "openrouter/free", name: "Free Models Router", family: "openrouter", context_window: 200000, pricing: "Free", free: true, enabled: false, available: true },
        ],
      };
    }
    if (method === "GET" && path === "/api/llm/api/providers/lm-studio/models") {
      return { provider: { name: "lm-studio", base_url: "http://host.lima.internal:1234/v1", auth_type: "none", streaming: true }, models: [] };
    }
    if (method === "PUT" && path === "/api/llm/api/providers/openrouter/models") {
      savedPayload = body;
      return { provider: { name: "openrouter", base_url: "https://openrouter.ai/api/v1", auth_type: "bearer", streaming: true, enabled_count: 2 } };
    }
    throw new Error(`unexpected ${method} ${path}`);
  };

  await context.tabs["llm-gateway"].show("");
  const main = elements.get("llm-gateway-main");
  const table = findAll(main, (n) => n.tag === "table")[0];
  const headers = findAll(table, (n) => n.tag === "th");
  assert.deepEqual(headers.map((th) => textOf(th).trim()), ["Use", "Model", "Family", "Version", "Parameters", "Quantization", "Context", "Capabilities", "Pricing", "State"]);
  assert.match(headers[6].className, /\bnum\b/);

  const tbody = findAll(table, (n) => n.tag === "tbody")[0];
  const checkboxes = findAll(tbody, (n) => n.tag === "input" && n.type === "checkbox");
  assert.equal(checkboxes.length, 2);
  assert.equal(checkboxes[0].checked, true);
  assert.equal(checkboxes[1].checked, false);

  const saveBtn = findAll(elements.get("llm-gateway-actions"), (n) => n.tag === "button" && n.children.includes("Save"))[0];
  assert.equal(saveBtn.disabled, true);

  checkboxes[1].checked = true;
  checkboxes[1].props.onchange();
  assert.equal(context.__test.hasEdits(), true);
  assert.equal(saveBtn.disabled, false);

  await saveBtn.props.onclick();
  assert.deepEqual(JSON.parse(JSON.stringify(savedPayload)), {
    models: {
      "nvidia/nemotron-3-ultra:free": "nvidia/nemotron-3-ultra:free",
      "openrouter/free": "openrouter/free",
    },
  });
  assert.equal(context.__test.hasEdits(), false);
  assert.equal(context.__reloadedAgents, 1);
  assert.equal(notices.at(-1).msg, "Saved");
});

test("re-running model discovery preserves unsaved checkmarks and switching providers asks before discarding", async () => {
  const { context, elements } = setup();
  let calls = 0;
  context.api = async (method, path) => {
    if (path === "/api/llm/api/providers") {
      return { providers: [{ name: "openrouter", base_url: "https://openrouter.ai/api/v1" }, { name: "local", base_url: "http://host.lima.internal:1234/v1" }] };
    }
    if (path === "/api/llm/api/providers/openrouter/models") {
      calls++;
      return {
        provider: { name: "openrouter", base_url: "https://openrouter.ai/api/v1", auth_type: "bearer", streaming: true },
        discovery_error: calls === 1 ? "upstream HTTP 503" : "",
        models: [
          { id: "m1", name: "Model 1", enabled: false, available: calls > 1, free: true, pricing: "Free" },
        ],
      };
    }
    return { provider: { name: "local" }, models: [] };
  };

  await context.tabs["llm-gateway"].show("/openrouter");
  assert.match(textOf(elements.get("llm-gateway-main")), /Cannot discover models: upstream HTTP 503/);

  const table = findAll(elements.get("llm-gateway-main"), (n) => n.tag === "table")[0];
  const checkbox = findAll(table, (n) => n.tag === "input" && n.type === "checkbox")[0];
  checkbox.checked = true;
  checkbox.props.onchange();

  // Re-run discovery via refresh button: draft checkmark survives.
  const refreshBtn = findAll(elements.get("llm-gateway-actions"), (n) => n.tag === "button" && n.title === "Discover models")[0];
  await refreshBtn.props.onclick();
  assert.equal(context.__test.state.draft.m1, "m1");
  assert.doesNotMatch(textOf(elements.get("llm-gateway-main")), /Cannot discover models/);

  // Leaving and returning preserves draft.
  context.tabs["llm-gateway"].hide();
  await context.tabs["llm-gateway"].show("/openrouter");
  assert.equal(context.__test.hasEdits(), true);

  // Switching provider when discard is cancelled keeps openrouter.
  let asked = "";
  context.confirmAction = async (q) => { asked = q; return false; };
  await context.tabs["llm-gateway"].show("/local");
  assert.equal(asked, "Discard your unsaved changes?");
  assert.equal(context.__test.state.selected, "openrouter");
  assert.equal(context.location.hash, "#llm-gateway/openrouter");
});

test("Search and Free only narrow visible rows without dropping hidden draft selections", async () => {
  const { context, elements } = setup();
  context.api = async (_m, path) => {
    if (path === "/api/llm/api/providers") return { providers: [{ name: "openrouter", base_url: "https://openrouter.ai/api/v1" }] };
    return {
      provider: { name: "openrouter", base_url: "https://openrouter.ai/api/v1", auth_type: "none", streaming: true },
      models: [
        { id: "free-1", name: "Free Alpha", family: "qwen", free: true, pricing: "Free", enabled: true, available: true },
        { id: "paid-1", name: "Paid Beta", family: "claude", free: false, pricing: "$3 / $15 / 1M", enabled: false, available: true },
      ],
    };
  };
  await context.tabs["llm-gateway"].show("");
  const search = elements.get("llm-model-search");
  assert.equal(search.placeholder, "Search");
  assert.equal(search.props["aria-label"], "Search models");
  search.value = "claude";
  search.props.oninput();
  const tbodyRows = () => {
    const tbl = findAll(elements.get("llm-gateway-main"), (n) => n.tag === "table")[0];
    return findAll(findAll(tbl, (n) => n.tag === "tbody")[0], (n) => n.tag === "tr");
  };
  let rows = tbodyRows();
  assert.equal(rows.length, 1);
  assert.match(textOf(rows[0]), /Paid Beta/);

  search.value = "";
  search.props.oninput();
  const freeBox = elements.get("llm-free-only");
  freeBox.checked = true;
  freeBox.props.onchange();
  rows = tbodyRows();
  assert.equal(rows.length, 1);
  assert.match(textOf(rows[0]), /Free Alpha/);
});

test("clicking column headers sorts models accurately with missing values last", async () => {
  const { context, elements } = setup();
  context.api = async (_m, path) => {
    if (path === "/api/llm/api/providers") return { providers: [{ name: "openrouter", base_url: "https://openrouter.ai/api/v1" }] };
    return {
      provider: { name: "openrouter", base_url: "https://openrouter.ai/api/v1", auth_type: "none", streaming: true },
      models: [
        { id: "m-small", name: "Gamma 7B", family: "qwen", version: "3.10", parameters: "7B", quantization: "Q8_0", context_window: 32768, capabilities: ["vision"], pricing: "$0.10 / $0.20 / 1M", free: false, enabled: false, available: true },
        { id: "m-big", name: "Alpha 253B", family: "nvidia", version: "3.2", parameters: "253B", quantization: "Q4_K_M", context_window: 262144, capabilities: ["reasoning", "tools"], pricing: "Free", free: true, enabled: true, available: true },
        { id: "m-moe", name: "Beta 8x7B", family: "mistral", version: "2", parameters: "8x7B", context_window: 65536, capabilities: ["chat"], pricing: "$0.05 / $0.10 / 1M", free: false, enabled: false, available: true },
        { id: "m-blank", name: "Zulu Missing", enabled: false, available: false },
      ],
    };
  };
  await context.tabs["llm-gateway"].show("");

  const clickHeader = (label) => {
    const tbl = findAll(elements.get("llm-gateway-main"), (n) => n.tag === "table")[0];
    const btn = findAll(tbl, (n) => n.tag === "button" && textOf(n).includes(label))[0];
    btn.props.onclick();
  };
  const orderedNames = () => {
    const tbl = findAll(elements.get("llm-gateway-main"), (n) => n.tag === "table")[0];
    const tbody = findAll(tbl, (n) => n.tag === "tbody")[0];
    return findAll(tbody, (n) => n.tag === "tr").map((tr) => textOf(findAll(tr, (n) => n.className === "llm-model-name")[0]));
  };
  const sortStateOf = (label) => {
    const tbl = findAll(elements.get("llm-gateway-main"), (n) => n.tag === "table")[0];
    const th = findAll(tbl, (n) => n.tag === "th" && textOf(n).includes(label))[0];
    return th.props["aria-sort"];
  };

  // Model defaults ascending alphabetically, toggle flips to descending.
  clickHeader("Model");
  assert.equal(sortStateOf("Model"), "ascending");
  assert.deepEqual(orderedNames(), ["Alpha 253B", "Beta 8x7B", "Gamma 7B", "Zulu Missing"]);
  clickHeader("Model");
  assert.equal(sortStateOf("Model"), "descending");
  assert.deepEqual(orderedNames(), ["Zulu Missing", "Gamma 7B", "Beta 8x7B", "Alpha 253B"]);

  // Context defaults descending (largest first), missing values remain last in both directions.
  clickHeader("Context");
  assert.equal(sortStateOf("Context"), "descending");
  assert.deepEqual(orderedNames(), ["Alpha 253B", "Beta 8x7B", "Gamma 7B", "Zulu Missing"]);
  clickHeader("Context");
  assert.equal(sortStateOf("Context"), "ascending");
  assert.deepEqual(orderedNames(), ["Gamma 7B", "Beta 8x7B", "Alpha 253B", "Zulu Missing"]);

  // Parameters compares parsed sizes (253B > 8x7B=56B > 7B), missing last.
  clickHeader("Parameters");
  assert.equal(sortStateOf("Parameters"), "descending");
  assert.deepEqual(orderedNames(), ["Alpha 253B", "Beta 8x7B", "Gamma 7B", "Zulu Missing"]);

  // Version uses numeric comparison (2 < 3.2 < 3.10), missing last.
  clickHeader("Version");
  assert.deepEqual(orderedNames(), ["Beta 8x7B", "Alpha 253B", "Gamma 7B", "Zulu Missing"]);

  // Quantization sorts naturally, missing values always last.
  clickHeader("Quantization");
  assert.deepEqual(orderedNames(), ["Alpha 253B", "Gamma 7B", "Beta 8x7B", "Zulu Missing"]);

  // Pricing puts Free first ($0), then numeric ascending ($0.05 < $0.10), missing last.
  clickHeader("Pricing");
  assert.deepEqual(orderedNames(), ["Alpha 253B", "Beta 8x7B", "Gamma 7B", "Zulu Missing"]);

  // Capabilities and State sort cleanly.
  clickHeader("Capabilities");
  assert.deepEqual(orderedNames(), ["Beta 8x7B", "Alpha 253B", "Gamma 7B", "Zulu Missing"]);
  clickHeader("State");
  assert.deepEqual(orderedNames().at(-1), "Zulu Missing");

  // Use sorts checked models first on first click and re-sorts when checkbox toggles.
  clickHeader("Use");
  assert.equal(sortStateOf("Use"), "descending");
  assert.equal(orderedNames()[0], "Alpha 253B");
});

const providerError = { message: "upstream HTTP 429: Rate limit exceeded", type: "api_error" };
for (const [label, response, expected] of [
  ["HTTP", () => Response.json({ error: providerError }, { status: 429 }), providerError.message],
  ["stream", () => new Response(`data: ${JSON.stringify({ error: providerError })}\n\n`, {
    headers: { "Content-Type": "text/event-stream" },
  }), providerError.message],
  ["stream without details", () => new Response('data: {"error":{}}\n\n', {
    headers: { "Content-Type": "text/event-stream" },
  }), "The provider stopped the reply without giving a reason."],
]) {
  test(`model chat explains failure (${label}) and restores the draft`, async () => {
    const { context, getDialog } = setup();
    const app = read("app.js");
    vm.runInNewContext(app.slice(app.indexOf("// Factory services return"), app.indexOf("// loadBlob")), context);
    context.__test.state.selected = "openrouter";
    context.__test.openModelChat({ id: "test-model" });
    context.fetch = async () => response();
    const body = getDialog().body;
    const input = body.querySelector(".chat-input");
    input.value = "hi";
    const send = findAll(body, (n) => n.tag === "button" && n.children.includes("Send"))[0];
    await send.props.onclick();
    const alert = body.querySelector(".chat-error");
    assert.equal(alert.textContent, `Chat failed: ${expected}`);
    assert.equal(alert.hidden, false);
    assert.equal(input.value, "hi");
  });
}

test("right-clicking a model opens ephemeral Markdown chat with tok/s, copy, download, and close confirmation", async () => {
  const { context, elements, copied, downloads, getMenu, getDialog } = setup();
  context.api = async (_m, path) => {
    if (path === "/api/llm/api/providers") return { providers: [{ name: "openrouter", base_url: "https://openrouter.ai/api/v1", streaming: true }] };
    return {
      provider: { name: "openrouter", base_url: "https://openrouter.ai/api/v1", auth_type: "bearer", streaming: true },
      models: [{ id: "qwen/qwen3-free", name: "Qwen 3", family: "qwen", free: true, pricing: "Free", enabled: false, available: true }],
    };
  };

  let fetchedUrl = "";
  let fetchedBody = null;
  context.fetch = async (url, init) => {
    fetchedUrl = url;
    fetchedBody = JSON.parse(init.body);
    const enc = new TextEncoder();
    const chunks = [
      enc.encode('data: {"delta":"# Hello\\n\\n**Markdown** ","reasoning":"think step","elapsed_ms":120}\n\n'),
      enc.encode('data: {"done":true,"message":{"role":"assistant","content":"# Hello\\n\\n**Markdown** reply","reasoning":"think step"},"usage":{"prompt_tokens":8,"completion_tokens":45,"total_tokens":53},"duration_ms":900,"generation_ms":750,"tokens_per_second":60.0}\n\n'),
    ];
    let i = 0;
    return {
      ok: true,
      status: 200,
      headers: { get: (k) => (k.toLowerCase() === "content-type" ? "text/event-stream" : null) },
      body: {
        getReader: () => ({
          async read() {
            if (i < chunks.length) return { value: chunks[i++], done: false };
            return { value: undefined, done: true };
          },
        }),
      },
    };
  };

  await context.tabs["llm-gateway"].show("");
  const tbody = findAll(elements.get("llm-gateway-main"), (n) => n.tag === "tbody")[0];
  const row = findAll(tbody, (n) => n.tag === "tr")[0];
  row.events.contextmenu({ preventDefault() {}, stopPropagation() {} });

  const menuItems = getMenu();
  assert.equal(menuItems[0][0], "Chat with model…");
  menuItems[0][1]();

  const opened = getDialog();
  assert.equal(opened.title, "Chat with Qwen 3");
  const downloadBtn = opened.footer[0];
  const closeBtn = opened.footer[1];
  assert.equal(downloadBtn.disabled, true);

  const textarea = findAll(opened.body, (n) => n.tag === "textarea")[0];
  const sendBtn = findAll(opened.body, (n) => n.tag === "button" && n.children.includes("Send"))[0];
  textarea.value = "Test prompt";
  textarea.events.input();
  assert.equal(sendBtn.disabled, false);

  await sendBtn.props.onclick();
  assert.equal(fetchedUrl, "/api/llm/api/providers/openrouter/chat");
  assert.deepEqual(JSON.parse(JSON.stringify(fetchedBody)), {
    model: "qwen/qwen3-free",
    messages: [{ role: "user", content: "Test prompt" }],
  });

  const dialogText = textOf(opened.body);
  assert.match(dialogText, /Test prompt/);
  assert.match(dialogText, /60\.0 tok\/s/);
  assert.match(dialogText, /45 tokens/);
  assert.match(dialogText, /think step/);
  assert.ok(findAll(opened.body, (n) => n.props?.rendered === true).length >= 1);

  // Copy button copies the assistant Markdown response.
  const copyBtn = findAll(opened.body, (n) => n.className === "copy-button")[0];
  copyBtn.props.onclick();
  assert.deepEqual(copied, ["# Hello\n\n**Markdown** reply"]);

  // Download exports the entire conversation as Markdown.
  assert.equal(downloadBtn.disabled, false);
  downloadBtn.props.onclick();
  assert.equal(downloads.length, 1);
  assert.equal(downloads[0].filename, "qwen-3-chat.md");
  const downloadedMd = context.__lastBlob.parts[0];
  assert.match(downloadedMd, /# Chat with Qwen 3/);
  assert.match(downloadedMd, /## User\n\nTest prompt/);
  assert.match(downloadedMd, /## Assistant \(60\.0 tok\/s/);

  // Closing warns and stays open if cancelled, then closes when confirmed.
  let warnQuestion = "";
  context.confirmAction = async (q) => { warnQuestion = q; return false; };
  await closeBtn.props.onclick();
  assert.match(warnQuestion, /lost/i);
  assert.equal(opened.dlg.closed, false);

  context.confirmAction = async () => true;
  await closeBtn.props.onclick();
  assert.equal(opened.dlg.closed, true);
});
