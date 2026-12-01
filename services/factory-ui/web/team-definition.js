"use strict";

// The team view keeps the files list intact and appends the selected member's pinned agent
// definition beneath it. show() is race-safe when a person selects another member while a
// definition is loading.
const TeamDefinition = (() => {
  const views = new WeakMap();
  const encodeName = (name) => String(name).split("/").map(encodeURIComponent).join("/");

  function view(filesBox) {
    let state = views.get(filesBox);
    if (state) {
      if (state.section.parentNode !== filesBox) filesBox.append(state.section);
      return state;
    }
    const body = h("div", { className: "team-agent-definition-body" });
    const section = h("section", { className: "team-agent-definition", "aria-label": "Agent definition", hidden: true },
      h("div", { className: "team-agent-definition-head" }, h("h2", {}, "Agent")), body);
    filesBox.append(section);
    state = { body, section, sequence: 0 };
    views.set(filesBox, state);
    return state;
  }

  function render(state, member, data) {
    const files = data?.files || {};
    let config = files["agent.json"] ?? {};
    if (typeof config === "string") {
      try { config = JSON.parse(config); } catch { /* the stored text is shown below */ }
    }
    const prompt = typeof files["systemprompt.md"] === "string" ? files["systemprompt.md"] : "";
    const promptView = textView(prompt, { detectJSON: false });
    const configView = textView(typeof config === "string" ? config : JSON.stringify(config, null, 2));
    state.body.replaceChildren(
      h("div", { className: "team-agent-definition-title" },
        h("strong", {}, member.ref),
        h("a", { href: `#agents/${member.ref.replace("@", "/")}` }, "View agent")),
      h("div", { className: "file-head" }, h("h3", { className: "section-title" }, "System prompt (systemprompt.md)"), promptView.toggle),
      promptView.body,
      h("div", { className: "file-head" }, h("h3", { className: "section-title" }, "Config (agent.json)"), configView.toggle),
      configView.body);
  }

  async function show(filesBox, member) {
    const state = view(filesBox);
    const sequence = ++state.sequence;
    if (!member || member.kind !== "agent" || !/^[^@\s]+@v[1-9][0-9]*$/.test(String(member.ref))) {
      state.section.hidden = true;
      state.body.replaceChildren();
      return;
    }
    state.section.hidden = false;
    state.body.replaceChildren(h("span", { role: "status" }, "Loading agent definition…"));
    const [name, version] = member.ref.split("@");
    try {
      const data = await api("GET", `/api/agents/agents/${encodeName(name)}/${encodeURIComponent(version)}`);
      if (state.sequence !== sequence) return;
      render(state, member, data);
    } catch (error) {
      if (state.sequence !== sequence) return;
      state.body.replaceChildren(errorPanel(`Cannot load ${member.ref}: ${error.message}`));
    }
  }

  return { show };
})();
