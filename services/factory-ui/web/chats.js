"use strict";
// Human > Chats page: live multi-chat view over active teams where human is a participant.
// Unread badges track JetStream durable consumer NumPending and clear when a channel is read/acked.
// Hash: #chats/<trace>/<step...>?channel=<id>

(() => {
  const POLL_MS = 3000;
  const chatList = $("chats-list"), listState = $("chats-list-state");
  const channelList = $("chats-channels"), channelsTitle = $("chats-channels-title");
  const memberList = $("chats-members"), membersTitle = $("chats-members-title");
  const main = $("chats-main"), files = $("chats-files");

  const state = {
    chats: [],
    team: "",
    info: null,
    logs: new Map(),
    controller: null,
    activeChannel: "",
    timer: null,
    generation: 0,
    views: new Map(),
  };

  function hashFor(team, channel = "") {
    if (!team) return "#chats";
    const sub = team.replace(/^teams\//, "");
    return `#chats/${sub}${channel ? `?channel=${encodeURIComponent(channel)}` : ""}`;
  }

  function parseHash(rest) {
    const [path, query = ""] = String(rest || "").split("?");
    const cleaned = path.replace(/^\/+|\/+$/g, "");
    const team = cleaned ? `teams/${cleaned}` : "";
    const encoded = query.split("&").find((p) => p.startsWith("channel="))?.slice(8) || "";
    let channel = encoded;
    try { channel = decodeURIComponent(encoded); } catch { /* keep encoded */ }
    return { team: TeamsLogic.validTeam(team) ? team : "", channel };
  }

  function ensureView(id) {
    let v = state.views.get(id);
    if (!v) {
      const history = h("div", { className: "chat-history", role: "log", tabIndex: 0 });
      const composer = h("form", { className: "teamview-composer", hidden: true });
      const input = h("textarea", { rows: 2, placeholder: "Message as human…" });
      const sendBtn = h("button", { type: "submit", className: "primary" }, "Send");
      composer.append(input, sendBtn);
      composer.addEventListener("submit", async (ev) => {
        ev.preventDefault();
        const text = input.value.trim();
        if (!text || !state.team) return;
        sendBtn.disabled = true;
        try {
          await api("POST", "/api/orchestrator/teams/messages", { team: state.team, channel: id, from: "human", text });
          await api("POST", "/api/orchestrator/teams/ack", { team: state.team, member: "human", channel: id });
          input.value = "";
          refreshChats();
          await loadTeam(state.team);
        } catch (err) {
          setStatus(err.message, "error");
        } finally {
          sendBtn.disabled = false;
        }
      });
      v = { id, history, composer, pane: h("div", { className: "chat-pane", role: "tabpanel" }, history, composer), key: "", atEnd: true };
      history.addEventListener("scroll", () => {
        if (history.clientHeight) v.atEnd = history.scrollHeight - history.scrollTop - history.clientHeight < 48;
      });
      state.views.set(id, v);
    }
    return v;
  }

  function renderView(v) {
    const ch = (state.info?.channels || []).find((c) => c.id === v.id);
    const msgs = state.logs.get(v.id) || [];
    const key = JSON.stringify([msgs, ch?.can_send, state.info?.finished]);
    if (key !== v.key) {
      v.key = key;
      const nodes = msgs.map((m) => h("div", { className: `chat-message ${m.from === "human" ? "user" : "assistant"}` },
        h("div", { className: "chat-author" },
          h("span", {}, m.from || "Unknown"),
          m.from === state.info?.lead ? h("span", { className: "teamview-lead" }, "Lead") : null,
          m.sent ? timeEl(m.sent) : null,
          copyButton(m.text, "message")),
        InteractiveSession.renderMarkdown(m.text, () => { if (v.atEnd) v.history.scrollTop = v.history.scrollHeight; })));
      v.history.replaceChildren(...(nodes.length ? nodes : [emptyPanel("No messages yet")]));
      if (v.atEnd) v.history.scrollTop = v.history.scrollHeight;
    }
    v.composer.hidden = !(ch?.can_send && !state.info?.finished);
  }

  function openChannel(id) {
    const ch = (state.info?.channels || []).find((c) => c.id === id);
    if (!ch || !state.controller) return;
    state.activeChannel = id;
    const v = ensureView(id);
    renderView(v);
    state.controller.openView(`channel:${id}`, TeamsLogic.channelLabel(ch, state.info?.lead || ""), v.pane);
    renderSidebar();
    if (ch.unread > 0 && state.team) {
      api("POST", "/api/orchestrator/teams/ack", { team: state.team, member: "human", channel: id })
        .then(() => { ch.unread = 0; refreshChats(); renderSidebar(); })
        .catch(() => {});
    }
  }

  function renderSidebar() {
    fill(listState, state.chats.length ? null : emptyPanel("No active team chats"));
    chatList.replaceChildren(...state.chats.map((c) => {
      const li = h("li", { role: "option", tabIndex: 0, "aria-selected": String(c.team === state.team) },
        h("div", { className: "row-title" }, `${titleCase(c.workflow)} · ${titleCase(c.step)}`),
        c.unread ? h("span", { className: "badge badge-chats" }, String(c.unread)) : null);
      li.onclick = () => {
        if (c.team === state.team) return;
        location.hash = hashFor(c.team);
      };
      return li;
    }));
    const channels = state.info?.channels || [];
    channelsTitle.hidden = !channels.length;
    channelList.replaceChildren(...channels.map((ch) => {
      const label = TeamsLogic.channelLabel(ch, state.info?.lead || "");
      const li = h("li", { role: "option", tabIndex: 0, "aria-selected": String(ch.id === state.activeChannel) },
        h("div", { className: "row-title", title: label }, label),
        ch.unread ? h("span", { className: "badge badge-chats" }, String(ch.unread)) : null);
      li.onclick = () => {
        const want = hashFor(state.team, ch.id);
        if (location.hash === want) openChannel(ch.id); else location.hash = want;
      };
      return li;
    }));
    const members = state.info?.members || [];
    membersTitle.hidden = !members.length;
    const trace = TeamsLogic.traceOf(state.team);
    const step = TeamsLogic.stepOf(state.team);
    const liveStep = !!(state.team && state.info && !state.info.finished && trace && step);
    const stopStep = async (mode) => {
      try {
        await api("POST", `/api/orchestrator/runs/${encodeURIComponent(trace)}/steps/${encodeURIComponent(step)}/shutdown`, { mode });
        setSaveState(mode === "forced" ? "Force stop sent" : "Stop requested");
        await syncChats(state.team, state.activeChannel);
      } catch (err) {
        setStatus(`Stop failed: ${err.message}`, "error");
      }
    };
    const controls = liveStep ? [h("li", { className: "teamview-controls" },
      h("button", { type: "button", className: "secondary small", title: "Cooperative stop: finishes in-flight team turns cleanly so downstream steps run", onclick: () => stopStep("cooperative") }, "Stop"),
      h("button", { type: "button", className: "danger small", title: "Forced stop: cancels the team immediately", onclick: () => stopStep("forced") }, "Force stop"))] : [];
    memberList.replaceChildren(...members.map((m) => h("li", { role: "option", tabIndex: 0, title: m.description || m.ref || "" },
      h("div", { className: "row-title" }, m.name),
      m.name === state.info?.lead ? h("span", { className: "teamview-count" }, "Lead") : null,
      m.kind === "human" ? h("span", { className: "teamview-count" }, "Human") : null)), ...controls);
  }

  async function loadTeam(team, wantChannel = "") {
    if (!team) return;
    const gen = state.generation;
    const info = await api("GET", `/api/orchestrator/teams/channels?team=${encodeURIComponent(team)}`);
    if (state.generation !== gen) return;
    state.info = info;
    const fetched = await Promise.all((info.channels || []).map(async (ch) => {
      try {
        const res = await api("GET", `/api/orchestrator/teams/messages?team=${encodeURIComponent(team)}&channel=${encodeURIComponent(ch.id)}`);
        return [ch.id, res.messages || []];
      } catch { return [ch.id, []]; }
    }));
    if (state.generation !== gen) return;
    for (const [id, msgs] of fetched) state.logs.set(id, msgs);
    for (const v of state.views.values()) renderView(v);
    renderSidebar();
    if (wantChannel) openChannel(wantChannel);
    else if (!state.activeChannel && info.channels?.length) {
      const preferred = info.channels.find((c) => c.id === info.entry_channel) || info.channels.find((c) => c.can_send) || info.channels[0];
      if (preferred) openChannel(preferred.id);
    }
    state.controller?.renderMeta();
  }

  function mountTeam(team, wantChannel = "") {
    state.generation++;
    state.controller?.destroy();
    state.views.clear();
    state.logs.clear();
    state.team = team;
    state.info = null;
    state.activeChannel = "";
    state.controller = InteractiveSession.mount(main, {
      session: team, traceId: TeamsLogic.traceOf(team), step: TeamsLogic.stepOf(team), filesContainer: files,
      closed: true, workspaceOnly: true,
      emptyTitle: () => "Select a channel",
      chip: () => (!state.info ? statusChip("idle", "…") : state.info.finished ? statusChip("done") : statusChip("running")),
      onActivate: (id) => {
        if (id.startsWith("channel:")) {
          const cid = id.slice(8);
          state.activeChannel = cid;
          const want = hashFor(state.team, cid);
          if (location.hash !== want) history.replaceState(null, "", want);
        }
      },
    });
    loadTeam(team, wantChannel).catch((err) => setStatus(err.message, "error"));
  }

  async function syncChats(wantTeam = "", wantChannel = "") {
    await refreshChats();
    state.chats = chatsState.chats || [];
    const target = wantTeam || state.team || state.chats[0]?.team || "";
    if (!target) {
      state.team = "";
      state.info = null;
      state.controller?.destroy();
      state.controller = null;
      renderSidebar();
      return;
    }
    if (target !== state.team) mountTeam(target, wantChannel);
    else {
      await loadTeam(target, wantChannel);
    }
  }

  tabs.chats = {
    show(rest) {
      const parsed = parseHash(rest);
      syncChats(parsed.team, parsed.channel);
      if (!state.timer) state.timer = setInterval(() => { if (!document.hidden && activeTab === "chats") syncChats(); }, POLL_MS);
    },
    hide() {
      clearInterval(state.timer);
      state.timer = null;
    },
  };
})();
