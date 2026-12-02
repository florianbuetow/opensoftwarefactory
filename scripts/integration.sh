#!/usr/bin/env bash
# Integration tests: real service processes with isolated temporary data, no cluster needed.
# ./scripts/integration.sh [test]
#   measurements      real blobstore/evaluation processes; no cluster mutation
#   workflow-events   real JetStream/Temporal and factory processes with a deterministic model fixture
#   scheduler         real Blobstore/SQLite/Temporal/Orchestrator processes for restart catch-up & cooldown
#   github-connector  real JetStream/Temporal/Connectors/MCP Gateway with fake GitHub App & API
# Without a test it runs all four.
set -euo pipefail
cd "$(dirname "$0")/.."

tests="measurements workflow-events scheduler github-connector"

usage() {
  printf 'usage: %s [measurements|workflow-events|scheduler|github-connector]\n' "$0" >&2
  exit 2
}

run() {
  case "$1" in
    measurements) node scripts/verify-factory-measurements.js ;;
    workflow-events) node scripts/verify-workflow-events.js ;;
    scheduler) node scripts/verify-scheduler.js ;;
    github-connector) node scripts/verify-github-connector.js ;;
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
  measurements | workflow-events | scheduler | github-connector) run "$1" ;;
  *) usage ;;
esac
