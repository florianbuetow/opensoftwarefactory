"use strict";
// Workflows page: a tree of groups and their workflows, the canvas with the selected workflow's
// graph, and the inspector for the selected step (or the workflow when no step is selected).
// Names are paths, as on Agents and Policies: "api/API-plan" is the workflow API-plan in the
// group api. Edits stay on the page until Save stores them as the next version of the workflow;
// stored versions never change. Hash: #workflows/<workflow>/<step>, the workflow encoded as one
// part (api%2FAPI-plan), followed by ?version=<n> when the version shown is not the newest and by
// path=<root>,<nested> when the workflow was opened through workflow nodes. Workflow references
// pin a version (see workflowref.js).

// ---- Logic without the DOM (covered by teams_editor_test.mjs) ----

const WorkflowLogic = (() => {
  const RESERVED_MEMBER = "workflow"; // the orchestrator's own end of the lead's task channel
  const HUMAN_MEMBER = "human"; // reserved team member name for human participation
  const ONE_WAY = "one-way"; // third entry of a channel: only its first member sends

  // memberName: the last path segment of an agent or workflow name without its version
  // (demo/lead@v1 -> lead, api/API-plan@v1 -> API-plan), as the orchestrator names members.
  const memberName = (ref) => String(ref || "").split("@")[0].split("/").filter(Boolean).pop() || "";

  // teamMembers lists a team step's members: the lead first, then the agents, the workflows, and human.
  function teamMembers(s) {
    const members = [];
    if (s.agent) members.push({ name: memberName(s.agent), kind: "agent", ref: s.agent, lead: true });
    for (const ref of s.agents || []) members.push({ name: memberName(ref), kind: "agent", ref, lead: false });
    // A workflow member is named by its workflow without its groups and the pinned version.
    for (const ref of s.workflows || []) members.push({ name: memberName(ref), kind: "workflow", ref, lead: false });
    if (s.human) members.push({ name: HUMAN_MEMBER, kind: "human", ref: HUMAN_MEMBER, lead: false });
    return members;
  }

  // channelId: the two member names in alphabetical order joined by "--".
  const channelId = (a, b) => [String(a), String(b)].sort().join("--");

  // defaultChannels: the lead has a channel to every other member.
  function defaultChannels(s) {
    const [lead, ...others] = teamMembers(s);
    return lead && lead.lead ? others.map((m) => [lead.name, m.name]) : [];
  }

  const isGroupChannelSpec = (c) => Boolean(c && typeof c === "object" && !Array.isArray(c) && Array.isArray(c.members));

  // teamChannels: the channels a team runs with, each once: the stored ones, or the default.
  function teamChannels(s) {
    const raw = Array.isArray(s.channels) ? s.channels : [];
    const storedPairs = raw.filter((c) => Array.isArray(c) && (c.length === 2 || c.length === 3));
    const groups = raw.filter(isGroupChannelSpec).map((c) => ({
      id: String(c.id || ""),
      members: c.members.map(String),
      ...(Array.isArray(c.senders) ? { senders: c.senders.map(String) } : {}),
    }));
    if (!storedPairs.length && !groups.length) return { pairs: defaultChannels(s), isDefault: true };
    const seen = new Set();
    const pairs = [];
    for (const c of storedPairs) {
      const id = channelId(c[0], c[1]);
      if (seen.has(id)) continue;
      seen.add(id);
      pairs.push(c[2] === ONE_WAY ? [c[0], c[1], ONE_WAY] : [c[0], c[1]]);
    }
    return { pairs, isDefault: false, ...(groups.length ? { groups } : {}) };
  }

  // toggleChannel adds the channel between two members, or removes it when it exists. The first
  // edit turns the default into stored channels. Returns the list to store; undefined is the default.
  function channelProblem(s, a, b) {
    const workflows = new Set((s.workflows || []).map(WorkflowRef.nameOf));
    return workflows.has(a) && workflows.has(b) ? "Two workflows cannot share a communication channel; connect each to an agent" : "";
  }

  function toggleChannel(s, a, b) {
    if (!a || !b || a === b) return s.channels;
    const { pairs, groups = [] } = teamChannels(s);
    const id = channelId(a, b);
    if (!pairs.some(([x, y]) => channelId(x, y) === id) && channelProblem(s, a, b)) return s.channels;
    const nextPairs = pairs.some(([x, y]) => channelId(x, y) === id) ? pairs.filter(([x, y]) => channelId(x, y) !== id) : [...pairs, [a, b]];
    const next = [...nextPairs, ...groups];
    return next.length ? next : undefined;
  }

  // channelSender: the only member that sends on a one-way channel, or "" when both send.
  const channelSender = (c) => (Array.isArray(c) && c[2] === ONE_WAY ? String(c[0]) : "");

  // setChannelDirection makes the channel between two members one-way from sender, or two-way when
  // sender is "". The first edit turns the default into stored channels. Returns the list to store.
  function setChannelDirection(s, a, b, sender) {
    const id = channelId(a, b);
    const { pairs, groups = [] } = teamChannels(s);
    const nextPairs = pairs.map((c) => (channelId(c[0], c[1]) !== id ? c : sender ? [sender, sender === c[0] ? c[1] : c[0], ONE_WAY] : [c[0], c[1]]));
    return [...nextPairs, ...groups];
  }

  // pruneChannels drops stored channels that name someone who is no longer a member.
  function pruneChannels(s) {
    if (!Array.isArray(s.channels)) return undefined;
    const names = new Set(teamMembers(s).map((m) => m.name));
    const next = [];
    for (const c of s.channels) {
      if (Array.isArray(c) && (c.length === 2 || c.length === 3) && c[0] !== c[1] && names.has(c[0]) && names.has(c[1])) {
        next.push(c);
      } else if (isGroupChannelSpec(c) && c.members.length >= 2 && new Set(c.members).size === c.members.length && c.members.every((m) => names.has(m))) {
        const senders = Array.isArray(c.senders) ? c.senders.filter((m) => names.has(m)) : undefined;
        next.push({ ...(c.id ? { id: c.id } : {}), members: [...c.members], ...(senders?.length ? { senders } : {}) });
      }
    }
    return next.length ? next : undefined;
  }

  // teamProblems: why the orchestrator would refuse this team, one sentence each; empty when fine.
  function teamProblems(s) {
    const problems = [];
    const members = teamMembers(s);
    if (!s.agent) problems.push("A team needs a lead agent");
    const byName = new Map();
    for (const m of members) byName.set(m.name, [...(byName.get(m.name) || []), m]);
    for (const [name, list] of byName) {
      const refs = list.map((m) => m.ref);
      if (!name) problems.push(`${refs[0] || "A member"} has no name`);
      else if (list.length > 1) problems.push(`Two members would be named ${name}: ${refs.join(" and ")}`);
      if (name === RESERVED_MEMBER) problems.push(`A member cannot be named ${RESERVED_MEMBER}: ${refs[0]}`);
      if (name === HUMAN_MEMBER && list.some((m) => m.kind !== "human")) problems.push(`A member cannot be named ${HUMAN_MEMBER}: ${list.find((m) => m.kind !== "human").ref}`);
    }
    const workflows = new Set((s.workflows || []).map(WorkflowRef.nameOf));
    const declaredIds = new Set();
    const entryMembers = new Map();
    for (const c of Array.isArray(s.channels) ? s.channels : []) {
      if (isGroupChannelSpec(c)) {
        if (c.members.length < 2) { problems.push("A group channel needs at least two members"); continue; }
        if (new Set(c.members).size !== c.members.length) { problems.push("A channel cannot list the same member twice"); continue; }
        for (const name of c.members) if (!byName.has(name)) problems.push(`A channel names ${name}, who is not a member`);
        if (c.members.every((name) => workflows.has(name))) problems.push("A channel cannot connect only workflow members");
        for (const sender of c.senders || []) if (!c.members.includes(sender)) problems.push(`Channel sender ${sender} is not a member of that channel`);
        if (c.members.length > 2 && !c.id) problems.push("A group channel with more than two members needs an id");
        const cid = c.id || (c.members.length === 2 ? channelId(c.members[0], c.members[1]) : "");
        if (cid) {
          if (declaredIds.has(cid)) problems.push(`Channel ${cid} is listed twice`);
          declaredIds.add(cid);
          entryMembers.set(cid, c.members);
        }
        continue;
      }
      if (!Array.isArray(c) || c.length < 2 || c.length > 3) { problems.push("A channel connects exactly two members"); continue; }
      if (c.length === 3 && c[2] !== ONE_WAY) problems.push(`A channel is two-way or ${ONE_WAY}, not ${c[2]}`);
      if (c[0] === c[1]) problems.push(`A channel connects two different members, not ${c[0]} with itself`);
      for (const name of new Set(c.slice(0, 2))) if (!byName.has(name)) problems.push(`A channel names ${name}, who is not a member`);
      const problem = channelProblem(s, c[0], c[1]);
      if (problem) problems.push(problem);
      const cid = channelId(c[0], c[1]);
      declaredIds.add(cid);
      entryMembers.set(cid, c.slice(0, 2));
    }
    if (!Array.isArray(s.channels) || !s.channels.length) {
      for (const pair of defaultChannels(s)) entryMembers.set(channelId(pair[0], pair[1]), pair);
    }
    if (s.lead) entryMembers.set(`${memberName(s.agent)}--${RESERVED_MEMBER}`, [memberName(s.agent), RESERVED_MEMBER]);
    if (s.entry_channel) {
      const mList = entryMembers.get(s.entry_channel);
      if (!mList) problems.push(`Entry channel ${s.entry_channel} is not a declared channel`);
      else if (s.human && !mList.includes(HUMAN_MEMBER)) problems.push(`Entry channel ${s.entry_channel} must include human`);
    }
    return problems;
  }

  // memberTip: what a click on a member tile does, given the member picked before it (if any) and
  // the team's channels. Tooltips carry the guidance; the panel shows no instructions.
  function memberTip(m, picked, pairs) {
    if (!picked) return `Picks ${m.ref} to draw a channel to the member picked next`;
    if (picked.name === m.name) return `Ends the pick of ${m.name}`;
    const id = channelId(picked.name, m.name);
    if (m.kind === "workflow" && picked.kind === "workflow" && !pairs.some(([a, b]) => channelId(a, b) === id)) return "Two workflows cannot share a communication channel; connect each to an agent";
    return `${pairs.some(([a, b]) => channelId(a, b) === id) ? "Removes the" : "Adds a"} channel between ${picked.name} and ${m.name}`;
  }

  // setLead makes an agent the lead. A member that becomes the lead swaps places with the old lead.
  function setLead(s, ref) {
    const agents = [...(s.agents || [])];
    const at = agents.indexOf(ref);
    if (at >= 0) { if (s.agent) agents[at] = s.agent; else agents.splice(at, 1); }
    return { agent: ref, agents };
  }

  // removeMember returns the agents and workflows without the member of that name; the lead stays.
  function removeMember(s, name) {
    return {
      agents: (s.agents || []).filter((ref) => memberName(ref) !== name),
      workflows: (s.workflows || []).filter((ref) => memberName(ref) !== name),
    };
  }

  // nestedRefs: the workflow references of a workflow's workflow steps and team members.
  function nestedRefs(w) {
    const refs = [];
    for (const s of w?.steps || []) {
      if (s.service === "workflow" && s.workflow) refs.push(s.workflow);
      if (s.service === "team") refs.push(...(s.workflows || []));
    }
    return refs;
  }

  // nestedNames: the workflows a workflow starts through workflow steps and team members.
  const nestedNames = (w) => nestedRefs(w).map(WorkflowRef.nameOf);

  // reachesWorkflow reports whether workflow `from` starts workflow `to`, directly or through others.
  function reachesWorkflow(workflows, from, to) {
    const seen = new Set();
    const stack = [from];
    while (stack.length) {
      const name = stack.pop();
      if (name === to) return true;
      if (seen.has(name)) continue;
      seen.add(name);
      stack.push(...nestedNames(workflows.find((w) => w.name === name)));
    }
    return false;
  }

  // nestableWorkflows: the workflows `current` may start without reaching itself.
  const nestableWorkflows = (workflows, current) => workflows.map((w) => w.name).filter((name) => !reachesWorkflow(workflows, name, current));

  // newestRef pins a workflow to its newest version: "name@vN"; the bare name while it has none.
  const newestRef = (workflows, name) => WorkflowRef.format(name, WorkflowRef.newest((workflows || []).find((w) => w.name === name)));

  // versionWord is the pinned version of a reference as text ("v2"), or "" for a bare name.
  const versionWord = (ref) => { const { version } = WorkflowRef.parse(ref); return version ? `v${version}` : ""; };

  // renameWorkflowRefs follows a renamed (or moved) workflow in every workflow step, team, and
  // channel. A reference keeps its pinned version; a channel names its member, the workflow
  // without its groups and the version, so a move into another group leaves channels alone.
  function renameWorkflowRefs(workflows, from, to) {
    const follow = (ref) => { const { name, version } = WorkflowRef.parse(ref); return name === from ? WorkflowRef.format(to, version) : ref; };
    const was = memberName(from), now = memberName(to);
    for (const w of workflows) for (const s of w.steps || []) {
      if (s.service === "workflow" && s.workflow) s.workflow = follow(s.workflow);
      if (s.service !== "team" || !(s.workflows || []).some((ref) => WorkflowRef.nameOf(ref) === from)) continue;
      s.workflows = s.workflows.map(follow);
      if (was === now) continue;
      if (Array.isArray(s.channels)) s.channels = s.channels.map((c) => {
        if (Array.isArray(c)) return c.map((name, i) => (i < 2 && name === was ? now : name));
        if (isGroupChannelSpec(c)) return { ...c, members: c.members.map((n) => (n === was ? now : n)), ...(c.senders ? { senders: c.senders.map((n) => (n === was ? now : n)) } : {}) };
        return c;
      });
      // The member's place follows its new name, as the orchestrator stores it.
      if (s.member_positions && was in s.member_positions) {
        s.member_positions = Object.fromEntries(Object.entries(s.member_positions).map(([name, at]) => [name === was ? now : name, at]));
      }
    }
  }

  // versionOptions lists a workflow's versions for a select, newest first: "v3 (newest)", "v2",
  // "v1". A pinned version that is not among them is listed as well, marked missing.
  function versionOptions(versions, pinned = 0) {
    const listed = [...new Set((Array.isArray(versions) ? versions : []).map(Number).filter((n) => n > 0))];
    const newest = listed.length ? Math.max(...listed) : 0;
    const all = pinned > 0 && !listed.includes(pinned) ? [...listed, pinned] : listed;
    return all.sort((a, b) => b - a).map((version) => ({
      version, label: `v${version}${!listed.includes(version) ? " (missing)" : version === newest ? " (newest)" : ""}`,
    }));
  }

  // storable is what Save sends: the definition without the fields the orchestrator sets.
  function storable(w) {
    const { version, versions, created, created_by, ...rest } = w || {};
    // Older definitions may contain line breaks; new writes store a single paragraph.
    if (typeof rest.description === "string") rest.description = rest.description.replace(/\s+/g, " ");
    return rest;
  }

  // Names, descriptions, and layout positions have their own in-place save paths; only graph edits need a new version.
  const fingerprint = (w) => {
    const { name, description, steps, ...rest } = storable(w);
    const stripped = Array.isArray(steps) ? steps.map(({ position, member_positions, ...s }) => s) : steps;
    return JSON.stringify({ ...rest, steps: stripped });
  };

  // headState is what the canvas head shows for the workflow on the canvas: the note beside the
  // version select, whether Save is enabled, its tooltip, and the version Save would store.
  // An older version is read-only until it is edited; Save then stores it as the next version.
  function headState({ draft = false, version = 0, newest = 0, dirty = false, steps = 0, saving = false } = {}) {
    const next = draft ? 1 : newest + 1;
    const older = !draft && version > 0 && version < newest;
    const note = draft ? "Not saved yet" : !older ? "" : dirty ? `Edited v${version}: saves as v${next}` : `Viewing v${version}`;
    const blocked = saving ? "Stores the workflow now" : !steps ? "Needs a step" : !dirty ? "No unsaved edits" : "";
    return { next, note, canSave: !blocked, saveTip: blocked || `Stores the workflow as v${next}` };
  }

  // runBlocker says why a run cannot start from the editor, or "": a run uses a stored version,
  // so a workflow with unsaved edits has to be saved first.
  function runBlocker({ draft = false, dirty = false, steps = 0, saving = false } = {}) {
    if (!steps) return "Needs a step";
    if (saving) return "Stores the workflow now";
    return draft || dirty ? "Needs the workflow saved first: a run uses a saved version" : "";
  }

  // ---- Gate rejections and command failures (on_reject) ----
  // A gate can send a rejection back to an earlier step: an agent, interactive, team or
  // workflow step it depends on, directly or through other steps. That step runs again with
  // the reason, and so do the steps between it and the gate.
  const supportsBackEdge = (s) => s.service === "gate" || s.service === "command";
  const REJECT_KINDS = ["agent", "interactive", "team", "workflow"];
  const KIND_WORD = { gate: "gate", route: "router", merge: "merge", batch: "batch", devpod: "dev pod", "devpod-stop": "stop dev pod", command: "command" };
  const stepsById = (w) => new Map((w?.steps || []).map((s) => [s.id, s]));

  // ancestors: the steps a step depends on, directly or through others, nearest first.
  function ancestors(w, id) {
    const byId = stepsById(w), seen = new Set([id]), found = [];
    let level = byId.get(id)?.depends_on || [];
    while (level.length) {
      const next = [];
      for (const dep of level) {
        if (seen.has(dep) || !byId.has(dep)) continue;
        seen.add(dep);
        found.push(dep);
        next.push(...(byId.get(dep).depends_on || []));
      }
      level = next;
    }
    return found;
  }

  // dependents: the step and every step that depends on it, directly or through others.
  function dependents(w, id) {
    const set = new Set([id]);
    for (let changed = true; changed;) {
      changed = false;
      for (const s of w?.steps || []) {
        if (!set.has(s.id) && (s.depends_on || []).some((dep) => set.has(dep))) { set.add(s.id); changed = true; }
      }
    }
    return set;
  }

  // Input is at depth zero. Visit a step only after every forward dependency has
  // a depth, so the longest path wins at joins. Rejection edges never enter the queue.
  function nodeAnnotations(steps) {
    const w = { steps };
    const result = new Map(steps.map(s => [s.id, { depth: null, cycles: [] }]));
    const children = new Map(steps.map(s => [s.id, []]));
    const pending = new Map(), queue = [];
    for (const s of steps) {
      const deps = s.depends_on || [];
      pending.set(s.id, deps.length);
      if (!deps.length) queue.push(s);
      for (const id of deps) children.get(id)?.push(s);
    }
    for (const s of queue) {
      const deps = s.depends_on || [];
      result.get(s.id).depth = 1 + deps.reduce((max, id) => Math.max(max, result.get(id).depth), 0);
      for (const child of children.get(s.id)) {
        const left = pending.get(child.id) - 1;
        pending.set(child.id, left);
        if (!left) queue.push(child);
      }
    }

    // Only the intersection of the target's descendants and the source's ancestors
    // runs again. Keep each loop's index where several loops overlap.
    let cycle = 0;
    for (const s of steps) {
      if (!supportsBackEdge(s) || !s.on_reject) continue;
      const after = dependents(w, s.on_reject);
      if (!after.has(s.id)) continue;
      for (const id of [s.id, ...ancestors(w, s.id)]) {
        if (after.has(id)) result.get(id).cycles.push(cycle);
      }
      cycle++;
    }
    // A malformed forward cycle also blocks downstream steps. Only mutually
    // reachable steps (or a self-loop) belong to the cycle itself.
    for (const s of steps) {
      const node = result.get(s.id);
      if (node.depth !== null || node.cycles.length) continue;
      const after = dependents(w, s.id);
      const peers = ancestors(w, s.id).filter(id => after.has(id));
      if (!peers.length && !s.depends_on?.includes(s.id)) continue;
      for (const id of [s.id, ...peers]) result.get(id).cycles.push(cycle);
      cycle++;
    }
    return result;
  }

  // rejectRefusal says why a step cannot send feedback back to a target, in one sentence,
  // or "" when it can. It follows what the orchestrator refuses on Save. name turns a step ID
  // into what the page shows.
  function rejectRefusal(w, gate, targetId, name = (id) => id) {
    const byId = stepsById(w), target = byId.get(targetId);
    if (gate.service === "command") {
      if (gate.allow_failure) return "Turn off Allow failure before sending command output back";
      if (target?.service !== "agent" || !gate.depends_on?.includes(targetId))
        return "A command can send failures back only to an agent it depends on directly";
      if (w.steps.some(s => s.id !== gate.id && s.depends_on?.includes(targetId)))
        return `${name(targetId)} has other dependents and cannot run again after a command failure`;
      return "";
    }
    if (!target || targetId === gate.id) return "A rejection goes back to an earlier step";
    if (!REJECT_KINDS.includes(target.service)) return `A rejection cannot go back to ${name(targetId)}, a ${KIND_WORD[target.service] || "service"} step`;
    const before = new Set(ancestors(w, gate.id));
    if (!before.has(targetId)) return `A rejection goes back to a step ${name(gate.id)} depends on, and it does not depend on ${name(targetId)}`;
    const after = dependents(w, targetId);
    // The target and the steps between it and the gate run again.
    const again = (w?.steps || []).filter((s) => s.id !== gate.id && after.has(s.id) && (s.id === targetId || before.has(s.id)));
    const pod = again.find((s) => s.service === "devpod" || s.service === "devpod-stop");
    if (pod) return `The ${KIND_WORD[pod.service]} step ${name(pod.id)} lies between ${name(targetId)} and ${name(gate.id)} and cannot run again`;
    const ids = new Set(again.map((s) => s.id));
    // A merge or batch would receive a result a second time: after a team, any that follows it;
    // otherwise one between the two steps, or one that collects a step that runs again.
    const node = (w?.steps || []).find((s) => isNode(s) && (target.service === "team" ? after.has(s.id) : ids.has(s.id) || (s.depends_on || []).some((dep) => ids.has(dep))));
    if (node) return `A rejection cannot go back across the ${node.service} step ${name(node.id)}`;
    return "";
  }

  // Commands can only return to a direct input. Gates also allow earlier ancestors.
  function rejectTargets(w, gate) {
    const candidates = gate.service === "command" ? gate.depends_on || [] : ancestors(w, gate.id);
    return candidates.filter((id) => !rejectRefusal(w, gate, id));
  }

  // backEdgeTip says what goes back along a back edge.
  function backEdgeTip(gate, target, name = (id) => id) {
    if (gate.service === "command") return `When ${name(gate.id)} exits with a nonzero code, its output goes back to ${name(gate.on_reject)} and both steps run again`;
    const what = target?.service === "team"
      ? `goes to the lead of ${name(gate.on_reject)} as a message with the reason, and the team works on`
      : `goes back to ${name(gate.on_reject)} with the reason, its previous result and the reviewed documents, and it runs again with the steps after it`;
    return `A rejection at ${name(gate.id)} ${what}; a click removes it`;
  }

  // Every side connection leaves the right edge and enters the left, even on a
  // reversed row. Rejections have their own port above the normal output.
  const REJECT_PORT_Y = 20;
  function backEdgeRoute(gate, target, others, size) {
    return sideRoute(gate, target, others, size, REJECT_PORT_Y);
  }

  function sideRoute(source, target, others, { w, h }, portY) {
    const start = { x: source.x + (source.w ?? w), y: source.y + portY };
    const end = { x: target.x - 9, y: target.y + portY }; // leave room for the arrowhead
    const tiles = [source, target, ...others];
    const near = (a, b, box) => Math.min(a.x, b.x) < box.x + (box.w ?? w) + 6 && Math.max(a.x, b.x) > box.x - 6
      && Math.min(a.y, b.y) < box.y + (box.h ?? h) + 6 && Math.max(a.y, b.y) > box.y - 6;
    const clear = points => points.every((p, i) => !i || !tiles.some(box =>
      !(i === 1 && box === source) && !(i === points.length - 1 && box === target) && near(points[i - 1], p, box)));
    let corners;
    // A dependency skipping an expanded team runs beside the team, clear of the
    // left-hand return lane used by a rejection. Leave and enter vertically.
    if (portY === h / 2 && others.some(p => p.w && p.y > source.y && p.y + p.h < target.y)) {
      const out = { x: source.x + (source.w ?? w) / 2, y: source.y + (source.h ?? h) };
      const into = { x: target.x + (target.w ?? w) / 2, y: target.y - 14 };
      const right = Math.max(...tiles.map(p => p.x + (p.w ?? w))) + 24;
      const bottom = out.y + 12, top = target.y - 24;
      const detour = [out, { x: out.x, y: bottom }, { x: right, y: bottom }, { x: right, y: top }, { x: into.x, y: top }, into];
      if (clear(detour)) corners = detour;
    }
    // On a reversed row, snake between neighbours rather than running every
    // reverse arrow along the same lane above the entire row.
    const gapX = source.x - target.x - w;
    if (!source.w && !target.w && portY === h / 2 && gapX >= 12 && gapX <= 100 && Math.abs(source.y - target.y) < h) {
      const x = source.x - gapX / 2;
      const out = { x: source.x + w / 2, y: source.y + h };
      const into = { x: target.x + w / 2, y: target.y - 14 };
      const bottom = out.y + 20, top = target.y - 24;
      const turn = [out, { x: out.x, y: bottom }, { x, y: bottom }, { x, y: top }, { x: into.x, y: top }, into];
      if (clear(turn)) corners = turn;
    }
    // A clear gap between facing ports needs just one vertical lane.
    if (!corners && end.x > start.x) {
      const x = (start.x + end.x) / 2;
      const direct = start.y === end.y ? [start, end] : [start, { x, y: start.y }, { x, y: end.y }, end];
      if (clear(direct)) corners = direct;
    }
    // Try the closest free row gap first. Compact layouts leave only 16 px between columns.
    const lanes = [...new Set(tiles.flatMap(box => [box.y - 24, box.y + (box.h ?? h) + 24]))];
    const cost = y => Math.abs(start.y - y) + Math.abs(end.y - y);
    lanes.sort((a, b) => cost(a) - cost(b));
    const via = (x1, x2, y) => [start, { x: x1, y: start.y }, { x: x1, y }, { x: x2, y }, { x: x2, y: end.y }, end];
    for (const gap of [24, 10]) {
      if (corners) break;
      for (const y of lanes) {
        const points = via(start.x + gap, target.x - gap, y);
        if (clear(points)) { corners = points; break; }
      }
    }
    const isClear = !!corners;
    if (!corners) {
      // A manually packed graph can obstruct a port. Keep both port directions
      // and go around the outside instead of turning back into an output.
      corners = via(Math.max(...tiles.map(p => p.x + (p.w ?? w))) + 24, Math.min(...tiles.map(p => p.x)) - 24,
        Math.min(...tiles.map(p => p.y)) - 24);
    }
    corners = corners.filter((p, i, all) => !i || p.x !== all[i - 1].x || p.y !== all[i - 1].y);
    // Straight lines with rounded corners.
    let d = `M${corners[0].x},${corners[0].y}`;
    for (let i = 1; i < corners.length; i++) {
      const p = corners[i], before = corners[i - 1], next = corners[i + 1];
      if (!next) { d += ` L${p.x},${p.y}`; break; }
      const r = Math.min(8, (Math.abs(p.x - before.x) + Math.abs(p.y - before.y)) / 2, (Math.abs(next.x - p.x) + Math.abs(next.y - p.y)) / 2);
      const from = { x: p.x - Math.sign(p.x - before.x) * r, y: p.y - Math.sign(p.y - before.y) * r };
      const on = { x: p.x + Math.sign(next.x - p.x) * r, y: p.y + Math.sign(next.y - p.y) * r };
      d += ` L${from.x},${from.y} Q${p.x},${p.y} ${on.x},${on.y}`;
    }
    return { points: corners, d, clear: isClear };
  }

  // The version and the path of a nested workflow travel in the hash:
  // /<workflow>/<step>?version=<n>&path=<root>,<nested>. version is given only when the version
  // shown is not the newest (0 means the newest); a part of the path is a workflow reference.
  const decode = (text) => { try { return decodeURIComponent(text); } catch { return text; } };
  // The workflow is one part, its slashes encoded (api%2FAPI-plan); given the names, a grouped
  // name typed with plain slashes (#workflows/api/API-plan/step) is found among them as well.
  function parseHash(rest, names = []) {
    const [main, query = ""] = String(rest || "").split("?");
    const parts = main.split("/").filter(Boolean).map(decode);
    let take = 1;
    if (parts.length > 1 && !names.includes(parts[0])) for (let n = Math.min(4, parts.length); n > 1; n--) if (names.includes(parts.slice(0, n).join("/"))) { take = n; break; }
    const workflow = parts.slice(0, take).join("/"), step = parts[take] || "";
    const found = /(?:^|&)path=([^&]*)/.exec(query);
    const version = /(?:^|&)version=([1-9][0-9]*)(?:&|$)/.exec(query);
    return { workflow, step, version: version ? Number(version[1]) : 0, path: found ? found[1].split(",").filter(Boolean).map(decode) : [] };
  }
  function formatHash({ workflow, step = "", version = 0, path = [] }) {
    if (!workflow) return "#workflows";
    const query = [version > 0 ? `version=${version}` : "", path.length ? "path=" + path.map(encodeURIComponent).join(",") : ""].filter(Boolean).join("&");
    return `#workflows/${encodeURIComponent(workflow)}${step ? "/" + encodeURIComponent(step) : ""}${query ? "?" + query : ""}`;
  }

  // teamLayout places n member tiles on an ellipse, the first (the lead) at the top: x in percent
  // of the width, y in px. The ellipse grows with the team, so neighbours never overlap.
  const MEMBER_H = 44;
  function teamLayout(n) {
    // A large odd team leaves the place at the bottom free, or the two tiles beside it would touch.
    const slots = n >= 8 && n % 2 ? n + 1 : n;
    const step = slots > 0 ? (2 * Math.PI) / slots : 0;
    const ry = n < 2 ? 0 : n < 8 ? 72 : Math.ceil((MEMBER_H + 8) / (1 - Math.cos(step)));
    const cy = MEMBER_H / 2 + 4 + ry;
    const points = Array.from({ length: n }, (_, i) => {
      const slot = slots !== n && i >= slots / 2 ? i + 1 : i;
      return {
        x: Math.round((50 + (n < 2 ? 0 : 36) * Math.sin(slot * step)) * 100) / 100,
        y: Math.round(cy - ry * Math.cos(slot * step)),
      };
    });
    return { height: Math.round(2 * cy), points };
  }

  function teamPlacement(s, members) {
    const layout = teamLayout(members.length);
    // A member dragged to a place of its own stays there (member_positions, by name: x in percent of
    // the width, y in px); the others keep their place on the ring.
    const placed = (m) => { const p = s.member_positions?.[m.name]; return p && Number.isFinite(p.x) && Number.isFinite(p.y) ? p : null; };
    const at = new Map(members.map((m, i) => [m.name, placed(m) || layout.points[i]]));
    const height = Math.max(layout.height, ...[...at.values()].map((p) => Math.round(p.y + MEMBER_H / 2 + 4)));
    return { at, height };
  }

  // Use bottom-to-top for downward neighbours. For a reversed row, an
  // upward edge or a skip over other rows, find a clear right-to-left route.
  function edgeRoute(a, b, others, size) {
    const { w, h } = size;
    const below = b.y - (a.y + (a.h ?? h)) >= 24;
    const adjacentRight = b.x - a.x >= w + 20 && b.x - a.x <= w + 68;
    if (below && (!adjacentRight || a.w || b.w) && !others.some(p => p.y > a.y + (a.h ?? h) && p.y + (p.h ?? h) < b.y)) return { kind: "down" };
    return sideRoute(a, b, others, size, h / 2);
  }

  // ---- Merge and batch nodes ----
  // A merge waits for a result from every source and forwards them together. A batch collects
  // results from any source and forwards them together once it holds its size. Both only route.
  const NODE_KINDS = ["merge", "batch"];
  const isNode = (s) => NODE_KINDS.includes(s?.service);
  // The parameters accepted by each node kind.
  const NODE_PARAMS = { merge: ["capacity", "input_timeout"], batch: ["size", "input_timeout"] };
  const PARAM_NAME = { capacity: "Capacity", size: "Size", input_timeout: "Input timeout" };
  const KEPT_FIELDS = ["id", "description", "service", "depends_on", "position"]; // what every kind of step has

  // nodeSubtitle is the second line of a merge or batch tile.
  const nodeSubtitle = (s) => (s.service === "merge" ? "Waits for all" : Number(s.size) > 0 ? `Collects ${s.size}` : "Collects");

  // ---- Dev pod steps ----
  // A devpod step starts the run's dev pod (a sandbox with a clone of a repository on a work
  // branch), a command step runs one command in it without a model, and a devpod-stop step
  // deletes it.
  const POD_KINDS = ["devpod", "command", "devpod-stop"];
  const isPodKind = (s) => POD_KINDS.includes(s?.service);
  const DEFAULT_WORK_BRANCH = "agent/{trace_id}"; // {trace_id} stands for the full trace ID
  const RULE_TOOLS = ["write_file", "edit_file", "run_command"];
  // What each kind has beyond the fields of every step, and the fields only these kinds have.
  const POD_FIELDS = {
    devpod: ["repository", "source_branch", "source_commit", "work_branch", "read_only", "checkouts", "stop_on_exit", "name", "protected", "rules", "timeout_seconds", "timeout_mode", "timeout", "max_attempts"],
    command: ["command", "timeout", "allow_failure", "run_input", "pod_alias", "checkout"],
    "devpod-stop": ["pod_alias"],
  };
  const WORKSPACE_FIELDS = ["pods", "member_pods", "pod_alias", "checkout"];
  const POD_ONLY = ["repository", "source_branch", "source_commit", "work_branch", "read_only", "checkouts", "stop_on_exit", "name", "protected", "rules", "timeout_seconds", "timeout_mode", "command", "allow_failure", "run_input", ...WORKSPACE_FIELDS];
  const POD_CONSUMERS = ["agent", "interactive", "team", "workflow", "route"];

  // podSubtitle is the second line of a dev pod, command or stop tile.
  function podSubtitle(s) {
    if (s.service === "devpod") {
      if (!s.repository) return "No repository";
      const commit = String(s.source_commit || "").trim();
      return `${s.repository} · ${s.work_branch || DEFAULT_WORK_BRANCH}${commit ? ` @ ${commit.slice(0, 7)}` : ""}`;
    }
    if (s.service === "command") return String(s.command || "").trim() || "No command";
    return "Deletes the dev pod";
  }

  // linesOf reads a field with one entry per line: trimmed, without the empty lines.
  const linesOf = (typed) => String(typed ?? "").split("\n").map((line) => line.trim()).filter(Boolean);

  // ruleWith returns a rule with one field changed, as it is stored: tool and message always,
  // path and matches only when they hold something.
  function ruleWith(rule, key, value) {
    const next = { ...rule, [key]: String(value ?? "").trim() };
    const out = { tool: RULE_TOOLS.includes(next.tool) ? next.tool : RULE_TOOLS[0] };
    for (const part of ["path", "matches"]) if (next[part]) out[part] = next[part];
    out.message = next.message || "";
    return out;
  }

  // dropForeignFields removes the fields that do not belong to the step's kind: a merge or
  // batch keeps only its parameters, a dev pod, command or stop step only its own fields, and
  // any other kind loses the fields only those kinds have.
  function dropForeignFields(s) {
    const own = isNode(s) ? NODE_PARAMS[s.service] : isPodKind(s) ? POD_FIELDS[s.service] : null;
    for (const key of Object.keys(s)) {
      if (KEPT_FIELDS.includes(key)) continue;
      if (own ? !own.includes(key) : key in PARAM_NAME || POD_ONLY.includes(key) && !(POD_CONSUMERS.includes(s.service) && (key === "pods" || s.service === "team" && key === "member_pods"))) delete s[key];
    }
    return s;
  }

  const safeAlias = (value) => /^[A-Za-z0-9][A-Za-z0-9._-]*$/.test(String(value || ""));

  // podCandidates lists the upstream dev pod aliases a step can select, and marks aliases
  // stopped on every path before it. The dev pod's step ID is its stable local alias.
  function podCandidates(w, s) {
    const before = new Set(ancestors(w, s.id));
    const pods = (w?.steps || []).filter((step) => step.service === "devpod" && before.has(step.id));
    const stopped = new Set((w?.steps || []).filter((step) => step.service === "devpod-stop" && before.has(step.id)).map((step) => step.pod_alias).filter(Boolean));
    return pods.map((pod) => ({ alias: pod.id, pod, stopped: stopped.has(pod.id) }));
  }

  function workspaceProblems(w, s) {
    const problems = [];
    const candidates = podCandidates(w, s), byAlias = new Map(candidates.map((entry) => [entry.alias, entry]));
    const checkList = (list, label) => {
      if (!Array.isArray(list)) { problems.push(`${label} must be a list of dev pod aliases`); return; }
      const seen = new Set();
      for (const alias of list) {
        if (typeof alias !== "string" || !safeAlias(alias)) problems.push(`${label} contains an invalid dev pod alias`);
        else if (seen.has(alias)) problems.push(`${label} lists ${alias} twice`);
        else if (!byAlias.has(alias)) problems.push(`${label} names ${alias}, which is not an upstream dev pod`);
        else if (byAlias.get(alias).stopped) problems.push(`${label} names ${alias}, which has already stopped`);
        seen.add(alias);
      }
    };
    if (POD_CONSUMERS.includes(s.service)) {
      if (s.pods !== undefined) checkList(s.pods, "Pods");
      else if (candidates.filter((entry) => !entry.stopped).length > 1) problems.push("Pods must select the upstream dev pods when more than one is available");
      if (s.service === "team" && (s.member_pods !== undefined || (s.pods?.length ?? candidates.filter(entry => !entry.stopped).length) > 1)) {
        const members = new Set(teamMembers(s).filter(member => member.kind !== "human").map((member) => member.name));
        if (!s.member_pods || typeof s.member_pods !== "object" || Array.isArray(s.member_pods)) problems.push("A multi-pod team needs a pod selection for every member");
        else {
          for (const name of members) {
            if (!(name in s.member_pods)) problems.push(`Member ${name} needs a pod selection`);
            else checkList(s.member_pods[name], `Member ${name}`);
          }
          for (const name of Object.keys(s.member_pods)) if (!members.has(name)) problems.push(`Pod selections name ${name}, who is not a member`);
          if (Array.isArray(s.pods)) for (const [name, list] of Object.entries(s.member_pods)) if (Array.isArray(list)) for (const alias of list) if (!s.pods.includes(alias)) problems.push(`Member ${name} selects ${alias}, which is outside the team's pods`);
        }
      }
    }
    if (s.service === "command" || s.service === "devpod-stop") {
      const available = candidates.filter((entry) => !entry.stopped);
      if (!s.pod_alias && available.length > 1) problems.push("Pod alias is required when more than one dev pod is available");
      if (s.pod_alias && !byAlias.has(s.pod_alias)) problems.push(`Pod alias ${s.pod_alias} is not an upstream dev pod`);
      else if (s.pod_alias && byAlias.get(s.pod_alias).stopped) problems.push(`Pod alias ${s.pod_alias} has already stopped`);
      const selected = byAlias.get(s.pod_alias) || (available.length === 1 ? available[0] : null);
      if (s.service === "command" && selected?.pod?.checkouts?.length > 1 && !s.checkout) problems.push("Checkout is required when the selected dev pod has multiple checkouts");
      if (s.checkout && selected && !(selected.pod.checkouts || []).some((checkout) => checkout.alias === s.checkout)) problems.push(`Checkout ${s.checkout} is not in dev pod ${selected.alias}`);
    }
    return problems;
  }

  // paramValue reads a typed parameter: "" leaves it out, a number is stored as typed (also a
  // wrong one, so its problem shows), and anything else is left out.
  function paramValue(typed) {
    const text = String(typed ?? "").trim();
    return text !== "" && Number.isFinite(Number(text)) ? Number(text) : undefined;
  }

  // stepProblems: why the orchestrator would refuse this step, one sentence each; empty when
  // fine. It covers merge and batch nodes, a route step that follows one, the dev pod steps,
  // and a gate's back edge. name turns a step ID into what the page shows.
  function stepProblems(w, s, name = (id) => id) {
    const problems = [];
    const deps = s.depends_on || [];
    const whole = (value) => Number.isInteger(value) && value >= 1;
    const byId = stepsById(w);
    // The steps this one comes after, directly or through others.
    const before = () => [...new Set(deps.flatMap((dep) => [dep, ...ancestors(w, dep)]))].map((id) => byId.get(id)).filter(Boolean);
    if (s.service === "devpod") {
      const source = String(s.source_branch || "").trim(), commit = String(s.source_commit || "").trim(), work = String(s.work_branch || "").trim();
      const expandEvent = (v) => String(v || "").replace(/\{event\.(?:source_branch|head_branch|base_branch)\}/g, "main").replace(/\{event\.pr_number\}/g, "42").replace(/\{event\.head_sha\}/g, "0123456");
      const scalarSource = s.repository || source || commit || work || s.read_only || s.protected || s.rules;
      if (s.checkouts !== undefined && scalarSource) problems.push("A dev pod uses either one repository or a checkouts list, not both");
      if (s.checkouts !== undefined && !Array.isArray(s.checkouts)) problems.push("Checkouts must be a list");
      if (Array.isArray(s.checkouts) && !s.checkouts.length) problems.push("Add a checkout or switch to one repository");
      const aliases = new Set();
      for (const checkout of Array.isArray(s.checkouts) ? s.checkouts : []) {
        const alias = String(checkout?.alias || "").trim();
        if (!/^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$/i.test(alias) || alias.toLowerCase() === "default") problems.push("Every checkout needs a safe alias other than default");
        else if (aliases.has(alias.toLowerCase())) problems.push(`Checkout alias ${alias} is listed twice`);
        aliases.add(alias.toLowerCase());
        if (!String(checkout?.repository || "").trim()) problems.push(`Checkout ${alias || "entry"} needs a repository`);
        if (!String(checkout?.source_branch || "").trim()) problems.push(`Checkout ${alias || "entry"} needs a source branch`);
        const checkoutCommit = String(checkout?.source_commit || "").trim();
        if (checkoutCommit && !/^(?:HEAD|[0-9a-f]{7,64})$/i.test(expandEvent(checkoutCommit))) problems.push(`Checkout ${alias || "entry"} has an invalid source commit`);
        const checkoutWork = String(checkout?.work_branch || "").trim();
        if (!checkout?.read_only && !checkoutWork) problems.push(`Checkout ${alias || "entry"} needs a work branch`);
        else if (!checkout?.read_only && checkoutWork === String(checkout?.source_branch || "").trim()) problems.push(`Checkout ${alias || "entry"} has the same source and work branch`);
      }
      if (!s.repository) {
        if (s.checkouts === undefined) {
          if (source || work) problems.push("Source and work branches require a repository");
          if (commit) problems.push("Source commit requires a repository");
        }
      } else {
        if (!source) problems.push("A dev pod needs a source branch");
        if (commit && !/^[0-9a-fA-F]{7,64}$/.test(expandEvent(commit))) problems.push("Source commit must be a 7-64 character hexadecimal commit hash");
        if (!s.read_only && !work) problems.push("A dev pod needs a work branch");
        else if (!s.read_only && work === source) problems.push("The work branch must differ from the source branch");
      }
      const node = before().find(isNode);
      if (node) problems.push(`A dev pod cannot come after the ${node.service} step ${name(node.id)}`);
      if (s.timeout_seconds !== undefined && s.timeout_seconds !== null && s.timeout_seconds !== "" &&
          (!Number.isInteger(s.timeout_seconds) || s.timeout_seconds < 1)) {
        problems.push("Timeout must be a whole number of 1 or more minutes");
      }
      if (s.timeout_mode && s.timeout_mode !== "after_start" && s.timeout_mode !== "since_last_usage") {
        problems.push(`Timeout mode must be after_start or since_last_usage, not ${s.timeout_mode}`);
      }
      (Array.isArray(s.rules) ? s.rules : []).forEach((rule, i) => {
        if (!RULE_TOOLS.includes(rule?.tool)) problems.push(`Rule ${i + 1} needs a tool`);
        if (!String(rule?.message || "").trim()) problems.push(`Rule ${i + 1} needs a message that names the rule, the reason and the fix`);
        try { new RegExp(rule?.matches || ""); } catch { problems.push(`Rule ${i + 1} has a pattern that is not a regular expression`); }
      });
    }
    if (s.service === "command" || s.service === "devpod-stop") {
      if (s.service === "command" && !String(s.command || "").trim()) problems.push("A command step needs a command");
      if (!before().some((o) => o.service === "devpod")) problems.push(`A ${s.service === "command" ? "command" : "stop"} step must come after the dev pod step`);
    }
    if (supportsBackEdge(s)) {
      if (s.on_reject) { const refusal = rejectRefusal(w, s, s.on_reject, name); if (refusal) problems.push(refusal); }
      if (s.max_rejections !== undefined && s.max_rejections !== null && s.max_rejections !== "" && !whole(s.max_rejections)) problems.push("Max rejections must be a whole number of 1 or more");
    }
    if (isNode(s)) {
      const word = s.service === "merge" ? "A merge" : "A batch";
      if (!deps.length) problems.push(`${word} needs at least one source`);
      if (s.service === "batch" && (s.size === undefined || s.size === null || s.size === "")) problems.push("A batch needs a size");
      for (const key of NODE_PARAMS[s.service]) {
        const value = s[key];
        if (value === undefined || value === null || value === "") continue;
        if (!Number.isInteger(value) || value < 1) problems.push(`${PARAM_NAME[key]} must be a whole number of 1 or more`);
      }
    }
    if (s.service === "route") {
      for (const id of deps) {
        const from = (w?.steps || []).find((o) => o.id === id);
        if (isNode(from)) problems.push(`A router cannot follow a ${from.service}: ${id}`);
      }
    }
    problems.push(...workspaceProblems(w, s));
    return problems;
  }

  // tileOutline is the outline of a step's tile by kind, as a path in a box of w by h: an agent a
  // rounded rectangle, a gate a rectangle with cut corners (a stop sign: a person decides), an
  // interactive session a pill (a speech bubble), a router a signpost pointing on, a workflow a
  // square-cornered box for its side bands, a merge a funnel (wide at the top, narrow at the
  // bottom: many results become one message), a batch a tray (a plain box; the page draws a
  // second line under its top edge), a dev pod a hexagon (a pod: a point on each side), a
  // command a slanted box (the flowchart sign for a manual step: it runs without a model), a
  // stop step a box notched on each side (the pod's points turned inwards: it is taken away),
  // a team and anything else the rounded rectangle.
  const FUNNEL_NECK = 28, FUNNEL_RIM = 20; // how far the funnel narrows on each side, and where it starts to
  const POD_POINT = 14, COMMAND_SLANT = 12;
  function tileOutline(kindName, w, h) {
    if (kindName === "devpod") { const p = POD_POINT; return `M${p},0 H${w - p} L${w},${h / 2} L${w - p},${h} H${p} L0,${h / 2} z`; }
    if (kindName === "devpod-stop") { const p = POD_POINT; return `M0,0 H${w} L${w - p},${h / 2} L${w},${h} H0 L${p},${h / 2} z`; }
    if (kindName === "command") { const c = COMMAND_SLANT; return `M${c},0 H${w} L${w - c},${h} H0 z`; }
    const round = (r) => `M${r},0 H${w - r} A${r},${r} 0 0 1 ${w},${r} V${h - r} A${r},${r} 0 0 1 ${w - r},${h} H${r} A${r},${r} 0 0 1 0,${h - r} V${r} A${r},${r} 0 0 1 ${r},0 z`;
    if (kindName === "gate") { const c = 14; return `M${c},0 H${w - c} L${w},${c} V${h - c} L${w - c},${h} H${c} L0,${h - c} V${c} z`; }
    if (kindName === "interactive") return round(h / 2);
    if (kindName === "route") { const p = 18; return `M0,0 H${w - p} L${w},${h / 2} L${w - p},${h} H0 z`; }
    if (kindName === "workflow") return round(2);
    if (kindName === "merge") return `M0,0 H${w} V${FUNNEL_RIM} L${w - FUNNEL_NECK},${h} H${FUNNEL_NECK} L0,${FUNNEL_RIM} z`;
    if (kindName === "batch") return round(2);
    return round(8);
  }

  return {
    NODE_KINDS, isNode, NODE_PARAMS, nodeSubtitle, dropForeignFields, paramValue, stepProblems, tileOutline,
    POD_KINDS, isPodKind, DEFAULT_WORK_BRANCH, RULE_TOOLS, podSubtitle, linesOf, ruleWith, podCandidates, workspaceProblems,
    supportsBackEdge, REJECT_KINDS, ancestors, dependents, nodeAnnotations, rejectRefusal, backEdgeTip, backEdgeRoute, REJECT_PORT_Y,
    RESERVED_MEMBER, HUMAN_MEMBER, memberName, teamMembers, channelId, channelProblem, defaultChannels, teamChannels, toggleChannel, pruneChannels, MEMBER_H, ONE_WAY, channelSender, setChannelDirection,
    teamProblems, memberTip, setLead, removeMember, nestedRefs, nestedNames, reachesWorkflow, nestableWorkflows, renameWorkflowRefs,
    newestRef, versionWord, versionOptions, storable, fingerprint, headState, runBlocker,
    rejectTargets, parseHash, formatHash, teamLayout, teamPlacement, edgeRoute,
  };
})();

