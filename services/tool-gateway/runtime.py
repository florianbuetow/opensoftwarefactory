"""Private bootstrap and per-call authorization for built-in MCP namespaces."""

import hmac
import json
import logging
from collections.abc import AsyncIterator
from contextvars import ContextVar
from typing import Any, Protocol, cast

import factory
import httpx
from starlette.concurrency import run_in_threadpool
from starlette.middleware.base import BaseHTTPMiddleware, RequestResponseEndpoint
from starlette.requests import Request
from starlette.responses import JSONResponse, Response

current: ContextVar[dict[str, Any]] = ContextVar("assignment")
logger = logging.getLogger("factory.assignment")
logger.setLevel(logging.INFO)
IDENTITY = (
    "X-Trace-Id",
    "X-Execution-Id",
    "X-Agent-Ref",
    "X-Step-Id",
    "X-Activity-Id",
    "X-Activity-Attempt",
    "X-Workflow-Ref",
    "X-Factory-Member",
    "X-Factory-Workspace",
    "X-Factory-Pod",
    "X-Factory-Manifest-Ref",
)


def forward_actor(request: httpx.Request) -> None:
    """Attach the verified actor only to trusted backend requests."""
    caller = current.get(None)
    if caller is None:
        return
    request.headers["X-Creator"] = "agent:" + caller["agent"]
    request.headers["X-Factory-Caller-Trace"] = caller["trace"]
    request.headers["X-Factory-Tool"] = caller["tool"]


def forward_assignment(request: httpx.Request) -> None:
    """Forward the capability only to its issuing authority."""
    caller = current.get(None)
    if caller is not None:
        request.headers["X-Factory-Caller"] = caller["token"]
        request.headers["X-Factory-Gateway-Key"] = factory.required_env("FACTORY_GATEWAY_KEY")


def configure_clients() -> None:
    """Restrict service keys to the corresponding internal clients."""
    for registry in (factory.agents, factory.skills, factory.policies):
        registry.client.headers["X-Factory-Registry-Key"] = factory.required_env("FACTORY_REGISTRY_KEY")
    for service in (factory.agents, factory.skills, factory.policies, factory.orchestrator, factory.evaluation):
        hooks = service.client.event_hooks["request"]
        if forward_actor not in hooks:
            hooks.append(forward_actor)
    hooks = factory.orchestrator.client.event_hooks["request"]
    if forward_assignment not in hooks:
        hooks.append(forward_assignment)


def assignment(request: Request, method: str) -> httpx.Response:
    """Resolve the capability against the live orchestrator assignment."""
    auth = request.headers.get("Authorization")
    if not auth:
        raise PermissionError
    if method == "POST":
        if not hmac.compare_digest(auth, "Bearer " + factory.required_env("FACTORY_WORKER_KEY")):
            raise PermissionError
    elif not auth.startswith("Bearer ") or not auth[7:]:
        raise PermissionError
    headers = {key: request.headers[key] for key in IDENTITY if key in request.headers}
    headers["Authorization"] = "Bearer " + factory.required_env("FACTORY_GATEWAY_KEY")
    if method != "POST":
        headers["X-Factory-Assignment"] = auth[7:]
    response = factory.orchestrator.client.request(method, "/internal/assignment", headers=headers)
    if response.status_code == 403:
        raise PermissionError
    response.raise_for_status()
    return response


def bootstrap(request: Request) -> Response:
    """Return only the current assignment's definition or a pinned dependency."""
    try:
        response = assignment(request, request.method)
        if request.method == "DELETE":
            return Response(status_code=204)
        current = response.json()
        if request.method == "POST":
            name, version = current["agent"].rsplit("@", 1)
            return JSONResponse(
                factory.agents.fetch(name, version), headers={"X-Factory-Assignment": response.headers["X-Factory-Assignment"]}
            )
        settings = current["settings"]
        path = request.path_params["name"]
        if request.path_params["kind"] == "policy":
            pin = settings["policies"].get(path) if "policies" in settings else None
            if pin and factory.REGISTRY_VERSION.fullmatch(pin):
                return JSONResponse(factory.policies.fetch(path, pin))
        elif request.path_params["kind"] == "skill":
            name, _, version = path.rpartition("/")
            if "skills" in settings and settings["skills"].get(name) == version and factory.REGISTRY_VERSION.fullmatch(version):
                return JSONResponse(factory.skills.fetch(name, version))
        return Response(status_code=403)
    except PermissionError:
        return Response(status_code=403)
    except factory.NotFoundError:
        return Response(status_code=404)
    except (ValueError, KeyError, httpx.HTTPError, RuntimeError) as exc:
        logger.error("runtime assignment failed: %s", type(exc).__name__)
        return Response(status_code=502)


