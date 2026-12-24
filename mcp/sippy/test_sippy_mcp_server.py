"""Tests for the Sippy MCP server entry point: tool registration, separation from the development
server (sippy-dev), runtime configuration, and the real HTTP transport."""

from __future__ import annotations

import ast
import asyncio
import functools
import http.server
import json
import socket
import threading
import time
from pathlib import Path

import anyio
import httpx2
import pytest
from fastmcp import Client
from starlette.testclient import TestClient

from sippy_mcp import client as sippy_client
from sippy_mcp import server as sippy_mcp_server
from sippy_mcp.client import (
    ACTING_FOR_HEADER,
    API_URL_ENV,
    TOKEN_FILE_ENV,
    ConfigurationError,
    SippyAPIConfig,
    SippyClient,
    TransportError,
    httpx_transport,
)
from sippy_mcp.server import (
    DEFAULT_HTTP_HOST,
    DEFAULT_HTTP_PORT,
    build_server,
    http_transport_options,
    load_client,
    runtime_settings_from_env,
)
from test_triage_api import API_URL, TOKEN, FakeSippy

PACKAGE_DIR = Path(__file__).resolve().parent / "sippy_mcp"
_CHAI = "system:serviceaccount:chai:chai"
_ALICE = "alice@example.com"
_BOB = "bob@example.com"
_HTTP_URL = "http://127.0.0.1:8090"
_TRIAGE_TOOLS = {"list_triages", "get_triage", "create_triage", "update_triage", "delete_triage"}
_DISRUPTION_TOOLS = {"get_disruption_scan", "run_disruption_scan"}
_EPISODE_TOOLS = {"list_disruption_episodes", "get_disruption_episode", "record_disruption_investigation", "update_disruption_episode"}
_ALL_TOOLS = _TRIAGE_TOOLS | _DISRUPTION_TOOLS | _EPISODE_TOOLS
_MUTATION_TOOLS = {"create_triage", "update_triage", "delete_triage", "record_disruption_investigation", "update_disruption_episode"}
_READ_TOOLS = _ALL_TOOLS - _MUTATION_TOOLS
# Tools registered by the development-workflow server (mcp/server.py); none may appear here.
_DEV_TOOLS = {
    "regression_cache",
    "restore_prodlike_db",
    "sippy_serve",
    "sippy_ng_start",
    "sippy_stop",
    "run_tests",
    "run_lint",
    "run_e2e",
    "get_make_result",
    "cancel_make_run",
    "check_services",
}


@pytest.fixture
def token_file(tmp_path):
    path = tmp_path / "token"
    path.write_text(TOKEN, encoding="utf-8")
    return str(path)


@pytest.fixture
def fake() -> FakeSippy:
    return FakeSippy()


@pytest.fixture
def server(fake, token_file):
    return build_server(SippyClient(SippyAPIConfig(api_url=API_URL, token_file=token_file), transport=fake), stdio_user=_ALICE)


def _tools(server) -> dict:
    return {t.name: t for t in asyncio.run(server.list_tools())}


def test_registers_every_toolset_tool(server):
    assert set(_tools(server)) == _ALL_TOOLS


def test_build_server_registers_every_toolset(token_file):
    def register_example(server, client):
        @server.tool()
        def example_tool() -> dict:
            """Example."""
            return {}

    example = sippy_mcp_server.Toolset(name="example", instructions="Example toolset.", register=register_example)
    client = SippyClient(SippyAPIConfig(api_url=API_URL, token_file=token_file))
    server = build_server(client, (*sippy_mcp_server.TOOLSETS, example))
    assert set(_tools(server)) == _ALL_TOOLS | {"example_tool"}
    assert "Example toolset." in server.instructions
    assert "Triage:" in server.instructions
    assert "Disruption:" in server.instructions


def test_no_development_tools(server):
    assert not set(_tools(server)) & _DEV_TOOLS


def test_every_mutation_tool_accepts_optional_acting_for(server):
    tools = _tools(server)
    for name in _MUTATION_TOOLS:
        assert "acting_for" in tools[name].parameters["properties"], name
        assert "acting_for" not in tools[name].parameters.get("required", []), name
        assert "acting_for" in tools[name].description, name


