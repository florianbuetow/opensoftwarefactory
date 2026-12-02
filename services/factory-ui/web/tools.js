"use strict";
// Tools: every Factory tool namespace (tool-gateway) and external MCP service (mcp-gateway), read-only.
// The sidebar is a tree: each namespace/service is a folder, its tools are the rows inside it.
// Discovery matches what the Agents page offers in its tool picker.

(() => {
  const state = { services: [], errors: [], selected: "", seq: 0, loaded: false };
  const detail = $("tools-detail"), title = $("tools-detail-title");
  const enc = encodeURIComponent;
  const hashFor = (ref) => `#tools/${ref.split("/").map(enc).join("/")}`;
  const tree = createTree($("tools-list"), { onSelect: (node) => { if (location.hash !== hashFor(node.ref)) location.hash = hashFor(node.ref); } });
  const findTool = (ref) => state.services.flatMap((s) => s.tools).find((t) => t.ref === ref);
  const findService = (name) => state.services.find((s) => s.name === name);
  const serviceErrorText = (service) => service.error ? `Cannot list tools from ${service.name}: ${service.error}` : "";

  function renderTree() {
    tree.setRoots(state.services.map((s) => {
      const errorText = serviceErrorText(s);
      return {
        id: `s:${s.name}`, ref: s.name, label: s.name,
        title: errorText || `${s.source === "factory" ? "Factory tools" : "MCP service"} ${s.name}`,
        dot: errorText ? { kind: "bad", label: errorText } : null,
        children: s.tools.map((t) => ({ id: `t:${t.ref}`, ref: t.ref, label: t.name, title: t.ref })),
      };
    }));
    const notes = [];
    if (state.loaded && !state.services.length) notes.push(emptyPanel("No tools available"));
    $("tools-empty").replaceChildren(...notes);
  }

  function renderDetail() {
    const tool = findTool(state.selected), service = findService(state.selected);
    const gatewayError = state.errors.length
      ? h("section", { className: "section" }, h("p", { className: "error-text", role: "alert" }, `Cannot list tools from ${state.errors.join(", ")}`))
      : null;
    title.textContent = tool ? tool.name : service ? service.name : "";
    if (tool) {
      detail.replaceChildren(...[
        gatewayError,
        h("section", { className: "section" }, h("h3", { className: "section-title" }, "Service"), h("p", {}, h("a", { href: hashFor(tool.service) }, tool.service))),
        h("section", { className: "section" }, h("h3", { className: "section-title" }, "Description"), h("p", {}, tool.description || "No description")),
        h("section", { className: "section" }, h("h3", { className: "section-title" }, "Input schema"),
          h("pre", { className: "code" }, JSON.stringify(tool.inputSchema || {}, null, 2))),
      ].filter(Boolean));
    } else if (service) {
      detail.replaceChildren(...[
        gatewayError,
        h("section", { className: "section" }, h("h3", { className: "section-title" }, "Source"),
          h("p", {}, service.source === "factory" ? "Factory tools" : "MCP service")),
        h("section", { className: "section" }, h("h3", { className: "section-title" }, "Tools"),
          service.error
            ? h("p", { className: "error-text", role: "alert" }, serviceErrorText(service))
            : service.tools.length ? dataTable(["Name", "Description"], service.tools.map((t) =>
              h("tr", {}, h("td", {}, h("a", { href: hashFor(t.ref) }, t.name)), h("td", { className: "wrap-cell" }, t.description || "No description"))))
              : h("p", {}, "This service offers no tools")),
      ].filter(Boolean));
    } else detail.replaceChildren(state.errors.length ? errorPanel(`Cannot list tools from ${state.errors.join(", ")}`) : emptyPanel("No tool selected"));
  }

  // select shows a tool ("service/tool") or a service ("service"); anything else shows the first service.
  async function select(ref) {
    const tool = findTool(ref);
    state.selected = tool || findService(ref) ? ref : state.services[0]?.name || "";
    renderTree();
    if (tool) { await tree.reveal([`s:${tool.service}`]); await tree.select(`t:${ref}`); }
    else await tree.select(state.selected ? `s:${state.selected}` : null);
    renderDetail();
    if (state.selected && ref !== state.selected) location.hash = hashFor(state.selected);
  }

  async function discoverOne(name, discoverFn) {
    const controller = new AbortController();
    const timeout = setTimeout(() => controller.abort(), 10000);
    try {
      return (await discoverFn(name, controller.signal)).map((t) => ({
        ref: `${name}/${t.name}`, service: name, name: t.name, description: t.description || "", inputSchema: t.inputSchema,
      })).sort((a, b) => a.name.localeCompare(b.name));
    } finally { clearTimeout(timeout); }
  }

  async function load(ref) {
    const seq = ++state.seq;
    const services = [], errors = [];
    const targets = [];

    if (typeof window.discoverFactoryToolNamespace === "function") {
      try {
        const res = await api("GET", "/api/tool-gateway/api/namespaces");
        for (const name of (res.namespaces || []).filter(Boolean)) {
          targets.push({ name, source: "factory", discover: window.discoverFactoryToolNamespace });
        }
      } catch { errors.push("the tool gateway"); }
    }

    try {
      const response = await api("GET", "/api/mcp-gateway/api/services");
      const listed = (response.services || []).map((s) => typeof s === "string" ? { name: s } : s).filter((s) => s.name);
      for (const s of listed) {
        if (s.error) services.push({ name: s.name, source: "mcp", tools: [], error: String(s.error) });
        else targets.push({ name: s.name, source: "mcp", discover: window.discoverMcpServiceTools });
      }
    } catch { errors.push("the MCP gateway"); }

    const results = await Promise.allSettled(targets.map((target) => discoverOne(target.name, target.discover)));
    results.forEach((r, i) => {
      const target = targets[i];
      if (r.status === "fulfilled") services.push({ name: target.name, source: target.source, tools: r.value, error: "" });
      else {
        const reason = r.reason?.name === "AbortError" ? "Discovery timed out" : (r.reason?.message || String(r.reason || "unreachable"));
        services.push({ name: target.name, source: target.source, tools: [], error: reason });
      }
    });

    if (seq !== state.seq || activeTab !== "tools") return;
    state.services = services.sort((a, b) => a.name.localeCompare(b.name));
    state.errors = errors;
    state.loaded = true;
    await select(ref);
  }

  tabs.tools = {
    show(rest) {
      let ref = rest.replace(/^\/+/, "").split(/[?]/)[0];
      try { ref = ref.split("/").map(decodeURIComponent).join("/"); } catch { /* an unknown ref shows the first service */ }
      return state.loaded ? select(ref) : load(ref);
    },
    hide() { state.seq++; state.loaded = false; },
  };
})();
