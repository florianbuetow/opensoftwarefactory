#!/usr/bin/env python3
"""Probe live factory service boundaries from one disposable Kubernetes context."""

from concurrent.futures import ThreadPoolExecutor
import json
import os
import socket
import sys
import urllib.error
import urllib.request


def request(target: dict[str, object]) -> tuple[str, int | str]:
    headers: dict[str, str] = {}
    if "headers" in target:
        configured_headers = target["headers"]
        if not isinstance(configured_headers, dict):
            raise ValueError("target headers must be an object")
        headers = {str(key): str(value) for key, value in configured_headers.items()}
    if "registry_auth" in target and target["registry_auth"]:
        headers["X-Factory-Registry-Key"] = os.environ["FACTORY_REGISTRY_KEY"]
    data = None
    if "body" in target:
        data = str(target["body"]).encode()
    method = "GET"
    if "method" in target:
        method = str(target["method"])
    req = urllib.request.Request(str(target["url"]), headers=headers, data=data, method=method)
    try:
        with urllib.request.urlopen(req, timeout=float(os.environ["PROBE_HTTP_TIMEOUT_SECONDS"])) as response:
            return "http", response.status
    except urllib.error.HTTPError as error:
        return "http", error.code
    except urllib.error.URLError as error:
        if isinstance(error.reason, socket.gaierror):
            return "dns", type(error.reason).__name__
        return "network", type(error.reason).__name__
    except (TimeoutError, OSError) as error:
        return "network", type(error).__name__


def main() -> int:
    targets = json.loads(os.environ["PROBE_TARGETS"])
    failures: list[str] = []
    with ThreadPoolExecutor() as pool:
        results = list(pool.map(request, targets))
    for target, (outcome, detail) in zip(targets, results, strict=True):
        expectation = str(target["expect"])
        expected_status = 200
        if "status" in target:
            expected_status = int(target["status"])
        allowed = expectation == "allow" and outcome == "http" and detail == expected_status
        denied = expectation == "deny" and (outcome == "network" or detail in (401, 403))
        record = {"name": target["name"], "outcome": outcome, "detail": detail, "expected": expectation}
        print(json.dumps(record, sort_keys=True), flush=True)
        if not (allowed or denied):
            failures.append(f"{target['name']}: got {outcome} {detail}, expected {expectation}")
    if failures:
        print("\n".join(failures), file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