def test_read_tools_take_no_acting_for(server):
    tools = _tools(server)
    for name in _READ_TOOLS:
        assert "acting_for" not in tools[name].parameters["properties"], name


def test_mutation_tools_document_rest_mapping(server):
    tools = _tools(server)
    assert "POST /api/component_readiness/triages" in tools["create_triage"].description
    assert "PUT /api/component_readiness/triages/{id}" in tools["update_triage"].description
    assert "DELETE /api/component_readiness/triages/{id}" in tools["delete_triage"].description


def test_update_schema_distinguishes_omitted_fields(server):
    params = _tools(server)["update_triage"].parameters
    assert set(params["required"]) == {"triage_id"}
    for field in ("url", "description", "type", "resolved", "add_regression_ids", "remove_regression_ids"):
        assert params["properties"][field]["default"] is None, field
    assert params["properties"]["clear_resolved"]["default"] is False
    assert params["additionalProperties"] is False


def _imported_modules(path: Path) -> set[str]:
    tree = ast.parse(path.read_text(encoding="utf-8"))
    names = set()
    for node in ast.walk(tree):
        if isinstance(node, ast.Import):
            names.update(alias.name.split(".")[0] for alias in node.names)
        elif isinstance(node, ast.ImportFrom) and node.module:
            names.add(node.module.split(".")[0])
    return names


@pytest.mark.parametrize("module", sorted(p.name for p in PACKAGE_DIR.glob("*.py")))
def test_server_modules_do_not_import_development_code(module):
    imported = _imported_modules(PACKAGE_DIR / module)
    assert not imported & {"server", "testenv", "serviceurl", "dotenv", "subprocess"}


def test_package_holds_every_runtime_module():
    # The image copies only the package directory, so a runtime module outside it would fail at start.
    runtime = {p.name for p in Path(__file__).resolve().parent.glob("*.py") if not p.name.startswith("test_")}
    assert runtime == set(), f"move {sorted(runtime)} into sippy_mcp/"


def test_stdio_mutations_use_the_local_identity(server, fake):
    async def run():
        async with Client(server) as client:
            created = await client.call_tool(
                "create_triage",
                {"url": "https://redhat.atlassian.net/browse/OCPBUGS-9", "type": "test"},
            )
            tid = created.structured_content["triage"]["id"]
            updated = await client.call_tool("update_triage", {"triage_id": tid, "description": "d"})
            deleted = await client.call_tool("delete_triage", {"triage_id": tid})
            return created, updated, deleted

    created, updated, deleted = asyncio.run(run())
    assert created.structured_content["triage"]["url"] == "https://redhat.atlassian.net/browse/OCPBUGS-9"
    assert updated.structured_content["triage"]["description"] == "d"
    assert deleted.structured_content["deleted"] is True
    assert {c["headers"][ACTING_FOR_HEADER] for c in fake.calls} == {_ALICE}


def test_stdio_reads_use_the_local_identity(server, fake):
    fake.add_triage(id=5)

    async def run():
        async with Client(server) as client:
            listed = await client.call_tool("list_triages", {})
            fetched = await client.call_tool("get_triage", {"triage_id": 5})
            return listed, fetched

    listed, fetched = asyncio.run(run())
    assert [t["id"] for t in listed.structured_content["triages"]] == [5]
    assert fetched.structured_content["triage"]["id"] == 5
    assert [c["headers"][ACTING_FOR_HEADER] for c in fake.calls] == [_ALICE, _ALICE]


@pytest.mark.parametrize("triage_id", [True, "5", 5.0])
def test_strict_input_validation_rejects_coerced_ids(server, fake, triage_id):
    fake.add_triage(id=1)
    fake.add_triage(id=5)

    async def run():
        async with Client(server) as client:
            return await client.call_tool("delete_triage", {"triage_id": triage_id}, raise_on_error=False)

    assert asyncio.run(run()).is_error
    assert fake.calls == [], "a coerced id must not reach Sippy"
    assert set(fake.triages) == {1, 5}


