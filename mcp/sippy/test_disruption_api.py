"""Unit tests for the Sippy MCP disruption scan toolset using a client-level fake transport."""

from __future__ import annotations

import asyncio
import functools
import json
import urllib.parse

import anyio
import pytest
from fastmcp import Client

from sippy_mcp.client import ACTING_FOR_HEADER, HTTPResponse, SippyAPIConfig, SippyClient, TransportError
from sippy_mcp.disruption import MAX_SERIES_LIMIT, DisruptionScanService
from sippy_mcp.server import build_server
from test_triage_api import API_URL, TOKEN, bound_identity

_SCAN_PATH = "/api/disruption/scan"


def _series(rank: int) -> dict:
    return {
        "rank": rank,
        "release": "4.22",
        "backend_name": f"backend-{rank}",
        "platform": "aws",
        "report_date": "2026-11-20",
        "relevance": 10,
        "job_runs": 120,
        "severity": 3.0 / rank,
        "matched_rules": [{"rule": "prev-ga-3d-p50", "baseline": "prev_ga", "delta_seconds": 3.0 / rank}],
        "deltas": [],
        "ranges": [],
    }


def _scan(as_of: str | None = None, series: int = 2) -> dict:
    return {
        "report_date": as_of or "2026-11-21",
        "replay": as_of is not None,
        "generated_at": "2026-11-22T08:00:00Z",
        "cached": True,
        "status": "qualifying_changes" if series else "no_qualifying_change",
        "baselines": {"prev_ga": {"release": "4.21", "ga_date": "2026-03-01"}, "days_ago_report_date": "2026-11-07"},
        "releases": [{"release": "4.22", "status": "qualifying_changes", "coverage": {"scanned": 9, "assessable": 7, "qualifying": series}}],
        "series": [_series(i + 1) for i in range(series)],
        "config": {"rules": [{"name": "prev-ga-3d-p50"}], "filters": {"min_relevance": 2}},
        "links": {"self": f"{API_URL}{_SCAN_PATH}"},
    }


class FakeScanSippy:
    """Answers the scan endpoint, recording each call; scripted responses take priority."""

    def __init__(self, series: int = 2) -> None:
        self.series = series
        self.calls: list[dict] = []
        self.scripted: list = []

    async def __call__(self, method: str, url: str, headers: dict, body: bytes | None, timeout: float) -> HTTPResponse:
        parts = urllib.parse.urlsplit(url)
        query = dict(urllib.parse.parse_qsl(parts.query))
        self.calls.append({"method": method, "path": parts.path, "query": query, "headers": dict(headers)})
        if self.scripted:
            result = self.scripted.pop(0)
            if isinstance(result, Exception):
                raise result
            return result
        assert parts.path == _SCAN_PATH
        return HTTPResponse(200, json.dumps(_scan(query.get("as_of"), self.series)).encode())


class SyncService:
    def __init__(self, service: DisruptionScanService) -> None:
        self._service = service

    def __getattr__(self, name):
        tool = getattr(self._service, name)
        return lambda *args, **kwargs: anyio.run(functools.partial(tool, *args, **kwargs))


@pytest.fixture
def token_file(tmp_path):
    path = tmp_path / "token"
    path.write_text(TOKEN, encoding="utf-8")
    return str(path)


@pytest.fixture
def fake() -> FakeScanSippy:
    return FakeScanSippy()


@pytest.fixture
def client(fake, token_file) -> SippyClient:
    return SippyClient(SippyAPIConfig(api_url=API_URL, token_file=token_file), transport=fake)


@pytest.fixture
def service(client, bound_identity) -> SyncService:
    return SyncService(DisruptionScanService(client))


def test_get_reads_the_latest_scan(service, fake):
    result = service.get_disruption_scan()
    scan = result["scan"]
    assert scan["status"] == "qualifying_changes"
    assert scan["replay"] is False
    assert scan["cached"] is True, "a cached scan says so, since generated_at is then not the request time"
    assert [s["rank"] for s in scan["series"]] == [1, 2]
    assert scan["total_series"] == 2 and scan["truncated"] is False
    assert scan["rules"] == [{"name": "prev-ga-3d-p50"}]
    assert scan["baselines"]["prev_ga"]["release"] == "4.21"
    assert scan["links"]["self"].endswith(_SCAN_PATH)
    assert fake.calls == [{"method": "GET", "path": _SCAN_PATH, "query": {}, "headers": fake.calls[0]["headers"]}]
    assert fake.calls[0]["headers"][ACTING_FOR_HEADER] == "alice"
    assert TOKEN not in json.dumps(result)


def test_get_passes_release(service, fake):
    service.get_disruption_scan(release=" 4.22 ")
    assert fake.calls[0]["query"] == {"release": "4.22"}


