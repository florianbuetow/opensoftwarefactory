import assert from "node:assert/strict";
import fs from "node:fs";
import test from "node:test";
import vm from "node:vm";

// The Connectors page and the dev pod view: the adapters that read
// the connector service's answers, and the page running against a small stand-in for the DOM
// and for the helpers of app.js.

const read = (name) => fs.readFileSync(new URL(`web/${name}`, import.meta.url), "utf8");
const plain = (value) => JSON.parse(JSON.stringify(value)); // across the vm realm
const source = read("connectors.js"), app = read("app.js"), html = read("index.html"), style = read("style.css");
const settle = async () => { for (let i = 0; i < 8; i++) await new Promise((done) => setTimeout(done, 0)); };

function logic() {
  const context = { URL, URLSearchParams };
  vm.runInNewContext(`${source.slice(0, source.indexOf("// ---- Connectors page ----"))}\nglobalThis.out = ConnectorsLogic;`, context);
  return context.out;
}

// The answers of the connector service, as its contract gives them.
const REPOS = [
  { name: "site", kind: "github", url: "https://github.com/acme/site.git", default_branch: "trunk", setup_command: "npm ci", timeout_seconds: 2700, timeout_mode: "after_start", approve_publish: true, credential: "read-write" },
  { name: "claims-build", kind: "plain", url: "http://git-host:8080/claims-build.git", default_branch: "main", setup_command: "", timeout_seconds: 1800, timeout_mode: "since_last_usage", approve_publish: false, credential: "none" },
];
const PODS = [
  { id: "pod-1", repository: "claims-build", name: "", source_branch: "main", work_branch: "agent/pay-1a2b3c4d", runs: ["trace-1"], created: "2026-11-17T09:50:00Z", last_activity: "2026-11-17T10:00:00Z", expires: "2026-11-17T10:30:00Z", timeout_seconds: 1800, timeout_mode: "since_last_usage", phase: "Running" },
  { id: "pod-2", repository: "site", name: "nightly", source_branch: "trunk", work_branch: "agent/nightly", runs: [], created: "2026-11-17T10:00:00Z", last_activity: "2026-11-17T10:00:00Z", expires: "2026-11-17T10:30:00Z", timeout_seconds: 1800, timeout_mode: "since_last_usage", phase: "Pending" },
];

// ---- Adapters ----

test("the repositories are read in one place, sorted by name, without any token", () => {
  const { repositories, podConfig, accessWord, kindWord, timeoutModeWord } = logic();
  const list = repositories(REPOS);
  assert.deepEqual(plain(list), [
    { name: "claims-build", kind: "plain", url: "http://git-host:8080/claims-build.git", defaultBranch: "main", setupCommand: "", timeoutSeconds: 1800, timeoutMode: "since_last_usage", approvePublish: false, credential: "none" },
    { name: "site", kind: "github", url: "https://github.com/acme/site.git", defaultBranch: "trunk", setupCommand: "npm ci", timeoutSeconds: 2700, timeoutMode: "after_start", approvePublish: true, credential: "read-write" },
  ]);
  assert.deepEqual(plain(repositories({ repositories: REPOS })), plain(list), "wrapped in an object as well");
  assert.deepEqual(plain(repositories([{ name: "bare", url: "u", token: "secret" }])), [{ name: "bare", kind: "plain", url: "u", defaultBranch: "main", setupCommand: "", timeoutSeconds: 0, timeoutMode: "", approvePublish: false, credential: "none" }], "omits unset timeout values without hardcoded defaults and never copies a token");
  assert.deepEqual(plain(podConfig({ default_timeout_seconds: 900, default_timeout_mode: "after_start" })), { timeoutSeconds: 900, timeoutMode: "after_start" });
  assert.equal(podConfig({ default_timeout_seconds: 0, default_timeout_mode: "after_start" }), null, "rejects non-positive config without fallback");
  assert.equal(podConfig(null), null, "rejects missing config without hardcoded defaults");
  assert.deepEqual(plain(repositories(null)), []);
  assert.deepEqual(plain(repositories([null, {}, "x"])), []);
  assert.deepEqual([accessWord("none"), accessWord("read"), accessWord("read-write"), accessWord(undefined)], ["No credential", "Read", "Read and write", "No credential"]);
  assert.deepEqual([kindWord("github"), kindWord("plain")], ["GitHub", "Plain"]);
  assert.deepEqual([timeoutModeWord("since_last_usage"), timeoutModeWord("after_start"), timeoutModeWord("")], ["Since last usage", "After start", ""]);
});

test("the dev pods are read in one place: the runs that hold one, and when it expires", () => {
  const { devPods, timeLeft, ttlText, phaseState } = logic();
  const pods = devPods(PODS);
  assert.deepEqual(plain(pods[0]), { id: "pod-1", repository: "claims-build", name: "", sourceBranch: "main", sourceCommit: "", workBranch: "agent/pay-1a2b3c4d", runs: ["trace-1"], created: "2026-11-17T09:50:00Z", lastActivity: "2026-11-17T10:00:00Z", expires: "2026-11-17T10:30:00Z", timeoutSeconds: 1800, timeoutMode: "since_last_usage", phase: "Running" });
  assert.equal(devPods([{ ...PODS[0], source_commit: "0123456789abcdef" }])[0].sourceCommit, "0123456789abcdef");
  assert.deepEqual(plain(devPods({ devpods: PODS })), plain(pods));
  assert.deepEqual(plain(devPods([{ id: "p", expires: "0001-01-01T00:00:00Z" }])), [{ id: "p", repository: "", name: "", sourceBranch: "", sourceCommit: "", workBranch: "", runs: [], created: "", lastActivity: "", expires: "", timeoutSeconds: 0, timeoutMode: "", phase: "Unknown" }], "Go's zero time is no time");
  assert.deepEqual(plain(devPods(undefined)), []);
  const now = Date.parse("2026-11-17T10:00:30Z");
  assert.equal(timeLeft(pods[0], now), "Held by a run", "kept while a run that uses it is open");
  assert.equal(timeLeft({ ...pods[0], timeoutMode: "after_start" }, now), "29 min", "after_start keeps counting down while held by a run");
  assert.equal(timeLeft({ ...pods[0], runs: ["a", "b"] }, now), "Held by 2 runs");
  assert.equal(timeLeft(pods[1], now), "29 min");
  assert.equal(timeLeft(pods[1], Date.parse("2026-11-17T10:29:20Z")), "Under 1 min");
  assert.equal(timeLeft(pods[1], Date.parse("2026-11-17T10:31:00Z")), "Expires now");
  assert.equal(timeLeft({ runs: [], expires: "" }, now), "");
  assert.equal(ttlText(pods[0]), "30 min · Since last usage");
  assert.equal(ttlText({ timeoutSeconds: 2700, timeoutMode: "after_start" }), "45 min · After start");
  assert.deepEqual(["Running", "Pending", "Creating", "Terminating", "Missing", "Failed"].map(phaseState), ["done", "running", "running", "idle", "failed", "failed"], "the chips of Cluster");
});

test("the pod's files, a file, and git's text are read in one place", () => {
  const { fileList, fileContent, gitOutput, childPath, diffLines } = logic();
  const list = fileList({ path: ".", truncated: false, entries: [{ name: "verify.sh", type: "file", size: 120 }, { name: "src", type: "dir" }, { name: "README.md", type: "file", size: 9 }, { name: "tests", type: "dir" }] });
  assert.deepEqual(plain(list.entries), [{ name: "src", dir: true, size: 0 }, { name: "tests", dir: true, size: 0 }, { name: "README.md", dir: false, size: 9 }, { name: "verify.sh", dir: false, size: 120 }], "folders first, each by name");
  assert.deepEqual(plain(fileList(null)), { path: "", entries: [], truncated: false });
  assert.deepEqual(plain(fileContent({ path: "src/panel.py", content: "print(1)\n", start_line: 1, end_line: 1, total_lines: 1 })), { path: "src/panel.py", content: "print(1)\n", note: "" });
  assert.equal(fileContent({ content: "x", note: "The content was cut after 20000 of 30000 characters." }).note, "The content was cut after 20000 of 30000 characters.");
  assert.equal(gitOutput({ output: "commit abc\n" }), "commit abc\n");
  assert.equal(gitOutput({}), "");
  assert.equal(childPath("", "src"), "src");
  assert.equal(childPath(".", "src"), "src");
  assert.equal(childPath("src/panel", "view.py"), "src/panel/view.py");
  assert.deepEqual(plain(diffLines("diff --git a/x b/x\n--- a/x\n+++ b/x\n@@ -1 +1 @@\n-old\n+new\n same\n")).map((line) => line.kind), ["head", "head", "head", "hunk", "del", "add", ""]);
});

