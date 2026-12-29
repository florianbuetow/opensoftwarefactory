# Justfile conventions:
# - Use printf for ANSI colors: blue headers, yellow groups/warnings,
#   green success (✓), red failure (✗); always reset colors.
# - Wrap recipe output in blank echo lines.
# - Default to help; clear the screen and group commands in usage order.
# - Keep help and recipe ordering aligned; document each recipe.
# - Fail fast in composite recipes and end with a clear status message.
# - Use uv run for Python commands, if any.

set shell := ["bash", "-eu", "-o", "pipefail", "-c"]

# Central deployment list, in rollout order. Images are built from every services/*/Dockerfile.
services := "jetstream llm-gateway openobserve telemetry-collector temporal blobstore sqldb agent-registry policy-registry skill-registry tool-gateway mcp-gateway playwright-mcp git-host connectors integrations orchestrator evaluation agent function-runner factory-ui"
cluster := "opensoftwarefactory"
context := "kind-" + cluster
namespace := "opensoftwarefactory"
export DOCKER_HOST := "unix://" + env_var("HOME") + "/.colima/default/docker.sock"

# Default recipe: show available commands.
_default:
    @just help


# Check that required workstation and CI tools are installed.
check:
    #!/usr/bin/env bash
    set -euo pipefail
    echo ""
    trap 'printf "\033[0;31m✗ check failed\033[0m\n" >&2' ERR
    printf "\033[0;34m=== Checking required tools ===\033[0m\n"
    missing=0
    for tool in rg git go uv node docker colima kind kubectl codespell semgrep; do
        if command -v "$tool" >/dev/null 2>&1; then
            printf "  \033[0;32m✓\033[0m %s\n" "$tool"
        else
            printf "  \033[0;31m✗\033[0m %s (missing)\n" "$tool" >&2
            missing=1
        fi
    done
    if [ "$missing" -ne 0 ]; then
        exit 1
    fi
    printf "\033[0;32m✓ Required tools available\033[0m\n"
    echo ""

# Initialize local configuration, KIND host mounts, and CI tools without overwriting credentials.
init:
    #!/usr/bin/env bash
    set -euo pipefail
    echo ""
    trap 'printf "\033[0;31m✗ init failed\033[0m\n" >&2' ERR
    printf "\033[0;34m=== Initializing local configuration ===\033[0m\n"
    just check || exit 1
    node scripts/init-llm-gateway.js
    node scripts/init-openobserve.js
    node scripts/init-orchestrator.js
    node scripts/init-jetstream.js
    node scripts/generate-kind-config.js
    ./scripts/ci-go.sh init
    uv sync --project config/ci/python --locked
    printf "\033[0;32m✓ Local configuration initialized\033[0m\n"
    echo ""

# Create the project KIND cluster only. Build with `just build` and deploy with `just deploy`.
cluster-create:
    #!/usr/bin/env bash
    set -euo pipefail
    echo ""
    trap 'printf "\033[0;31m✗ cluster-create failed\033[0m\n" >&2' ERR
    printf "\033[0;34m=== Creating the project cluster ===\033[0m\n"
    just _ensure-colima
    just _vm-limits
    if [ ! -f infra/kind/cluster.local.yaml ]; then
        node scripts/generate-kind-config.js
    fi
    if docker ps -aq --filter label=io.x-k8s.kind.cluster={{cluster}} | grep -q .; then
        trap - ERR
        printf "\033[0;31m✗ Cluster {{cluster}} already exists\033[0m\n" >&2
        exit 1
    fi
    # Public images need no credentials. Avoid a stale Docker Desktop helper.
    export DOCKER_CONFIG=$(mktemp -d)
    trap 'rm -rf "$DOCKER_CONFIG"' EXIT
    kind create cluster --name {{cluster}} --config infra/kind/cluster.local.yaml --wait 120s
    # KIND restarts its node whenever Docker starts; only just start should.
    docker update --restart=no {{cluster}}-control-plane >/dev/null
    docker exec {{cluster}}-control-plane install -d -o 1000 -g 1000 /var/lib/opensoftwarefactory/temporal
    printf "\033[0;32m✓ Project cluster created; deploy services with just deploy\033[0m\n"
    echo ""

# Ensure Colima is running and its VM is responsive; force-restart if wedged.
_ensure-colima:
    #!/usr/bin/env bash
    set -euo pipefail
    if ! docker info >/dev/null 2>&1 || ! colima ssh -- true >/dev/null 2>&1; then
        printf "\033[0;33mColima VM is stopped or unresponsive; restarting Colima...\033[0m\n"
        if ! colima stop --force >/dev/null 2>&1; then
            printf "\033[0;33mcolima stop --force returned non-zero (VM already stopped); starting Colima...\033[0m\n"
        fi
        colima start
    fi

# Raise the Colima VM inotify limit, which a VM restart resets to 128; at 128,
# kube-proxy fails with "too many open files" and cluster DNS stops working.
_vm-limits:
    @colima ssh -- sudo sysctl -q -w fs.inotify.max_user_instances=512

# Delete only this project cluster. Factory data on the host and the Colima VM disk remains.
cluster-delete:
    #!/usr/bin/env bash
    set -euo pipefail
    echo ""
    trap 'printf "\033[0;31m✗ cluster-delete failed\033[0m\n" >&2' ERR
    printf "\033[0;34m=== Deleting project cluster ===\033[0m\n"
    kind delete cluster --name {{cluster}}
    printf "\033[0;32m✓ Project cluster deleted; data retained\033[0m\n"
    echo ""

# Delete all workflows, stored artifacts, and Temporal run history, then re-initialize.
reset:
    #!/usr/bin/env bash
    set -euo pipefail
    echo ""
    trap 'printf "\033[0;31m✗ reset failed\033[0m\n" >&2' ERR
    printf "\033[0;34m=== Resetting factory data ===\033[0m\n"
    printf "\033[0;33mThis deletes every workflow, stored artifact, and run history on this host.\033[0m\n"
    just _reset-data "temporal blobstore orchestrator agent-registry policy-registry skill-registry" \
        "services/blobstore/data/objects services/blobstore/data/meta" \
        "/var/lib/opensoftwarefactory/temporal"
    printf "\033[0;32m✓ Factory data reset\033[0m\n"
    echo ""

# Back up the configuration, then delete every run, evaluation set, trace, log, measurement, and event so only
# agents, teams, workflows, skills, policies, MCP, and connectors remain.
cluster-clear:
    #!/usr/bin/env bash
    set -euo pipefail
    echo ""
    trap 'printf "\033[0;31m✗ cluster-clear failed\033[0m\n" >&2' ERR
    printf "\033[0;34m=== Clearing run data ===\033[0m\n"
    printf "\033[0;33mThis deletes every run, trace, log, measurement, and event on this host.\033[0m\n"
    read -r -p "Type yes to continue: " answer
    if [ "$answer" != "yes" ]; then
        trap - ERR
        printf "\033[0;33mCluster clear cancelled; nothing was changed\033[0m\n"
        exit 1
    fi
    just backup-cluster-data
    blob=services/blobstore/data
    paths="$blob/traces $blob/transactions $blob/host-log-archive services/openobserve/data services/llm-gateway/logs"
    for kind in runs workflow-executions workflow-events-open workflow-event-publications intake-claims \
        intake-receipts schedule-claims schedule-state measurements measurement-costs measurement-operations measurement-delivery-receipts \
        measurement-projections measurement-projection-snapshots gateway-measurements user-sessions evaluation-sets; do
        paths="$paths $blob/meta/$kind $blob/objects/$kind"
    done
    just _reset-data \
        "temporal blobstore orchestrator agent-registry policy-registry skill-registry openobserve sqldb jetstream evaluation telemetry-collector llm-gateway connectors mcp-gateway" \
        "$paths" \
        "/var/lib/opensoftwarefactory/temporal /var/lib/opensoftwarefactory/jetstream /var/lib/opensoftwarefactory/sqldb /var/lib/opensoftwarefactory/evaluation /var/lib/opensoftwarefactory/log-collector /var/lib/opensoftwarefactory/trace-collector"
    kubectl --context {{context}} --namespace {{namespace}} rollout restart daemonset/log-collector
    kubectl --context {{context}} --namespace {{namespace}} rollout status daemonset/log-collector --timeout=300s
    printf "\033[0;32m✓ Run data cleared; configuration kept and backed up\033[0m\n"
    echo ""