def test_run_replays_a_report_date(service, fake):
    scan = service.run_disruption_scan("2026-11-20", release="4.22")["scan"]
    assert scan["replay"] is True
    assert scan["report_date"] == "2026-11-20"
    assert fake.calls[0]["query"] == {"as_of": "2026-11-20", "release": "4.22"}


def test_limit_truncates_ranked_series(token_file, bound_identity):
    fake = FakeScanSippy(series=5)
    service = SyncService(DisruptionScanService(SippyClient(SippyAPIConfig(api_url=API_URL, token_file=token_file), transport=fake)))
    scan = service.get_disruption_scan(limit=2)["scan"]
    assert [s["rank"] for s in scan["series"]] == [1, 2]
    assert scan["total_series"] == 5
    assert scan["truncated"] is True


def test_quiet_scan_is_distinguishable(token_file, bound_identity):
    fake = FakeScanSippy(series=0)
    service = SyncService(DisruptionScanService(SippyClient(SippyAPIConfig(api_url=API_URL, token_file=token_file), transport=fake)))
    scan = service.run_disruption_scan("2026-11-01")["scan"]
    assert scan["status"] == "no_qualifying_change"
    assert scan["series"] == []


@pytest.mark.parametrize(
    "kwargs, fragment",
    [
        ({"as_of": "2026-11-20T00:00:00Z"}, "YYYY-MM-DD"),
        ({"as_of": "20261120"}, "YYYY-MM-DD"),
        ({"as_of": "2026-02-30"}, "valid calendar date"),
        ({"as_of": 20261120}, "YYYY-MM-DD"),
        ({"as_of": "2026-11-20", "release": " "}, "non-blank"),
        ({"as_of": "2026-11-20", "release": "4.22&as_of=2020-01-01"}, "release name"),
        ({"as_of": "2026-11-20", "limit": 0}, "limit"),
        ({"as_of": "2026-11-20", "limit": MAX_SERIES_LIMIT + 1}, "limit"),
        ({"as_of": "2026-11-20", "limit": True}, "limit"),
    ],
)
def test_run_rejects_invalid_input_locally(service, fake, kwargs, fragment):
    result = service.run_disruption_scan(**kwargs)
    assert result["error"]["code"] == "invalid_input"
    assert fragment in result["error"]["message"]
    assert fake.calls == []


@pytest.mark.parametrize(
    "response, code, fragment",
    [
        (HTTPResponse(400, json.dumps({"code": 400, "message": "as_of 2027-01-01 is in the future"}).encode()), "invalid_input", "future"),
        (HTTPResponse(501, json.dumps({"code": 501, "message": "the disruption scan requires BigQuery configuration"}).encode()), "unsupported", "BigQuery"),
        (HTTPResponse(500, json.dumps({"code": 500, "message": "error running disruption scan"}).encode()), "upstream_error", "error running"),
        (HTTPResponse(200, b"<html>login</html>"), "upstream_error", "not valid JSON"),
        (HTTPResponse(200, b'{"rows": []}'), "upstream_error", "unexpected disruption scan"),
        (TransportError("TimeoutError"), "upstream_unavailable", "No response"),
    ],
)
def test_failures_map_to_error_codes(service, fake, response, code, fragment):
    fake.scripted.append(response)
    result = service.get_disruption_scan()
    assert result["error"]["code"] == code
    assert fragment in result["error"]["message"]
    assert len(fake.calls) == 1, "reads fail without retrying"


def test_tools_flow_through_mcp_with_local_identity(fake, client):
    server = build_server(client, stdio_user="alice")

    async def run():
        async with Client(server) as mcp:
            current = await mcp.call_tool("get_disruption_scan", {})
            replay = await mcp.call_tool("run_disruption_scan", {"as_of": "2026-11-20"})
            return current, replay

    current, replay = asyncio.run(run())
    assert current.structured_content["scan"]["replay"] is False
    assert replay.structured_content["scan"]["report_date"] == "2026-11-20"
    assert [c["headers"][ACTING_FOR_HEADER] for c in fake.calls] == ["alice", "alice"]


def test_tool_schemas_document_rest_mapping(client):
    tools = {t.name: t for t in asyncio.run(build_server(client).list_tools())}
    assert "GET /api/disruption/scan" in tools["get_disruption_scan"].description
    assert "as_of" in tools["run_disruption_scan"].parameters["required"]
    assert "as_of" not in tools["get_disruption_scan"].parameters["properties"]
    for name in ("get_disruption_scan", "run_disruption_scan"):
        params = tools[name].parameters
        assert params["properties"]["release"]["default"] is None
        assert params["properties"]["limit"]["default"] == 50
