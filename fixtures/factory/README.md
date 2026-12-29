# Test fixtures

The agents and workflows every test uses, under the group `test`:

- `registry/agents/test/<name>/v1/`: test agents (`agent.json`, `systemprompt.md`).
- `registry/functions/test/<name>/v1/`: test Go WASI function sources (`main.go`, `go.mod`, `function.yaml`); compiled through the production builder during test publication, with generated `.wasm` binaries kept out of Git.
- `orchestrator/test.json`: test workflows, using only test agents and test functions.

`just deploy` publishes them to the factory. Add a new test case here as a new agent or workflow under `test/`. A test starts its own runs of these workflows and ends with `./scripts/e2e.sh ui-sweep`, which removes every test run and fails if one is left; `./scripts/e2e.sh ui` runs them through the running factory and sweeps.


## Factory management tests

The live tests use the LM Studio connector through llm-gateway. The version 2
echo, chat and watcher fixtures and the catalog reader select
`qwen/qwen3.6-35b-a3b`. Earlier versions remain available for replay.
`test/factory-tools` grants the reader only `factory/agent_get`, reads the
pinned echo definition, and pauses for human review. The test cancels the waiting run without approving it, checks the published
event and scoped evidence, and starts `test/review-run@v4`. Its LM Studio
reviewer reads its own input, retrieves the exact source graph and explains
the outcome. The test checks the source trace, status and ordered step IDs
before sweeping both runs.

## Multiple workspaces

The pinned `test/pod-*`, `test/two-pods-*`, `test/parallel-pod-readers` and `test/provider-intake` definitions exercise the workspace contract. The latest versions select the config-driven `test-default` model alias configured in `services/llm-gateway/config/config.yaml` (so switching the local test model requires no fixture version bump). The marker script lives in `registry/skills/test/pod-marker/v1/`. The agent and workflow version numbers are independent. New test behavior gets a new version.

Use `./scripts/e2e.sh multi-devpods-empty` for two independent repository-free pods and one reader. Each pod creates an unpredictable marker. The harness compares both reported values with separate command reads. Use `./scripts/e2e.sh multi-devpods-shared-empty` for sequential, nested and team consumers of independent pods. These checks do not prove Git checkout behavior.

The full `./scripts/e2e.sh multi-devpods` suite requires permanent, preconfigured test connections named `test-web`, `test-api` and `test-lib`. Each must point to its corresponding existing local Git host repository on `main`, with the expected two-commit marker history, `evidence/id.txt`, `evidence/protected.txt` and `check.sh`. The current marker must be `web-2`, `api-2` or `lib-2`. Reader-only tests also need the baseline `evidence/receipt.txt`. The web check should read the adjacent library in a shared build. The library is read-only. The suite never creates, replaces or deletes projects or connections.

Run live checks serially with an empty test-run baseline. The sweep removes all test-group runs. Preserve unrelated pods and holds. A missing permanent connection is a verification gap. Never use a personal repository as a substitute.


The additional local suites all use the same test group. Run `./scripts/e2e.sh multi-devpods-parallel` for concurrent readers, `./scripts/e2e.sh pod-isolation` for a denied write, `./scripts/e2e.sh pod-targets` for opposite command, script and chat targets, explicit stop and cancellation, and `./scripts/e2e.sh pod-rejection` for two generations of the writer. Results under `tmp/acceptance/` contain the trace IDs, physical targets and observed test outcomes. Each live suite checks its own runs before sweeping.