def test_strict_input_validation_accepts_json_integers(server, fake):
    fake.add_triage(id=1)

    async def run():
        async with Client(server) as client:
            return await client.call_tool("delete_triage", {"triage_id": 1}, raise_on_error=False)

    result = asyncio.run(run())
    assert not result.is_error
    assert result.structured_content["deleted"] is True


def test_stdio_rejects_override_from_ordinary_caller(server, fake):
    async def run():
        async with Client(server) as client:
            return await client.call_tool("delete_triage", {"triage_id": 1, "acting_for": _BOB}, raise_on_error=False)

    assert asyncio.run(run()).is_error
    assert fake.calls == []


def _http_app(allowed_hosts: str = "", *, client: SippyClient | None = None, delegators: str = ""):
    client = client or SippyClient(SippyAPIConfig(api_url=API_URL, token_file="/nonexistent"))
    settings = runtime_settings_from_env({
        "SIPPY_MCP_TRANSPORT": "streamable-http",
        "SIPPY_MCP_ALLOWED_HOSTS": allowed_hosts,
        "SIPPY_MCP_TRUSTED_DELEGATORS": delegators,
    })
    server = build_server(client, trusted_delegators=settings.trusted_delegators, stdio_user=settings.stdio_user)
    return server.http_app(transport="streamable-http", **http_transport_options(settings))


def test_healthz():
    with TestClient(_http_app(), base_url=_HTTP_URL) as client:
        response = client.get("/healthz")
    assert response.status_code == 200
    assert response.json() == {"status": "ok"}


@pytest.mark.parametrize(
    "allowed_hosts, host, want_status",
    [
        ("", "127.0.0.1:8090", 200),
        ("", "localhost:8090", 200),
        ("", "sippy-mcp.example.com", 421),
        ("sippy-mcp.example.com", "sippy-mcp.example.com", 200),
        ("sippy-mcp.example.com", "evil.example.com", 421),
    ],
)
def test_http_listener_enforces_allowed_hosts(allowed_hosts, host, want_status):
    # The test client reports base_url's host as the bound server address, which the guard always
    # allows, so bind to loopback and send the Host header under test explicitly.
    with TestClient(_http_app(allowed_hosts), base_url=_HTTP_URL) as client:
        response = client.get("/healthz", headers={"Host": host})
    assert response.status_code == want_status, response.text


@pytest.fixture
def mcp_http(fake, token_file):
    upstream = SippyClient(SippyAPIConfig(api_url=API_URL, token_file=token_file), transport=fake)
    with TestClient(_http_app(client=upstream, delegators=_CHAI), base_url=_HTTP_URL) as client:
        yield client


def _post_mcp(client, method, params, headers):
    return client.post(
        "/mcp",
        headers=[("accept", "application/json, text/event-stream"), *headers],
        json={"jsonrpc": "2.0", "id": 1, "method": method, "params": params},
    )


def _post_http_tool(client, principal, name, arguments):
    return _post_mcp(
        client,
        "tools/call",
        {"name": name, "arguments": arguments},
        [
            ("X-Forwarded-User", principal),
            ("Authorization", "Bearer caller-token"),
            ("X-Forwarded-Access-Token", "caller-token"),
            (ACTING_FOR_HEADER, "client-supplied-header"),
        ],
    )


def _http_tool_result(response):
    assert response.status_code == 200, response.text
    if response.headers["content-type"].startswith("text/event-stream"):
        message = next(line.removeprefix("data: ") for line in response.text.splitlines() if line.startswith("data: "))
        return json.loads(message)["result"]
    return response.json()["result"]


def _call_http_tool(client, principal, name, arguments):
    return _http_tool_result(_post_http_tool(client, principal, name, arguments))


@pytest.mark.parametrize("identities", [[], [""], ["alice, bob"], [_ALICE, _CHAI], ["a" * 257]])
def test_http_requires_unambiguous_proxy_identity(mcp_http, fake, identities):
    response = _post_mcp(
        mcp_http,
        "tools/call",
        {"name": "delete_triage", "arguments": {"triage_id": 1, "acting_for": _BOB}},
        [("Authorization", "Bearer caller-token"), (ACTING_FOR_HEADER, _BOB), *(("X-Forwarded-User", user) for user in identities)],
    )
    assert response.status_code == 401
    assert fake.calls == []