# Delete OpenObserve telemetry data while keeping its configuration and credentials.
reset-observe:
    #!/usr/bin/env bash
    set -euo pipefail
    echo ""
    trap 'printf "\033[0;31m✗ reset-observe failed\033[0m\n" >&2' ERR
    printf "\033[0;34m=== Resetting OpenObserve data ===\033[0m\n"
    printf "\033[0;33mThis deletes all stored logs, metrics, traces, and dashboards on this host.\033[0m\n"
    just _reset-data "openobserve" "services/openobserve/data" ""
    printf "\033[0;32m✓ OpenObserve data reset\033[0m\n"
    echo ""

# Delete Temporal run history only, keeping workflows, agents, skills, and artifacts intact.
reset-temporal:
    #!/usr/bin/env bash
    set -euo pipefail
    echo ""
    trap 'printf "\033[0;31m✗ reset-temporal failed\033[0m\n" >&2' ERR
    printf "\033[0;34m=== Resetting Temporal data ===\033[0m\n"
    printf "\033[0;33mThis deletes Temporal run history while keeping workflows, agents, skills, and artifacts.\033[0m\n"
    just _reset-data "temporal orchestrator" "" "/var/lib/opensoftwarefactory/temporal"
    printf "\033[0;32m✓ Temporal data reset\033[0m\n"
    echo ""

# Stop the given deployments if they run, delete the given host paths and
# cluster volume claims, re-initialize, and restart.
_reset-data deployments paths node_paths:
    #!/usr/bin/env bash
    set -euo pipefail
    if ! docker info >/dev/null 2>&1 || ! docker ps -q --filter label=io.x-k8s.kind.cluster={{cluster}} | grep -q . || \
       ! kubectl --context {{context}} --request-timeout=5s get namespace {{namespace}} >/dev/null 2>&1; then
        printf "\033[0;31m✗ Cannot reset data while cluster {{cluster}} is unavailable; run just start first\033[0m\n" >&2
        exit 1
    fi
    original_deployments=()
    original_replicas=()
    running=()
    for deployment in {{deployments}}; do
        replicas=$(kubectl --context {{context}} --namespace {{namespace}} get deployment "$deployment" \
            -o jsonpath='{.spec.replicas}')
        original_deployments+=("$deployment")
        original_replicas+=("${replicas:-0}")
        if [ "${replicas:-0}" -gt 0 ]; then running+=("$deployment"); fi
    done
    scaled=0
    restore_replicas() {
        for index in "${!original_deployments[@]}"; do
            deployment=${original_deployments[$index]}
            kubectl --context {{context}} --namespace {{namespace}} scale deployment "$deployment" \
                --replicas="${original_replicas[$index]}" >/dev/null
        done
        for deployment in "${running[@]}"; do
            kubectl --context {{context}} --namespace {{namespace}} rollout status "deployment/$deployment" --timeout=300s
        done
    }
    cleanup() {
        status=$?
        if [ "$scaled" = 1 ]; then
            set +e
            restore_replicas
            set -e
        fi
        exit "$status"
    }
    trap cleanup EXIT
    if [ "${#running[@]}" -gt 0 ]; then
        printf "\033[0;33mStopping {{deployments}} so their files are not in use.\033[0m\n"
        kubectl --context {{context}} --namespace {{namespace}} scale deployment "${running[@]}" --replicas=0
        scaled=1
        selector=$(IFS=,; printf '%s' "${running[*]}")
        kubectl --context {{context}} --namespace {{namespace}} wait --for=delete pod \
            -l "app.kubernetes.io/name in ($selector)" --timeout=300s
    fi
    # A directory is emptied, not removed: the KIND node bind-mounts some of them, and a
    # recreated directory would stay invisible to the node until it restarts.
    for path in {{paths}}; do
        if [ -d "$path" ]; then find "$path" -mindepth 1 -delete; else rm -f -- "$path"; fi
    done
    for path in {{node_paths}}; do
        docker exec {{cluster}}-control-plane find "$path" -mindepth 1 -delete
    done
    just init
    scaled=0
    restore_replicas
    trap - EXIT

# Write backups/<date>-<time>.zip with the factory configuration: agents, teams, workflows, skills, policies, LLM gateway, MCP gateway, connectors, schedules, intake triggers, and service config.
backup-cluster-data:
    #!/usr/bin/env bash
    set -euo pipefail
    echo ""
    trap 'printf "\033[0;31m✗ backup-cluster-data failed\033[0m\n" >&2' ERR
    printf "\033[0;34m=== Backing up factory configuration ===\033[0m\n"
    archive=$(./scripts/backup-cluster-data.sh)
    printf "\033[0;32m✓ Factory configuration backed up to %s\033[0m\n" "$archive"
    echo ""

# Choose a backup from backups/ and restore it, overwriting the current configuration after confirmation.
restore-cluster-data:
    #!/usr/bin/env bash
    set -euo pipefail
    echo ""
    trap 'printf "\033[0;31m✗ restore-cluster-data failed\033[0m\n" >&2' ERR
    printf "\033[0;34m=== Restoring factory configuration ===\033[0m\n"
    ./scripts/restore-cluster-data.sh {{context}} {{namespace}}
    printf "\033[0;32m✓ Factory configuration restored\033[0m\n"
    echo ""

# Show the available project commands.
help:
    @echo ""
    @clear
    @echo ""
    @printf "\033[0;34m=== opensoftwarefactory ===\033[0m\n"
    @echo ""
    @printf "\033[0;33mSetup & Lifecycle:\033[0m\n"
    @printf "  %-38s %s\n" "just check" "Check required workstation and CI tools"
    @printf "  %-38s %s\n" "just init" "Initialize local configuration and CI tools without overwriting credentials"
    @printf "  %-38s %s\n" "just sync-seeds" "Publish optional local scratch/seeds to the cluster"
    @printf "  %-38s %s\n" "just cluster-create" "Create the empty KIND cluster"
    @printf "  %-38s %s\n" "just cluster-delete" "Delete the project cluster, keeping all data"
    @printf "  %-38s %s\n" "just backup-cluster-data" "Zip factory config, schedules, and intake triggers into backups/"
    @printf "  %-38s %s\n" "just restore-cluster-data" "Pick a backup from backups/ and restore it after an overwrite warning"
    @printf "  %-38s %s\n" "just cluster-clear" "Back up, then delete all run data; keep agents, workflows, skills, MCP"
    @printf "  %-38s %s\n" "just reset" "Delete workflows, artifacts, and run history, then re-init"
    @printf "  %-38s %s\n" "just reset-observe" "Delete OpenObserve telemetry data, keeping its config"
    @printf "  %-38s %s\n" "just reset-temporal" "Delete Temporal run history only, keeping workflows and artifacts"
    @printf "  %-38s %s\n" "just help" "Show available commands"
    @echo ""
    @printf "\033[0;33mRun & Pipeline:\033[0m\n"
    @printf "  %-38s %s\n" "just start" "Bring the factory up: run init, cluster-create, build and deploy as needed"
    @printf "  %-38s %s\n" "just stop" "Stop the project cluster and all its services"
    @printf "  %-38s %s\n" "just build" "Build all local images"
    @printf "  %-38s %s\n" "just deploy" "Deploy existing images to the running cluster"
    @printf "  %-38s %s\n" "just update-ui" "Build and deploy only the factory UI"
    @printf "  %-38s %s\n" "just status" "Show project pods and services"
    @printf "  %-38s %s\n" "just info" "Show each service's URLs and whether it is up"
    @printf "  %-38s %s\n" "just mem" "Show real memory consumption of the running factory"
    @echo ""
    @printf "\033[0;33mAccess & Configuration:\033[0m\n"
    @printf "  %-38s %s\n" "just ui" "Open the factory UI at localhost:8082"
    @printf "  %-38s %s\n" "just gateway" "Forward the LLM gateway to localhost:8081"
    @printf "  %-38s %s\n" "just observe" "Open OpenObserve at localhost:5080"
    @printf "  %-38s %s\n" "just temporal" "Open the Temporal UI at localhost:8233"
    @printf "  %-38s %s\n" "just render" "Render the central Kubernetes configuration"
    @printf "  %-38s %s\n" "just migrate-registry-index" "Index existing registry versions before rollout"
    @echo ""
    @printf "\033[0;33mCode Quality:\033[0m\n"
    @printf "  %-38s %s\n" "just code-format" "Auto-fix Go and Python formatting and Ruff findings"
    @printf "  %-38s %s\n" "just code-style" "Check Go and Python style without editing files"
    @printf "  %-38s %s\n" "just code-typecheck" "Run go vet and mypy"
    @printf "  %-38s %s\n" "just code-lspchecks" "Run Staticcheck and Pyright"
    @printf "  %-38s %s\n" "just code-security" "Run gosec and Bandit"
    @printf "  %-38s %s\n" "just code-deptry" "Check Go module tidiness and Python imports"
    @printf "  %-38s %s\n" "just code-spell" "Check spelling in code and documentation"
    @printf "  %-38s %s\n" "just code-semgrep" "Run the Go and Python Semgrep rules"
    @printf "  %-38s %s\n" "just code-docs" "Find Markdown links to git-ignored paths"
    @printf "  %-38s %s\n" "just code-binaries" "Check for tracked binaries and missing .dockerignore exclusions"
    @printf "  %-38s %s\n" "just code-audit" "Audit Go and Python dependencies"
    @printf "  %-38s %s\n" "just code-architecture" "Run arch-go and pytestarch"
    @printf "  %-38s %s\n" "just code-stats" "Write a source statistics report with pygount"
    @printf "  %-38s %s\n" "just code-lint" "Run golangci-lint"
    @echo ""
    @printf "\033[0;33mCI & Testing:\033[0m\n"
    @printf "  %-38s %s\n" "just test" "Run JS/UI, manifest, Go, and Python test suites"
    @printf "  %-38s %s\n" "just integration" "Run the integration tests (no cluster needed)"
    @printf "  %-38s %s\n" "just e2e" "Run the end-to-end tests against the running factory"
    @printf "  %-38s %s\n" "just test-coverage" "Measure Go and Python test coverage"
    @printf "  %-38s %s\n" "just ci" "Run the guardrails quietly"
    @printf "  %-38s %s\n" "just ci-verbose" "Run the guardrails and stream their output"
    @echo ""
    @printf "\033[0;32m✓ Available commands shown\033[0m\n"
    @echo ""


