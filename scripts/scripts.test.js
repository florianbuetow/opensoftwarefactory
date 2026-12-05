import assert from "node:assert/strict";
import { existsSync, readFileSync } from "node:fs";
import { spawnSync } from "node:child_process";
import path from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";

const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const read = (file) => readFileSync(path.join(root, file), "utf8");

// cases lists the tests a script dispatches and the node script each runs.
const cases = (script) => [...script.matchAll(/^ {4}([a-z-]+)\) (?:VERIFY_REAL_OPENOBSERVE=1 )?node (scripts\/[a-z0-9-]+\.js)(?: [a-z]+)? ;;$/gm)].map((m) => [m[1], m[2]]);

test("e2e.sh dispatches the end-to-end tests, each to a script that exists, after a preflight", () => {
  const script = read("scripts/e2e.sh");
  const found = cases(script);
  assert.deepEqual(found.map(([name]) => name), ["ui", "ui-pages", "ui-sweep", "openobserve", "measurements-live"]);
  for (const [, file] of found) assert.ok(existsSync(path.join(root, file)), `${file} exists`);
  assert.match(script, /tests="ui openobserve measurements-live"/, "all of them without a test");
  assert.match(script, /if ! just status >\/dev\/null 2>&1; then\n\s+printf 'The factory is not running: start it with just start\\n' >&2\n\s+exit 1/, "a stopped factory fails at once");
  assert.match(script, /node scripts\/e2e-ui\.js preflight/, "then it must be fully up");
  assert.equal((script.match(/^\s+preflight$/gm) || []).length, 2, "before all tests and before one");
});

test("integration.sh dispatches the integration tests, each to a script that exists, without the cluster", () => {
  const script = read("scripts/integration.sh");
  const found = cases(script);
  assert.deepEqual(found.map(([name]) => name), ["measurements", "workflow-events", "scheduler", "github-connector", "integrations"]);
  for (const [, file] of found) assert.ok(existsSync(path.join(root, file)), `${file} exists`);
  assert.doesNotMatch(script, /just status|preflight/);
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