@pytest.mark.parametrize("direct_arguments", [{}, {"acting_for": None}], ids=["omitted", "explicit-null"])
def test_http_attributes_each_request_and_uses_only_the_service_token(mcp_http, fake, direct_arguments):
    created = _call_http_tool(mcp_http, _ALICE, "create_triage", {
        "url": "https://redhat.atlassian.net/browse/OCPBUGS-9", "type": "test", **direct_arguments,
    })
    triage_id = created["structuredContent"]["triage"]["id"]
    updated = _call_http_tool(mcp_http, _CHAI, "update_triage", {
        "triage_id": triage_id, "description": "d", "acting_for": f"  {_BOB}  ",
    })
    assert updated["structuredContent"]["triage"]["description"] == "d"
    fetched = _call_http_tool(mcp_http, _CHAI, "get_triage", {"triage_id": triage_id})
    assert fetched["structuredContent"]["triage"]["id"] == triage_id
    deleted = _call_http_tool(mcp_http, _BOB, "delete_triage", {"triage_id": triage_id})
    assert deleted["structuredContent"]["deleted"] is True
    assert [(call["method"], call["headers"][ACTING_FOR_HEADER]) for call in fake.calls] == [
        ("POST", _ALICE), ("GET", _BOB), ("PUT", _BOB), ("GET", _CHAI), ("DELETE", _BOB),
    ]
    assert fake.audit == [("create", triage_id, _ALICE), ("update", triage_id, _BOB), ("delete", triage_id, _BOB)]
    for call in fake.calls:
        assert call["headers"]["Authorization"] == f"Bearer {TOKEN}"
        assert "caller-token" not in json.dumps(call)
        assert "X-Forwarded-User" not in call["headers"]


def test_overlapping_http_updates_keep_caller_identities_isolated(fake, token_file):
    async def run():
        alice_read_started = anyio.Event()
        chai_read_started = anyio.Event()
        alice_finished = anyio.Event()

        async def overlapping_transport(method, url, headers, body, timeout):
            response = await fake(method, url, headers, body, timeout)
            if method == "GET" and url.endswith(f"/{alice_id}"):
                alice_read_started.set()
                await chai_read_started.wait()
            elif method == "GET" and url.endswith(f"/{chai_id}"):
                chai_read_started.set()
                await alice_finished.wait()
            return response

        upstream = SippyClient(SippyAPIConfig(api_url=API_URL, token_file=token_file), transport=overlapping_transport)
        app = _http_app(client=upstream, delegators=_CHAI)
        async with app.router.lifespan_context(app), httpx2.AsyncClient(
            transport=httpx2.ASGITransport(app=app), base_url=_HTTP_URL,
        ) as client:
            async def call_tool(principal, name, arguments):
                return _http_tool_result(await _post_http_tool(client, principal, name, arguments))

            for bug_id in (9, 10):
                await call_tool(_ALICE, "create_triage", {
                    "url": f"https://redhat.atlassian.net/browse/OCPBUGS-{bug_id}", "type": "test",
                })
            alice_id, chai_id = fake.triages
            fake.calls.clear()

            async def update_as_alice():
                result = await call_tool(_ALICE, "update_triage", {"triage_id": alice_id, "description": "Alice update"})
                assert result["structuredContent"]["triage"]["description"] == "Alice update"
                alice_finished.set()

            with anyio.fail_after(10):
                async with anyio.create_task_group() as tasks:
                    tasks.start_soon(update_as_alice)
                    await alice_read_started.wait()
                    result = await call_tool(_CHAI, "update_triage", {
                        "triage_id": chai_id, "description": "Delegated update", "acting_for": _BOB,
                    })
                    assert result["structuredContent"]["triage"]["description"] == "Delegated update"

    anyio.run(run)
    assert [(call["method"], call["headers"][ACTING_FOR_HEADER]) for call in fake.calls] == [
        ("GET", _ALICE), ("GET", _BOB), ("PUT", _ALICE), ("PUT", _BOB),
    ]


