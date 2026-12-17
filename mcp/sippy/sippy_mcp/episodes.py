"""Disruption episode tools for the Sippy MCP server."""

from __future__ import annotations

from typing import Any

from fastmcp import FastMCP

from sippy_mcp.client import SippyClient, ToolFailure, decode_json, invalid, tool_result, validate_acting_for, validate_id
from sippy_mcp.disruption import validate_as_of, validate_limit, validate_release

PATH = "/api/disruption/episodes"
SUBJECT = "disruption episode"
STATES = frozenset({"open", "investigated", "filed", "fix_pending", "recovered", "dismissed"})
INSTRUCTIONS = (
    "Disruption episodes: use list_disruption_episodes with needs_investigation=True to find open episodes "
    "in severity order. Read their history before submitting new evidence or changing state."
)


class EpisodeService:
    """Expose the REST contract without importing the development server."""

    def __init__(self, client: SippyClient) -> None:
        self._client = client

    async def _request(self, method: str, path: str, *, key: str, **kwargs: Any) -> dict[str, Any]:
        result = decode_json(await self._client.send(method, path, subject=SUBJECT, **kwargs))
        if not isinstance(result, dict) or key not in result:
            raise ToolFailure("upstream_error", "Sippy returned an unexpected episode response")
        return result

    @tool_result
    async def list_disruption_episodes(
        self,
        release: str | None = None,
        state: str | None = None,
        verdict: str | None = None,
        backend: str | None = None,
        needs_investigation: bool = False,
        limit: int = 100,
        offset: int = 0,
    ) -> dict[str, Any]:
        """List episodes sorted by latest severity (GET /api/disruption/episodes).

        Filters are exact matches. needs_investigation limits results to open episodes, including
        those reopened by fresh evidence. Use limit and offset to page; links.next is present when
        there are more results.
        """
        if state is not None and state not in STATES:
            raise invalid("invalid episode state")
        if isinstance(offset, bool) or not 0 <= offset <= 2147483647:
            raise invalid("offset must be a nonnegative integer (at most 2147483647)")
        query = {
            "limit": str(validate_limit(limit)),
            "offset": str(offset),
        }
        for name, value in (("release", validate_release(release)), ("state", state), ("verdict", verdict), ("backend", backend)):
            if value is not None:
                query[name] = value
        if needs_investigation:
            query["needs_investigation"] = "true"
        return await self._request("GET", PATH, key="episodes", query=query)

    @tool_result
    async def get_disruption_episode(self, episode_id: int) -> dict[str, Any]:
        """Get one disruption episode with its daily snapshots and investigations."""
        episode_id = validate_id(episode_id, "episode_id")
        return await self._request("GET", f"{PATH}/{episode_id}", key="investigations")

    @tool_result
    async def record_disruption_investigation(
        self,
        episode_id: int,
        acting_for: str,
        verdict: str,
        summary: str,
        payload: Any,
        request_id: str | None = None,
        jira_link: str | None = None,
    ) -> dict[str, Any]:
        """Record opaque JSON evidence and acknowledge an open episode, with or without a Jira issue.

        Supply acting_for from the authenticated consumer context. request_id is the caller's run
        identifier, not an idempotency key. jira_link can be a Jira issue key or an HTTP(S) URL.
        """
        episode_id = validate_id(episode_id, "episode_id")
        if not verdict.strip() or not summary.strip() or payload is None:
            raise invalid("verdict, summary and non-null payload are required")
        body = {"verdict": verdict, "summary": summary, "payload": payload}
        if request_id is not None:
            body["request_id"] = request_id
        if jira_link is not None:
            body["jira_link"] = jira_link
        return await self._request(
            "POST", f"{PATH}/{episode_id}/investigations", key="id", acting_for=validate_acting_for(acting_for), body=body
        )

    @tool_result
    async def update_disruption_episode(
        self,
        episode_id: int,
        acting_for: str,
        state: str | None = None,
        recheck_after: str | None = None,
        jira_link: str | None = None,
    ) -> dict[str, Any]:
        """Change an episode's state, UTC recheck report date, or Jira link; use an empty link to clear it.

        Supply acting_for from the authenticated consumer context. Entering fix_pending requires
        recheck_after (YYYY-MM-DD). Read the episode again to see its new state and history.
        """
        episode_id = validate_id(episode_id, "episode_id")
        body = {}
        if state is not None:
            if state not in STATES:
                raise invalid("invalid episode state")
            body["state"] = state
        if recheck_after is not None:
            body["recheck_after"] = validate_as_of(recheck_after)
        if jira_link is not None:
            body["jira_link"] = jira_link
        if not body:
            raise invalid("provide state, recheck_after, or jira_link")
        return await self._request("PATCH", f"{PATH}/{episode_id}", key="id", acting_for=validate_acting_for(acting_for), body=body)


def register_tools(server: FastMCP, client: SippyClient, *, writes: bool) -> None:
    """Register the episode tools only after Sippy advertises the capability."""
    service = EpisodeService(client)
    for tool in (service.list_disruption_episodes, service.get_disruption_episode):
        server.tool(tool)
    if writes:
        for tool in (service.record_disruption_investigation, service.update_disruption_episode):
            server.tool(tool)