# Bring the factory up from any state. This is the only target that runs other steps for
# you: it runs init, cluster-create and build only when they have not been done, starts a
# stopped cluster, and deploys.
start:
    #!/usr/bin/env bash
    set -euo pipefail
    echo ""
    trap 'printf "\033[0;31m✗ start failed\033[0m\n" >&2' ERR
    printf "\033[0;34m=== Starting the factory ===\033[0m\n"
    just _ensure-colima
    just _vm-limits
    just init
    nodes=$(docker ps -aq --filter label=io.x-k8s.kind.cluster={{cluster}})
    if [ -z "$nodes" ]; then
        just cluster-create
        nodes=$(docker ps -aq --filter label=io.x-k8s.kind.cluster={{cluster}})
    fi
    for node in $nodes; do
        if [ "$(docker inspect -f '{{{{.State.Running}}' "$node")" != "true" ]; then
            printf "Starting KIND node %s...\n" "$node"
            docker start "$node" >/dev/null
        fi
    done
    printf "Waiting for cluster {{cluster}} to become ready...\n"
    for attempt in $(seq 1 60); do
        if kubectl --context {{context}} --request-timeout=5s get nodes >/dev/null 2>&1; then break; fi
        if [ "$attempt" -eq 60 ]; then
            trap - ERR
            printf "\033[0;31m✗ Cluster {{cluster}} did not become ready\033[0m\n" >&2
            exit 1
        fi
        sleep 2
    done
    for dockerfile in services/*/Dockerfile; do
        image="opensoftwarefactory-$(basename "$(dirname "$dockerfile")"):local"
        if ! docker image inspect "$image" >/dev/null 2>&1; then just build; break; fi
    done
    just deploy
    printf "\033[0;32m✓ Factory started\033[0m\n"
    echo ""

# Stop this project's KIND node containers. Cluster state and data remain intact.
stop:
    #!/usr/bin/env bash
    set -euo pipefail
    echo ""
    trap 'printf "\033[0;31m✗ stop failed\033[0m\n" >&2' ERR
    printf "\033[0;34m=== Stopping the project cluster ===\033[0m\n"
    if ! docker info >/dev/null 2>&1; then
        trap - ERR
        printf "\033[0;31m✗ Container runtime is unavailable; no cluster state was changed\033[0m\n" >&2
        exit 1
    fi
    nodes=$(docker ps -q --filter label=io.x-k8s.kind.cluster={{cluster}})
    if [ -n "$nodes" ]; then
        if kubectl --context {{context}} --request-timeout=5s get namespace {{namespace}} >/dev/null 2>&1; then
            if ! kubectl --context {{context}} --namespace {{namespace}} scale deployment temporal sqldb --replicas=0 --ignore-not-found >/dev/null 2>&1; then
                printf "\033[0;33mWarning: could not scale down temporal/sqldb before stop\033[0m\n" >&2
            elif ! kubectl --context {{context}} --namespace {{namespace}} wait --for=delete pod -l "app.kubernetes.io/name in (temporal,sqldb)" --timeout=60s >/dev/null 2>&1; then
                printf "\033[0;33mWarning: timed out waiting for temporal/sqldb pods to stop\033[0m\n" >&2
            fi
        fi
        docker stop --time 60 $nodes >/dev/null
    fi
    printf "\033[0;32m✓ Project cluster and all its services stopped; data retained\033[0m\n"
    echo ""

# Publish optional ignored local seeds; no seed payload is built into an image.
sync-seeds:
    node scripts/sync-seeds.js {{cluster}}-control-plane

# Recovery only with explicit authorization to interrupt all workloads on default Colima.
_restart-shared-runtime approval:
    #!/usr/bin/env bash
    set -euo pipefail
    if [ "{{approval}}" != "shared-runtime-approved" ]; then
        echo "Explicit shared-runtime authorization is required." >&2
        exit 1
    fi
    running=()
    while IFS= read -r container; do
        [ -z "$container" ] || running+=("$container")
    done < <(docker ps -q)
    colima --profile default stop
    colima --profile default start
    if [ "${#running[@]}" -gt 0 ]; then docker start "${running[@]}"; fi
    just _vm-limits

# Prepare durable event storage and install generated local credentials.
_event-storage:
    docker exec {{cluster}}-control-plane install -d -o 1000 -g 1000 /var/lib/opensoftwarefactory/jetstream /var/lib/opensoftwarefactory/evaluation /var/lib/opensoftwarefactory/sqldb /var/lib/opensoftwarefactory/git-host
    kubectl --context {{context}} apply -f infra/kubernetes/overlays/local/factory/namespace.yaml
    kubectl --context {{context}} apply -f scratch/measurements/jetstream/secret.json

# Separate worker and gateway credentials. Keep existing keys across deployments.
_assignment-keys:
    #!/usr/bin/env bash
    set -euo pipefail
    cluster=(kubectl --context {{context}} --namespace {{namespace}})
    cidr=$("${cluster[@]}" get node {{cluster}}-control-plane -o jsonpath='{.spec.podCIDR}')
    test -n "$cidr"
    "${cluster[@]}" create configmap factory-network --from-literal=pod-cidr="$cidr" --dry-run=client -o yaml | "${cluster[@]}" apply -f -
    if [[ -z "$("${cluster[@]}" get secret factory-assignments --ignore-not-found -o name)" ]]; then
        printf 'worker=%s\ngateway=%s\nregistry=%s\n' "$(openssl rand -hex 32)" "$(openssl rand -hex 32)" "$(openssl rand -hex 32)" | "${cluster[@]}" create secret generic factory-assignments --from-env-file=/dev/stdin
    fi

# Deploy already-built local images and manifests to the running project cluster.
deploy:
    #!/usr/bin/env bash
    set -euo pipefail
    echo ""
    trap 'printf "\033[0;31m✗ deploy failed\033[0m\n" >&2' ERR
    printf "\033[0;34m=== Deploying existing images ===\033[0m\n"
    if ! docker info >/dev/null 2>&1 || ! docker ps -q --filter label=io.x-k8s.kind.cluster={{cluster}} | grep -q .; then
        trap - ERR
        printf "\033[0;31m✗ Cluster {{cluster}} is not running; run just start first\033[0m\n" >&2
        exit 1
    fi
    if ! kubectl --context {{context}} --request-timeout=5s get nodes >/dev/null 2>&1; then
        trap - ERR
        printf "\033[0;31m✗ Cluster {{cluster}} is not ready; run just start first\033[0m\n" >&2
        exit 1
    fi
    images=()
    missing=()
    for dockerfile in services/*/Dockerfile; do
        image="opensoftwarefactory-$(basename "$(dirname "$dockerfile")"):local"
        if docker image inspect "$image" >/dev/null 2>&1; then images+=("$image"); else missing+=("$image"); fi
    done
    if [ "${#missing[@]}" -gt 0 ]; then
        trap - ERR
        printf "\033[0;31m✗ Required images have not been built: %s; run just build\033[0m\n" "${missing[*]}" >&2
        exit 1
    fi
    just init
    just sync-seeds
    just _event-storage
    just _assignment-keys
    kind load docker-image "${images[@]}" --name {{cluster}}
    existing=""
    if kubectl --context {{context}} --namespace {{namespace}} get namespace {{namespace}} >/dev/null 2>&1; then
        if ! existing=$(kubectl --context {{context}} --namespace {{namespace}} get deployment -o name 2>/dev/null); then
            existing=""
        fi
    fi
    kubectl --context {{context}} apply -k infra/kubernetes/overlays/local
    for service in {{services}}; do
        if printf '%s\n' "$existing" | grep -Fxq "deployment.apps/$service" || printf '%s\n' "$existing" | grep -Fxq "deployment/$service"; then
            kubectl --context {{context}} --namespace {{namespace}} rollout restart "deployment/$service"
        fi
    done
    just _wait
    printf "\033[0;32m✓ Existing images deployed\033[0m\n"
    echo ""

