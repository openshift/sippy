"""Resolve the effective Sippy user at the MCP transport and tool boundaries."""

from contextvars import ContextVar

from fastmcp.exceptions import NotFoundError
from fastmcp.server.dependencies import get_context
from fastmcp.server.middleware import Middleware
from fastmcp.tools.base import ToolResult
from starlette.datastructures import Headers
from starlette.responses import JSONResponse
from starlette.types import ASGIApp, Receive, Scope, Send

from sippy_mcp.client import MAX_ACTING_FOR_CHARS, ToolFailure, request_identity, validate_acting_for

_proxy_principal: ContextVar[str | None] = ContextVar("proxy_principal", default=None)


def valid_principal(value: str) -> bool:
    """Accept one unambiguous principal that can be sent verbatim as an HTTP header."""
    return (
        0 < len(value) <= MAX_ACTING_FOR_CHARS
        and value == value.strip()
        and value.isascii()
        and value.isprintable()
        and "," not in value
    )


class ProxyIdentityMiddleware:
    """Require a single principal from the authenticating proxy, except for the health probe."""

    def __init__(self, app: ASGIApp) -> None:
        self.app = app

    async def __call__(self, scope: Scope, receive: Receive, send: Send) -> None:
        if scope["type"] != "http" or (scope["path"] == "/healthz" and scope["method"] in {"GET", "HEAD"}):
            await self.app(scope, receive, send)
            return

        principals = Headers(scope=scope).getlist("x-forwarded-user")
        if len(principals) != 1 or not valid_principal(principals[0]):
            response = JSONResponse({"error": "Valid proxy-authenticated identity required"}, status_code=401)
            await response(scope, receive, send)
            return

        token = _proxy_principal.set(principals[0])
        try:
            await self.app(scope, receive, send)
        finally:
            _proxy_principal.reset(token)


class ToolIdentityMiddleware(Middleware):
    """Bind the effective identity to all Sippy requests made by a single tool call."""

    def __init__(self, trusted_delegators: frozenset[str], stdio_user: str | None) -> None:
        self.trusted_delegators = trusted_delegators
        self.stdio_user = stdio_user

    async def on_call_tool(self, context, call_next) -> ToolResult:
        principal = _proxy_principal.get() or self.stdio_user
        acting_for = (context.message.arguments or {}).get("acting_for")
        try:
            if not principal:
                raise ToolFailure("unauthenticated", "Authenticated caller identity required")
            effective_user = principal
            if principal in self.trusted_delegators:
                tool = await get_context().fastmcp.get_tool(context.message.name)
                if tool is None:
                    raise NotFoundError(f"Unknown tool: {context.message.name!r}")
                if "acting_for" in tool.parameters.get("properties", {}):
                    effective_user = validate_acting_for(acting_for)
            elif acting_for is not None:
                raise ToolFailure("forbidden", "Only trusted delegators may supply acting_for")
        except ToolFailure as error:
            return ToolResult(structured_content=error.to_dict(), is_error=True)

        token = request_identity.set(effective_user)
        try:
            return await call_next(context)
        finally:
            request_identity.reset(token)
