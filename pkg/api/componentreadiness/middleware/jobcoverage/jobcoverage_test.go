package jobcoverage

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openshift/sippy/pkg/apis/api/componentreport/crstatus"
	"github.com/openshift/sippy/pkg/apis/api/componentreport/crtest"
	"github.com/openshift/sippy/pkg/apis/api/componentreport/reqopts"
	"github.com/openshift/sippy/pkg/apis/api/componentreport/testdetails"
)

// runsQuerier stands in for the one narrow query the middleware makes.
type runsQuerier func() ([]crstatus.JobCoverageRun, error)

func (q runsQuerier) QueryJobCoverageRuns(context.Context, reqopts.RequestOptions) ([]crstatus.JobCoverageRun, error) {
	return q()
}

func fixedRuns(runs []crstatus.JobCoverageRun) runsQuerier {
	return func() ([]crstatus.JobCoverageRun, error) { return runs, nil }
}

func testReqOptions(testIDs ...reqopts.TestIdentification) reqopts.RequestOptions {
	return reqopts.RequestOptions{
		AnalysisOptions: reqopts.AnalysisOptions{
			VariantOption:  reqopts.Variants{DBGroupBy: testDBGroupBy},
			AdvancedOption: reqopts.Advanced{MinimumFailure: 3},
		},
		TestOptions: reqopts.TestOptions{TestIDOptions: testIDs},
	}
}

// runQuery runs a middleware query phase to completion and returns any errors it reported.
func runQuery(phase func(context.Context, *sync.WaitGroup, chan error)) []error {
	wg := &sync.WaitGroup{}
	errCh := make(chan error, 1)
	phase(context.Background(), wg, errCh)
	wg.Wait()
	close(errCh)
	var errs []error
	for err := range errCh {
		errs = append(errs, err)
	}
	return errs
}

var middlewareRuns = concat(
	jobRuns("broken", awsVariants, repeat(unexplainedFailure, 3)...),
	jobRuns("healthy", awsVariants, pass),
	jobRuns("rare", gcpVariants, trackedFailure),
)

func TestSampleStatus(t *testing.T) {
	t.Run("returns findings for the report", func(t *testing.T) {
		m := NewJobCoverageMiddleware(fixedRuns(middlewareRuns), testReqOptions())
		require.Empty(t, runQuery(m.Query))
		assert.ElementsMatch(t, []string{jobKey("broken", awsVariants), cellKey(gcpVariants)}, keysOfStatus(m.SampleStatus()))
	})

	t.Run("applies the request's capability filter", func(t *testing.T) {
		opts := testReqOptions()
		opts.Capabilities = []string{crtest.JobCoverageInsufficientRuns}
		m := NewJobCoverageMiddleware(fixedRuns(middlewareRuns), opts)
		require.Empty(t, runQuery(m.Query))
		assert.Equal(t, []string{cellKey(gcpVariants)}, keysOfStatus(m.SampleStatus()))
	})

	t.Run("reports query errors", func(t *testing.T) {
		m := NewJobCoverageMiddleware(runsQuerier(func() ([]crstatus.JobCoverageRun, error) {
			return nil, errors.New("boom")
		}), testReqOptions())
		errs := runQuery(m.Query)
		require.Len(t, errs, 1)
		assert.ErrorContains(t, errs[0], "boom")
		assert.Empty(t, m.SampleStatus())
	})
}

func keysOfStatus(statuses map[string]crstatus.TestStatus) []string {
	keys := make([]string, 0, len(statuses))
	for k := range statuses {
		keys = append(keys, k)
	}
	return keys
}

func TestQueryTestDetailsOnlyForJobCoverageTests(t *testing.T) {
	queried := false
	querier := runsQuerier(func() ([]crstatus.JobCoverageRun, error) {
		queried = true
		return middlewareRuns, nil
	})

	m := NewJobCoverageMiddleware(querier, testReqOptions(reqopts.TestIdentification{TestID: "openshift-tests:abc"}))
	require.Empty(t, runQuery(m.QueryTestDetails))
	assert.False(t, queried, "a drill-down on a regular test does not need job coverage runs")

	awsCell := groupVariants(awsVariants, testDBGroupBy)
	testID := crtest.JobCoverageUnexplainedFailuresTestID("broken")
	m = NewJobCoverageMiddleware(querier, testReqOptions(reqopts.TestIdentification{TestID: testID, RequestedVariants: awsCell}))
	require.Empty(t, runQuery(m.QueryTestDetails))
	assert.True(t, queried)
	details := m.TestDetails()
	require.Len(t, details, 1)
	assert.Len(t, details["broken"], 3)
}

func TestAnalyze(t *testing.T) {
	m := NewJobCoverageMiddleware(fixedRuns(middlewareRuns), testReqOptions())
	require.Empty(t, runQuery(m.Query))
	identify := func(testID string, variants map[string]string) crtest.Identification {
		return crtest.Identification{
			RowIdentification:    crtest.RowIdentification{TestID: testID},
			ColumnIdentification: crtest.ColumnIdentification{Variants: variants},
		}
	}

	tests := []struct {
		name        string
		testKey     crtest.Identification
		wantClaimed bool
		wantStatus  crtest.Status
		wantExplain string
	}{
		{
			name:        "regular tests are left to other analyzers",
			testKey:     identify("openshift-tests:abc", awsVariants),
			wantClaimed: false,
		},
		{
			name:        "unexplained failures finding",
			testKey:     identify(crtest.JobCoverageUnexplainedFailuresTestID("broken"), groupVariants(awsVariants, testDBGroupBy)),
			wantClaimed: true,
			wantStatus:  crtest.ExtremeRegression,
			wantExplain: "failed without failing any test",
		},
		{
			name: "variants outside the grouping are ignored when matching",
			testKey: identify(crtest.JobCoverageUnexplainedFailuresTestID("broken"),
				map[string]string{"Platform": "aws", "Network": "ovn", "Upgrade": "none"}),
			wantClaimed: true,
			wantStatus:  crtest.ExtremeRegression,
		},
		{
			name:        "insufficient runs finding",
			testKey:     identify(crtest.JobCoverageInsufficientRunsTestID(), groupVariants(gcpVariants, testDBGroupBy)),
			wantClaimed: true,
			wantStatus:  crtest.SignificantRegression,
			wantExplain: "below the 3 needed",
		},
		{
			name:        "cleared finding is healthy",
			testKey:     identify(crtest.JobCoverageUnexplainedFailuresTestID("healthy"), groupVariants(awsVariants, testDBGroupBy)),
			wantClaimed: true,
			wantStatus:  crtest.NotSignificant,
			wantExplain: "No job coverage problem",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stats := &testdetails.TestComparison{BaseStats: &testdetails.ReleaseStats{Release: "4.17"}}
			claimed, err := m.Analyze(tt.testKey, stats)
			require.NoError(t, err)
			assert.Equal(t, tt.wantClaimed, claimed)
			if !tt.wantClaimed {
				assert.NotNil(t, stats.BaseStats)
				return
			}
			assert.Equal(t, tt.wantStatus, stats.ReportStatus)
			assert.Equal(t, crtest.JobCoverage, stats.Comparison)
			assert.Nil(t, stats.BaseStats)
			require.Len(t, stats.Explanations, 1)
			assert.Contains(t, stats.Explanations[0], tt.wantExplain)
		})
	}
}
