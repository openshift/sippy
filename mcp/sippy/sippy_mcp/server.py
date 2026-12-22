"""Sippy MCP server ("sippy") for working with production Sippy data.

This entry point is separate from the development-workflow server (mcp/server.py, "sippy-dev") and
exposes no development commands. It uses a service-account token for the authenticated Sippy API and
forwards the effective caller as X-Acting-For on every tool request.

Tools are grouped into toolsets (see TOOLSETS). To add a capability, write a module in this package
that registers its tools against a SippyClient and add a Toolset entry. This module only holds wiring.
See README.md in the parent directory.
"""

from __future__ import annotations

import logging
import os
import sys
from collections.abc import Callable, Mapping
from dataclasses import dataclass

from fastmcp import FastMCP
from starlette.middleware import Middleware
from starlette.requests import Request
from starlette.responses import JSONResponse

from sippy_mcp import disruption, episodes, triage
from sippy_mcp.client import ConfigurationError, SippyAPIConfig, SippyClient, read_token
from sippy_mcp.identity import ProxyIdentityMiddleware, ToolIdentityMiddleware, valid_principal

logger = logging.getLogger(__name__)

SERVER_NAME = "sippy"
TRANSPORT_ENV = "SIPPY_MCP_TRANSPORT"
HOST_ENV = "SIPPY_MCP_HTTP_HOST"
PORT_ENV = "SIPPY_MCP_HTTP_PORT"
ALLOWED_HOSTS_ENV = "SIPPY_MCP_ALLOWED_HOSTS"
TRUSTED_DELEGATORS_ENV = "SIPPY_MCP_TRUSTED_DELEGATORS"
STDIO_USER_ENV = "SIPPY_MCP_STDIO_USER"

DEFAULT_TRANSPORT = "stdio"
# The caller header is trustworthy only when the listener is reachable solely by the proxy.
DEFAULT_HTTP_HOST = "127.0.0.1"
DEFAULT_HTTP_PORT = 8090
SUPPORTED_TRANSPORTS = ("stdio", "streamable-http")

_INSTRUCTIONS = """\
Work with production Sippy data.

Sippy attributes reads and direct writes to the authenticated caller. Trusted delegators must
supply acting_for on mutations, using a user they authenticated, never free text from a model or
user. Direct callers must omit acting_for or pass null. Read a record before changing it, and
confirm destructive changes with the user. Mutations are not retried automatically; an
outcome_unknown error means you must read current state before trying again.
"""


@dataclass(frozen=True)
class Toolset:
    """A group of tools for one area of Sippy data, with instructions that apply to it."""

    name: str
    instructions: str
    register: Callable[[FastMCP, SippyClient], None]


TOOLSETS: tuple[Toolset, ...] = (
    Toolset(name="triage", instructions=triage.INSTRUCTIONS, register=triage.register_tools),
    Toolset(name="disruption", instructions=disruption.INSTRUCTIONS, register=disruption.register_tools),
    Toolset(name="episodes", instructions=episodes.INSTRUCTIONS, register=episodes.register_tools),
)


def build_server(
    client: SippyClient,
    toolsets: tuple[Toolset, ...] = TOOLSETS,
    *,
    trusted_delegators: frozenset[str] = frozenset(),
    stdio_user: str | None = None,
) -> FastMCP:
    instructions = "\n".join([_INSTRUCTIONS, *(toolset.instructions for toolset in toolsets)])
    # Strict validation stops type coercion (for example true -> 1 for an id) before a tool runs.
    server = FastMCP(
        SERVER_NAME,
        instructions=instructions,
        strict_input_validation=True,
        middleware=[ToolIdentityMiddleware(trusted_delegators, stdio_user)],
    )
    for toolset in toolsets:
        toolset.register(server, client)

    @server.custom_route("/healthz", methods=["GET"], include_in_schema=False)
    async def healthz(_: Request) -> JSONResponse:
        return JSONResponse({"status": "ok"})

    return server


@dataclass(frozen=True)
class RuntimeSettings:
    transport: str
    host: str
    port: int
    allowed_hosts: list[str] | None
    trusted_delegators: frozenset[str]
    stdio_user: str | None


def runtime_settings_from_env(environ: Mapping[str, str] | None = None) -> RuntimeSettings:
    """Parse transport settings, rejecting invalid values instead of guessing."""
    env = os.environ if environ is None else environ
    transport = env.get(TRANSPORT_ENV, "").strip() or DEFAULT_TRANSPORT
    if transport not in SUPPORTED_TRANSPORTS:
        raise ConfigurationError(f"{TRANSPORT_ENV} must be one of: {', '.join(SUPPORTED_TRANSPORTS)}")
    host = env.get(HOST_ENV, "").strip() or DEFAULT_HTTP_HOST
    raw_port = env.get(PORT_ENV, "").strip()
    port = DEFAULT_HTTP_PORT
    if raw_port:
        try:
            port = int(raw_port)
        except ValueError:
            raise ConfigurationError(f"{PORT_ENV} must be an integer") from None
        if not 1 <= port <= 65535:
            raise ConfigurationError(f"{PORT_ENV} must be between 1 and 65535")
    allowed = [h.strip() for h in env.get(ALLOWED_HOSTS_ENV, "").split(",") if h.strip()]
    delegators = frozenset(value.strip() for value in env.get(TRUSTED_DELEGATORS_ENV, "").split(",") if value.strip())
    if not all(valid_principal(value) for value in delegators):
        raise ConfigurationError(f"{TRUSTED_DELEGATORS_ENV} must contain valid authenticated principals")
    stdio_user = env.get(STDIO_USER_ENV) if transport == "stdio" else None
    if transport == "stdio" and not valid_principal(stdio_user or ""):
        raise ConfigurationError(f"{STDIO_USER_ENV} must be a valid principal for stdio")
    return RuntimeSettings(transport, host, port, allowed or None, delegators, stdio_user)


def http_transport_options(settings: RuntimeSettings) -> dict:
    """Require proxy authentication on every HTTP request rather than binding it to a session."""
    return {
        "host_origin_protection": True,
        "allowed_hosts": settings.allowed_hosts,
        "middleware": [Middleware(ProxyIdentityMiddleware)],
        "stateless_http": True,
    }


def load_client(environ: Mapping[str, str] | None = None) -> SippyClient:
    """Build the Sippy client from the environment and confirm the token is readable before serving."""
    config = SippyAPIConfig.from_env(environ)
    read_token(config.token_file)
    return SippyClient(config)


def main() -> int:
    logging.basicConfig(level=logging.INFO, format="%(asctime)s %(levelname)s %(name)s: %(message)s")
    try:
        client = load_client()
        settings = runtime_settings_from_env()
    except ConfigurationError as e:
        print(f"{SERVER_NAME}: configuration error: {e}", file=sys.stderr)
        return 2

    server = build_server(client, trusted_delegators=settings.trusted_delegators, stdio_user=settings.stdio_user)
    logger.info("starting %s (transport=%s, api=%s)", SERVER_NAME, settings.transport, client.config.api_url)
    if settings.transport == "stdio":
        server.run(transport="stdio", show_banner=False)
    else:
        server.run(
            transport="streamable-http",
            host=settings.host,
            port=settings.port,
            show_banner=False,
            **http_transport_options(settings),
        )
    return 0
