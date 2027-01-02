"use strict";
// WorkflowGraph draws a workflow as its graph of step tiles and arrows. It attaches no editing:
// the Workflows editor adds moving, connecting and menus through the hooks of drawGraph, and the
// Runs page and Overview draw the same graph read-only, each tile showing its step's state.
// It uses WorkflowLogic (workflows.js) for the tile outlines and arrow routes, when it draws.
const WorkflowGraph = (() => {
  const SVG_NS = "http://www.w3.org/2000/svg";
  const TILE_W = 220, TILE_H = 64;
  const BAND_W = 12; // the side bands of a workflow node
  const TOP = 40, ROW_H = TILE_H + 72, COL_W = TILE_W + 48, GRAPH_MARGIN = 32;
  const BASE_KINDS = ["agent", "function", "gate", "interactive", "route", "workflow", "team", "merge", "batch"];
  const TYPE_ICON = { agent: "agent", function: "fn", gate: "gate", interactive: "chat", route: "workflow", workflow: "workflow" };
  // A team's tile icon: three members joined by channels.
  const TEAM_ICON = '<circle cx="8" cy="4" r="2"/><circle cx="3.5" cy="12" r="2"/><circle cx="12.5" cy="12" r="2"/><path d="M7 5.8L4.6 10.2M9 5.8l2.4 4.4M5.5 12h5"/>';
  // A merge's tile icon: two lines that join into one. A batch's: three results stacked in a tray.
  const MERGE_ICON = '<path d="M3 2.5l5 5.5v5.5M13 2.5L8 8"/>';
  const BATCH_ICON = '<path d="M2 9.5V12a1 1 0 0 0 1 1h10a1 1 0 0 0 1-1V9.5"/><path d="M5 10h6M5 6.5h6M5 3h6"/>';
  // A dev pod's tile icon: a box. A command's: a shell prompt. A stop step's: the box crossed out.
  const DEVPOD_ICON = '<path d="M8 2l5 2.8v6.4L8 14l-5-2.8V4.8z"/><path d="M3 4.8l5 2.8 5-2.8M8 7.6V14"/>';
  const COMMAND_ICON = '<path d="M3 4.5L6.5 8 3 11.5M8.5 12H13"/>';
  const DEVPOD_STOP_ICON = '<rect x="3" y="3" width="10" height="10" rx="1.5"/><path d="M6 6l4 4M10 6l-4 4"/>';
  const KIND_ICON = { team: TEAM_ICON, merge: MERGE_ICON, batch: BATCH_ICON, devpod: DEVPOD_ICON, command: COMMAND_ICON, "devpod-stop": DEVPOD_STOP_ICON };
  // The outline of a tile comes from WorkflowLogic.tileOutline. Icon and text move in by this
  // much where a band or a slanted edge takes the room.
  const TILE_PAD = { workflow: BAND_W, gate: 6, interactive: 8, merge: 12, devpod: 10, command: 8, "devpod-stop": 12 };
  const TRAY_LINE_Y = 8; // a batch's second line, under its top edge
  // A tile's state, by the words of the state chips.
  const STATE_WORD = { running: "Running", done: "Completed", failed: "Failed", waiting: "Waiting", blocked: "Blocked", idle: "Idle" }; // the words of the Steps list, so a tile and its row never disagree

  const L = () => WorkflowLogic;
  const kinds = () => [...BASE_KINDS, ...L().POD_KINDS];
  const kind = (s) => (kinds().includes(s.service) ? s.service : "custom");
  const inPort = (s) => ({ x: s.position.x + TILE_W / 2, y: s.position.y });
  const outPort = (s, w) => ({ x: s.position.x + TILE_W / 2, y: s.position.y + (w?.teamBoxes?.get(s.id)?.h ?? TILE_H) });
  const stepIn = (w, id) => w.steps.find((s) => s.id === id);

  // autoLayout gives steps without a position a row per dependency depth; siblings sit side by side.
  function autoLayout(w) {
    const depth = {};
    const depthOf = (s, seen = new Set()) => {
      if (depth[s.id] !== undefined) return depth[s.id];
      if (seen.has(s.id)) return 0;
      seen.add(s.id);
      const deps = (s.depends_on || []).map((d) => w.steps.find((x) => x.id === d)).filter(Boolean);
      return (depth[s.id] = deps.length ? 1 + Math.max(...deps.map((d) => depthOf(d, seen))) : 0);
    };
    for (const s of w.steps) if (!s.position) s.position = freeSlot(w, depthOf(s));
  }

  const LAYOUT_MODES = [
    { id: "original", label: "Original" },
    { id: "adaptive", label: "Adaptive" },
    { id: "horizontal", label: "Horizontal" },
    { id: "rows", label: "Rows" },
    { id: "run-rows", label: "Run rows" },
    { id: "layered", label: "Layered" },
    { id: "compact", label: "Compact" },
    { id: "spacious", label: "Spacious" },
  ];
  const layoutPref = name => `factory.layout.${name}`;
  const hasTeams = w => w.steps.some(s => s.service === "team");
  function savedLayout(name) {
    let saved;
    try { saved = localStorage.getItem(layoutPref(name)); } catch { /* storage unavailable */ }
    return LAYOUT_MODES.find(m => m.id === saved) || LAYOUT_MODES.find(m => m.id === "adaptive");
  }
  function saveLayout(name, mode) {
    try { localStorage.setItem(layoutPref(name), mode.id); } catch { /* storage unavailable */ }
  }

  const expandedTeams = new Set();
  const teamsShown = w => expandedTeams.has(w.name) && hasTeams(w);

  // Runs shares the editor's presets but never patches stored node positions.
  function layoutControls(choose, refresh, extras, fitGraph) {
    let index, workflow;
    const prefix = extras ? "wf-layout-" : "";
    const id = part => prefix ? prefix + part : undefined;
    const menu = ev => openMenu(ev, [
      ...LAYOUT_MODES.map((m, i) => [
        `${index === i ? "✓ " : ""}${m.label}`, () => choose(i), "",
        m.id === "original" ? "Restores the saved or manual node arrangement"
          : m.id === "run-rows" ? "Places four steps across and one at each turn"
          : `Applies ${m.label} layout`,
      ]),
      "-",
      ...(extras ? extras() : [["Fit graph to view", fitGraph, "", "Resets pan and zoom to fit the graph"]]),
    ]);
    const teams = h("button", { id: id("teams"), type: "button", className: "icon-button canvas-teams",
      "aria-label": "Expand teams", onclick: () => {
        if (teamsShown(workflow)) expandedTeams.delete(workflow.name);
        else expandedTeams.add(workflow.name);
        closeTeam();
        refresh();
      } }, icon("team"));
    const button = h("button", { id: id("toggle"), type: "button", className: "icon-button canvas-layout-toggle",
      onclick: () => choose((index + 1) % LAYOUT_MODES.length) }, icon("diagram"));
    button.addEventListener("contextmenu", menu);
    const dropdown = h("button", { id: id("menu"), type: "button", className: "canvas-layout-menu",
      "aria-label": "Layout tools and options", title: "Layout presets and fit view", onclick: menu }, icon("down", 13));
    const bar = h("div", { id: id("bar"), className: "canvas-layout-bar" }, teams, button, dropdown);
    function update(i, w) {
      workflow = w;
      teams.hidden = !hasTeams(w);
      teams.title = teamsShown(w) ? "Collapse teams" : "Expand teams";
      teams.setAttribute("aria-pressed", String(teamsShown(w)));
      index = i;
      const mode = LAYOUT_MODES[i], next = LAYOUT_MODES[(i + 1) % LAYOUT_MODES.length];
      button.title = `Layout: ${mode.label} — switches to ${next.label}`;
      button.setAttribute("aria-label", `Layout: ${mode.label}`);
      button.setAttribute("data-layout", mode.id);
    }
    return { bar, update };
  }

  // layoutGraph computes a Sugiyama-style crossing-minimized layered layout for w.steps.
  function layoutGraph(w, mode = "layered", { width, height } = {}) {
    const steps = w?.steps || [];
    if (!steps.length) return {};
    const byId = new Map(steps.map((s) => [s.id, s]));
    const depth = new Map();
    const depthOf = (s, seen = new Set()) => {
      if (depth.has(s.id)) return depth.get(s.id);
      if (seen.has(s.id)) return 0;
      seen.add(s.id);
      const deps = (s.depends_on || []).map((d) => byId.get(d)).filter(Boolean);
      const d = deps.length ? 1 + Math.max(...deps.map((p) => depthOf(p, seen))) : 0;
      depth.set(s.id, d);
      return d;
    };
    let maxRow = 0;
    for (const s of steps) maxRow = Math.max(maxRow, depthOf(s));
    const groupOf = new Map();
    for (const [gi, g] of (w.groups || []).entries()) for (const id of g.nodes || []) if (!groupOf.has(id)) groupOf.set(id, gi);
    const backEdgeNodes = new Set();
    for (const s of steps) if (s.on_reject && byId.has(s.on_reject)) { backEdgeNodes.add(s.id); backEdgeNodes.add(s.on_reject); }
    const layers = Array.from({ length: maxRow + 1 }, () => []);
    const order = new Map();
    steps.forEach((s, i) => { order.set(s.id, i); layers[depth.get(s.id)].push(s.id); });
    const parents = new Map(), children = new Map();
    const link = (u, v) => {
      if (!children.has(u)) children.set(u, []);
      if (!parents.has(v)) parents.set(v, []);
      children.get(u).push(v);
      parents.get(v).push(u);
    };
    let dummyN = 0;
    for (const s of steps) {
      const toRow = depth.get(s.id);
      for (const depId of s.depends_on || []) {
        if (!byId.has(depId)) continue;
        let prev = depId;
        const fromRow = depth.get(depId);
        for (let r = fromRow + 1; r < toRow; r++) {
          const dId = `\0dummy:${dummyN++}`;
          layers[r].push(dId);
          link(prev, dId);
          prev = dId;
        }
        link(prev, s.id);
      }
    }
    const layerPositions = (row) => new Map(layers[row].map((id, i) => [id, i]));
    const bary = (id, neighbors, idxMap, fallback) => {
      const ns = (neighbors.get(id) || []).map((n) => idxMap.get(n)).filter((v) => v !== undefined);
      return ns.length ? ns.reduce((a, b) => a + b, 0) / ns.length : fallback;
    };
    const sortLayer = (row, refRow, neighbors) => {
      const idxMap = layerPositions(refRow);
      const curIdx = layerPositions(row);
      const score = new Map(layers[row].map((id) => [id, bary(id, neighbors, idxMap, curIdx.get(id))]));
      layers[row].sort((a, b) => (score.get(a) - score.get(b))
        || ((groupOf.get(a) ?? 1e9) - (groupOf.get(b) ?? 1e9))
        || ((backEdgeNodes.has(a) ? 1 : 0) - (backEdgeNodes.has(b) ? 1 : 0))
        || ((order.get(a) ?? 1e9) - (order.get(b) ?? 1e9)));
    };
    for (let sweep = 0; sweep < 4; sweep++) {
      for (let r = 1; r <= maxRow; r++) sortLayer(r, r - 1, parents);
      for (let r = maxRow - 1; r >= 0; r--) sortLayer(r, r + 1, children);
    }
    const ranks = layers.map(ids => ids.filter(id => byId.has(id)));
    function layered(horizontal, dx = COL_W, dy = ROW_H) {
      const lines = ranks.map(ids => ids.map(id => w.teamBoxes?.get(id) || { w: TILE_W, h: TILE_H }));
      const span = line => line.reduce((n, size) => n + (horizontal ? size.h : size.w), 0)
        + (line.length - 1) * (horizontal ? dy - TILE_H : dx - TILE_W);
      const widest = Math.max(...lines.map(span));
      const positions = {};
      let origin = 0;
      ranks.forEach((ids, rank) => {
        const line = lines[rank];
        let offset = (widest - span(line)) / 2;
        ids.forEach((id, i) => {
          const size = line[i];
          positions[id] = {
            x: Math.round((horizontal ? origin : offset) + (size.w - TILE_W) / 2),
            y: TOP + Math.round(horizontal ? offset : origin),
          };
          offset += horizontal ? size.h + dy - TILE_H : size.w + dx - TILE_W;
        });
        origin += Math.max(...line.map(size => horizontal ? size.w + dx - TILE_W : size.h + dy - TILE_H));
      });
      return positions;
    }
    const compact = () => layered(false, Math.round(COL_W * 0.88), Math.round(ROW_H * 0.82));
    if (mode === "horizontal") return layered(true);
    if (mode === "compact") return compact();
    if (mode === "spacious") return layered(false, Math.round(COL_W * 1.2), Math.round(ROW_H * 1.15));
    if (w.teamBoxes && ["rows", "run-rows", "adaptive"].includes(mode)) {
      // Break at a team so its width never stretches unrelated rows. Compare the
      // resulting arrangements using the real frames and routed connections.
      const ids = ranks.flat();
      const runRows = mode === "run-rows";
      const lengths = [0];
      let teamHeight = 0;
      for (const id of ids) {
        const team = w.teamBoxes.get(id);
        if (team) {
          teamHeight += team.h + ROW_H - TILE_H;
          lengths.push(0);
        } else lengths[lengths.length - 1]++;
      }
      // Pick the wrap width before routing. Only Adaptive needs multiple routed candidates.
      let columns = runRows ? 4 : 1, fit = 0;
      const longest = Math.max(...lengths);
      for (let n = 1; !runRows && n <= longest; n++) {
        const rows = lengths.reduce((sum, length) => sum + Math.ceil(length / n), 0);
        const scale = Math.min((width - 2 * GRAPH_MARGIN) / Math.max(TEAM_W, (n - 1) * COL_W + TILE_W),
          (height - 2 * GRAPH_MARGIN) / (teamHeight + rows * ROW_H - (ROW_H - TILE_H)));
        if (scale > fit) { fit = scale; columns = n; }
      }
      function wrapped(n) {
        const positions = {};
        let y = TOP, row = [], reverse = false;
        const flush = () => {
          if (!row.length) return;
          const start = (TEAM_W - TILE_W - (row.length - 1) * COL_W) / 2;
          if (reverse) row.reverse();
          row.forEach((id, i) => { positions[id] = { x: start + i * COL_W, y }; });
          row = [];
          y += ROW_H;
          reverse = !reverse;
        };
        for (const id of ids) {
          const team = w.teamBoxes.get(id);
          if (team) {
            flush();
            positions[id] = { x: (team.w - TILE_W) / 2, y };
            y += team.h + ROW_H - TILE_H;
            reverse = false;
          } else if (row.length === n && runRows) {
            const last = row.at(-1);
            flush();
            positions[id] = { x: positions[last].x, y };
            y += ROW_H * 2;
          } else {
            if (row.length === n) flush();
            row.push(id);
          }
        }
        flush();
        return positions;
      }
      const rows = wrapped(columns);
      if (mode !== "adaptive") return rows;
      let best = -Infinity, chosen;
      for (const positions of [layered(true), compact(), rows]) {
        const candidate = positionTeams(w, positions);
        const { scale } = fitView(candidate, width, { input: false, height, minScale: 0, maxScale: Infinity });
        if (scale > best) { best = scale; chosen = positions; }
      }
      return chosen;
    }
    if (mode === "run-rows") {
      // Four across, then one step below the end of the row. Leave a lane
      // for long connections before starting back in the opposite direction.
      const positions = {};
      ranks.flat().forEach((id, i) => {
        const row = Math.floor(i / 5), slot = i % 5;
        const column = Math.min(slot, 3);
        positions[id] = {
          x: (row % 2 ? 3 - column : column) * COL_W,
          y: TOP + (row * 3 + (slot === 4 ? 1 : 0)) * ROW_H,
        };
      });
      return positions;
    }
    if (mode !== "rows" && mode !== "adaptive") return layered(false);

    // Keep dependency order, reversing alternate rows so consecutive steps meet at each turn.
    // Choose the column count that gives the largest readable tiles, including the Input row.
    const ids = ranks.flat();
    let columns = 2, best = 0;
    for (let n = 2; n <= ids.length; n++) {
      const scale = Math.min((width - 2 * GRAPH_MARGIN) / ((n - 1) * COL_W + TILE_W),
        (height - 2 * GRAPH_MARGIN) / (Math.ceil(ids.length / n) * ROW_H + TILE_H));
      if (scale > best) { best = scale; columns = n; }
    }
    const rows = {};
    ids.forEach((id, i) => {
      const row = Math.floor(i / columns), col = i % columns;
      rows[id] = { x: (row % 2 ? columns - 1 - col : col) * COL_W, y: TOP + row * ROW_H };
    });
    if (mode === "rows") return rows;

    // Compare actual extents, including groups and rejection loops. Prefer intact ranks on ties.
    let chosen;
    best = -Infinity;
    for (const positions of [layered(true), compact(), rows]) {
      const candidate = { ...w, steps: steps.map(s => ({ ...s, position: positions[s.id] })) };
      const { scale } = fitView(candidate, width, { height, minScale: 0, maxScale: Infinity });
      if (scale > best) { best = scale; chosen = positions; }
    }
    return chosen;
  }

  // freeSlot returns the leftmost position in a row that no positioned step overlaps.
  function freeSlot(w, row) {
    const y = TOP + row * ROW_H;
    for (let col = 0; ; col++) {
      const x = col * COL_W;
      const busy = w.steps.some((o) => o.position &&
        o.position.x < x + TILE_W + 24 && o.position.x + TILE_W + 24 > x &&
        o.position.y < y + TILE_H + 24 && o.position.y + TILE_H + 24 > y);
      if (!busy) return { x, y };
    }
  }
  // subtitle is a tile's second line where no editor knows which agents and workflows are gone:
  // what the step runs, asks, or holds.
  function subtitle(s) {
    switch (s.service) {
      case "agent": case "interactive": return s.agent || "";
      case "function": return s.function || "";
      case "gate": return s.question || "";
      case "route": return "";
      case "merge": case "batch": return L().nodeSubtitle(s);
      case "devpod": case "command": case "devpod-stop": return L().podSubtitle(s);
      case "workflow": return s.workflow ? `${titleCase(WorkflowRef.nameOf(s.workflow))}${L().versionWord(s.workflow) ? ` ${L().versionWord(s.workflow)}` : ""}` : "";
      case "team": return s.agent || "";
      default: return `${s.service || "?"} · ${s.activity || "Process"}`;
    }
  }

  function el(name, attrs = {}, parent) {
    const e = document.createElementNS(SVG_NS, name);
    for (const [k, v] of Object.entries(attrs)) e.setAttribute(k, v);
    if (parent) parent.appendChild(e);
    return e;
  }

  const fit = (text, width, px = 6.6) => {
    const max = Math.max(4, Math.floor(width / px));
    return text.length > max ? `${text.slice(0, max - 1)}…` : text;
  };

  // edgePath draws a dependency from an output port down to an input port. It ends 14 px above
  // the port centre, so the arrowhead (about 8 px long) touches the port circle instead of hiding
  // under it. An edge that skips a row would run behind the tiles in between, so it turns aside in
  // the gap under its source, runs down the free channel beside the source column (toward its
  // target; for the same column, left of the leftmost column, else right), and turns back in the
  // gap above its target. Edges that skip more rows run a little further out, so parallel edges
  // stay apart and no line crosses a tile.
  function edgePath(a, b, left = false) {
    const sx = laneX(a, b, left);
    if (sx !== null) {
      const gap = ROW_H - TILE_H;
      return `M${a.x},${a.y} C${a.x},${a.y + gap * 0.7} ${sx},${a.y + gap * 0.2} ${sx},${a.y + gap * 0.85}`
        + ` L${sx},${b.y - gap * 0.85} C${sx},${b.y - gap * 0.2} ${b.x},${b.y - gap * 0.7} ${b.x},${b.y - 14}`;
    }
    // A target more than a column aside runs down into the gap, along it, and down into the
    // target, with rounded turns: never one long diagonal across the gap and its other arrows.
    // Arrows from different columns run along the gap a little apart, so they stay told apart.
    const ty = b.y - 14;
    if (Math.abs(b.x - a.x) > TILE_W && ty - a.y > 40) {
      const lane = ((Math.round(a.x / COL_W) % 3) + 3) % 3 - 1; // -1, 0 or 1
      const y = Math.round((a.y + ty) / 2 + lane * 8), d = b.x > a.x ? 1 : -1, r = Math.min(10, (ty - a.y) / 4);
      return `M${a.x},${a.y} L${a.x},${y - r} Q${a.x},${y} ${a.x + d * r},${y} L${b.x - d * r},${y} Q${b.x},${y} ${b.x},${y + r} L${b.x},${ty}`;
    }
    const dy = Math.max(30, Math.abs(b.y - a.y) / 2);
    return `M${a.x},${a.y} C${a.x},${a.y + dy} ${b.x},${b.y - dy} ${b.x},${ty}`;
  }

  // The fit and the renderer use the same path, including detours on reversed rows.
  function dependencyRoute(w, from, s) {
    return L().edgeRoute(box(w, from), box(w, s), w.steps.filter(o => o !== from && o !== s && o.position).map(o => box(w, o)), { w: TILE_W, h: TILE_H });
  }

  function dependencyPath(w, from, s) {
    const route = dependencyRoute(w, from, s);
    if (route.kind === "down") return edgePath(outPort(from, w), inPort(s), bowsLeft(w, from, s));
    return route.d;
  }

  // laneX is the x of the lane an arrow from port a to port b runs down, or null when it skips no row.
  function laneX(a, b, left) {
    const rows = Math.round((b.y - a.y) / ROW_H);
    if (rows < 2) return null;
    const spread = Math.min(rows - 2, 4) * 6; // stays inside the 48 px channel between columns
    return b.x > a.x + TILE_W / 2 ? a.x + TILE_W / 2 + 12 + spread
      : b.x < a.x - TILE_W / 2 ? a.x - TILE_W / 2 - 12 - spread
        : left ? Math.min(a.x, b.x) - TILE_W / 2 - 28 - spread * 2 : Math.max(a.x, b.x) + TILE_W / 2 + 12 + spread;
  }

  // bowsLeft: an arrow within the leftmost column takes the lane left of it.
  const bowsLeft = (w, from, s) => Math.min(from.position.x, s.position.x) <= Math.min(...w.steps.map((x) => x.position.x)) + 1;

  // backEdge is the route of a back edge to the step that runs again, or null for
  // a step without one.
  function backEdge(w, s) {
    const target = s.on_reject && L().supportsBackEdge(s) ? stepIn(w, s.on_reject) : null;
    if (!target?.position || !s.position || target === s) return null;
    return L().backEdgeRoute(box(w, s), box(w, target), w.steps.filter((o) => o !== s && o !== target && o.position).map((o) => box(w, o)),
      { w: TILE_W, h: TILE_H });
  }

  // inputPos places the input node one row above the first steps, centred over them.
  function inputPos(w, grid = 1) {
    const roots = w.steps.filter((s) => !(s.depends_on || []).length);
    if (!roots.length) return null;
    const minX = Math.min(...roots.map((s) => s.position.x)), maxX = Math.max(...roots.map((s) => s.position.x + TILE_W));
    return { x: Math.round((minX + maxX - TILE_W) / (2 * grid)) * grid, y: Math.round((Math.min(...roots.map((s) => s.position.y)) - ROW_H) / grid) * grid };
  }

  // stepGroupBoxes gives the frame of each step group of w (a labelled part of the graph, see
  // Definition.Groups): the box around its nodes that have a position, 16 px outside them
  // and with room for the label above the top row. A step group inside another one is drawn a
  // little tighter, so the two frames never lie on each other. index is its place in w.groups.
  const GROUP_PAD = 16, GROUP_LABEL = 22;
  function stepGroupBoxes(w) {
    const list = (w?.groups || []).map((b, index) => {
      const at = (b.nodes || []).map((id) => box(w, stepIn(w, id))).filter(Boolean);
      if (!at.length) return null;
      const minX = Math.min(...at.map((p) => p.x)), maxX = Math.max(...at.map((p) => p.x + (p.w ?? TILE_W)));
      const minY = Math.min(...at.map((p) => p.y)), maxY = Math.max(...at.map((p) => p.y + (p.h ?? TILE_H)));
      return { index, label: b.label || "", nodes: b.nodes || [], x: minX - GROUP_PAD, y: minY - GROUP_PAD - GROUP_LABEL, w: maxX - minX + 2 * GROUP_PAD, h: maxY - minY + 2 * GROUP_PAD + GROUP_LABEL };
    }).filter(Boolean);
    // A frame that holds all the nodes of another, larger one grows by 6 px per frame inside it.
    for (const a of list) {
      const inside = list.filter((b) => b !== a && b.nodes.length < a.nodes.length && b.nodes.every((id) => a.nodes.includes(id))).length;
      // Its label then sits a line above the label of the frame inside it, never on it.
      if (inside) { const d = 6 * inside, up = GROUP_LABEL * inside; a.x -= d; a.y -= d + up; a.w += 2 * d; a.h += 2 * d + up; }
    }
    // A label that would lie on the label of an earlier frame on the same line moves right past it.
    const placed = [];
    for (const b of list) {
      b.lx = b.x + 12;
      const width = () => fit(b.label, b.x + b.w - 12 - b.lx, 7).length * 7;
      for (let hit = true; hit;) {
        hit = false;
        for (const o of placed) {
          if (Math.abs(o.y - b.y) < GROUP_LABEL && b.lx < o.lx + o.lw + 12 && o.lx < b.lx + width()) { b.lx = o.lx + o.lw + 12; hit = true; }
        }
      }
      b.lw = width();
      placed.push(b);
    }
    return list;
  }

  // bounds is the box around everything the graph draws: its tiles, the input node (with input),
  // the lanes of arrows that skip rows, the back edges that run around the tiles, and the
  // frames of its step groups.
  function bounds(w, input = true, grid = 1) {
    const ip = input ? inputPos(w, grid) : null;
    const boxes = [...w.steps.map((s) => ({ w: TILE_W, h: TILE_H, ...box(w, s) })), ...(ip ? [{ ...ip, w: TILE_W, h: TILE_H }] : []), ...stepGroupBoxes(w)];
    for (const s of w.steps) for (const d of s.depends_on || []) {
      const f = stepIn(w, d);
      if (!f) continue;
      const route = dependencyRoute(w, f, s);
      if (route.points) {
        for (const p of route.points) boxes.push({ x: p.x - 8, y: p.y - 8, w: 16, h: 16 });
        continue;
      }
      const x = laneX(outPort(f, w), inPort(s), bowsLeft(w, f, s));
      if (x !== null) boxes.push({ x: x - 8, y: s.position.y, w: 16, h: TILE_H });
    }
    for (const s of w.steps) for (const p of backEdge(w, s)?.points || []) boxes.push({ x: p.x - 8, y: p.y - 8, w: 16, h: 16 });
    const minX = Math.min(...boxes.map((b) => b.x)), maxX = Math.max(...boxes.map((b) => b.x + b.w));
    const minY = Math.min(...boxes.map((b) => b.y)), maxY = Math.max(...boxes.map((b) => b.y + b.h));
    return { minX, maxX, minY, maxY };
  }

  // fitView centres the graph in a canvas of the given width, zoomed out to fit (down to
  // minScale); with a height it also fits the graph's height into it.
  function fitView(w, width, { input = true, minScale = 0.5, maxScale = 1, height = 0, grid = 1, margin = GRAPH_MARGIN } = {}) {
    margin = Math.min(margin, width / 4, height ? height / 4 : Infinity);
    const b = bounds(w, input, grid);
    const graphW = b.maxX - b.minX, graphH = b.maxY - b.minY;
    let scale = Math.min(maxScale, (width - 2 * margin) / graphW);
    if (height) scale = Math.min(scale, (height - 2 * margin) / graphH);
    scale = Math.max(minScale, scale);
    const ox = Math.max(margin, (width - graphW * scale) / 2) - b.minX * scale;
    const oy = (height ? Math.max(margin, (height - graphH * scale) / 2) : margin) - b.minY * scale;
    return { ox, oy, scale, width: graphW * scale + 2 * margin, height: graphH * scale + 2 * margin };
  }

  // Measure in graph coordinates, independent of the current pan and zoom. This includes
  // the actual routed paths, labels, groups and team frames, even outside the viewport.
  function fitDrawing(root, width, height, toolbar = 0) {
    const b = root.getBBox();
    const scale = Math.min(width / b.width, (height - toolbar) / b.height);
    return {
      scale,
      ox: (width - b.width * scale) / 2 - b.x * scale,
      oy: toolbar + (height - toolbar - b.height * scale) / 2 - b.y * scale,
    };
  }

  function arrowMarker(defs, prefix) {
    const marker = el("marker", { id: `${prefix}arrow`, viewBox: "0 0 10 10", refX: 2, refY: 5, markerWidth: 7, markerHeight: 7, orient: "auto-start-reverse" }, defs);
    el("path", { d: "M0,0 L10,5 L0,10 z", fill: "var(--edge)" }, marker);
  }

  // drawGraph draws w into svg, replacing what it held, and returns { root, defs }.
  //   view: { ox, oy, scale }, the pan and zoom (default: fitted to the svg's width)
  //   subtitle(s): the second line of a tile; missing(s): why its agent or workflow is gone, or ""
  //   selected: the ID of the selected step
  //   stateOf(id): the state of a step in a run ("running", "done", ...); its tile then shows the
  //     state as a dot and a word on its second line, and its outline in the state colour
  //   input: draw the Input node; inputEdge(s): whether an arrow runs from it to the root step s
  //   edgeTitle(s, d): the tooltip of the arrow from d to s
  //   onTile(s, parts), onEdge(g, s, d), onBackEdge(g, s), onInput(g): hooks that add behaviour
  //   onStepGroup(g, group, index, label): the same for the frame of a step group and its label
  function flowSets(w, focusId) {
    if (!focusId || !stepIn(w, focusId)) return null;
    const up = new Set([focusId]), down = new Set([focusId]);
    let changed = true;
    while (changed) {
      changed = false;
      for (const s of w.steps) {
        if (up.has(s.id)) {
          for (const d of s.depends_on || []) if (!up.has(d)) { up.add(d); changed = true; }
        }
        if (!down.has(s.id) && (s.depends_on || []).some((d) => down.has(d))) {
          down.add(s.id); changed = true;
        }
      }
    }
    const all = new Set([...up, ...down]);
    return { up, down, all };
  }

  // A shared node gets one sector per cycle. The badge leaves the port underneath interactive.
  const cycleColors = ["#187346", "#b12e3d", "#7243a5", "#9d510e", "#096970", "#99416e"];
  function drawNumber(tile, annotation, mode, width = TILE_W) {
    if (!annotation) return;
    const { depth, cycles } = annotation;
    const colored = mode === 2;
    if (depth === null && !(colored && cycles.length)) return;
    const label = depth === null ? "↻" : String(depth);
    const radius = Math.max(12, label.length * 4 + 4);
    const badge = el("g", { class: "node-number", transform: `translate(${width / 2},0)`, "aria-hidden": "true" }, tile);
    const colors = colored ? cycles.map(i => cycleColors[i % cycleColors.length]) : [];
    el("circle", { r: radius, stroke: colored ? "#101510" : "var(--text)", "stroke-width": 1.5,
      fill: colors[0] || (colored ? "#285eaa" : "var(--panel)") }, badge);
    if (colors.length > 1) colors.forEach((stroke, i) => {
      el("circle", { r: radius / 2, fill: "none", stroke, "stroke-width": radius, pathLength: colors.length,
        "stroke-dasharray": `1 ${colors.length - 1}`, "stroke-dashoffset": -i }, badge);
    });
    el("text", { "text-anchor": "middle", dy: "0.35em", fill: colored ? "white" : "var(--text)" }, badge).textContent = label;
    const info = depth === null ? "Dependency cycle" : `Distance from Input ${depth}`;
    const loops = colors.length ? `, cycles ${cycles.map(i => i + 1).join(", ")}` : "";
    tile.setAttribute("aria-label", `${tile.getAttribute("aria-label")}, ${info}${loops}`);
  }

  function drawGraph(svg, w, opts = {}) {
    const { subtitle = WorkflowGraph.subtitle, missing = () => "", selected = null, multiSelected = null, highlightFlow = false, stateOf = null, input = false, inputEdge = () => true } = opts;
    svg.replaceChildren();
    const defs = el("defs", {}, svg);
    const prefix = opts.idPrefix || "";
    arrowMarker(defs, prefix);
    const rejectMarker = el("marker", { id: `${prefix}arrow-reject`, viewBox: "0 0 10 10", refX: 2, refY: 5, markerWidth: 7, markerHeight: 7, orient: "auto-start-reverse" }, defs);
    el("path", { d: "M0,0 L10,5 L0,10 z", fill: "var(--failed)" }, rejectMarker);
    if (!w || !w.steps.length) return { root: null, defs };
    const annotations = opts.numberMode ? L().nodeAnnotations(w.steps) : null;
    const flow = highlightFlow && selected ? flowSets(w, selected) : null;
    const incoming = (from, to) => stateOf && ACTIVE_STATES.includes(stateOf(to)) && (stateOf(from) || "idle") !== "idle"
      ? { "data-incoming": to } : {};
    const edgeFlow = (fromId, toId) => !flow ? null : ((flow.up.has(fromId) && flow.up.has(toId)) || (flow.down.has(fromId) && flow.down.has(toId))) ? "lit" : "dim";
    const view = opts.view || fitView(w, svg.parentElement?.clientWidth || 600, { input });
    const root = el("g", { class: "graph", transform: `translate(${view.ox},${view.oy}) scale(${view.scale})` }, svg);

    // Step groups first, behind everything: a dashed frame around their steps with the label
    // at its top left. The largest frames are drawn first, so a frame inside another is on top.
    for (const b of stepGroupBoxes(w).sort((x, y) => y.w * y.h - x.w * x.h)) {
      const g = el("g", { class: "step-group", "data-step-group": b.index }, root);
      el("rect", { class: "step-group-frame", x: b.x, y: b.y, width: b.w, height: b.h, rx: 12 }, g);
      const shown = fit(b.label, b.x + b.w - 12 - b.lx, 7);
      const text = el("text", { class: "step-group-label", x: b.lx, y: b.y + 17 }, g);
      text.textContent = shown;
      if (shown !== b.label) el("title", {}, text).textContent = b.label;
      opts.onStepGroup?.(g, w.groups[b.index], b.index, text);
    }

    for (const s of w.steps) {
      for (const d of s.depends_on || []) {
        const from = stepIn(w, d);
        if (!from) continue;
        const fl = edgeFlow(d, s.id);
        const g = el("g", fl ? { "data-flow": fl } : {}, root);
        if (opts.edgeTitle) el("title", {}, g).textContent = opts.edgeTitle(s, d);
        const path = dependencyPath(w, from, s);
        el("path", { d: path, class: "edge-hit" }, g);
        el("path", { d: path, class: "edge", ...incoming(d, s.id), "marker-end": `url(#${prefix}arrow)` }, g);
        opts.onEdge?.(g, s, d);
      }
    }

    // Back edges for gate rejections and command failures. Dashed, in the failed colour, around the tiles.
    for (const s of w.steps) {
      const route = backEdge(w, s);
      if (!route) continue;
      const fl = !flow ? null : (flow.all.has(s.id) && flow.all.has(s.on_reject)) ? "lit" : "dim";
      const gAttrs = { class: "back-edge-group", "data-gate": s.id };
      if (fl) gAttrs["data-flow"] = fl;
      const g = el("g", gAttrs, root);
      el("title", {}, g).textContent = L().backEdgeTip(s, stepIn(w, s.on_reject), titleCase);
      el("path", { d: route.d, class: "edge-hit" }, g);
      el("path", { d: route.d, class: "back-edge", ...incoming(s.id, s.on_reject), "marker-end": `url(#${prefix}arrow-reject)` }, g);
      opts.onBackEdge?.(g, s);
    }

    const ip = input ? inputPos(w, opts.grid) : null;
    if (ip) {
      for (const s of w.steps.filter((s) => !(s.depends_on || []).length && inputEdge(s))) {
        const fl = !flow ? null : flow.up.has(s.id) ? "lit" : "dim";
        const pAttrs = { d: edgePath({ x: ip.x + TILE_W / 2, y: ip.y + TILE_H }, inPort(s)), class: "edge input-edge", "marker-end": `url(#${prefix}arrow)` };
        if (fl) pAttrs["data-flow"] = fl;
        el("path", pAttrs, root);
      }
      const g = el("g", { class: "tile input-tile", transform: `translate(${ip.x},${ip.y})`, tabindex: 0, role: "button", "aria-label": "Input" }, root);
      el("title", {}, g).textContent = "Opens Select Inputs to start runs";
      el("rect", { class: "body", width: TILE_W, height: TILE_H, rx: 8 }, g);
      const ic = el("g", { class: "type-icon", transform: "translate(12,24)", stroke: "currentColor", fill: "none", "stroke-width": 1.5, "stroke-linecap": "round", "stroke-linejoin": "round" }, g);
      ic.innerHTML = ICONS.run;
      el("text", { x: 34, y: 37, class: "name" }, g).textContent = "Input";
      el("circle", { class: "port", cx: TILE_W / 2, cy: TILE_H, r: 5 }, g);
      if (annotations) drawNumber(g, { depth: 0, cycles: [] }, opts.numberMode);
      opts.onInput?.(g);
    }

    w.steps.forEach((s, i) => {
      const team = w.teamBoxes?.get(s.id);
      const dimmed = !!flow && !flow.all.has(s.id);
      const tile = drawTile(root, defs, s, i, { metrics: opts.metrics, subtitle, missing, selected, multiSelected, dimmed, stateOf, prefix, team,
        describe: opts.describe, annotation: annotations?.get(s.id), numberMode: opts.numberMode, onTile: opts.onTile });
      if (!team) return;
      const ring = el("g", { class: "inline-team run-detail-graph", transform: `translate(${team.x},${team.y + TILE_H})`,
        role: "group", "aria-label": `${titleCase(s.id)} members`, opacity: dimmed ? .28 : 1 }, root);
      const update = drawMembers(ring, defs, s, team, prefix, (member, parts) => opts.onMember?.(s, member, parts), opts.metrics);
      const status = tile.querySelector(".state-word");
      const refresh = () => {
        const { teams, active, error } = teamActivity(w, s, opts.trace);
        update(active);
        // Team polling can arrive before the full run detail, including on a later pass.
        if (!status || !opts.trace) return;
        const state = stateOf(s.id) || "idle";
        const live = teams.length > 0 && !teamsState.activityError;
        const current = live ? "running" : state;
        tile.classList.toggle("active", ACTIVE_STATES.includes(current));
        tile.classList.toggle("state-running", current === "running");
        if (state !== "running") tile.classList.toggle(`state-${state}`, !live);
        const word = STATE_WORD[current] || current;
        status.textContent = error && current === "running" ? `${word} · Member activity unavailable` : word;
        tile.setAttribute("aria-label", `Step ${titleCase(s.id)}, ${status.textContent}`);
      };
      memberUpdates.set(ring, refresh);
      refresh();
    });
    return { root, defs };
  }

  // Update the open dialog in place so new readings do not interrupt hover or activity.
  const metricUpdates = new WeakMap();
  function refreshMetrics(root, metrics) {
    if (!metrics) return;
    for (const group of root.querySelectorAll(".agent-stats")) metricUpdates.get(group)(metrics);
  }
  function drawMetrics(g, step, member, metrics) {
    const group = el("g", { class: "agent-stats" }, g);
    const values = ["Tokens", "Runtime", "Token/s"].map((label, i) => {
      const y = 20 + i * 15;
      el("text", { x: 122, y }, group).textContent = label + ":";
      const value = el("text", { x: TILE_W - 9, y, "text-anchor": "end" }, group);
      value.textContent = "—";
      return value;
    });
    let current;
    const update = read => {
      current = read;
      const show = rows => {
        if (read !== current) return;
        values.forEach((value, i) => { value.textContent = rows?.[i] ?? "—"; });
      };
      const rows = read(step, member);
      if (member) rows.then(show); else show(rows);
    };
    metricUpdates.set(group, update);
    update(metrics);
  }

  function drawTile(root, defs, s, i, { metrics, subtitle, missing, selected, multiSelected, dimmed, stateOf, prefix, team, member, describe, annotation, numberMode, onTile }) {
    const W = team?.w ?? TILE_W, H = team?.h ?? TILE_H;
    const gone = missing(s);
    const state = stateOf ? stateOf(s.id) || "idle" : "";
    const isMulti = !!multiSelected?.has(s.id);
    const g = el("g", {
      class: `tile kind-${kind(s)}${selected === s.id ? " selected" : ""}${isMulti ? " multi-selected" : ""}${dimmed ? " flow-dim" : ""}${gone ? " missing" : ""}${state ? ` state-${state}` : ""}`,
      transform: `translate(${team?.x ?? s.position.x},${s.position.y})`,
      tabindex: 0, role: "button", ...(member ? { "data-member": s.id } : { "data-step": s.id }),
      "aria-label": `Step ${titleCase(s.id)}:${subtitle(s) ? " " + subtitle(s) : ""}${state ? `, ${STATE_WORD[state] || state}` : ""}`,
    }, root);
    const stacked = s.service === "team" && !team;
    // Every kind of step has its own outline, all inside the same box so ports and arrows stay put.
    // The keyboard's focus ring: 4 px outside the tile, apart from its selection outline.
    el("rect", { class: "focus-ring", x: -4, y: stacked ? -12 : -4, width: W + (stacked ? 16 : 8), height: H + (stacked ? 16 : 8), rx: 11, "aria-hidden": "true" }, g);
    const outline = L().tileOutline(kind(s), W, H);
    const clip = el("clipPath", { id: `${prefix}tile-clip-${i}` }, defs);
    el("path", { d: outline }, clip);
    // A team is a stack of tiles: two more outlines show behind the front one.
    if (stacked) for (const d of [8, 4]) el("rect", { class: "stack", x: d, y: -d, width: W, height: H, rx: 8 }, g);
    const body = el("path", { class: "body", d: outline }, g);
    // A workflow node has a band down each side, the flowchart sign for a process defined elsewhere:
    // it holds a whole workflow. Its icon and text move in by the band, as they do by a slanted edge.
    const pad = TILE_PAD[s.service] || 0;
    if (s.service === "workflow") {
      for (const x of [1, W - pad]) el("rect", { class: "band", x, y: 1, width: pad - 1, height: H - 2, "clip-path": `url(#${prefix}tile-clip-${i})` }, g);
      for (const x of [pad, W - pad]) el("line", { class: "band-line", x1: x, y1: 1, x2: x, y2: H - 1 }, g);
    }
    // A batch is a tray: a second line runs under its top edge.
    if (s.service === "batch") el("line", { class: "tray-line", x1: 1, y1: TRAY_LINE_Y, x2: W - 1, y2: TRAY_LINE_Y }, g);
    const ic = el("g", { class: "type-icon", transform: `translate(${12 + pad},13)`, stroke: "currentColor", fill: "none", "stroke-width": 1.5, "stroke-linecap": "round", "stroke-linejoin": "round" }, g);
    ic.innerHTML = KIND_ICON[s.service] || ICONS[TYPE_ICON[s.service] || "step"];
    const sub = subtitle(s);
    // In a run, the second line is the step's state: a dot and a word, never colour alone.
    const second = state ? STATE_WORD[state] || state : sub;
    if (!second) ic.setAttribute("transform", `translate(${12 + pad},24)`); // a one-line tile centres its name
    const stats = metrics && s.service === "agent";
    const textWidth = stats ? 126 : W;
    const shownName = fit(titleCase(s.id), textWidth - 46 - 2 * pad, 8), shownSub = second ? fit(second, textWidth - 24 - 2 * pad - (state ? 12 : 0)) : "";
    if (stats) drawMetrics(g, member || s.id, member ? s.id : null, metrics);
    const clipped = shownName !== titleCase(s.id) || shownSub !== second || (state && sub);
    const warning = gone ? `${titleCase(s.id)}: ${gone} no longer exists` : "";
    const detail = clipped && !gone ? (sub ? `${titleCase(s.id)}: ${sub}` : titleCase(s.id)) : "";
    let title;
    function updateTitle() {
      const tip = describe ? describe(s) : [detail, stepDescription(s)].filter(Boolean).join("\n");
      const text = [warning, tip].filter(Boolean).join("\n");
      if (text) {
        title ||= el("title", {}, g);
        title.textContent = text;
      }
    }
    updateTitle();
    const pending = gone ? null : loadDescription(s, !!describe)?.then(updateTitle);
    el("text", { x: 34 + pad, y: second ? 26 : 37, class: "name" }, g).textContent = shownName;
    if (state) {
      el("circle", { class: `state-dot${state === "blocked" ? " hollow" : ""}`, cx: 16 + pad, cy: 46, r: 4, "aria-hidden": "true" }, g);
      el("text", { x: 26 + pad, y: 50, class: "sub state-word" }, g).textContent = shownSub;
    } else if (sub) el("text", { x: 12 + pad, y: 50, class: "sub" }, g).textContent = shownSub;
    const inPortEl = el("circle", { class: "port", cx: W / 2, cy: 0, r: 5 }, g);
    // Nothing may depend on a route step, so it has no output port.
    const out = s.service !== "route" ? el("circle", { class: "port", cx: W / 2, cy: H, r: 6 }, g) : null;
    // Gates and commands have a second output on their right edge below the corner, clear of
    // the output port at the bottom and of the arrows that enter a tile's side at its middle.
    const rejected = L().supportsBackEdge(s) && !s.allow_failure ? el("circle", { class: "port port-reject", cx: W, cy: L().REJECT_PORT_Y, r: 5 }, g) : null;
    drawNumber(g, annotation, numberMode, W);
    onTile?.(s, { g, body, title, pending, inPort: inPortEl, out, rejected });
    return g;
  }

  // ---- The read-only viewer: one component for the Runs detail and the Workflows page ----

  // Reuse the editor's version loaders, including any requests already in flight.
  const descriptions = new Map();
  let loadAgent, loadWorkflow;
  function setDescriptionLoaders(agent, workflow) {
    loadAgent = agent;
    loadWorkflow = workflow;
  }
  function shortDescription(text) {
    const chars = Array.from((text || "").trim().replace(/\s+/g, " "));
    return chars.length > 64 ? chars.slice(0, 63).join("") + "…" : chars.join("");
  }
  function setWorkflowDescription(name, version, text) {
    descriptions.set(`workflow:${WorkflowRef.format(name, version)}`, { text: shortDescription(text) });
  }
  function descriptionKey(s, large) {
    if (s.service === "workflow" && s.workflow) return `workflow:${s.workflow}`;
    if ((s.service === "agent" || large) && s.agent) return `agent:${s.agent}`;
    return "";
  }
  function inheritedDescription(s, large = false) {
    return descriptions.get(descriptionKey(s, large))?.text || "";
  }
  function stepDescription(s, large = false) {
    return s.description?.trim() || inheritedDescription(s, large);
  }
  function loadDescription(s, large = false) {
    const key = descriptionKey(s, large);
    if (!key || s.description?.trim() || !loadAgent) return;
    if (descriptions.has(key)) return descriptions.get(key).pending;
    const entry = {};
    descriptions.set(key, entry);
    entry.pending = (async () => {
      try {
        let text;
        if (s.service === "workflow") {
          const { name, version } = WorkflowRef.parse(s.workflow);
          text = (await loadWorkflow(name, version)).description;
        } else {
          const stored = await loadAgent(s.agent);
          let config = stored?.files?.["agent.json"];
          if (typeof config === "string") config = JSON.parse(config);
          text = typeof config?.description === "string" ? config.description : "";
        }
        entry.text = shortDescription(text);
      } catch (error) {
        if (error.status !== 404) notify(`Cannot load description for ${key}: ${error.message}`, "error");
      } finally {
        delete entry.pending;
      }
    })();
    return entry.pending;
  }
  function loadDescriptions(def) {
    return Promise.all(def.steps.map((s) => loadDescription(s)));
  }
  function describeStep(s) {
    const sub = subtitle(s);
    return [`${titleCase(s.id)}${sub ? `: ${sub}` : ""}`, stepDescription(s, true)].filter(Boolean).join("\n");
  }

  // Expanded teams keep their step and ports. Only the drawing gets the larger boxes.
  const TEAM_W = 800;
  function teamSize(step) {
    const members = L().teamMembers(step);
    const { at, height } = L().teamPlacement(step, members);
    const spacing = members.length <= 4 ? 1.5 : 2;
    return { members, at, spacing, w: TEAM_W, h: TILE_H + height * spacing + 24 };
  }
  function positionTeams(w, positions) {
    const teamBoxes = new Map();
    const steps = w.steps.map(s => {
      const position = positions[s.id], team = w.teamBoxes.get(s.id);
      if (team) teamBoxes.set(s.id, { ...team, x: position.x - (team.w - TILE_W) / 2, y: position.y });
      return { ...s, position };
    });
    return { ...w, steps, teamBoxes };
  }

  function withTeams(w, mode, size) {
    // Original keeps the manual arrangement and widens occupied columns and rows.
    const teamBoxes = new Map(), columns = new Set(), rows = new Map();
    const extra = (TEAM_W - TILE_W) / 2;
    for (const s of w.steps) if (s.service === "team") {
      const team = teamSize(s);
      teamBoxes.set(s.id, team);
      columns.add(s.position.x);
      rows.set(s.position.y, Math.max(rows.get(s.position.y) || 0, team.h - TILE_H));
    }
    if (mode && mode !== "original") {
      const graph = { ...w, teamBoxes };
      return positionTeams(graph, layoutGraph(graph, mode, size));
    }
    const positions = {};
    for (const s of w.steps) {
      let { x, y } = s.position;
      for (const column of columns) x += Math.sign(s.position.x - column) * extra;
      for (const [row, height] of rows) if (s.position.y >= row + TILE_H) y += height;
      positions[s.id] = { x, y };
    }
    return positionTeams({ ...w, teamBoxes }, positions);
  }
  const box = (w, s) => w.teamBoxes?.get(s?.id) || s?.position;

  const memberUpdates = new WeakMap();
  function refreshTeam() {
    expanded?.render();
    for (const ring of document.querySelectorAll(".inline-team")) memberUpdates.get(ring)?.();
  }
  function drawMembers(ring, defs, step, team, prefix, onMember, metrics) {
    const points = new Map(team.members.map(m => {
      const p = team.at.get(m.name);
      return [m.name, { x: 12 + p.x * (TEAM_W - 24) / 100, y: 12 + team.spacing * p.y }];
    }));
    // A two-way channel is one segment with two arrowheads, including group links.
    const marker = `url(#${prefix}arrow)`;
    const links = memberGraph(step).steps;
    const channels = [], tiles = [];
    for (const target of links) for (const source of target.depends_on) {
      const both = links.find(s => s.id === source).depends_on.includes(target.id);
      if (both && source > target.id) continue;
      const a = points.get(source), b = points.get(target.id);
      const dx = b.x - a.x, dy = b.y - a.y, length = Math.hypot(dx, dy);
      if (!length) continue;
      const inset = Math.min(TILE_W / 2 / Math.abs(dx), TILE_H / 2 / Math.abs(dy)) + 11 / length;
      if (inset >= 0.5) continue;
      const line = el("line", { class: "inline-channel", x1: a.x + dx * inset, y1: a.y + dy * inset,
        x2: b.x - dx * inset, y2: b.y - dy * inset, "marker-end": marker, ...(both ? { "marker-start": marker } : {}) }, ring);
      channels.push({ line, source, target: target.id, both });
    }
    for (const [i, m] of team.members.entries()) {
      const p = points.get(m.name);
      const role = m.lead ? "Lead" : titleCase(m.kind);
      const node = { id: m.name, service: m.kind === "human" ? "interactive" : m.kind,
        agent: m.kind === "agent" ? m.ref : "", workflow: m.kind === "workflow" ? m.ref : "",
        position: { x: p.x - TILE_W / 2, y: p.y - TILE_H / 2 } };
      drawTile(ring, defs, node, i, {
        prefix: `${prefix}member-${step.id}-`, member: step.id, metrics, subtitle: () => role, missing: () => "",
        describe: describeStep, stateOf: () => "idle",
        onTile: (_, parts) => {
          const { g } = parts;
          if (!onMember) { g.setAttribute("role", "img"); g.removeAttribute("tabindex"); }
          tiles.push({ g, name: m.name, role, label: g.querySelector(".state-word") });
          onMember?.(m, parts);
        },
      });
    }
    return active => {
      for (const { g, name, role, label } of tiles) {
        const running = active.has(name);
        g.classList.toggle("active", running);
        g.classList.toggle("state-running", running);
        g.classList.toggle("state-idle", !running);
        label.textContent = running ? `${role} · Running` : role;
        g.setAttribute("aria-label", `${titleCase(name)}, ${label.textContent}`);
      }
      for (const { line, source, target, both } of channels) {
        const reverse = both && active.has(source) && !active.has(target);
        if (active.has(target) || reverse) line.setAttribute("data-incoming", reverse ? source : target);
        else line.removeAttribute("data-incoming");
        line.style.animationDirection = reverse ? "reverse" : "normal";
      }
    };
  }

  // Project configured channels onto the same directed graph used for workflow steps.
  function memberGraph(team) {
    const members = L().teamMembers(team);
    const steps = members.map(m => ({ id: m.name, depends_on: [] }));
    const byName = new Map(steps.map(s => [s.id, s]));
    const connect = (a, b) => {
      const target = byName.get(b);
      if (target && a !== b && byName.has(a) && !target.depends_on.includes(a)) target.depends_on.push(a);
    };
    const { pairs, groups = [] } = L().teamChannels(team);
    for (const pair of pairs) {
      connect(pair[0], pair[1]);
      if (!L().channelSender(pair)) connect(pair[1], pair[0]);
    }
    for (const group of groups) {
      for (const sender of group.senders || group.members) for (const member of group.members) connect(sender, member);
    }
    return { steps };
  }

  function matchingTeams(teams, def, step, trace) {
    return teams.filter(t => t.step === step && (trace
      ? t.trace_id === trace && (t.team === `teams/${trace}/${step}` || t.team.startsWith(`teams/${trace}/${step}.pass-`))
      : t.workflow === def.name && t.workflow_version === def.version));
  }

  function teamActivity(def, step, trace) {
    const teams = matchingTeams(teamsState.running, def, step.id, trace);
    const error = teamsState.activityError || teams.find(t => t.activity_error)?.activity_error
      || (teams.some(t => !Array.isArray(t.active_members)) ? "The team did not report active members" : "");
    const active = new Set(teamsState.activityError ? [] : teams.flatMap(t => t.active_members || []));
    return { teams, active, error };
  }

  // Keep the open team across the run detail's periodic replacement of its SVG.
  let expanded = null;
  function closeTeam() { expanded?.close(); }
  function expandTeam(host, def, step, { key, trace, edit, metrics } = {}) {
    closeTeam();
    const status = h("span", { className: "muted", role: "status" });
    const svg = el("svg", { class: "run-detail-graph team-activity", role: "group", "aria-label": "Team members and channels" });
    const close = h("button", { type: "button", className: "small", onclick: closeTeam }, "Collapse");
    const panel = h("section", { className: "expanded-team" },
      h("div", { className: "row" }, h("strong", {}, titleCase(step.id)), status,
        edit ? h("button", { type: "button", className: "small", onclick: () => { closeTeam(); edit(); } }, "Edit team") : null, close),
      svg);
    panel.addEventListener("keydown", ev => {
      if (ev.key === "Escape") { ev.stopPropagation(); ev.preventDefault(); closeTeam(); }
    });
    let previous;
    const render = () => {
      if (edit && (!def.steps.includes(step) || step.service !== "team")) { closeTeam(); return; }
      const { teams, active, error } = teamActivity(def, step, trace);
      status.textContent = error ? "Activity unavailable" : !teams.length ? "No active run"
        : `${active.size} active${teams.length > 1 ? ` across ${teams.length} teams` : ""}`;
      status.title = error || "";
      const key = JSON.stringify([step, [...active]]);
      if (previous === key) return;
      previous = key;
      const team = teamSize(step);
      svg.replaceChildren();
      if (!team.members.length) { status.textContent = "No members"; return; }
      svg.setAttribute("viewBox", `0 0 ${TEAM_W} ${team.h - TILE_H}`);
      const defs = el("defs", {}, svg);
      arrowMarker(defs, "members-");
      const now = performance.now();
      motionStart ??= now;
      svg.style.setProperty("--run-phase", `${motionStart - now}ms`);
      const update = drawMembers(svg, defs, step, team, "members-", null, metrics);
      update(active);
    };
    const timer = trace ? null : setInterval(refreshTeams, 3000);
    expanded = { panel, key, render, setMetrics(read) { metrics = read; refreshMetrics(panel, read); }, close() {
      if (timer) clearInterval(timer);
      panel.remove();
      expanded = null;
    } };
    host.append(panel);
    render();
    close.focus({ preventScroll: true });
    if (!trace) refreshTeams();
  }

  // viewer draws def read-only in a box that pans (a drag) and zooms (the wheel, around the
  // pointer). It is fitted at first; with a viewKey the panned or zoomed view is kept across
  // redraws. It returns the box, or null for a definition without steps.
  //   width, height: the box (height is the most a fitted graph takes; large fills it)
  //   stateOf(id): the steps' states in a run; the steps the run is at now (running, or
  //     waiting for a person) are marked "active" and drawn in red
  //   selected, onTile(id): the selected step, and what a click or Enter on a tile does
  //   onEnlarge(): a click on the empty graph, and an Enlarge button at its top right
  //   describe(s): each tile's tooltip; graph: further options of drawGraph (subtitle, missing)
  const views = new Map(); // viewKey -> { ox, oy, scale }
  let panning = false; // a pan in progress: the pages do not redraw the graph under the pointer
  let motionStart;
  const ACTIVE_STATES = ["running", "waiting"];
  const VIEW_MIN_SCALE = 0.15, VIEW_MAX_SCALE = 2.5;
  function viewer(def, opts = {}) {
    if (!def?.steps?.length) return null;
    const { viewKey = "", large = false, stateOf = null, selected = null, onTile = () => {}, onEnlarge = null, onOpen = null, describe = null } = opts;
    let w = { ...def, steps: def.steps.map((s) => ({ ...s, position: s.position ? { ...s.position } : undefined })) };
    autoLayout(w);
    const width = opts.width || 600, maxHeight = opts.height || 360;
    const trace = opts.graph?.trace;
    const mode = trace && (w.steps.length > 1 || hasTeams(w)) ? savedLayout(w.name) : null;
    const toolbar = mode ? 48 : 0;
    const size = { width, height: maxHeight - toolbar };
    if ((mode || large) && teamsShown(w)) w = withTeams(w, mode?.id || opts.graph?.layout, size);
    else if (mode && mode.id !== "original") {
      const positions = layoutGraph(w, mode.id, size);
      for (const step of w.steps) step.position = positions[step.id];
    }
    const fitting = { input: false, minScale: mode ? 0 : large ? VIEW_MIN_SCALE : 0.35, maxScale: large ? 1 : 0.8, margin: 16 };
    let view = fitView(w, width, fitting);
    if (view.height > maxHeight - toolbar) view = fitView(w, width, { ...fitting, height: maxHeight - toolbar });
    view.oy += toolbar;
    view.height += toolbar;
    const height = large ? maxHeight : Math.min(maxHeight, Math.ceil(view.height));
    const kept = viewKey ? views.get(viewKey) : null;
    if (kept) view = { ...view, ...kept };
    const svg = document.createElementNS(SVG_NS, "svg");
    svg.setAttribute("class", `run-graph run-detail-graph${large ? " large" : ""}`);
    svg.setAttribute("role", "group");
    svg.setAttribute("aria-label", opts.label || "Workflow graph");
    // Run details redraw every three seconds. Keep the same phase across replacement SVGs.
    if (stateOf) {
      const now = performance.now();
      motionStart ??= now;
      svg.style.setProperty("--run-phase", `${motionStart - now}ms`);
    }
    svg.setAttribute("width", width);
    svg.setAttribute("height", height);
    let moved = false; // the pointer went far enough to pan: the click that ends it does nothing
    const wrap = h("div", { className: "run-graph-wrap pannable" }, svg,
      onEnlarge ? iconButton("expand", "Enlarge graph", () => onEnlarge(), { className: "icon-button graph-enlarge" }) : null);
    if (mode) {
      const refresh = () => {
        views.delete(`${trace}|small`);
        views.delete(`${trace}|large`);
        opts.graph.onLayout();
      };
      const controls = layoutControls(index => {
        saveLayout(w.name, LAYOUT_MODES[index]);
        refresh();
      }, refresh, null, () => {
        Object.assign(view, fitDrawing(root, svg.clientWidth, svg.clientHeight, toolbar));
        apply();
        keep();
      });
      controls.update(LAYOUT_MODES.indexOf(mode), w);
      wrap.append(controls.bar);
    }
    const tip = large && describe ? h("div", { id: "graph-tip", className: "focus-tip", role: "tooltip", hidden: true }) : null;
    let activeTile;
    if (tip) wrap.append(tip);
    const drawn = drawGraph(svg, w, {
      ...(opts.graph || {}), view, stateOf, selected, describe, idPrefix: opts.idPrefix || "view-",
      onMember: (s, member, parts) => bindTile(s, parts, true),
      onTile: bindTile,
    });
    function bindTile(s, { g, title, pending }, member = false) {
        if (tip && title) {
          // The SVG title still receives lazy descriptions. Show it ourselves in the dialog.
          title.remove();
          const show = () => {
            if (panning) return;
            activeTile?.removeAttribute("aria-describedby");
            activeTile = g;
            g.setAttribute("aria-describedby", tip.id);
            tip.textContent = title.textContent;
            tip.hidden = false;
            const r = g.getBoundingClientRect();
            tip.style.left = `${Math.max(8, Math.min(r.left, window.innerWidth - tip.offsetWidth - 8))}px`;
            tip.style.top = `${r.bottom + tip.offsetHeight + 12 > window.innerHeight ? Math.max(8, r.top - tip.offsetHeight - 4) : r.bottom + 4}px`;
          };
          const hide = () => {
            if (activeTile !== g) return;
            g.removeAttribute("aria-describedby");
            activeTile = null;
            tip.hidden = true;
          };
          g.addEventListener("pointerenter", show);
          g.addEventListener("pointerleave", hide);
          g.addEventListener("focus", show);
          g.addEventListener("blur", hide);
          g.addEventListener("pointerdown", hide);
          pending?.then(() => { if (activeTile === g) show(); });
        }
        if (!member && stateOf && ACTIVE_STATES.includes(stateOf(s.id))) g.classList.add("active");
        const select = () => {
          if (s.service === "team" && !w.teamBoxes) {
            if (!large) onTile(s.id);
            expandTeam(wrap, w, s, { key: viewKey, trace: opts.graph?.trace, metrics: opts.graph?.metrics });
          } else onTile(s.id);
        };
        g.addEventListener("click", select);
        // A double-click opens the step where it is defined (the Runs detail: on the Workflows page).
        if (onOpen) g.addEventListener("dblclick", (ev) => { ev.stopPropagation(); onOpen(s.id); });
        g.addEventListener("keydown", (ev) => { if (ev.key === "Enter" || ev.key === " ") { ev.preventDefault(); select(); } });
    }
    const root = drawn.root;
    const apply = () => root?.setAttribute("transform", `translate(${view.ox},${view.oy}) scale(${view.scale})`);
    const keep = () => { if (viewKey) views.set(viewKey, { ox: view.ox, oy: view.oy, scale: view.scale }); };
    let drag = null;
    svg.addEventListener("pointerdown", (ev) => {
      if (ev.button !== 0) return;
      drag = { x: ev.clientX, y: ev.clientY, ox: view.ox, oy: view.oy, pointer: ev.pointerId };
      moved = false;
    });
    svg.addEventListener("pointermove", (ev) => {
      if (!drag) return;
      const dx = ev.clientX - drag.x, dy = ev.clientY - drag.y;
      if (!moved && Math.hypot(dx, dy) < 4) return; // a click is not a pan
      if (!moved) { moved = true; panning = true; svg.classList.add("panning"); svg.setPointerCapture?.(drag.pointer); }
      view.ox = drag.ox + dx;
      view.oy = drag.oy + dy;
      apply();
    });
    const endDrag = () => {
      if (!drag) return;
      drag = null;
      if (moved) { keep(); svg.classList.remove("panning"); panning = false; }
    };
    svg.addEventListener("pointerup", endDrag);
    svg.addEventListener("pointercancel", endDrag);
    // Before any tile hears it: the click that ends a pan does nothing, and a click on the
    // empty graph enlarges it.
    svg.addEventListener("click", (ev) => {
      if (moved) { moved = false; ev.stopPropagation(); return; }
      if (onEnlarge && !ev.target.closest?.(".tile")) onEnlarge();
    }, true);
    svg.addEventListener("wheel", (ev) => {
      ev.preventDefault();
      const r = svg.getBoundingClientRect();
      const cx = ev.clientX - r.left, cy = ev.clientY - r.top;
      const next = Math.min(Math.max(VIEW_MAX_SCALE, view.scale), Math.max(Math.min(VIEW_MIN_SCALE, view.scale), view.scale * Math.exp(-ev.deltaY * 0.0015)));
      const k = next / view.scale;
      view.ox = cx - (cx - view.ox) * k;
      view.oy = cy - (cy - view.oy) * k;
      view.scale = next;
      apply();
      keep();
    }, { passive: false });
    if (expanded && expanded.key === viewKey) {
      expanded.setMetrics(opts.graph?.metrics);
      wrap.append(expanded.panel);
      expanded.panel.classList.add("restored");
    }
    return wrap;
  }

  // openLarge opens a graph nearly full screen in a dialog, to pan and zoom and to read what
  // each step is (its tooltip names it and gives its agent's description). onTile(id, close)
  // answers a click or Enter on a tile. It returns { key, redraw(def, stateOf), close }; a
  // page that shows live states calls redraw, which draws again only when something changed.
  let largeView = null;
  function openLarge({ title, def, stateOf = null, onTile = () => {}, viewKey = "", label = "", graph = {}, onOpen = null, openLabel = "", openTip = "" }) {
    if (largeView || !def?.steps?.length) return largeView;
    const holder = h("div", { className: "run-graph-large" });
    const dlg = openDialog({
      title, body: holder, width: 4000,
      // onOpen adds a button beside Close that leaves for where the graph is defined.
      footer: [onOpen ? h("button", { type: "button", title: openTip, onclick: () => onOpen() }, openLabel) : null, h("button", { type: "button", onclick: () => dlg.close() }, "Close")],
      onClose: () => { closeTeam(); largeView = null; },
    });
    dlg.box.classList.add("graph-dialog");
    dlg.box.parentElement.classList.add("graph-backdrop");
    let shown = "";
    const redraw = (d, states = null, metrics = graph.metrics) => {
      graph.metrics = metrics;
      const key = JSON.stringify([d.steps.map((s) => [s.id, states?.(s.id), describeStep(s)]), d.groups, holder.clientWidth, holder.clientHeight]);
      if (key === shown || panning) {
        refreshMetrics(holder, metrics);
        if (expanded?.key === `${viewKey}|large`) expanded.setMetrics(metrics);
        return;
      }
      shown = key;
      holder.replaceChildren(viewer(d, {
        viewKey: viewKey ? `${viewKey}|large` : "", large: true, stateOf: states, describe: describeStep, label, graph, idPrefix: "large-",
        onTile: (id) => onTile(id, () => dlg.close()),
        width: Math.max(320, holder.clientWidth), height: Math.max(240, holder.clientHeight),
      }));
    };
    largeView = { key: viewKey, redraw, refit: () => { shown = ""; }, close: () => dlg.close() };
    requestAnimationFrame(() => redraw(def, stateOf)); // once the dialog has its size
    return largeView;
  }

  return {
    LAYOUT_MODES, layoutControls, layoutPref, savedLayout, saveLayout, hasTeams, teamsShown, withTeams,
    expandTeam, closeTeam, memberGraph, matchingTeams, refreshTeam,
    viewer, openLarge, describeStep, loadDescriptions, inheritedDescription, setDescriptionLoaders, setWorkflowDescription, dragging: () => panning, large: () => largeView,
    SVG_NS, TILE_W, TILE_H, BAND_W, TOP, ROW_H, COL_W, GRAPH_MARGIN, KIND_ICON, TYPE_ICON, STATE_WORD,
    el, kind, subtitle, autoLayout, layoutGraph, freeSlot, inPort, outPort, fit, edgePath, laneX, bowsLeft, dependencyPath, backEdge, inputPos, stepGroupBoxes, bounds, fitView, fitDrawing, drawGraph,
  };
})();