test("a saved repository sends the contract's fields, and the token only when one was typed", () => {
  const { repositoryBody } = logic();
  const form = { name: "site", kind: "github", url: " https://github.com/acme/site.git ", defaultBranch: "", setupCommand: " npm ci ", timeoutMinutes: "", timeoutMode: "since_last_usage", approvePublish: true, credential: "read-write", token: "" };
  assert.deepEqual(plain(repositoryBody(form)), { kind: "github", url: "https://github.com/acme/site.git", default_branch: "main", setup_command: "npm ci", timeout_mode: "since_last_usage", approve_publish: true, credential: "read-write" },
    "blank timeoutMinutes omits timeout_seconds so the server config default applies, and an empty token leaves the stored token alone");
  assert.equal(repositoryBody({ ...form, token: " ghp_x " }).token, "ghp_x");
  assert.equal("token" in repositoryBody({ ...form, credential: "none", token: "ghp_x" }), false, "no credential, no token");
  assert.equal(repositoryBody({ ...form, timeoutMinutes: "45" }).timeout_seconds, 2700);
  assert.equal(repositoryBody({ ...form, timeoutMode: "after_start" }).timeout_mode, "after_start");
  assert.equal("timeout_mode" in repositoryBody({ ...form, timeoutMode: "" }), false, "empty timeout_mode lets server config apply");
  assert.equal(repositoryBody({ ...form, kind: "other" }).kind, "plain");
  assert.equal(repositoryBody({ ...form, kind: "github", url: "florianbuetow/touchtask" }).url, "https://github.com/florianbuetow/touchtask");
  assert.equal(repositoryBody({ ...form, kind: "github", url: "github.com/florianbuetow/touchtask.git" }).url, "https://github.com/florianbuetow/touchtask.git");
  assert.equal(repositoryBody({ ...form, kind: "github", url: "git@github.com:acme/site.git" }).url, "git@github.com:acme/site.git");
  assert.equal(repositoryBody({ ...form, kind: "plain", url: "owner/repo" }).url, "owner/repo", "plain repositories are not rewritten");
});

test("provider repositories keep their exact installation and remote identity", () => {
  const { repositories, repositoryBody, kindWord, formProblems } = logic();
  const stored = repositories([{ name: "nested", kind: "gitlab", url: "https://gitlab.example/acme/platform/app.git", instance: "https://gitlab.example", namespace: "acme/platform", remote_id: "314", credential: "read" }])[0];
  assert.deepEqual(plain(stored), {
    name: "nested", kind: "gitlab", url: "https://gitlab.example/acme/platform/app.git", instance: "https://gitlab.example",
    namespace: "acme/platform", remoteId: "314", defaultBranch: "main", setupCommand: "", timeoutSeconds: 0, timeoutMode: "", approvePublish: true, credential: "read",
  });
  assert.equal(kindWord("forgejo"), "Forgejo / Codeberg");
  const form = { name: "nested", kind: "gitlab", url: stored.url, instance: stored.instance, namespace: stored.namespace, remoteId: stored.remoteId, defaultBranch: "main", setupCommand: "", timeoutMinutes: "", timeoutMode: "", approvePublish: true, credential: "read", token: "token" };
  assert.deepEqual(plain(formProblems(form, null, [])), {});
  assert.deepEqual(plain(repositoryBody(form)), {
    kind: "gitlab", url: stored.url, instance: stored.instance, namespace: stored.namespace, remote_id: stored.remoteId,
    default_branch: "main", setup_command: "", approve_publish: true, credential: "read", token: "token",
  });
  assert.deepEqual(plain(formProblems({ ...form, instance: "", namespace: "", remoteId: "" }, null, [])), {
    instance: "Enter the provider installation URL.", namespace: "Enter the provider namespace or project.", remoteId: "Enter the provider repository ID.",
  });
});

test("provider discovery keeps capabilities and never copies credentials", () => {
  const { discoveredRepositories } = logic();
  const list = discoveredRepositories({ repositories: [
    { provider: "gitlab", instance: "https://gitlab.example", namespace: "zeta", remote_id: "2", url: "https://gitlab.example/zeta/app.git", default_branch: "main", name: "app", capabilities: { read: true, write: false }, token: "secret" },
    { provider: "gitlab", instance: "https://gitlab.example", namespace: "alpha", remote_id: "1", url: "https://gitlab.example/alpha/app.git", default_branch: "trunk", name: "app", capabilities: { read: true, write: true, review: true } },
  ] });
  assert.deepEqual(plain(list.map((repo) => [repo.namespace, repo.remoteId, repo.defaultBranch, repo.capabilities.write])), [["alpha", "1", "trunk", true], ["zeta", "2", "main", false]]);
  assert.equal(JSON.stringify(list).includes("secret"), false);
});

test("GitHub URLs accept complete and partial forms and derive a valid lowercase name", () => {
  const { normalizeGitHubURL, githubRepoName } = logic();
  assert.equal(normalizeGitHubURL("https://github.com/florianbuetow/touchtask.git", { httpsOnly: true }), "https://github.com/florianbuetow/touchtask.git");
  assert.equal(normalizeGitHubURL("https://github.com/florianbuetow/touchtask/", { httpsOnly: true }), "https://github.com/florianbuetow/touchtask");
  assert.equal(normalizeGitHubURL("https://www.github.com/florianbuetow/touchtask", { httpsOnly: true }), "https://github.com/florianbuetow/touchtask");
  assert.equal(normalizeGitHubURL("http://github.com/florianbuetow/touchtask", { httpsOnly: true }), "https://github.com/florianbuetow/touchtask");
  assert.equal(normalizeGitHubURL("github.com/florianbuetow/touchtask", { httpsOnly: true }), "https://github.com/florianbuetow/touchtask");
  assert.equal(normalizeGitHubURL("www.github.com/florianbuetow/touchtask.git", { httpsOnly: true }), "https://github.com/florianbuetow/touchtask.git");
  assert.equal(normalizeGitHubURL("florianbuetow/touchtask", { httpsOnly: true }), "https://github.com/florianbuetow/touchtask");
  assert.equal(normalizeGitHubURL("/florianbuetow/touchtask.git", { httpsOnly: true }), "https://github.com/florianbuetow/touchtask.git");
  assert.equal(normalizeGitHubURL("git@github.com:florianbuetow/touchtask.git", { httpsOnly: true }), "https://github.com/florianbuetow/touchtask.git");
  assert.equal(normalizeGitHubURL("ssh://git@github.com/florianbuetow/touchtask.git", { httpsOnly: true }), "https://github.com/florianbuetow/touchtask.git");
  // Invalid or non-GitHub inputs pass through unchanged for backend validation.
  assert.equal(normalizeGitHubURL("only-owner", { httpsOnly: true }), "only-owner");
  assert.equal(normalizeGitHubURL("https://gitlab.com/acme/repo", { httpsOnly: true }), "https://gitlab.com/acme/repo");
  assert.equal(normalizeGitHubURL("https://github.com/acme/repo?x=1", { httpsOnly: true }), "https://github.com/acme/repo?x=1");
  // Derived names are lowercased and sanitized.
  assert.equal(githubRepoName("https://github.com/florianbuetow/TouchTask.git"), "touchtask");
  assert.equal(githubRepoName("florianbuetow/My_Repo"), "my-repo");
  assert.equal(githubRepoName("only-owner"), "");
});

test("the repository form names what is missing, by field", () => {
  const { formProblems } = logic();
  const form = { name: "site", kind: "plain", url: "http://git-host:8080/site.git", timeoutMinutes: "", timeoutMode: "since_last_usage", credential: "none", token: "" };
  assert.deepEqual(plain(formProblems(form, null, [])), {});
  assert.deepEqual(plain(formProblems({ ...form, name: " ", url: "" }, null, [])), { name: "Enter a name.", url: "Enter a URL." });
  assert.deepEqual(plain(formProblems({ ...form, name: "My Repo" }, null, [])), { name: "Use lower-case letters, digits, dashes and dots." });
  assert.deepEqual(plain(formProblems(form, null, ["site"])), { name: "site already exists." });
  assert.deepEqual(plain(formProblems({ ...form, timeoutMinutes: "0" }, null, [])), { timeoutMinutes: "Enter whole minutes, 1 or more." });
  // A credential needs a token once: a new repository, or one that had none.
  assert.deepEqual(plain(formProblems({ ...form, credential: "read" }, null, [])), { token: "Enter a token." });
  assert.deepEqual(plain(formProblems({ ...form, credential: "read" }, { name: "site", credential: "none" }, ["site"])), { token: "Enter a token." });
  assert.deepEqual(plain(formProblems({ ...form, credential: "read-write" }, { name: "site", credential: "read" }, ["site"])), {}, "the stored token stays");
});

