// Package jobcoverage flags jobs and variant combinations that a Component Readiness view appears to
// cover but that cannot produce a regression: combinations that run too rarely to reach the view's
// minimum failure count, and jobs failing without failing any test the report tracks.
package jobcoverage

import (
	"context"
	"fmt"
	"sync"

	"github.com/openshift/sippy/pkg/api/componentreadiness/dataprovider"
	"github.com/openshift/sippy/pkg/api/componentreadiness/middleware"
	"github.com/openshift/sippy/pkg/apis/api/componentreport/crstatus"
	"github.com/openshift/sippy/pkg/apis/api/componentreport/crtest"
	"github.com/openshift/sippy/pkg/apis/api/componentreport/reqopts"
	"github.com/openshift/sippy/pkg/apis/api/componentreport/testdetails"
)

var _ middleware.Middleware = &JobCoverage{}

// NewJobCoverageMiddleware creates the middleware that queries the sample window's job runs, contributes
// synthetic findings to the report, and decides their status.
func NewJobCoverageMiddleware(querier dataprovider.JobCoverageQuerier, reqOptions reqopts.RequestOptions) *JobCoverage {
	return &JobCoverage{querier: querier, reqOptions: reqOptions}
}

// JobCoverage is the job coverage middleware. The generator merges SampleStatus (reports) or TestDetails
// (drill-downs) into its sample data after the query phase, and Analyze then claims those synthetic tests.
type JobCoverage struct {
	querier    dataprovider.JobCoverageQuerier
	reqOptions reqopts.RequestOptions

	// runs and findings are written by the query phase and read only after it completes.
	runs     []crstatus.JobCoverageRun
	findings map[string]Finding
}

func (j *JobCoverage) Query(ctx context.Context, wg *sync.WaitGroup, errCh chan error) {
	j.queryRuns(ctx, wg, errCh)
}

// QueryTestDetails loads runs only when a job coverage test is being drilled into.
func (j *JobCoverage) QueryTestDetails(ctx context.Context, wg *sync.WaitGroup, errCh chan error) {
	for _, tid := range j.reqOptions.TestIDOptions {
		if crtest.IsJobCoverageTestID(tid.TestID) {
			j.queryRuns(ctx, wg, errCh)
			return
		}
	}
}

func (j *JobCoverage) queryRuns(ctx context.Context, wg *sync.WaitGroup, errCh chan error) {
	wg.Go(func() {
		runs, err := j.querier.QueryJobCoverageRuns(ctx, j.reqOptions)
		if err != nil {
			errCh <- fmt.Errorf("job coverage query: %w", err)
			return
		}
		j.runs = runs
		j.findings = Evaluate(runs, j.reqOptions.AdvancedOption.MinimumFailure, j.reqOptions.VariantOption.DBGroupBy)
	})
}

// SampleStatus returns the synthetic test statuses for findings that pass the request's test filters,
// keyed like the provider's sample status so they can be merged into it.
func (j *JobCoverage) SampleStatus() map[string]crstatus.TestStatus {
	statuses := make(map[string]crstatus.TestStatus, len(j.findings))
	for key, finding := range j.findings {
		if matchesTestFilters(j.reqOptions, finding.Status) {
			statuses[key] = finding.Status
		}
	}
	return statuses
}

// TestDetails returns the per-run summaries for every requested job coverage test, keyed by job name.
func (j *JobCoverage) TestDetails() map[string][]crstatus.TestDetailsSummary {
	details := map[string][]crstatus.TestDetailsSummary{}
	for _, tid := range j.reqOptions.TestIDOptions {
		if !crtest.IsJobCoverageTestID(tid.TestID) {
			continue
		}
		for job, summaries := range TestDetails(j.runs, tid.TestID, tid.RequestedVariants, j.reqOptions.VariantOption.DBGroupBy) {
			details[job] = append(details[job], summaries...)
		}
	}
	return details
}

func (j *JobCoverage) PreAnalysis(_ crtest.Identification, _ *testdetails.TestComparison) error {
	return nil
}

func (j *JobCoverage) PostAnalysis(_ context.Context, _ crtest.Identification, _ *testdetails.TestComparison) error {
	return nil
}

func (j *JobCoverage) PreTestDetailsAnalysis(_ crtest.KeyWithVariants, _ *crstatus.TestJobRunStatuses) error {
	return nil
}

// Analyze claims job coverage tests and applies the finding evaluated from the same runs, so a drill-down
// agrees with the report. A test with no finding has recovered (or its window moved on) and is healthy.
func (j *JobCoverage) Analyze(testKey crtest.Identification, testStats *testdetails.TestComparison) (bool, error) {
	if !crtest.IsJobCoverageTestID(testKey.TestID) {
		return false, nil
	}
	key := crtest.KeyWithVariants{
		TestID:   testKey.TestID,
		Variants: groupVariants(testKey.Variants, j.reqOptions.VariantOption.DBGroupBy),
	}.Encode()
	if finding, ok := j.findings[key]; ok {
		testStats.ReportStatus = finding.ReportStatus
		testStats.Explanations = append(testStats.Explanations, finding.Explanation)
	} else {
		testStats.ReportStatus = crtest.NotSignificant
		testStats.Explanations = append(testStats.Explanations,
			"No job coverage problem in the sample window: a job passed, or there are enough runs to detect regressions.")
	}
	testStats.Comparison = crtest.JobCoverage
	testStats.BaseStats = nil
	return true, nil
}