@pytest.mark.parametrize(
    "principal, acting_for, code",
    [(_ALICE, _BOB, "forbidden"), (_CHAI.upper(), _BOB, "forbidden"),
     (_CHAI, "", "invalid_input"), (_CHAI, "   ", "invalid_input"),
     (_CHAI, "a" * 257, "invalid_input"), (_CHAI, "bob\nx: y", "invalid_input"),
     (_CHAI, "bob\x00", "invalid_input"), (_CHAI, "\u674e", "invalid_input"),
     (_CHAI, "jos\u00e9@example.com", "invalid_input")],
)
def test_http_rejects_unauthorized_or_invalid_delegation(mcp_http, fake, principal, acting_for, code):
    result = _call_http_tool(mcp_http, principal, "delete_triage", {"triage_id": 1, "acting_for": acting_for})
    assert result["isError"]
    assert result["structuredContent"]["error"]["code"] == code
    assert fake.calls == []


@pytest.mark.parametrize("arguments", [{}, {"acting_for": None}], ids=["omitted", "explicit-null"])
def test_http_requires_acting_for_from_trusted_delegators_on_mutations(mcp_http, fake, arguments):
    result = _call_http_tool(mcp_http, _CHAI, "delete_triage", {"triage_id": 1, **arguments})
    assert result["isError"]
    assert result["structuredContent"]["error"] == {
        "code": "invalid_input", "message": "acting_for is required and must identify the requesting user",
    }
    assert fake.calls == []


def test_http_rejects_even_trusted_delegation_on_read_tools(mcp_http, fake):
    result = _call_http_tool(mcp_http, _CHAI, "list_triages", {"acting_for": _BOB})
    assert result["isError"]
    assert fake.calls == []


# --- runtime configuration --------------------------------------------------------------------


def test_runtime_defaults_bind_loopback():
    settings = runtime_settings_from_env({"SIPPY_MCP_STDIO_USER": _ALICE})
    assert settings.transport == "stdio"
    assert settings.host == DEFAULT_HTTP_HOST == "127.0.0.1"
    assert settings.port == DEFAULT_HTTP_PORT
    assert settings.allowed_hosts is None
    assert settings.stdio_user == _ALICE
    assert not settings.trusted_delegators


def test_runtime_settings_parse():
    settings = runtime_settings_from_env(
        {
            "SIPPY_MCP_TRANSPORT": "streamable-http",
            "SIPPY_MCP_HTTP_HOST": "0.0.0.0",
            "SIPPY_MCP_HTTP_PORT": "9000",
            "SIPPY_MCP_ALLOWED_HOSTS": "sippy-mcp.example.com, other.example.com:443",
            "SIPPY_MCP_TRUSTED_DELEGATORS": f"  {_CHAI}, robot, {_CHAI}  ",
            "SIPPY_MCP_STDIO_USER": _ALICE,
        }
    )
    assert (settings.transport, settings.host, settings.port) == ("streamable-http", "0.0.0.0", 9000)
    assert settings.allowed_hosts == ["sippy-mcp.example.com", "other.example.com:443"]
    assert settings.trusted_delegators == {_CHAI, "robot"}
    assert settings.stdio_user is None


@pytest.mark.parametrize(
    "env, message",
    [
        ({"SIPPY_MCP_TRANSPORT": "sse"}, "TRANSPORT"),
        ({"SIPPY_MCP_HTTP_PORT": "http"}, "integer"),
        ({"SIPPY_MCP_HTTP_PORT": "70000"}, "between"),
        ({}, "STDIO_USER"),
        ({"SIPPY_MCP_STDIO_USER": "alice,bob"}, "STDIO_USER"),
        ({"SIPPY_MCP_TRUSTED_DELEGATORS": "ch\u00e2i"}, "TRUSTED_DELEGATORS"),
    ],
)
def test_runtime_settings_fail_closed(env, message):
    with pytest.raises(ConfigurationError, match=message):
        runtime_settings_from_env(env)


def test_load_client_requires_readable_token(tmp_path):
    with pytest.raises(ConfigurationError, match="could not be read"):
        load_client({API_URL_ENV: API_URL, TOKEN_FILE_ENV: str(tmp_path / "missing")})


