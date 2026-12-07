# Disruption scan

Sippy computes a read-only daily scan of V5 disruption percentiles. It flags the series the
`DisruptionRegression*` alerts would flag, plus triggers on the 7-day lookback and against the same
release 14 days earlier. Chai and other consumers read the scan through
`GET /api/disruption/scan` and the `sippy` MCP server's `get_disruption_scan` and
`run_disruption_scan` tools. The scan stores nothing and publishes no metrics; episode tracking
builds on it separately.

## Which releases

A release is scanned when it has the `disruptionTracking` capability in `ci_data.Releases`
(`v1.DisruptionTrackingCap`). Requests may narrow the scan to one tracked release.

## Data flow

1. Load releases from `ci_data.Releases`.
2. Pick the report date: the latest `ReportDate` any tracked release has, or the `as_of` date.
   Report dates lag one day, so the 1-day value for May 10 covers May 9.
3. Pick the previous GA baseline: the release with the `metrics` capability and the latest
   `GADate` on or before the report date. On the latest report date this is the release the
   `BackendDisruptionPercentilesDeltaCurrentVsPrevGAV5` view uses; a replay uses the baseline that
   was current on its date. When a release went GA inside the hold window, the earlier held
   reports keep the baseline in effect on their own dates.
4. Query `ci_data.BackendDisruptionPercentilesByDateWithRelevanceV5` once for:
   - current rows for the tracked releases on the report date and the earlier dates the longest
     hold needs (at least one, to compare series counts);
   - each previous GA baseline's `LookbackDays = 30` row on its `GADate`;
   - the tracked releases' `LookbackDays = 14` rows 14 days before each of those dates, with
     `JobRuns >= 10`, reproducing `BackendDisruptionPercentilesDeltaCurrentVs14DaysAgoV5`.
5. Query the minimum and maximum of each series over the 90 days before the report date.
6. Evaluate in Go. Deltas are current minus baseline, joined on `BackendName`, `Platform`,
   `Architecture`, `Topology`, `Network`, `IPMode`, `UpgradeType`, `MasterNodesUpdated` and
   `FeatureSet`.

The delta views expose only the latest report date, so the scan reproduces them from the daily
table to support replay and holds.

## Rules

Rules come from configuration (see [config/README.md](../../config/README.md#disruption-scan-rules)).
The embedded default is the alert floor:

- every rule requires `Relevance >= 2` (at least 20 runs) and skips backends matching
  `.*-network-liveness-.*` or `.*-localhost-.*`;
- 3-day lookback against the previous GA: P50 delta at least 1s (Azure 2s), P75 at least 3s held
  on 2 consecutive reports, P95 at least 5s held on 3;
- the same rules on the 7-day lookback;
- the same shapes against the 14-days-ago baseline, marked `placeholder` until tuned.

A hold is met when the rule, including the relevance floor, matches on the report date and on each
of the preceding report dates it requires. A gap in the data breaks the hold.

The views' scope filters live in the `scope` section. The default leaves them empty, which scans a
superset of the views, so the scan flags at least what the alerts flag.

## Output

- `series`: qualifying series with matched rules, deltas, Relevance, job runs, report date and a
  rank by severity (largest delta divided by its threshold).
- `ranges`: for each matched lookback and percentile, whether the current value is within the
  series' range over the previous 90 days.
- `releases[].coverage`: series scanned (in scope with a row on the report date), assessable (also
  passing the filters with a baseline for at least one rule) and qualifying.
- `releases[].freshness`: `fresh`, `stale` (a current scan whose report date is more than
  `max_report_age_days` old, or a release whose data stops before the report date), `missing` (no
  rows on the report date) or `incomplete` (a series count drop below `min_series_ratio` of the
  previous report, overall or at any rule lookback, or no series on the report date that joins to a
  baseline a rule uses), with reasons.
- `status`, per release and overall: `qualifying_changes` when any series qualifies, otherwise
  `no_qualifying_change` only when the data is fresh, otherwise the freshness problem. The overall
  status reports the worst problem (missing, then stale, then incomplete).

## Replay

`as_of` evaluates any past report date with the same code and no writes. Replays never become
stale with age, and their `links` include the neighboring report dates. Links are root-relative
because responses are cached by request URI.

## Testing

Unit tests in `pkg/disruptionscan` cover rules, holds, baselines, freshness, ranking and a synthetic
replay of an increase and a quiet window. `bigquery_functional_test.go` checks, against real data,
parity with both V5 delta views, that the scan flags every series the live alerts flag, and the
TRT-3145 replay windows. Those tests skip unless credentials (and, for the replay, the window
dates) are set in the environment.

## Key code locations

| Path | Purpose |
| --- | --- |
| `pkg/disruptionscan/default_config.yaml` | Embedded default rules and scope |
| `pkg/disruptionscan/config.go` | Config types, loading and validation |
| `pkg/disruptionscan/plan.go` | Tracked releases, report date and previous GA selection |
| `pkg/disruptionscan/evaluate.go` | Pure evaluation: deltas, rules, holds, ranges, freshness, ranking |
| `pkg/disruptionscan/bigquery.go` | BigQuery queries and the production scanner |
| `pkg/sippyserver/disruption_scan.go` | REST handler and HATEOAS links |
| `pkg/flags/disruption_scan.go` | `--disruption-scan-config` |
| `mcp/sippy/sippy_mcp/disruption.py` | MCP tools |
