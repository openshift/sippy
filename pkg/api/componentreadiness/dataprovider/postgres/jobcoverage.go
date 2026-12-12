package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/lib/pq"
	log "github.com/sirupsen/logrus"

	"github.com/openshift/sippy/pkg/apis/api/componentreport/crstatus"
	"github.com/openshift/sippy/pkg/apis/api/componentreport/reqopts"
	"github.com/openshift/sippy/pkg/db/query"
)

// jobCoverageRunsQuery selects every completed run in the sample window for jobs matching the view, and
// whether it failed a test Component Readiness tracks: a failed test (status 12) with a non-obsolete
// ownership matching its test and suite, as the status queries join it, and an allowed lifecycle. Tests
// the status queries drop (Disruption tests when disruption is ignored) are not tracked either. The %s
// placeholders are the optional tracked-test clause and variant filter. Aborted and still running runs
// say nothing about the job, and runs labeled InfraFailure are excluded as the status queries exclude them.
// The subquery repeats the release and window as parameters rather than correlating them, so PostgreSQL
// can prune prow_job_run_tests partitions (about 20x faster on production data).
const jobCoverageRunsQuery = `
		SELECT
			pj.name AS prowjob_name,
			pj.variants,
			CAST(pjr.id AS TEXT) AS prow_job_run_id,
			COALESCE(pjr.url, '') AS prow_job_url,
			pjr.timestamp AS start_time,
			COALESCE(pjr.test_failures, 0) AS test_failures,
			pjr.overall_result = 'S' AS passed,
			CASE WHEN pjr.overall_result = 'S' THEN false ELSE EXISTS (
				SELECT 1
				FROM prow_job_run_tests pjrt
				JOIN test_ownerships tow ON tow.test_id = pjrt.test_id
					AND COALESCE(tow.suite_id, 0) = COALESCE(pjrt.suite_id, 0)
					AND tow.staff_approved_obsolete = false
				WHERE pjrt.prow_job_run_id = pjr.id
					AND pjrt.prow_job_run_timestamp = pjr.timestamp
					AND pjrt.prow_job_run_release = ?
					AND pjrt.prow_job_run_timestamp >= ? AND pjrt.prow_job_run_timestamp < ?
					AND pjrt.status = 12
					AND pjrt.deleted_at IS NULL%s
			) END AS has_tracked_failure
		FROM prow_job_runs pjr
		JOIN prow_jobs pj ON pj.id = pjr.prow_job_id
		WHERE pj.release = ?
			AND pjr.prow_job_release = ?
			AND pjr.timestamp >= ? AND pjr.timestamp < ?
			AND pjr.overall_result IS NOT NULL AND pjr.overall_result NOT IN ('A', 'R')
			AND (pjr.labels IS NULL OR NOT (pjr.labels @> ARRAY['InfraFailure']))
			AND pjr.deleted_at IS NULL AND pj.deleted_at IS NULL%s
		ORDER BY pjr.timestamp`

// QueryJobCoverageRuns returns the sample window's runs for jobs matching the request's sample-side
// variants, for job coverage analysis. Pull request and payload samples are not job coverage questions,
// so they return nothing.
func (p *PostgresProvider) QueryJobCoverageRuns(ctx context.Context, reqOptions reqopts.RequestOptions) ([]crstatus.JobCoverageRun, error) {
	sample := reqOptions.SampleRelease
	if sample.PullRequestOptions != nil || sample.PayloadOptions != nil {
		return nil, nil
	}

	var trackedClause string
	var trackedArgs []any
	if len(reqOptions.Lifecycles) > 0 {
		trackedClause += "\n\t\t\t\t\tAND pjrt.lifecycle = ANY(?)"
		trackedArgs = append(trackedArgs, pq.Array(reqOptions.Lifecycles))
	}
	if reqOptions.AdvancedOption.IgnoreDisruption {
		trackedClause += "\n\t\t\t\t\tAND NOT ('Disruption' = ANY(tow.capabilities))"
	}
	var variantClause string
	// Narrow to a single test's requested variants as the sample status queries do, so a drill-down or
	// single-test report never picks up findings from other variant combinations.
	filterClause, filterArgs := buildVariantFilterClause(mergeRequestedVariants(
		mergeCompareVariants(reqOptions, reqOptions.VariantOption.IncludeVariants), reqOptions))
	if filterClause != "" {
		variantClause = "\n\t\t\tAND pj.variant_combination_id IN (SELECT vc.id FROM variant_combinations vc WHERE " + filterClause + ")"
	}

	args := []any{sample.Name, sample.Start, sample.End}
	args = append(args, trackedArgs...)
	args = append(args, sample.Name, sample.Name, sample.Start, sample.End)
	args = append(args, filterArgs...)

	type jobCoverageRow struct {
		ProwJobName       string         `gorm:"column:prowjob_name"`
		Variants          pq.StringArray `gorm:"column:variants"`
		ProwJobRunID      string         `gorm:"column:prow_job_run_id"`
		ProwJobURL        string         `gorm:"column:prow_job_url"`
		StartTime         time.Time      `gorm:"column:start_time"`
		TestFailures      int            `gorm:"column:test_failures"`
		Passed            bool           `gorm:"column:passed"`
		HasTrackedFailure bool           `gorm:"column:has_tracked_failure"`
	}
	var rows []jobCoverageRow
	sqlQuery := fmt.Sprintf(jobCoverageRunsQuery, trackedClause, variantClause)
	if err := query.ScanAll(p.dbc.DB.WithContext(ctx).Raw(sqlQuery, args...), &rows); err != nil {
		return nil, fmt.Errorf("querying job coverage runs: %w", err)
	}

	runs := make([]crstatus.JobCoverageRun, 0, len(rows))
	for _, row := range rows {
		runs = append(runs, crstatus.JobCoverageRun{
			ProwJobName:       row.ProwJobName,
			JobVariants:       parseVariants(row.Variants),
			ProwJobRunID:      row.ProwJobRunID,
			ProwJobURL:        row.ProwJobURL,
			StartTime:         row.StartTime,
			Passed:            row.Passed,
			HasTrackedFailure: row.HasTrackedFailure,
			TestFailures:      row.TestFailures,
		})
	}
	log.WithField("release", sample.Name).WithField("runs", len(runs)).Info("job coverage query completed")
	return runs, nil
}
