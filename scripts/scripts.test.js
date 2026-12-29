import assert from "node:assert/strict";
import { existsSync, readFileSync } from "node:fs";
import { spawnSync } from "node:child_process";
import path from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";

const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const read = (file) => readFileSync(path.join(root, file), "utf8");

// cases lists the tests a script dispatches and the node script each runs.
const cases = (script) => [...script.matchAll(/^ {4}([a-z-]+)\) (?:VERIFY_REAL_OPENOBSERVE=1 )?node (scripts\/[a-z0-9-]+\.js)(?: [a-z-]+)? ;;$/gm)].map((m) => [m[1], m[2]]);

test("e2e.sh dispatches the end-to-end tests, each to a script that exists, after a preflight", () => {
  const script = read("scripts/e2e.sh");
  const found = cases(script);
  assert.deepEqual(found.map(([name]) => name), [
    "factory-tools",
    "ui",
    "ui-pages",
    "ui-sweep",
    "pod-isolation",
    "pod-targets",
    "pod-rejection",
    "multi-devpods-parallel",
    "multi-devpods-shared-empty",
    "multi-devpods-empty",
    "multi-devpods",
    "git-providers-live",
    "openobserve",
    "measurements-live",
  ]);
  for (const [, file] of found) assert.ok(existsSync(path.join(root, file)), `${file} exists`);
  assert.match(script, /tests="factory-tools ui multi-devpods pod-targets pod-rejection functions openobserve measurements-live"/, "all of them without a test");
  assert.match(script, /if ! just status >\/dev\/null 2>&1; then\n\s+printf 'The factory is not running: start it with just start\\n' >&2\n\s+exit 1/, "a stopped factory fails at once");
  assert.match(script, /node scripts\/e2e-ui\.js preflight/, "then it must be fully up");
  assert.equal((script.match(/^\s+preflight$/gm) || []).length, 2, "before all tests and before one");
});

test("integration.sh dispatches the integration tests, each to a script that exists, without the cluster", () => {
  const script = read("scripts/integration.sh");
  const found = cases(script);
  assert.deepEqual(found.map(([name]) => name), ["measurements", "factory-tools", "workflow-events", "scheduler", "multi-devpods", "git-providers", "github-connector", "integrations", "functions"]);
  for (const [, file] of found) assert.ok(existsSync(path.join(root, file)), `${file} exists`);
  assert.doesNotMatch(script, /just status|preflight/);
});

test("registry index migration is explicit, authenticated, and wired through just", () => {
  const script = read("scripts/migrate-registry-index.sh");
  const justfile = read("justfile");
  assert.match(script, /FACTORY_REGISTRY_KEY/);
  for (const field of ["reference_warnings", "errors", "unavailable"]) assert.ok(script.includes(`"${field}"`));
  assert.match(script, /if result\[field\] != \[\]:\n\s+raise RuntimeError/);
  assert.match(script, /deployment\/tool-gateway/);
  assert.doesNotMatch(script, /port-forward|get secret/);
  assert.ok(script.indexOf("AGENT_REGISTRY_URL") > script.indexOf("SKILL_REGISTRY_URL"));
  assert.ok(script.indexOf("ORCHESTRATOR_URL") > script.indexOf("AGENT_REGISTRY_URL"));
  assert.match(script, /internal\/config-references\/migrate/);
  assert.match(script, /X-Factory-Registry-Key/);
  assert.match(script, /\/internal\/migrate-index/);
  for (const variable of ["AGENT_REGISTRY_URL", "POLICY_REGISTRY_URL", "SKILL_REGISTRY_URL"]) assert.match(script, new RegExp(variable));
  assert.ok(script.indexOf("POLICY_REGISTRY_URL") < script.lastIndexOf("AGENT_REGISTRY_URL"));
  assert.ok(script.indexOf("SKILL_REGISTRY_URL") < script.lastIndexOf("AGENT_REGISTRY_URL"));
  assert.match(justfile, /\nmigrate-registry-index:\n/);
  assert.match(justfile, /\.\/scripts\/migrate-registry-index\.sh/);
});

test("live registry isolation probe is disposable and wired through just", () => {
  const script = read("scripts/verify-registry-isolation.sh");
  const probe = read("scripts/registry-isolation-probe.py");
  const justfile = read("justfile");
  assert.match(script, /agent_job="factory-isolation-agent-\$probe_suffix"/);
  assert.match(script, /devpod_job="factory-isolation-devpod-\$probe_suffix"/);
  assert.match(script, /exec -i deployment\/tool-gateway/);
  assert.match(script, /\/api\/agents\/agents\/test\/echo\/v2/);
  assert.match(script, /\/blobs\/agents\/test\/echo\/v2\/agent\.json/);
  for (const kind of ["agent", "policy", "skill"]) assert.ok(script.includes(kind + "|$" + kind + "_registry_ip|"));
  assert.match(script, /factory.open-software.dev\/runtime: worker/);
  assert.equal(spawnSync("bash", ["-n", "scripts/verify-registry-isolation.sh"], { cwd: root }).status, 0);
  assert.match(script, /trap cleanup_isolation_probes EXIT/);
  assert.match(probe, /detail in \(401, 403\)/);
  assert.match(justfile, /\n_verify-registry-isolation:\n/);
  assert.match(justfile, /\.\/scripts\/verify-registry-isolation\.sh/);
});

test("just e2e runs the end-to-end tests; the justfile has no other verification targets", () => {
  const justfile = read("justfile");
  assert.match(justfile, /\ne2e:\n {4}@\.\/scripts\/e2e\.sh\n/);
  assert.match(justfile, /"just e2e" "Run the end-to-end tests against the running factory"/);
  assert.deepEqual(justfile.match(/^verify[a-z-]*:/gm) || [], []);
  assert.doesNotMatch(justfile, /ci-checks := "[^"]*e2e/, "end-to-end tests stay out of just ci");
});

test("verifier cleanup handles expected and failed child exits without masking verification", () => {
  const run = (body) => spawnSync("bash", ["-c", `source scripts/port-forward-cleanup.sh\n${body}`], { cwd: root, encoding: "utf8" });

  const terminated = run("sleep 10 & pid=$!\ncleanup_port_forward 0 \"$pid\"");
  assert.equal(terminated.status, 0, terminated.stderr);

  const failed = run("(exit 7) & pid=$!\nsleep 0.05\ncleanup_port_forward 0 \"$pid\"");
  assert.equal(failed.status, 1);
  assert.match(failed.stderr, /already exited with status 7/);

  const preserved = run("sleep 10 & pid=$!\ncleanup_port_forward 23 \"$pid\"");
  assert.equal(preserved.status, 23, preserved.stderr);
});

test("Go formatting uses tracked and new source files without traversing runtime artifacts", () => {
  const script = read("scripts/ci-go.sh");
  const source = script.slice(script.indexOf("format_sources()"), script.indexOf("run_go_vet()"));
  assert.match(source, /ls-files --cached --others --exclude-standard -z/);
  assert.match(source, /services\/\*\*\/\*\.go/);
  assert.match(source, /format_sources -w/);
  assert.match(source, /format_sources -l/);
});
