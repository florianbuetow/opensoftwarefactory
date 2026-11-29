# Intent

> What the Open Software Factory is, who it is for, and what is in and out of scope. For non-negotiable architectural and engineering invariants, see [CONSTITUTION.md](CONSTITUTION.md).

A software factory provides governance, observability, cost and metric tracking, and self-inspection of agents, skills, workflows, and artifacts to enable analytics and self-improvement of agents, workflows, skills, etc.

The open software factory is a platform that provides the ability to define and run agentic workflows with observability, tracing, and evals support built in. These properties distinguish it from a local Claude Code or Codex CLI setup and are one of the main reasons for creating the software factory.

Users will be software engineers and product managers running a local open software factory on their laptop or who want to experiment with an open software factory. Users are not expected to work on the factory itself, but rather implement agents and workflows to run tasks through the factory.

## What it is

A thin software factory: a local Kubernetes cluster of small services where pinned agent definitions turn inputs into artifacts through configurable workflows. Every handover is a blob with a creator and a trace ID. People decide at gates. The factory UI is the single operator surface.

## Technologies

All services in the open software factory run in KIND (Kubernetes in Docker) such that the factory can be run on a laptop computer.

When forced to choose a technology for a new feature or functionality within the open software factory, the goal must always be to choose the least complex tool that can do the job well. Example: We've chosen SQLite over Postgres because it is much more lightweight and easy to use.

## Functional requirements

+ Every run in the open software factory must be fully logged with a unique trace-id. Reason: This enables the factory and humans to inspect runs and identify common issues and fix them.
+ Support for agentic workflows (graphs)
+ Support for an MCP gateway to equip agents with MCP tools
+ Support for factory tools to enable agents to interact with functionalities of the factory directly
+ Support for agent skills
+ Support for human-in-the-loop nodes (human quality gate) in workflows to make decisions or chat with an AI to collaborate on creating a document that gets passed to the next node in a workflow.

+ Ability to submit work to a workflow and watch its runs finish.
+ Ability to inspect what a run produced: every artifact, who made it, in order.
+ Ability to edit a workflow graph; pick agents per step.
+ Ability to edit an agent or policy as a new version.
+ Ability to check the cluster and read a pod's logs.
+ Coherent user experience and UI design across all pages, modals, popups, UI elements etc.
+ Ability to follow and inspect live workflow runs as they happen.
+ The UI must be fast and responsive and update automatically to show the latest information, for example during workflow runs.

## Non-functional requirements

+ All configuration files of the open software factory must be mapped to the host filesystem for easy inspection.

## Non-goals

+ The factory is an educational tool: we are not concerned about production readiness or production hardening
+ We are not concerned about data redundancy
+ We are not concerned about security
+ We are not concerned about scalability beyond a single laptop setup