def test_main_exits_nonzero_without_configuration(monkeypatch, capsys):
    for name in (API_URL_ENV, TOKEN_FILE_ENV):
        monkeypatch.delenv(name, raising=False)
    assert sippy_mcp_server.main() == 2
    assert API_URL_ENV in capsys.readouterr().err


# --- real HTTP transport ----------------------------------------------------------------------


class _Recorder(http.server.BaseHTTPRequestHandler):
    seen: list[dict] = []

    def log_message(self, *args):
        pass

    def do_POST(self):
        _Recorder.seen.append({"method": "POST", "path": self.path})
        self.rfile.read(int(self.headers.get("Content-Length", 0)))
        if self.path == "/trickle-trailer":
            # A complete chunked body whose trailer then arrives one byte at a time. http.client reads
            # the whole trailer inside a single read1 call, so only a total deadline can stop it.
            self.send_response(201)
            self.send_header("Transfer-Encoding", "chunked")
            self.end_headers()
            try:
                self.wfile.write(b"2\r\n{}\r\n0\r\n")
                self.wfile.flush()
                for byte in b"X-Trailer: " + b"x" * 20 + b"\r\n\r\n":
                    self.wfile.write(bytes([byte]))
                    self.wfile.flush()
                    time.sleep(0.1)
            except OSError:
                pass  # the client gave up, which is what the test expects
            self.close_connection = True

    def do_GET(self):
        _Recorder.seen.append({"path": self.path, "authorization": self.headers.get("Authorization")})
        if self.path in ("/truncated", "/truncated-error"):
            # Promise more body than is sent, then close: the client sees an incomplete response.
            self.send_response(200 if self.path == "/truncated" else 500)
            self.send_header("Content-Length", "100")
            self.end_headers()
            self.wfile.write(b'{"id": 1')
            self.wfile.flush()
            self.close_connection = True
            return
        if self.path == "/trickle":
            # Each byte arrives well within the per-read timeout, but the body as a whole does not.
            self.send_response(200)
            self.send_header("Content-Length", "20")
            self.end_headers()
            try:
                for _ in range(20):
                    self.wfile.write(b"x")
                    self.wfile.flush()
                    time.sleep(0.1)
            except OSError:
                pass  # the client gave up, which is what the test expects
            self.close_connection = True
            return
        if self.path == "/redirect":
            self.send_response(302)
            self.send_header("Location", "/login")
            self.end_headers()
            return
        status = 404 if self.path == "/missing" else 200
        body = json.dumps({"code": status, "message": "triage 1 not found"} if status == 404 else {"ok": True}).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)


@pytest.fixture
def local_http():
    _Recorder.seen = []
    httpd = http.server.HTTPServer(("127.0.0.1", 0), _Recorder)
    thread = threading.Thread(target=httpd.serve_forever, daemon=True)
    thread.start()
    yield f"http://127.0.0.1:{httpd.server_address[1]}"
    httpd.shutdown()
    httpd.server_close()


def _transport(method: str, url: str, headers: dict, body: bytes | None, timeout: float):
    return anyio.run(functools.partial(httpx_transport, method, url, headers, body, timeout))


def test_transport_returns_error_responses(local_http):
    response = _transport("GET", f"{local_http}/missing", {}, None, 5)
    assert response.status == 404
    assert json.loads(response.body)["message"] == "triage 1 not found"


def test_transport_does_not_follow_redirects(local_http):
    response = _transport("GET", f"{local_http}/redirect", {"Authorization": "Bearer secret"}, None, 5)
    assert response.status == 302
    assert [s["path"] for s in _Recorder.seen] == ["/redirect"], "the bearer token must not be resent to a redirect target"


def test_transport_connection_failure():
    with pytest.raises(TransportError):
        _transport("GET", "http://127.0.0.1:9/unreachable", {}, None, 2)


@pytest.mark.parametrize("path", ["/truncated", "/truncated-error"])
def test_transport_incomplete_response_is_transport_error(local_http, path):
    with pytest.raises(TransportError, match="RemoteProtocolError"):
        _transport("GET", f"{local_http}{path}", {}, None, 5)