test("the dev pod view travels in the hash: a file, the commit log, or the diff", () => {
  const { podHash, parsePodHash } = logic();
  assert.equal(podHash("pod-1"), "#devpods/pod-1");
  assert.equal(podHash("pod-1", { view: "log" }), "#devpods/pod-1?view=log");
  assert.equal(podHash("pod-1", { path: "src/a b.py" }), "#devpods/pod-1?path=src%2Fa%20b.py");
  assert.deepEqual(plain(parsePodHash("/pod-1")), { id: "pod-1", path: "", view: "diff" }, "the diff is shown first");
  assert.deepEqual(plain(parsePodHash("/pod-1?view=log")), { id: "pod-1", path: "", view: "log" });
  assert.deepEqual(plain(parsePodHash("/pod-1?path=src%2Fa%20b.py")), { id: "pod-1", path: "src/a b.py", view: "file" });
  assert.deepEqual(plain(parsePodHash("")), { id: "", path: "", view: "diff" });
});

// ---- The pages ----

class FakeNode {
  constructor(tag) {
    this.tag = tag; this.children = []; this.attrs = {}; this.listeners = {}; this.style = {}; this.dataset = {};
    this.hidden = false; this.value = ""; this.text = ""; this.className = "";
    this.classList = { add: (...names) => { this.className = [this.className, ...names].filter(Boolean).join(" "); } };
  }
  adopt(items) { return items.flat().filter((c) => c !== null && c !== undefined && c !== false && c !== "").map((c) => { if (c instanceof FakeNode) c.parentNode = this; return c; }); }
  append(...items) { this.children.push(...this.adopt(items)); }
  replaceChildren(...items) { this.children = this.adopt(items); }
  setAttribute(name, value) { this.attrs[name] = String(value); }
  addEventListener(type, fn) { (this.listeners[type] ||= []).push(fn); }
  querySelector(selector) { const tags = selector.split(",").map((s) => s.trim()); return all(this).slice(1).find((n) => tags.includes(n.tag)) || null; }
  closest(tag) { for (let n = this; n; n = n.parentNode) if (n.tag === tag) return n; return null; }
  focus() { this.focused = true; }
  get textContent() { return this.text || this.children.map((c) => (c instanceof FakeNode ? c.textContent : String(c))).join(""); }
  set textContent(value) { this.text = String(value); this.children = []; }
}
const all = (node) => (node instanceof FakeNode ? [node, ...node.children.flatMap(all)] : []);
const find = (root, check) => all(root).find(check);
const fire = async (node, type, ev = {}) => {
  const event = { target: node, preventDefault() {}, stopPropagation() {}, ...ev };
  if (typeof node[`on${type}`] === "function") node[`on${type}`](event);
  for (const fn of node.listeners[type] || []) fn(event);
  await settle();
};

function pages({ repos = REPOS, pods = PODS, discovered = [], podConfig = { default_timeout_seconds: 1800, default_timeout_mode: "since_last_usage" }, files = {}, fail = {} } = {}) {
  const ids = new Map();
  const byId = (id) => { if (!ids.has(id)) ids.set(id, new FakeNode("div")); return ids.get(id); };
  const calls = [], notices = [], questions = [], menus = [], dialogs = [];
  const answers = { confirm: true };
  const server = { repos: structuredClone(repos), pods: structuredClone(pods) };
  const h = (tag, props = {}, ...children) => {
    const node = new FakeNode(tag);
    for (const [key, value] of Object.entries(props || {})) {
      if (value === undefined || value === null) continue;
      if (key === "dataset") Object.assign(node.dataset, value);
      else if (key.includes("-")) node.setAttribute(key, value);
      else node[key] = value;
    }
    node.append(...children);
    // A select shows its selected option, else its first one, as in a browser.
    if (tag === "select") node.value = (node.children.find((o) => o.selected) || node.children[0])?.value ?? "";
    return node;
  };
  const refuse = (status, message) => Object.assign(new Error(message), { status });
  async function api(method, path, body) {
    calls.push({ method, path, body: body === undefined ? undefined : plain(body) });
    if (fail[path]) throw refuse(...fail[path]);
    const [, rest] = /^\/api\/connectors(.*)$/.exec(path);
    if (method === "GET" && rest === "/git/repositories") return server.repos;
    if (method === "GET" && rest === "/devpods") return server.pods;
    if (method === "GET" && rest === "/devpods/config") return podConfig;
    if (method === "POST" && /^\/git\/providers\/[^/]+\/discover$/.test(rest)) return { repositories: discovered };
    const repo = /^\/git\/repositories\/([^/]+)$/.exec(rest);
    if (repo && method === "PUT") {
      const { token, ...kept } = body; // never returned
      const saved = {
        name: repo[1],
        timeout_seconds: kept.timeout_seconds || podConfig.default_timeout_seconds,
        timeout_mode: kept.timeout_mode || podConfig.default_timeout_mode,
        ...kept,
      };
      server.repos = [...server.repos.filter((r) => r.name !== repo[1]), saved];
      return saved;
    }
    if (repo && method === "DELETE") { server.repos = server.repos.filter((r) => r.name !== repo[1]); return {}; }
    const pod = /^\/devpods\/([^/?]+)(?:\/(files|file|log|diff))?(?:\?path=(.*))?$/.exec(rest);
    if (pod && !server.pods.some((p) => p.id === pod[1])) throw refuse(404, "this dev pod does not exist");
    if (pod && method === "DELETE") { server.pods = server.pods.filter((p) => p.id !== pod[1]); return {}; }
    if (pod && pod[2] === "log") return { output: "commit 0123456789abcdef (HEAD -> agent/pay-1a2b3c4d)\n\n    Show the payment date\n" };
    if (pod && pod[2] === "diff") return { output: files["@diff"] ?? "diff --git a/src/panel.py b/src/panel.py\n@@ -1 +1 @@\n-old\n+new\n" };
    if (pod && pod[2] === "files") {
      const dir = decodeURIComponent(pod[3] || ".");
      return { path: dir, truncated: false, entries: dir === "." ? [{ name: "AGENTS.md", type: "file", size: 365 }, { name: "verify.sh", type: "file", size: 120 }, { name: "src", type: "dir" }] : [{ name: "panel.py", type: "file", size: 9 }] };
    }
    if (pod && pod[2] === "file") return { path: decodeURIComponent(pod[3]), content: "print(1)\n", start_line: 1, end_line: 1, total_lines: 1 };
    throw refuse(404, `${method} ${path}`);
  }
  const trees = [];
  const createTree = (container, { onSelect }) => {
    const tree = { container, roots: [], selected: null, loaded: new Map(), onSelect,
      setRoots(nodes) { tree.roots = nodes; },
      async select(id) { tree.selected = id; },
      async reveal(list) { for (const id of list) { const node = tree.node(id); if (node?.load) tree.loaded.set(id, await node.load()); } },
      invalidate() { tree.loaded.clear(); },
      node(id) { const deep = (n) => [n, ...(n.children || []).flatMap(deep)]; return [...tree.roots.flatMap(deep), ...[...tree.loaded.values()].flat()].find((n) => n.id === id); },
    };
    trees.push(tree);
    return tree;
  };
  const context = {
    console, setTimeout, clearTimeout, structuredClone, URL, URLSearchParams, h, $: byId, api, createTree,
    setInterval: () => 1, clearInterval() {},
    document: { hidden: false },
    location: { hash: "#connectors", replace(hash) { context.location.hash = hash; } },
    tabs: {}, menu: { hidden: true },
    openMenu: (_ev, items) => menus.push(items),
    openDialog: (config) => { const dialog = { ...config, closed: false, close() { dialog.closed = true; } }; dialogs.push(dialog); return dialog; },
    confirmAction: async (question, action) => { questions.push(`${question} [${action}]`); return answers.confirm; },
    setStatus: (text, kind = "") => notices.push({ text, kind }),
    setSaveState: (text = "Saved") => notices.push({ text, kind: "" }),
    iconButton: (name, label, onclick) => h("button", { title: label, onclick }),
    emptyPanel: (title) => h("div", { className: "empty-panel" }, title),
    errorPanel: (message) => h("div", { className: "error-panel" }, message),
    errorState: (message) => h("div", { className: "error-state" }, message),
    statusChip: (state, word) => h("span", { className: `chip chip-${state}` }, word),
    dataTable: (headings, rows) => h("table", {}, h("thead", {}, ...headings.map((t) => h("th", {}, t))), h("tbody", {}, ...rows)),
    clickableRow: (tr, run) => { tr.addEventListener("click", run); return tr; },
    fill: (parent, ...items) => parent.replaceChildren(...items.flat().filter((item) => item !== null && item !== undefined && item !== false)),
    textView: (text) => ({ toggle: h("button", {}, "TXT"), body: h("div", { className: "file-block markdown" }, text) }),
    pretty: (text) => text, fullTime: (iso) => iso, formatSize: (n) => `${n} B`,
    midTruncate: (text, max) => (text.length <= max ? text : `${text.slice(0, max - 1)}…`),
    runIndex: { records: new Map([["trace-1", {}]]), label: () => "Ex06 Implementation · 3 min ago", refresh: async () => {} },
  };
  vm.runInNewContext(source, context);
  const main = byId("connector-main"), detail = byId("devpod-detail");
  const ui = {
    context, calls, notices, questions, menus, dialogs, answers, server, main, detail, tree: trees[0],
    async open() { context.tabs.connectors.show(""); await settle(); },
    async openPod(rest) { context.tabs.devpods.show(rest); await settle(); },
    tables: () => all(main).filter((n) => n.tag === "table"),
    rows: (table) => all(ui.tables()[table]).filter((n) => n.tag === "tr").map((tr) => tr.children.map((td) => td.textContent)),
    row: (table, text) => all(ui.tables()[table]).find((n) => n.tag === "tr" && n.textContent.includes(text)),
    writes: () => calls.filter((c) => c.method !== "GET"),
    // field finds a control of the open repository form by its label.
    field(label) {
      const box = all(dialogs.at(-1).body).find((n) => n.className.split(" ").includes("field") && n.children[0]?.textContent === label);
      assert.ok(box, `field ${label}`);
      return box.querySelector("input, select");
    },
    problems: () => all(dialogs.at(-1).body).filter((n) => n.className.includes("field-problem") && !n.hidden).map((n) => n.textContent),
    async save() { await dialogs.at(-1).footer[1].onclick(); await settle(); },
  };
  return ui;
}

