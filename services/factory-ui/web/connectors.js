"use strict";
// Connectors page: what the factory connects to outside itself. One kind for now, Git: the
// repositories agents may work on, and the live dev pods (a sandbox with a clone of one
// repository on a work branch). Hash: #connectors. The read-only view of one dev pod is the
// sub-page #devpods/<id>?path=<file> (or ?view=log, ?view=diff), opened from here and from Runs.
// Everything goes through /api/connectors/..., the factory UI's proxy to the connector service.

// ---- Logic without the DOM (covered by connectors_ui_test.mjs) ----

const ConnectorsLogic = (() => {
  const KINDS = [["plain", "Plain"], ["github", "GitHub"]];
  const CREDENTIALS = [["none", "No credential"], ["read", "Read"], ["read-write", "Read and write"]];
  const TIMEOUT_MODES = [["since_last_usage", "Since last usage"], ["after_start", "After start"]];
  const REPOSITORY_NAME = /^[a-z0-9]([a-z0-9.-]{0,61}[a-z0-9])?$/;
  const word = (pairs, value, fallback) => (pairs.find(([v]) => v === value) || [])[1] || fallback;
  const kindWord = (kind) => word(KINDS, kind, String(kind || ""));
  // accessWord says what the stored credential allows: "Read", "Read and write" or "No credential".
  const accessWord = (credential) => word(CREDENTIALS, credential, "No credential");
  const timeoutModeWord = (mode) => word(TIMEOUT_MODES, mode, "");
  const validTimeoutMode = (mode) => TIMEOUT_MODES.some(([v]) => v === mode);
  const minutesFromSeconds = (seconds) => (seconds % 60 === 0 ? seconds / 60 : Number((seconds / 60).toFixed(1)));
  const minutesText = (seconds) => `${minutesFromSeconds(seconds)} min`;

  function podConfig(answer) {
    const secs = Number(answer?.default_timeout_seconds);
    const mode = answer?.default_timeout_mode;
    if (!Number.isInteger(secs) || secs < 1 || !validTimeoutMode(mode)) return null;
    return { timeoutSeconds: secs, timeoutMode: mode };
  }

  // items takes a list answer: a bare array, or an object that holds the array under key.
  const items = (answer, key) => (Array.isArray(answer) ? answer : Array.isArray(answer?.[key]) ? answer[key] : []).filter((x) => x && typeof x === "object");
  const text = (value) => (typeof value === "string" ? value : value === undefined || value === null ? "" : String(value));
  const time = (value) => (typeof value === "string" && !value.startsWith("0001") && !Number.isNaN(Date.parse(value)) ? value : "");

  // repositories reads GET /api/connectors/git/repositories: an array (or { repositories: [...] }) of
  //   { name, kind: "github" | "plain", url, default_branch, setup_command, timeout_seconds,
  //     timeout_mode, approve_publish, credential: "none" | "read" | "read-write" }
  // The token is never part of an answer. Sorted by name.
  function repositories(answer) {
    return items(answer, "repositories").filter((r) => r.name).map((r) => {
      const secs = Number(r.timeout_seconds);
      const out = {
        name: text(r.name), kind: r.kind === "github" ? "github" : "plain", url: text(r.url),
        defaultBranch: text(r.default_branch) || "main", setupCommand: text(r.setup_command),
        timeoutSeconds: Number.isInteger(secs) && secs >= 1 ? secs : 0,
        timeoutMode: validTimeoutMode(r.timeout_mode) ? r.timeout_mode : "",
        approvePublish: typeof r.approve_publish === "boolean" ? r.approve_publish : r.kind === "github",
        credential: ["read", "read-write"].includes(r.credential) ? r.credential : "none",
      };
      if (Number(r.github_installation_id) > 0) out.githubInstallationId = Number(r.github_installation_id);
      if (Number(r.github_repository_id) > 0) out.githubRepositoryId = Number(r.github_repository_id);
      return out;
    }).sort((a, b) => a.name.localeCompare(b.name));
  }

  // Browser links leave the stored clone URL intact for the connector and its dev pods.
  function repositoryLink(raw) {
    const githubSSH = /^git@github\.com:([\w.-]+\/[\w.-]+)$/i.exec(raw);
    let url;
    try { url = new URL(githubSSH ? `https://github.com/${githubSSH[1]}` : raw); }
    catch { return ""; }
    if (url.protocol === "ssh:" && url.hostname === "github.com" && /^\/[\w.-]+\/[\w.-]+$/.test(url.pathname)) {
      return `https://github.com${url.pathname.replace(/\.git$/, "")}`;
    }
    if (url.protocol !== "http:" && url.protocol !== "https:") return "";
    if (url.host === "git-host:8080") {
      return /^\/[A-Za-z0-9][A-Za-z0-9._-]*\.git$/.test(url.pathname) ? `/git/browse${url.pathname}` : "/git/";
    }
    if (url.hostname === "github.com") url.pathname = url.pathname.replace(/\.git$/, "");
    url.username = "";
    url.password = "";
    return url.href;
  }

  // devPods reads GET /api/connectors/devpods: an array (or { devpods: [...] }) of
  //   { id, repository, name, source_branch, source_commit, work_branch, runs: [<run ID>], created, last_activity, expires, timeout_seconds, timeout_mode, phase }
  // runs are the open runs that hold the pod; expires is when it is deleted.
  function devPods(answer) {
    return items(answer, "devpods").filter((p) => p.id).map((p) => {
      const secs = Number(p.timeout_seconds);
      return {
        id: text(p.id), repository: text(p.repository), name: text(p.name),
        sourceBranch: text(p.source_branch), sourceCommit: text(p.source_commit), workBranch: text(p.work_branch),
        runs: (Array.isArray(p.runs) ? p.runs : []).map(text).filter(Boolean),
        created: time(p.created), lastActivity: time(p.last_activity), expires: time(p.expires),
        timeoutSeconds: Number.isInteger(secs) && secs >= 1 ? secs : 0,
        timeoutMode: validTimeoutMode(p.timeout_mode) ? p.timeout_mode : "",
        phase: text(p.phase) || "Unknown",
      };
    });
  }

  // fileList reads GET /api/connectors/devpods/<id>/files?path=:
  //   { path, entries: [{ name, type: "dir" | "file", size }], truncated }
  // Folders first, then files, each by name.
  function fileList(answer) {
    const entries = items(answer, "entries").filter((e) => e.name).map((e) => ({ name: text(e.name), dir: e.type === "dir", size: Number(e.size) || 0 }));
    entries.sort((a, b) => Number(b.dir) - Number(a.dir) || a.name.localeCompare(b.name, undefined, { numeric: true, sensitivity: "base" }));
    return { path: text(answer?.path), entries, truncated: answer?.truncated === true };
  }

  // fileContent reads GET /api/connectors/devpods/<id>/file?path=: { path, content, note }; note
  // is there when the content was cut.
  const fileContent = (answer) => ({ path: text(answer?.path), content: text(answer?.content), note: text(answer?.note) });

  // gitOutput reads GET /api/connectors/devpods/<id>/log and /diff: { output: "<git's text>" }.
  const gitOutput = (answer) => text(typeof answer === "string" ? answer : answer?.output);

  // repositoryBody is what PUT /api/connectors/git/repositories/<name> takes: the fields of a
  // repository and, only when one was typed, "token". An empty token field leaves the stored
  // token as it is; a repository without a credential keeps none.
  function repositoryBody(form) {
    const mins = text(form.timeoutMinutes).trim();
    const body = {
      kind: form.kind === "github" ? "github" : "plain", url: text(form.url).trim(),
      default_branch: text(form.defaultBranch).trim() || "main", setup_command: text(form.setupCommand).trim(),
      approve_publish: !!form.approvePublish,
      credential: ["read", "read-write"].includes(form.credential) ? form.credential : "none",
    };
    if (mins) body.timeout_seconds = Number(mins) * 60;
    if (validTimeoutMode(form.timeoutMode)) body.timeout_mode = form.timeoutMode;
    if (Number(form.githubInstallationId) > 0) {
      body.github_installation_id = Number(form.githubInstallationId);
      if (Number(form.githubRepositoryId) > 0) body.github_repository_id = Number(form.githubRepositoryId);
      return body;
    }
    const token = text(form.token).trim();
    if (token && body.credential !== "none") body.token = token;
    return body;
  }

  // formProblems says what is wrong with the repository form, by field; empty when fine.
  // existing is the repository being edited, or null for a new one; names are those in use.
  function formProblems(form, existing, names = []) {
    const problems = {};
    const name = text(form.name).trim();
    if (!existing) {
      if (!name) problems.name = "Enter a name.";
      else if (!REPOSITORY_NAME.test(name)) problems.name = "Use lower-case letters, digits, dashes and dots.";
      else if (names.includes(name)) problems.name = `${name} already exists.`;
    }
    if (!text(form.url).trim()) problems.url = "Enter a URL.";
    const timeout = text(form.timeoutMinutes).trim();
    if (timeout && !(Number.isInteger(Number(timeout)) && Number(timeout) >= 1)) problems.timeoutMinutes = "Enter whole minutes, 1 or more.";
    const stored = existing && existing.credential !== "none";
    const appBacked = !!(existing?.githubInstallationId || form.githubInstallationId);
    if (!appBacked && form.credential !== "none" && !stored && !text(form.token).trim()) problems.token = "Enter a token.";
    return problems;
  }

  function ttlText(pod) {
    if (!(Number(pod?.timeoutSeconds) > 0)) return "";
    const mode = timeoutModeWord(pod?.timeoutMode);
    return mode ? `${minutesText(pod.timeoutSeconds)} · ${mode}` : minutesText(pod.timeoutSeconds);
  }

  function ttlTip(pod) {
    if (!(Number(pod?.timeoutSeconds) > 0)) return "";
    const dur = minutesText(pod.timeoutSeconds);
    if (pod.timeoutMode === "after_start") return `Auto-shuts down ${dur} after start`;
    if (pod.timeoutMode === "since_last_usage") return `Auto-shuts down ${dur} after the last agent tool call when no run holds it`;
    return "";
  }

  // timeLeft says how long a dev pod stays: held while a run that uses it is open (for
  // since_last_usage), else the time until it expires, in whole minutes.
  function timeLeft(pod, now = Date.now()) {
    if (pod.timeoutMode !== "after_start" && pod.runs.length) return pod.runs.length === 1 ? "Held by a run" : `Held by ${pod.runs.length} runs`;
    if (!pod.expires) return "";
    const seconds = Math.round((Date.parse(pod.expires) - now) / 1000);
    if (seconds <= 0) return "Expires now";
    return seconds < 60 ? "Under 1 min" : `${Math.floor(seconds / 60)} min`;
  }

  // phaseState maps a pod phase to the state vocabulary, as Cluster does.
  function phaseState(phase) {
    if (phase === "Running") return "done";
    if (phase === "Pending" || phase === "Creating") return "running";
    return phase === "Terminating" ? "idle" : "failed";
  }

  // The view of one dev pod: #devpods/<id>?path=<file>, ?view=log or ?view=diff (the default).
  function podHash(id, { path = "", view = "" } = {}) {
    const query = path ? `path=${encodeURIComponent(path)}` : view && view !== "diff" ? `view=${encodeURIComponent(view)}` : "";
    return `#devpods/${encodeURIComponent(id)}${query ? `?${query}` : ""}`;
  }
  function parsePodHash(rest) {
    const [main, query = ""] = String(rest || "").split("?");
    const params = new URLSearchParams(query);
    let id = main.replace(/^\/+/, "");
    try { id = decodeURIComponent(id); } catch { /* as typed */ }
    const path = params.get("path") || "";
    return { id, path, view: path ? "file" : params.get("view") === "log" ? "log" : "diff" };
  }

  // agentFiles picks, from the entries of a pod's top folder, the files that instruct agents
  // working in the repository (AGENTS.md and its counterparts for other tools), in listed order.
  const AGENT_FILES = /^(agents|claude|gemini|copilot-instructions)\.md$|^\.(cursorrules|windsurfrules|clinerules)$/i;
  const agentFiles = (entries) => (entries || []).filter((e) => !e.dir && AGENT_FILES.test(e.name));

  // destroyQuestion asks before a dev pod is shut down. A pod that a run still uses says so
  // first, with the word Warning and the run's name: that run loses its working copy.
  function destroyQuestion(pod, runLabel = (trace) => trace) {
    const held = (pod.runs || []).length;
    const warning = held === 1 ? ` Warning: a run still uses it (${runLabel(pod.runs[0])}).` : held ? ` Warning: ${held} runs still use it.` : "";
    const target = pod.workBranch || pod.repository ? ` on ${pod.workBranch || pod.repository}` : pod.name ? ` ${pod.name}` : "";
    const subject = target ? `the dev pod${target}` : "this dev pod";
    const loss = pod.repository || pod.workBranch ? "Work that was not pushed is lost." : "Its files are lost.";
    return `Destroy ${subject}?${warning} ${loss}`;
  }

  // childPath joins a folder of the pod and a name in it; the root is "" or ".".
  const childPath = (dir, name) => (!dir || dir === "." ? name : `${String(dir).replace(/\/+$/, "")}/${name}`);

  // diffLines splits git's diff into lines with their kind, so additions and removals can be
  // tinted; the + and - at the start of the line still say which is which.
  function diffLines(output) {
    return String(output || "").replace(/\n$/, "").split("\n").map((line) => ({
      text: line,
      kind: /^(diff --git|index |--- |\+\+\+ |new file|deleted file|similarity|rename )/.test(line) ? "head"
        : line.startsWith("@@") ? "hunk" : line.startsWith("+") ? "add" : line.startsWith("-") ? "del" : "",
    }));
  }

  return {
    KINDS, CREDENTIALS, TIMEOUT_MODES, kindWord, accessWord, timeoutModeWord, minutesFromSeconds, minutesText,
    podConfig, ttlText, ttlTip, repositories, repositoryLink, devPods, fileList, fileContent, gitOutput,
    repositoryBody, formProblems, timeLeft, phaseState, podHash, parsePodHash, childPath, agentFiles, destroyQuestion, diffLines,
  };
})();