# Build every services/*/Dockerfile and nothing else. `just deploy` loads the resulting images.
build:
    #!/usr/bin/env bash
    set -euo pipefail
    echo ""
    trap 'printf "\033[0;31m✗ build failed\033[0m\n" >&2' ERR
    printf "\033[0;34m=== Building local images ===\033[0m\n"
    if ! docker info >/dev/null 2>&1; then colima start; fi
    # Public images need no credentials. Avoid a stale Docker Desktop helper.
    export DOCKER_CONFIG=$(mktemp -d)
    trap 'rm -rf "$DOCKER_CONFIG"' EXIT
    for dockerfile in services/*/Dockerfile; do
        dir=$(dirname "$dockerfile")
        image="opensoftwarefactory-$(basename "$dir"):local"
        docker build --tag "$image" "$dir"
    done
    # Each rebuild leaves the previous :local images behind without a name; remove them.
    docker image prune -f >/dev/null
    printf "\033[0;32m✓ Local images built; deploy them with just deploy\033[0m\n"
    echo ""

# Remove only unused dangling image cache, never containers or volumes.
_prune-image-cache:
    docker image prune -f

# Clear unused rebuildable builder cache after builds, without deleting images or data.
_prune-build-cache:
    docker builder prune -f --keep-storage 512MB

# Build a matched worker, issuer and resolver before rolling out assignment changes.
_build-assignment-images:
    #!/usr/bin/env bash
    set -euo pipefail
    for service in agent orchestrator tool-gateway; do
        docker build --tag "opensoftwarefactory-$service:local" "services/$service"
    done

# Rebuild the measurement backend after a focused integration correction.
_build-evaluation:
    docker build --tag opensoftwarefactory-evaluation:local services/evaluation

# Resume a build interrupted after the earlier service images were verified.
_build-final-services:
    #!/usr/bin/env bash
    set -euo pipefail
    export DOCKER_CONFIG=$(mktemp -d)
    trap 'rm -rf "$DOCKER_CONFIG"' EXIT
    docker build --tag opensoftwarefactory-registry:local services/registry
    docker build --tag opensoftwarefactory-tool-gateway:local services/tool-gateway

# Allow retained-artifact metadata migration to finish before liveness applies.
_deploy-blobstore:
    kubectl --context {{context}} --namespace {{namespace}} apply -k infra/kubernetes/base/blobstore
    kubectl --context {{context}} --namespace {{namespace}} rollout status deployment/blobstore --timeout=600s

# Build and deploy only the blob store with its generated configuration.
_update-blobstore:
    docker build --tag opensoftwarefactory-blobstore:local services/blobstore
    kind load docker-image opensoftwarefactory-blobstore:local --name {{cluster}}
    kubectl --context {{context}} --namespace {{namespace}} apply -k infra/kubernetes/base/blobstore
    kubectl --context {{context}} --namespace {{namespace}} rollout restart deployment/blobstore
    kubectl --context {{context}} --namespace {{namespace}} rollout status deployment/blobstore --timeout=600s

# Verify the running blob store loaded its generated YAML limits.
_verify-blobstore:
    #!/usr/bin/env bash
    set -euo pipefail
    source scripts/port-forward-cleanup.sh
    config_name=$(kubectl --context {{context}} --namespace {{namespace}} get deployment/blobstore -o jsonpath='{.spec.template.spec.volumes[?(@.name=="config")].configMap.name}')
    config=$(kubectl --context {{context}} --namespace {{namespace}} get "configmap/$config_name" -o jsonpath='{.data.config\.yaml}')
    diff -u infra/kubernetes/base/blobstore/config.yaml <(printf '%s\n' "$config")
    port_forward_log=$(mktemp)
    kubectl --context {{context}} --namespace {{namespace}} port-forward service/blobstore 18085:8080 >"$port_forward_log" 2>&1 &
    port_forward_pid=$!
    trap 'cleanup_port_forward "$?" "$port_forward_pid" "$port_forward_log"' EXIT
    for _ in {1..20}; do
        if curl -fsS http://127.0.0.1:18085/healthz >/dev/null 2>&1; then break; fi
        sleep 0.25
    done
    curl -fsS http://127.0.0.1:18085/healthz >/dev/null

# Load the workspace image for new dev pods without restarting Git hosting or existing pods.
_update-devpod:
    docker build --tag opensoftwarefactory-devpod:local services/devpod
    kind load docker-image opensoftwarefactory-devpod:local --name {{cluster}}

# Build and deploy only connectors with its generated configuration.
_update-connectors:
    docker build --tag opensoftwarefactory-connectors:local services/connectors
    kind load docker-image opensoftwarefactory-connectors:local --name {{cluster}}
    kubectl --context {{context}} --namespace {{namespace}} apply -k infra/kubernetes/base/connectors
    kubectl --context {{context}} --namespace {{namespace}} rollout restart deployment/connectors
    kubectl --context {{context}} --namespace {{namespace}} rollout status deployment/connectors --timeout=300s

# Verify the running connector service loaded its generated YAML settings.
_verify-connectors:
    #!/usr/bin/env bash
    set -euo pipefail
    source scripts/port-forward-cleanup.sh
    config_name=$(kubectl --context {{context}} --namespace {{namespace}} get deployment/connectors -o jsonpath='{.spec.template.spec.volumes[?(@.name=="config")].configMap.name}')
    config=$(kubectl --context {{context}} --namespace {{namespace}} get "configmap/$config_name" -o jsonpath='{.data.config\.yaml}')
    diff -u infra/kubernetes/base/connectors/config.yaml <(printf '%s\n' "$config")
    port_forward_log=$(mktemp)
    kubectl --context {{context}} --namespace {{namespace}} port-forward service/connectors 18086:8080 >"$port_forward_log" 2>&1 &
    port_forward_pid=$!
    trap 'cleanup_port_forward "$?" "$port_forward_pid" "$port_forward_log"' EXIT
    for _ in {1..20}; do
        if curl -fsS http://127.0.0.1:18086/healthz >/dev/null 2>&1; then break; fi
        sleep 0.25
    done
    curl -fsS http://127.0.0.1:18086/healthz >/dev/null

# Remove the obsolete third-party MCP proxy on existing local installations.
_retire-atlassian-proxy:
    kubectl --context {{context}} --namespace {{namespace}} delete deployment/mcp-atlassian service/mcp-atlassian --ignore-not-found

# Build and deploy only integrations with its generated configuration.
_update-integrations:
    docker build --tag opensoftwarefactory-integrations:local services/integrations
    kind load docker-image opensoftwarefactory-integrations:local --name {{cluster}}
    kubectl --context {{context}} --namespace {{namespace}} apply -k infra/kubernetes/base/integrations
    kubectl --context {{context}} --namespace {{namespace}} rollout restart deployment/integrations
    kubectl --context {{context}} --namespace {{namespace}} rollout status deployment/integrations --timeout=300s

# Verify the running integrations service loaded its generated YAML settings.
_verify-integrations:
    #!/usr/bin/env bash
    set -euo pipefail
    source scripts/port-forward-cleanup.sh
    config_name=$(kubectl --context {{context}} --namespace {{namespace}} get deployment/integrations -o jsonpath='{.spec.template.spec.volumes[?(@.name=="config")].configMap.name}')
    config=$(kubectl --context {{context}} --namespace {{namespace}} get "configmap/$config_name" -o jsonpath='{.data.config\.yaml}')
    diff -u infra/kubernetes/base/integrations/config.yaml <(printf '%s\n' "$config")
    port_forward_log=$(mktemp)
    kubectl --context {{context}} --namespace {{namespace}} port-forward service/integrations 18087:8080 >"$port_forward_log" 2>&1 &
    port_forward_pid=$!
    trap 'cleanup_port_forward "$?" "$port_forward_pid" "$port_forward_log"' EXIT
    for _ in {1..20}; do
        if curl -fsS http://127.0.0.1:18087/readyz >/dev/null 2>&1; then break; fi
        sleep 0.25
    done
    curl -fsS http://127.0.0.1:18087/readyz >/dev/null

# Load and roll out only the already-built evaluation image.
_deploy-evaluation:
    kind load docker-image opensoftwarefactory-evaluation:local --name {{cluster}}
    kubectl --context {{context}} --namespace {{namespace}} apply -k infra/kubernetes/base/evaluation
    kubectl --context {{context}} --namespace {{namespace}} rollout restart deployment/evaluation
    kubectl --context {{context}} --namespace {{namespace}} rollout status deployment/evaluation --timeout=300s

# Build and deploy only evaluation with its generated configuration.
_update-evaluation:
    docker build --tag opensoftwarefactory-evaluation:local services/evaluation
    just _deploy-evaluation

# Verify the running evaluation service loaded its generated YAML settings.
_verify-evaluation:
    #!/usr/bin/env bash
    set -euo pipefail
    config_name=$(kubectl --context {{context}} --namespace {{namespace}} get deployment/evaluation -o jsonpath='{.spec.template.spec.volumes[?(@.name=="config")].configMap.name}')
    config=$(kubectl --context {{context}} --namespace {{namespace}} get "configmap/$config_name" -o jsonpath='{.data.config\.yaml}')
    diff -u infra/kubernetes/base/evaluation/config.yaml <(printf '%s\n' "$config")
    kubectl --context {{context}} --namespace {{namespace}} get pod -l app.kubernetes.io/name=evaluation -o jsonpath='{.items[0].status.containerStatuses[0].ready}' | grep -Fxq true

# Build and roll out only the orchestrator after a focused recovery correction.
_update-orchestrator:
    docker build --tag opensoftwarefactory-orchestrator:local services/orchestrator
    kind load docker-image opensoftwarefactory-orchestrator:local --name {{cluster}}
    kubectl --context {{context}} --namespace {{namespace}} apply -k infra/kubernetes/base/orchestrator
    kubectl --context {{context}} --namespace {{namespace}} rollout restart deployment/orchestrator
    kubectl --context {{context}} --namespace {{namespace}} rollout status deployment/orchestrator --timeout=300s

# Verify the running orchestrator loaded its generated YAML settings.
_verify-orchestrator:
    #!/usr/bin/env bash
    set -euo pipefail
    source scripts/port-forward-cleanup.sh
    config_name=$(kubectl --context {{context}} --namespace {{namespace}} get deployment/orchestrator -o jsonpath='{.spec.template.spec.volumes[?(@.name=="config")].configMap.name}')
    config=$(kubectl --context {{context}} --namespace {{namespace}} get "configmap/$config_name" -o jsonpath='{.data.config\.yaml}')
    diff -u infra/kubernetes/base/orchestrator/config.yaml <(printf '%s\n' "$config")

    port_forward_log=$(mktemp)
    kubectl --context {{context}} --namespace {{namespace}} port-forward service/orchestrator 18084:8080 >"$port_forward_log" 2>&1 &
    port_forward_pid=$!
    trap 'cleanup_port_forward "$?" "$port_forward_pid" "$port_forward_log"' EXIT
    for _ in {1..20}; do
        if curl -fsS http://127.0.0.1:18084/healthz >/dev/null 2>&1; then break; fi
        sleep 0.25
    done
    curl -fsS http://127.0.0.1:18084/healthz >/dev/null
    curl -fsS http://127.0.0.1:18084/api/workflows | grep -Fq '"editor_defaults"'

# Rebuild the tool gateway when mounted tool definitions depend on a newer factory client.
_update-tool-gateway:
    docker build --tag opensoftwarefactory-tool-gateway:local services/tool-gateway
    kind load docker-image opensoftwarefactory-tool-gateway:local --name {{cluster}}
    kubectl --context {{context}} --namespace {{namespace}} apply -k infra/kubernetes/base/tool-gateway
    kubectl --context {{context}} --namespace {{namespace}} rollout restart deployment/tool-gateway
    kubectl --context {{context}} --namespace {{namespace}} rollout status deployment/tool-gateway --timeout=300s

# Build and deploy the agent worker independently.
_update-agent:
    docker build --tag opensoftwarefactory-agent:local services/agent
    kind load docker-image opensoftwarefactory-agent:local --name {{cluster}}
    kubectl --context {{context}} --namespace {{namespace}} apply -k infra/kubernetes/base/agent
    kubectl --context {{context}} --namespace {{namespace}} rollout restart deployment/agent
    kubectl --context {{context}} --namespace {{namespace}} rollout status deployment/agent --timeout=300s

# Verify the running agent loaded its generated YAML settings.
_verify-agent:
    #!/usr/bin/env bash
    set -euo pipefail
    config_name=$(kubectl --context {{context}} --namespace {{namespace}} get deployment/agent -o jsonpath='{.spec.template.spec.volumes[?(@.name=="config")].configMap.name}')
    config=$(kubectl --context {{context}} --namespace {{namespace}} get "configmap/$config_name" -o jsonpath='{.data.config\.yaml}')
    diff -u infra/kubernetes/base/agent/config.yaml <(printf '%s\n' "$config")
    kubectl --context {{context}} --namespace {{namespace}} get pod -l app.kubernetes.io/name=agent -o jsonpath='{.items[0].status.containerStatuses[0].ready}' | grep -Fxq true

# Build and deploy only SQLDB with its generated configuration.
_update-sqldb:
    docker build --tag opensoftwarefactory-sqldb:local services/sqldb
    kind load docker-image opensoftwarefactory-sqldb:local --name {{cluster}}
    kubectl --context {{context}} --namespace {{namespace}} apply -k infra/kubernetes/base/sqldb
    kubectl --context {{context}} --namespace {{namespace}} rollout restart deployment/sqldb
    kubectl --context {{context}} --namespace {{namespace}} rollout status deployment/sqldb --timeout=300s

# Build and deploy only the MCP gateway with its generated configuration.
_update-mcp-gateway:
    docker build --tag opensoftwarefactory-mcp-gateway:local services/mcp-gateway
    kind load docker-image opensoftwarefactory-mcp-gateway:local --name {{cluster}}
    kubectl --context {{context}} --namespace {{namespace}} apply -k infra/kubernetes/base/mcp-gateway
    kubectl --context {{context}} --namespace {{namespace}} rollout restart deployment/mcp-gateway
    kubectl --context {{context}} --namespace {{namespace}} rollout status deployment/mcp-gateway --timeout=300s

# Verify the running MCP gateway loaded its generated YAML limits.
_verify-mcp-gateway:
    #!/usr/bin/env bash
    set -euo pipefail
    source scripts/port-forward-cleanup.sh
    config_name=$(kubectl --context {{context}} --namespace {{namespace}} get deployment/mcp-gateway -o jsonpath='{.spec.template.spec.volumes[?(@.name=="config")].configMap.name}')
    config=$(kubectl --context {{context}} --namespace {{namespace}} get "configmap/$config_name" -o jsonpath='{.data.config\.yaml}')
    printf '%s\n' "$config" | grep -Fxq '  max_stdio_message_bytes: 16777216'
    printf '%s\n' "$config" | grep -Fxq '  max_response_bytes: 16777216'

    port_forward_log=$(mktemp)
    trap 'cleanup_port_forward "$?" "$port_forward_pid" "$port_forward_log"' EXIT
    kubectl --context {{context}} --namespace {{namespace}} port-forward service/mcp-gateway 18084:8080 >"$port_forward_log" 2>&1 &
    port_forward_pid=$!
    for _ in {1..20}; do
        if curl -fsS http://127.0.0.1:18084/healthz >/dev/null 2>&1; then break; fi
        sleep 0.25
    done
    curl -fsS http://127.0.0.1:18084/healthz >/dev/null

# Verify the running SQLDB loaded its generated YAML limits.
_verify-sqldb:
    #!/usr/bin/env bash
    set -euo pipefail
    source scripts/port-forward-cleanup.sh
    config_name=$(kubectl --context {{context}} --namespace {{namespace}} get deployment/sqldb -o jsonpath='{.spec.template.spec.volumes[?(@.name=="config")].configMap.name}')
    config=$(kubectl --context {{context}} --namespace {{namespace}} get "configmap/$config_name" -o jsonpath='{.data.config\.yaml}')
    printf '%s\n' "$config" | grep -Fxq '  default_limit: 10000'
    printf '%s\n' "$config" | grep -Fxq '  max_limit: 10000'
    printf '%s\n' "$config" | grep -Fxq '  default_page_size: 100'
    printf '%s\n' "$config" | grep -Fxq '  max_page_size: 1000'

    port_forward_log=$(mktemp)
    response=$(mktemp)
    kubectl --context {{context}} --namespace {{namespace}} port-forward service/sqldb 18083:8080 >"$port_forward_log" 2>&1 &
    port_forward_pid=$!
    trap 'cleanup_port_forward "$?" "$port_forward_pid" "$port_forward_log" "$response"' EXIT
    for _ in {1..20}; do
        if curl -fsS http://127.0.0.1:18083/healthz >/dev/null 2>&1; then break; fi
        sleep 0.25
    done
    curl -fsS http://127.0.0.1:18083/healthz >/dev/null
    status=$(curl -sS -o "$response" -w '%{http_code}' 'http://127.0.0.1:18083/api/runs?limit=10001')
    [ "$status" = 400 ]
    grep -Fq 'limit must be between 1 and 10000' "$response"
    status=$(curl -sS -o "$response" -w '%{http_code}' 'http://127.0.0.1:18083/api/measurements?limit=1001')
    [ "$status" = 400 ]
    grep -Fq 'limit must be between 1 and 1000' "$response"

# Rebuild the shared registry image and apply its YAML settings to all registry instances.
_update-registries:
    docker build --tag opensoftwarefactory-registry:local services/registry
    kind load docker-image opensoftwarefactory-registry:local --name {{cluster}}
    kubectl --context {{context}} --namespace {{namespace}} apply -k infra/kubernetes/base/registries
    kubectl --context {{context}} --namespace {{namespace}} rollout restart deployment/agent-registry deployment/policy-registry deployment/skill-registry
    kubectl --context {{context}} --namespace {{namespace}} rollout status deployment/agent-registry --timeout=300s
    kubectl --context {{context}} --namespace {{namespace}} rollout status deployment/policy-registry --timeout=300s
    kubectl --context {{context}} --namespace {{namespace}} rollout status deployment/skill-registry --timeout=300s

# Rebuild the LLM gateway against its host-mounted YAML configuration.
_update-llm-gateway:
    docker build --tag opensoftwarefactory-llm-gateway:local services/llm-gateway
    kind load docker-image opensoftwarefactory-llm-gateway:local --name {{cluster}}
    kubectl --context {{context}} --namespace {{namespace}} rollout restart deployment/llm-gateway
    kubectl --context {{context}} --namespace {{namespace}} rollout status deployment/llm-gateway --timeout=300s

# Build and deploy only git-host, preserving the other running services.
_update-git-host:
    #!/usr/bin/env bash
    set -euo pipefail
    export DOCKER_CONFIG=$(mktemp -d)
    trap 'rm -rf "$DOCKER_CONFIG"' EXIT
    docker build --tag opensoftwarefactory-git-host:local services/git-host
    kind load docker-image opensoftwarefactory-git-host:local --name {{cluster}}
    kubectl --context {{context}} --namespace {{namespace}} apply -k infra/kubernetes/base/git-host
    kubectl --context {{context}} --namespace {{namespace}} rollout restart deployment/git-host
    kubectl --context {{context}} --namespace {{namespace}} rollout status deployment/git-host --timeout=300s

# Build and deploy only the factory UI, preserving the other running services.
update-ui:
    #!/usr/bin/env bash
    set -euo pipefail
    export DOCKER_CONFIG=$(mktemp -d)
    trap 'rm -rf "$DOCKER_CONFIG"' EXIT
    docker build --tag opensoftwarefactory-factory-ui:local services/factory-ui
    kind load docker-image opensoftwarefactory-factory-ui:local --name {{cluster}}
    kubectl --context {{context}} --namespace {{namespace}} apply -k infra/kubernetes/base/factory-ui
    kubectl --context {{context}} --namespace {{namespace}} apply -f infra/kubernetes/base/git-host/service.yaml
    kubectl --context {{context}} --namespace {{namespace}} rollout restart deployment/factory-ui
    kubectl --context {{context}} --namespace {{namespace}} rollout status deployment/factory-ui --timeout=300s

# Wait until every deployment in the service list has rolled out.
_wait:
    #!/usr/bin/env bash
    set -euo pipefail
    for service in {{services}}; do
        kubectl --context {{context}} --namespace {{namespace}} rollout status "deployment/$service" --timeout=300s
    done
    kubectl --context {{context}} --namespace {{namespace}} rollout status daemonset/log-collector --timeout=300s

# Show each service's in-cluster and port-forward URLs, marking ready deployments.
info:
    #!/usr/bin/env bash
    set -euo pipefail
    echo ""
    trap 'printf "\033[0;31m✗ info failed\033[0m\n" >&2' ERR
    printf "\033[0;34m=== Service information ===\033[0m\n"
    # Local URLs match the port-forward recipes below.
    local_url() {
        case "$1" in
            factory-ui) echo "http://localhost:8082 (always on)" ;;
            git-host) echo "http://localhost:8082/git/ (always on)" ;;
            llm-gateway) echo "http://localhost:8081/v1 (just gateway)" ;;
            openobserve) echo "http://localhost:5080 (always on)" ;;
            temporal) echo "http://localhost:8233 (always on)" ;;
            *) echo "-" ;;
        esac
    }
    ready=""
    ports=""
    if kubectl --context {{context}} get namespace {{namespace}} >/dev/null 2>&1; then
        ready=$(kubectl --context {{context}} --namespace {{namespace}} get deployments \
            -o jsonpath='{range .items[*]}{.metadata.name}={.status.readyReplicas}{"\n"}{end}')
        ports=$(kubectl --context {{context}} --namespace {{namespace}} get services \
            -o jsonpath='{range .items[*]}{.metadata.name}={range .spec.ports[*]}{.port} {end}{"\n"}{end}')
    else
        printf "\033[0;33mCluster {{cluster}} is not reachable; all services shown as down.\033[0m\n"
    fi
    printf "\n  %-3s %-14s %-32s %s\n" "" "SERVICE" "IN-CLUSTER" "LOCAL"
    for service in {{services}}; do
        count=$(printf '%s\n' "$ready" | sed -n "s/^$service=//p")
        if [ "${count:-0}" -ge 1 ] 2>/dev/null; then mark="\033[0;32m✓\033[0m"; else mark="\033[0;31m✗\033[0m"; fi
        cluster_urls=$(printf '%s\n' "$ports" | sed -n "s/^$service=//p" | awk -v s="$service" '{for (i = 1; i <= NF; i++) printf "%s%s:%s", (i > 1 ? ", " : ""), s, $i}')
        printf "  $mark   %-14s %-32s %s\n" "$service" "${cluster_urls:--}" "$(local_url "$service")"
    done
    echo ""
    printf "\033[0;32m✓ Service information shown\033[0m\n"
    echo ""

# Show pods and services in the project namespace.
status:
    #!/usr/bin/env bash
    set -euo pipefail
    echo ""
    trap 'printf "\033[0;31m✗ status failed\033[0m\n" >&2' ERR
    printf "\033[0;34m=== Local service status ===\033[0m\n"
    if ! docker info >/dev/null 2>&1; then
        trap - ERR
        printf "\033[0;31m✗ Container runtime is unavailable; run just start\033[0m\n" >&2
        exit 1
    fi
    nodes=$(docker ps -aq --filter label=io.x-k8s.kind.cluster={{cluster}})
    if [ -z "$nodes" ]; then
        trap - ERR
        printf "\033[0;31m✗ Cluster {{cluster}} has not been created; run just cluster-create first\033[0m\n" >&2
        exit 1
    fi
    running=$(docker ps -q --filter label=io.x-k8s.kind.cluster={{cluster}})
    if [ -z "$running" ]; then
        trap - ERR
        printf "\033[0;31m✗ Cluster {{cluster}} is stopped; run just start\033[0m\n" >&2
        exit 1
    fi
    if ! kubectl --context {{context}} --request-timeout=5s get nodes >/dev/null 2>&1; then
        trap - ERR
        printf "\033[0;31m✗ Cluster {{cluster}} node is running but the Kubernetes API is unreachable; run just stop, then just start\033[0m\n" >&2
        exit 1
    fi
    if ! output=$(kubectl --context {{context}} --namespace {{namespace}} --request-timeout=5s get pods,services 2>/dev/null); then
        trap - ERR
        printf "\033[0;31m✗ Cannot read project services; run just stop, then just start\033[0m\n" >&2
        exit 1
    fi
    printf '%s\n' "$output"
    printf "\n\033[0;33mWeb UIs\033[0m\n"
    kubectl --context {{context}} --namespace {{namespace}} --request-timeout=5s get services \
        -o jsonpath='{range .items[*]}{.metadata.name}{" "}{.metadata.annotations.opensoftwarefactory\.dev/url}{"\n"}{end}' |
        awk -v login="$(just _openobserve-login)" 'NF == 2 {
            split("factory-ui=Factory UI,openobserve=OpenObserve,temporal=Temporal", pairs, ",")
            name = $1
            for (i in pairs) { split(pairs[i], kv, "="); if (kv[1] == $1) name = kv[2] }
            line = name ": " $2
            if ($1 == "openobserve" && login != "") line = line " " login
            print "  " line
        }'
    printf "\033[0;32m✓ Status retrieved\033[0m\n"
    echo ""

# Show real memory consumption of the running factory and all its services.
mem:
    #!/usr/bin/env bash
    set -euo pipefail
    echo ""
    trap 'printf "\033[0;31m✗ mem failed\033[0m\n" >&2' ERR
    printf "\033[0;34m=== Factory memory consumption ===\033[0m\n"
    if ! docker info >/dev/null 2>&1; then
        trap - ERR
        printf "\033[0;31m✗ Container runtime is unavailable; run just start\033[0m\n" >&2
        exit 1
    fi
    nodes=$(docker ps -aq --filter label=io.x-k8s.kind.cluster={{cluster}})
    if [ -z "$nodes" ]; then
        trap - ERR
        printf "\033[0;31m✗ Cluster {{cluster}} has not been created; run just cluster-create first\033[0m\n" >&2
        exit 1
    fi
    running=$(docker ps -q --filter label=io.x-k8s.kind.cluster={{cluster}})
    if [ -z "$running" ]; then
        trap - ERR
        printf "\033[0;31m✗ Cluster {{cluster}} is stopped; run just start\033[0m\n" >&2
        exit 1
    fi
    if ! kubectl --context {{context}} --request-timeout=5s get nodes >/dev/null 2>&1; then
        trap - ERR
        printf "\033[0;31m✗ Cluster {{cluster}} node is running but the Kubernetes API is unreachable; run just stop, then just start\033[0m\n" >&2
        exit 1
    fi
    echo ""
    node scripts/mem.js {{context}} {{namespace}} {{namespace}}-devpods
    echo ""

# Print the OpenObserve login that just init generated, if there is one.
_openobserve-login:
    #!/usr/bin/env bash
    set -euo pipefail
    env_file=services/openobserve/config/openobserve.env
    if [ ! -f "$env_file" ]; then
        exit 0
    fi
    printf '%s %s\n' "$(sed -n 's/^ZO_ROOT_USER_EMAIL=//p' "$env_file")" \
        "$(sed -n 's/^ZO_ROOT_USER_PASSWORD=//p' "$env_file")"

# Open the factory UI, which KIND exposes on localhost:8082 without a port-forward.
ui:
    @just _open "the factory UI" "http://localhost:8082"

# Forward the gateway to localhost:8081 until interrupted.
gateway:
    #!/usr/bin/env bash
    set -euo pipefail
    echo ""
    trap 'printf "\033[0;31m✗ gateway failed\033[0m\n" >&2' ERR
    printf "\033[0;34m=== Forwarding gateway to localhost:8081 ===\033[0m\n"
    if ! docker info >/dev/null 2>&1 || ! docker ps -q --filter label=io.x-k8s.kind.cluster={{cluster}} | grep -q . || \
       ! kubectl --context {{context}} --namespace {{namespace}} --request-timeout=5s get service llm-gateway >/dev/null 2>&1; then
        trap - ERR
        printf "\033[0;31m✗ LLM gateway is unavailable; run just start first\033[0m\n" >&2
        exit 1
    fi
    kubectl --context {{context}} --namespace {{namespace}} port-forward service/llm-gateway 8081:8080
    printf "\033[0;32m✓ Gateway forwarding stopped\033[0m\n"
    echo ""

# Open OpenObserve, which KIND exposes on localhost:5080 without a port-forward.
observe:
    @just _open "OpenObserve" "http://localhost:5080"

# Open the Temporal UI, which KIND exposes on localhost:8233 without a port-forward.
temporal:
    @just _open "the Temporal UI" "http://localhost:8233"

# Check that a KIND-exposed web UI answers, print its URL, and open it in the browser.
_open title url:
    #!/usr/bin/env bash
    set -euo pipefail
    echo ""
    printf "\033[0;34m=== {{title}} ===\033[0m\n"
    if curl -sf -m 3 "{{url}}" >/dev/null; then
        printf "{{url}}\n"
        if ! command -v open >/dev/null || ! open "{{url}}"; then
            printf "\033[0;31m✗ {{title}} is reachable, but the browser could not open it; use the URL above\033[0m\n" >&2
            exit 1
        fi
        printf "\033[0;32m✓ {{title}} is reachable\033[0m\n"
    else
        printf "\033[0;31m✗ {{title}} is not reachable at {{url}}; run just start\033[0m\n"
        exit 1
    fi
    echo ""

# Render the central Kubernetes configuration without a cluster connection.
render:
    #!/usr/bin/env bash
    set -euo pipefail
    echo ""
    trap 'printf "\033[0;31m✗ render failed\033[0m\n" >&2' ERR
    printf "\033[0;34m=== Rendering Kubernetes configuration ===\033[0m\n"
    kubectl kustomize infra/kubernetes/overlays/local
    printf "\033[0;32m✓ Configuration rendered\033[0m\n"
    echo ""

# Auto-fix code style and formatting.
code-format:
    #!/usr/bin/env bash
    set -euo pipefail
    trap 'printf "\033[0;31m✗ code-format failed\033[0m\n" >&2' ERR
    ./scripts/ci-go.sh format-fix
    ./scripts/ci-python.sh format-fix
    printf "\033[0;32m✓ code-format passed\033[0m\n"

# Check code style and formatting without rewriting files.
code-style:
    #!/usr/bin/env bash
    set -euo pipefail
    trap 'printf "\033[0;31m✗ code-style failed\033[0m\n" >&2' ERR
    ./scripts/ci-go.sh format
    ./scripts/ci-python.sh style
    ./scripts/ci-python.sh format
    printf "\033[0;32m✓ code-style passed\033[0m\n"

# Run go vet and mypy.
code-typecheck:
    #!/usr/bin/env bash
    set -euo pipefail
    trap 'printf "\033[0;31m✗ code-typecheck failed\033[0m\n" >&2' ERR
    ./scripts/ci-go.sh vet
    ./scripts/ci-python.sh mypy
    printf "\033[0;32m✓ code-typecheck passed\033[0m\n"

# Run Staticcheck and Pyright.
code-lspchecks:
    #!/usr/bin/env bash
    set -euo pipefail
    trap 'printf "\033[0;31m✗ code-lspchecks failed\033[0m\n" >&2' ERR
    ./scripts/ci-go.sh staticcheck
    ./scripts/ci-python.sh pyright
    printf "\033[0;32m✓ code-lspchecks passed\033[0m\n"

# Run gosec and Bandit.
code-security:
    #!/usr/bin/env bash
    set -euo pipefail
    trap 'printf "\033[0;31m✗ code-security failed\033[0m\n" >&2' ERR
    ./scripts/ci-go.sh security
    ./scripts/ci-python.sh security
    printf "\033[0;32m✓ code-security passed\033[0m\n"

# Check Go module tidiness and Python imports.
code-deptry:
    #!/usr/bin/env bash
    set -euo pipefail
    trap 'printf "\033[0;31m✗ code-deptry failed\033[0m\n" >&2' ERR
    ./scripts/ci-go.sh deps
    ./scripts/ci-python.sh deps
    printf "\033[0;32m✓ code-deptry passed\033[0m\n"

# Check spelling in code and documentation.
code-spell:
    #!/usr/bin/env bash
    set -euo pipefail
    trap 'printf "\033[0;31m✗ code-spell failed\033[0m\n" >&2' ERR
    git ls-files --cached --others --exclude-standard -z -- \
        '*.go' '*.py' '*.sh' '*.bash' '*.js' '*.mjs' '*.md' '*.toml' justfile \
        ':(exclude,glob)**/vendor/**' | \
        xargs -0 codespell --check-filenames --ignore-words config/ci/codespell.txt
    printf "\033[0;32m✓ code-spell passed\033[0m\n"

# Apply the Go and Python Semgrep policies.
code-semgrep:
    #!/usr/bin/env bash
    set -euo pipefail
    trap 'printf "\033[0;31m✗ code-semgrep failed\033[0m\n" >&2' ERR
    semgrep_config_home=$(mktemp -d)
    trap 'rm -rf "$semgrep_config_home"' EXIT
    XDG_CONFIG_HOME="$semgrep_config_home" \
        semgrep scan --config config/ci/semgrep --error --metrics off --disable-version-check .
    printf "\033[0;32m✓ code-semgrep passed\033[0m\n"

# Find tracked Markdown files that link to git-ignored files or files inside git-ignored folders.
code-docs:
    #!/usr/bin/env bash
    set -euo pipefail
    trap 'printf "\033[0;31m✗ code-docs failed\033[0m\n" >&2' ERR
    node scripts/code-docs.js
    printf "\033[0;32m✓ code-docs passed\033[0m\n"

# Reject tracked compiled executables in services/ and verify .dockerignore coverage for COPY . Dockerfiles.
code-binaries:
    #!/usr/bin/env bash
    set -euo pipefail
    trap 'printf "\033[0;31m✗ code-binaries failed\033[0m\n" >&2' ERR
    failed=0
    if [ -n "$(git ls-files services/)" ]; then
        while IFS=$'\t' read -r path kind; do
            case "$kind" in
                *Mach-O*|*ELF*)
                    printf 'Tracked compiled binary in services/: %s (%s)\n' "$path" "$kind" >&2
                    failed=1
                    ;;
            esac
        done < <(git ls-files -z services/ | xargs -0 file -F $'\t' --)
    fi
    for dockerfile in services/*/Dockerfile; do
        [ -f "$dockerfile" ] || continue
        grep -Eq '^[[:space:]]*COPY[[:space:]]+\.[[:space:]]+' "$dockerfile" || continue
        dir=$(dirname "$dockerfile")
        name=$(basename "$dir")
        ignore="$dir/.dockerignore"
        if [ ! -f "$ignore" ]; then
            printf '%s copies build context without %s\n' "$dockerfile" "$ignore" >&2
            failed=1
            continue
        fi
        entries=$(sed 's/#.*//; s/^[[:space:]]*//; s/[[:space:]]*$//' "$ignore")
        if ! printf '%s\n' "$entries" | grep -Eq "^/?${name}$"; then
            printf '%s must exclude %s\n' "$ignore" "$name" >&2
            failed=1
        fi
        if [ -f "$dir/go.mod" ] && ! printf '%s\n' "$entries" | grep -Eq '^(\*\*/)?\*_test\.go$'; then
            printf '%s must exclude *_test.go\n' "$ignore" >&2
            failed=1
        fi
    done
    if [ "$failed" -ne 0 ]; then
        exit 1
    fi
    printf "\033[0;32m✓ code-binaries passed\033[0m\n"

