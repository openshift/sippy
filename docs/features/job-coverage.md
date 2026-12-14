# Job coverage

A Component Readiness view selects jobs by variants such as `JobTier` (blocking, informing,
standard). Every job that matches looks like it has regression coverage. Job coverage findings flag
the jobs and variant combinations where that coverage is an illusion, because nothing they do could
ever produce a regression:

- **Insufficient runs.** A variant combination (a `db_group_by` cell) ran fewer times in the sample
  window than the view's `minimum_failure`, and never passed. No test in it can reach significance,
  so the cell would stay green even if it were completely broken.
- **Unexplained failures.** A job keeps failing without failing any test Component Readiness tracks.
  Typical causes are a setup step failing before tests start, or `openshift-e2e-test` timing out
  before it uploads junit. The job adds no test results, so other jobs in its cell keep the cell
  green.

Each kind of finding has its own capability. A finding is reported under the component that owns its
jobs, taken from the `Component` variant that `componentCapabilityPatterns` in
`pkg/variantregistry/ocp.go` sets. An `UnexplainedFailures` finding uses its job's component, and an
`InsufficientRuns` finding uses a component only when every job in the cell has that same one. Anything
else goes to **Test Framework**, so new job to component mappings route findings without code changes.
The usual fixes are to fix the job, run it more often, or move it to a spot-check tier (see
[spot-check-jobs.md](spot-check-jobs.md)). Separately, a job that exercises a single component can be
mapped to it by adding the job name's identifying substrings to `componentCapabilityPatterns`. That
routes the finding to the owning team but does not clear it. Generic jobs cannot be mapped this way.

Mapping a job to a component while its regression is open keeps the same regression and its triage.
Regressions are matched on test ID and variants, not component, and the regression tracker updates the
stored component in place. Sippy does not move the linked Jira bug to the new component.

Job coverage is implemented for PostgreSQL only. The BigQuery data provider returns no runs, so views
served from BigQuery show no job coverage rows.

## Enabling it for a view

```yaml
job_coverage:
  enabled: true
```

There is nothing else to configure. The check reuses the view's own definition of coverage:

- the jobs matching the view's sample-side `include_variants` (for cross-compare views, the compare
  variants), in the sample release, narrowed to a single requested test's variants as the status
  queries are;
- the view's sample window;
- the view's `advanced_options.minimum_failure` (treated as at least 1);
- the view's `test_filters.lifecycles` and `advanced_options.ignore_disruption`, when deciding whether
  a failed test is tracked.

The flag is part of the report cache key (`GeneratorCacheKey`), and the regression cache loader picks
it up through `ViewRequestOptions`.

## How results are produced

1. `QueryJobCoverageRuns` (`pkg/api/componentreadiness/dataprovider/postgres/jobcoverage.go`) returns
   every run in the window for the matching jobs. It reads `prow_job_runs` directly rather than the
   `[sig-sippy] openshift-tests should work` synthetic test, which records nothing for runs with
   overall result `n`. Aborted (`A`) and running (`R`) runs are excluded, as are runs labeled
   `InfraFailure` (the status queries exclude those too). A run passed when its overall result is
   `S`. A failed run has a **tracked failure** when one of its failed tests (status 12) joins
   `test_ownerships` on test and suite, is not `staff_approved_obsolete`, has an allowed lifecycle,
   and is not owned by the `Disruption` capability when the view ignores disruption. This is the same
   notion of a tracked test that the status queries use.
2. `Evaluate` (`pkg/api/componentreadiness/middleware/jobcoverage/evaluate.go`) groups the runs and
   returns only flagged rows:

   | Capability | Evaluated per | Flagged when | Status |
   | --- | --- | --- | --- |
   | `InsufficientRuns` | `db_group_by` cell | No pass in the cell, and fewer runs than `minimum_failure` | `SignificantRegression` |
   | `UnexplainedFailures` | Job | No pass from the job, failures without a tracked failure at least `minimum_failure`, and more of them than failures with one | `ExtremeRegression` |

   Insufficient runs is evaluated per cell because the report aggregates a cell's jobs: a rarely run
   job is still covered when its neighbors supply enough runs, or when the cell passed. Unexplained
   failures is evaluated per job because a job that produces no tracked results adds nothing to its
   cell, so a healthy neighbor would hide it completely. Jobs failing mostly with tracked tests are
   left to the normal test regressions.
3. The `jobcoverage` middleware runs the query in the `Query` phase. The generator merges its
   synthetic statuses into the report's sample status, and its `Analyze` claims job coverage tests and
   applies the finding's status and explanation. The comparison is reported as `job_coverage`, with
   no basis.

Because only flagged rows are emitted, a finding disappears once its job passes, or its cell gets
enough runs, and the regression tracker closes the regression like any other.

### Synthetic test IDs

The format lives in `pkg/apis/api/componentreport/crtest/jobcoverage.go`.

- `jobcoverage:insufficientruns`, with the cell's variants as the test key variants.
- `jobcoverage:unexplainedfailures:<prow job name>`, with the job's `db_group_by` variants.

## Drill-down

A test details request for a job coverage test ID enables the check even without a view, using the
request's sample window, so historical regression links work. The middleware queries the same runs in
`QueryTestDetails`, and the generator merges per-run summaries into the sample status: every job in the
cell for insufficient runs, or the one job for unexplained failures. `Analyze` re-evaluates from those
runs, so the drill-down agrees with the report. A finding that has since cleared reads as
`NotSignificant`. Multi-test drill-downs do not wait for job coverage keys, since the runs come straight
from PostgreSQL and a cleared finding may have none.

The frontend treats `job_coverage` like `spot_check` (`hasNoBasis` in `CompReadyUtils.jsx`): basis
columns and override tabs are hidden, and the sample side is labeled "Sample Window".

## Key code locations

| Path | Role |
| --- | --- |
| `pkg/apis/api/componentreport/crview/types.go` | `job_coverage` view configuration. |
| `pkg/api/componentreadiness/utils/queryparamparser.go` | Sets `JobCoverage` from the view, or for job coverage drill-downs. |
| `pkg/api/componentreadiness/dataprovider/postgres/jobcoverage.go` | `QueryJobCoverageRuns` and the tracked-failure classification. |
| `pkg/api/componentreadiness/middleware/jobcoverage/` | Evaluation rules, drill-down summaries, and the middleware. |
| `pkg/apis/api/componentreport/crtest/jobcoverage.go` | Synthetic test IDs, component and capability names. |
| `pkg/api/componentreadiness/component_report.go`, `test_details.go` | Merging results, the cache key, and drill-down handling. |
| `test/integration/job_coverage_test.go` | Query classification and an end-to-end report and drill-down. |

## Known gaps

- A cell or job with no runs at all in the window produces no finding, because findings are built
  from runs.
- Spot-check jobs failing with overall result `n` produce no spot-check row, because the spot-check
  analysis reads the synthetic test. Moving it onto the same run classification is a follow-up.
- The variant registry does not demote rarely run jobs automatically. Run frequency is history, not
  configuration, and a retroactive tier change would silently drop a job's history from every window.