// ---- Connectors page ----

(() => {
  const API = "/api/connectors";
  const L = ConnectorsLogic;
  const enc = encodeURIComponent;
  const state = { repos: [], pods: [], defaults: null, defaultsError: "", github: { configured: false, slug: "" }, loaded: false, error: "", podsLoaded: false, podsError: "", timer: null, key: "" };
  const kinds = $("connector-kinds"), main = $("connector-main");

  const runLabel = (trace) => (runIndex.records.has(trace) ? runIndex.label(trace) : midTruncate(trace, 13));

  async function loadDefaults() {
    try {
      const cfg = L.podConfig(await api("GET", `${API}/devpods/config`));
      if (!cfg) throw new Error("invalid dev pod config response");
      state.defaults = cfg;
      state.defaultsError = "";
    } catch (e) {
      state.defaults = null;
      state.defaultsError = `Cannot load dev pod config: ${e.message}`;
    }
  }

  async function loadRepositories() {
    try { state.repos = L.repositories(await api("GET", `${API}/git/repositories`)); state.error = ""; }
    catch (e) { state.error = `Cannot list the repositories: ${e.message}`; }
    state.loaded = true;
  }

  async function loadGitHubStatus() {
    try {
      const res = await api("GET", `${API}/git/github/status`);
      state.github = { configured: !!res?.configured, slug: String(res?.slug || "") };
    } catch { /* older connector or offline */ }
  }

  async function loadPods() {
    try { state.pods = L.devPods(await api("GET", `${API}/devpods`)); state.podsError = ""; }
    catch (e) { state.podsError = `Cannot list the dev pods: ${e.message}`; }
    state.podsLoaded = true;
  }

  function timeoutControls(idPrefix, seconds, mode, defaults) {
    const defaultMinutes = defaults?.timeoutSeconds > 0 ? String(L.minutesFromSeconds(defaults.timeoutSeconds)) : "";
    const defaultMode = defaults?.timeoutMode || "";
    const minutes = h("input", {
      id: `${idPrefix}-timeout`,
      value: seconds > 0 ? String(L.minutesFromSeconds(seconds)) : "",
      autocomplete: "off", inputMode: "numeric",
      placeholder: defaultMinutes, size: 4, maxLength: 5, className: "connector-idle",
    });
    const modeSelect = h("select", { id: `${idPrefix}-timeout-mode` },
      ...(!defaultMode && !mode ? [h("option", { value: "", selected: true }, "From server config")] : []),
      ...L.TIMEOUT_MODES.map(([value, label]) => h("option", { value, selected: value === (mode || defaultMode) }, label)));
    return { minutes, modeSelect };
  }

  // ---- Repositories ----

  function repositoryTable() {
    if (state.error) return errorPanel(state.error);
    if (!state.loaded) return null;
    if (!state.repos.length) return emptyPanel("No repositories yet");
    return dataTable(["Name", "Kind", "URL", "Default branch", "Access"], state.repos.map((r) => {
      const href = L.repositoryLink(r.url);
      const stop = (event) => event.stopPropagation();
      const link = href ? h("a", { href, target: "_blank", rel: "noopener", onclick: stop, onkeydown: stop, oncontextmenu: stop }, href) : r.url;
      const tr = h("tr", {},
        h("td", {}, r.name),
        h("td", { title: r.githubInstallationId ? `Connected via GitHub App installation ${r.githubInstallationId}` : undefined }, r.githubInstallationId ? "GitHub App" : L.kindWord(r.kind)),
        h("td", { className: "name-cell", dataset: { full: href || r.url } }, link),
        h("td", { className: "opt" }, r.defaultBranch),
        h("td", {}, L.accessWord(r.credential)));
      tr.addEventListener("contextmenu", (ev) => openMenu(ev, [
        ["Edit…", () => editRepository(r), "", `Changes the settings of ${r.name}`],
        ...(r.githubInstallationId ? [["Sync now", () => syncGitHubRepository(r), "", `Polls GitHub events for ${r.name}`]] : []),
        "-",
        ["Delete", () => deleteRepository(r), "danger", `Removes ${r.name} and its stored token`],
        "-",
        ["Connect GitHub App…", startGitHubApp, "", state.github.configured ? "Installs or selects repositories from the Factory GitHub App" : "GitHub App is not configured", !state.github.configured],
        ["Import public GitHub…", importPublicGitHub, "", "Imports and tests a public GitHub repository by URL"],
        ["New repository", () => editRepository(null), "", "Adds a Git repository"],
      ]));
      return clickableRow(tr, () => editRepository(r));
    }), { name: 2, optional: [3] });
  }

  // editRepository opens the form of a repository; null adds a new one. The token is
  // write-only: the field starts empty, and an empty field leaves the stored token as it is.
  function editRepository(repo) {
    const id = (name) => `connector-repo-${name}`;
    const problem = () => h("p", { className: "error-text field-problem", role: "alert", hidden: true });
    const field = (label, control, name, tip = "") => {
      control.id = id(name);
      const says = problem();
      return { box: h("div", { className: "field" }, h("label", { htmlFor: control.id, title: tip || undefined }, label), control, says), says };
    };
    const appBacked = !!repo?.githubInstallationId;
    const name = h("input", { value: repo?.name || "", autocomplete: "off", spellcheck: false, disabled: !!repo, title: repo ? "A repository keeps its name; workflows refer to it" : undefined });
    const kind = h("select", { disabled: appBacked, title: appBacked ? "Managed by GitHub App installation" : undefined }, ...L.KINDS.map(([value, label]) => h("option", { value, selected: value === (repo?.kind || "plain") }, label)));
    const url = h("input", { value: repo?.url || "", autocomplete: "off", spellcheck: false, disabled: appBacked, title: appBacked ? "Managed by GitHub App installation" : undefined, placeholder: "https://github.com/owner/name.git" });
    const branch = h("input", { value: repo?.defaultBranch || "", autocomplete: "off", spellcheck: false, placeholder: "main" });
    const setup = h("input", { value: repo?.setupCommand || "", autocomplete: "off", spellcheck: false, placeholder: "No setup command" });
    const { minutes: timeout, modeSelect: timeoutMode } = timeoutControls("connector-repo", repo?.timeoutSeconds || 0, repo?.timeoutMode, state.defaults);
    const approve = h("input", { type: "checkbox", checked: repo ? repo.approvePublish : false });
    const credential = h("select", { disabled: appBacked, title: appBacked ? "Managed by GitHub App installation" : undefined }, ...L.CREDENTIALS.map(([value, label]) => h("option", { value, selected: value === (repo?.credential || "none") }, label)));
    const token = h("input", { type: "password", autocomplete: "new-password", spellcheck: false });
    // A new repository asks before publishing when it is on GitHub, until the box is changed by hand.
    let approveTouched = !!repo;
    approve.addEventListener("change", () => { approveTouched = true; });
    kind.addEventListener("change", () => { if (!approveTouched) approve.checked = kind.value === "github"; });
    const stored = !!repo && repo.credential !== "none";
    const showToken = () => {
      token.disabled = appBacked || credential.value === "none";
      token.placeholder = appBacked ? "Managed by GitHub App" : credential.value === "none" ? "No token" : stored ? "Unchanged" : "";
      token.title = appBacked ? "GitHub App mints short-lived tokens per operation" : credential.value === "none" ? "Needs an access other than No credential" : "";
      if (token.disabled) token.value = "";
    };
    credential.addEventListener("change", showToken);
    showToken();
    const fields = {
      name: field("Name", name, "name", "What workflows call the repository: lower-case letters, digits, dashes and dots"),
      kind: field("Kind", kind, "kind", "GitHub opens pull requests through GitHub's API; Plain stores a pull request record with a patch"),
      url: field("URL", url, "url", "The address the dev pod clones from, over HTTP or HTTPS"),
      defaultBranch: field("Default branch", branch, "branch", "The branch a work branch may never be"),
      setupCommand: field("Setup command", setup, "setup", "Runs once in a new dev pod after the clone, such as an install of dependencies"),
      timeoutMinutes: field("Timeout (minutes)", timeout, "timeout", "Minutes until an unused or expired dev pod of this repository is shut down"),
      timeoutMode: field("Timeout mode", timeoutMode, "timeout-mode", "Since last usage resets after each agent tool call when no run holds the pod; After start counts from pod creation"),
      credential: field("Access", credential, "credential", "What the token allows: Read clones a private repository, Read and write also pushes the work branch"),
      token: field("Token", token, "token", "Stored as a secret and never shown again; an empty field keeps the stored token"),
    };
    const approveBox = h("div", { className: "field check-field" },
      h("label", { className: "check", htmlFor: id("approve"), title: "Ticked, a push and a pull request wait on Decisions until a person approves them" }, approve, "Ask a person before publishing"));
    approve.id = id("approve");
    const read = () => ({
      name: name.value, kind: kind.value, url: url.value, defaultBranch: branch.value, setupCommand: setup.value,
      timeoutMinutes: timeout.value, timeoutMode: timeoutMode.value, approvePublish: approve.checked, credential: credential.value, token: token.value,
      githubInstallationId: repo?.githubInstallationId || 0, githubRepositoryId: repo?.githubRepositoryId || 0,
    });
    const save = h("button", { type: "button", className: "primary" }, "Save");
    const cancel = h("button", { type: "button", onclick: () => dlg.close() }, "Cancel");
    const submit = async () => {
      const form = read();
      const problems = L.formProblems(form, repo, state.repos.map((r) => r.name));
      for (const [key, f] of Object.entries(fields)) { f.says.textContent = problems[key] || ""; f.says.hidden = !problems[key]; }
      const first = Object.keys(fields).find((key) => problems[key]);
      if (first) { fields[first].box.querySelector("input, select")?.focus(); return; }
      if (save.disabled) return;
      save.disabled = true;
      try {
        await api("PUT", `${API}/git/repositories/${enc(repo?.name || form.name.trim())}`, L.repositoryBody(form));
        dlg.close();
        setSaveState("Saved");
        await loadRepositories();
        render(true);
      } catch (e) { setStatus(`Not saved: ${e.message}`, "error"); }
      finally { save.disabled = false; }
    };
    save.onclick = submit;
    const quickGitHub = !repo ? h("div", { className: "connector-actions" },
      h("button", {
        type: "button",
        disabled: !state.github.configured,
        title: state.github.configured ? "Authorize the Factory GitHub App on GitHub" : "GitHub App is not configured on this Factory",
        onclick: () => { dlg.close(); startGitHubApp(); },
      }, "Connect GitHub App…"),
      h("button", {
        type: "button",
        title: "Import a public GitHub repository URL and test access immediately",
        onclick: () => { dlg.close(); importPublicGitHub(); },
      }, "Import public GitHub…")) : null;
    const body = h("form", { className: "connector-form", onsubmit: (ev) => { ev.preventDefault(); submit(); } },
      quickGitHub,
      fields.name.box, fields.kind.box, fields.url.box, fields.defaultBranch.box, fields.setupCommand.box, fields.timeoutMinutes.box, fields.timeoutMode.box,
      approveBox, fields.credential.box, fields.token.box,
      h("button", { type: "submit", hidden: true, tabIndex: -1, "aria-hidden": "true" })); // Enter in a field saves
    const footer = repo?.githubInstallationId
      ? [h("button", { type: "button", onclick: () => syncGitHubRepository(repo) }, "Sync now"), cancel, save]
      : [cancel, save];
    const dlg = openDialog({ title: repo ? "Edit repository" : "New repository", body, footer });
  }

  async function syncGitHubRepository(repo) {
    try {
      const st = await api("POST", `${API}/git/repositories/${enc(repo.name)}/sync`, {});
      const published = Number(st?.events_published) || 0;
      notify(`Synced ${repo.name} (${published} events total)`);
    } catch (e) { setStatus(`Cannot sync ${repo.name}: ${e.message}`, "error"); }
  }

  async function startGitHubApp() {
    try {
      const res = await api("POST", `${API}/git/github/app/start`);
      if (res?.url) location.assign(res.url);
    } catch (e) { setStatus(`Cannot start GitHub App connection: ${e.message}`, "error"); }
  }

  function importPublicGitHub() {
    const name = h("input", { id: "gh-public-name", autocomplete: "off", spellcheck: false, placeholder: "my-repo" });
    const url = h("input", { id: "gh-public-url", autocomplete: "off", spellcheck: false, placeholder: "https://github.com/owner/repo" });
    const branch = h("input", { id: "gh-public-branch", autocomplete: "off", spellcheck: false, placeholder: "Default branch" });
    const setup = h("input", { id: "gh-public-setup", autocomplete: "off", spellcheck: false, placeholder: "No setup command" });
    const { minutes: timeout, modeSelect: timeoutMode } = timeoutControls("gh-public", 0, "", state.defaults);
    const status = h("p", { className: "error-text field-problem", role: "alert", hidden: true });
    const save = h("button", { type: "button", className: "primary" }, "Test and save");
    const cancel = h("button", { type: "button", onclick: () => dlg.close() }, "Cancel");
    const submit = async () => {
      if (save.disabled) return;
      status.hidden = true;
      save.disabled = true;
      save.textContent = "Testing…";
      try {
        const mins = timeout.value.trim();
        if (mins && !(Number.isInteger(Number(mins)) && Number(mins) >= 1)) throw new Error("Timeout must be whole minutes, 1 or more.");
        await api("POST", `${API}/git/github/public`, {
          name: name.value.trim(), url: url.value.trim(), default_branch: branch.value.trim(),
          setup_command: setup.value.trim(),
          timeout_seconds: mins ? Number(mins) * 60 : undefined,
          timeout_mode: timeoutMode.value,
        });
        dlg.close();
        setSaveState("Saved");
        await loadRepositories();
        render(true);
      } catch (e) {
        status.textContent = e.message;
        status.hidden = false;
      } finally {
        save.disabled = false;
        save.textContent = "Test and save";
      }
    };
    save.onclick = submit;
    const body = h("form", { className: "connector-form", onsubmit: (ev) => { ev.preventDefault(); submit(); } },
      h("div", { className: "field" }, h("label", { htmlFor: name.id }, "Name"), name),
      h("div", { className: "field" }, h("label", { htmlFor: url.id }, "Public GitHub URL"), url),
      h("div", { className: "field" }, h("label", { htmlFor: branch.id }, "Default branch"), branch),
      h("div", { className: "field" }, h("label", { htmlFor: setup.id }, "Setup command"), setup),
      h("div", { className: "field" }, h("label", { htmlFor: timeout.id }, "Timeout (minutes)"), timeout),
      h("div", { className: "field" }, h("label", { htmlFor: timeoutMode.id }, "Timeout mode"), timeoutMode),
      status,
      h("button", { type: "submit", hidden: true, tabIndex: -1, "aria-hidden": "true" }));
    const dlg = openDialog({ title: "Import public GitHub repository", body, footer: [cancel, save] });
  }

  async function openGitHubAppSelect(installationId) {
    let listing;
    try { listing = await api("GET", `${API}/git/github/installations/${enc(installationId)}/repositories`); }
    catch (e) { setStatus(`Cannot load GitHub installation ${installationId}: ${e.message}`, "error"); return; }
    const repos = Array.isArray(listing?.repositories) ? listing.repositories : [];
    if (!repos.length) { setStatus(`No repositories are accessible for GitHub installation ${installationId}`, "error"); return; }
    const repoSelect = h("select", { id: "gh-app-repo" }, ...repos.map((r) => h("option", { value: r.full_name }, r.full_name)));
    const sanitizeName = (full) => String(full || "").split("/").pop().toLowerCase().replace(/[^a-z0-9.-]+/g, "-").replace(/^[.-]+|[.-]+$/g, "");
    const name = h("input", { id: "gh-app-name", autocomplete: "off", spellcheck: false, value: sanitizeName(repos[0].full_name) });
    const branch = h("input", { id: "gh-app-branch", autocomplete: "off", spellcheck: false, value: repos[0].default_branch || "" });
    const setup = h("input", { id: "gh-app-setup", autocomplete: "off", spellcheck: false, placeholder: "No setup command" });
    const { minutes: timeout, modeSelect: timeoutMode } = timeoutControls("gh-app", 0, "", state.defaults);
    const approve = h("input", { id: "gh-app-approve", type: "checkbox", checked: false });
    repoSelect.onchange = () => {
      const picked = repos.find((r) => r.full_name === repoSelect.value);
      name.value = sanitizeName(repoSelect.value);
      branch.value = picked?.default_branch || "";
    };
    const status = h("p", { className: "error-text field-problem", role: "alert", hidden: true });
    const save = h("button", { type: "button", className: "primary" }, "Test and connect");
    const cancel = h("button", { type: "button", onclick: () => dlg.close() }, "Cancel");
    const submit = async () => {
      if (save.disabled) return;
      status.hidden = true;
      save.disabled = true;
      save.textContent = "Testing…";
      try {
        const mins = timeout.value.trim();
        if (mins && !(Number.isInteger(Number(mins)) && Number(mins) >= 1)) throw new Error("Timeout must be whole minutes, 1 or more.");
        await api("POST", `${API}/git/github/app/select`, {
          name: name.value.trim(), installation_id: Number(installationId), full_name: repoSelect.value,
          default_branch: branch.value.trim(), setup_command: setup.value.trim(),
          timeout_seconds: mins ? Number(mins) * 60 : undefined,
          timeout_mode: timeoutMode.value, approve_publish: approve.checked,
        });
        dlg.close();
        setSaveState("Connected");
        await loadRepositories();
        render(true);
      } catch (e) {
        status.textContent = e.message;
        status.hidden = false;
      } finally {
        save.disabled = false;
        save.textContent = "Test and connect";
      }
    };
    save.onclick = submit;
    const body = h("form", { className: "connector-form", onsubmit: (ev) => { ev.preventDefault(); submit(); } },
      h("div", { className: "field" }, h("label", { htmlFor: repoSelect.id }, "GitHub repository"), repoSelect),
      h("div", { className: "field" }, h("label", { htmlFor: name.id }, "Name"), name),
      h("div", { className: "field" }, h("label", { htmlFor: branch.id }, "Default branch"), branch),
      h("div", { className: "field" }, h("label", { htmlFor: setup.id }, "Setup command"), setup),
      h("div", { className: "field" }, h("label", { htmlFor: timeout.id }, "Timeout (minutes)"), timeout),
      h("div", { className: "field" }, h("label", { htmlFor: timeoutMode.id }, "Timeout mode"), timeoutMode),
      h("div", { className: "field check-field" }, h("label", { className: "check", htmlFor: approve.id }, approve, "Ask a person before publishing")),
      status,
      h("button", { type: "submit", hidden: true, tabIndex: -1, "aria-hidden": "true" }));
    const dlg = openDialog({ title: `Connect GitHub App (${listing.account || installationId})`, body, footer: [cancel, save] });
  }

  async function deleteRepository(repo) {
    if (!(await confirmAction(`Delete ${repo.name}?`, "Delete"))) return;
    try {
      await api("DELETE", `${API}/git/repositories/${enc(repo.name)}`);
      setSaveState("Deleted");
    } catch (e) { setStatus(`Not deleted: ${e.message}`, "error"); }
    await loadRepositories();
    render(true);
  }

  // ---- Dev pods ----

  async function destroyPod(pod) {
    if (!(await confirmAction(L.destroyQuestion(pod, runLabel), "Destroy"))) return;
    try {
      await api("DELETE", `${API}/devpods/${enc(pod.id)}`);
      setSaveState("Destroyed");
    } catch (e) { setStatus(`Not destroyed: ${e.message}`, "error"); }
    await loadPods();
    render(true);
  }

  function podTable() {
    if (state.podsError) return errorPanel(state.podsError);
    if (!state.podsLoaded) return null;
    if (!state.pods.length) return emptyPanel("No dev pods");
    const now = Date.now();
    return dataTable(["State", "Name", "Repository", "Work branch", "Runs", "TTL", "Expires", ""], state.pods.map((pod) => {
      const left = L.timeLeft(pod, now);
      const runs = pod.runs.flatMap((trace, i) => [i ? ", " : null, h("a", { href: `#runs/${enc(trace)}`, title: "Opens the run in Runs" }, runLabel(trace))]);
      const destroy = () => destroyPod(pod);
      const tr = h("tr", {},
        h("td", {}, statusChip(L.phaseState(pod.phase), pod.phase)),
        h("td", {}, pod.name || h("span", { className: "muted", title: "The workflow gave this dev pod no name" }, "Unnamed")),
        h("td", {}, pod.repository || h("span", { className: "muted" }, "None")),
        h("td", { className: "name-cell", dataset: pod.workBranch ? { full: pod.workBranch } : undefined }, pod.workBranch || h("span", { className: "muted" }, "None")),
        h("td", { className: "opt" }, runs.length ? runs : h("span", { className: "muted" }, "No runs")),
        h("td", { title: L.ttlTip(pod) || undefined }, L.ttlText(pod)),
        h("td", { title: pod.timeoutMode !== "after_start" && pod.runs.length ? "Kept while a run that uses it is open" : pod.expires ? fullTime(pod.expires) : undefined }, left),
        h("td", { className: "fit connector-actions" },
          h("a", { className: "step-action", href: L.podHash(pod.id), title: pod.repository ? "Opens the pod's files, its commit log and its diff against the source branch" : "Opens the pod's files" }, "View files"),
          h("button", { type: "button", className: "danger", title: pod.repository ? "Deletes the dev pod now; work that was not pushed is lost" : "Deletes the dev pod now; its files are lost", onclick: destroy }, "Destroy")));
      tr.addEventListener("contextmenu", (ev) => openMenu(ev, [
        ["View files", () => { location.hash = L.podHash(pod.id); }, "", pod.repository ? "Opens the pod's files, its commit log and its diff against the source branch" : "Opens the pod's files"],
        "-",
        ["Destroy", destroy, "danger", pod.repository ? "Deletes the dev pod now; work that was not pushed is lost" : "Deletes the dev pod now; its files are lost"],
      ]));
      return tr;
    }), { name: 3, optional: [4] });
  }

  // render draws the page; without force it redraws only when something changed, and never
  // while a menu is open, so the outlined row stays.
  function render(force = false) {
    const key = JSON.stringify([state.repos, state.pods, state.defaults, state.defaultsError, state.error, state.podsError, state.loaded, state.podsLoaded, state.pods.some((p) => p.timeoutMode === "after_start" || !p.runs.length) ? Math.floor(Date.now() / 60000) : 0,
      state.pods.flatMap((p) => p.runs).map(runLabel)]);
    if (!force && (key === state.key || !menu.hidden)) return;
    state.key = key;
    kinds.replaceChildren(h("li", { role: "option", tabIndex: 0, "aria-selected": "true" }, h("div", { className: "row-title" }, "Git")));
    fill(main,
      state.defaultsError ? errorPanel(state.defaultsError) : null,
      h("div", { className: "connector-block" }, h("h3", { className: "section-title connector-title" }, "Repositories"), repositoryTable()),
      h("div", { className: "connector-block" }, h("h3", { className: "section-title connector-title" }, "Dev pods"), podTable()));
  }

  $("connector-new-slot").append(iconButton("plus", "New repository", () => editRepository(null)));
  main.addEventListener("contextmenu", (ev) => {
    if (ev.target.closest("tr")) return;
    openMenu(ev, [
      ["Connect GitHub App…", startGitHubApp, "", state.github.configured ? "Installs or selects repositories from the Factory GitHub App" : "GitHub App is not configured", !state.github.configured],
      ["Import public GitHub…", importPublicGitHub, "", "Imports and tests a public GitHub repository by URL"],
      ["New repository", () => editRepository(null), "", "Adds a Git repository"],
    ]);
  });

  tabs.connectors = {
    show(rest = "") {
      render(true);
      loadDefaults().then(() => Promise.all([loadRepositories(), loadPods(), loadGitHubStatus()])).then(() => render(true));
      runIndex.refresh().then(() => render(), () => {}); // the runs of a pod are named by their workflow
      const query = String(rest || "").split("?")[1] || "";
      if (query) {
        const params = new URLSearchParams(query);
        const installID = params.get("github_installation_id");
        const ghError = params.get("github_error");
        if (ghError) {
          location.replace("#connectors");
          setStatus(ghError, "error");
        } else if (installID) {
          location.replace("#connectors");
          openGitHubAppSelect(installID);
        }
      }
      clearInterval(state.timer);
      // The dev pods are read again every 10 s while the page is open.
      state.timer = setInterval(async () => { if (document.hidden) return; await loadPods(); render(); }, 10000);
    },
    hide() { clearInterval(state.timer); state.timer = null; },
  };
})();

