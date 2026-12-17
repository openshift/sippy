# Disruption Episodes

Episodes give Chai a durable investigation queue and Grafana a record of current disruption
regressions. One episode follows a release and the nine disruption series dimensions across
report dates. Reopening keeps the same episode and its investigation history.

## Data Flow

The daily `sippy disruption-episodes` CronJob reads the same V5 BigQuery data and scan rules as
the disruption API. For each report date it commits the run checkpoint, episode changes and dated
snapshots in one PostgreSQL transaction. A transaction lock serializes the checkpoint across pods.
On first run the command starts at the latest report; afterward it scans each outstanding date with
historical `as_of` semantics through the current report. Processed or older dates cannot be rewritten.
The API's forced mode can process only the current date, and ordinary reads and replays never change
state. See [configuration](../../config/README.md#episode-reconciliation) for scheduling and flags.

Only fresh releases open or advance episodes. Recovery requires a configurable number of
non-qualifying, assessable reports. A missing or non-fresh release, an unavailable current comparison,
or a series below the relevance floor cannot advance or reset the streak. For a held rule to count as
non-qualifying, some assessable report in its hold must be below threshold. Qualification resets the
streak. An investigated, filed, or dismissed episode can reopen when a rule newly matches or evidence
grows past either configured delta relative to the last acknowledgement. A recovered episode reopens
on renewed qualification. While `fix_pending`, growth and new rules are suppressed until the UTC
`recheck_after` report date; qualification on or after that date reopens the episode. When a release
leaves the scan at GA, its active episodes close with `close_reason: release_ga`. Current GA
metadata can close episodes even if no new report or tracked release is available, without creating
a report checkpoint or snapshot. Patching an episode without changing its state preserves its
recovery streak and acknowledged evidence.

The [REST API](../../pkg/api/README.md#disruption-episodes) and [MCP tools](../../mcp/sippy/README.md#disruption)
are available on the disruption-enabled deployment. Investigation payloads must be representable as
PostgreSQL JSONB, and are stored as opaque evidence.
Indexed metadata includes verdict, summary and optional Jira link; an optional `request_id` lets Chai
correlate the investigation with an existing usage row, without recording run telemetry in Sippy.

## Metrics

The same `serve` refresh as `sippy_disruption_vs_prev_ga` reads active episodes from PostgreSQL on
every deployment, including public pods. It never evaluates a scan. Both `sippy_disruption_episode`
(value `1`) and `sippy_disruption_episode_delta` (largest delta in seconds among the latest matched
rules) have one sample per non-closed episode, labeled with the full series identity and `state`.
An episode in `fix_pending` remains visible with that state; `recovered` and `dismissed` episodes
are omitted. State changes remove the old label set on refresh.

## Key Code

- `pkg/disruptionscan/episodes.go`: report date selection, scan results and recovery evidence.
- `pkg/disruptionepisodes/`: lifecycle, transactional checkpoint and snapshot storage, queries and mutations.
- `pkg/sippyserver/disruption_episodes.go`: capability-gated REST handlers and audit attribution.
- `pkg/sippyserver/metrics/disruption_episodes.go`: PostgreSQL-only Prometheus export.
