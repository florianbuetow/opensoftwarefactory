# Open Software Factory agent guidance

Read [INTENT.md](INTENT.md) and [CONSTITUTION.md](CONSTITUTION.md) before any work.

- Manage the local cluster only through justfile targets, never with raw `docker`, `kind`, or `kubectl` commands that start, stop, kill, or delete things. `just help` lists the targets.
- Helper scripts live in [scripts/](scripts/); run them as `./scripts/<name>.sh` from the repository root. `just e2e` (`./scripts/e2e.sh`) runs the end-to-end tests, which need the running factory and fail unless it is fully up; `./scripts/integration.sh` runs the integration tests, which need no cluster.
- Before any work on the Factory UI, read [the UI design guide](UXDESIGN.md).
- Test only with the agents and workflows of the group `test` in [fixtures/factory](fixtures/factory/README.md); add new test cases there. A test starts its own runs and ends with `./scripts/e2e.sh ui-sweep`, which removes every test run and fails if one is left.
- Complete authorized implementation, verification, and local deployment without a permission handoff. Preserve unrelated work. Report actual validation evidence and any remaining gaps.
- Never attribute the AI in any git commit: no `Co-Authored-By`, `Generated with`, or similar trailer, and no AI name in commit messages or authorship.

## 1. Think Before Coding

**Pick sensible defaults. Surface tradeoffs inline. Only stop for real blockers.**

Before implementing:
- State your assumptions explicitly. When there is a clear conflict with [INTENT.md](INTENT.md) or [CONSTITUTION.md](CONSTITUTION.md), stop and ask.
- If multiple interpretations exist for a reversible choice, pick the simplest one that fits [INTENT.md](INTENT.md) and [CONSTITUTION.md](CONSTITUTION.md) and note the choice in your response.
- If a simpler approach exists, say so. Push back when warranted.
- Stop and ask only when an action is irreversible/destructive or a required input cannot be inferred from the codebase.

## 2. Simplicity First

**Minimum code that solves the problem. Nothing speculative.**

- Only add features, controls, or settings the user explicitly requested or authorized.
- No abstractions for single-use code.
- No "flexibility" or "configurability" that wasn't requested.
- No error handling for impossible scenarios.
- If you write 200 lines and it could be 50, rewrite it.

Ask yourself: "Would a senior engineer say this is overcomplicated?" If yes, simplify.

## 3. Surgical Changes

**Touch only what you must. Clean up only your own mess.**

When editing existing code:
- Don't "improve" adjacent code, comments, or formatting.
- Don't refactor things that aren't broken.
- Match existing style, even if you'd do it differently.
- If you notice unrelated dead code, mention it - don't delete it.

When your changes create orphans:
- Remove imports/variables/functions that YOUR changes made unused.
- Don't remove pre-existing dead code unless asked.

The test: Every changed line should trace directly to the user's request.

## 4. Goal-Driven Execution

**Define success criteria. Loop until verified.**

Transform tasks into verifiable goals:
- "Add validation" → "Write tests for invalid inputs, then make them pass"
- "Fix the bug" → "Write a test that reproduces it, then make it pass"
- "Refactor X" → "Ensure tests pass before and after"

For multi-step tasks, state a brief plan:
```
1. [Step] → verify: [check]
2. [Step] → verify: [check]
3. [Step] → verify: [check]
```

Strong success criteria let you loop independently. Weak criteria ("make it work") require constant clarification.

---

**These guidelines are working if:** fewer unnecessary changes in diffs, fewer rewrites due to overcomplication, and autonomous execution without unnecessary back-and-forth.
