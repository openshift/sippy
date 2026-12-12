# Job coverage check for Component Readiness

## Problem

Component Readiness views such as `5.1-main` select jobs by `JobTier` (blocking, informing, standard)
plus other variants. Any job that matches looks like it has regression coverage. Two situations break
that promise without anything turning red:

1. **Insufficient runs.** A variant combination (a `db_group_by` cell) runs fewer times in the sample
   window than the view's `minimum_failure`. No test in that cell can ever reach significance, so a
   completely broken cell stays green.
2. **Unexplained failures.** A job fails before it produces any junit that Component Readiness tracks
   (for example a deploy step fails, or `openshift-e2e-test` times out before uploading results). Its
   runs add no test results, so there is nothing to regress. Other jobs in the same cell keep the cell
   green.

Example: `periodic-ci-openshift-release-main-cnv-nightly-5.1-deploy-azure-kubevirt-ovn` (informing)
has not passed in 5.1 since August, at about 15 runs a week. Its cell also holds
`virt-platform-autopilot ... e2e-azure`, which passes, so the cell looks healthy.

## Data (prod, 5.1, 7 days before 2026-12-10)

- 84 `db_group_by` cells hold blocking/informing/standard jobs. 7 had fewer than 3 runs and no pass.
- 18 jobs had 3 or more runs and no pass. Classifying each failed run by whether any failing test is
  one Component Readiness tracks (owned in `test_ownerships`, not obsolete, matching lifecycle):
  15 jobs failed almost entirely without tracked failures. Most are serial jobs (vsphere, gcp,
  azure, multi-x-ax) whose `openshift-e2e-test` step times out, leaving only ~92 plumbing tests
  and no e2e junit. The rest (`aws-ovn-proxy`, `aws-ovn-upi`) fail with tracked tests, which normal
  test regressions already cover.

## Design

The check reuses the view's own definition of coverage. No new windows or thresholds.

- **Jobs considered:** jobs matching the view's sample-side `include_variants`, in the sample release.
- **Window:** the view's sample window.
- **Threshold:** the view's `advanced_options.minimum_failure` (treated as at least 1).
- **Opt-in:** `job_coverage: { enabled: true }` on a view.

### Run classification

Each run in the window is read from `prow_job_runs` (not from the synthetic
`[sig-sippy] openshift-tests should work` test, which records nothing for runs with overall result
`n`). Aborted (`A`) and running (`R`) runs are ignored, as are runs labeled `InfraFailure`, which the
status queries also exclude, so they count toward neither finding. A run passes when its overall result is `S`.
A failed run is **explained** when it has a failed test (status 12) that joins `test_ownerships`
on test and suite, is not `staff_approved_obsolete`, and has a lifecycle in the view's
`test_filters.lifecycles` (when set), and is not a `Disruption` test when the view ignores disruption.
Otherwise it is **unexplained**. This is the same notion of
"a test Component Readiness tracks" that the status queries use.

### Findings

| Capability | Evaluated per | Flagged when | Status |
| --- | --- | --- | --- |
| `InsufficientRuns` | `db_group_by` cell | No pass in the cell, and fewer runs than `minimum_failure` | `SignificantRegression` |
| `UnexplainedFailures` | Job | No pass from the job, unexplained failures at least `minimum_failure`, and more unexplained than explained failures | `ExtremeRegression` |

`InsufficientRuns` is per cell because Component Readiness aggregates by cell: when other jobs in the
cell provide enough runs, the cell is still covered. `UnexplainedFailures` is per job because a job that
produces no tracked results adds nothing to its cell, so a healthy neighbor hides it completely.

Cells and jobs are built from the runs in the window, so a cell or job with zero runs is never
evaluated and produces no finding, even though it meets the `InsufficientRuns` condition. A silent cell
is therefore not evidence of coverage.

Only flagged rows are emitted, so a healthy view shows nothing new. Rows go to the component the
variant registry assigns the job (for a cell, only when all its jobs share it), otherwise to the
**Test Framework** component (a valid OCPBUGS component). The usual fixes are: fix the job,
increase its run rate, or move it to a spot-check tier. Separately, a job that exercises a single
component can be mapped to it with literal job name substrings in `componentCapabilityPatterns`. That
changes routing only; the pass and failure counts, and so the finding, are unchanged. Generic jobs
cannot be mapped this way.

Synthetic test IDs:

- `jobcoverage:insufficientruns`, with the cell's variants.
- `jobcoverage:unexplainedfailures:<prow job name>`, with the job's `db_group_by` variants.

A row disappears once the condition clears, and the regression tracker closes it like any other.

### Data flow

1. `QueryJobCoverageRuns` (PostgreSQL) returns one row per run in the window: job name, job variants,
   run ID, URL, timestamp, passed, and explained. BigQuery returns nothing, as with spot-check.
2. A pure evaluator in `pkg/api/componentreadiness/middleware/jobcoverage` groups the runs and produces findings
   (status, explanation, and a `crstatus.TestStatus`).
3. Report path: the `jobcoverage` middleware queries during the `Query` phase. The generator merges
   its synthetic statuses into the sample status. The middleware's `Analyze` claims job coverage test
   IDs (before any other analyzer) and applies the finding's status.
4. Test details path: the middleware queries during `QueryTestDetails`. The generator merges per-run
   summaries for the requested test into the sample status. `Analyze` re-evaluates from the same runs,
   so the drill-down agrees with the report. The comparison is reported as `job_coverage`, with no basis.
5. Cache key: `GeneratorCacheKey` includes the job coverage flag.

Drill-downs for a job coverage test ID enable the check even without a view, using the request's
sample window, so historical regression links work.

### Not in scope

- Automatically demoting rarely run jobs to `candidate` in the variant registry. That would make
  variants depend on run history (tiers flapping, snapshot churn), and a retroactive tier change
  silently drops a job's history from every window. Surfacing the jobs and letting a person choose
  the fix is preferred. A scheduled PR that adds tier overrides is a possible follow-up.
- Spot-check jobs failing with overall result `n` produce no spot-check row, because they get no
  synthetic test result. That should move to the same run classifier in a follow-up.
- BigQuery parity. Like spot-check, BigQuery views get no job coverage rows.

## Implementation steps

1. Plan doc (this file).
2. Synthetic test ID helpers in `crtest`, the `job_coverage` comparison, and view/request options
   including the cache key.
3. Pure evaluator with unit tests (cell and job rules, thresholds, filtering).
4. PostgreSQL query plus integration tests (classification by ownership, lifecycle, obsolete, aborted
   runs, variant filtering).
5. Middleware and generator wiring for reports and test details, with unit tests.
6. Frontend: treat `job_coverage` like `spot_check` (no basis side).
7. Docs: `docs/features/job-coverage.md`, `pkg/api/README.md`, config docs.
8. Roll out on a copy of `5.1-main` with regression tracking off, then enable on the main views with
   Jira automation reviewed for the Test Framework component.

## Status

Steps 1 to 7 are implemented; see `docs/features/job-coverage.md`. Run against production with the
`5.1-main` view settings (2026-12-10), the check flags 7 `InsufficientRuns` cells and 13
`UnexplainedFailures` jobs (the view's other variant filters drop some of the 15 jobs found above),
including the kubevirt example and most serial jobs. The query takes about 1 second. Step 8 (rollout)
remains.
