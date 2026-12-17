"""Contract tests for the disruption episode MCP tools and capability discovery."""

import asyncio
import json
from urllib.parse import parse_qs, urlsplit

import pytest
from fastmcp import Client

from sippy_mcp.client import HTTPResponse, SippyAPIConfig, SippyClient
from sippy_mcp.episodes import PATH
from sippy_mcp.server import build_server, discover_capabilities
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
        self.calls.append((method, parts.path, params, headers.get("X-Acting-For"), json.loads(body) if body else None))
        return HTTPResponse(self.status, json.dumps(self.response).encode())


@pytest.fixture
def upstream(tmp_path):
    token = tmp_path / "token"
    token.write_text(TOKEN, encoding="utf-8")
    fake = FakeEpisodes()
    return SippyClient(SippyAPIConfig(api_url=API_URL, token_file=str(token)), transport=fake), fake


@pytest.mark.parametrize(
    ("capabilities", "expected"),
    [
        (["local_db", "write_endpoints"], set()),
        (["disruption_scan", "local_db"], READS),
        (["disruption_scan", "local_db", "write_endpoints"], READS | WRITES),
    ],
)
def test_episode_capability_discovery(upstream, capabilities, expected):
    client, fake = upstream
    fake.response = capabilities

    async def list_tools():
        server = build_server(client, capabilities=await discover_capabilities(client))
        return {tool.name: tool for tool in await server.list_tools()}

    tools = asyncio.run(list_tools())
    assert set(tools) & (READS | WRITES) == expected
    for name in expected & WRITES:
        assert "acting_for" in tools[name].parameters["required"]
    assert fake.calls == [("GET", "/api/capabilities", {}, None, None)]


def test_episode_tool_requests(upstream):
    client, fake = upstream
    server = build_server(client, capabilities=frozenset({"disruption_scan", "local_db", "write_endpoints"}))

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
            }, None, None)

            fake.response = {"id": 5, "snapshots": [], "investigations": []}
            assert (await mcp.call_tool("get_disruption_episode", {"episode_id": 5})).structured_content == fake.response
            assert fake.calls[-1] == ("GET", f"{PATH}/5", {}, None, None)

            evidence = {"verdict": "noise", "summary": "Reviewed", "request_id": "chai-5", "payload": {"findings": [1]}}
            fake.response = {"id": 7, **evidence}
            result = await mcp.call_tool("record_disruption_investigation", {"episode_id": 5, "acting_for": "jane", **evidence})
            assert result.structured_content == fake.response
            assert fake.calls[-1] == ("POST", f"{PATH}/5/investigations", {}, "jane", evidence)

            changes = {"state": "fix_pending", "recheck_after": "2026-12-20", "jira_link": "TRT-3169"}
            fake.response = {"id": 5, "links": {"self": f"{PATH}/5"}}
            assert (await mcp.call_tool("update_disruption_episode", {"episode_id": 5, "acting_for": "jane", **changes})).structured_content == fake.response
            assert fake.calls[-1] == ("PATCH", f"{PATH}/5", {}, "jane", changes)

            fake.status, fake.response = 404, {"message": "not found"}
            result = await mcp.call_tool("get_disruption_episode", {"episode_id": 9})
            assert result.structured_content["error"]["code"] == "not_found"

            result = await mcp.call_tool("update_disruption_episode", {"episode_id": 5, "acting_for": " ", **changes})
            assert result.structured_content["error"]["code"] == "invalid_input"
            assert len(fake.calls) == 5

    asyncio.run(exercise())


def test_force_scan_requires_capability_and_acting_for(upstream):
    client, fake = upstream
    fake.response = {"report_date": "2026-12-16", "processed_report_dates": ["2026-12-16"]}

    async def exercise():
        public_tools = {tool.name: tool for tool in await build_server(client).list_tools()}
        assert "update_episodes" not in public_tools["run_disruption_scan"].parameters["properties"]
        assert "acting_for" not in public_tools["run_disruption_scan"].parameters["properties"]
        async with Client(build_server(client, capabilities=frozenset({"disruption_scan", "local_db", "write_endpoints"}))) as mcp:
            arguments = {"as_of": "2026-12-16", "update_episodes": True}
            result = await mcp.call_tool("run_disruption_scan", arguments)
            assert result.structured_content["error"]["code"] == "invalid_input"
            result = await mcp.call_tool("run_disruption_scan", {**arguments, "acting_for": "jane"})
            assert result.structured_content == fake.response
        assert fake.calls == [("POST", "/api/disruption/scan", {"as_of": "2026-12-16"}, "jane", None)]

    asyncio.run(exercise())