def test_transport_rejects_oversized_body(local_http, monkeypatch):
    monkeypatch.setattr(sippy_client, "MAX_RESPONSE_BYTES", 4)
    with pytest.raises(TransportError, match="exceeded 4 bytes"):
        _transport("GET", f"{local_http}/ok", {}, None, 5)


def test_transport_enforces_total_deadline_on_trickled_body(local_http):
    started = time.monotonic()
    with pytest.raises(TransportError, match="TimeoutError"):
        _transport("GET", f"{local_http}/trickle", {}, None, 0.5)
    assert time.monotonic() - started < 1.5


def test_transport_enforces_total_deadline_on_trickled_chunked_trailer(local_http):
    started = time.monotonic()
    with pytest.raises(TransportError, match="TimeoutError"):
        _transport("POST", f"{local_http}/trickle-trailer", {"Content-Type": "application/json"}, b"{}", 0.5)
    assert time.monotonic() - started < 1.5
    assert [s["path"] for s in _Recorder.seen] == ["/trickle-trailer"], "a timed-out mutation must not be replayed"


@pytest.fixture
def trickling_peer():
    """Starts a TCP peer that, after reading the client's first message, sends bytes one at a time.

    Each byte arrives well within any per-read timeout, so only a total deadline can stop the client.
    Yields a function that takes the bytes to trickle and returns the peer's port.
    """
    servers: list[socket.socket] = []

    def serve(payload: bytes) -> int:
        server = socket.create_server(("127.0.0.1", 0))
        servers.append(server)

        def run() -> None:
            try:
                conn, _ = server.accept()
            except OSError:
                return  # the fixture closed the listener
            with conn:
                try:
                    conn.recv(65536)
                    for byte in payload:
                        conn.sendall(bytes([byte]))
                        time.sleep(0.1)
                except OSError:
                    pass  # the client gave up, which is what the test expects

        threading.Thread(target=run, daemon=True).start()
        return server.getsockname()[1]

    yield serve
    for server in servers:
        server.close()


@pytest.fixture
def no_proxy_env(monkeypatch):
    for name in ("HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "all_proxy", "no_proxy"):
        monkeypatch.delenv(name, raising=False)
    return monkeypatch


def test_transport_enforces_total_deadline_on_trickled_proxy_connect(trickling_peer, no_proxy_env):
    port = trickling_peer(b"HTTP/1.1 200 Connection established\r\nX-Padding: " + b"x" * 20 + b"\r\n\r\n")
    no_proxy_env.setenv("HTTPS_PROXY", f"http://127.0.0.1:{port}")
    started = time.monotonic()
    with pytest.raises(TransportError, match="TimeoutError"):
        _transport("GET", "https://sippy.example.invalid/api", {}, None, 0.5)
    assert time.monotonic() - started < 1.5


def test_transport_enforces_total_deadline_on_trickled_tls_handshake(trickling_peer):
    # The peer sends a handshake record and ServerHello header announcing a long message, which then
    # never completes in time.
    port = trickling_peer(b"\x16\x03\x03\x40\x00" + b"\x02\x00\x3f\xfc" + b"\x03\x03" + b"\x00" * 30)
    started = time.monotonic()
    with pytest.raises(TransportError, match="TimeoutError"):
        _transport("GET", f"https://127.0.0.1:{port}/api", {}, None, 0.5)
    assert time.monotonic() - started < 1.5


def test_loopback_requests_bypass_inherited_proxy(local_http, no_proxy_env):
    # An inherited proxy pointing at a closed port: using it for the loopback API would fail.
    no_proxy_env.setenv("HTTP_PROXY", "http://127.0.0.1:9")
    response = _transport("GET", f"{local_http}/ok", {"Authorization": "Bearer secret"}, None, 5)
    assert response.status == 200
    assert [s["path"] for s in _Recorder.seen] == ["/ok"]


def test_remote_requests_use_inherited_proxy(local_http, no_proxy_env):
    # The recorder answers CONNECT with 501, so a ProxyError (not a DNS ConnectError) shows the proxy was used.
    no_proxy_env.setenv("HTTPS_PROXY", local_http)
    with pytest.raises(TransportError, match="ProxyError"):
        _transport("GET", "https://sippy.example.invalid/api", {}, None, 2)