def grants(current: dict[str, Any]) -> set[str]:
    """Derive effective grants from immutable assignment settings."""
    settings = current["settings"]
    allowed = set(settings.get("tools") or [])
    if settings.get("skills"):
        allowed.update(("skills/read_skill", "skills/run_skill_script"))
    return allowed


def check_arguments(current: dict[str, Any], ref: str, args: dict[str, Any]) -> None:
    """Keep identities and resource selection within assignment scope."""
    trace = current["trace"]
    if ref.startswith(("factory/", "devpod/", "skills/")):
        _check_workspace(current, ref, args)
    if ref.startswith(("devpod/", "skills/")):
        if args.get("run") != trace or args.get("agent") != current["agent"]:
            raise PermissionError
        if ref.startswith("skills/") and current["settings"]["skills"].get(args["skill"]) != args.get("version"):
            raise PermissionError
    if not ref.startswith("factory/"):
        return
    name = ref.split("/")[1]
    _check_artifact(trace, name, args)
    if name in {"agent_create", "agent_update"}:
        _check_successor(current["settings"], _object(args.get("settings")))


def _check_successor(parent: dict[str, Any], child: dict[str, Any]) -> None:
    fields = {"tools", "skills", "commands", "delegable_skills"}
    if any(key.lower() in fields and key.lower() != key for key in child):
        raise PermissionError
    pins = {f"{name}@{version}" for name, version in _object(parent.get("skills") or {}).items()}
    pins.update(parent.get("delegable_skills") or [])
    for field in fields:
        allowed = pins if field == "skills" else set(parent.get(field) or [])
        if not set(child.get(field) or []).issubset(allowed):
            raise PermissionError


def _check_workspace(caller: dict[str, Any], ref: str, args: dict[str, Any]) -> None:
    for key in ("team", "session"):
        if key in args and (not caller.get("workspace") or args[key] != caller["workspace"]):
            raise PermissionError
    if "member" in args and (args["member"] or None) != (caller.get("member") or None):
        raise PermissionError
    if not ref.startswith(("devpod/", "skills/run_skill_script")):
        _check_legacy_pod(caller, args)
        return
    _check_devpod_target(caller, ref, args)


def _check_legacy_pod(caller: dict[str, Any], args: dict[str, Any]) -> None:
    if args.get("pod") and args["pod"] != caller.get("pod"):
        raise PermissionError


def _check_devpod_target(caller: dict[str, Any], ref: str, args: dict[str, Any]) -> None:
    pods: list[dict[str, Any]] | None = caller.get("pods")
    if not pods:
        if args.get("pod") != caller.get("pod") or args.get("pod_alias") or args.get("checkout"):
            raise PermissionError
        return
    pod = _assigned_pod(pods, args)
    if pod is None:
        raise PermissionError
    checkout = _assigned_checkout(pod, args.get("checkout"))
    if checkout is None:
        raise PermissionError
    read_tools = {"devpod/list_files", "devpod/read_file", "devpod/search", "devpod/get_pull_request"}
    if ref not in read_tools and (pod.get("access") != "write" or checkout.get("read_only")):
        raise PermissionError


def _assigned_pod(pods: list[dict[str, Any]], args: dict[str, Any]) -> dict[str, Any] | None:
    alias, pod_id = args.get("pod_alias"), args.get("pod")
    return next((entry for entry in pods if entry.get("alias") == alias and entry.get("pod_id") == pod_id), None)


def _assigned_checkout(pod: dict[str, Any], alias: object) -> dict[str, Any] | None:
    checkouts: list[dict[str, Any]] | None = pod.get("checkouts")
    if not checkouts:
        return {"alias": "default"} if alias == "default" else None
    return next((entry for entry in checkouts if entry.get("alias") == alias), None)


def _object(value: object) -> dict[str, Any]:
    if not isinstance(value, dict):
        raise ValueError("expected an object")
    return cast(dict[str, Any], value)


