# Open Software Factory

A thin software factory on a Kubernetes in Docker (KIND) cluster. Temporal workflows chain steps, every handover is a file in a blobstore, agents run against an LLM gateway with MCP tools, and people decide at gates in one factory UI.

```text
                             ┌──────────────────┐
                             │     browser      │
                             └────────┬─────────┘
                                      │
                             ┌────────▼─────────┐         ┌──────────────────┐
                             │    factory-ui    ├────────▶│  Kubernetes API  │
                             └────────┬─────────┘         └──────────────────┘
                                      │
         ┌────────────────────────────┼────────────────────────────┐
┌────────▼─────────┐         ┌────────▼─────────┐         ┌────────▼─────────┐
│   orchestrator   │◀────────┤   tool-gateway   ├────────▶│    registries    │
└────────┬─────────┘         └────────▲─────────┘         │ agents · skills  │
         │ workflows                  │ Factory tools     │     policies     │
┌────────▼─────────┐  polls  ┌────────┴─────────┐         └──────────────────┘
│     temporal     │◀────────┤      agent       ├────────▶ mcp-gateway ───▶ external MCP
└──────────────────┘         └────────┬─────────┘
                                      │ model calls
┌──────────────────┐  traces ┌────────▼─────────┐         ┌──────────────────┐
│   openobserve    │◀────────┤   llm-gateway    ├────────▶│ model providers  │
└──────────────────┘         └──────────────────┘         └──────────────────┘

╔════════════════════════════════════════════════════════════════════════════╗
║      blobstore: every run artifact, agent, policy, task, and template      ║
║    read and written by factory-ui, orchestrator, agent, the registries,    ║
║                   tool-gateway, and mcp-gateway                            ║
╚════════════════════════════════════════════════════════════════════════════╝
```

Agents use [Factory tools](services/tool-gateway/README.md) for management.
The orchestrator records the selected configuration versions at run start.
The worker obtains its assignment through tool-gateway and never connects to
a registry. The operator UI and orchestrator retain their own trusted routes.

## Repository Structure

```
services/
  agent/              Runs agent steps: models via the LLM gateway, tools via MCP (Go)
  blobstore/          Stores every artifact with its creator and trace ID (Go)
  connectors/         Git repositories, dev pods, and the rules for agents working in them (Go)
  devpod/             Image of a dev pod: the sandbox an agent works in (Python)
  evaluation/         Evaluation sets, measurements, prices, and judge extraction (Go)
  factory-ui/         The web UI and the proxy to the service APIs (Go; the UI is in web/)
  git-host/           Demo Git host for local repositories
  integrations/       External connectors for MCP proxying and event intake: Linear, Jira, Confluence, Trello, Slack, Discord, Telegram, and Twitch (Go)
  llm-gateway/        OpenAI-compatible proxy to the model providers (Go)
  mcp-gateway/        MCP passthrough routing, tool filtering, and stdio process management (Go)
  openobserve/        Configuration template for OpenObserve: logs, metrics, and traces
  orchestrator/       Runs the workflows on Temporal: steps, gates, and routes (Go)
  registry/           Agent, policy, and skill versions, each with its own registry deployment (Go)
  tool-gateway/       MCP server for built-in tools and private worker assignments (Python)
infra/
  kind/               KIND cluster configuration
  kubernetes/
    base/             One directory per deployment, including Temporal, JetStream, and the log and telemetry collectors
    overlays/local/   Puts the factory in the opensoftwarefactory namespace and adds the dev pod namespace
scripts/              Node scripts that create the local and cluster configuration
justfile              The commands and the list of services
package.json          Node settings for scripts/ (ES modules, Node 24+)
```

## Prerequisites

