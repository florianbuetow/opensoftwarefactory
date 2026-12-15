#!/usr/bin/env bash
# Write backups/<YYYYMMDD-HHMMSS>.zip with the factory configuration: agents, teams,
# workflows, skills, policies, LLM gateway, MCP gateway, connectors, schedules, intake
# triggers, templates, measurement config, and the local service config.
set -euo pipefail
cd "$(dirname "$0")/.."
root=$(pwd)
stamp=$(date +%Y%m%d-%H%M%S)
archive="$root/backups/$stamp.zip"
staging=$(mktemp -d)
trap 'rm -rf "$staging"' EXIT
mkdir -p backups "$staging/blobstore" "$staging/config"

for kind in agents functions teams workflows skills policies llm-gateway mcp-gateway connectors \
    schedules intake-bindings templates measurement-config; do
    found=0
    for part in meta objects; do
        if [ -d "services/blobstore/data/$part/$kind" ]; then
            mkdir -p "$staging/blobstore/$part"
            cp -R "services/blobstore/data/$part/$kind" "$staging/blobstore/$part/"
            found=1
        fi
    done
    if [ "$found" = 1 ]; then
        count=$(find "services/blobstore/data/objects/$kind" -mindepth 1 -maxdepth 1 2>/dev/null | wc -l | tr -d ' ')
        printf "  \033[0;32m✓\033[0m %-20s %s entries\n" "$kind" "$count" >&2
    fi
done
if [ -d services/blobstore/data/meta/.skill-files ]; then cp -R services/blobstore/data/meta/.skill-files "$staging/blobstore/meta/"; fi


for dir in services/llm-gateway/config services/openobserve/config services/orchestrator/config; do
    if [ -d "$dir" ]; then
        mkdir -p "$staging/config/$dir" && cp -R "$dir/." "$staging/config/$dir/"
        printf "  \033[0;32m✓\033[0m %s\n" "$dir" >&2
    fi
done

(cd "$staging" && zip -qry "$archive" .)
printf '%s\n' "$archive"