// ---- Dev pod view: the files, the commit log and the diff of one dev pod, read-only ----

(() => {
  const API = "/api/connectors/devpods";
  const L = ConnectorsLogic;
  const enc = encodeURIComponent;
  const LOG = "@log", DIFF = "@diff";
  const state = { id: "", pod: null, pods: [], gone: false, want: { view: "diff", path: "" }, shown: "", seq: 0, timer: null, treeFor: "" };
  const detail = $("devpod-detail");
  const tree = createTree($("devpod-tree"), {
    onSelect(n) {
      if (n.kind === "dir") return; // a folder only opens
      if (n.kind === "pod") { if (n.pod !== state.id) location.hash = L.podHash(n.pod); return; } // a pod row opens its pod; the one on show only folds
      // A file picked under Agent stays marked there, though it is also listed under Filesystem.
      state.agentPick = n.agent ? n.path : "";
      if (n.agent) { location.hash = L.podHash(state.id, { path: n.path }); return; }
      location.hash = L.podHash(state.id, n.id === LOG ? { view: "log" } : n.id === DIFF ? { view: "diff" } : { path: n.id });
    },
  });

  const gone = (e) => e?.status === 404;
  const fileNodes = (dir, list) => list.entries.map((e) => {
    const path = L.childPath(dir, e.name);
    return e.dir
      ? { id: path, label: e.name, kind: "dir", full: e.name, load: async () => fileNodes(path, L.fileList(await api("GET", `${API}/${enc(state.id)}/files?path=${enc(path)}`))) }
      : { id: path, label: e.name, kind: "file", full: e.name, title: formatSize(e.size) };
  });

  function metaLine() {
    const p = state.pod;
    const sep = () => h("span", { className: "sep" }, "·");
    if (!p) return h("div", { className: "run-meta" }, statusChip("idle", "Unknown"));
    const tip = p.repository ? DESTROY_TIP : "Shuts the dev pod down now; its files are lost";
    const info = p.repository
      ? [sep(), h("span", {}, h("span", { className: "muted" }, "Repository "), p.repository),
        sep(), h("span", { title: p.sourceCommit ? `Created from ${p.sourceBranch} at ${p.sourceCommit}` : `Created from ${p.sourceBranch}` }, h("span", { className: "muted" }, "Work branch "), p.workBranch),
        ...(p.sourceCommit ? [sep(), h("span", { title: `Pinned commit on ${p.sourceBranch}: ${p.sourceCommit}` }, h("span", { className: "muted" }, "Commit "), p.sourceCommit.slice(0, 7))] : [])]
      : [...(p.name ? [sep(), h("span", {}, p.name)] : []), sep(), h("span", { className: "muted" }, "No repository")];
    const ttl = L.ttlText(p), left = L.timeLeft(p);
    const ttlParts = [
      ...(ttl ? [sep(), h("span", { title: L.ttlTip(p) || undefined }, h("span", { className: "muted" }, "TTL "), ttl)] : []),
      ...(left ? [sep(), h("span", { title: p.timeoutMode !== "after_start" && p.runs.length ? "Kept while a run that uses it is open" : p.expires ? fullTime(p.expires) : undefined }, h("span", { className: "muted" }, "Expires "), left)] : []),
    ];
    return h("div", { className: "run-meta" },
      statusChip(L.phaseState(p.phase), p.phase), ...info, ...ttlParts,
      h("button", { type: "button", className: "danger pod-destroy", title: tip, onclick: () => destroyPod(p) }, "Destroy"));
  }

  // destroyPod shuts a dev pod down after asking (see ConnectorsLogic.destroyQuestion).
  const DESTROY_TIP = "Shuts the dev pod down now; work that was not pushed is lost";
  async function destroyPod(pod) {
    if (!(await confirmAction(L.destroyQuestion(pod, runLabel), "Destroy"))) return;
    try {
      await api("DELETE", `${API}/${enc(pod.id)}`);
      setSaveState("Destroyed");
    } catch (e) { setStatus(`Not destroyed: ${e.message}`, "error"); return; }
    // From the pod's own view the list opens; the list itself is read again.
    if (state.id) location.hash = "#devpods";
    else { state.shown = ""; showList(state.seq); }
  }

  function showGone() {
    state.gone = true;
    tree.setRoots([]);
    fill(detail, emptyPanel("This dev pod no longer exists"));
  }

  // loadTree lists what the pod view shows in three groups, all open, so it is clear what is
  // what: Git holds the two views read from the pod's history (they are not files), Agent the
  // files in the top folder that instruct agents (AGENTS.md and the like, which are also files
  // of the pod), and Filesystem every folder and file of the pod.
  const GIT = "@git", AGENT = "@agent", FILES = "@files", POD = (id) => `pod:${id}`;
  async function loadTree(seq) {
    const p = state.pod;
    let files = [], agents = [], problem = "";
    try {
      const list = L.fileList(await api("GET", `${API}/${enc(state.id)}/files?path=.`));
      files = fileNodes("", list);
      agents = L.agentFiles(list.entries).map((e) => ({ id: `${AGENT}/${e.name}`, path: e.name, agent: true, label: e.name, kind: "file", full: e.name, title: formatSize(e.size) }));
    }
    catch (e) { if (seq !== state.seq) return; if (gone(e)) { showGone(); return; } problem = e.message; }
    if (seq !== state.seq) return;
    tree.invalidate();
    // The sidebar lists every live dev pod, so another one is a click away; the pod on show is
    // open and holds the groups (Git only when the pod has a repository). A pod that is not on
    // show is a plain row that opens it.
    const groups = [];
    if (p?.repository) {
      const views = [
        { id: DIFF, label: p.sourceBranch ? `Diff against ${p.sourceBranch}` : "Diff", kind: "view", title: "The pod's changes compared with its source branch, as git shows them; not a file" },
        { id: LOG, label: "Commit log", kind: "view", title: "The commits on the work branch, as git lists them; not a file" },
      ];
      groups.push({ id: GIT, label: "Git", kind: "dir", title: "Views of the pod's git history", children: views });
    }
    groups.push(
      { id: AGENT, label: "Agent", kind: "dir", title: "The files in the top folder that instruct agents working in this repository", children: agents },
      { id: FILES, label: "Filesystem", kind: "dir", title: "Every folder and file in the pod's working copy", children: files },
    );
    if (!p?.repository && state.want.view !== "file") {
      const first = files.find((f) => f.kind === "file");
      if (first) state.want = { view: "file", path: first.id };
    }
    const pods = state.pods.some((q) => q.id === state.id) ? state.pods : [...state.pods, ...(p ? [p] : [])];
    tree.setRoots(pods.map((q) => (q.id === state.id
      ? { id: POD(q.id), pod: q.id, label: podLabel(q), kind: "pod", full: podLabel(q), title: podTip(q, "The dev pod on show"), children: groups }
      : { id: POD(q.id), pod: q.id, label: podLabel(q), kind: "pod", full: podLabel(q), title: podTip(q, "Opens this dev pod") })));
    if (problem) setStatus(`Cannot list the files: ${problem}`, "error");
    for (const group of (p?.repository ? [GIT, AGENT, FILES] : [AGENT, FILES])) await tree.reveal([POD(state.id), group]);
    await revealSelection();
  }

  // revealSelection opens the folders above the shown file and marks its row.
  async function revealSelection() {
    const { view, path } = state.want;
    if (view !== "file") {
      if (state.pod?.repository) { await tree.reveal([POD(state.id), GIT]); tree.select(view === "log" ? LOG : DIFF); }
      return;
    }
    if (state.agentPick === path) { await tree.reveal([POD(state.id), AGENT]); tree.select(`${AGENT}/${path}`); return; }
    const parts = path.split("/");
    await tree.reveal([POD(state.id), FILES, ...parts.slice(0, -1).map((_, i) => parts.slice(0, i + 1).join("/"))]);
    tree.select(path);
  }

  function content(view, path, answer) {
    if (view === "file") {
      const file = L.fileContent(answer);
      const note = file.note ? h("p", { className: "evidence-note" }, file.note) : null;
      if (/\.md$/i.test(path)) {
        const shown = textView(file.content, { detectJSON: false });
        return [h("div", { className: "file-head" }, h("h3", { className: "section-title mono" }, path), shown.toggle), note, shown.body];
      }
      if (/\.json$/i.test(path)) {
        const shown = textView(file.content);
        return [h("div", { className: "file-head" }, h("h3", { className: "section-title mono" }, path), shown.toggle), note, shown.body];
      }
      return [h("div", { className: "file-head" }, h("h3", { className: "section-title mono" }, path)), note, h("div", { className: "file-block code source" }, file.content)];
    }
    const output = L.gitOutput(answer);
    if (view === "log") {
      return [h("div", { className: "file-head" }, h("h3", { className: "section-title" }, "Commit log")),
        output.trim() ? h("div", { className: "file-block code source" }, output) : h("p", { className: "muted" }, "No commits")];
    }
    const source = state.pod?.sourceBranch;
    return [h("div", { className: "file-head" }, h("h3", { className: "section-title" }, source ? `Diff against ${source}` : "Diff")),
      output.trim()
        ? h("div", { className: "file-block code source diff" }, ...L.diffLines(output).map((line) => h("span", { className: `diff-line${line.kind ? ` diff-${line.kind}` : ""}` }, `${line.text}\n`)))
        : h("p", { className: "muted" }, "No changes")];
  }

  // loadView reads what the hash names and shows it; a quiet reload redraws only what changed.
  async function loadView(seq, quiet = false) {
    const { view, path } = state.want;
    if (view !== "file" && !state.pod?.repository) {
      const key = JSON.stringify(["no-repo", state.pod]);
      if (key === state.shown) return;
      state.shown = key;
      fill(detail, h("div", { className: "section" }, metaLine(), emptyPanel("No files")));
      return;
    }
    const url = view === "file" ? `${API}/${enc(state.id)}/file?path=${enc(path)}` : `${API}/${enc(state.id)}/${view}`;
    let answer;
    try { answer = await api("GET", url); }
    catch (e) {
      if (seq !== state.seq) return;
      if (gone(e)) { showGone(); return; }
      if (!quiet) fill(detail, h("div", { className: "section" }, metaLine(), errorState(`Cannot read ${view === "file" ? path : view === "log" ? "the commit log" : "the diff"}: ${e.message}`)));
      return;
    }
    if (seq !== state.seq) return;
    const key = JSON.stringify([view, path, answer, state.pod]);
    if (key === state.shown) return;
    state.shown = key;
    fill(detail, h("div", { className: "section" }, metaLine(), content(view, path, answer)));
  }

  async function open(seq) {
    // The pod's repository and branches come from the list of live pods; a pod that is not
    // listed is gone.
    try {
      const pods = L.devPods(await api("GET", API));
      if (seq !== state.seq) return;
      state.pods = pods;
      state.pod = pods.find((p) => p.id === state.id) || null;
      if (!state.pod) { showGone(); return; }
    } catch (e) {
      if (seq !== state.seq) return;
      fill(detail, errorPanel(`Cannot load the dev pod: ${e.message}`));
      return;
    }
    state.gone = false;
    // The tree is built once per pod, and again when the set of live pods changes.
    const treeKey = `${state.id}|${state.pods.map((q) => q.id).join(",")}`;
    if (state.treeFor !== treeKey) { state.treeFor = treeKey; await loadTree(seq); } else await revealSelection();
    if (seq !== state.seq || state.gone) return;
    await loadView(seq);
  }

  // The page without a pod (#devpods, the Factory menu item) lists the live dev pods: one row
  // each in the sidebar and in the table, and a row opens its pod.
  const runLabel = (trace) => (runIndex.records.has(trace) ? runIndex.label(trace) : midTruncate(trace, 13));
  // A dev pod is called by its own name; one a workflow did not name is called by its work
  // branch. The repository it works on is never part of that name: it has its own column and
  // its own labelled place in the pod's status line.
  const podLabel = (p) => p.name || p.workBranch || p.id;
  const podTip = (p, lead) => (p.repository ? `${lead} · Repository ${p.repository}` : `${lead} · No repository`);
  const VIEW_TIP = "Opens the pod's files, its commit log and its diff against the source branch";
  function podList(pods) {
    const now = Date.now();
    return dataTable(["State", "Name", "Repository", "Work branch", "Runs", "TTL", "Expires", ""], pods.map((pod) => {
      const stop = (ev) => ev.stopPropagation();
      const runs = pod.runs.flatMap((trace, i) => [i ? ", " : null, h("a", { href: `#runs/${enc(trace)}`, title: "Opens the run in Runs", onclick: stop, onkeydown: stop }, runLabel(trace))]);
      const viewTip = pod.repository ? VIEW_TIP : "Opens the pod's files";
      const destroyTip = pod.repository ? DESTROY_TIP : "Shuts the dev pod down now; its files are lost";
      const tr = h("tr", {},
        h("td", {}, statusChip(L.phaseState(pod.phase), pod.phase)),
        h("td", {}, pod.name || h("span", { className: "muted", title: "The workflow gave this dev pod no name" }, "Unnamed")),
        h("td", {}, pod.repository || h("span", { className: "muted" }, "None")),
        h("td", { className: "name-cell", dataset: pod.workBranch ? { full: pod.workBranch } : undefined }, pod.workBranch || h("span", { className: "muted" }, "None")),
        h("td", { className: "opt" }, runs.length ? runs : h("span", { className: "muted" }, "No runs")),
        h("td", { title: L.ttlTip(pod) || undefined }, L.ttlText(pod)),
        h("td", { title: pod.timeoutMode !== "after_start" && pod.runs.length ? "Kept while a run that uses it is open" : pod.expires ? fullTime(pod.expires) : undefined }, L.timeLeft(pod, now)),
        h("td", { className: "fit connector-actions" },
          h("a", { className: "step-action", href: L.podHash(pod.id), title: viewTip, onclick: stop, onkeydown: stop }, "View files"),
          h("button", { type: "button", className: "danger", title: destroyTip, onclick: (ev) => { ev.stopPropagation(); destroyPod(pod); }, onkeydown: stop }, "Destroy")));
      tr.addEventListener("contextmenu", (ev) => openMenu(ev, [
        ["View files", () => { location.hash = L.podHash(pod.id); }, "", viewTip],
        "-",
        ["Destroy", () => destroyPod(pod), "danger", destroyTip],
      ]));
      return clickableRow(tr, () => { location.hash = L.podHash(pod.id); });
    }), { name: 3, optional: [4] });
  }
  async function showList(seq, quiet = false) {
    let pods;
    try { pods = L.devPods(await api("GET", API)); }
    catch (e) {
      if (seq !== state.seq) return;
      if (!quiet) { tree.setRoots([]); fill(detail, errorPanel(`Cannot list the dev pods: ${e.message}`)); }
      return;
    }
    if (seq !== state.seq) return;
    const key = JSON.stringify(["list", pods, pods.some((p) => p.timeoutMode === "after_start" || !p.runs.length) ? Math.floor(Date.now() / 60000) : 0, pods.flatMap((p) => p.runs).map(runLabel)]);
    if (key === state.shown) return;
    state.shown = key;
    tree.invalidate();
    tree.setRoots(pods.map((p) => ({ id: POD(p.id), pod: p.id, label: podLabel(p), kind: "pod", full: podLabel(p), title: podTip(p, "Opens this dev pod") })));
    fill(detail, pods.length ? podList(pods) : emptyPanel("No dev pods"));
  }

  tabs.devpods = {
    show(rest) {
      const at = L.parsePodHash(rest);
      if (!at.id) {
        const seq = ++state.seq;
        state.id = ""; state.pod = null; state.treeFor = ""; state.shown = ""; state.gone = false;
        tree.setRoots([]);
        fill(detail);
        showList(seq);
        runIndex.refresh().then(() => { if (seq === state.seq) showList(seq, true); }, () => {}); // the runs of a pod are named by their workflow
        clearInterval(state.timer);
        // The pods are read again every 10 s while the list is open.
        state.timer = setInterval(() => { if (!document.hidden && !state.id) showList(state.seq, true); }, 10000);
        return;
      }
      const seq = ++state.seq;
      if (at.id !== state.id) { state.id = at.id; state.pod = null; state.treeFor = ""; state.shown = ""; tree.setRoots([]); fill(detail); }
      state.want = { view: at.view, path: at.path };
      open(seq);
      runIndex.refresh().catch(() => {}); // Destroy's warning names the run that holds the pod by its workflow
      clearInterval(state.timer);
      // What is shown is read again every 10 s: an agent may be changing the pod meanwhile.
      state.timer = setInterval(() => { if (!document.hidden && !state.gone && state.pod) loadView(state.seq, true); }, 10000);
    },
    hide() { clearInterval(state.timer); state.timer = null; state.seq++; state.treeFor = ""; },
  };
})();
