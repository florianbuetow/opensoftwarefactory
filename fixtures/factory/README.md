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
