"""MCP tool gateway: serves each host-editable Python file in /tools as an MCP namespace.

Every non-underscore .py file in TOOLS_DIR (default /tools) becomes a namespace
named after the file stem (for example, factory.py -> POST /mcp/factory,
devpod.py -> POST /mcp/devpod, skills.py -> POST /mcp/skills). Every public
module-level function defined in a file becomes an MCP tool in that namespace:
its docstring is the description and its type hints are the input schema.

The streamable HTTP transport runs stateless with JSON responses at
POST /mcp/{namespace}, so every request gets one application/json JSON-RPC reply
and no session ID. GET /api/namespaces returns the sorted list of namespaces.
GET /healthz returns 200 while the process is alive. GET /readyz returns 200
only when at least one namespace file exists and every namespace imported and
registered every public tool successfully.

A background thread checks the tools directory every 2 seconds. When any tool
file is added, removed, or modified, the process logs one line and exits with
code 0; Kubernetes then restarts the container with the updated tools.
"""

import functools
import importlib.util
import inspect
import json
import os
import sys
import threading
import time
import traceback
from collections.abc import AsyncGenerator, Callable
from contextlib import AsyncExitStack, asynccontextmanager
from pathlib import Path
from types import FunctionType, ModuleType
from typing import Any

import factory
import uvicorn
from mcp.server.mcpserver import MCPServer
from mcp_types import CallToolResult, TextContent
from starlette.applications import Starlette
from starlette.requests import Request
from starlette.responses import JSONResponse, Response
from starlette.routing import BaseRoute, Route

WATCH_INTERVAL = 2.0


def log(level: str, msg: str, **fields: object) -> None:
    """Print one JSON log line with the time, the level, the message and the given fields."""
    record = {"time": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()), "level": level, "msg": msg, **fields}
    print(json.dumps(record, default=str), flush=True)


def namespace_files(tools_dir: Path) -> list[Path]:
    """Return the sorted non-underscore .py files in tools_dir."""
    if not tools_dir.is_dir():
        return []
    return sorted(p for p in tools_dir.glob("*.py") if p.is_file() and not p.name.startswith("_"))


def load_tools(path: Path, module_name: str | None = None) -> ModuleType | None:
    """Import one tools file by path, or log the error and return None."""
    name = module_name or f"tool_ns_{path.stem}"
    try:
        spec = importlib.util.spec_from_file_location(name, path)
        if spec is None or spec.loader is None:
            raise ImportError(f"cannot load {path}")
        module = importlib.util.module_from_spec(spec)
        sys.modules[name] = module
        spec.loader.exec_module(module)
        return module
    except Exception as exc:
        sys.modules.pop(name, None)
        log("ERROR", "loading tools failed", path=str(path), error=f"{type(exc).__name__}: {exc}")
        return None


def public_functions(module: ModuleType) -> list[FunctionType]:
    """Return the functions defined in the module whose names do not start with "_"."""
    return [
        fn for name, fn in vars(module).items() if not name.startswith("_") and inspect.isfunction(fn) and fn.__module__ == module.__name__
    ]


# Long enough for a refusal that names the rule, the reason and what to do instead, with a
# list of allowed commands.
MAX_ERROR_TEXT = 2000


def reporting_errors[**P](fn: Callable[P, Any]) -> Callable[P, Any]:
    """Wrap a tool so that the caller receives the message of the exception the tool raised.

    The wrapper takes the tool's parameters and returns what the tool returns, or
    a CallToolResult that carries the error; it is async when the tool is.

    The MCP server answers any exception other than its own ToolError with only
    "Error executing tool <name>", which drops the text that tells a model how to
    correct its call. A ValueError is how a tool refuses a call, so its message is
    the answer. Any other exception is logged with its traceback and answered
    with its type and first line.
    """

    def failed(exc: Exception) -> CallToolResult:
        if isinstance(exc, ValueError) and str(exc).strip():
            message = str(exc)
            log("INFO", "tool refused the call", tool=fn.__name__, error=message)
        else:
            message = f"{type(exc).__name__}: {exc}".strip().split("\n", 1)[0].removesuffix(":")
            log("ERROR", "tool failed", tool=fn.__name__, error=message, traceback=traceback.format_exc())
        if fn.__name__ not in ("read_skill", "run_skill_script"):
            message = message[:MAX_ERROR_TEXT]
        return CallToolResult(content=[TextContent(type="text", text=message)], is_error=True)

    if inspect.iscoroutinefunction(fn):

        @functools.wraps(fn)
        async def async_tool(*args: P.args, **kwargs: P.kwargs) -> object:
            try:
                return await fn(*args, **kwargs)
            except Exception as exc:
                return failed(exc)

        return async_tool

    @functools.wraps(fn)
    def tool(*args: P.args, **kwargs: P.kwargs) -> object:
        try:
            return fn(*args, **kwargs)
        except Exception as exc:
            return failed(exc)

    return tool