def _check_artifact(trace: str, name: str, args: dict[str, Any]) -> None:
    if name in {"get_artifact", "put_artifact", "list_artifacts", "analyze_task_complexity", "workflow_start"}:
        key = "prefix" if name == "list_artifacts" else "input_artifact_id" if name == "workflow_start" else "object_id"
        path = args.get(key)
        if name == "list_artifacts" and (path is None or path == "" or path == f"runs/{trace}"):
            return
        if not isinstance(path, str) or not factory.valid_id(path) or not path.startswith(f"runs/{trace}/"):
            raise PermissionError
        if name == "put_artifact" and (not path.startswith(f"runs/{trace}/artifacts/") or "creator" in args or "trace_id" in args):
            raise PermissionError


def _audit(caller: dict[str, Any], args: dict[str, Any], outcome: str) -> None:
    target_fields = (
        "name",
        "version",
        "workflow_name",
        "workflow_version",
        "base_version",
        "trace_id",
        "schedule_id",
        "binding_id",
        "set_id",
    )
    record = {
        "msg": "factory tool",
        "trace_id": caller["trace"],
        "execution_id": caller["execution"],
        "agent": caller["agent"],
        "step": caller["step"],
        "tool": caller["tool"],
        "target": {key: args[key] for key in target_fields if key in args and isinstance(args[key], str | int)},
        "outcome": outcome,
    }
    print(json.dumps(record), flush=True)


class _StreamingReply(Protocol):
    body_iterator: AsyncIterator[bytes]


class AssignmentBoundary(BaseHTTPMiddleware):
    """Unauthenticated operator catalog reads never confer invocation authority."""

    async def dispatch(self, request: Request, call_next: RequestResponseEndpoint) -> Response:
        """Check tool grants before the MCP server dispatches the request."""
        if not request.url.path.startswith("/mcp/") or request.method != "POST":
            return await call_next(request)
        try:
            body = _object(await request.json())
        except ValueError:
            return Response(status_code=400)
        method = body.get("method")
        if method in ("initialize", "notifications/initialized", "notifications/cancelled"):
            return await call_next(request)
        if method == "tools/list" and "authorization" not in request.headers:
            return await call_next(request)
        if method not in ("tools/list", "tools/call"):
            return Response(status_code=403)
        ns = request.url.path.removeprefix("/mcp/")
        try:
            params = _object(body["params"]) if "params" in body else {}
            arguments = _object(params["arguments"]) if "arguments" in params else {}
        except ValueError:
            return Response(status_code=400)
        ref = f"{ns}/{params.get('name')}"
        return await self._authorized(request, call_next, ns, ref, method, arguments)

    async def _authorized(
        self, request: Request, call_next: RequestResponseEndpoint, ns: str, ref: str, method: str, arguments: dict[str, Any]
    ) -> Response:
        caller: dict[str, Any] = {}
        try:
            caller = _object((await run_in_threadpool(assignment, request, "GET")).json())
            caller["tool"] = ref
            allowed = grants(caller)
            if method == "tools/call":
                if ref not in allowed:
                    raise PermissionError
                check_arguments(caller, ref, arguments)
        except (PermissionError, TypeError, KeyError, ValueError):
            if all(key in caller for key in ("trace", "execution", "step", "agent", "tool")):
                _audit(caller, arguments, "denied")
            else:
                logger.warning("factory tool denied tool=%s trace=%s", ref, request.headers.get("X-Trace-Id"))
            return Response(status_code=403)
        except httpx.HTTPError as exc:
            logger.error("assignment unavailable: %s", type(exc).__name__)
            return Response(status_code=502)
        caller["token"] = request.headers["Authorization"][7:]
        token = current.set(caller)
        try:
            response = await call_next(request)
        finally:
            current.reset(token)
        if response.status_code != 200:
            return response
        payload = json.loads(b"".join([bytes(chunk) async for chunk in cast(_StreamingReply, response).body_iterator]))
        if "error" in payload:
            logger.warning("factory MCP error tool=%s trace=%s", ref, caller["trace"])
            return JSONResponse(payload)
        result = payload["result"]
        if method == "tools/list" and "tools" in result:
            result["tools"] = [tool for tool in result["tools"] if ns + "/" + tool["name"] in allowed]
        else:
            _audit(caller, arguments, "failed" if result.get("isError") else "completed")
        return JSONResponse(cast(dict[str, Any], payload))
