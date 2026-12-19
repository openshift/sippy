"""Contract tests for the disruption episode MCP tools."""

import asyncio
import json
from urllib.parse import parse_qs, urlsplit

import pytest
from fastmcp import Client

from sippy_mcp.client import ACTING_FOR_HEADER, HTTPResponse, SippyAPIConfig, SippyClient
from sippy_mcp.episodes import PATH
from sippy_mcp.server import build_server
from test_triage_api import API_URL, TOKEN

READS = {"list_disruption_episodes", "get_disruption_episode"}
WRITES = {"record_disruption_investigation", "update_disruption_episode"}


class FakeEpisodes:
    """Record the REST contract without running the production API."""

    def __init__(self):
        self.calls = []
        self.status = 200
        self.response = {}

    async def __call__(self, method, url, headers, body, timeout):
        parts = urlsplit(url)
        params = {name: values[0] for name, values in parse_qs(parts.query).items()}
        self.calls.append((method, parts.path, params, headers.get(ACTING_FOR_HEADER), json.loads(body) if body else None))
        return HTTPResponse(self.status, json.dumps(self.response).encode())


@pytest.fixture
def upstream(tmp_path):
    token = tmp_path / "token"
    token.write_text(TOKEN, encoding="utf-8")
    fake = FakeEpisodes()
    return SippyClient(SippyAPIConfig(api_url=API_URL, token_file=str(token)), transport=fake), fake


def test_episode_tools_register_without_discovery(upstream):
    client, fake = upstream

    async def list_tools():
        server = build_server(client)
        return {tool.name: tool for tool in await server.list_tools()}

    tools = asyncio.run(list_tools())
    assert (READS | WRITES) <= set(tools)
    for name in WRITES:
        assert "acting_for" in tools[name].parameters["properties"]
        assert "acting_for" not in tools[name].parameters["required"]
    assert not fake.calls
    assert set(tools["run_disruption_scan"].parameters["properties"]) == {"as_of", "release", "limit"}


@pytest.mark.parametrize("principal, delegated_user", [("alice", None), ("chai", "jane")], ids=["direct", "delegated"])
def test_episode_tool_requests(upstream, principal, delegated_user):
    client, fake = upstream
    server = build_server(client, stdio_user=principal, trusted_delegators=frozenset({"chai"}))
    delegation = {"acting_for": delegated_user} if delegated_user else {}
    effective_user = delegated_user or principal

    async def exercise():
        async with Client(server) as mcp:
            fake.response = {"episodes": [{"id": 5}], "links": {"self": PATH}}
            result = await mcp.call_tool("list_disruption_episodes", {
                "release": "4.22", "state": "open", "verdict": "noise", "backend": "console/ingress",
                "needs_investigation": True, "limit": 2, "offset": 3,
            })
            assert result.structured_content == fake.response
            assert fake.calls[-1] == ("GET", PATH, {
                "release": "4.22", "state": "open", "verdict": "noise", "backend": "console/ingress",
                "needs_investigation": "true", "limit": "2", "offset": "3",
            }, principal, None)

            fake.response = {"id": 5, "snapshots": [], "investigations": []}
            assert (await mcp.call_tool("get_disruption_episode", {"episode_id": 5})).structured_content == fake.response
            assert fake.calls[-1] == ("GET", f"{PATH}/5", {}, principal, None)

            evidence = {"verdict": "noise", "summary": "Reviewed", "request_id": "chai-5", "payload": {"findings": [1]}}
            fake.response = {"id": 7, **evidence}
            result = await mcp.call_tool("record_disruption_investigation", {"episode_id": 5, **delegation, **evidence})
            assert result.structured_content == fake.response
            assert fake.calls[-1] == ("POST", f"{PATH}/5/investigations", {}, effective_user, evidence)

            changes = {"state": "fix_pending", "recheck_after": "2026-12-20", "jira_link": "TRT-3169"}
            fake.response = {"id": 5, **changes, "links": {"self": f"{PATH}/5"}}
            result = await mcp.call_tool("update_disruption_episode", {"episode_id": 5, **delegation, **changes})
            assert result.structured_content == fake.response
            assert fake.calls[-1] == ("PATCH", f"{PATH}/5", {}, effective_user, changes)

            fake.status, fake.response = 404, {"message": "not found"}
            result = await mcp.call_tool("get_disruption_episode", {"episode_id": 9})
            assert result.structured_content["error"]["code"] == "not_found"

            fake.status, fake.response = 501, {"message": "capability unavailable"}
            result = await mcp.call_tool("get_disruption_episode", {"episode_id": 5})
            assert result.structured_content["error"]["code"] == "unsupported"

            assert len(fake.calls) == 6

    asyncio.run(exercise())


@pytest.mark.parametrize("principal, acting_for, code", [
    ("alice", "jane", "forbidden"),
    ("chai", " ", "invalid_input"),
])
def test_episode_update_rejects_unauthorized_or_invalid_delegation(upstream, principal, acting_for, code):
    client, fake = upstream
    server = build_server(client, stdio_user=principal, trusted_delegators=frozenset({"chai"}))

    async def exercise():
        async with Client(server) as mcp:
            return await mcp.call_tool("update_disruption_episode", {
                "episode_id": 5, "acting_for": acting_for, "state": "open",
            }, raise_on_error=False)

    result = asyncio.run(exercise())
    assert result.is_error
    assert result.structured_content["error"]["code"] == code
    assert not fake.calls


@pytest.mark.parametrize("value, message", [
    ("next week", "recheck_after must be a date in YYYY-MM-DD format"),
    ("2026-02-30", "recheck_after must be a valid calendar date"),
])
def test_update_names_invalid_recheck_date(upstream, value, message):
    client, fake = upstream

    async def exercise():
        async with Client(build_server(client, stdio_user="alice")) as mcp:
            result = await mcp.call_tool("update_disruption_episode", {
                "episode_id": 5, "state": "fix_pending", "recheck_after": value,
            })
            assert result.structured_content["error"]["message"] == message

    asyncio.run(exercise())
    assert not fake.calls
