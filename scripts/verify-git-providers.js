// Deterministic provider contract verification. Every endpoint is an in-process fixture.
// This suite never contacts a hosted Git provider or creates a callback into the Factory.
import { execFileSync } from "node:child_process";
import { existsSync } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const run = (command, args, cwd = root) => execFileSync(command, args, { cwd, stdio: "inherit", env: process.env });

run("go", ["test", "-run", "TestProvider|TestRepositories|TestRepositoryDefaults", "./..."], path.join(root, "services/connectors"));
run("go", ["test", "-run", "TestGitProviderBindings", "."], path.join(root, "services/orchestrator"));
const python = [process.env.PYTHON, ...(process.env.PATH || "").split(path.delimiter).map((dir) => path.join(dir, "python3"))]
  .filter((candidate, index, all) => candidate && all.indexOf(candidate) === index && existsSync(candidate))
  .find((candidate) => {
    try { return Number(execFileSync(candidate, ["-c", "import sys; print(sys.version_info.minor if sys.version_info.major == 3 else 0)"], { encoding: "utf8" }).trim()) >= 12; }
    catch { return false; }
  });
if (!python) throw new Error("provider credential tests require Python 3.12 or newer");
run(python, ["-m", "unittest", "test_githelper.CredentialUnitTest"], path.join(root, "services/devpod/tests"));
run("node", ["--test", "services/factory-ui/connectors_ui_test.mjs", "services/factory-ui/intake_ui_test.mjs"]);
run("node", ["scripts/verify-integrations.js", "git-providers"]);
console.log("PASS: provider discovery, identity, credentials, change requests, polling, scoped intake filters, and Connectors UI contracts");