def _build_namespace(path: Path) -> tuple[str, MCPServer, bool]:
    """Load one namespace file and return (namespace, MCPServer, ready)."""
    namespace = path.stem
    mcp = MCPServer(f"tool-gateway-{namespace}", log_level="WARNING")
    module = load_tools(path)
    names: list[str] = []
    registration_failed = False
    for fn in public_functions(module) if module else []:
        try:
            mcp.add_tool(reporting_errors(fn))
            names.append(fn.__name__)
        except Exception as exc:
            registration_failed = True
            log("ERROR", "registering tool failed", namespace=namespace, tool=fn.__name__, error=f"{type(exc).__name__}: {exc}")
    ready = module is not None and not registration_failed
    log("INFO", "tools registered", namespace=namespace, path=str(path), tools=names, ready=ready)
    return namespace, mcp, ready


def build_app(tools_dir: Path) -> Starlette:
    """Return the ASGI app serving every namespace file in tools_dir."""
    files = namespace_files(tools_dir)
    subapps: list[Starlette] = []
    namespaces: list[str] = []
    all_ready = len(files) > 0
    for path in files:
        ns, mcp, ns_ready = _build_namespace(path)
        all_ready = all_ready and ns_ready
        namespaces.append(ns)
        # The server runs in a pod and must be reachable from other pods, so it listens on all interfaces.
        subapp = mcp.streamable_http_app(
            streamable_http_path=f"/mcp/{ns}",
            stateless_http=True,
            json_response=True,
            host="0.0.0.0",  # nosec B104
        )
        subapps.append(subapp)

    async def healthz(_: Request) -> Response:
        return Response(status_code=200)

    async def readyz(_: Request) -> Response:
        return Response(status_code=200 if all_ready else 503)

    async def list_namespaces(_: Request) -> JSONResponse:
        return JSONResponse({"namespaces": namespaces})

    routes: list[BaseRoute] = [
        Route("/healthz", healthz, methods=["GET"]),
        Route("/readyz", readyz, methods=["GET"]),
        Route("/api/namespaces", list_namespaces, methods=["GET"]),
    ]
    for subapp in subapps:
        routes.extend(subapp.routes)

    @asynccontextmanager
    async def lifespan(_: Starlette) -> AsyncGenerator[None]:
        async with AsyncExitStack() as stack:
            for subapp in subapps:
                await stack.enter_async_context(subapp.router.lifespan_context(subapp))
            yield

    return Starlette(routes=routes, lifespan=lifespan)


def mtime(path: Path) -> float | None:
    """Return the file's modification time, or None when it cannot be read."""
    try:
        return path.stat().st_mtime
    except OSError:
        return None


def directory_snapshot(tools_dir: Path) -> dict[str, float | None]:
    """Return {filename: mtime} for all non-underscore .py files in tools_dir."""
    return {p.name: mtime(p) for p in namespace_files(tools_dir)}


def watch(tools_dir: Path) -> None:
    """Exit the process with code 0 once any namespace file is added, removed, or changed."""
    initial = directory_snapshot(tools_dir)
    while True:
        time.sleep(WATCH_INTERVAL)
        if directory_snapshot(tools_dir) != initial:
            log("INFO", "tools directory changed, exiting for restart", path=str(tools_dir))
            os._exit(0)


def main() -> None:
    """Serve all namespace files in TOOLS_DIR on PORT and exit for a restart when they change."""
    factory.load_config()
    tools_dir = Path(os.environ.get("TOOLS_DIR", "/tools"))
    port = int(os.environ.get("PORT", "8080"))
    app = build_app(tools_dir)
    threading.Thread(target=watch, args=(tools_dir,), daemon=True).start()
    log("INFO", "tool gateway listening", address=f"0.0.0.0:{port}", tools_dir=str(tools_dir))
    uvicorn.run(app, host="0.0.0.0", port=port, access_log=False, log_level="warning")  # nosec B104


if __name__ == "__main__":
    main()
