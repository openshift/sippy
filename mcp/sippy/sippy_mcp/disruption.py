"""Disruption scan toolset for the Sippy MCP server.

Access to Sippy's disruption percentile scan, which flags the series the DisruptionRegression*
alerts would flag plus 7-day and 14-days-ago triggers. Read-only by default.
"""

from __future__ import annotations

import re
from datetime import date
from typing import Any

from fastmcp import FastMCP

from sippy_mcp.client import SippyClient, ToolFailure, decode_json, invalid, tool_result, validate_acting_for

SCAN_PATH = "/api/disruption/scan"
DEFAULT_SERIES_LIMIT = 50
MAX_SERIES_LIMIT = 500
MAX_RELEASE_CHARS = 64
_SUBJECT = "disruption scan"
_DATE = re.compile(r"\d{4}-\d{2}-\d{2}")
_RELEASE = re.compile(r"[A-Za-z0-9._-]+")

INSTRUCTIONS = (
    "Disruption: get_disruption_scan reads the latest disruption percentile scan and run_disruption_scan "
    "replays it for a past report date. Only status no_qualifying_change means complete, fresh data showed "
    "nothing; stale, missing and incomplete mean the scan cannot say."
)


def validate_as_of(value: Any) -> str:
    if not isinstance(value, str) or not _DATE.fullmatch(value):
        raise invalid("as_of must be a date in YYYY-MM-DD format")
    try:
        date.fromisoformat(value)
    except ValueError:
        raise invalid("as_of must be a valid calendar date") from None
    return value


def validate_release(value: Any) -> str | None:
    if value is None:
        return None
    if not isinstance(value, str) or not value.strip():
        raise invalid("release must be a non-blank string, or omitted to scan every tracked release")
    release = value.strip()
    if len(release) > MAX_RELEASE_CHARS or not _RELEASE.fullmatch(release):
        raise invalid("release must be a release name such as 4.22")
    return release


def validate_limit(value: Any) -> int:
    if isinstance(value, bool) or not isinstance(value, int) or not 1 <= value <= MAX_SERIES_LIMIT:
        raise invalid(f"limit must be an integer from 1 to {MAX_SERIES_LIMIT}")
    return value


def summarize_scan(raw: Any, limit: int) -> dict[str, Any]:
    """Keep the scan contract, capping the ranked series so a noisy day cannot flood the caller."""
    if not isinstance(raw, dict) or "status" not in raw:
        raise ToolFailure("upstream_error", "Sippy returned an unexpected disruption scan response")
    series = [s for s in raw.get("series") or [] if isinstance(s, dict)]
    return {
        "report_date": raw.get("report_date"),
        "replay": bool(raw.get("replay")),
        "generated_at": raw.get("generated_at"),
        "cached": bool(raw.get("cached")),
        "status": raw.get("status"),
        "baselines": raw.get("baselines") or {},
        "releases": raw.get("releases") or [],
        "series": series[:limit],
        "total_series": len(series),
        "truncated": len(series) > limit,
        "rules": (raw.get("config") or {}).get("rules") or [],
        "links": raw.get("links") or {},
    }


class DisruptionScanService:
    """Read-only scan tools with opt-in reconciliation when the capability is advertised."""

    def __init__(self, client: SippyClient) -> None:
        self._client = client

    async def _scan(self, query: dict[str, str], limit: int) -> dict[str, Any]:
        response = await self._client.send("GET", SCAN_PATH, subject=_SUBJECT, query=query or None)
        return {"scan": summarize_scan(decode_json(response), limit)}

    @tool_result
    async def get_disruption_scan(self, release: str | None = None, limit: int = DEFAULT_SERIES_LIMIT) -> dict[str, Any]:
        """Read the disruption scan for the latest report date (GET /api/disruption/scan).

        Returns {"scan": ...} with status (qualifying_changes, no_qualifying_change, stale, missing,
        incomplete, all_releases_skipped, or no_tracked_releases), per-release coverage (including
        baseline gaps and per-rule overflow and held-baseline gaps) and freshness, the baselines used, and qualifying series ranked by severity.
        Releases that went GA or had not started reporting are listed with status skipped and a
        skip_reason. Each series lists matched rules, deltas against the
        previous GA and 14-days-ago baselines, Relevance, job runs, and whether the current value is
        within its 90-day range. Report dates lag one day: the value for May 10 covers May 9.

        release: limit the scan to one release with the disruptionTracking capability.
        limit: maximum ranked series to return (1 to 500); total_series and truncated report the rest.
        """
        release = validate_release(release)
        limit = validate_limit(limit)
        return await self._scan({"release": release} if release else {}, limit)

    @tool_result
    async def run_disruption_scan(
        self, as_of: str, release: str | None = None, limit: int = DEFAULT_SERIES_LIMIT,
    ) -> dict[str, Any]:
        """Evaluate the disruption scan for a past report date (GET /api/disruption/scan?as_of=...).

        Replays the same rules against the data for that date without side effects, so it can confirm
        when an increase first qualified or that a window was quiet. Returns the same {"scan": ...}
        shape as get_disruption_scan with replay set to true. Future dates are rejected.

        as_of: report date in YYYY-MM-DD format.
        release: limit the scan to one release with the disruptionTracking capability.
        limit: maximum ranked series to return (1 to 500); total_series and truncated report the rest.
        """
        query = {"as_of": validate_as_of(as_of)}
        release = validate_release(release)
        if release:
            query["release"] = release
        return await self._scan(query, validate_limit(limit))

    @tool_result
    async def run_disruption_scan_with_episodes(
        self, as_of: str | None, release: str | None = None, limit: int = DEFAULT_SERIES_LIMIT,
        update_episodes: bool = False, acting_for: str | None = None,
    ) -> dict[str, Any]:
        """Replay a disruption report (GET /api/disruption/scan?as_of=...), without side effects by default.

        as_of: report date in YYYY-MM-DD format. For ordinary replays, optional release filters one
        release and limit caps returned series (1 to 500, default 50).
        update_episodes: use POST to write episodes for the current report only (use its date or
        null for as_of), without a release filter. Supply acting_for from the authenticated consumer
        context. The result then contains processed report dates and links instead of a scan summary.
        """
        if not update_episodes:
            if as_of is None:
                raise invalid("as_of must be a date in YYYY-MM-DD format")
            return await self.run_disruption_scan(as_of, release, limit)
        if release is not None:
            raise invalid("episode updates cannot be restricted to a single release")
        response = await self._client.send(
            "POST", SCAN_PATH, validate_acting_for(acting_for), subject="disruption episodes",
            query={"as_of": validate_as_of(as_of)} if as_of is not None else None,
        )
        result = decode_json(response)
        if not isinstance(result, dict) or "processed_report_dates" not in result:
            raise ToolFailure("upstream_error", "Sippy returned an unexpected episode update response")
        return result


def register_tools(server: FastMCP, client: SippyClient, episode_updates: bool = False) -> None:
    """Register the disruption tools; each tool's name, docstring, and signature come from its method."""
    service = DisruptionScanService(client)
    server.tool(service.get_disruption_scan)
    if episode_updates:
        server.tool(service.run_disruption_scan_with_episodes, name="run_disruption_scan")
    else:
        server.tool(service.run_disruption_scan)