// ---- Page ----

(() => {
  const API = "/api/orchestrator";
  // The graph is drawn by WorkflowGraph (graph.js); the editor adds moving, connecting and menus.
  const G = WorkflowGraph;
  const { TILE_W, TILE_H, TOP, ROW_H, COL_W, el, inPort, outPort, kind, edgePath, fit } = G;
  const L = WorkflowLogic;
  const SPECIAL = ["agent", "function", "gate", "interactive", "route", "workflow", "team", "merge", "batch", ...L.POD_KINDS];
  const TYPE_NAME = { agent: "Agent", function: "Function", gate: "Human Gate", interactive: "Interactive Session", route: "Router", workflow: "Workflow", team: "Team", merge: "Merge", batch: "Batch", devpod: "Dev Pod", "devpod-stop": "Stop Dev Pod", command: "Command" };
  // A new step is named by its kind and the lowest free number: Step 1, Dev Pod 1, Stop Dev Pod 1.
  const STEP_WORD = { agent: "step", function: "function", devpod: "dev-pod", "devpod-stop": "stop-dev-pod" };
  // An agent step runs one agent; an interactive step lets a person chat with its main agent
  // (agent) and any further ones (agents).
  const usesAgent = (s) => s.service === "agent" || s.service === "interactive";
  const typeName = (s) => TYPE_NAME[s.service] || "Service";

  const state = {
    workflows: [], // the newest stored version of every workflow, and a new one not saved yet
    current: -1, // the index of the workflow on the canvas
    edit: null, // the copy on the canvas: a stored version with the edits made since
    baseline: "", // the fingerprint of that version as stored
    selected: null, dirty: false, saving: false, loaded: false,
    loadError: "", stale: true, agentRefs: [], agentsLoaded: false, functionEntries: [], functionsLoaded: false, inspectorOpen: true,
    repos: [], reposLoaded: false, reposError: "", // the Git repositories of the Connectors page, for a dev pod step
    podDefaults: null,
    path: [], // references of the workflows the current one was opened through, root first
    teamOpen: null, // { workflow, step }: the team node opened on the canvas
  };
  // The node panel is open unless its toggle closed it; a click on a node opens it again.
  state.inspectorOpen = true;
  try { state.inspectorOpen = localStorage.getItem("factory.inspector") !== "closed"; } catch { /* storage unavailable */ }
  let drag = null;
  let descriptionEdit = null;
  const descriptionDirty = () => !!descriptionEdit && descriptionEdit.value !== descriptionEdit.original;
  const descriptionActionBlocked = (action) => {
    if (!descriptionEdit) return false;
    setStatus(`Not ${action}: the description is being edited`, "error");
    return true;
  };

  // workflow is what the canvas shows and every edit changes; entry is its row in the list.
  const workflow = () => state.edit;
  const entry = () => state.workflows[state.current];
  const step = (id) => workflow()?.steps.find((s) => s.id === id);
  // A workflow without a stored version is a draft: New workflow makes one, its first Save stores v1.
  const isDraft = (w) => !!w && !WorkflowRef.newest(w);
  const stored = () => state.workflows.filter((w) => !isDraft(w));
  const newestOf = (name) => WorkflowRef.newest(state.workflows.find((w) => w.name === name));
  // shownVersion is the stored version on the canvas; 0 for a draft.
  const shownVersion = () => (state.edit && !isDraft(entry()) ? Number(state.edit.version) || WorkflowRef.newest(entry()) : 0);
  // here is the reference of what the canvas shows, pinned only when it is not the newest version.
  const here = () => WorkflowRef.format(workflow().name, shownVersion() !== WorkflowRef.newest(entry()) ? shownVersion() : 0);
  const refLabel = (ref) => `${titleCase(WorkflowRef.nameOf(ref))}${L.versionWord(ref) ? ` ${L.versionWord(ref)}` : ""}`;
  const pinNewest = (name) => L.newestRef(stored(), name);
  // nestable: the stored workflows the one on the canvas may start without reaching itself.
  const nestable = () => L.nestableWorkflows(stored(), workflow().name);

  // ---- Save: edits stay on the page until Save stores them as the next version. ----

  // showDefinition puts a stored version (or a draft) on the canvas as the copy that edits change.
  function showDefinition(def) {
    G.closeTeam();
    descriptionEdit = null;
    state.edit = def ? structuredClone(def) : null;
    if (state.edit) {
      if (!Array.isArray(state.edit.steps)) state.edit.steps = [];
      autoLayout(state.edit);
      restoreLayout(state.edit);
      if (snapToGrid) snapSteps(state.edit);
    }
    state.baseline = state.edit ? L.fingerprint(state.edit) : "";
    refreshDirty();
  }

  // refreshDirty compares the canvas with the stored version. A draft has unsaved work once it has a step.
  function refreshDirty() {
    const w = workflow();
    state.dirty = !!w && (isDraft(entry()) ? w.steps.length > 0 || !!w.description : L.fingerprint(w) !== state.baseline);
  }

  function markDirty() {
    dropUndo(); // Cmd/Ctrl+Z never undoes more than the last edit
    refreshDirty();
    renderHead();
  }

  const headState = () => L.headState({
    draft: isDraft(entry()), version: shownVersion(), newest: WorkflowRef.newest(entry()),
    dirty: state.dirty, steps: workflow()?.steps.length || 0, saving: state.saving,
  });

  // The orchestrator quotes IDs; they read as names, like everywhere else.
  const namedError = (e) => e.message.replace(/"([^"]+)"/g, (_, id) => titleCase(id));

  // withVersions completes a definition the orchestrator returned: a stored workflow without a
  // version is v1, and its list of versions holds at least its own.
  function withVersions(def, known = []) {
    const version = Number(def.version) > 0 ? Number(def.version) : 1;
    G.setWorkflowDescription(def.name, version, def.description || "");
    const listed = Array.isArray(def.versions) && def.versions.length ? def.versions : [...known, version];
    return { ...def, version, versions: [...new Set(listed.map(Number))].sort((a, b) => a - b), steps: Array.isArray(def.steps) ? def.steps : [] };
  }

  // save stores the workflow on the canvas as its next version and shows that version.
  async function save() {
    const w = workflow(), e = entry();
    if (!w || !e || !headState().canSave || descriptionEdit) return;
    const sent = L.fingerprint(w);
    state.saving = true;
    renderHead();
    try {
      const answer = await api("POST", `${API}/workflows/${encodeURIComponent(w.name)}/versions`, L.storable(w), creatorHeaders());
      const def = withVersions(answer, e.versions || []);
      const at = state.workflows.indexOf(e);
      if (at >= 0) state.workflows[at] = def;
      versionCache.clear();
      if (workflow() === w) {
        // Edits made while the save was on its way stay, as unsaved edits of the new version.
        if (L.fingerprint(w) === sent) showDefinition(def);
        else { w.version = def.version; w.versions = def.versions; state.baseline = sent; }
      }
      setSaveState(`Saved v${def.version}`);
    } catch (err) {
      setStatus(`Not saved: ${namedError(err)}`, "error");
    } finally {
      state.saving = false;
    }
    render();
  }

  // savePositions persists canvas node and team member positions in place on the stored version
  // when there are no unsaved graph edits. Drafts and dirty graphs save their positions with Save.
  async function savePositions() {
    const w = workflow(), e = entry(), version = shownVersion();
    if (!w || !e || isDraft(e) || state.dirty || version < 1) return;
    const positions = {};
    const member_positions = {};
    for (const s of w.steps) {
      if (s.position && Number.isFinite(s.position.x) && Number.isFinite(s.position.y)) positions[s.id] = { x: s.position.x, y: s.position.y };
      if (s.service === "team") member_positions[s.id] = s.member_positions || {};
    }
    if (!Object.keys(positions).length && !Object.keys(member_positions).length) return;
    try {
      const answer = await api("PATCH", `${API}/workflows/${encodeURIComponent(w.name)}/versions/${version}/positions`, { positions, member_positions }, creatorHeaders());
      const def = withVersions(answer, e.versions || []);
      const listed = state.workflows.find((item) => !isDraft(item) && item.name === w.name);
      if (listed && listed.version === version) listed.steps = def.steps;
      versionCache.delete(WorkflowRef.format(w.name, version));
    } catch (err) {
      setStatus(`Positions not saved: ${namedError(err)}`, "error");
    }
  }

  // confirmLeave asks before unsaved edits are discarded, as on Agents and Policies.
  const confirmLeave = async () => descriptionEdit?.saving ? false : !(state.dirty || descriptionDirty()) || confirmAction("Discard your unsaved changes?", "Discard");

  // runBlocker explains why runs cannot start now, or returns "".
  const runBlocker = () => L.runBlocker({ draft: isDraft(entry()), dirty: state.dirty, steps: workflow()?.steps.length || 0, saving: state.saving });
  Inputs.setBlocker(runBlocker);

  // openInputs opens Select Inputs for the version on the canvas. With unsaved edits it is
  // refused, since a run uses a stored version.
  function openInputs() {
    const blocked = runBlocker();
    if (blocked) { setStatus(`Not started: ${blocked[0].toLowerCase()}${blocked.slice(1)}`, "error"); return; }
    Inputs.open(workflow().name, shownVersion());
  }

  // The stored versions other than the newest, loaded when they are opened or looked at.
  const versionCache = new Map(); // "name@vN" -> { status: "loading" | "ok" | "error", def, error, promise }
  function versionEntry(name, version) {
    const ref = WorkflowRef.format(name, version);
    let found = versionCache.get(ref);
    if (!found) {
      found = { status: "loading" };
      const mine = found;
      found.promise = api("GET", `${API}/workflows/${encodeURIComponent(name)}/versions/${version}`).then(
        (def) => { mine.status = "ok"; mine.def = withVersions({ ...def, version: Number(def.version) || version }); return mine.def; },
        (err) => { mine.status = "error"; mine.error = err.message; throw err; });
      found.promise.catch(() => {}); // reported where the version is asked for
      versionCache.set(ref, found);
    }
    return found;
  }

  // pinnedDef is the definition a reference names, for the node panel: the newest from the list,
  // an older version once it is loaded (the panel is drawn again when it arrives).
  function pinnedDef(ref) {
    if (missingWorkflow(ref)) return { status: "missing" };
    const def = WorkflowRef.find(stored(), ref);
    if (def) return { status: "ok", def };
    const { name, version } = WorkflowRef.parse(ref);
    const found = versionEntry(name, version);
    if (found.status === "loading" && !found.redraw) { found.redraw = true; found.promise.then(refreshAfterEdit, refreshAfterEdit); }
    return found;
  }

  // ---- Loading ----

  // load reads the newest version of every workflow, then opens what the hash names.
  let wanted = { rest: "", remembered: false }; // the hash to follow once the workflows are loaded
  async function load() {
    try {
      const cfg = await api("GET", `${API}/workflows`);
      const before = entry()?.name;
      state.editorDefaults = cfg.editor_defaults;
      state.workflows = (cfg.workflows || []).map((w) => withVersions(w));
      versionCache.clear();
      state.current = state.workflows.findIndex((w) => w.name === before);
      if (state.current < 0) resetView();
      state.edit = null;
      state.selected = null;
      state.dirty = false;
      state.loaded = true;
      state.loadError = "";
      dropUndo();
      await followHash(wanted.rest, wanted.remembered);
    } catch (e) {
      state.loadError = `Cannot load the workflows: ${e.message}`;
      render();
    }
  }

  // loadAgents fills the agent choices with every version of every agent, latest first.
  async function loadAgents() {
    try {
      const data = await api("GET", "/api/agents/agents");
      state.agentRefs = data.entries.flatMap((e) => [...e.versions].reverse().map((v) => `${e.name}@${v}`));
      state.agentsLoaded = true;
      renderInspector();
      renderCanvas(); // steps whose agent is gone turn red
    } catch (e) { setStatus(`Cannot load agents: ${e.message}`, "error"); }
  }

  // loadRepositories fills the Repository choice of a dev pod step from the connector service.
  // A failure stays quiet: the field says why it offers nothing.
  async function loadRepositories() {
    try {
      const [repos, podConfig] = await Promise.all([
        api("GET", "/api/connectors/git/repositories"),
        api("GET", "/api/connectors/devpods/config"),
      ]);
      const cfg = ConnectorsLogic.podConfig(podConfig);
      if (!cfg) throw new Error("invalid dev pod config");
      state.podDefaults = cfg;
      state.repos = ConnectorsLogic.repositories(repos);
      state.reposLoaded = true;
      state.reposError = "";
    } catch (e) { state.reposError = `Cannot list the repositories: ${e.message}`; }
    renderInspector();
  }

  // ---- Layout: WorkflowGraph.autoLayout places steps without a position. ----
  const { autoLayout, freeSlot } = G;

  // missingRef: the first agent version a step is pinned to that the registry no longer has, or "".
  // missingWorkflow: a reference to a workflow that is not stored, or to a version it does not have.
  const missingWorkflow = (ref) => {
    if (!ref || !state.loaded) return false;
    const { name, version } = WorkflowRef.parse(ref);
    const def = stored().find((w) => w.name === name);
    return !def || (version > 0 && !(def.versions || []).map(Number).includes(version));
  };
  const missingRef = (s) => {
    // A workflow step or a team names workflows and agents that can be gone as well.
    if (s.service === "workflow") return missingWorkflow(s.workflow) ? s.workflow : "";
    if (s.service === "team") {
      return (state.agentsLoaded && [s.agent, ...(s.agents || [])].find((ref) => ref && !state.agentRefs.includes(ref)))
        || (s.workflows || []).find(missingWorkflow) || "";
    }
    return !usesAgent(s) || !state.agentsLoaded ? ""
      : [s.agent, ...(s.service === "interactive" ? s.agents || [] : [])].find((ref) => ref && !state.agentRefs.includes(ref)) || "";
  };
  const missingAgent = (s) => !!missingRef(s);

  function subtitle(s) {
    switch (s.service) {
      case "agent": case "interactive": return missingAgent(s) ? `Missing: ${missingRef(s)}` : s.agent || "";
      case "function": return s.function || "No function";
      case "gate": return s.question || "";
      case "route": return "";
      case "merge": case "batch": return L.nodeSubtitle(s);
      case "devpod": case "command": case "devpod-stop": return L.podSubtitle(s);
      case "workflow": return missingAgent(s) ? `Missing: ${refLabel(s.workflow)}` : refLabel(s.workflow || ""); // the workflow and its pinned version
      case "team": {
        if (missingAgent(s)) return `Missing: ${missingRef(s)}`;
        const count = L.teamMembers(s).length;
        return `${s.agent || "No lead agent"} · ${count} member${count === 1 ? "" : "s"}`;
      }
      default: return `${s.service || "?"} · ${s.activity || "Process"}`;
    }
  }

  // ---- Rendering ----

  // firstStep is the step at the top of the graph (then the leftmost).
  const firstStep = (w) => [...w.steps].sort((a, b) => a.position.y - b.position.y || a.position.x - b.position.x)[0];

  function render() {
    const w = workflow();
    if (w && w.steps.length && (!state.selected || !step(state.selected))) state.selected = firstStep(w).id;
    // A back edge leads to a step that exists; one the orchestrator would
    // refuse for another reason stays and shows as a problem in the step's panel.
    for (const s of w?.steps || []) {
      if (s.on_reject && !(L.supportsBackEdge(s) && step(s.on_reject))) delete s.on_reject;
      if (!s.on_reject && s.max_rejections !== undefined) delete s.max_rejections;
    }
    // An opened team closes when its workflow or its step is gone from the canvas.
    if (state.teamOpen && (state.teamOpen.workflow !== w?.name || step(state.teamOpen.step)?.service !== "team")) state.teamOpen = null;
    refreshDirty();
    renderPath();
    renderHead();
    renderList();
    renderDescription();
    renderInspector();
    renderCanvas();
    renderToggles();
    syncHash();
  }

  // ---- Sidebar: a tree of groups and their workflows, as on Agents and Policies ----

  // Tree ids: "g:<group>" for a group, "w:<name>" for a workflow.
  const groups = new Set(); // groups made with New group… in this visit; stored once they hold a workflow
  const groupList = () => groupPaths(state.workflows.map((w) => w.name), groups);
  const indexOf = (name) => state.workflows.findIndex((w) => w.name === name);
  const tree = createTree($("wf-list"), {
    // A click on a workflow opens it; when unsaved edits are kept instead, the tree marks the one on the canvas again.
    onSelect(n) { if (n.id.startsWith("w:")) openTarget({ name: n.id.slice(2) }).then((shown) => { if (!shown) showSelection(); }); },
    onContext(n, ev) { if (n.id.startsWith("g:")) groupMenu(n.id.slice(2), ev); else if (n.id.startsWith("w:")) workflowMenu(n.id.slice(2), ev); },
  });
  let treeShows = null; // the workflow the tree last marked as the one on the canvas

  // treeOrder lists the workflow names in the order the tree shows them.
  const treeOrder = () => groupNodes(groupList(), state.workflows, (w) => w.name, (_g, children) => children, (w) => w.name).flat(Infinity);

  // The filter beside the title keeps only the workflows whose name contains the typed text,
  // whatever its case: the name as stored (api/API-plan) or as shown (API / API Plan). While
  // it holds text, the tree shows only the groups of the matches, opened.
  let listFilter = "";
  const filterMatches = (name) => !listFilter
    || [name, name.replace(/-/g, " "), name.split("/").map((part) => titleCase(part)).join(" / ")].some((text) => text.toLowerCase().includes(listFilter));

  function renderList() {
    if (state.loadError || !state.loaded) { tree.setRoots([]); treeShows = null; return; } // the canvas shows a load error once
    const label = (path) => titleCase(leafOf(path));
    const shown = listFilter ? state.workflows.filter((w) => filterMatches(w.name)) : state.workflows;
    const shownGroups = listFilter ? groupPaths(shown.map((w) => w.name), new Set()) : groupList();
    if (listFilter && !shown.length) { tree.setRoots([{ id: "none", label: "No workflow matches", className: "muted" }]); return; }
    tree.setRoots(groupNodes(shownGroups, shown, (w) => w.name,
      (g, children) => ({ id: `g:${g}`, label: label(g), full: label(g), children }),
      (w) => ({ id: `w:${w.name}`, label: label(w.name), full: label(w.name) })));
    if (listFilter) { for (const w of shown) tree.reveal(groupIds(w.name, "g:")); tree.select(shown.some((w) => w.name === entry()?.name) ? `w:${entry().name}` : null); return; }
    showSelection(false);
  }
  $("wf-filter").addEventListener("input", (ev) => { listFilter = ev.target.value.trim().toLowerCase(); treeShows = null; renderList(); });
  $("wf-filter").addEventListener("keydown", (ev) => {
    if (ev.key !== "Escape" || !ev.target.value) return;
    ev.stopPropagation();
    ev.target.value = "";
    listFilter = "";
    treeShows = null;
    renderList();
  });

  // showSelection marks the workflow on the canvas in the tree and opens the groups that hold it.
  // Unforced, it does so once per workflow shown, so a group picked since keeps the selection.
  function showSelection(force = true) {
    const name = entry()?.name || null;
    if (!force && name === treeShows) return;
    treeShows = name;
    tree.select(name ? `w:${name}` : null);
    if (name) tree.reveal(groupIds(name, "g:"));
  }

  // newItems are the New actions inside a group ("" is the top level); every menu ends with them.
  const newItems = (group) => [
    ["New workflow", () => newWorkflow(group), "", group ? `Adds an empty workflow to ${titleCase(group)}` : "Adds an empty workflow"],
    ["New group…", () => newGroup(group), "", group ? `Adds a group inside ${titleCase(group)}` : "Adds a group"],
  ];

  // Right-click acts on a workflow without opening it, like every other sidebar, grouped by
  // scope: this workflow, then its Delete, then New last.
  function workflowMenu(name, ev) {
    const shown = titleCase(name);
    openMenu(ev, [
      ["Rename workflow…", () => renameWorkflow(indexOf(name)), "", "Renames it with every version, or moves it into another group"],
      ["Duplicate workflow", () => duplicateWorkflow(indexOf(name)), "", `Copies ${shown} with all steps and positions`],
      "-",
      ["Delete workflow", () => deleteWorkflow(indexOf(name)), "danger", `Deletes ${shown} with all its versions`],
      "-",
      ...newItems(groupOf(name)),
    ]);
  }

  function groupMenu(group, ev) {
    const count = state.workflows.filter((w) => w.name.startsWith(`${group}/`)).length;
    openMenu(ev, [
      ["Delete group", () => deleteGroup(group), "danger", count ? `Deletes ${titleCase(group)} with its ${count} workflow${count === 1 ? "" : "s"}` : `Deletes ${titleCase(group)}`],
      "-",
      ...newItems(group),
    ]);
  }

  // openTarget shows a workflow version on the canvas: { name, version, step, path }; version 0
  // is the newest. Leaving unsaved edits asks first. It resolves false when the edits are kept
  // or there is no such workflow.
  let openSeq = 0;
  async function openTarget({ name, version = 0, step: stepId = "", path = [] }) {
    const e = state.workflows.find((w) => w.name === name);
    if (!e) { setStatus(`There is no workflow named ${titleCase(name)}`, "error"); return false; }
    const newest = WorkflowRef.newest(e);
    // A version that is gone gives way to the newest, like every linked item that no longer exists.
    const want = version && (e.versions || []).map(Number).includes(version) ? version : newest;
    const same = e === entry() && !!state.edit && want === shownVersion();
    if (!same) {
      if (!(await confirmLeave())) return false;
      const seq = ++openSeq;
      let def = e;
      if (want !== newest) {
        const ref = WorkflowRef.format(name, want);
        if (versionCache.get(ref)?.status === "error") versionCache.delete(ref); // asked again
        try { def = await versionEntry(name, want).promise; } catch (err) { setStatus(`Cannot load v${want} of ${titleCase(name)}: ${err.message}`, "error"); }
        if (seq !== openSeq) return false;
      }
      // The list may have been loaded again while the question or the version was awaited, so the
      // workflow is looked up by name again; one that is gone is said, never dropped silently.
      const target = state.workflows.includes(e) ? e : state.workflows.find((w) => w.name === name);
      if (!target) { setStatus(`There is no workflow named ${titleCase(name)}`, "error"); return false; }
      if (def === e) def = target;
      // A draft that is left is gone: it was never stored.
      const left = entry();
      if (left && left !== target && isDraft(left)) state.workflows.splice(state.workflows.indexOf(left), 1);
      const index = state.workflows.indexOf(target);
      if (index < 0) { setStatus(`There is no workflow named ${titleCase(name)}`, "error"); return false; }
      if (index !== state.current) resetView();
      state.current = index;
      showDefinition(def);
      dropUndo();
    }
    // The way a nested workflow was reached comes along, so reload, Back, and Forward keep it.
    state.path = path.filter((ref) => WorkflowRef.nameOf(ref) !== name && stored().some((w) => w.name === WorkflowRef.nameOf(ref)));
    state.selected = stepId && state.edit.steps.some((x) => x.id === stepId) ? stepId : null;
    render();
    return true;
  }

  // openNested opens the workflow version a workflow node or a team member runs and remembers the way there.
  function openNested(ref) {
    const from = workflow();
    const { name, version } = WorkflowRef.parse(ref);
    if (!from || !name) return;
    if (missingWorkflow(ref)) { setStatus(`${refLabel(ref)} no longer exists`, "error"); return; }
    if (name === from.name) return;
    openTarget({ name, version, path: [...state.path, here()] });
  }

  // The path line sits above the canvas while the workflow was opened through a workflow node:
  // root › nested › current. Every part before the current one links back to that workflow.
  const pathLine = h("nav", { className: "wf-path", "aria-label": "Nested workflow path", hidden: true });
  document.querySelector("#tab-workflows .canvas-head").prepend(pathLine);

  function renderPath() {
    const w = workflow();
    state.path = w ? state.path.filter((ref) => WorkflowRef.nameOf(ref) !== w.name && state.workflows.some((x) => x.name === WorkflowRef.nameOf(ref))) : [];
    const team = state.teamOpen ? step(state.teamOpen.step) : null;
    pathLine.hidden = !state.path.length && !team;
    if (pathLine.hidden) { pathLine.replaceChildren(); return; }
    const parts = [];
    state.path.forEach((ref, i) => {
      // A part that is not the newest version of its workflow names its version.
      const { name, version } = WorkflowRef.parse(ref);
      const older = version && version !== newestOf(name) ? version : 0;
      parts.push(h("a", { href: L.formatHash({ workflow: name, version: older, path: state.path.slice(0, i) }) }, older ? refLabel(ref) : titleCase(name)),
        h("span", { className: "wf-path-sep", "aria-hidden": "true" }, "›"));
    });
    // With a team open, the workflow is a link back to its graph and the team is the current part.
    if (team) {
      const back = h("a", { href: currentHash(), title: "Shows the workflow graph again" }, titleCase(w.name));
      back.addEventListener("click", (ev) => { ev.preventDefault(); state.teamOpen = null; render(); });
      parts.push(back, h("span", { className: "wf-path-sep", "aria-hidden": "true" }, "›"),
        h("span", { className: "wf-path-current", "aria-current": "page" }, `${titleCase(team.id)} (team)`));
    } else parts.push(h("span", { className: "wf-path-current", "aria-current": "page" }, titleCase(w.name)));
    pathLine.replaceChildren(...parts);
  }

  // The canvas head: the version on the canvas, a note for an older version, and the page's one
  // primary button: Run… for a stored version without unsaved edits, Save once there are edits.
  const versionSelect = h("select", { className: "fit wf-version", "aria-label": "Version" });
  const versionNote = h("span", { className: "wf-version-note", role: "status" });
  const saveButton = h("button", { type: "button", className: "primary wf-save", onclick: () => save() }, "Save");
  const runButton = h("button", { type: "button", className: "primary wf-run", onclick: () => openInputs() }, "Run…");
  document.querySelector("#tab-workflows .canvas-head").append(versionSelect, versionNote, runButton, saveButton);
  const GRID_STEP = 20;
  const SNAP_KEY = "factory.canvas.snap";
  const FLOW_KEY = "factory.canvas.flow";
  const readPref = (key, fallback) => { try { const v = localStorage.getItem(key); return v === null ? fallback : v === "1"; } catch { return fallback; } };
  const writePref = (key, on) => { try { localStorage.setItem(key, on ? "1" : "0"); } catch { /* storage unavailable */ } };
  let snapToGrid = readPref(SNAP_KEY, false);
  let highlightFlow = readPref(FLOW_KEY, true);
  const multiSelected = new Set();

  const { LAYOUT_MODES, layoutPref } = G;
  let layoutCycle = { key: "", index: 0, original: null };
  let canvasGraph, activityTimer;
  function watchMembers(show) {
    if (show && !activityTimer) {
      activityTimer = setInterval(refreshTeams, 3000);
      refreshTeams();
    } else if (!show && activityTimer) {
      clearInterval(activityTimer);
      activityTimer = null;
    }
  }
  const layoutKey = (w) => (w ? `${w.name}@${shownVersion()}` : "");
  const snapshotPositions = (w) => {
    const snap = {};
    for (const s of w?.steps || []) if (s.position && Number.isFinite(s.position.x) && Number.isFinite(s.position.y)) snap[s.id] = { x: s.position.x, y: s.position.y };
    return snap;
  };
  const layoutControls = G.layoutControls(applyLayoutMode, () => {
    fitCanvas(workflow());
    renderLayoutButton();
  }, layoutExtras);
  const numberModes = [
    ["Numbers: Off", "Shows the longest distance from Input"],
    ["Numbers: On", "Colors the numbers by cycle"],
    ["Numbers: Cycles", "Hides node numbers"],
  ];
  let numberMode = 0;
  const numberButton = h("button", {
    id: "wf-node-numbers", type: "button", className: "icon-button canvas-numbers", hidden: true,
    onclick: () => { numberMode = (numberMode + 1) % numberModes.length; renderCanvas(); },
  }, icon("numbers"));
  $("canvas-scroll").append(layoutControls.bar, numberButton);

  const grid = () => snapToGrid ? GRID_STEP : 1;
  const snap = v => Math.round(v / grid()) * grid();
  function snapSteps(w) {
    for (const s of w.steps) s.position = { x: snap(s.position.x), y: snap(s.position.y) };
  }

  function toggleSnap() {
    snapToGrid = !snapToGrid;
    writePref(SNAP_KEY, snapToGrid);
    if (snapToGrid) {
      snapSteps(workflow());
      resetLayoutOrigin(workflow());
      savePositions();
    }
    renderCanvas();
  }

  function fitGraphView() {
    const w = workflow();
    if (!w || state.teamOpen || !w.steps.length) return;
    const svg = $("canvas");
    Object.assign(view, G.fitDrawing(svg.querySelector(".graph"), svg.clientWidth, svg.clientHeight), { fitted: true, touched: true });
    saveView(w.name);
    renderCanvas();
  }

  function fitCanvas(w) {
    try { localStorage.removeItem(viewKey(w.name)); } catch { /* storage unavailable */ }
    resetView();
    renderCanvas();
  }

  function rememberLayout(w) {
    G.saveLayout(w.name, LAYOUT_MODES[layoutCycle.index]);
  }

  function restoreLayout(w) {
    const mode = G.savedLayout(w.name);
    multiSelected.clear();
    layoutCycle = { key: layoutKey(w), index: LAYOUT_MODES.indexOf(mode), original: snapshotPositions(w) };
    if ((w.steps.length > 1 || G.hasTeams(w)) && mode.id !== "original") arrangeSteps(w, mode);
    resetView();
  }

  function arrangeSteps(w, mode) {
    const canvas = $("canvas-scroll");
    const target = mode.id === "original" ? layoutCycle.original
      : G.layoutGraph(w, mode.id, { width: canvas.clientWidth, height: canvas.clientHeight });
    for (const s of w.steps) if (target[s.id]) s.position = { ...target[s.id] };
  }

  function applyLayoutMode(index) {
    const w = workflow();
    if (!w || (w.steps.length < 2 && !G.hasTeams(w))) return;
    if (layoutCycle.key !== layoutKey(w) || !layoutCycle.original) {
      layoutCycle = { key: layoutKey(w), index: 0, original: snapshotPositions(w) };
    }
    layoutCycle.index = ((index % LAYOUT_MODES.length) + LAYOUT_MODES.length) % LAYOUT_MODES.length;
    arrangeSteps(w, LAYOUT_MODES[layoutCycle.index]);
    rememberLayout(w);
    if (snapToGrid) snapSteps(w);
    fitCanvas(w);
    renderLayoutButton();
    savePositions();
  }

  function alignSelected(mode) {
    const w = workflow();
    if (!w) return;
    const steps = w.steps.filter((s) => multiSelected.has(s.id) && s.position);
    if (steps.length < 2) return;
    if (mode === "left") {
      const x = snap(Math.min(...steps.map((s) => s.position.x)));
      for (const s of steps) s.position = { x, y: s.position.y };
    } else if (mode === "center") {
      const avg = steps.reduce((a, s) => a + s.position.x, 0) / steps.length;
      const x = snap(avg);
      for (const s of steps) s.position = { x, y: s.position.y };
    } else if (mode === "top") {
      const y = snap(Math.min(...steps.map((s) => s.position.y)));
      for (const s of steps) s.position = { x: s.position.x, y };
    } else if (mode === "distribute-h" && steps.length >= 3) {
      const sorted = [...steps].sort((a, b) => a.position.x - b.position.x);
      const minX = sorted[0].position.x, maxX = sorted[sorted.length - 1].position.x;
      const stepX = (maxX - minX) / (sorted.length - 1);
      sorted.forEach((s, i) => { s.position = { x: snap(minX + i * stepX), y: s.position.y }; });
    } else if (mode === "distribute-v" && steps.length >= 3) {
      const sorted = [...steps].sort((a, b) => a.position.y - b.position.y);
      const minY = sorted[0].position.y, maxY = sorted[sorted.length - 1].position.y;
      const stepY = (maxY - minY) / (sorted.length - 1);
      sorted.forEach((s, i) => { s.position = { x: s.position.x, y: snap(minY + i * stepY) }; });
    }
    resetLayoutOrigin(w);
    renderCanvas();
    savePositions();
  }

  function alignItems() {
    const n = multiSelected.size;
    return [
      ["Align left", () => alignSelected("left"), "", "Aligns selected steps to the leftmost edge"],
      ["Align center", () => alignSelected("center"), "", "Aligns selected steps along their average horizontal center"],
      ["Align top", () => alignSelected("top"), "", "Aligns selected steps to the topmost edge"],
      ["Distribute horizontally", () => alignSelected("distribute-h"), "", n < 3 ? "Select at least 3 steps (Cmd/Ctrl+click)" : "Spaces selected steps evenly left to right", n < 3],
      ["Distribute vertically", () => alignSelected("distribute-v"), "", n < 3 ? "Select at least 3 steps (Cmd/Ctrl+click)" : "Spaces selected steps evenly top to bottom", n < 3],
    ];
  }

  function layoutExtras() {
    const items = [
      [`${snapToGrid ? "✓ " : ""}Snap to 20px grid`, toggleSnap, "", "Snaps all steps to the grid now and keeps them aligned"],
      [`${highlightFlow ? "✓ " : ""}Highlight flow on selection`, () => { highlightFlow = !highlightFlow; writePref(FLOW_KEY, highlightFlow); renderCanvas(); }, "", "Dims unrelated steps and highlights upstream/downstream paths of the selected step"],
      ["Fit graph to view", () => fitGraphView(), "", "Centers and scales the current layout to fit the canvas (shortcut: 0)"],
    ];
    if (multiSelected.size > 1) {
      items.push("-", [`Align / Distribute (${multiSelected.size})`, null, "", "Aligns or evenly distributes the multi-selected steps (Cmd/Ctrl+click)", false, alignItems()]);
    }
    return items;
  }

  function renderLayoutButton() {
    const w = workflow();
    const show = !!w && !state.teamOpen && (w.steps.length >= 2 || G.hasTeams(w));
    layoutControls.bar.hidden = !show;
    if (!show) return;
    if (layoutCycle.key !== layoutKey(w) || !layoutCycle.original) {
      restoreLayout(w);
    }
    layoutControls.update(layoutCycle.index, w);
  }
  function resetLayoutOrigin(w) {
    layoutCycle = { key: layoutKey(w), index: 0, original: snapshotPositions(w) };
    rememberLayout(w);
    renderLayoutButton();
  }
  versionSelect.addEventListener("change", async () => {
    const e = entry();
    if (!e) return;
    const shown = await openTarget({ name: e.name, version: Number(versionSelect.value), step: state.selected || "", path: state.path });
    if (!shown) renderHead(); // the edits stay: the select names the version on the canvas again
  });

  function renderHead() {
    const w = workflow(), e = entry();
    const head = headState();
    versionSelect.hidden = !w || isDraft(e);
    if (!versionSelect.hidden) {
      versionSelect.replaceChildren(...L.versionOptions(e.versions).map((o) => h("option", { value: String(o.version), selected: o.version === shownVersion() }, o.label)));
      versionSelect.title = "Shows another stored version of this workflow";
    }
    versionNote.hidden = !w || !head.note;
    versionNote.textContent = w ? head.note : "";
    const runs = !!w && !isDraft(e) && !state.dirty && !state.saving; // nothing to save: the button runs
    const blocked = runs ? runBlocker() : "";
    const swapFocus = document.activeElement === (runs ? saveButton : runButton); // the keyboard stays on the slot
    runButton.hidden = !runs;
    runButton.disabled = !!blocked;
    runButton.title = blocked || `Opens Select Inputs to start runs of v${shownVersion()}`;
    saveButton.hidden = !w || runs;
    saveButton.disabled = !head.canSave || !!descriptionEdit;
    saveButton.title = descriptionEdit?.saving ? "Stores the description now" : descriptionEdit ? "Needs the description saved or cancelled first" : head.saveTip;
    if (swapFocus) (runs ? runButton : saveButton).focus();
    renderLayoutButton();
  }

  // The selected version's description is editable independently of its execution graph.
  const singleLineDescription = (value) => String(value || "").replace(/\s+/g, " ");
  function growDescription(area) {
    if (!area) return;
    area.style.height = "auto";
    area.style.height = `${area.scrollHeight + 2}px`;
  }

  function renderDescription() {
    const box = $("wf-description"), w = workflow();
    box.hidden = !w;
    if (!w) { box.replaceChildren(); return; }
    if (!descriptionEdit) {
      const beginEdit = () => {
        if (state.saving) return;
        descriptionEdit = { name: w.name, version: shownVersion(), original: w.description || "", value: singleLineDescription(w.description), mode: "text", saving: false, error: "" };
        renderDescription(); renderHead();
        box.querySelector("textarea")?.focus();
      };
      const text = h("p", { className: "wf-description-text", tabIndex: 0,
        title: `The description of v${shownVersion() || 1}, kept with that version; a double-click or Enter edits it` }, markdownInline(singleLineDescription(w.description) || "No description"));
      text.addEventListener("dblclick", (ev) => { if (!ev.target.closest?.("a")) beginEdit(); });
      text.addEventListener("keydown", (ev) => {
        if (ev.target === text && (ev.key === "Enter" || ev.key === " ")) { ev.preventDefault(); beginEdit(); }
      });
      box.replaceChildren(text);
      return;
    }
    const draft = descriptionEdit;
    const area = h("textarea", { id: "wf-description-input", "aria-label": "Description", value: draft.value, rows: 1,
      disabled: draft.saving, placeholder: "No description", title: "Enter saves this version's description; Escape cancels" });
    const preview = h("p", { className: "wf-description-preview", tabIndex: 0 }, markdownInline(draft.value || "No description"));
    const toggle = h("button", { type: "button", className: "text-format-toggle", disabled: draft.saving });
    const editor = h("div", { className: "wf-description-editor" }, area, preview, toggle);
    const renderMode = () => {
      const markdown = draft.mode === "markdown";
      area.hidden = markdown;
      preview.hidden = !markdown;
      toggle.textContent = markdown ? "TXT" : "MD";
      toggle.title = markdown ? "Switch to plain text" : "Switch to Markdown";
      toggle.setAttribute("aria-label", toggle.title);
      if (!markdown) requestAnimationFrame(() => growDescription(area));
    };
    toggle.addEventListener("click", () => {
      const keep = typeof preserveScrollPosition === "function" ? preserveScrollPosition : (_, fn) => fn();
      keep(toggle, () => {
        draft.mode = draft.mode === "markdown" ? "text" : "markdown";
        renderMode();
        if (draft.mode === "text") growDescription(area);
      });
      if (draft.mode === "text") area.focus();
    });
    const error = h("p", { className: "error-text", role: "alert", hidden: !draft.error }, draft.error);
    area.addEventListener("input", () => {
      const value = singleLineDescription(area.value);
      if (area.value !== value) area.value = value;
      draft.value = value;
      preview.replaceChildren(markdownInline(value || "No description"));
      growDescription(area); renderHead();
    });
    area.addEventListener("keydown", (ev) => {
      if (ev.isComposing) return;
      if (ev.key === "Enter") { ev.preventDefault(); storeDescription(draft); }
      if (ev.key === "Escape") {
        ev.preventDefault(); descriptionEdit = null; renderDescription(); renderHead();
      }
    });
    area.addEventListener("beforeinput", (ev) => {
      if (ev.inputType === "insertParagraph" || ev.inputType === "insertLineBreak") ev.preventDefault();
    });
    editor.addEventListener("focusout", (ev) => {
      if (!editor.contains(ev.relatedTarget) && descriptionEdit === draft) storeDescription(draft);
    });
    editor.addEventListener("keydown", (ev) => {
      if (ev.key === "Escape" && !ev.isComposing) {
        ev.preventDefault(); descriptionEdit = null; renderDescription(); renderHead();
      } else if (ev.target === preview && ev.key === "Enter") { ev.preventDefault(); storeDescription(draft); }
    });
    box.replaceChildren(editor, error);
    renderMode();
  }

  let descriptionWidth = 0;
  new ResizeObserver(() => {
    const box = $("wf-description");
    if (box.clientWidth === descriptionWidth) return;
    descriptionWidth = box.clientWidth;
    growDescription(box.querySelector("textarea"));
  }).observe($("wf-description"));

  async function storeDescription(draft) {
    if (draft !== descriptionEdit || draft.saving) return;
    if (!descriptionDirty()) { descriptionEdit = null; renderDescription(); renderHead(); return; }
    if (!draft.version) {
      workflow().description = draft.value;
      descriptionEdit = null;
      markDirty(); renderDescription();
      return;
    }
    draft.saving = true;
    draft.error = "";
    renderDescription(); renderHead();
    try {
      const result = await api("PATCH", `${API}/workflows/${encodeURIComponent(draft.name)}/versions/${draft.version}/description`, { description: draft.value }, creatorHeaders());
      const description = result.description || "";
      const listed = state.workflows.find((item) => item.name === draft.name && Number(item.version) === draft.version);
      G.setWorkflowDescription(draft.name, draft.version, description);
      if (listed) listed.description = description;
      versionCache.delete(WorkflowRef.format(draft.name, draft.version));
      if (workflow()?.name === draft.name && shownVersion() === draft.version) workflow().description = description;
      if (descriptionEdit === draft) descriptionEdit = null;
      document.dispatchEvent(new CustomEvent("workflowdescriptionchange", { detail: { name: draft.name, version: draft.version, description } }));
      setSaveState("Saved");
    } catch (err) {
      draft.error = `Not saved: ${namedError(err)}`;
    } finally {
      draft.saving = false;
      renderDescription(); renderHead();
    }
  }

  $("wf-new-slot").append(iconButton("plus", "New workflow", () => newWorkflow()));
  $("wf-list").parentElement.addEventListener("contextmenu", (ev) => {
    if (ev.target.closest?.(".tree-row")) return;
    openMenu(ev, newItems(""));
  });

  // Names are stored as lowercase-with-dashes IDs and shown in title case.
  // slug turns a typed name into an ID: words joined by dashes, lowercase except a word typed in
  // capitals ("API Review" becomes API-review and shows as API Review).
  const slug = (text) => text.split(/[^A-Za-z0-9]+/).filter(Boolean)
    .map((w) => (!/[a-z]/.test(w) && /[A-Z].*[A-Z]/.test(w) ? w : w.toLowerCase())).join("-").slice(0, 63).replace(/-+$/, "");
  const sameName = (a, b) => a.toLowerCase() === b.toLowerCase(); // names differing only in case are one name
  // groupSlug turns a typed group into its ID, part by part: "API / Code Review" becomes api/code-review.
  const groupSlug = (text) => text.split("/").map(slug).filter(Boolean).join("/");

  // nameFields asks for a group and a name, as on Agents and Policies: the group is required
  // (nested groups separated with /, suggested from the existing ones), the name has no slash.
  // Both show in title case and are saved as IDs. check returns the full ID, or "" after showing
  // under the field what is wrong; except is the current name of the workflow being renamed.
  function nameFields(idPrefix, value) {
    const group = h("input", { autocomplete: "off", spellcheck: false, id: `${idPrefix}-group`, value: titleCase(groupOf(value)), list: `${idPrefix}-groups` });
    const name = h("input", { autocomplete: "off", spellcheck: false, id: `${idPrefix}-name`, value: titleCase(leafOf(value)) });
    const initial = [group.value, name.value];
    const groupProblem = h("p", { className: "error-text", role: "alert" });
    const nameProblem = h("p", { className: "error-text", role: "alert" });
    const row = h("div", { className: "name-fields" },
      h("div", { className: "field" }, h("label", { htmlFor: group.id, title: "Nested groups are separated with /" }, "Group"), group, groupProblem,
        h("datalist", { id: `${idPrefix}-groups` }, ...[...groupList()].sort().map((g) => h("option", { value: titleCase(g) })))),
      h("div", { className: "field" }, h("label", { htmlFor: name.id }, "Name"), name, nameProblem));
    const check = (except = "") => {
      groupProblem.textContent = nameProblem.textContent = "";
      const fail = (p, field, text) => { p.textContent = text; field.focus(); return ""; };
      // A group typed as it is shown ("API" for api) is the existing group, and a name that differs
      // from the one being renamed only in case is that name: showing acronyms in capitals never moves a workflow.
      const typed = groupSlug(group.value), g = [...groupList()].find((x) => sameName(x, typed)) || typed;
      const n = slug(name.value), full = except && sameName(`${g}/${n}`, except) ? except : `${g}/${n}`;
      if (!g) return fail(groupProblem, group, group.value.trim() ? "Use letters, digits, and dashes; separate nested groups with /." : "Enter a group.");
      if (g.split("/").length > 3) return fail(groupProblem, group, "Groups nest at most three deep.");
      if (!n) return fail(nameProblem, name, name.value.trim() ? "Use letters, digits, and dashes." : "Enter a name.");
      // A draft never stands in the way: it is the one renamed, or the one a new workflow replaces.
      const taken = state.workflows.find((w) => w.name !== except && !isDraft(w) && sameName(w.name, full));
      if (taken) return fail(nameProblem, name, `There is already a workflow named ${titleCase(taken.name)}.`);
      const folder = [...groupList()].find((x) => sameName(x, full));
      if (folder) return fail(nameProblem, name, `${titleCase(folder)} is a group.`);
      return full;
    };
    const unchanged = () => group.value === initial[0] && name.value === initial[1];
    return { row, group, name, check, unchanged };
  }

  // nameDialog opens a dialog with the Group and Name fields; submit gets the fields and closes
  // it by resolving true. A submit on its way ignores further clicks and Enter.
  function nameDialog(title, action, value, submit) {
    const id = nameFields("wf-name", value);
    const button = h("button", { type: "button", className: "primary" }, action);
    const dlg = openDialog({ title, body: id.row, footer: [h("button", { type: "button", onclick: () => dlg.close() }, "Cancel"), button] });
    const run = async () => {
      if (button.disabled) return;
      button.disabled = true;
      try { if (await submit(id)) dlg.close(); } finally { button.disabled = false; }
    };
    button.onclick = run;
    for (const c of [id.group, id.name]) c.addEventListener("keydown", (ev) => { if (ev.key === "Enter") { ev.preventDefault(); run(); } });
    return id;
  }

  // renameWorkflow renames a workflow with every version, or moves it into another group.
  function renameWorkflow(i = state.current) {
    const e = state.workflows[i];
    if (!e) return;
    if (descriptionActionBlocked("renamed")) return;
    const id = nameDialog("Rename workflow", "Rename", e.name, async (fields) => {
      if (fields.unchanged()) return true;
      const to = fields.check(e.name);
      return !!to && (to === e.name || await renameTo(e, to));
    });
    // Renaming starts in the name with it selected (after the dialog focuses its first field).
    requestAnimationFrame(() => { id.name.focus(); id.name.select(); });
  }

  // newGroup asks for a name and adds the group; it is stored once it holds a workflow.
  function newGroup(parent) {
    const input = h("input", { autocomplete: "off", spellcheck: false, id: "wf-group-name" });
    const problem = h("p", { className: "error-text", role: "alert" });
    const create = h("button", { type: "button", className: "primary" }, "Create group");
    const dlg = openDialog({
      title: "New group",
      body: h("div", { className: "field" }, h("label", { htmlFor: input.id }, "Name"), input, problem),
      footer: [h("button", { type: "button", onclick: () => dlg.close() }, "Cancel"), create],
    });
    const submit = () => {
      const n = slug(input.value), path = [parent, n].filter(Boolean).join("/");
      const fail = (text) => { problem.textContent = text; input.focus(); };
      if (!n) return fail(input.value.trim() ? "Use letters, digits, and dashes." : "Enter a name.");
      if (path.split("/").length > 3) return fail("Groups nest at most three deep.");
      if (state.workflows.some((w) => sameName(w.name, path))) return fail(`${titleCase(path)} is a workflow.`);
      const known = [...groupList()].find((g) => sameName(g, path));
      groups.add(known || path);
      dlg.close();
      renderList();
      tree.reveal([...groupIds(known || path, "g:"), `g:${known || path}`]).then(() => tree.select(`g:${known || path}`));
    };
    create.onclick = submit;
    input.addEventListener("keydown", (ev) => { if (ev.key === "Enter") { ev.preventDefault(); submit(); } });
  }

  // renameTo renames (or moves) a workflow: the orchestrator renames every version and follows
  // the name in the other workflows; the page does the same with what it shows. A draft has only
  // its name here. It resolves false when the orchestrator refused.
  async function renameTo(e, to) {
    const from = e.name;
    if (!isDraft(e)) {
      try { await api("POST", `${API}/workflows/${encodeURIComponent(from)}/rename`, { name: to }, creatorHeaders()); }
      catch (err) { setStatus(`Not renamed: ${namedError(err)}`, "error"); return false; }
    }
    const shown = e === entry();
    e.name = to;
    // Workflow nodes and teams keep pointing at it: in the list, on the canvas, and in the
    // stored version the canvas is compared with.
    const base = state.baseline ? JSON.parse(state.baseline) : null;
    L.renameWorkflowRefs([...state.workflows, state.edit, base].filter(Boolean), from, to);
    if (base) state.baseline = JSON.stringify(base);
    if (shown && state.edit) state.edit.name = to;
    state.path = state.path.map((ref) => (WorkflowRef.nameOf(ref) === from ? WorkflowRef.format(to, WorkflowRef.parse(ref).version) : ref));
    versionCache.clear();
    if (shown && view.fitted) saveView(to);
    try {
      const mode = localStorage.getItem(layoutPref(from));
      if (mode) localStorage.setItem(layoutPref(to), mode);
      localStorage.removeItem(layoutPref(from));
      localStorage.removeItem(viewKey(from));
    } catch { /* storage unavailable */ }
    if (!isDraft(e)) setSaveState("Renamed");
    render();
    return true;
  }

  // renderCanvasMessage explains an empty canvas: no workflows, no steps, or a load error.
  function renderCanvasMessage() {
    const box = $("canvas-message");
    const w = workflow();
    let content = null;
    if (state.loadError) content = errorPanel(state.loadError, load);
    else if (!state.loaded) content = null;
    else if (!w) content = emptyPanel("No workflows yet", { label: "New workflow", primary: true, run: () => newWorkflow() });
    else if (!w.steps.length) content = emptyPanel("No steps yet", { label: "Add step", run: () => addStep() });
    box.hidden = !content;
    box.replaceChildren(content || "");
  }

  // The view is the pan offset and zoom of the canvas. It is centred once when a workflow
  // is opened or auto-arranged and then only changes by panning (a drag on the empty canvas, or Shift+drag) and zooming
  // (wheel), never by an edit, so tiles stay exactly where they are put.
  const view = { ox: 0, oy: 0, scale: 1, fitted: false, width: 0 };
  const MIN_SCALE = 0.25, MAX_SCALE = 3;

  function resetView() { view.fitted = false; view.touched = false; }

  // Views are remembered per workflow, in this session and across reloads.
  const viewKey = (name) => `factory.view.${name}`;
  function saveView(name) {
    try { localStorage.setItem(viewKey(name), JSON.stringify({ ox: view.ox, oy: view.oy, scale: view.scale })); } catch { /* storage unavailable */ }
  }
  function restoreView(name) {
    try {
      const v = JSON.parse(localStorage.getItem(viewKey(name)) || "null");
      if (!v || ![v.ox, v.oy, v.scale].every(Number.isFinite)) return false;
      Object.assign(view, v);
      return true;
    } catch { return false; }
  }

  // placeGraph restores or fits the view the first time a workflow is drawn. The fit keeps the
  // lanes of arrows that skip rows and the back edges in view too (see WorkflowGraph.bounds).
  function placeGraph(w) {
    const canvas = $("canvas-scroll");
    const visible = canvas.clientWidth;
    const height = canvas.clientHeight;
    if (!view.touched && (visible !== view.width || height !== view.height)) view.fitted = false;
    view.width = visible;
    view.height = height;
    if (!view.fitted && visible && restoreView(w.name)) { view.fitted = true; view.touched = true; }
    if (!view.fitted && visible) {
      const { ox, oy, scale } = G.fitView(w, visible, {
        grid: grid(), height, minScale: 0,
      });
      Object.assign(view, { ox, oy, scale, fitted: true });
    }
    const spacing = GRID_STEP * view.scale;
    canvas.style.backgroundSize = `${spacing}px ${spacing}px`;
    canvas.style.backgroundPosition = `${view.ox - spacing / 2}px ${view.oy - spacing / 2}px`;
    return { ox: view.ox, oy: view.oy, scale: view.scale };
  }

  new ResizeObserver(() => {
    const { clientWidth, clientHeight } = $("canvas-scroll");
    if (!clientWidth || !workflow()) return;
    if (clientWidth === view.width && clientHeight === view.height) return;
    renderCanvas();
  }).observe($("canvas-scroll"));

  // Wheel zooms around the pointer; the point under the cursor stays put.
  $("canvas-scroll").addEventListener("wheel", (ev) => {
    if (!workflow()) return;
    ev.preventDefault();
    const r = $("canvas").getBoundingClientRect();
    const cx = ev.clientX - r.left, cy = ev.clientY - r.top;
    const next = Math.min(Math.max(MAX_SCALE, view.scale), Math.max(Math.min(MIN_SCALE, view.scale), view.scale * Math.exp(-ev.deltaY * 0.0015)));
    const k = next / view.scale;
    view.ox = cx - (cx - view.ox) * k;
    view.oy = cy - (cy - view.oy) * k;
    view.scale = next;
    view.touched = true;
    saveView(workflow().name);
    renderCanvas();
  }, { passive: false });

  // The team opened by a double-click on its node is shown here, over the canvas.
  const teamCanvas = h("div", { id: "team-canvas", className: "team-canvas", hidden: true });
  $("canvas-scroll").append(teamCanvas);

  function renderCanvas() {
    const svg = $("canvas");
    renderCanvasMessage();
    const w = workflow();
    // An opened team takes the place of the graph: its members and channels, as in the node panel.
    const team = state.teamOpen ? step(state.teamOpen.step) : null;
    teamCanvas.hidden = !team;
    svg.style.display = team ? "none" : "";
    teamCanvas.replaceChildren(team ? teamPanel(team) : "");
    numberButton.hidden = !!team || !w?.steps.length;
    const [label, action] = numberModes[numberMode];
    numberButton.title = `${label} — ${action}`;
    numberButton.setAttribute("aria-label", label);
    numberButton.classList.toggle("on", numberMode !== 0);
    watchMembers(!team && !!w && G.teamsShown(w));
    if (team || !w || !w.steps.length) { G.drawGraph(svg, null); return; }
    // The input node points at the steps of the stored version that start the run.
    const savedIds = new Set((state.baseline ? JSON.parse(state.baseline).steps : []).map((s) => s.id));
    const graph = G.teamsShown(w) ? G.withTeams(w, drag?.kind === "move" ? "original" : LAYOUT_MODES[layoutCycle.index].id,
      { width: svg.clientWidth, height: svg.clientHeight }) : w;
    canvasGraph = graph;
    G.drawGraph(svg, graph, {
      view: placeGraph(graph), grid: grid(), subtitle, missing: missingRef, selected: state.selected,
      multiSelected: multiSelected.size > 1 ? multiSelected : null,
      highlightFlow: highlightFlow && multiSelected.size <= 1, input: true, numberMode,
      inputEdge: (s) => savedIds.has(s.id),
      edgeTitle: (s, d) => `${titleCase(s.id)} depends on ${titleCase(d)}; a click removes it`,
      onEdge: (g, drawn, d) => {
        const s = step(drawn.id);
        g.onclick = () => removeDependency(s, d);
        g.addEventListener("contextmenu", (ev) => openMenu(ev, [["Remove dependency", () => removeDependency(s, d), "danger", `${titleCase(s.id)} no longer receives the output of ${titleCase(d)}`]]));
      },
      onBackEdge: (g, drawn) => {
        const s = step(drawn.id);
        g.onclick = () => removeBackEdge(s);
        g.addEventListener("contextmenu", (ev) => openMenu(ev, [["Remove back edge", () => removeBackEdge(s), "danger", `A rejection at ${titleCase(s.id)} ends the run again`]]));
      },
      onInput: (g) => {
        const open = (ev) => { ev.stopPropagation(); openInputs(); };
        g.addEventListener("pointerdown", (ev) => ev.stopPropagation());
        g.addEventListener("click", open);
        g.addEventListener("keydown", (ev) => { if (ev.key === "Enter" || ev.key === " ") { ev.preventDefault(); open(ev); } });
      },
      // A group's label opens it (rename, choose its nodes); its menu also removes it.
      onStepGroup: (g, b, i, label) => {
        label.setAttribute("tabindex", 0);
        label.setAttribute("role", "button");
        label.setAttribute("aria-label", `Group ${b.label}`);
        const open = (ev) => { ev.stopPropagation(); stepGroupDialog(i); };
        label.addEventListener("pointerdown", (ev) => ev.stopPropagation());
        label.addEventListener("click", open);
        label.addEventListener("keydown", (ev) => { if (ev.key === "Enter" || ev.key === " ") { ev.preventDefault(); open(ev); } });
        label.addEventListener("contextmenu", (ev) => { ev.stopPropagation(); openMenu(ev, stepGroupActions(i)); });
      },
      onMember: (s, member, { g }) => {
        const inspect = () => {
          state.selected = s.id;
          inspectedMembers.set(step(s.id), member.ref);
          if (!state.inspectorOpen) setInspector(true);
          renderInspector();
        };
        g.addEventListener("pointerdown", ev => ev.stopPropagation());
        g.addEventListener("click", inspect);
        g.addEventListener("keydown", ev => { if (ev.key === "Enter" || ev.key === " ") { ev.preventDefault(); inspect(); } });
        if (member.kind === "workflow") g.addEventListener("dblclick", () => openNested(member.ref));
      },
      onTile: (s, parts) => editTile(step(s.id), parts),
    });
  }

  // ---- Step groups: labelled frames around parts of the graph (Definition.Groups) ----
  // A group names its nodes, and its frame follows them wherever they are moved. It is an
  // optional addition to the workflow: a workflow without one stores no groups at all.

  const stepGroupsOf = (w) => w?.groups || [];
  function setStepGroups(w, list) {
    if (list.length) w.groups = list;
    else delete w.groups;
  }
  // A renamed step keeps its place in its groups; a deleted step leaves them, and a
  // group without a step left is gone.
  function renameInStepGroups(w, from, to) {
    for (const b of stepGroupsOf(w)) b.nodes = b.nodes.map((id) => (id === from ? to : id));
  }
  function dropFromStepGroups(w, id) {
    setStepGroups(w, stepGroupsOf(w).map((b) => ({ ...b, nodes: b.nodes.filter((x) => x !== id) })).filter((b) => b.nodes.length));
  }
  function stepGroupActions(i) {
    const b = stepGroupsOf(workflow())[i];
    return [
      ["Rename group…", () => stepGroupDialog(i), "", `Changes the label of ${b.label}`],
      ["Redraw group", () => startGroupDraw(i), "", `Chooses the nodes of ${b.label} again: a frame dragged on the canvas takes the nodes inside it`],
      "-",
      ["Remove group", () => removeStepGroup(i), "danger", `Removes the frame ${b.label}; its nodes stay`],
    ];
  }
  function removeStepGroup(i) {
    withUndo("Removed", () => {
      const w = workflow();
      setStepGroups(w, stepGroupsOf(w).filter((_, n) => n !== i));
      markDirty();
      render();
    });
  }
  // A group's nodes are never picked from a list: they are the nodes inside a frame drawn on
  // the canvas. Add group… (the canvas menu) and Redraw group (a group's menu) make the next
  // drag on the canvas draw that frame, with a crosshair; Alt+drag draws one at any time.
  // Escape leaves the mode. A frame that holds no node changes nothing.
  let groupDraw = null; // { index }: the group the next frame is for; -1 is a new one
  function startGroupDraw(index = -1) {
    groupDraw = { index };
    $("canvas").classList.add("drawing-group");
    setStatus(index < 0 ? "Drag a frame around the nodes of the group" : `Drag a frame around the nodes of ${stepGroupsOf(workflow())[index].label}`);
  }
  function endGroupDraw() {
    groupDraw = null;
    $("canvas").classList.remove("drawing-group");
  }
  // startGroupFrame begins the frame at the pointer, in the graph's own coordinates.
  function startGroupFrame(ev) {
    ev.stopPropagation();
    ev.preventDefault?.();
    const p = point(ev);
    const rect = G.el("rect", { class: "group-draw", x: p.x, y: p.y, width: 0, height: 0, rx: 12 }, $("canvas").querySelector("g.graph") || $("canvas"));
    drag = { kind: "group", index: groupDraw ? groupDraw.index : -1, from: p, to: p, rect };
  }
  function moveGroupFrame(p) {
    drag.to = p;
    const { from, to, rect } = drag;
    for (const [k, v] of Object.entries({ x: Math.min(from.x, to.x), y: Math.min(from.y, to.y), width: Math.abs(to.x - from.x), height: Math.abs(to.y - from.y) })) rect.setAttribute(k, v);
  }
  // endGroupFrame takes the nodes whose tiles the frame touches. For a new group it then asks
  // for the label; for a group drawn again it replaces that group's nodes as one edit.
  function endGroupFrame(d) {
    d.rect.remove?.();
    endGroupDraw();
    const w = workflow();
    const x0 = Math.min(d.from.x, d.to.x), x1 = Math.max(d.from.x, d.to.x), y0 = Math.min(d.from.y, d.to.y), y1 = Math.max(d.from.y, d.to.y);
    if (x1 - x0 < 8 && y1 - y0 < 8) return; // a click, not a frame
    const nodes = canvasGraph.steps.filter(s => {
      const b = canvasGraph.teamBoxes?.get(s.id) || s.position;
      return b.x < x1 && b.x + (b.w ?? TILE_W) > x0 && b.y < y1 && b.y + (b.h ?? TILE_H) > y0;
    }).map(s => s.id);
    if (!nodes.length) { setStatus(`Not ${d.index < 0 ? "added" : "changed"}: no node is inside the frame`, "error"); return; }
    if (d.index < 0) { stepGroupDialog(-1, nodes); return; }
    const group = stepGroupsOf(w)[d.index];
    if (!group || JSON.stringify(group.nodes) === JSON.stringify(nodes)) return;
    withUndo("Changed", () => {
      setStepGroups(w, stepGroupsOf(w).map((x, n) => (n === d.index ? { ...x, nodes } : { ...x, nodes: [...x.nodes] })));
      markDirty();
      render();
    });
  }
  // stepGroupDialog asks for a group's label only: for a new group (index -1) around the
  // nodes its frame took, or to rename one. It is one edit, which Cmd/Ctrl+Z undoes.
  function stepGroupDialog(index = -1, nodes = []) {
    const w = workflow();
    const b = index >= 0 ? stepGroupsOf(w)[index] : null;
    const label = h("input", { type: "text", id: "step-group-label", value: b?.label || "", autocomplete: "off" });
    const problem = h("p", { className: "error-text", role: "alert" });
    const apply = () => {
      const text = label.value.replace(/\s+/g, " ").trim();
      if (!text) { problem.textContent = "Enter a label."; label.focus(); return; }
      dlg.close();
      if (b && b.label === text) return;
      withUndo(b ? "Renamed" : "Added", () => {
        const list = stepGroupsOf(w).map((x) => ({ ...x, nodes: [...x.nodes] }));
        if (b) list[index] = { ...list[index], label: text };
        else list.push({ label: text, nodes });
        setStepGroups(w, list);
        markDirty();
        render();
      });
    };
    label.addEventListener("keydown", (ev) => { if (ev.key === "Enter") { ev.preventDefault(); apply(); } });
    const dlg = openDialog({
      title: b ? "Rename group" : "Add group",
      body: h("div", { className: "name-fields" },
        h("div", { className: "field" }, h("label", { htmlFor: label.id, title: "Names this part of the workflow, such as Input triage" }, "Label"), label, problem)),
      footer: [h("button", { type: "button", onclick: () => dlg.close() }, "Cancel"), h("button", { type: "button", className: "primary", onclick: apply }, b ? "Rename" : "Add")],
    });
  }

  // editTile adds the editing to a drawn tile: moving it, dragging a dependency or a rejection
  // from its ports, its menu, and selecting it from the keyboard.
  function expandTeamStep(s) {
    G.expandTeam($("canvas-scroll"), workflow(), s, { edit: () => {
      state.teamOpen = { workflow: workflow().name, step: s.id };
      render();
    } });
  }

  function editTile(s, { g, body, inPort: input, out, rejected }) {
    el("title", {}, input).textContent = s.service === "route"
      ? "Receives the one output whose route field names the workflow to start"
      : (s.depends_on || []).length ? "Receives the outputs of the steps it depends on" : "Receives the run input";
    body.onpointerdown = (ev) => startMove(ev, s);
    for (const t of g.querySelectorAll("text, .type-icon")) t.onpointerdown = (ev) => startMove(ev, s);
    if (out) {
      el("title", {}, out).textContent = "Creates a dependency when dragged onto another step";
      out.onpointerdown = (ev) => startConnect(ev, s);
    }
    if (rejected) {
      el("title", {}, rejected).textContent = s.service === "command" ? "On failure: drag to the preceding agent to send the command output back" : "Rejected: sends a rejection back to an earlier step when dragged onto it";
      rejected.onpointerdown = (ev) => startReject(ev, s);
    }
    g.addEventListener("contextmenu", (ev) => {
      if (state.selected !== s.id) { state.selected = s.id; render(); }
      openMenu(ev, stepActions(s));
    });
    g.addEventListener("keydown", (ev) => {
      if (ev.target !== g) return;
      if (ev.key === "Enter" || ev.key === " ") { ev.preventDefault(); state.selected = s.id; render(); if (s.service === "team" && !G.teamsShown(workflow())) expandTeamStep(s); else focusTile(s.id); }
    });
  }


  const focusTile = (id) => [...$("canvas").querySelectorAll(".tile")].find((t) => t.getAttribute("data-step") === id)?.focus();

  // ---- Inspector ----

  function renderInspector() {
    const box = $("inspector");
    const w = workflow();
    const s = state.selected && step(state.selected);
    $("tab-workflows").classList.toggle("no-inspector", !state.inspectorOpen);
    if (!w) { box.replaceChildren(); return; }
    if (s) {
      const card = usesAgent(s) && s.agent ? agentCard(s.agent)
        : s.service === "team" ? teamPanel(s, { inspect: true }) : s.service === "workflow" ? nestedCard(s) : null;
      // What the orchestrator would refuse on Save shows under the fields, like a team's problems.
      const problems = L.stepProblems(w, s, titleCase).map((p) => h("p", { className: "error-text team-problem" }, p.replace(/: (.+)$/, (_, id) => `: ${titleCase(id)}`)));
      box.replaceChildren(
        h("div", { className: "panel-head" }, h("h2", {}, typeName(s))),
        h("div", { className: "panel-body" },
          h("div", { className: "section" }, stepForm(s), ...problems),
          card ? h("div", { className: "section" }, card) : null));
      return;
    }
    box.replaceChildren(h("div", { className: "panel-head" }), h("div", { className: "panel-body" }));
  }

  // stepFields applies one setting edited in the inspector.
  const stepFields = {
    id(s, typed) {
      const v = slug(typed);
      if (!v) { setStatus("Not renamed: a node needs an ID", "error"); return; }
      if (workflow().steps.some((o) => o !== s && sameName(o.id, v))) { setStatus(`There is already a node named ${titleCase(v)}`, "error"); return; }
      for (const o of workflow().steps) o.depends_on = (o.depends_on || []).map((d) => (d === s.id ? v : d));
      for (const o of workflow().steps) if (o.on_reject === s.id) o.on_reject = v;
      renameInStepGroups(workflow(), s.id, v);
      if (state.selected === s.id) state.selected = v;
      s.id = v;
    },
    service(s, v) {
      s.service = v;
      if (v !== "agent" && v !== "interactive" && v !== "team") delete s.agent;
      if (v !== "interactive" && v !== "team") delete s.agents;
      // An interactive step needs its main agent, a team its lead; it starts with the first one, like a new step.
      if ((v === "interactive" || v === "team") && !s.agent && state.agentRefs[0]) s.agent = state.agentRefs[0];
      if (v !== "gate") delete s.question;
      delete s.on_reject;
      if (SPECIAL.includes(v)) delete s.activity;
      if (v !== "team") { delete s.workflows; delete s.channels; delete s.human; delete s.entry_channel; delete s.max_turns; delete s.member_positions; }
      if (v === "team") {
        // Further agents taken over from another kind stay only while their names differ.
        const names = new Set([L.memberName(s.agent)]);
        const kept = (s.agents || []).filter((ref) => ref !== s.agent && !names.has(L.memberName(ref)) && names.add(L.memberName(ref)));
        if (kept.length) s.agents = kept; else delete s.agents;
      }
      // A workflow step starts with the first workflow it may run.
      if (v !== "workflow") delete s.workflow;
      else if (!s.workflow) { const first = nestable()[0]; if (first) s.workflow = pinNewest(first); }
      if (v === "workflow" || v === "team") delete s.max_attempts;
      if (v === "workflow" || v === "agent") delete s.timeout;
      // A merge or batch keeps only its parameters, a dev pod step only its own fields; any
      // other kind loses them.
      L.dropForeignFields(s);
      if (v === "devpod") podDefaults(s);
    },
    // A dev pod step: a chosen repository brings its default branch as the source branch and
    // the default work branch; changing or clearing it drops repository-specific source_commit
    // and clearing it removes both branches.
    repository(s, v) {
      if (s.repository !== v) delete s.source_commit;
      if (v) {
		delete s.checkouts;
        s.repository = v;
        const repo = state.repos.find((r) => r.name === v);
        if (repo && !s.source_branch) s.source_branch = repo.defaultBranch;
        if (v === "{event.repository}" && !s.source_branch) s.source_branch = "{event.source_branch}";
        if (!s.work_branch && !s.read_only) s.work_branch = L.DEFAULT_WORK_BRANCH;
      } else {
        delete s.repository;
        delete s.source_branch;
        delete s.source_commit;
        delete s.work_branch;
        delete s.read_only;
      }
    },
    source_branch(s, v) { if (v) s.source_branch = v; else delete s.source_branch; },
    source_commit(s, v) { if (v) s.source_commit = v; else delete s.source_commit; },
    work_branch(s, v) { if (v) s.work_branch = v; else delete s.work_branch; },
    read_only(s, on) {
      if (on === true) { s.read_only = true; }
      else {
        delete s.read_only;
        if (s.repository && !s.work_branch) s.work_branch = L.DEFAULT_WORK_BRANCH;
      }
    },
    stop_on_exit(s, on) { if (on === true) { s.stop_on_exit = true; } else { delete s.stop_on_exit; } },
    pods(s, v) { s.pods = String(v || "").split(",").map((alias) => alias.trim()).filter(Boolean); },
    pod_alias(s, v) { if (v) s.pod_alias = v; else delete s.pod_alias; delete s.checkout; },
    checkout(s, v) { if (v) s.checkout = v; else delete s.checkout; },
    name(s, v) { if (v) s.name = v; else delete s.name; },
    protected(s, v) { const paths = L.linesOf(v); if (paths.length) s.protected = paths; else delete s.protected; },
    timeout_seconds(s, v) {
      const n = L.paramValue(v);
      if (n === undefined) delete s.timeout_seconds;
      else if (n > 0) s.timeout_seconds = Number.isInteger(n * 60) ? n * 60 : Math.round(n * 60);
      else s.timeout_seconds = n;
    },
    timeout_mode(s, v) { if (v) s.timeout_mode = v; else delete s.timeout_mode; },
    // A command step: one command, on one line.
    command(s, v) { v = v.replace(/\s*\n\s*/g, " "); if (v) s.command = v; else delete s.command; },
    allow_failure(s, on) { if (on === true) s.allow_failure = true; else delete s.allow_failure; },
    run_input(s, on) { if (on === true) s.run_input = true; else delete s.run_input; },
    max_rejections(s, v) { const n = L.paramValue(v); if (n === undefined) delete s.max_rejections; else s.max_rejections = n; },
    // The parameters of a merge or batch: whole numbers, left out while empty.
    capacity(s, v) { const n = L.paramValue(v); if (n === undefined) delete s.capacity; else s.capacity = n; },
    size(s, v) { const n = L.paramValue(v); if (n === undefined) delete s.size; else s.size = n; },
    input_timeout(s, v) { const n = L.paramValue(v); if (n === undefined) delete s.input_timeout; else s.input_timeout = n; },
    // A chosen workflow is pinned to its newest version; Version pins another one.
    workflow(s, v) { if (v) s.workflow = pinNewest(v); else delete s.workflow; },
    workflow_version(s, v) { const n = Number(v); if (s.workflow && n > 0) s.workflow = WorkflowRef.format(WorkflowRef.nameOf(s.workflow), n); },
    on_reject(s, v) { if (v) s.on_reject = v; else { delete s.on_reject; delete s.max_rejections; } },
    max_turns(s, v) { const n = parseInt(v, 10); if (n > 0) s.max_turns = n; else delete s.max_turns; },
    human(s, on) {
      if (on === true) s.human = true;
      else { delete s.human; delete s.entry_channel; }
      applyTeam(s, s);
    },
    entry_channel(s, v) { const cleaned = String(v || "").trim(); if (cleaned) s.entry_channel = cleaned; else delete s.entry_channel; },
    // lead: another agent leads the team; a member that becomes the lead swaps places with the old one.
    lead(s, v) {
      if (!v) return;
      const next = { ...s, ...L.setLead(s, v) };
      const problem = L.teamProblems({ ...next, channels: undefined })[0];
      if (problem) { setStatus(problem, "error"); return; }
      applyTeam(s, next);
    },
    agent(s, v) {
      if (v) s.agent = v; else delete s.agent;
      // The main agent is not listed again among the further agents.
      if (s.agents) { s.agents = s.agents.filter((ref) => ref !== v); if (!s.agents.length) delete s.agents; }
    },
    agents(s, refs) {
      const list = [...new Set(refs)].filter((ref) => ref && ref !== s.agent);
      if (list.length) s.agents = list; else delete s.agents;
    },
    question(s, v) { v = v.replace(/\s*\n\s*/g, " "); if (v) s.question = v; else delete s.question; }, // one sentence
    description(s, v) { if (v) s.description = v; else delete s.description; },
    activity(s, v) { if (v) s.activity = v; else delete s.activity; },
    timeout(s, v) { if (v) s.timeout = v; else delete s.timeout; },
    attempts(s, v) { const n = parseInt(v, 10); if (n >= 0) s.max_attempts = n + 1; else delete s.max_attempts; },
  };

  // podDefaults leaves a new dev pod without a repository, since adding one is optional;
  // when a repository is already set, it fills any missing default branches.
  function podDefaults(s) {
    if (!s.repository) return;
    if (!s.work_branch) s.work_branch = L.DEFAULT_WORK_BRANCH;
    const repo = state.repos.find((r) => r.name === s.repository);
    if (repo && !s.source_branch) s.source_branch = repo.defaultBranch;
  }

  // editRules changes the rules of a dev pod step; a step without rules stores none.
  function editRules(s, change) {
    const current = step(s.id);
    if (!current) return;
    const rules = change(Array.isArray(current.rules) ? [...current.rules] : []);
    if (rules.length) current.rules = rules; else delete current.rules;
    markDirty();
    refreshAfterEdit();
  }

  // rulesEditor is the small list editor of a dev pod's rules: each blocks a tool call of the
  // agent (by tool, path and content or command) and answers it with a message.
  function functionEditor(step) {
    if (!state.functionsLoaded) {
      state.functionsLoaded = true;
      fetch("/api/functions/functions").then((r) => (r.ok ? r.json() : [])).then((data) => {
        state.functionEntries = Array.isArray(data) ? data : (data.entries || []);
        renderInspector();
      }).catch(() => {});
    }
    const [curName = "", curVer = ""] = String(step.function || "").split("@");
    const entryNames = state.functionEntries.map((e) => e.name);
    if (curName && !entryNames.includes(curName)) entryNames.unshift(curName);
    const fnSel = h("select", {
      "aria-label": "Function",
      onchange: (e) => {
        const picked = e.target.value;
        if (!picked) { delete step.function; } else {
          const ent = state.functionEntries.find((x) => x.name === picked);
          const newest = ent?.latest || ent?.versions?.[ent.versions.length - 1] || "v1";
          step.function = `${picked}@${newest}`;
        }
        markDirty();
        renderCanvas();
        renderInspector();
      },
    },
      h("option", { value: "", selected: !curName }, "No function"),
      ...entryNames.map((n) => h("option", { value: n, selected: n === curName }, titleCase(n))),
    );

    const curEntry = state.functionEntries.find((x) => x.name === curName);
    const versions = [...(curEntry?.versions || [])].reverse();
    if (curVer && !versions.includes(curVer)) versions.unshift(curVer);
    const verSel = h("select", {
      "aria-label": "Function version",
      disabled: !curName,
      onchange: (e) => {
        step.function = `${curName}@${e.target.value}`;
        markDirty();
        renderCanvas();
        renderInspector();
      },
    }, ...versions.map((v, idx) => h("option", { value: v, selected: v === curVer }, idx === 0 && curEntry?.versions?.includes(v) ? `${v} (newest)` : v)));

    const openLink = curName && curVer
      ? h("a", { className: "inline-link", href: `#functions/${curName}/${curVer}`, title: "Opens this pinned function version in Functions" }, "Open function")
      : null;

    const paramsErr = h("div", { className: "field-error" });
    const paramsText = step.params && Object.keys(step.params).length ? JSON.stringify(step.params, null, 2) : "{}";
    const paramsArea = h("textarea", {
      className: "fn-mono-area",
      rows: 3,
      spellcheck: false,
      "aria-label": "Parameters JSON",
      oninput: (e) => {
        const raw = e.target.value.trim();
        if (!raw || raw === "{}") {
          delete step.params;
          paramsErr.textContent = "";
          markDirty();
          return;
        }
        try {
          const parsed = JSON.parse(raw);
          if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) {
            paramsErr.textContent = "Parameters must be a JSON object.";
            return;
          }
          step.params = parsed;
          paramsErr.textContent = "";
          markDirty();
        } catch (err) {
          paramsErr.textContent = `Invalid JSON: ${err.message}`;
        }
      },
    });
    paramsArea.value = paramsText;

    const sources = (step.depends_on && step.depends_on.length) ? step.depends_on : ["input"];
    const bindings = Array.isArray(step.files) ? step.files : [];
    const bindRows = bindings.map((fb, idx) => {
      const nameIn = h("input", {
        value: fb.name || "",
        placeholder: "report",
        "aria-label": "File name",
        oninput: (e) => { fb.name = e.target.value; markDirty(); },
      });
      const fromSel = h("select", {
        "aria-label": "From step",
        onchange: (e) => { fb.from = e.target.value; markDirty(); },
      }, ...sources.map((src) => h("option", { value: src, selected: fb.from === src }, src)));
      const ptrIn = h("input", {
        value: fb.pointer || "",
        placeholder: "/report/artifact_id",
        "aria-label": "JSON pointer",
        oninput: (e) => { fb.pointer = e.target.value; markDirty(); },
      });
      const rmBtn = h("button", {
        type: "button",
        className: "danger",
        onclick: () => {
          step.files.splice(idx, 1);
          if (!step.files.length) delete step.files;
          markDirty();
          renderInspector();
        },
      }, "Remove");
      return h("div", { className: "fn-binding-row" }, nameIn, fromSel, ptrIn, rmBtn);
    });
    const addBindBtn = h("button", {
      type: "button",
      onclick: () => {
        if (!Array.isArray(step.files)) step.files = [];
        step.files.push({ name: "report", from: sources[0], pointer: "/artifact_id" });
        markDirty();
        renderInspector();
      },
    }, "Add file binding");

    return h("div", { className: "fn-step-editor" },
      h("div", { className: "field-row" },
        h("div", { className: "field" }, h("label", {}, "Function"), fnSel),
        h("div", { className: "field" }, h("label", {}, "Version"), verSel),
        ...(openLink ? [openLink] : []),
      ),
      h("div", { className: "field-wide" },
        h("label", {}, "Parameters (JSON)"),
        paramsArea,
        paramsErr,
      ),
      h("div", { className: "field-wide" },
        h("div", { className: "fn-section-bar" }, h("label", {}, "File bindings"), addBindBtn),
        ...(bindRows.length ? bindRows : [h("div", { className: "muted" }, "No file bindings")]),
      ),
    );
  }

  function rulesEditor(s) {
    const rules = Array.isArray(s.rules) ? s.rules : [];
    const part = (i, key, label, control, tip, className = "") => {
      control.id = `inspector-rule-${i}-${key}`;
      control.dataset.field = `rule-${i}-${key}`; // focus returns here after a redraw; stepFields has no such field
      control.addEventListener("change", () => editRules(s, (list) => { if (list[i]) list[i] = L.ruleWith(list[i], key, control.value); return list; }));
      return h("div", { className: `field ${className}`.trim() }, h("label", { htmlFor: control.id, title: tip }, label), control);
    };
    const text = (value, placeholder) => h("input", { value: value ?? "", placeholder, autocomplete: "off", spellcheck: false });
    const add = iconButton("plus", "Add rule", () => editRules(s, (list) => [...list, { tool: L.RULE_TOOLS[0], message: "" }]));
    return h("div", { className: "field field-wide" },
      h("div", { className: "pod-rules-head" }, h("label", { id: "inspector-rules-label", title: "A rule blocks a tool call of the agent in the dev pod and answers it with its message" }, "Rules"), add),
      h("div", { className: "pod-rules", role: "group", "aria-labelledby": "inspector-rules-label" },
        rules.length ? rules.map((rule, i) => h("div", { className: "pod-rule", role: "group", "aria-label": `Rule ${i + 1}` },
          part(i, "tool", "Tool", h("select", {}, ...L.RULE_TOOLS.map((tool) => h("option", { value: tool, selected: tool === rule.tool }, tool))), "The tool call the rule blocks"),
          part(i, "path", "Path", text(rule.path, "Any path"), "A glob such as src/panel/**; the rule applies to files that match it"),
          part(i, "matches", "Matches", text(rule.matches, "Any content"), "A regular expression on the new content of the file, or on the command"),
          iconButton("close", `Remove rule ${i + 1}`, () => editRules(s, (list) => list.filter((_, at) => at !== i))),
          part(i, "message", "Message", text(rule.message, "Not set"), "What the agent is told: the rule, the reason and the fix", "pod-rule-message")))
          : h("p", { className: "none" }, "No rules")));
  }

  function editCheckouts(s, change) {
    const current = step(s.id);
    if (!current) return;
    withUndo("Changed", () => {
      const updated = change(Array.isArray(current.checkouts) ? structuredClone(current.checkouts) : []);
      if (updated === null) delete current.checkouts;
      else current.checkouts = updated;
      for (const key of ["repository", "source_branch", "source_commit", "work_branch", "read_only", "protected", "rules"]) delete current[key];
      markDirty(); refreshAfterEdit();
    });
  }

  function checkoutsEditor(s) {
    const checkouts = Array.isArray(s.checkouts) ? s.checkouts : null;
    if (!checkouts) {
      const start = () => editCheckouts(s, () => s.repository ? [{
        alias: s.id === "default" ? "source" : s.id, protected: s.protected, rules: s.rules, repository: s.repository, source_branch: s.source_branch || "", ...(s.source_commit ? { source_commit: s.source_commit } : {}),
        ...(s.work_branch ? { work_branch: s.work_branch } : {}), ...(s.read_only ? { read_only: true } : {}),
      }] : []);
      return h("div", { className: "field field-wide" }, h("button", { type: "button", onclick: start, title: "Uses separate repository folders in this dev pod" }, "Use multiple checkouts"));
    }
    const update = (i, key, value) => editCheckouts(s, (list) => {
      const entry = { ...(list[i] || {}) };
      if (key === "read_only") { if (value) entry.read_only = true; else delete entry.read_only; }
      else if (key === "protected") { const paths = L.linesOf(value); if (paths.length) entry.protected = paths; else delete entry.protected; }
      else if (value) entry[key] = value; else delete entry[key];
      if (key === "repository") {
        const repo = state.repos.find((item) => item.name === value);
        if (repo && !entry.source_branch) entry.source_branch = repo.defaultBranch;
        if (!entry.read_only && !entry.work_branch) entry.work_branch = L.DEFAULT_WORK_BRANCH;
      }
      list[i] = entry; return list;
    });
    const rows = checkouts.map((checkout, i) => {
      const text = (key, placeholder) => h("input", { value: checkout[key] || "", placeholder, spellcheck: false, onchange: (ev) => update(i, key, ev.target.value.trim()) });
      const repos = state.repos.map((repo) => repo.name);
      if (checkout.repository && !repos.includes(checkout.repository)) repos.unshift(checkout.repository);
      const repository = h("select", { onchange: (ev) => update(i, "repository", ev.target.value) }, h("option", { value: "" }, "No repository"), ...repos.map((name) => h("option", { value: name, selected: name === checkout.repository }, name)));
      const readOnly = h("input", { type: "checkbox", checked: checkout.read_only === true, onchange: (ev) => update(i, "read_only", ev.target.checked) });
      return h("div", { className: "pod-rule", role: "group", "aria-label": `Checkout ${i + 1}` },
        h("div", { className: "field" }, h("label", {}, "Alias"), text("alias", "ui")),
        h("div", { className: "field" }, h("label", {}, "Repository"), repository),
        h("div", { className: "field" }, h("label", {}, "Source branch"), text("source_branch", "main")),
        h("div", { className: "field" }, h("label", {}, "Source commit"), text("source_commit", "Latest")),
        h("div", { className: "field" }, h("label", {}, "Work branch"), text("work_branch", L.DEFAULT_WORK_BRANCH)),
        h("label", { title: "Checks out this repository without a writable work branch" }, readOnly, "Read-only"),
        h("label", { className: "field" }, "Protected paths", h("textarea", { className: "pod-lines", rows: 2, value: (checkout.protected || []).join("\n"), onchange: ev => update(i, "protected", ev.target.value) })) ,
        iconButton("close", `Remove checkout ${i + 1}`, () => editCheckouts(s, (list) => list.filter((_, at) => at !== i))));
    });
    return h("div", { className: "field field-wide" },
      h("div", { className: "pod-rules-head" }, h("label", {}, "Checkouts"), iconButton("plus", "Add checkout", () => editCheckouts(s, (list) => [...list, { alias: "", repository: "", source_branch: "", work_branch: L.DEFAULT_WORK_BRANCH }]))),
      h("div", { className: "pod-rules" }, ...(rows.length ? rows : [h("button", { type: "button", onclick: () => editCheckouts(s, () => null) }, "Use one repository")])));
  }

  // stepForm builds the inspector fields of a step.
  function stepForm(s) {
    const fid = (name) => `inspector-${name}`;
    const field = (label, name, control, short = false, tip = "") => {
      control.id = fid(name);
      control.dataset.field = name;
      return h("div", { className: `field${short ? " short" : ""}` }, h("label", { htmlFor: control.id, title: tip }, label), control);
    };
    const input = (value, props = {}) => h("input", { value: value ?? "", autocomplete: "off", ...props });
    const id = input(titleCase(s.id)); // shown like the tile name; saved as an ID
    const description = input(s.description, { id: fid("description"), dataset: { field: "description" }, "aria-describedby": fid("description-count") });
    const count = h("span", { id: fid("description-count"), className: "meta" }, `${Array.from(description.value).length}/64`);
    const showInherited = () => {
      description.placeholder = G.inheritedDescription(s);
      if (!description.placeholder && !s.description) G.loadDescriptions({ steps: [s] }).then(() => { description.placeholder = G.inheritedDescription(s); });
    };
    showInherited();
    description.oninput = () => {
      // HTML maxlength counts UTF-16 units. Count code points like the orchestrator.
      const chars = Array.from(description.value.replace(/[\r\n\v\f\u0085\u2028\u2029]/g, " "));
      const value = chars.slice(0, 64).join("");
      if (description.value !== value) description.value = value;
      count.textContent = `${Math.min(chars.length, 64)}/64`;
      stepFields.description(s, description.value.trim());
      if (!s.description) showInherited();
      markDirty();
      renderCanvas();
    };
    const activity = SPECIAL.includes(s.service) ? null : input(s.activity, { placeholder: "Process" });
    const service = input(s.service);
    service.setAttribute("list", "services");
    const agent = h("select");
    const refs = [...state.agentRefs];
    if (s.agent && !refs.includes(s.agent)) refs.unshift(s.agent);
    // A gate's question is a sentence: its box wraps and grows with it, so all of it shows.
    const question = s.service === "gate" ? h("textarea", { rows: 1, value: s.question ?? "" }) : null;
    agent.replaceChildren(h("option", { value: "" }, "No agent"), ...refs.map((r) => h("option", { value: r, selected: r === s.agent }, state.agentsLoaded && !state.agentRefs.includes(r) ? `${r} (missing)` : r)));
    // An interactive step's further agents: a compact multi-select like Policies on the Agents page.
    const more = s.service === "interactive" ? agentsPicker(s) : null;
    // A workflow step runs one version of one of the workflows that do not lead back to this one.
    // The step stores both as one reference, name@vN.
    let nested = null, nestedVersion = null;
    if (s.service === "workflow") {
      const pin = WorkflowRef.parse(s.workflow || "");
      const names = nestable();
      if (pin.name && !names.includes(pin.name)) names.unshift(pin.name);
      nested = h("select", {}, pin.name ? null : h("option", { value: "" }, "Not set"),
        ...names.map((n) => h("option", { value: n, selected: n === pin.name }, missingWorkflow(n) ? `${titleCase(n)} (missing)` : titleCase(n))));
      if (pin.name) {
        const options = L.versionOptions(stored().find((w) => w.name === pin.name)?.versions, pin.version);
        const chosen = pin.version || newestOf(pin.name); // a reference without a version runs the newest
        nestedVersion = h("select", {}, ...options.map((o) => h("option", { value: String(o.version), selected: o.version === chosen }, o.label)));
      }
    }
    // A team's lead is one of the agents; its other members are chosen like an interactive step's agents.
    let lead = null;
    const humanCheck = s.service === "team" ? h("input", { type: "checkbox", checked: s.human === true }) : null;
    if (s.service === "team") {
      lead = h("select", {}, s.agent ? null : h("option", { value: "" }, "No agent"),
        ...refs.map((r) => h("option", { value: r, selected: r === s.agent }, state.agentsLoaded && !state.agentRefs.includes(r) ? `${r} (missing)` : r)));
    }
    // Keep an invalid target visible so the operator can correct it.
    let onReject = null;
    if (L.supportsBackEdge(s) && (!s.allow_failure || s.on_reject)) {
      const targets = L.rejectTargets(workflow(), s);
      const listed = s.on_reject && !targets.includes(s.on_reject) ? [s.on_reject, ...targets] : targets;
      onReject = h("select", {}, s.service === "command" ? h("option", { value: "" }, "Fail the run") : h("option", { value: "" }, "Nobody: a rejection ends the run"),
        ...listed.map((t) => h("option", { value: t, selected: t === s.on_reject }, targets.includes(t) ? titleCase(t) : `${titleCase(t)} (not allowed)`)));
    }
    // A dev pod step optionally clones one of the repositories of the Connectors page.
    let repository = null;
    if (s.service === "devpod") {
      const names = state.repos.map((r) => r.name);
      if (!names.includes("{event.repository}")) names.push("{event.repository}");
      if (s.repository && !names.includes(s.repository)) names.unshift(s.repository);
      repository = h("select", { title: state.reposError || undefined }, h("option", { value: "", selected: !s.repository }, "No repository"),
        ...names.map((n) => h("option", { value: n, selected: n === s.repository },
          n === "{event.repository}" ? "From triggering event ({event.repository})" : (state.reposLoaded && !state.repos.some((r) => r.name === n) ? `${n} (missing)` : n))));
    }
    const readOnlyPod = s.service === "devpod" ? h("input", { type: "checkbox", checked: s.read_only === true }) : null;
    const stopOnExitPod = s.service === "devpod" ? h("input", { type: "checkbox", checked: s.stop_on_exit === true }) : null;
    const showBranches = !!(s.repository || s.source_branch || s.source_commit || s.work_branch);
    let podTimeout = null;
    let podTimeoutMode = null;
    if (s.service === "devpod") {
      const selectedRepo = state.repos.find((r) => r.name === s.repository);
      const defaultSeconds = selectedRepo?.timeoutSeconds || state.podDefaults?.timeoutSeconds || 0;
      const defaultMode = selectedRepo?.timeoutMode || state.podDefaults?.timeoutMode || "";
      const timeoutValue = s.timeout_seconds === undefined || s.timeout_seconds === null || s.timeout_seconds === ""
        ? "" : s.timeout_seconds > 0 ? String(ConnectorsLogic.minutesFromSeconds(s.timeout_seconds)) : String(s.timeout_seconds);
      const timeoutInput = input(timeoutValue, {
        placeholder: defaultSeconds > 0 ? String(ConnectorsLogic.minutesFromSeconds(defaultSeconds)) : "",
        inputMode: "numeric", size: 4, maxLength: 5,
      });
      timeoutInput.id = fid("timeout_seconds");
      timeoutInput.dataset.field = "timeout_seconds";
      podTimeout = h("div", { className: "field short" },
        h("label", { htmlFor: timeoutInput.id, title: "Minutes before the dev pod automatically shuts down; saved in seconds" }, "Timeout"),
        h("div", { className: "row unit-row" }, timeoutInput, h("span", { className: "unit", "aria-hidden": "true" }, "min")));
      podTimeoutMode = h("select", {},
        h("option", { value: "", selected: !s.timeout_mode }, defaultMode ? `Default (${ConnectorsLogic.timeoutModeWord(defaultMode)})` : "Default"),
        ...ConnectorsLogic.TIMEOUT_MODES.map(([value, label]) => h("option", { value, selected: value === s.timeout_mode }, label)));
    }
    // A command is one line of shell: its box wraps and grows with it, like a gate's question.
    const command = s.service === "command" ? h("textarea", { rows: 1, className: "code", value: s.command ?? "", placeholder: "Not set", spellcheck: false }) : null;
    const allowFailure = s.service === "command" ? h("input", { type: "checkbox", checked: s.allow_failure === true, disabled: !!s.on_reject && !s.allow_failure }) : null;
    const runInput = s.service === "command" ? h("input", { type: "checkbox", checked: s.run_input === true }) : null;
    const protectedPaths = s.service === "devpod" && !s.checkouts ? h("textarea", { rows: 2, className: "pod-lines", value: (s.protected || []).join("\n"), placeholder: "No protected paths", spellcheck: false }) : null;
    const podEntries = L.podCandidates(workflow(), s).filter((entry) => !entry.stopped);
    const podAliases = podEntries.map((entry) => entry.alias);
    const podSelector = ["agent", "interactive", "team", "workflow", "route"].includes(s.service) && podAliases.length
      ? input(Array.isArray(s.pods) ? s.pods.join(", ") : "", { placeholder: Array.isArray(s.pods) ? "No access" : podAliases.length === 1 ? `Inherited (${podAliases[0]})` : "Select aliases", spellcheck: false }) : null;
    const targetPod = s.service === "command" || s.service === "devpod-stop" ? h("select", {},
      h("option", { value: "", selected: !s.pod_alias }, podAliases.length === 1 ? `Inherited (${podAliases[0]})` : "Not selected"),
      ...podAliases.map((alias) => h("option", { value: alias, selected: alias === s.pod_alias }, titleCase(alias)))) : null;
    const selectedPod = podEntries.find((entry) => entry.alias === s.pod_alias) || (podEntries.length === 1 ? podEntries[0] : null);
    const checkoutAliases = (selectedPod?.pod?.checkouts || []).map((checkout) => checkout.alias);
    const checkoutSelector = s.service === "command" && checkoutAliases.length ? h("select", {},
      h("option", { value: "", selected: !s.checkout }, checkoutAliases.length === 1 ? `Inherited (${checkoutAliases[0]})` : "Not selected"),
      ...checkoutAliases.map((alias) => h("option", { value: alias, selected: alias === s.checkout }, alias))) : null;
    const memberPodFields = s.service === "team" && podAliases.length > 1 ? L.teamMembers(s).filter(member => member.kind !== "human").map((member) => {
      const control = input(Array.isArray(s.member_pods?.[member.name]) ? s.member_pods[member.name].join(", ") : "", { placeholder: "No access", spellcheck: false });
      control.dataset.memberPods = member.name;
      return field(`${titleCase(member.name)} pods`, `member-pods-${member.name}`, control, false, `The dev pod aliases ${member.name} may use`);
    }) : [];
    // A merge or batch shows its sources (changed by drawing arrows, as for every step) and its
    // parameters: plain digit fields whose placeholder is the default.
    const node = L.isNode(s);
    let sources = null;
    if (node) {
      const names = (s.depends_on || []).map(titleCase);
      const list = h("div", { className: `node-sources${names.length ? "" : " none"}`, role: "group", "aria-labelledby": fid("sources-label") }, names.length ? names.join(", ") : "No sources");
      sources = h("div", { className: "field" },
        h("label", { id: fid("sources-label"), title: s.service === "merge"
          ? "The steps whose results the merge waits for, forwarded in this order; an arrow drawn onto the node adds one, a click on an arrow removes it"
          : "The steps whose results the batch collects; an arrow drawn onto the node adds one, a click on an arrow removes it" }, "Sources"), list);
    }
    const digits = (name, placeholder) => input(s[name] ?? "", { placeholder, inputMode: "numeric", size: 4, maxLength: 6 });
    // Input timeout is in seconds; the unit shows beside the field.
    const seconds = (control) => h("div", { className: "row unit-row" }, control, h("span", { className: "unit", "aria-hidden": "true" }, "s"));
    const timeoutField = (tip) => {
      const control = digits("input_timeout", String(state.editorDefaults.input_timeout));
      control.id = fid("input_timeout");
      control.dataset.field = "input_timeout";
      return h("div", { className: "field short" }, h("label", { htmlFor: control.id, title: tip }, "Input timeout"), seconds(control));
    };
    const form = h("div", { className: "step-form" },
      h("div", { className: "field-row" }, field("Node ID", "id", id)),
      h("div", { className: "field" },
        h("div", { className: "row" }, h("label", { htmlFor: description.id }, "Description"), count), description),
      h("div", { className: "field-row" },
        sources,
        nested ? field("Workflow", "workflow", nested, false, "The workflow this step runs; its final output is the output of this step") : null,
        nestedVersion ? field("Version", "workflow_version", nestedVersion, false, "The version of that workflow this step runs; it stays the same when the workflow gets newer versions") : null,
        lead ? field("Lead agent", "lead", lead, false, "The agent that receives the task, instructs the members, and finishes the team") : null,
        lead ? field("Agents", "team-agents", membersPicker(s, "agents"), false, "Further agents in the team") : null,
        lead ? field("Workflows", "team-workflows", membersPicker(s, "workflows"), false, "Workflows in the team; a message to one starts it and its output is the reply") : null,
        s.service === "agent" ? field("Agent", "agent", agent) : null,
        s.service === "interactive" ? field("Main agent", "agent", agent, false, "The agent the first chat tab opens with") : null,
        more ? field("Agents", "agents", more, false, "Further agents a new chat tab can be opened with") : null,
        podSelector ? field("Dev pods", "pods", podSelector, false, "The ordered upstream dev pod aliases this step may use; an empty saved value grants no dev pods") : null,
        ...memberPodFields,
        targetPod ? field("Dev pod", "pod_alias", targetPod, false, "The one upstream dev pod this step targets") : null,
        checkoutSelector ? field("Checkout", "checkout", checkoutSelector, false, "The one repository checkout this command runs in") : null,
        activity ? field("Activity", "activity", activity) : null,
        repository && !s.checkouts ? field("Repository", "repository", repository, false, "Optional Git repository the dev pod clones, one of those on the Connectors page") : null,
        repository && showBranches ? field("Source branch", "source_branch", input(s.source_branch, { placeholder: "Not set", spellcheck: false }), false, "The branch the work starts from") : null,
        repository && showBranches ? field("Source commit", "source_commit", input(s.source_commit, { placeholder: "Latest", spellcheck: false }), false, "Optional commit hash on the source branch to base the work branch on") : null,
        repository && showBranches ? field("Work branch", "work_branch", input(s.work_branch, { placeholder: L.DEFAULT_WORK_BRANCH, spellcheck: false }), false, "The branch the agents commit to, never the source or the default branch; {trace_id} stands for the full trace ID") : null,
        repository && !s.checkouts && readOnlyPod ? h("div", { className: "field check-field" },
          h("label", { htmlFor: fid("read_only"), title: "Ticked, checks out the source branch or pull request read-only without creating or pushing a work branch" }, readOnlyPod, "Read-only")) : null,
        repository ? field("Name", "name", input(s.name, { placeholder: "No name", spellcheck: false }), false, "A later run with the same repository and name continues in the live dev pod of that name; without a name every run gets a new dev pod") : null,
        podTimeout,
        podTimeoutMode ? field("Timeout mode", "timeout_mode", podTimeoutMode, false, "When the pod timeout starts counting: since the last agent tool call or since the pod started") : null,
        stopOnExitPod ? h("div", { className: "field check-field" },
          h("label", { htmlFor: fid("stop_on_exit"), title: "Delete the dev pod automatically when the run finishes, cancels, or stops" }, stopOnExitPod, "Stop pod on exit")) : null,
        field("Service", "service", service, false, "agent runs an agent; gate waits for a person; interactive opens a chat session with its agents; route starts the workflow named in the route field of its input; workflow runs another workflow; team lets a lead agent and its members work together; merge waits for a result from every source and forwards them together; batch collects results and forwards them together once it holds its size; devpod starts a dev pod, optionally with a clone of a repository on a work branch; command runs one command in the dev pod without a model; devpod-stop deletes the dev pod; any other name is a Temporal task queue"),
        s.service === "merge" ? h("div", { className: "field-pair" },
          field("Capacity", "capacity", digits("capacity", String(state.editorDefaults.capacity)), true, "How many entries may wait for a missing source at the same time; one more fails the run"),
          timeoutField("Seconds an entry may wait for its missing sources, counted from its first result; after that the run fails")) : null,
        s.service === "batch" ? h("div", { className: "field-pair" },
          field("Size", "size", digits("size", "Not set"), true, "How many results the batch collects before it forwards them together"),
          timeoutField("Seconds after the last result until a batch that is not full is forwarded anyway")) : null,
        command && onReject ? field("On failure", "on_reject", onReject, false, "Send the output of a nonzero exit back to the preceding agent and run the command again") : null,
        question && onReject ? field("Rejections go to", "on_reject", onReject, false, "The earlier step that receives a rejection with its reason and runs again, with the steps between it and the gate; the gate then opens again. A team gets the reason as a message to its lead") : null,
        onReject && s.on_reject ? field("Max rejections", "max_rejections", digits("max_rejections", String(state.editorDefaults.max_rejections)), true, command ? "How many times a failed command can send its output back before the run fails" : "How many rejections go back; one more ends the run as rejected") : null,
        // A command runs for at most 10 minutes; a failing one fails the run unless it may fail.
        command ? field("Timeout", "timeout", input(s.timeout, { placeholder: state.editorDefaults.command_timeout, size: 4, maxLength: 6 }), true, `How long the command may run, up to ${state.editorDefaults.max_command_timeout}`) : null,
        allowFailure ? h("div", { className: "field check-field" },
          h("label", { htmlFor: fid("allow_failure"), title: s.on_reject ? "Remove the back edge to allow failure" : "Continue the run even when the command exits with a nonzero code" }, allowFailure, "Allow failure")) : null,
        runInput ? h("div", { className: "field check-field" },
          h("label", { htmlFor: fid("run_input"), title: "Ticked, the command receives the run input on its standard input, byte for byte" }, runInput, "Run input")) : null,
        // Timeout and Retries stay together at the right, also when the row wraps. Gates and routes
        // run no activity, so neither would do anything there.
        s.service === "team" ? h("div", { className: "field-pair" },
          field("Timeout", "timeout", input(s.timeout, { placeholder: state.editorDefaults.turn_timeout, size: 4, maxLength: 6 }), true, "How long one turn of a member may take, such as 5m or 15m"),
          field("Max turns", "max_turns", input(s.max_turns ?? "", { placeholder: String(state.editorDefaults.max_turns), size: 4, maxLength: 4, inputMode: "numeric" }), true, "How many turns the members may take together before the team fails")) : null,
        humanCheck ? h("div", { className: "field check-field" },
          h("label", { htmlFor: fid("human"), title: "Ticked, adds human as a participant in Human > Chats" }, humanCheck, "Human")) : null,
        s.service === "team" && (s.human || s.entry_channel) ? field("Entry channel", "entry_channel", input(s.entry_channel, { placeholder: "Lead default", spellcheck: false }), false, "Optional channel receiving initial task inputs") : null,
        s.service === "gate" || s.service === "route" || s.service === "interactive" || s.service === "workflow" || s.service === "team" || node || L.isPodKind(s) ? null : h("div", { className: "field-pair" },
          s.service === "agent" ? null : field("Timeout", "timeout", input(s.timeout, { placeholder: "10m", size: 4, maxLength: 6 }), true, "How long one attempt may take, such as 30s or 10m"),
          field("Retries", "attempts", input(s.max_attempts ? s.max_attempts - 1 : "", { type: "number", min: 0, max: 99, placeholder: "0" }), true, "How often a failed attempt is retried"))),
      // A gate's question gets its own full-width row.
      question ? field("Question", "question", question) : null,
      // A command gets its own full-width row, like a question; so do a dev pod's protected paths and rules.
      command ? field("Command", "command", command, false, "The command the step runs in the dev pod, in /workspace; its exit code decides the step") : null,
      protectedPaths ? h("div", { className: "field-wide" }, field("Protected paths", "protected", protectedPaths, false, "Files and folders the agent cannot change, one glob per line, such as tests/** or verify.sh")) : null,
      s.service === "devpod" ? checkoutsEditor(s) : null,
      s.service === "devpod" && !s.checkouts ? rulesEditor(s) : null,
      s.service === "function" ? functionEditor(s) : null);
    if (allowFailure) { allowFailure.id = fid("allow_failure"); allowFailure.dataset.field = "allow_failure"; }
    if (runInput) { runInput.id = fid("run_input"); runInput.dataset.field = "run_input"; }
    if (readOnlyPod) { readOnlyPod.id = fid("read_only"); readOnlyPod.dataset.field = "read_only"; }
    if (stopOnExitPod) { stopOnExitPod.id = fid("stop_on_exit"); stopOnExitPod.dataset.field = "stop_on_exit"; }
    if (humanCheck) { humanCheck.id = fid("human"); humanCheck.dataset.field = "human"; }
    // Name fields are as wide as their text, also while typing.
    const one = question || command; // the one sentence or line that wraps and grows
    const fitted = [id, agent, activity, service, nested, nestedVersion, lead, onReject, repository, podTimeoutMode, ...["source_branch", "source_commit", "work_branch", "name"].map((name) => form.querySelector(`[data-field="${name}"]`))].filter(Boolean);
    const grow = (el) => { el.style.height = "auto"; el.style.height = `${el.scrollHeight + 2}px`; };
    requestAnimationFrame(() => { for (const el of fitted) if (el.isConnected) fitWidth(el); if (one?.isConnected) grow(one); });
    form.addEventListener("input", (ev) => { if (fitted.includes(ev.target)) fitWidth(ev.target); if (ev.target === one) grow(one); });
    form.addEventListener("keydown", (ev) => {
      if (ev.key !== "Enter") return;
      if (ev.target === one) ev.preventDefault(); // the question stays one paragraph; Enter finishes it like the other fields
      if (ev.target.tagName === "INPUT" || ev.target === one) ev.target.blur();
    });
    form.addEventListener("change", (ev) => {
      if (ev.target.dataset.memberPods) {
        const current = step(s.id);
        if (!current) return;
        withUndo("Changed", () => {
          current.member_pods ||= {};
          current.member_pods[ev.target.dataset.memberPods] = String(ev.target.value || "").split(",").map(alias => alias.trim()).filter(Boolean);
          markDirty(); refreshAfterEdit();
        });
        return;
      }
      const name = ev.target.dataset.field;
      const current = step(s.id);
      if (!name || !current || !stepFields[name]) return;
      const edit = () => {
        stepFields[name](current, ev.target.type === "checkbox" ? ev.target.checked : ev.target.value.trim());
        markDirty();
        refreshAfterEdit();
      };
      if (["pods", "pod_alias", "checkout"].includes(name)) withUndo("Changed", edit);
      else edit();
    });
    return form;
  }

  // agentsPicker is the trigger of the further-agents choice: it names how many are chosen and
  // opens a list of every agent version with checkboxes; Apply stores the choice.
  function agentsPicker(s) {
    const chosen = (s.agents || []).filter((ref) => ref !== s.agent);
    const gone = (ref) => state.agentsLoaded && !state.agentRefs.includes(ref);
    const trigger = h("button", { type: "button", className: "multi-select-trigger", "aria-haspopup": "dialog" },
      chosen.length ? `${chosen.length} agent${chosen.length === 1 ? "" : "s"} selected` : "No agents");
    if (chosen.length) trigger.title = chosen.map((ref) => (gone(ref) ? `${ref} (missing)` : ref)).join("\n");
    trigger.onclick = () => {
      const selected = new Set(chosen);
      const refs = [...new Set([...chosen, ...state.agentRefs])].filter((ref) => ref !== s.agent);
      const apply = h("button", { type: "button", className: "primary" }, "Apply");
      const cancel = h("button", { type: "button" }, "Cancel");
      const list = h("div", { className: "agent-tool-picker-list", role: "group", "aria-label": "Agents" }, ...refs.map((ref) => {
        const check = h("input", { type: "checkbox", value: ref, checked: selected.has(ref) });
        check.addEventListener("change", () => { if (check.checked) selected.add(ref); else selected.delete(ref); });
        return h("label", { className: "agent-tool-picker-item" }, check, h("span", { className: "agent-tool-picker-name" }, gone(ref) ? `${ref} (missing)` : ref));
      }));
      const popover = openPopover(trigger, h("div", {},
        h("div", { className: "agent-policy-popover-list" }, refs.length ? list : h("p", { className: "agent-tool-picker-status", role: "status" }, "No other agents")),
        h("div", { className: "picker-actions" }, cancel, apply)));
      cancel.onclick = () => popover.close();
      apply.onclick = () => {
        popover.close();
        const current = step(s.id);
        if (!current) return;
        stepFields.agents(current, refs.filter((ref) => selected.has(ref)));
        markDirty();
        refreshAfterEdit();
      };
    };
    return trigger;
  }

  // ---- Team and workflow nodes ----

  // applyTeam stores a team's lead and members and drops the channels of members that left.
  function applyTeam(s, next) {
    for (const key of ["agent", "agents", "workflows"]) {
      const value = next[key];
      if (Array.isArray(value) ? value.length : value) s[key] = value; else delete s[key];
    }
    const channels = L.pruneChannels(s);
    if (channels) s.channels = channels; else delete s.channels;
    // A member that left takes its place in the panel with it.
    if (s.member_positions) {
      const names = new Set(L.teamMembers(s).map((m) => m.name));
      for (const name of Object.keys(s.member_positions)) if (!names.has(name)) delete s.member_positions[name];
      if (!Object.keys(s.member_positions).length) delete s.member_positions;
    }
  }

  // membersPicker chooses a team's further agents or its workflows, like agentsPicker. A choice
  // that would give two members the same name is refused and stays open.
  function membersPicker(s, key) {
    const agents = key === "agents";
    const noun = agents ? "agent" : "workflow";
    const chosen = (s[key] || []).filter((ref) => !agents || ref !== s.agent);
    const gone = (ref) => (agents ? state.agentsLoaded && !state.agentRefs.includes(ref) : missingWorkflow(ref));
    const label = (ref) => `${agents ? ref : refLabel(ref)}${gone(ref) ? " (missing)" : ""}`;
    const trigger = h("button", { type: "button", className: "multi-select-trigger", "aria-haspopup": "dialog" },
      chosen.length ? `${chosen.length} ${noun}${chosen.length === 1 ? "" : "s"} selected` : `No ${noun}s`);
    if (chosen.length) trigger.title = chosen.map(label).join("\n");
    trigger.onclick = () => {
      const selected = new Set(chosen);
      // Workflows are offered pinned to their newest version; a chosen one keeps the version it has.
      const offered = agents ? state.agentRefs.filter((ref) => ref !== s.agent)
        : nestable().filter((name) => !chosen.some((ref) => WorkflowRef.nameOf(ref) === name)).map(pinNewest);
      const refs = [...new Set([...chosen, ...offered])];
      const apply = h("button", { type: "button", className: "primary" }, "Apply");
      const cancel = h("button", { type: "button" }, "Cancel");
      const list = h("div", { className: "agent-tool-picker-list", role: "group", "aria-label": agents ? "Agents" : "Workflows" }, ...refs.map((ref) => {
        const check = h("input", { type: "checkbox", value: ref, checked: selected.has(ref) });
        check.addEventListener("change", () => { if (check.checked) selected.add(ref); else selected.delete(ref); });
        return h("label", { className: "agent-tool-picker-item" }, check, h("span", { className: "agent-tool-picker-name" }, label(ref)));
      }));
      const popover = openPopover(trigger, h("div", {},
        h("div", { className: "agent-policy-popover-list" }, refs.length ? list : h("p", { className: "agent-tool-picker-status", role: "status" }, `No other ${noun}s`)),
        h("div", { className: "picker-actions" }, cancel, apply)));
      cancel.onclick = () => popover.close();
      apply.onclick = () => {
        const current = step(s.id);
        if (!current) { popover.close(); return; }
        const next = { ...current, [key]: refs.filter((ref) => selected.has(ref)) };
        const problem = L.teamProblems({ ...next, channels: undefined })[0];
        if (problem) { setStatus(problem, "error"); return; }
        popover.close();
        applyTeam(current, next);
        markDirty();
        refreshAfterEdit();
      };
    };
    return trigger;
  }

  // The canvas picks channel endpoints. The inspector remembers the member viewed in each team.
  const inspectedMembers = new WeakMap();
  let teamPick = null; // { step, name }
  let justDragged = false; // set for the click that ends a drag of a member tile
  // After editing the team, focus returns to the panel last used.
  let teamHost = "inspector";
  const focusMember = (name) => [...$(teamHost).querySelectorAll(".team-member")].find((b) => b.dataset.member === name)?.focus();
  const renderTeams = () => { renderInspector(); if (state.teamOpen) renderCanvas(); };

  // teamPanel shows a team's members as tiles on a ring, the lead at the top, with the channels
  // as lines between them. Dashed lines are the default: the lead has a channel to every member.
  function teamPanel(s, { inspect = false } = {}) {
    const members = L.teamMembers(s);
    const { pairs, isDefault } = L.teamChannels(s);
    const { at, height } = L.teamPlacement(s, members);
    const segments = []; // { a, b, els }: the lines of a channel, moved along while a member is dragged
    if (teamPick && (teamPick.step !== s.id || !at.has(teamPick.name))) teamPick = null;
    const picked = inspect ? members.find((m) => m.ref === inspectedMembers.get(s))
      : teamPick && members.find((m) => m.name === teamPick.name);
    const definition = inspect ? h("div", { className: "team-member-definition" }) : null;
    const showMemberDefinition = (m) => {
      if (!m) { definition.replaceChildren(); return; }
      const card = m.kind === "agent" ? agentCard(m.ref) : nestedCard({ workflow: m.ref });
      definition.replaceChildren(h("h3", { className: "section-title" }, m.ref), ...(card ? [card] : []));
    };
    const inspectMember = (m) => {
      if (m) inspectedMembers.set(s, m.ref); else inspectedMembers.delete(s);
      for (const tile of tiles) {
        const selected = tile.dataset.member === m?.name;
        tile.classList.toggle("picked", selected);
        tile.setAttribute("aria-pressed", String(selected));
      }
      showMemberDefinition(m);
    };
    const edit = (change, undoWord = "") => {
      const run = () => {
        const current = step(s.id);
        if (!current) return;
        change(current);
        markDirty();
        render();
      };
      if (undoWord) withUndo(undoWord, run); else run();
    };
    const setChannels = (current, channels) => { if (channels) current.channels = channels; else delete current.channels; };
    const toggle = (a, b) => {
      const exists = pairs.some(([x, y]) => L.channelId(x, y) === L.channelId(a, b));
      teamPick = null;
      const problem = !exists && L.channelProblem(s, a, b);
      if (problem) { renderTeams(); setStatus(problem, "error"); focusMember(b); return; }
      edit((current) => setChannels(current, L.toggleChannel(current, a, b)), exists ? "Removed" : "");
      focusMember(b);
    };
    const makeLead = (m) => { teamPick = null; edit((current) => applyTeam(current, { ...current, ...L.setLead(current, m.ref) })); focusMember(m.name); };
    const remove = (m) => { teamPick = null; edit((current) => (m.kind === "human" ? (delete current.human, delete current.entry_channel, applyTeam(current, current)) : applyTeam(current, { ...current, ...L.removeMember(current, m.name) })), "Removed"); };
    const leadBlocker = (m) => (m.lead ? "Leads the team already" : m.kind === "workflow" ? "A workflow cannot lead a team" : m.kind === "human" ? "Human cannot lead a team" : "");
    const removeBlocker = (m) => (m.lead ? "A team needs its lead agent; Lead agent replaces it" : "");

    const lines = el("svg", { class: "team-lines", width: "100%", height, "aria-hidden": "true" });
    const tips = []; // { from, to, line }: an arrow tip on the line from one member, at the tile of the other
    const tip = el("marker", { id: "team-arrow", viewBox: "0 0 10 10", refX: 9, refY: 5, markerWidth: 7, markerHeight: 7, orient: "auto" }, el("defs", {}, lines));
    el("path", { d: "M0,0 L10,5 L0,10 z", class: "team-channel-tip" }, tip);
    for (const pair of pairs) {
      const [a, b] = pair;
      const p = at.get(a), q = at.get(b);
      if (!p || !q) continue; // named in teamProblems below
      const sender = L.channelSender(pair);
      const says = sender ? `from ${a} to ${b} only` : `between ${a} and ${b}, both directions`;
      const g = el("g", {}, lines);
      el("title", {}, g).textContent = `${isDefault ? "Default channel" : "Channel"} ${says}; a click removes it, a right-click changes its direction`;
      const ends = { x1: `${p.x}%`, y1: p.y, x2: `${q.x}%`, y2: q.y };
      segments.push({ a, b, els: [el("line", { ...ends, class: "team-channel-hit" }, g), el("line", { ...ends, class: `team-channel${isDefault ? " default" : ""}` }, g)] });
      // An arrow tip touches the tile of each member that receives on the channel: the receiver of a
      // one-way channel, both members otherwise. placeTips sets it where the line meets that tile.
      const arrow = (from, to) => tips.push({ from, to, line: el("line", { class: "team-channel team-channel-arrow", "marker-end": "url(#team-arrow)", visibility: "hidden" }, g) });
      arrow(a, b);
      if (!sender) arrow(b, a);
      const removeChannel = () => { teamPick = null; edit((current) => setChannels(current, L.toggleChannel(current, a, b)), "Removed"); };
      const direct = (from) => { teamPick = null; edit((current) => setChannels(current, L.setChannelDirection(current, a, b, from))); };
      g.addEventListener("click", removeChannel);
      g.addEventListener("contextmenu", (ev) => openMenu(ev, [
        ["Both directions", () => direct(""), "", sender ? `${a} and ${b} both send` : "The channel's direction now", !sender],
        [`${a} → ${b} only`, () => direct(a), "", sender ? "The channel's direction now" : `Only ${a} sends; ${b} cannot answer on this channel`, !!sender],
        [`${b} → ${a} only`, () => direct(b), "", `Only ${b} sends; ${a} cannot answer on this channel`],
        "-",
        ["Remove channel", removeChannel, "danger", `Removes the channel between ${a} and ${b}`],
      ]));
    }

    const tiles = members.map((m, i) => {
      const gone = m.kind === "agent" ? state.agentsLoaded && !state.agentRefs.includes(m.ref) : m.kind === "workflow" ? missingWorkflow(m.ref) : false;
      // A workflow member is named by its workflow; its second line names the pinned version.
      const word = gone ? "Missing" : m.lead ? "Lead" : m.kind === "human" ? "Human" : m.kind === "workflow" ? `Workflow ${L.versionWord(m.ref)}`.trim() : "";
      const newer = m.kind === "workflow" && !gone ? pinNewest(WorkflowRef.nameOf(m.ref)) : "";
      const on = picked === m;
      const tile = h("button", {
        type: "button", className: `team-member${on ? " picked" : ""}${m.lead ? " lead" : ""}${m.kind === "workflow" ? " workflow" : ""}${gone ? " missing" : ""}`,
        "aria-pressed": String(on), dataset: { member: m.name },
        "aria-label": `${m.name}${word ? `, ${word.toLowerCase()}` : ""}`,
        title: inspect ? `Show the definition of ${m.ref}` : L.memberTip(m, picked, pairs),
        style: `left:${at.get(m.name).x}%;top:${at.get(m.name).y}px`,
      }, h("span", { className: "team-member-name" }, m.name), word ? h("span", { className: "team-member-kind" }, word) : null);
      tile.addEventListener("focusin", () => { teamHost = tile.closest("#team-canvas") ? "team-canvas" : "inspector"; });
      // The port under the tile: a drag from it onto another member draws a channel between the two.
      const port = h("span", { className: "team-port", title: `Draws a channel from ${m.name} when dragged onto another member` });
      tile.append(port);
      let draft = null; // the line that follows the pointer while a channel is drawn
      const pointAt = (ev) => { const box = lines.getBoundingClientRect(); return { x: ev.clientX - box.left, y: ev.clientY - box.top }; };
      port.addEventListener("pointerdown", (ev) => {
        if (ev.button !== 0) return;
        ev.stopPropagation(); // the tile does not move
        port.setPointerCapture?.(ev.pointerId);
        const box = lines.getBoundingClientRect(), r = tile.getBoundingClientRect(), p = pointAt(ev);
        draft = el("line", { class: "team-channel team-channel-draft", x1: r.left + r.width / 2 - box.left, y1: r.bottom - box.top, x2: p.x, y2: p.y }, lines);
      });
      port.addEventListener("pointermove", (ev) => {
        if (!draft) return;
        const p = pointAt(ev);
        draft.setAttribute("x2", p.x);
        draft.setAttribute("y2", p.y);
      });
      const endDraft = (ev, add) => {
        if (!draft) return;
        draft.remove();
        draft = null;
        if (!add) return;
        const target = document.elementFromPoint(ev.clientX, ev.clientY)?.closest(".team-member");
        const to = target && target.parentElement === tile.parentElement ? target.dataset.member : "";
        if (!to || to === m.name) return;
        if (pairs.some(([x, y]) => L.channelId(x, y) === L.channelId(m.name, to))) { setStatus(`${m.name} and ${to} have a channel already`); return; }
        toggle(m.name, to);
      };
      port.addEventListener("pointerup", (ev) => endDraft(ev, true));
      port.addEventListener("pointercancel", (ev) => endDraft(ev, false));
      port.addEventListener("click", (ev) => ev.stopPropagation()); // a click on the port picks nothing
      // A drag moves the member; the tile and its channel lines follow, and the place is stored on release.
      let move = null; // { x, y, dragged, pos }
      tile.addEventListener("pointerdown", (ev) => { if (ev.button === 0) { move = { x: ev.clientX, y: ev.clientY, dragged: false, pos: null }; tile.setPointerCapture?.(ev.pointerId); } });
      tile.addEventListener("pointermove", (ev) => {
        if (!move || (!move.dragged && Math.hypot(ev.clientX - move.x, ev.clientY - move.y) < 5)) return;
        const box = tile.parentElement.getBoundingClientRect();
        if (!box.width) return;
        move.dragged = true;
        const half = (tile.offsetWidth / 2 / box.width) * 100;
        move.pos = {
          x: Math.round(Math.min(100 - half, Math.max(half, ((ev.clientX - box.left) / box.width) * 100)) * 100) / 100,
          y: Math.round(Math.min(height + 96, Math.max(L.MEMBER_H / 2 + 4, ev.clientY - box.top))),
        };
        tile.style.left = `${move.pos.x}%`;
        tile.style.top = `${move.pos.y}px`;
        for (const { a, b, els } of segments) {
          for (const line of els) {
            if (a === m.name) { line.setAttribute("x1", `${move.pos.x}%`); line.setAttribute("y1", move.pos.y); }
            if (b === m.name) { line.setAttribute("x2", `${move.pos.x}%`); line.setAttribute("y2", move.pos.y); }
          }
        }
        placeTips();
      });
      const drop = () => {
        const done = move;
        move = null;
        if (!done?.dragged || !done.pos) return;
        justDragged = true; // the click that ends a drag does not pick the member
        setTimeout(() => { justDragged = false; });
        edit((current) => { current.member_positions = { ...(current.member_positions || {}), [m.name]: done.pos }; });
        savePositions();
      };
      tile.addEventListener("pointerup", drop);
      tile.addEventListener("pointercancel", () => { move = null; });
      // A double-click on a workflow member opens that workflow on the canvas.
      tile.addEventListener("dblclick", () => { if (m.kind === "workflow" && !gone) { teamPick = null; openNested(m.ref); } });
      tile.addEventListener("click", () => {
        if (justDragged) return;
        if (inspect) { inspectMember(m); return; }
        if (picked && !on) { toggle(picked.name, m.name); return; }
        teamPick = on ? null : { step: s.id, name: m.name };
        renderTeams();
        focusMember(m.name);
      });
      tile.addEventListener("keydown", (ev) => {
        if (ev.key !== "Escape") return;
        if (inspect) { inspectMember(null); return; }
        if (!teamPick) return;
        teamPick = null;
        renderTeams();
        focusMember(m.name);
      });
      tile.addEventListener("contextmenu", (ev) => openMenu(ev, [
        ...(m.kind === "workflow" && !gone ? [["Open workflow", () => { teamPick = null; openNested(m.ref); }, "", `Shows the workflow ${refLabel(m.ref)} on the canvas`]] : []),
        // A member pinned to an older version can move to the newest one; its name and channels stay.
        ...(newer && newer !== m.ref ? [[`Use ${L.versionWord(newer)}`, () => edit((current) => { current.workflows = (current.workflows || []).map((ref) => (ref === m.ref ? newer : ref)); }), "", `Pins ${m.name} to ${L.versionWord(newer)}, its newest version, instead of ${L.versionWord(m.ref) || "the newest at run time"}`]] : []),
        ["Make lead", () => makeLead(m), "", leadBlocker(m) || `Makes ${m.name} the lead agent; ${members[0].name} stays a member`, !!leadBlocker(m)],
        ["Reset layout", () => { edit((current) => { delete current.member_positions; }); savePositions(); }, "", s.member_positions ? "Puts every member back on the ring" : "No member has been moved", !s.member_positions],
        "-",
        ["Remove member", () => remove(m), "danger", removeBlocker(m) || `Removes ${m.name} and its channels from the team`, !!removeBlocker(m)],
      ]));
      return tile;
    });

    // The lines end at the tile centres, x in percent, so where a line meets a tile is known only
    // once the panel has its width: the tips are placed then, and again whenever the width changes.
    const placeTips = () => {
      const box = lines.getBoundingClientRect();
      if (!box.width) return;
      const rect = new Map(tiles.map((t) => [t.dataset.member, t.getBoundingClientRect()]));
      for (const { from, to, line } of tips) {
        const f = rect.get(from), r = rect.get(to);
        if (!f || !r) continue;
        const end = { x: r.left + r.width / 2 - box.left, y: r.top + r.height / 2 - box.top };
        const dx = f.left + f.width / 2 - box.left - end.x, dy = f.top + f.height / 2 - box.top - end.y;
        const length = Math.hypot(dx, dy);
        if (!length) continue;
        // The share of the line that lies under the receiving tile, then 12 px of line for the tip.
        const edge = Math.min(dx ? (r.width / 2 + 2) / Math.abs(dx) : Infinity, dy ? (r.height / 2 + 2) / Math.abs(dy) : Infinity);
        const at = (t) => ({ x: end.x + dx * t, y: end.y + dy * t });
        const head = at(edge), tail = at(edge + 12 / length);
        for (const [k, v] of Object.entries({ x1: tail.x, y1: tail.y, x2: head.x, y2: head.y })) line.setAttribute(k, v);
        line.removeAttribute("visibility");
      }
    };
    if (typeof ResizeObserver === "function") new ResizeObserver(placeTips).observe(lines);

    // "+" adds a member: the agents that are not in the team yet, then the workflows that may be nested.
    const addMember = iconButton("plus", "Add member", () => {});
    addMember.addEventListener("click", (ev) => {
      const add = (key, ref) => edit((current) => {
        const next = { ...current, [key]: [...(current[key] || []), ref] };
        const problem = L.teamProblems({ ...next, channels: undefined })[0];
        if (problem) { setStatus(problem, "error"); return; }
        applyTeam(current, next);
      });
      const refs = new Set(members.map((m) => m.ref));
      const agents = state.agentRefs.filter((ref) => !refs.has(ref)).map((ref) => [ref, () => add("agents", ref), "", `Adds the agent ${ref} to the team`]);
      // A workflow joins pinned to its newest version, once: a member is named by its workflow.
      const flows = nestable().filter((name) => !members.some((m) => m.kind === "workflow" && WorkflowRef.nameOf(m.ref) === name)).map(pinNewest)
        .map((ref) => [`${refLabel(ref)} (workflow)`, () => add("workflows", ref), "", `Adds the workflow ${refLabel(ref)} as a member`]);
      const humanItem = !s.human ? [["Human (person)", () => edit((current) => { current.human = true; applyTeam(current, current); }), "", "Adds human as a team participant"]] : [];
      const items = [...humanItem, ...(humanItem.length && (agents.length || flows.length) ? ["-"] : []), ...agents, ...(agents.length && flows.length ? ["-"] : []), ...flows];
      openMenu(ev, items.length ? items : [["Nothing left to add", () => {}, "", "Every agent and workflow is a member already", true]]);
    });

    const problems = L.teamProblems(s);
    if (inspect) showMemberDefinition(picked);
    return h("div", { className: "team-panel" },
      h("div", { className: "file-head" },
        h("h3", { className: "section-title" }, "Members and channels"),
        h("span", { className: "team-channel-state" }, isDefault ? "Default channels" : `${pairs.length} channel${pairs.length === 1 ? "" : "s"}`),
        addMember),
      members.length
        ? h("div", { className: "team-ring", role: "group", "aria-label": "Team members", style: `height:${height}px` }, lines, ...tiles)
        : null,
      ...problems.map((p) => h("p", { className: "error-text team-problem" }, p)), definition);
  }

  // nestedCard lists the steps of the workflow version a workflow node runs, with a link that opens it.
  function nestedCard(s) {
    if (!s.workflow) return null;
    const found = pinnedDef(s.workflow);
    if (found.status === "missing") return h("div", { className: "agent-card" }, h("p", { className: "error-text" }, `${refLabel(s.workflow)} no longer exists`));
    if (found.status === "loading") return h("div", { className: "agent-card" });
    if (found.status === "error") return h("div", { className: "agent-card" }, h("p", { className: "error-text" }, `Cannot load ${refLabel(s.workflow)}: ${found.error}`));
    const target = found.def;
    const { name, version } = WorkflowRef.parse(s.workflow);
    const older = version && version !== newestOf(name) ? version : 0; // the hash names a version only when it is not the newest
    const link = h("a", { href: L.formatHash({ workflow: name, version: older, path: [...state.path, here()] }) }, "Open workflow");
    return h("div", { className: "agent-card" },
      h("div", { className: "file-head" }, h("h3", { className: "section-title" }, "Steps"), link),
      h("ul", { className: "nested-steps" }, ...target.steps.map((x) => h("li", {},
        h("span", { className: "nested-step-name" }, titleCase(x.id)), h("span", { className: "nested-step-kind" }, typeName(x))))));
  }

  // refreshAfterEdit redraws after the browser has moved focus (Tab to the next field),
  // then focuses the same field in the same place, so typing is not interrupted.
  function refreshAfterEdit() {
    setTimeout(() => {
      const active = document.activeElement;
      const field = active?.closest?.("#inspector") ? active.dataset?.field : null;
      const range = field && typeof active.selectionStart === "number" ? [active.selectionStart, active.selectionEnd] : null;
      render();
      if (!field) return;
      const next = $("inspector").querySelector(`[data-field="${field}"]`);
      next?.focus();
      if (range && next?.setSelectionRange) try { next.setSelectionRange(...range); } catch { /* number inputs */ }
    }, 0);
  }

  // Agent definitions, cached per ref for the session.
  const agentDefs = new Map();

  function agentDef(ref) {
    if (!agentDefs.has(ref)) {
      const entry = { status: "loading" };
      agentDefs.set(ref, entry);
      const [name, version] = ref.split("@");
      entry.ready = api("GET", `/api/agents/agents/${name.split("/").map(encodeURIComponent).join("/")}/${encodeURIComponent(version)}`)
        .then((def) => { entry.status = "ok"; entry.def = def; }, (e) => { entry.status = "error"; entry.error = e; });
    }
    return agentDefs.get(ref);
  }

  // Share the inspector's pinned definitions with the graph, including pending requests.
  G.setDescriptionLoaders(
    async (ref) => {
      const entry = agentDef(ref);
      await entry.ready;
      if (entry.error) throw entry.error;
      return entry.def;
    },
    (name, version) => versionEntry(name, version).promise);

  // agentCard shows the agent's files as the Agents page does: the prompt, then the config.
  function agentCard(ref) {
    if (!/^[^@\s]+@[^@\s]+$/.test(ref)) return null;
    // A missing agent is said to be missing, as on its tile, not reported as a failed load.
    if (state.agentsLoaded && !state.agentRefs.includes(ref)) return h("div", { className: "agent-card" }, h("p", { className: "error-text" }, `${ref} no longer exists`));
    const [name, version] = ref.split("@");
    const link = h("a", { href: `#agents/${name}/${version}` }, "View agent");
    const entry = agentDef(ref);
    const card = h("div", { className: "agent-card" });
    const renderFiles = () => {
      if (entry.status === "error") {
        card.replaceChildren(h("p", { className: "error-text" }, `Cannot load ${ref}: ${entry.error.message}`));
        return;
      }
      const files = entry.def.files || {};
      let config = files["agent.json"] ?? {};
      if (typeof config === "string") { try { config = JSON.parse(config); } catch { /* shown as stored */ } }
      const prompt = typeof files["systemprompt.md"] === "string" ? files["systemprompt.md"] : "";
      const promptView = textView(prompt, { detectJSON: false });
      const configView = textView(typeof config === "string" ? config : JSON.stringify(config, null, 2));
      card.replaceChildren(
        h("div", { className: "file-head" }, h("h3", { className: "section-title" }, "System prompt (systemprompt.md)"), link, promptView.toggle),
        promptView.body,
        h("div", { className: "file-head" }, h("h3", { className: "section-title" }, "Config (agent.json)"), configView.toggle),
        configView.body);
    };
    if (entry.status === "loading") {
      card.append(h("span", { role: "status" }, "Loading agent definition…"));
      entry.ready.then(() => { if (card.isConnected) renderFiles(); });
    } else renderFiles();
    return card;
  }

  // The node panel toggle sits in the toggles row with the sidebar toggle.
  function setInspector(open) {
    state.inspectorOpen = open;
    try { localStorage.setItem("factory.inspector", open ? "open" : "closed"); } catch { /* storage unavailable */ }
    renderToggles();
  }
  const inspectorToggle = iconButton("panelRight", "Detail panel", () => { setInspector(!state.inspectorOpen); renderInspector(); if (state.inspectorOpen) revealPanel($("inspector"), true); });
  pageToggles.workflows = [inspectorToggle];
  function renderToggles() {
    inspectorToggle.classList.toggle("on", state.inspectorOpen);
    inspectorToggle.setAttribute("aria-pressed", String(state.inspectorOpen));
  }

  // ---- Interaction on the canvas ----

  function point(ev) {
    const r = $("canvas").getBoundingClientRect();
    return { x: (ev.clientX - r.left - view.ox) / view.scale, y: (ev.clientY - r.top - view.oy) / view.scale };
  }

  // startPan begins a drag of the whole view: from the empty canvas, or anywhere with Shift.
  function startPan(ev) {
    ev.stopPropagation();
    drag = { kind: "pan", x: ev.clientX, y: ev.clientY, ox: view.ox, oy: view.oy };
    $("canvas").classList.add("panning");
  }

  function startMove(ev, s) {
    ev.stopPropagation();
    if (ev.button !== 0) return;
    if (groupDraw || ev.altKey) { startGroupFrame(ev); return; } // a frame for a group is drawn from anywhere
    if (ev.shiftKey) { startPan(ev); return; }
    if (ev.metaKey || ev.ctrlKey) {
      if (!multiSelected.size && state.selected) multiSelected.add(state.selected);
      if (multiSelected.has(s.id)) multiSelected.delete(s.id);
      else multiSelected.add(s.id);
      state.selected = s.id;
      render();
      return;
    }
    if (!multiSelected.has(s.id)) multiSelected.clear();
    const p = point(ev);
    const moving = multiSelected.size > 1
      ? workflow().steps.filter((o) => multiSelected.has(o.id)).map((o) => ({ step: o, ox: o.position.x, oy: o.position.y }))
      : [{ step: s, ox: s.position.x, oy: s.position.y }];
    drag = { kind: "move", step: s, startX: s.position.x, startY: s.position.y, dx: p.x - s.position.x, dy: p.y - s.position.y, moving, moved: false };
    if (!state.inspectorOpen) setInspector(true);
    if (state.selected !== s.id) { state.selected = s.id; render(); }
  }

  function startConnect(ev, s) {
    ev.stopPropagation();
    if (ev.button !== 0) return;
    if (groupDraw || ev.altKey) { startGroupFrame(ev); return; } // a frame for a group is drawn from anywhere
    if (ev.shiftKey) { startPan(ev); return; }
    drag = { kind: "connect", from: s, line: null };
  }

  // Start a back edge from a gate or command.
  function startReject(ev, s) {
    ev.stopPropagation();
    if (ev.button !== 0) return;
    if (groupDraw || ev.altKey) { startGroupFrame(ev); return; } // a frame for a group is drawn from anywhere
    if (ev.shiftKey) { startPan(ev); return; }
    drag = { kind: "reject", from: s, line: null };
  }

  function onPointerMove(ev) {
    if (!drag) return;
    if (drag.kind === "pan") {
      view.touched = true;
      view.ox = drag.ox + ev.clientX - drag.x;
      view.oy = drag.oy + ev.clientY - drag.y;
      renderCanvas();
      return;
    }
    const p = point(ev);
    if (drag.kind === "group") { moveGroupFrame(p); return; }
    if (drag.kind === "move") {
      const rawX = p.x - drag.dx, rawY = p.y - drag.dy;
      if (!drag.moved && Math.hypot(rawX - drag.startX, rawY - drag.startY) < 3) return;
      const shiftX = rawX - drag.startX, shiftY = rawY - drag.startY;
      for (const item of drag.moving || [{ step: drag.step, ox: drag.startX, oy: drag.startY }]) {
        item.step.position = { x: snap(item.ox + shiftX), y: snap(item.oy + shiftY) };
      }
      drag.moved = true;
      view.touched = true;
      renderCanvas();
    } else if (drag.kind === "reject") {
      drag.line?.remove();
      const { position } = canvasGraph.steps.find(s => s.id === drag.from.id);
      const from = { x: position.x + TILE_W, y: position.y + L.REJECT_PORT_Y };
      drag.line = el("path", { d: `M${from.x},${from.y} L${p.x},${p.y}`, class: "back-edge", "marker-end": "url(#arrow-reject)" }, $("canvas").querySelector(".graph"));
    } else {
      drag.line?.remove();
      drag.line = el("path", { d: edgePath(outPort(canvasGraph.steps.find(s => s.id === drag.from.id), canvasGraph), { x: p.x, y: p.y + 8 }), class: "edge", "marker-end": "url(#arrow)" }, $("canvas").querySelector(".graph"));
    }
  }

  function onPointerUp(ev) {
    if (!drag) return;
    const d = drag;
    drag = null;
    if (d.kind === "group") { d.to = point(ev); endGroupFrame(d); return; }
    if (d.kind === "pan") { $("canvas").classList.remove("panning"); saveView(workflow().name); return; }
    if (d.kind === "move") {
      if (d.moved) { resetLayoutOrigin(workflow()); renderCanvas(); savePositions(); }
      else if (d.step.service === "team" && !G.teamsShown(workflow())) expandTeamStep(d.step);
      return;
    }
    d.line?.remove();
    const p = point(ev);
    const hit = canvasGraph.steps.find(s => {
      const b = canvasGraph.teamBoxes?.get(s.id) || s.position;
      return p.x >= b.x && p.x <= b.x + (b.w ?? TILE_W) && p.y >= b.y && p.y <= b.y + (b.h ?? TILE_H);
    });
    const target = hit && step(hit.id);
    if (d.kind === "reject") {
      // A drop the orchestrator would refuse is rejected at once, with the reason.
      if (target && target !== d.from) {
        const refusal = L.rejectRefusal(workflow(), d.from, target.id, titleCase);
        if (refusal) setStatus(refusal, "error");
        else { d.from.on_reject = target.id; markDirty(); }
      }
      render();
      return;
    }
    if (target && target !== d.from) {
      const refusal = connectRefusal(d.from, target);
      if (refusal) setStatus(refusal, "error");
      else { target.depends_on = [...(target.depends_on || []), d.from.id]; markDirty(); }
    }
    render();
  }

  // connectRefusal says why target cannot depend on from, or "": the rules of a drop on a step.
  function connectRefusal(from, target) {
    const deps = target.depends_on || [];
    if (from.service === "route") return "Nothing may depend on a route step";
    if (deps.includes(from.id)) return "That dependency already exists";
    if (target.service === "route" && L.isNode(from)) return `A route step cannot follow a ${from.service}`;
    if (target.service === "route" && deps.length) return "A route step has only one dependency";
    if (target.service === "workflow" && deps.length) return "A workflow step has only one dependency";
    if (reaches(target.id, from.id)) return "That dependency would create a cycle";
    return "";
  }

  // connectDialog is the keyboard's way to draw and remove arrows: every other step, checked
  // when it depends on s. A step that cannot depend on s is disabled, with the reason beside it.
  // Apply makes the change as one edit, which Cmd/Ctrl+Z undoes.
  function connectDialog(s) {
    const others = workflow().steps.filter((o) => o !== s);
    const checks = [];
    const boxes = others.map((o) => {
      const on = (o.depends_on || []).includes(s.id);
      const refusal = on ? "" : connectRefusal(s, o);
      const box = h("input", { type: "checkbox", checked: on, disabled: !!refusal, dataset: { step: o.id } });
      checks.push(box);
      return h("label", { className: "connect-option" }, box, h("span", {}, titleCase(o.id)), refusal ? h("span", { className: "muted" }, refusal) : null);
    });
    const apply = h("button", { type: "button", className: "primary", onclick: () => {
      const wanted = new Set(checks.filter((b) => b.checked).map((b) => b.dataset.step));
      const changed = others.filter((o) => wanted.has(o.id) !== (o.depends_on || []).includes(s.id));
      dlg.close();
      if (!changed.length) return;
      withUndo("Connected", () => {
        for (const o of changed) o.depends_on = wanted.has(o.id) ? [...(o.depends_on || []), s.id] : (o.depends_on || []).filter((x) => x !== s.id);
        markDirty();
        render();
      });
    } }, "Apply");
    const dlg = openDialog({
      title: `Connect ${titleCase(s.id)} to`,
      body: others.length ? h("div", { className: "connect-options", role: "group", "aria-label": `Steps that receive the output of ${titleCase(s.id)}` }, ...boxes) : h("p", { className: "muted" }, "No other step yet."),
      footer: [h("button", { type: "button", onclick: () => dlg.close() }, "Cancel"), apply],
    });
  }

  // reaches reports whether step `to` depends, directly or transitively, on step `from`.
  function reaches(from, to) {
    const seen = new Set();
    const stack = [to];
    while (stack.length) {
      const id = stack.pop();
      if (id === from) return true;
      if (seen.has(id)) continue;
      seen.add(id);
      stack.push(...(step(id)?.depends_on || []));
    }
    return false;
  }

  // ---- Menus ----

  // Escape closes the menu and clears multi-selection; 0 fits the workflow graph to view.
  document.addEventListener("keydown", (ev) => {
    if (activeTab !== "workflows") return;
    if (ev.key === "Escape") {
      if (!menu.hidden) closeMenu();
      if (groupDraw && !drag) endGroupDraw(); // leaves the mode in which the next drag draws a group
      if (multiSelected.size) { multiSelected.clear(); renderCanvas(); }
      return;
    }
    if (ev.key === "0" && !ev.metaKey && !ev.ctrlKey && !ev.altKey && menu.hidden
      && !["INPUT", "TEXTAREA", "SELECT"].includes(document.activeElement?.tagName || "") && !document.querySelector(".dialog-backdrop")) {
      ev.preventDefault();
      fitGraphView();
    }
  });

  function stepActions(s) {
    const items = [["Duplicate step", () => duplicateStep(s), "", "Copies the step settings under a new ID, without dependencies"]];
    if (multiSelected.size > 1 && multiSelected.has(s.id)) {
      items.push([`Align / Distribute (${multiSelected.size})`, null, "", "Aligns or evenly distributes the multi-selected steps", false, alignItems()]);
    }
    const ref = usesAgent(s) && s.agent ? s.agent.split("@") : null;
    if (ref?.length === 2 && ref[0] && ref[1] && agentDef(s.agent).status !== "error") items.push(["View agent", () => { location.hash = `#agents/${ref[0]}/${ref[1]}`; }, "", `Opens ${s.agent} in Agents`]);
    if (s.service === "workflow" && s.workflow && !missingWorkflow(s.workflow)) items.push(["Open workflow", () => openNested(s.workflow), "", `Opens ${refLabel(s.workflow)}, the workflow version this step runs`]);
    // The keyboard draws and removes arrows here, as a drag from the output port does.
    if (s.service !== "route") items.push(["Connect to…", () => connectDialog(s), "", `Chooses the steps that receive the output of ${titleCase(s.id)}`]);
    // A node in a group can rename that group; a new group is drawn on the canvas.
    const inside = stepGroupsOf(workflow()).map((b, i) => [b, i]).filter(([b]) => b.nodes.includes(s.id));
    for (const [b, i] of inside) items.push([`Rename group ${b.label}…`, () => stepGroupDialog(i), "", `Changes the label of ${b.label}`]);
    if ((s.depends_on || []).length || workflow().steps.some((o) => (o.depends_on || []).includes(s.id))) {
      items.push("-", ["Remove all dependencies", () => removeAllDependencies(s), "danger", `Removes every arrow into and out of ${titleCase(s.id)}`]);
    }
    items.push("-", ["Delete step", () => deleteStep(s.id), "danger", `Deletes ${titleCase(s.id)} and its arrows`]);
    return items;
  }

  function canvasActions() {
    const w = workflow();
    const items = [];
    if (w) {
      const blocked = runBlocker(); // a run uses a stored version: a draft and unsaved edits are saved first
      items.push(
        ["Run workflow…", openInputs, "", blocked || `Opens Select Inputs to start runs of v${shownVersion()}`, !!blocked],
        "-",
        // The twelve kinds of step sit in one submenu, so the menu itself stays short.
        ["Add step", null, "", "Adds a step of a kind you choose, without connections", false, [
          ["Add agent", () => addStep("agent"), "", "Adds an agent node without connections"],
          ["Add function", () => addStep("function"), "", "Adds a Go WASI function node without connections"],
          ["Add human gate", () => addStep("gate"), "", "Adds a human approval node without connections"],
          ["Add interactive session", () => addStep("interactive"), "", "Adds a chat session node without connections"],
          ["Add workflow", () => addStep("workflow"), "", "Adds a child workflow node without connections"],
          ["Add team", () => addStep("team"), "", "Adds a team node without connections"],
          ["Add router", () => addStep("route"), "", "Adds a routing node without connections"],
          ["Add service", () => addStep("service"), "", "Adds a custom service node without connections"],
          ["Add merge", () => addStep("merge"), "", "Adds a merge node: it waits for a result from every source and forwards them together"],
          ["Add batch", () => addStep("batch"), "", "Adds a batch node: it collects results and forwards them together once it holds its size"],
          ["Add dev pod", () => addStep("devpod"), "", "Adds a dev pod node: it starts a sandbox, optionally with a clone of a repository on a work branch"],
          ["Add command", () => addStep("command"), "", "Adds a command node: it runs one command in the dev pod, without a model"],
          ["Add stop dev pod", () => addStep("devpod-stop"), "", "Adds a node that deletes the dev pod"],
        ]],
        ["Add group…", () => startGroupDraw(-1), "", w.steps.length ? "Marks a part of the workflow: the next drag on the canvas draws a frame, and the nodes inside it become the group" : "Needs a node", !w.steps.length],
        ["Auto-arrange", autoArrange, "", "Arranges steps to fit the canvas"],
        "-",
      );
    }
    if (w) items.push(
      ["Rename workflow…", () => renameWorkflow(), "", "Renames it with every version, or moves it into another group"],
      ["Duplicate workflow", () => duplicateWorkflow(), "", `Copies ${titleCase(w.name)} with all steps and positions`],
      "-",
      ["Delete workflow", () => deleteWorkflow(), "danger", `Deletes ${titleCase(w.name)} with all its versions`],
      "-",
    );
    items.push(...newItems(w ? groupOf(w.name) : ""));
    return items;
  }

  // ---- Edits ----

  // Keep the before and after documents so redo never repeats a side effect.
  function withUndo(message, edit) {
    const of = workflow();
    const snapshot = () => structuredClone({ steps: of.steps, groups: of.groups || [], selected: state.selected });
    const restore = saved => {
      if (workflow() !== of) return;
      const copy = structuredClone(saved);
      of.steps = copy.steps;
      setStepGroups(of, copy.groups);
      state.selected = copy.selected;
      markDirty();
      render();
    };
    const before = snapshot();
    edit();
    const after = snapshot();
    setStatus(message, "", { label: "Undo", run: () => restore(before), redo: () => restore(after) });
  }

  function removeDependency(s, from) {
    withUndo("Removed", () => {
      s.depends_on = (s.depends_on || []).filter((x) => x !== from);
      markDirty();
      render();
    });
  }

  // Without a back edge a rejection or command failure ends the run.
  function removeBackEdge(s) {
    withUndo("Removed", () => {
      delete s.on_reject;
      delete s.max_rejections;
      markDirty();
      render();
    });
  }

  function removeAllDependencies(s) {
    delete s.depends_on;
    for (const o of workflow().steps) o.depends_on = (o.depends_on || []).filter((d) => d !== s.id);
    markDirty();
    render();
  }

  function duplicateStep(s) {
    let id = `${s.id}-copy`;
    for (let n = 2; step(id); n++) id = `${s.id}-copy-${n}`;
    const copy = { id, service: s.service };
    for (const k of ["description", "activity", "agent", "agents", "question", "timeout", "max_attempts", "workflow", "workflows", "channels", "max_turns", "member_positions", "capacity", "size", "input_timeout",
      "human", "entry_channel", "repository", "source_branch", "source_commit", "work_branch", "read_only", "checkouts", "pods", "member_pods", "pod_alias", "checkout", "stop_on_exit", "name", "protected", "rules", "timeout_seconds", "timeout_mode", "command", "allow_failure", "run_input"]) if (s[k] !== undefined) copy[k] = structuredClone(s[k]);
    copy.position = { x: s.position.x + 40, y: s.position.y + 40 };
    workflow().steps.push(copy);
    state.selected = id;
    markDirty();
    render();
    setSaveState("Duplicated");
  }

  function deleteStep(id) {
    withUndo("Deleted", () => {
      const w = workflow();
      w.steps = w.steps.filter((s) => s.id !== id);
      for (const s of w.steps) s.depends_on = (s.depends_on || []).filter((d) => d !== id);
      dropFromStepGroups(w, id);
      if (state.selected === id) state.selected = null;
      markDirty();
      render();
    });
  }

  // addStep adds an agent step, or a merge or batch node when one is named.
  function addStep(service = "agent") {
    const w = workflow();
    const word = STEP_WORD[service] || service;
    let n = 1; // the lowest free number, so the first new step is Step 1 whatever the others are called
    while (w.steps.some((s) => sameName(s.id, `${word}-${n}`))) n++;
    const pos = freeSlot(w, 0);
    const added = { id: `${word}-${n}`, service, position: { x: snap(pos.x), y: snap(pos.y) } };
    if (["agent", "interactive", "team"].includes(service) && state.agentRefs[0]) added.agent = state.agentRefs[0];
    if (service === "devpod") podDefaults(added);
    w.steps.push(added);
    state.selected = added.id;
    markDirty();
    render();
  }

  function autoArrange() {
    withUndo("Arranged", () => applyLayoutMode(LAYOUT_MODES.findIndex(m => m.id === "adaptive")));
  }

  // newWorkflow asks for a group and a name, then starts a draft: it is on the page only, and its
  // first Save stores it as v1.
  async function newWorkflow(group = "") {
    if (!(await confirmLeave())) return;
    const inGroup = (leaf) => [group, leaf].filter(Boolean).join("/");
    let n = 1; // the lowest free number in the group, as for steps
    while (state.workflows.some((w) => !isDraft(w) && sameName(w.name, inGroup(`workflow-${n}`)))) n++;
    nameDialog("New workflow", "Create", inGroup(`workflow-${n}`), (fields) => {
      const name = fields.check();
      if (!name) return false;
      // There is one draft at a time: an earlier one that was left without a step gives way.
      state.workflows = state.workflows.filter((w) => !isDraft(w));
      state.workflows.push({ name, steps: [] });
      state.current = state.workflows.length - 1;
      state.selected = null;
      state.path = [];
      showDefinition(entry());
      dropUndo();
      resetView();
      render();
      return true;
    });
  }

  // duplicateWorkflow stores a copy at once, as v1 of a new name beside the original (in its
  // group), and opens it. The copy of the workflow on the canvas holds what the canvas shows;
  // any other, its newest version.
  async function duplicateWorkflow(i = state.current) {
    const e = state.workflows[i];
    if (!e) return;
    if (descriptionActionBlocked("duplicated")) return;
    const source = i === state.current && state.edit ? state.edit : e;
    let name = `${e.name}-copy`;
    for (let n = 2; state.workflows.some((x) => sameName(x.name, name)); n++) name = `${e.name}-copy-${n}`;
    let copy;
    try { copy = withVersions(await api("POST", `${API}/workflows/${encodeURIComponent(name)}/versions`, { ...L.storable(structuredClone(source)), name }, creatorHeaders())); }
    catch (err) { setStatus(`Not duplicated: ${namedError(err)}`, "error"); return; }
    state.workflows.push(copy);
    setSaveState("Duplicated");
    renderList();
    openTarget({ name: copy.name }); // unsaved edits of the open workflow are asked about first
  }

  // deleteWorkflow removes a workflow with all its versions. It cannot be undone, so it asks first.
  async function deleteWorkflow(i = state.current) {
    const e = state.workflows[i];
    if (!e) return;
    if (descriptionActionBlocked("deleted")) return;
    const draft = isDraft(e);
    if (!(await confirmAction(draft ? `Delete ${titleCase(e.name)}?` : `Delete ${titleCase(e.name)} with all its versions?`, "Delete"))) return;
    if (!draft) {
      try { await api("DELETE", `${API}/workflows/${encodeURIComponent(e.name)}`, undefined, creatorHeaders()); }
      catch (err) { setStatus(`Not deleted: ${namedError(err)}`, "error"); return; }
    }
    removeWorkflows([e]);
    setSaveState("Deleted");
  }

  // deleteGroup deletes a group with every workflow in it. It cannot be undone, so it asks first.
  async function deleteGroup(group) {
    if (descriptionActionBlocked("deleted")) return;
    const inside = state.workflows.filter((w) => w.name.startsWith(`${group}/`));
    if (inside.length && !(await confirmAction(`Delete ${titleCase(group)} with its ${inside.length} workflow${inside.length === 1 ? "" : "s"} and all their versions?`, "Delete"))) return;
    const gone = [];
    try {
      for (const e of inside) {
        if (!isDraft(e)) await api("DELETE", `${API}/workflows/${encodeURIComponent(e.name)}`, undefined, creatorHeaders());
        gone.push(e);
      }
    } catch (err) { setStatus(`Not deleted: ${namedError(err)}`, "error"); removeWorkflows(gone); return; }
    for (const g of [...groups]) if (g === group || g.startsWith(`${group}/`)) groups.delete(g);
    removeWorkflows(gone);
    setSaveState("Deleted");
  }

  // removeWorkflows takes deleted workflows off the page. When the one on the canvas is among
  // them, its neighbour in the tree takes its place: the next one, else the previous one, in the
  // same group when there is one; a deleted group hands over to the workflow after it.
  function removeWorkflows(gone) {
    if (!gone.length) { render(); return; }
    const order = treeOrder(), names = new Set(gone.map((e) => e.name));
    const first = order.findIndex((n) => names.has(n)), last = order.findLastIndex((n) => names.has(n));
    const after = order.slice(last + 1).filter((n) => !names.has(n)), before = order.slice(0, Math.max(0, first)).filter((n) => !names.has(n)).reverse();
    const same = gone.length === 1 ? (n) => groupOf(n) === groupOf(gone[0].name) : () => false;
    const next = after.find(same) || before.find(same) || after[0] || before[0] || "";
    const shown = entry();
    state.workflows = state.workflows.filter((w) => !gone.includes(w));
    versionCache.clear();
    if (shown && gone.includes(shown)) {
      state.current = indexOf(next);
      state.selected = null;
      state.path = [];
      showDefinition(entry() || null);
      dropUndo();
      resetView();
    } else state.current = state.workflows.indexOf(shown);
    render();
  }

  // ---- Deep links: #workflows/<workflow>/<step>; selecting pushes history so Back works. ----

  // The page without a workflow in its hash reopens the workflow and step last shown, as Agents
  // and Blobstore reopen theirs; one that is gone since gives way to the current one without a notice.
  const LAST_KEY = "factory.workflows.last";

  // currentHash names what the canvas shows; the version only when it is not the newest.
  function currentHash() {
    const w = workflow();
    if (!w) return "#workflows";
    const version = shownVersion() !== WorkflowRef.newest(entry()) ? shownVersion() : 0;
    return L.formatHash({ workflow: w.name, step: state.selected || "", version, path: state.path });
  }

  function syncHash() {
    const w = workflow();
    const want = currentHash();
    if (activeTab !== "workflows") return;
    try { if (w) localStorage.setItem(LAST_KEY, want.slice("#workflows".length)); } catch { /* storage unavailable */ }
    if (location.hash === want) return;
    const shown = L.parseHash(location.hash.slice("#workflows".length));
    const sameWorkflow = shown.workflow === (w?.name || "") && shown.version === L.parseHash(want.slice("#workflows".length)).version;
    history[sameWorkflow ? "replaceState" : "pushState"](null, "", want);
  }

  // followHash opens what a hash names: a workflow, optionally a version, a step, and the way
  // there. A workflow that is gone gives way to the one shown, else to the first. When unsaved
  // edits are kept instead, the hash returns to what the canvas shows.
  async function followHash(rest, remembered = false) {
    const target = L.parseHash(rest, state.workflows.map((w) => w.name));
    let name = target.workflow;
    if (!name || !state.workflows.some((w) => w.name === name)) {
      if (name && !remembered) setStatus(`There is no workflow named ${titleCase(name)}`, "error");
      if (state.edit || !state.workflows.length) { render(); return; } // what is shown stays
      name = treeOrder()[0];
      target.version = 0;
    }
    const shown = await openTarget({ name, version: target.version, step: target.step, path: target.path });
    if (!shown && state.edit && activeTab === "workflows") history.replaceState(null, "", currentHash());
  }

  // ---- Wiring ----

  // A drag on the empty canvas pans it; nodes and arrows keep their own drag and click.
  $("canvas").addEventListener("pointerdown", (ev) => {
    if (ev.button === 0 && (groupDraw || ev.altKey)) { startGroupFrame(ev); return; }
    if (ev.button !== 0 || ev.target.closest?.(".edge, .edge-hit, .back-edge")) return;
    startPan(ev);
  });
  $("canvas").addEventListener("contextmenu", (ev) => openMenu(ev, canvasActions()));
  // A double-click on a workflow node opens the workflow it runs.
  $("canvas").addEventListener("dblclick", (ev) => {
    const s = step(ev.target.closest?.(".tile")?.getAttribute("data-step"));
    if (s?.service === "workflow" && s.workflow) openNested(s.workflow); // the pinned version
    // A double-click on a team node opens the team on the canvas: its members and channels.
    if (s?.service === "team") { state.teamOpen = { workflow: workflow().name, step: s.id }; state.selected = s.id; render(); }
    // A double-click on the empty canvas opens the workflow nearly full screen, in the viewer
    // the Runs page uses (WorkflowGraph.openLarge): to pan, zoom and read what each node is.
    // A click on a tile there closes it and selects that node here.
    const w = workflow();
    if (!s && w?.steps.length && !state.teamOpen && !ev.target.closest?.(".tile, .edge, .edge-hit, .back-edge, .step-group-label")) {
      const version = shownVersion();
      G.openLarge({
        title: `${titleCase(w.name)}${version ? ` v${version}` : ""}`, def: w, viewKey: `workflow:${w.name}`, label: "Workflow graph",
        graph: { subtitle, missing: missingRef, numberMode, layout: LAYOUT_MODES[layoutCycle.index].id },
        onTile: (id, close) => { close(); state.selected = id; render(); },
      });
    }
  });
  // The Service field suggests the kinds this page adds to the list in the page.
  for (const value of ["workflow", "team", ...L.NODE_KINDS, ...L.POD_KINDS]) {
    if (![...$("services").options].some((o) => o.value === value)) $("services").append(h("option", { value }));
  }
  window.addEventListener("pointermove", onPointerMove);
  window.addEventListener("pointerup", onPointerUp);
  window.addEventListener("beforeunload", (ev) => { if (state.dirty || descriptionDirty() || descriptionEdit?.saving) ev.preventDefault(); });

  tabs.workflows = {
    // Opening the page refreshes from the server (unless edits are not saved yet);
    // later hash changes only change the selection.
    show(rest) {
      let last = "";
      if (!rest.replace(/^\/+/, "")) try { last = localStorage.getItem(LAST_KEY) || ""; } catch { /* storage unavailable */ }
      wanted = { rest: rest.replace(/^\/+/, "") ? rest : last, remembered: !!last };
      const fresh = state.stale;
      state.stale = false;
      if (fresh) { loadAgents(); loadRepositories(); }
      // Unsaved edits survive a visit to another page: nothing is loaded over them, and a hash
      // that names another workflow or version asks first.
      if (fresh && !state.dirty && !state.saving && !descriptionDirty() && !descriptionEdit?.saving) { load(); return; }
      if (state.loaded) followHash(wanted.rest, wanted.remembered);
    },
    hide() {
      watchMembers(false);
      G.closeTeam();
      state.stale = true;
      closeMenu();
    },
  };
  render();
})();