# Audit Go and Python dependencies.
code-audit:
    #!/usr/bin/env bash
    set -euo pipefail
    trap 'printf "\033[0;31m✗ code-audit failed\033[0m\n" >&2' ERR
    ./scripts/ci-go.sh audit
    ./scripts/ci-python.sh audit
    printf "\033[0;32m✓ code-audit passed\033[0m\n"

# Run the template's Go meta-linter.
code-lint:
    #!/usr/bin/env bash
    set -euo pipefail
    trap 'printf "\033[0;31m✗ code-lint failed\033[0m\n" >&2' ERR
    ./scripts/ci-go.sh lint
    printf "\033[0;32m✓ code-lint passed\033[0m\n"

# Run Go and Python architecture checks.
code-architecture:
    #!/usr/bin/env bash
    set -euo pipefail
    trap 'printf "\033[0;31m✗ code-architecture failed\033[0m\n" >&2' ERR
    ./scripts/ci-go.sh architecture
    ./scripts/ci-python.sh architecture
    printf "\033[0;32m✓ code-architecture passed\033[0m\n"

# Generate the Python template's source statistics report.
code-stats:
    @mkdir -p reports
    @git ls-files -z -- '*.go' '*.py' '*.sh' '*.md' '*.toml' '*.yaml' '*.yml' \
        ':(exclude,glob)**/vendor/**' | \
        xargs -0 uv run --project config/ci/python --locked pygount --format=summary | tee reports/code-stats.txt