test("Git and MCP share the Connectors menu, with the dev pod view attached to Git", () => {
  const menu = app.slice(app.indexOf("const PAGES = ["), app.indexOf("];", app.indexOf("const PAGES = [")));
  const names = [...menu.matchAll(/name: "([^"]+)"/g)].map((m) => m[1]);
  assert.ok(names.includes("connectors"));
  const groups = app.slice(app.indexOf("const NAV_GROUPS = ["), app.indexOf("];", app.indexOf("const NAV_GROUPS = [")));
  assert.match(groups, /name: "Connectors"[^\n]*pages: \["connectors", "llm-gateway", "mcp-gateway", "tools"\]/);
  assert.match(menu, /\{ name: "connectors", title: "Connectors", icon: "connector", tip: "[^"]+" \}/);
  assert.match(app, /connector: '<path /, "its icon, drawn like the others");
  assert.match(menu, /\{ name: "devpods", title: "Dev Pods", icon: "cluster", tip: "[^"]+" \}/, "the dev pods have a menu item of their own");
  assert.match(groups, /name: "Factory"[^\n]*pages: \[[^\]]*"runs", "devpods"/, "under Runs in the Factory menu");
  assert.doesNotMatch(app, /devpods: \{ name: "devpods"[^}]*menu:/, "no longer a sub-page of Connectors");
  assert.match(html, /<section class="page page-cluster page-connectors" id="tab-connectors" hidden>/);
  assert.match(html, /<section class="page page-cluster page-devpods" id="tab-devpods" hidden>/);
  assert.ok(html.indexOf('src="app.js"') < html.indexOf('src="connectors.js"') && html.indexOf('src="connectors.js"') < html.indexOf('src="workflows.js"'), "loaded before the pages that use its logic");
  for (const page of ["connectors", "devpods"]) assert.match(app, new RegExp(`\\n  ${page}: \\[\\{ column: "\\.list-panel"`), `${page} has a resizable sidebar`);
  assert.match(style, /\.connector-block \{/);
});

test("the page lists the Git repositories and the live dev pods", async () => {
  const ui = pages();
  await ui.open();
  assert.equal(ui.context.$("connector-kinds").textContent, "GitLinearJiraConfluenceTrelloSlackTelegramDiscordTwitch Chat", "Git plus the eight external connector kinds");
  assert.deepEqual(ui.rows(0), [
    ["claims-build", "Plain", "/git/browse/claims-build.git", "main", "No credential"],
    ["site", "GitHub", "https://github.com/acme/site", "trunk", "Read and write"],
  ]);
  const [held, idle] = ui.rows(1);
  // A pod is called by its name, in a column of its own; its repository is never part of it.
  assert.deepEqual(held.slice(0, 7), ["Running", "Unnamed", "claims-build", "agent/pay-1a2b3c4d", "Ex06 Implementation · 3 min ago", "30 min · Since last usage", "Held by a run"]);
  assert.deepEqual(idle.slice(0, 6), ["Pending", "nightly", "site", "agent/nightly", "No runs", "30 min · Since last usage"]);
  assert.equal(held[7], "View filesDestroy");
  const run = find(ui.row(1, "pod-1") || ui.row(1, "agent/pay"), (n) => n.tag === "a" && n.href.startsWith("#runs/"));
  assert.equal(run.href, "#runs/trace-1", "a run links to Runs");
  assert.equal(find(ui.row(1, "agent/pay"), (n) => n.tag === "a" && n.textContent === "View files").href, "#devpods/pod-1");
  assert.doesNotMatch(JSON.stringify(ui.rows(0)), /token/);
});

test("repository links open in the browser without opening the settings row", async () => {
  const ui = pages();
  await ui.open();
  const row = ui.row(0, "claims-build");
  const local = find(row, (node) => node.tag === "a");
  assert.equal(local.href, "/git/browse/claims-build.git");
  assert.equal(local.target, "_blank");
  assert.equal(local.rel, "noopener");
  let stops = 0;
  const stopPropagation = () => { stops++; };
  await fire(local, "click", { stopPropagation });
  await fire(local, "keydown", { key: "Enter", stopPropagation });
  assert.equal(stops, 2);
  assert.equal(ui.dialogs.length, 0);
  await fire(row, "click");
  assert.equal(ui.field("URL").value, "http://git-host:8080/claims-build.git");

  const { repositoryLink } = logic();
  assert.equal(repositoryLink("git@github.com:acme/site.git"), "https://github.com/acme/site");
  assert.equal(repositoryLink("ssh://git@github.com/acme/site.git"), "https://github.com/acme/site");
  assert.equal(repositoryLink("https://git.example.com/group/repo.git"), "https://git.example.com/group/repo.git");
  assert.equal(repositoryLink("https://user:secret@git.example.com/group/repo.git"), "https://git.example.com/group/repo.git");
  assert.equal(repositoryLink("javascript:alert(1)"), "");
});

test("empty lists and a service that does not answer are said in the page's words", async () => {
  const empty = pages({ repos: [], pods: [] });
  await empty.open();
  assert.deepEqual(all(empty.main).filter((n) => n.className === "empty-panel").map((n) => n.textContent), ["No repositories yet", "No dev pods"]);
  const down = pages({ fail: { "/api/connectors/git/repositories": [502, "connection refused"], "/api/connectors/devpods": [502, "connection refused"] } });
  await down.open();
  assert.deepEqual(all(down.main).filter((n) => n.className === "error-panel").map((n) => n.textContent),
    ["Cannot list the repositories: connection refused", "Cannot list the dev pods: connection refused"]);
  const cfgDown = pages({ fail: { "/api/connectors/devpods/config": [503, "config unavailable"] } });
  await cfgDown.open();
  assert.deepEqual(all(cfgDown.main).filter((n) => n.className === "error-panel").map((n) => n.textContent),
    ["Cannot load dev pod config: config unavailable"]);
});

test("server pod config drives timeout placeholders and after_start pods show countdown while held", async () => {
  const custom = pages({
    podConfig: { default_timeout_seconds: 900, default_timeout_mode: "after_start" },
    pods: [{ ...PODS[0], timeout_seconds: 900, timeout_mode: "after_start", expires: new Date(Date.now() + 10 * 60000).toISOString() }],
  });
  await custom.open();
  const [row] = custom.rows(1);
  assert.equal(row[5], "15 min · After start");
  assert.match(row[6], /^\d+ min$/, "after_start keeps counting down even when held by a run");
  await custom.context.$("connector-new-slot").children[0].onclick();
  assert.equal(custom.field("Timeout (minutes)").placeholder, "15");
  assert.equal(custom.field("Timeout mode").value, "after_start");
});

test("a repository is added through the form; the token is sent once and never shown again", async () => {
  const ui = pages();
  await ui.open();
  await ui.context.$("connector-new-slot").children[0].onclick();
  assert.equal(ui.dialogs.at(-1).title, "New repository");
  assert.deepEqual(all(ui.dialogs.at(-1).body).filter((n) => n.tag === "label").map((n) => n.textContent),
    ["Name", "Kind", "URL", "Instance", "Namespace or project", "Repository ID", "Default branch", "Setup command", "Timeout (minutes)", "Timeout mode", "Ask a person before publishing", "Access", "Token"]);
  assert.equal(ui.field("Token").type, "password");
  assert.equal(ui.field("Token").disabled, true, "no credential, no token");
  assert.equal(ui.field("Timeout (minutes)").placeholder, "30", "the default");
  assert.equal(ui.field("Timeout mode").value, "since_last_usage", "the default");
  // Nothing is sent while a field is missing.
  await ui.save();
  assert.deepEqual(ui.problems(), ["Enter a name.", "Enter a URL."]);
  assert.equal(ui.writes().length, 0);
  ui.field("Name").value = "payments";
  ui.field("URL").value = "https://github.com/acme/payments.git";
  ui.field("Kind").value = "github";
  await fire(ui.field("Kind"), "change");
  const approve = find(ui.dialogs.at(-1).body, (n) => n.type === "checkbox");
  assert.equal(approve.checked, true, "a GitHub repository asks before publishing unless the box was changed by hand");
  ui.field("Access").value = "read-write";
  await fire(ui.field("Access"), "change");
  assert.equal(ui.field("Token").disabled, false);
  await ui.save();
  assert.deepEqual(ui.problems(), ["Enter a token."]);
  ui.field("Token").value = "ghp_secret";
  await ui.save();
  assert.deepEqual(ui.writes(), [{ method: "PUT", path: "/api/connectors/git/repositories/payments", body: {
    kind: "github", url: "https://github.com/acme/payments.git", default_branch: "main", setup_command: "", timeout_mode: "since_last_usage", approve_publish: true, credential: "read-write", token: "ghp_secret" } }]);
  assert.equal(ui.dialogs.at(-1).closed, true);
  assert.equal(ui.notices.at(-1).text, "Saved");
  assert.deepEqual(ui.rows(0).map((r) => r[0]), ["claims-build", "payments", "site"]);

  // Editing it: the name is fixed, the token field is empty, and an empty field keeps the token.
  await fire(ui.row(0, "payments"), "click");
  assert.equal(ui.dialogs.at(-1).title, "Edit repository");
  assert.equal(ui.field("Name").disabled, true);
  assert.equal(ui.field("Token").value, "");
  assert.equal(ui.field("Token").placeholder, "Unchanged");
  ui.field("Default branch").value = "trunk";
  ui.field("Timeout (minutes)").value = "45";
  ui.field("Timeout mode").value = "after_start";
  await ui.save();
  assert.deepEqual(ui.writes().at(-1).body, { kind: "github", url: "https://github.com/acme/payments.git", default_branch: "trunk", setup_command: "", timeout_seconds: 2700, timeout_mode: "after_start", approve_publish: true, credential: "read-write" });
  assert.doesNotMatch(JSON.stringify(all(ui.main).map((n) => n.textContent)), /ghp_secret/);
});

test("provider discovery selects an exact remote without exposing the token", async () => {
  const found = { provider: "gitlab", instance: "https://gitlab.example", namespace: "acme/platform", remote_id: "314", url: "https://gitlab.example/acme/platform/app.git", default_branch: "trunk", name: "app", capabilities: { read: true, write: true, review: true } };
  const ui = pages({ discovered: [found] });
  await ui.open();
  await ui.context.$("connector-new-slot").children[0].onclick();
  const parent = ui.dialogs.at(-1);
  const control = (label) => {
    const box = all(parent.body).find((node) => node.className.split(" ").includes("field") && node.children[0]?.textContent === label);
    assert.ok(box, label); return box.querySelector("input, select");
  };
  control("Kind").value = "gitlab";
  await fire(control("Kind"), "change");
  control("Instance").value = found.instance;
  control("Token").value = "discovery-secret";
  const discover = find(parent.body, (node) => node.tag === "button" && node.textContent === "Discover repositories…");
  await fire(discover, "click");
  const selection = ui.dialogs.at(-1);
  assert.equal(selection.title, "Select repository");
  const permissions = find(selection.body, node => node.role === "status" || node.attrs.role === "status");
  assert.match(permissions.textContent, /gitlab.example.*314.*trunk.*Read, Write, Review/);
  assert.ok(!permissions.textContent.includes("discovery-secret"));
  await fire(selection.footer[1], "click");
  assert.equal(control("URL").value, found.url);
  assert.equal(control("Namespace or project").value, found.namespace);
  assert.equal(control("Repository ID").value, found.remote_id);
  assert.equal(control("Default branch").value, "trunk");
  assert.equal(control("Access").value, "read-write");
  assert.deepEqual(ui.writes().at(-1), { method: "POST", path: "/api/connectors/git/providers/gitlab/discover", body: { instance: found.instance, token: "discovery-secret" } });
  assert.equal(JSON.stringify(found).includes("discovery-secret"), false);
});

test("a refused save keeps the form open and names the reason", async () => {
  const ui = pages({ fail: { "/api/connectors/git/repositories/claims-build": [400, "url is required"] } });
  await ui.open();
  await fire(ui.row(0, "claims-build"), "click");
  await ui.save();
  assert.deepEqual(ui.notices.at(-1), { text: "Not saved: url is required", kind: "error" });
  assert.equal(ui.dialogs.at(-1).closed, false);
});

test("deleting a repository and destroying a dev pod ask first", async () => {
  const ui = pages();
  await ui.open();
  const item = async (row, label) => { ui.menus.length = 0; await fire(row, "contextmenu"); return ui.menus.at(-1).find((entry) => Array.isArray(entry) && entry[0] === label); };
  assert.deepEqual(plain((await item(ui.row(0, "site"), "Delete") && ui.menus.at(-1)).map((entry) => (Array.isArray(entry) ? entry[0] : entry))), ["Edit…", "-", "Delete", "-", "Connect GitHub App…", "Import public GitHub…", "New repository"]);
  ui.answers.confirm = false;
  await (await item(ui.row(0, "site"), "Delete"))[1]();
  await settle();
  assert.deepEqual(ui.questions, ["Delete site? [Delete]"]);
  assert.equal(ui.writes().length, 0, "nothing is deleted without the confirmation");
  ui.answers.confirm = true;
  await (await item(ui.row(0, "site"), "Delete"))[1]();
  await settle();
  assert.deepEqual(ui.writes().at(-1), { method: "DELETE", path: "/api/connectors/git/repositories/site", body: undefined });
  assert.equal(ui.notices.at(-1).text, "Deleted");
  assert.deepEqual(ui.rows(0).map((r) => r[0]), ["claims-build"]);

  const destroy = find(ui.row(1, "agent/pay"), (n) => n.tag === "button" && n.textContent === "Destroy");
  ui.answers.confirm = false;
  await destroy.onclick();
  await settle();
  assert.equal(ui.questions.at(-1), "Destroy the dev pod on agent/pay-1a2b3c4d?\nWarning: a run still uses it (Ex06 Implementation · 3 min ago).\nWork that was not pushed is lost. [Destroy]");
  assert.equal(ui.writes().length, 1);
  ui.answers.confirm = true;
  await find(ui.row(1, "agent/pay"), (n) => n.tag === "button" && n.textContent === "Destroy").onclick();
  await settle();
  assert.deepEqual(ui.writes().at(-1), { method: "DELETE", path: "/api/connectors/devpods/pod-1", body: undefined });
  assert.equal(ui.notices.at(-1).text, "Destroyed");
  assert.deepEqual(ui.rows(1).map((r) => r[1]), ["nightly"]);
  assert.deepEqual(plain((await item(ui.row(1, "agent/nightly"), "Destroy") && ui.menus.at(-1)).map((entry) => (Array.isArray(entry) ? entry[0] : entry))), ["View files", "-", "Destroy"]);
});

test("the dev pods are read again every 10 s while the page is open", () => {
  assert.match(source, /state\.timer = setInterval\(async \(\) => \{ if \(document\.hidden\) return; if \(state\.kind === "git"\) await loadPods\(\); else await loadIntegrations\(\); render\(\); \}, 10000\);/);
  assert.match(source, /hide\(\) \{ clearInterval\(state\.timer\); state\.timer = null; \},/);
});

test("the dev pod view shows the diff first, then the commit log and any file, read-only", async () => {
  const ui = pages();
  await ui.openPod("/pod-1");
  // Three groups say what is what: Git holds the two views of the history (not files), Agent the
  // files that instruct agents, Filesystem every folder and file of the pod.
  // The sidebar lists every live pod; the one on show holds the three groups.
  assert.deepEqual(plain(ui.tree.roots.map((n) => [n.id, n.label, n.kind, !!n.children])), [
    ["pod:pod-1", "agent/pay-1a2b3c4d", "pod", true], ["pod:pod-2", "nightly", "pod", false]], "a named pod by its name, an unnamed one by its work branch");
  assert.equal(ui.tree.roots[1].title, "Opens this dev pod · Repository site", "the repository is told apart from the name");
  const shown = ui.tree.roots[0].children;
  assert.deepEqual(plain(shown.map((n) => [n.id, n.label, n.kind])), [["@git", "Git", "dir"], ["@agent", "Agent", "dir"], ["@files", "Filesystem", "dir"]]);
  const [git, agent, files] = shown.map((n) => n.children);
  assert.deepEqual(plain(git.map((n) => [n.label, n.kind])), [["Diff against main", "view"], ["Commit log", "view"]]);
  assert.ok(git.every((n) => /not a file$/.test(n.title)));
  assert.deepEqual(plain(agent.map((n) => [n.id, n.label, n.path])), [["@agent/AGENTS.md", "AGENTS.md", "AGENTS.md"]]);
  assert.deepEqual(plain(files.map((n) => [n.label, n.kind])), [["src", "dir"], ["AGENTS.md", "file"], ["verify.sh", "file"]]);
  assert.equal(ui.tree.selected, "@diff");
  assert.match(ui.detail.textContent, /^Running·Repository claims-build·Work branch agent\/pay-1a2b3c4d·TTL 30 min · Since last usage·Expires .*DestroyDiff against main/, "the status line says which is the repository, branch, TTL and expiry");
  const lines = all(ui.detail).filter((n) => n.className.startsWith("diff-line"));
  assert.deepEqual(lines.map((n) => n.className), ["diff-line diff-head", "diff-line diff-hunk", "diff-line diff-del", "diff-line diff-add"]);
  // A click on a row goes through the hash, so Back returns.
  ui.tree.onSelect(git[1]);
  assert.equal(ui.context.location.hash, "#devpods/pod-1?view=log");
  await ui.openPod("/pod-1?view=log");
  assert.match(ui.detail.textContent, /Commit logcommit 0123456789abcdef/);
  ui.tree.onSelect(files[0]);
  ui.tree.onSelect(shown[0]);
  ui.tree.onSelect(ui.tree.roots[0]);
  assert.equal(ui.context.location.hash, "#devpods/pod-1?view=log", "a folder, a group or the pod on show only opens");
  // Another pod's row opens that pod.
  ui.tree.onSelect(ui.tree.roots[1]);
  assert.equal(ui.context.location.hash, "#devpods/pod-2");
  // A file picked under Agent opens as a file and stays marked there.
  ui.tree.onSelect(agent[0]);
  assert.equal(ui.context.location.hash, "#devpods/pod-1?path=AGENTS.md");
  await ui.openPod("/pod-1?path=AGENTS.md");
  assert.equal(ui.tree.selected, "@agent/AGENTS.md");
  ui.tree.onSelect(files[1]);
  await ui.openPod("/pod-1?path=AGENTS.md");
  assert.equal(ui.tree.selected, "AGENTS.md", "picked under Filesystem, it is marked there");
  // A file in a folder: the folder is opened in the tree and the file is read.
  await ui.openPod("/pod-1?path=src%2Fpanel.py");
  assert.equal(ui.tree.selected, "src/panel.py");
  assert.deepEqual(plain(ui.tree.loaded.get("src").map((n) => n.id)), ["src/panel.py"]);
  assert.match(ui.detail.textContent, /src\/panel\.pyprint\(1\)/);
  assert.deepEqual(ui.calls.filter((c) => c.method !== "GET"), [], "nothing is ever written");
  assert.ok(ui.calls.some((c) => c.path === "/api/connectors/devpods/pod-1/file?path=src%2Fpanel.py"));
  // An unchanged diff or log says so.
  const clean = pages({ files: { "@diff": "" } });
  await clean.openPod("/pod-1");
  assert.match(clean.detail.textContent, /No changes$/);
});

test("a dev pod that no longer exists is said to be gone, plainly", async () => {
  const ui = pages();
  await ui.openPod("/pod-9");
  assert.equal(ui.detail.textContent, "This dev pod no longer exists");
  assert.deepEqual(plain(ui.tree.roots), []);
  // A pod that goes away while it is looked at.
  const live = pages();
  await live.openPod("/pod-1");
  live.server.pods = [];
  await live.openPod("/pod-1?view=log");
  assert.equal(live.detail.textContent, "This dev pod no longer exists");
  // Without a pod in the hash (the Dev Pods menu item) the page lists the live pods: one row
  // each in the sidebar and in the table, and a row opens its pod.
  const list = pages();
  await list.openPod("");
  assert.equal(list.context.location.hash, "#connectors", "the hash is left alone");
  assert.deepEqual(plain(list.tree.roots.map((n) => [n.id, n.label, n.kind])), [
    ["pod:pod-1", "agent/pay-1a2b3c4d", "pod"], ["pod:pod-2", "nightly", "pod"]]);
  const table = all(list.detail).find((n) => n.tag === "table");
  const rows = all(table).filter((n) => n.tag === "tr").map((tr) => tr.children.map((td) => td.textContent));
  assert.deepEqual(rows[0], ["Running", "Unnamed", "claims-build", "agent/pay-1a2b3c4d", "Ex06 Implementation · 3 min ago", "30 min · Since last usage", "Held by a run", "View filesDestroy"]);
  assert.deepEqual(rows[1].slice(1, 3), ["nightly", "site"]);
  assert.equal(find(all(table).filter((n) => n.tag === "tr")[0], (n) => n.tag === "a" && n.textContent === "View files").href, "#devpods/pod-1");
  list.tree.onSelect(list.tree.roots[1]);
  assert.equal(list.context.location.hash, "#devpods/pod-2");
  // No pods: the empty state.
  const none = pages();
  none.server.pods = [];
  await none.openPod("");
  assert.equal(none.detail.textContent, "No dev pods");
});

test("a dev pod is shut down from the Dev Pods list and from its own view, with a warning while a run uses it", async () => {
  const { destroyQuestion } = logic();
  assert.equal(destroyQuestion({ workBranch: "agent/x", runs: [] }), "Destroy the dev pod on agent/x?\nWork that was not pushed is lost.");
  assert.equal(destroyQuestion({ workBranch: "agent/x", runs: ["t1"] }, () => "Build · now"), "Destroy the dev pod on agent/x?\nWarning: a run still uses it (Build · now).\nWork that was not pushed is lost.");
  assert.equal(destroyQuestion({ workBranch: "agent/x", runs: ["t1", "t2"] }), "Destroy the dev pod on agent/x?\nWarning: 2 runs still use it.\nWork that was not pushed is lost.");
  assert.equal(destroyQuestion({ id: "pod-3", name: "scratch", runs: [] }), "Destroy the dev pod scratch?\nIts files are lost.");
  assert.equal(destroyQuestion({ id: "pod-4", runs: [] }), "Destroy this dev pod?\nIts files are lost.");
  // From the list: the pod a run holds warns; declined, nothing is deleted.
  const list = pages();
  await list.openPod("");
  const rowsOf = (ui) => all(all(ui.detail).find((n) => n.tag === "table")).filter((n) => n.tag === "tr");
  const destroy = (tr) => find(tr, (n) => n.tag === "button" && n.textContent === "Destroy");
  list.answers.confirm = false;
  destroy(rowsOf(list)[0]).onclick({ stopPropagation() {} });
  await settle();
  assert.match(list.questions.at(-1), /Warning: a run still uses it \(Ex06 Implementation · 3 min ago\)/);
  assert.deepEqual(list.writes(), []);
  // The pod no run uses asks without a warning; confirmed, it is deleted and the list is read again.
  list.answers.confirm = true;
  destroy(rowsOf(list)[1]).onclick({ stopPropagation() {} });
  await settle();
  assert.equal(list.questions.at(-1), "Destroy the dev pod on agent/nightly?\nWork that was not pushed is lost. [Destroy]");
  assert.deepEqual(list.writes().at(-1), { method: "DELETE", path: "/api/connectors/devpods/pod-2", body: undefined });
  assert.equal(list.notices.at(-1).text, "Destroyed");
  assert.equal(rowsOf(list).length, 1);
  // From the pod's own view: Destroy in its status line, then the list opens.
  const view = pages();
  await view.openPod("/pod-1");
  view.answers.confirm = true;
  find(view.detail, (n) => n.tag === "button" && n.textContent === "Destroy").onclick();
  await settle();
  assert.deepEqual(view.writes().at(-1), { method: "DELETE", path: "/api/connectors/devpods/pod-1", body: undefined });
  assert.equal(view.context.location.hash, "#devpods");
});

test("a dev pod without a repository omits Git views and shows files directly", async () => {
  const noRepoPod = { id: "pod-3", repository: "", name: "", source_branch: "", work_branch: "", runs: [], created: "2026-11-17T10:00:00Z", last_activity: "2026-11-17T10:00:00Z", expires: "2026-11-17T10:30:00Z", timeout_seconds: 1800, timeout_mode: "since_last_usage", phase: "Running" };
  const ui = pages({ pods: [noRepoPod] });
  await ui.open();
  assert.deepEqual(ui.rows(1)[0].slice(0, 5), ["Running", "Unnamed", "None", "None", "No runs"]);

  await ui.openPod("/pod-3");
  assert.deepEqual(plain(ui.tree.roots.map((n) => [n.id, n.label, n.title])), [
    ["pod:pod-3", "pod-3", "The dev pod on show · No repository"],
  ]);
  const groups = ui.tree.roots[0].children;
  assert.deepEqual(plain(groups.map((n) => [n.id, n.label])), [["@agent", "Agent"], ["@files", "Filesystem"]]);
  assert.equal(ui.tree.selected, "AGENTS.md", "opens the first file instead of diff");
  assert.match(ui.detail.textContent, /^Running·No repository·TTL 30 min · Since last usage·Expires .*DestroyAGENTS\.md/);
  assert.equal(ui.calls.some((c) => c.path.endsWith("/diff") || c.path.endsWith("/log")), false, "never requests git views");
});

test("a dev pod with a pinned source commit shows it in the pod view status line", async () => {
  const pinnedPod = { ...PODS[0], id: "pod-4", source_commit: "0123456789abcdef" };
  const ui = pages({ pods: [pinnedPod] });
  await ui.openPod("/pod-4");
  assert.match(ui.detail.textContent, /Commit 0123456/);
});

test("Existing GitHub App installation and public GitHub import work through Connectors", async () => {
  const ui = pages({ repos: [] });
  ui.context.location.assign = (u) => { ui.context.location.assigned = u; };
  const origApi = ui.context.api;
  const ghCalls = [];
  // Wrap api with GitHub connector endpoints.
  const wrapped = async (method, path, body) => {
    ghCalls.push({ method, path, body: body === undefined ? undefined : plain(body) });
    if (method === "GET" && path === "/api/connectors/git/github/status") return { configured: true, slug: "factory-bot" };
    if (method === "GET" && path === "/api/connectors/git/github/installations/42/repositories") {
      return { installation_id: 42, account: "acme", repositories: [{ full_name: "acme/claims", default_branch: "main" }] };
    }
    if (method === "POST" && path === "/api/connectors/git/github/app/select") {
      const saved = { name: body.name, kind: "github", url: "https://github.com/acme/claims.git", default_branch: "main", setup_command: "", timeout_seconds: 1800, timeout_mode: "since_last_usage", approve_publish: !!body.approve_publish, credential: "read-write", github_installation_id: 42, github_repository_id: 9001 };
      ui.server.repos.push(saved);
      return saved;
    }
    if (method === "POST" && path === "/api/connectors/git/github/public") {
      const saved = { name: body.name, kind: "github", url: body.url + ".git", default_branch: "main", setup_command: "", timeout_seconds: 1800, timeout_mode: "since_last_usage", approve_publish: false, credential: "none", github_repository_id: 777 };
      ui.server.repos.push(saved);
      return saved;
    }
    return origApi(method, path, body);
  };
  // Re-create a VM instance with the wrapped GitHub API responses.
  const ids = new Map();
  const byId = (id) => { if (!ids.has(id)) ids.set(id, new FakeNode("div")); return ids.get(id); };
  const dialogs = [], notices = [];
  const ctx = {
    console, setTimeout, clearTimeout, structuredClone, URL, URLSearchParams,
    h: (tag, props = {}, ...children) => {
      const node = new FakeNode(tag);
      for (const [k, v] of Object.entries(props || {})) {
        if (v === undefined || v === null) continue;
        if (k === "dataset") Object.assign(node.dataset, v);
        else if (k.includes("-")) node.setAttribute(k, v);
        else node[k] = v;
      }
      node.append(...children);
      if (tag === "select") node.value = (node.children.find((o) => o.selected) || node.children[0])?.value ?? "";
      return node;
    },
    $: byId, api: wrapped, createTree: () => ({ setRoots() {}, select() {}, reveal() {}, invalidate() {} }),
    setInterval: () => 1, clearInterval() {}, document: { hidden: false },
    location: { hash: "#connectors", replace(h) { ctx.location.hash = h; }, assign(u) { ctx.location.assigned = u; } },
    tabs: {}, menu: { hidden: true }, openMenu() {},
    openDialog: (c) => { const d = { ...c, closed: false, close() { d.closed = true; } }; dialogs.push(d); return d; },
    confirmAction: async () => true,
    setStatus: (text, kind = "") => notices.push({ text, kind }),
    setSaveState: (text = "Saved") => notices.push({ text, kind: "" }),
    iconButton: (n, label, onclick) => { const b = new FakeNode("button"); b.onclick = onclick; return b; },
    emptyPanel: (t) => new FakeNode("div"), errorPanel: (t) => new FakeNode("div"), errorState: (t) => new FakeNode("div"),
    statusChip: () => new FakeNode("span"), dataTable: (_h, rows) => { const t = new FakeNode("table"); t.append(...rows); return t; },
    clickableRow: (tr, fn) => { tr.addEventListener("click", fn); return tr; },
    fill: (parent, ...items) => parent.replaceChildren(...items.flat().filter(Boolean)),
    textView: (text) => ({ toggle: new FakeNode("button"), body: new FakeNode("div") }),
    pretty: (t) => t, fullTime: (t) => t, formatSize: (n) => `${n} B`, midTruncate: (t) => t,
    runIndex: { records: new Map(), label: () => "", refresh: async () => {} },
  };
  vm.runInNewContext(source, ctx);
  ctx.tabs.connectors.show("");
  await settle();
  await byId("connector-new-slot").children[0].onclick();
  find(dialogs.at(-1).body, n => n.tag === "button" && n.textContent === "Connect GitHub App…").onclick();
  const installation = find(dialogs.at(-1).body, n => n.id === "gh-installation");
  const verify = dialogs.at(-1).footer[1];
  for (const invalid of ["0", "-1", "42/other", "9007199254740992"]) {
    installation.value = invalid;
    installation.oninput();
    assert.equal(verify.disabled, true);
  }
  installation.value = "42";
  installation.oninput();
  assert.equal(verify.disabled, false);
  await verify.onclick();
  await settle();
  assert.equal(ctx.location.assigned, undefined);
  assert.equal(dialogs.at(-1).title, "Connect GitHub App (acme)");
  await dialogs.at(-1).footer[1].onclick();
  await settle();
  assert.equal(dialogs.at(-1).closed, true);
  assert.equal(notices.at(-1).text, "Connected");
  assert.equal(ui.server.repos[0].github_installation_id, 42);

  // App-backed repository preserves github_installation_id in repositoryBody and skips token check.
  const { repositories, repositoryBody, formProblems } = logic();
  const parsed = repositories([ui.server.repos[0]])[0];
  assert.equal(parsed.githubInstallationId, 42);
  assert.deepEqual(plain(formProblems(parsed, parsed, ["claims"])), {});
  assert.equal(repositoryBody(parsed).github_installation_id, 42);

  // Public GitHub import accepts partial and complete URLs and auto-fills a valid lowercase name.
  const openImport = async () => {
    const newBtn = byId("connector-new-slot").children[0];
    await newBtn.onclick();
    const importBtn = find(dialogs.at(-1).body, (n) => n.tag === "button" && n.textContent === "Import public GitHub…");
    importBtn.onclick();
    await settle();
    return dialogs.at(-1);
  };

  const partialDlg = await openImport();
  assert.equal(partialDlg.title, "Import public GitHub repository");
  const partialName = find(partialDlg.body, (n) => n.id === "gh-public-name");
  const partialUrl = find(partialDlg.body, (n) => n.id === "gh-public-url");
  partialUrl.value = "florianbuetow/TouchTask";
  await fire(partialUrl, "input");
  assert.equal(partialName.value, "touchtask", "auto-fills a lowercase name from a partial URL");
  await partialDlg.footer[1].onclick();
  await settle();
  assert.equal(partialDlg.closed, true);
  assert.deepEqual(ghCalls.filter((c) => c.method === "POST").at(-1), {
    method: "POST",
    path: "/api/connectors/git/github/public",
    body: { name: "touchtask", url: "https://github.com/florianbuetow/TouchTask", default_branch: "", setup_command: "", timeout_mode: "since_last_usage" },
  });

  const completeDlg = await openImport();
  const completeName = find(completeDlg.body, (n) => n.id === "gh-public-name");
  const completeUrl = find(completeDlg.body, (n) => n.id === "gh-public-url");
  completeName.value = "custom-name";
  await fire(completeName, "input");
  completeUrl.value = "github.com/florianbuetow/touchtask.git";
  await fire(completeUrl, "input");
  assert.equal(completeName.value, "custom-name", "manual name is preserved when URL changes");
  await completeDlg.footer[1].onclick();
  await settle();
  assert.equal(completeDlg.closed, true);
  assert.deepEqual(ghCalls.filter((c) => c.method === "POST").at(-1), {
    method: "POST",
    path: "/api/connectors/git/github/public",
    body: { name: "custom-name", url: "https://github.com/florianbuetow/touchtask.git", default_branch: "", setup_command: "", timeout_mode: "since_last_usage" },
  });
});

test("external integration adapters validate instances, convert minutes to seconds, keep edit secrets optional, and prepare MCP Gateway payloads", () => {
  const { externalProviders, externalInstances, externalStatus, instanceProblems, instanceBody, gatewayServiceName, gatewayServiceBody } = logic();
  const provs = externalProviders([
    { kind: "twitch", display_name: "Twitch Chat", mode: "native", allowlist: ["twitch_send_chat_message"], denylist: ["twitch_update_channel_title"] },
    { kind: "linear", display_name: "Linear", mode: "proxy", config_fields: [{ name: "workspace", label: "Workspace", type: "text", required: true }, { name: "poll_interval_seconds", label: "Poll interval", type: "minutes" }], secret_fields: [{ name: "api_key", label: "API key", type: "password", required: true }] },
  ]);
  assert.deepEqual(provs.map((p) => p.kind), ["linear", "twitch"], "sorted in canonical connector order");

  const insts = externalInstances([{ id: "lin-eng", kind: "linear", name: "Engineering", revision: "r1", config: { workspace: "eng", poll_interval_seconds: 300 }, enabled: true, intake_enabled: true, last_status: { checked_at: "2026-12-03T10:00:00Z", ok: true } }]);
  assert.deepEqual(plain(externalStatus(insts[0])), { tone: "done", label: "Connected", title: "Checked 2026-12-03T10:00:00Z" });

  assert.deepEqual(plain(instanceProblems(provs[0], { id: "BAD", name: "", config: {}, secrets: {} }, null)), {
    id: "Use lowercase letters, digits, or dashes (2-63 chars).",
    name: "Enter a name.",
    "cfg:workspace": "Enter workspace.",
    "sec:api_key": "Enter api key.",
  });
  // Existing edit skips secret requirement when blank, and converts minutes -> seconds.
  assert.deepEqual(plain(instanceProblems(provs[0], { name: "Eng", config: { workspace: "eng", poll_interval_seconds: "5" }, secrets: {} }, insts[0])), {});
  const body = instanceBody(provs[0], { name: "Eng", config: { workspace: "eng", poll_interval_seconds: "5" }, secrets: { api_key: "" }, enabled: true, intakeEnabled: true }, insts[0]);
  assert.deepEqual(plain(body), { kind: "linear", name: "Eng", config: { workspace: "eng", poll_interval_seconds: 300 }, enabled: true, intake_enabled: true, revision: "r1" });

  assert.equal(gatewayServiceName(insts[0]), "ext-linear-lin-eng");
  assert.deepEqual(plain(gatewayServiceBody(provs[1], { id: "tw-1", kind: "twitch" })), {
    mcpconfig: { transport: "streamable-http", url: "http://integrations:8080/api/instances/tw-1/mcp" },
    allowlist: ["twitch_send_chat_message"],
    denylist: ["twitch_update_channel_title"],
  });
});

test("repository and public GitHub import dialogs require confirmation before clicking away", async () => {
  const ui = pages();
  await ui.open();
  await ui.context.$("connector-new-slot").children[0].onclick();
  const repoDlg = ui.dialogs.at(-1);
  assert.equal(repoDlg.title, "New repository");
  assert.equal(typeof repoDlg.beforeClose, "function");

  ui.answers.confirm = false;
  assert.equal(await repoDlg.beforeClose("backdrop"), false, "backdrop click asks and stays open when declined");
  assert.equal(ui.questions.at(-1), "Close without saving? [Close]");
  assert.equal(await repoDlg.beforeClose("cancel"), true, "Cancel on untouched form closes without asking");

  ui.field("Name").value = "touchtask";
  assert.equal(await repoDlg.beforeClose("cancel"), false, "Cancel on dirty form asks before discarding");
  assert.equal(ui.questions.at(-1), "Discard your unsaved changes? [Discard]");
  ui.answers.confirm = true;
  assert.equal(await repoDlg.beforeClose("backdrop"), true, "confirmed backdrop click closes");

  // Public GitHub import dialog also requires confirmation when clicking away.
  const importBtn = find(repoDlg.body, (n) => n.tag === "button" && n.textContent === "Import public GitHub…");
  importBtn.onclick();
  await settle();
  const importDlg = ui.dialogs.at(-1);
  assert.equal(importDlg.title, "Import public GitHub repository");
  assert.equal(typeof importDlg.beforeClose, "function");
  ui.answers.confirm = false;
  assert.equal(await importDlg.beforeClose("backdrop"), false);
  assert.equal(ui.questions.at(-1), "Close without saving? [Close]");
  find(importDlg.body, (n) => n.id === "gh-public-url").value = "florianbuetow/touchtask";
  assert.equal(await importDlg.beforeClose("backdrop"), false);
  assert.equal(ui.questions.at(-1), "Discard your unsaved changes? [Discard]");
  ui.answers.confirm = true;
  assert.equal(await importDlg.beforeClose("backdrop"), true);
});


test("Trello is an MCP-only connector registered explicitly with no initial grants", () => {
  const { externalProviders, instanceBody, gatewayServiceBody } = logic();
  const [meta] = externalProviders([{ kind: "trello", display_name: "Trello", mode: "proxy" }]);
  const instance = instanceBody(meta, { id: "cards", name: "Cards", enabled: true, intakeEnabled: true }, null);
  assert.equal(instance.intake_enabled, false);
  assert.equal(instance.secrets, undefined);
  assert.deepEqual(plain(gatewayServiceBody(meta, instance)), {
    mcpconfig: { transport: "streamable-http", url: "http://integrations:8080/api/instances/cards/mcp" },
    allowlist: [], denylist: [],
  });
});

test("external Save owns the dialog form, surfaces errors, then closes after a successful retry", async () => {
  const ui = pages();
  const submitted = [];
  let refuse = true;
  ui.context.notify = () => {};
  ui.context.document.getElementById = id => find(ui.dialogs.at(-1).body, node => node.id === id);
  ui.context.api = async (method, path, body) => {
    if (path === "/api/integrations/providers") return [{
      kind: "trello", display_name: "Trello", config_fields: [{ name: "client_id", label: "OAuth client ID or authorization URL", type: "text" }],
    }];
    if (method === "POST") {
      submitted.push(body);
      if (refuse) throw new Error("Invalid callback URL");
    }
    return [];
  };
  ui.context.tabs.connectors.show("trello");
  assert.equal(ui.context.$("connector-new-slot").children[0].disabled, true, "wait for the actual provider fields");
  await settle();
  await fire(ui.context.$("connector-new-slot").children[0], "click");
  const dialog = ui.dialogs.at(-1);
  const save = dialog.footer[1];
  assert.equal(save.attrs.form, dialog.body.id);
  await fire(dialog.body, "submit");
  assert.ok(ui.problems().length);
  assert.equal(submitted.length, 0);
  for (const [label, value] of [["ID", "cards"], ["Name", "Cards"], ["OAuth client ID or authorization URL", "client-123"]]) {
    const field = ui.field(label);
    field.value = value;
    await fire(field, "input");
  }
  await fire(dialog.body, "submit");
  assert.equal(dialog.closed, false);
  assert.ok(find(dialog.body, n => !n.hidden && n.textContent === "Invalid callback URL"));
  assert.equal(submitted[0].config.client_id, "client-123");
  assert.equal(submitted[0].intake_enabled, false);
  refuse = false;
  await fire(dialog.body, "submit");
  assert.equal(dialog.closed, true);
  assert.equal(submitted.length, 2);
});
