#!/usr/bin/env bash
# Choose a zip from backups/ and restore its agents, teams, workflows, skills, policies,
# LLM gateway, MCP gateway, connectors, schedules, intake triggers, templates, measurement
# config, and service config, replacing the current ones. Restarts the services that read
# them when the cluster runs.
set -euo pipefail
cd "$(dirname "$0")/.."
context=$1
namespace=$2

shopt -s nullglob
archives=(backups/*.zip)
if [ "${#archives[@]}" -eq 0 ]; then
    printf "\033[0;31m✗ No backups found in backups/\033[0m\n" >&2
    exit 1
fi
# Newest first.
IFS=$'\n' archives=($(printf '%s\n' "${archives[@]}" | sort -r)); unset IFS

printf "Available backups:\n"
for index in "${!archives[@]}"; do
    printf "  %d) %s\n" "$((index + 1))" "${archives[$index]}"
done
read -r -p "Select a backup to restore (number): " choice
if ! [[ "$choice" =~ ^[0-9]+$ ]] || [ "$choice" -lt 1 ] || [ "$choice" -gt "${#archives[@]}" ]; then
    printf "\033[0;31m✗ Invalid choice: %s\033[0m\n" "$choice" >&2
    exit 1
fi
archive=${archives[$((choice - 1))]}

kinds="agents functions teams workflows skills policies llm-gateway mcp-gateway connectors schedules intake-bindings templates measurement-config .skill-files"
staging=$(mktemp -d)
trap 'rm -rf "$staging"' EXIT
unzip -q "$archive" -d "$staging"

printf "\n\033[0;33mWarning: this overwrites the current factory configuration with %s:\033[0m\n" "$archive"
for kind in $kinds; do
    if [ -d "$staging/blobstore/objects/$kind" ]; then printf "  %s\n" "$kind"; fi
done
for dir in "$staging"/config/services/*/config; do
    printf "  %s\n" "${dir#"$staging"/config/}"
done
read -r -p "Type yes to overwrite: " answer
if [ "$answer" != "yes" ]; then
    printf "\033[0;33mRestore cancelled; nothing was changed\033[0m\n"
    exit 1
fi

for part in meta objects; do
    for kind in $kinds; do
        dir="$staging/blobstore/$part/$kind"
        [ -d "$dir" ] || continue
        target="services/blobstore/data/$part/$(basename "$dir")"
        mkdir -p "$target"
        find "$target" -mindepth 1 -delete
        cp -R "$dir/." "$target/"
    done
done
for dir in "$staging"/config/services/*/config; do
    target=${dir#"$staging"/config/}
    mkdir -p "$target"
    cp -R "$dir/." "$target/"
done
for kind in $kinds; do
    if [ -d "$staging/blobstore/objects/$kind" ]; then printf "  \033[0;32m✓\033[0m %s\n" "$kind"; fi
done
for dir in "$staging"/config/services/*/config; do
    printf "  \033[0;32m✓\033[0m %s\n" "${dir#"$staging"/config/}"
done

if kubectl --context "$context" --request-timeout=5s get namespace "$namespace" >/dev/null 2>&1; then
    printf "Restarting services so they load the restored configuration.\n"
    deployments="blobstore agent-registry policy-registry skill-registry tool-gateway mcp-gateway connectors orchestrator llm-gateway function-runner factory-ui"
    for deployment in $deployments; do
        kubectl --context "$context" --namespace "$namespace" rollout restart "deployment/$deployment" >/dev/null
    done
    for deployment in $deployments; do
        kubectl --context "$context" --namespace "$namespace" rollout status "deployment/$deployment" --timeout=300s >/dev/null
    done
fi
