"""Skill tools served by the tool gateway under the "skills" namespace.

Every public function defined here (name not starting with "_") becomes an MCP
tool at POST /mcp/skills. Its docstring is the description the model sees and
its type hints are the input schema. Saving this file restarts the gateway.
"""

from typing import TYPE_CHECKING, Any, cast

from factory import connectors

if TYPE_CHECKING:
    JsonObject = dict[str, Any]
else:
    JsonObject = dict


def read_skill(pod: str, agent: str, run: str, version: str, skill: str, file: str = "SKILL.md") -> str:
    """Read a text file from a skill carried by this agent.

    pod, agent, run and version are filled in by the system; do not pass them.
    skill is the carried skill's name. file is its relative path and defaults to
    the root SKILL.md. Read that file before using a skill, then follow its
    instructions to read any further files it names.
    Example: read_skill(skill="git", file="release/SKILL.md").
    """
    # The connector service answers read_skill with the text of the file.
    return cast(str, connectors.skill(pod, agent, run, version, skill, "read_skill", {"file": file}))


def run_skill_script(
    pod: str,
    agent: str,
    run: str,
    version: str,
    skill: str,
    script: str,
    args: list[str] | None = None,
    timeout_seconds: int = 0,
    pod_alias: str = "",
    checkout: str = "",
    operation: str = "",
) -> JsonObject:
    """Run one script from a skill carried by this agent in the run's dev pod.

    pod, agent, run, version and timeout_seconds are filled in by the system; do
    not pass them. skill names the carried skill, script is a relative path in
    it, and args are passed directly as separate arguments without a shell.
    The exit code and the retained ends of standard output and error are returned.
    Example: run_skill_script(skill="git", script="release/scripts/tag.sh", args=["1.4.0"]).
    """
    resolved_args = args if args is not None else []
    payload = {"script": script, "args": resolved_args, "timeout_seconds": timeout_seconds}
    if pod_alias or checkout or operation:
        payload.update({"pod_alias": pod_alias, "checkout": checkout, "operation": operation})
    # The connector service answers run_skill_script with a JSON object.
    return cast(JsonObject, connectors.skill(pod, agent, run, version, skill, "run_skill_script", payload))
