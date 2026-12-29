#!/usr/bin/env bash
# End-to-end tests against the running factory: ./scripts/e2e.sh [test]
#   ui                 the test fixtures (fixtures/factory, group "test") through the factory UI, then sweep
#   ui-pages           every page has what it shows (files served, requests answered); starts no run
#   ui-sweep           remove every run of a test workflow; fail if one is left
#   openobserve       replacement only in a fresh disposable OpenObserve test stream
#   measurements-live  the real projector against a unique disposable live OpenObserve stream
#   factory-tools      verify granted and denied calls, then prove registry isolation
#   multi-devpods-empty two repository-free pods, real reader and independent file checks
#   multi-devpods-parallel concurrent readers on two repository-free pods
#   multi-devpods-shared-empty sequential, nested and disjoint team access
#   pod-isolation       verify a scoped write and refusal against a second repository-free pod
#   pod-targets         command, skill, chat, explicit stop and forced shutdown
#   pod-rejection       test-only review rejection with corrected receipts
#   multi-devpods       local git-host and test agents on the deployed factory
#   git-providers-live  explicit authorized targets only, excluded from default suites
# Without a test it runs all live checks. Every test first fails unless the
# factory is fully up. FACTORY_UI overrides the factory UI address (default http://localhost:8082).
set -euo pipefail
cd "$(dirname "$0")/.."

tests="factory-tools ui multi-devpods pod-targets pod-rejection functions openobserve measurements-live"

usage() {
  printf 'usage: %s [factory-tools|ui|ui-pages|ui-sweep|pod-isolation|pod-targets|pod-rejection|multi-devpods-parallel|multi-devpods-shared-empty|multi-devpods-empty|multi-devpods|git-providers-live|functions|openobserve|measurements-live]\n' "$0" >&2
  exit 2
}

preflight() {
  if ! just status >/dev/null 2>&1; then
    printf 'The factory is not running: start it with just start\n' >&2
    exit 1
  fi
  node scripts/e2e-ui.js preflight
}

run() {
  case "$1" in
    factory-tools) node scripts/e2e-factory-tools.js ;;
    ui) node scripts/e2e-ui.js ;;
    ui-pages) node scripts/e2e-ui.js pages ;;
    ui-sweep) node scripts/e2e-ui.js sweep ;;
    pod-isolation) node scripts/e2e-multi-devpods.js isolation ;;
    pod-targets) node scripts/e2e-pod-targets.js ;;
    pod-rejection) node scripts/e2e-multi-devpods.js rejection ;;
    multi-devpods-parallel) node scripts/e2e-multi-devpods.js parallel ;;
    multi-devpods-shared-empty) node scripts/e2e-multi-devpods.js shared-empty ;;
    multi-devpods-empty) node scripts/e2e-multi-devpods.js empty ;;
    multi-devpods) node scripts/e2e-multi-devpods.js ;;
    # The read-only hosted preflight never starts a run. Do not remove
    # another suite's runs when this check has no configured targets.
    git-providers-live) node scripts/e2e-git-providers-live.js ;;
    functions)
      rc=0
      node scripts/e2e-functions.js || rc=$?
      node scripts/e2e-ui.js sweep || rc=1
      return "$rc"
      ;;
    openobserve) node scripts/verify-openobserve.js ;;
    measurements-live) VERIFY_REAL_OPENOBSERVE=1 node scripts/verify-factory-measurements.js ;;
    *) usage ;;
  esac
}

case "${1:-}" in
  "")
    preflight
    for test in $tests; do
      printf '\n=== e2e: %s ===\n' "$test"
      run "$test"
    done
    ;;
  factory-tools | ui | ui-pages | ui-sweep | pod-isolation | pod-targets | pod-rejection | multi-devpods-parallel | multi-devpods-shared-empty | multi-devpods-empty | multi-devpods | git-providers-live | functions | openobserve | measurements-live)
    preflight
    run "$1"
    ;;
  *) usage ;;
esac
