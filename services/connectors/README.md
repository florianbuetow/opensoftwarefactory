# Git connections and workspace ownership

Register an existing repository in **Connectors → Git**. The local name is the key used by workflows. Check the instance, namespace, remote ID, clone URL and default branch before saving. Use a new local name for a different remote. Editing a connection must never redirect its stored credential to another project.

| Connection | Selection and identity |
|---|---|
| Plain Git or local Git host | Use the registered URL and the server's default branch. The identity uses the origin and repository path. |
| GitHub | Supply an existing installation ID and select an accessible repository, import a public URL, or use a scoped token. App access is verified with outbound API calls. When an older connection lacks a numeric ID its URL digest is labeled as such. |
| GitLab | Use the hosted or self-managed origin. Nested groups are part of the namespace. Project IDs and merge request IIDs have different scopes. |
| Forgejo and Codeberg | Select the installation or the Codeberg preset. Owner, repository and installation identify the remote. |
| Gitea | Select the Gitea instance and owner. Its activity feed is handled separately from the GitHub feed. |
| Bitbucket Cloud | Use workspace and slug. The Git host and REST API host differ. A scoped basic credential contains the account and token. |
| Azure DevOps Services | Use the organization URL, project and repository ID. The REST adapter targets API 7.1. |

Availability in the selector does not establish hosted parity. Discovery reports provider metadata. Confirm each operation on an authorized existing connection before treating a capability as verified. Do not configure a callback into the Factory, create a temporary project, or publish a repository as part of setup.

## Intake

The Factory initiates provider requests. It uses the repository index and reads registered records by key. A restart rebuilds the index from the flat configuration registry. The normal polling loop never walks the blob store. Use **Sync now** for an explicit poll. A history gap means the provider cannot establish which events were missed. Review that interval against the provider before relying on its history. Azure polling compares each pull request with its last observed revision, including requests created before the current cursor. A pull request snapshot alone cannot recover every intervening push, edit or past comment.

## Workspaces and publication

Independent pods have separate filesystems. In a shared pod, named checkouts under `/workspace` share a trust boundary. Commands can read sibling trees. Choose a separate pod for different trust or network requirements. Workflow steps use ordered upstream aliases, and a team assigns each member a subset. Explicit empty lists grant no workspace access.

A mutation belongs to one physical pod and operation. An unresolved outcome after restart requires reconciliation. Never repeat an uncertain push, request creation or comment blindly. A human decision is scoped to the run, execution, target, request and reviewed revision. A different remote or commit requires new review. The connector never merges requests.

## Verification

Run the controlled suites with `./scripts/integration.sh git-providers`, `./scripts/integration.sh github-connector` and `./scripts/integration.sh multi-devpods`. The opt-in `git-providers-live` mode is a read-only preflight of existing targets. It cannot establish that publication, approval or event delivery works on a hosted installation.