# Run JS/UI, manifest, Go, and Python test suites.
test:
    #!/usr/bin/env bash
    set -euo pipefail
    trap 'printf "\033[0;31m✗ test failed\033[0m\n" >&2' ERR
    node --check scripts/init-llm-gateway.js
    node --check scripts/generate-kind-config.js
    node --check scripts/init-openobserve.js
    node --check scripts/init-orchestrator.js
    node --check scripts/sync-seeds.js
    node --check scripts/e2e-ui.js
    node --check scripts/init-jetstream.js
    node --check scripts/verify-factory-measurements.js
    node --check scripts/verify-workflow-events.js
    node --check scripts/verify-scheduler.js
    node --test --test-reporter=dot scripts/jetstream.test.js
    node --test --test-reporter=dot scripts/seeds.test.js
    node --check scripts/auxiliary-targets.test.js
    node --check scripts/lifecycle.test.js
    node --check scripts/migrate-unpack-inputs.js
    node --check scripts/migrate-unpack-inputs.test.js
    node --check scripts/migrate-agent-timeout.js
    node --check scripts/migrate-agent-timeout.test.js
    node --check scripts/mem.js
    node --check scripts/mem.test.js
    for script in services/factory-ui/web/*.js; do node --check "$script"; done
    node --test --test-reporter=dot scripts/auxiliary-targets.test.js scripts/scripts.test.js scripts/e2e-multi-devpods.test.js scripts/e2e-pod-targets.test.js scripts/e2e-ui.test.js scripts/lifecycle.test.js scripts/migrate-systemprompt.test.js scripts/migrate-unpack-inputs.test.js scripts/migrate-agent-timeout.test.js scripts/code-docs.test.js scripts/openobserve.test.js scripts/log-collector.test.js scripts/mem.test.js
    # Every UI test file, found by name: a new *_test.mjs runs here without being listed.
    node --test --test-reporter=dot services/factory-ui/*_test.mjs
    kubectl kustomize infra/kubernetes/overlays/local >/dev/null
    ./scripts/ci-go.sh test
    ./scripts/ci-python.sh test
    printf "\033[0;32m✓ test passed\033[0m\n"

# Run the integration tests with isolated temporary processes; no cluster needed.
integration:
    #!/usr/bin/env bash
    set -euo pipefail
    trap 'printf "\033[0;31m✗ integration failed\033[0m\n" >&2' ERR
    ./scripts/integration.sh
    printf "\033[0;32m✓ integration passed\033[0m\n"

# Run the end-to-end tests against the running factory; they fail unless it is fully up.
e2e:
    @./scripts/e2e.sh

# Run the tests and enforce the template coverage thresholds.
test-coverage:
    #!/usr/bin/env bash
    set -euo pipefail
    trap 'printf "\033[0;31m✗ test-coverage failed\033[0m\n" >&2' ERR
    ./scripts/ci-go.sh coverage
    ./scripts/ci-python.sh coverage
    printf "\033[0;32m✓ test-coverage passed\033[0m\n"

# Explicitly index existing registry versions. Run after deploying the new sqldb and registry
# images and before exposing paginated collection reads.
migrate-registry-index:
    KUBE_CONTEXT={{context}} FACTORY_NAMESPACE={{namespace}} ./scripts/migrate-registry-index.sh

ci-checks := "check init code-format code-style code-typecheck code-security code-deptry code-spell code-semgrep code-docs code-binaries code-audit test integration code-architecture code-lint code-lspchecks test-coverage"

# Run the guardrail recipes quietly; show each recipe's own result line and the first failure's output.
ci:
    #!/usr/bin/env bash
    set -euo pipefail
    ci_log=$(mktemp)
    trap 'rm -f "$ci_log"' EXIT
    for check in {{ci-checks}}; do
        just "$check" > "$ci_log" 2>&1 || {
            cat "$ci_log" >&2
            exit 1
        }
        grep -v '^$' "$ci_log" | tail -n 1
    done
    printf 'All CI checks passed\n'

# Run the same guardrail recipes with their output visible.
ci-verbose:
    #!/usr/bin/env bash
    set -euo pipefail
    for check in {{ci-checks}}; do
        printf '\n=== %s ===\n' "$check"
        just "$check"
    done
    printf '\nAll CI checks passed\n'

# Prove live isolation from disposable agent and dev-pod contexts without model calls.
_verify-registry-isolation:
    KUBE_CONTEXT={{context}} FACTORY_NAMESPACE={{namespace}} DEVPOD_NAMESPACE={{namespace}}-devpods PROBE_JOB_TIMEOUT=90s PROBE_HTTP_TIMEOUT_SECONDS=3 ./scripts/verify-registry-isolation.sh