- Colima
- Docker CLI
- KIND
- `kubectl`
- `just`
- Node.js 24 or later
- Go 1.26.12 or later
- `uv`
- A local LLM runtime with an OpenAI-compatible API. The default is LM Studio with the model `qwen3.5-9b-mlx` loaded; for another one, see [Using another LLM runtime](#using-another-llm-runtime)

## Commands

Everything is done through the justfile. Do not start, stop or deploy anything by hand.

```
just start            Brings the factory up from any state
just help             Lists every command and what it does
just info             Shows each service's address and whether it is up
just status           Shows the pods and services
```

## Local configuration and data

These folders are on your machine, are mounted into the cluster, and are ignored by Git. `just init` creates the configuration files.

```
services/
  llm-gateway/
    config/           config.yaml: model providers, credentials, and the model names agents use
    logs/             Logs of the LLM gateway
  openobserve/
    config/           openobserve.env: the OpenObserve login and its generated password
    data/             Logs, metrics, and traces
  blobstore/
    data/             Every artifact, agent, policy, workflow version, and MCP gateway setting
  tool-gateway/
    tools/            tools.py: the functions the tool gateway serves
scratch/
  seeds/              Optional seed data; `just sync-seeds` copies it into the cluster
```

Mounts are fixed when the cluster is created. After adding one, delete and create the cluster again.

### Using another LLM runtime

`just init` creates `services/llm-gateway/config/config.yaml` for LM Studio. For another runtime, replace its `providers:` block with one like this, then run `just deploy` if the cluster is already running:

```yaml
providers:
  - name: ollama
    base_url: http://host.lima.internal:11434/v1
    auth:
      type: none
    streaming: true
    models:
      "qwen3:8b": "qwen3:8b"
```

The gateway runs inside the cluster and reaches your machine as `host.lima.internal`, never as `localhost` or `127.0.0.1`. Under `models:`, list each model by the ID the runtime reports at `/v1/models`, and select it for the agents in the Factory UI.

Default ports:

```
LM Studio    1234
Ollama       11434
llama.cpp    8080
vLLM         8000
Jan          1337
```

## Project MCP connectors

In **Connectors**, create an instance, then use **Test**, **Tools** and **Gateway** to check access and register it explicitly. In **MCP Gateway**, review the exact tool allowlist before granting individual tools to an agent. The [service configuration](infra/kubernetes/base/integrations/config.yaml) owns the endpoints.

- [Linear](https://linear.app/docs/mcp) uses a Linear API key or bearer token.
- [Jira Cloud and Confluence Cloud](https://support.atlassian.com/atlassian-ai-gateway/docs/configure-authentication-via-api-token/) use Atlassian MCP v2. Enable API token authentication in Atlassian Administration and supply email and API token. A separate service account key can override MCP authentication while REST polling keeps its own credentials. Generic deferred execution tools are blocked.
- [Trello](https://support.atlassian.com/trello/docs/connect-trello-to-ai-assistants-with-trello-mcp/) uses workspace OAuth. Open the factory at `http://localhost:8082`. For an existing public PKCE client, paste its client ID or Atlassian authorization URL. Register `http://localhost:8082/api/integrations/trello/callback` on that client. The factory uses only the ID and builds a fresh consent request with configured MCP scopes. Leave the field blank for automatic registration. Save the instance, then choose **Authorize**. Credentials are refreshed in Kubernetes Secrets. Trello starts with no allowed tools and has no event intake.
- Chat and streaming connectors (**Slack**, **Discord**, **Telegram**, and **Twitch**) are also available in **Connectors** for event intake and MCP tools.

## Contributing

Contributions are welcome! Rather than submitting code changes, we encourage you to contribute by opening a [GitHub issue](https://github.com/florianbuetow/opensoftwarefactory/issues) with a feature request written as a behavioral specification — describing the behavior, functionality, or feature you want (implementation suggestions are welcome, too).

Reviewing AI-generated code is a bottleneck. Working from specifications instead lets us generate the code ourselves using our own trusted process, and puts you in a position to think at the product level instead of the code level.

## License

PolyForm Noncommercial License 1.0.0. See [LICENSE](LICENSE).
