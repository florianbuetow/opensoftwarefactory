#!/usr/bin/env bash
# Integration tests: real service processes with isolated temporary data, no cluster needed.
# ./scripts/integration.sh [test]
#   measurements      real blobstore/evaluation processes; no cluster mutation
#   workflow-events   real JetStream/Temporal and factory processes with a deterministic model fixture
#   scheduler         real Blobstore/SQLite/Temporal/Orchestrator processes for restart catch-up & cooldown
#   github-connector  real JetStream/Temporal/Connectors/MCP Gateway with fake GitHub App & API
#   integrations      real JetStream/Temporal/Integrations/MCP Gateway with mock SaaS servers
#   factory-tools     real agent, assignment, tool-gateway, registry and replay cycle
#   git-providers     controlled Git provider APIs and deliveries
#   multi-devpods     real Temporal, gateways and agent with controlled pod readiness
# Without a test it runs every case.
set -euo pipefail
cd "$(dirname "$0")/.."

tests="measurements factory-tools workflow-events scheduler github-connector git-providers multi-devpods integrations functions"

usage() {
  printf 'usage: %s [measurements|factory-tools|workflow-events|scheduler|github-connector|git-providers|multi-devpods|integrations|functions]\n' "$0" >&2
  exit 2
}

run() {
  case "$1" in
    measurements) node scripts/verify-factory-measurements.js ;;
    factory-tools) node scripts/verify-workflow-events.js factory-tools ;;
    workflow-events) node scripts/verify-workflow-events.js ;;
    scheduler) node scripts/verify-scheduler.js ;;
    multi-devpods) node scripts/verify-workflow-events.js multi-devpods ;;
    git-providers) node scripts/verify-git-providers.js ;;
    github-connector) node scripts/verify-github-connector.js ;;
    integrations) node scripts/verify-integrations.js ;;
    functions) node scripts/verify-functions-integration.js ;;
    *) usage ;;
  esac
}

case "${1:-}" in
  "")
    for test in $tests; do
      printf '\n=== integration: %s ===\n' "$test"
      run "$test"
    done
    ;;
  measurements | factory-tools | workflow-events | scheduler | github-connector | git-providers | multi-devpods | integrations | functions) run "$1" ;;
  *) usage ;;
esac
