package jobcoverage

import (
	"fmt"
	"maps"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/openshift/sippy/pkg/apis/api/componentreport/crstatus"
	"github.com/openshift/sippy/pkg/apis/api/componentreport/crtest"
	"github.com/openshift/sippy/pkg/apis/api/componentreport/reqopts"
)

var (
	testDBGroupBy = sets.New("Platform", "Network")
	awsVariants   = map[string]string{"Platform": "aws", "Network": "ovn", "JobTier": "standard"}
	gcpVariants   = map[string]string{"Platform": "gcp", "Network": "ovn", "JobTier": "standard"}
	baseTime      = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
)

// runKind describes a run's outcome for building fixtures.
type runKind int

const (
	pass runKind = iota
	trackedFailure
	unexplainedFailure
)

// jobRuns builds one run per kind for a job, an hour apart in order.
func jobRuns(job string, variants map[string]string, kinds ...runKind) []crstatus.JobCoverageRun {
	runs := make([]crstatus.JobCoverageRun, 0, len(kinds))
	for i, kind := range kinds {
		runs = append(runs, crstatus.JobCoverageRun{
			ProwJobName:       job,
			JobVariants:       variants,
			ProwJobRunID:      fmt.Sprintf("%s-%d", job, i),
			StartTime:         baseTime.Add(time.Duration(i) * time.Hour),
			Passed:            kind == pass,
			HasTrackedFailure: kind == trackedFailure,
		})
	}
	return runs
}

func repeat(kind runKind, n int) []runKind {
	kinds := make([]runKind, n)
	for i := range kinds {
		kinds[i] = kind
	}
	return kinds
}

func concat(groups ...[]crstatus.JobCoverageRun) []crstatus.JobCoverageRun {
	var all []crstatus.JobCoverageRun
	for _, g := range groups {
		all = append(all, g...)
	}
	return all
}

func cellKey(variants map[string]string) string {
	return crtest.KeyWithVariants{
		TestID:   crtest.JobCoverageInsufficientRunsTestID(),
		Variants: groupVariants(variants, testDBGroupBy),
	}.Encode()
}

func jobKey(job string, variants map[string]string) string {
	return crtest.KeyWithVariants{
		TestID:   crtest.JobCoverageUnexplainedFailuresTestID(job),
		Variants: groupVariants(variants, testDBGroupBy),
	}.Encode()
}

func TestEvaluate(t *testing.T) {
	tests := []struct {
		name           string
		runs           []crstatus.JobCoverageRun
		minimumFailure int
		wantKeys       []string
	}{
		{
			name:           "no runs",
			minimumFailure: 3,
		},
		{
			name:           "cell with too few runs and no pass",
			runs:           jobRuns("rare", awsVariants, trackedFailure, unexplainedFailure),
			minimumFailure: 3,
			wantKeys:       []string{cellKey(awsVariants)},
		},
		{
			name:           "cell with too few runs that passed is covered",
			runs:           jobRuns("rare", awsVariants, pass),
			minimumFailure: 3,
		},
		{
			name: "rare job aggregated with a frequent job in the same cell is covered",
			runs: concat(
				jobRuns("rare", awsVariants, trackedFailure),
				jobRuns("frequent", awsVariants, trackedFailure, trackedFailure, trackedFailure),
			),
			minimumFailure: 3,
		},
		{
			name: "rare job aggregated with a passing job in the same cell is covered",
			runs: concat(
				jobRuns("rare", awsVariants, trackedFailure),
				jobRuns("other", awsVariants, pass),
			),
			minimumFailure: 3,
		},
		{
			name:           "cell at exactly the minimum is covered",
			runs:           jobRuns("job", awsVariants, trackedFailure, trackedFailure, trackedFailure),
			minimumFailure: 3,
		},
		{
			name:           "only cells that are short are flagged",
			runs:           concat(jobRuns("a", awsVariants, trackedFailure), jobRuns("b", gcpVariants, pass)),
			minimumFailure: 3,
			wantKeys:       []string{cellKey(awsVariants)},
		},
		{
			name:           "job failing without tracked failures",
			runs:           jobRuns("broken", awsVariants, repeat(unexplainedFailure, 4)...),
			minimumFailure: 3,
			wantKeys:       []string{jobKey("broken", awsVariants)},
		},
		{
			name: "job failing without tracked failures is flagged even when a neighbor passes",
			runs: concat(
				jobRuns("broken", awsVariants, repeat(unexplainedFailure, 3)...),
				jobRuns("healthy", awsVariants, pass, pass),
			),
			minimumFailure: 3,
			wantKeys:       []string{jobKey("broken", awsVariants)},
		},
		{
			name:           "job that passed once is not flagged",
			runs:           jobRuns("flaky", awsVariants, unexplainedFailure, unexplainedFailure, unexplainedFailure, pass),
			minimumFailure: 3,
		},
		{
			name:           "job failing with tracked tests is left to test regressions",
			runs:           jobRuns("visible", awsVariants, repeat(trackedFailure, 5)...),
			minimumFailure: 3,
		},
		{
			name: "job with more tracked than unexplained failures is not flagged",
			runs: jobRuns("mostly-visible", awsVariants,
				unexplainedFailure, unexplainedFailure, unexplainedFailure,
				trackedFailure, trackedFailure, trackedFailure, trackedFailure),
			minimumFailure: 3,
		},
		{
			name:           "equal unexplained and tracked failures is not flagged",
			runs:           jobRuns("split", awsVariants, unexplainedFailure, unexplainedFailure, unexplainedFailure, trackedFailure, trackedFailure, trackedFailure),
			minimumFailure: 3,
		},
		{
			name:           "job with unexplained failures below the minimum is not flagged",
			runs:           concat(jobRuns("short", awsVariants, unexplainedFailure, unexplainedFailure), jobRuns("other", awsVariants, pass)),
			minimumFailure: 3,
		},
		{
			name:           "a short cell of unexplained failures is flagged once, as insufficient runs",
			runs:           jobRuns("short", awsVariants, unexplainedFailure, unexplainedFailure),
			minimumFailure: 3,
			wantKeys:       []string{cellKey(awsVariants)},
		},
		{
			name:           "zero minimum failure is treated as one",
			runs:           jobRuns("single-run", gcpVariants, unexplainedFailure),
			minimumFailure: 0,
			wantKeys:       []string{jobKey("single-run", gcpVariants)},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			findings := Evaluate(tt.runs, tt.minimumFailure, testDBGroupBy)
			assert.ElementsMatch(t, tt.wantKeys, keysOf(findings))
		})
	}
}

func keysOf(findings map[string]Finding) []string {
	keys := make([]string, 0, len(findings))
	for k := range findings {
		keys = append(keys, k)
	}
	return keys
}

func TestEvaluateFindingContents(t *testing.T) {
	runs := concat(
		jobRuns("broken", awsVariants, repeat(unexplainedFailure, 3)...),
		jobRuns("rare-b", gcpVariants, trackedFailure),
		jobRuns("rare-a", gcpVariants, unexplainedFailure),
	)
	findings := Evaluate(runs, 3, testDBGroupBy)

	job, ok := findings[jobKey("broken", awsVariants)]
	require.True(t, ok)
	assert.Equal(t, crtest.ExtremeRegression, job.ReportStatus)
	assert.Equal(t, crtest.JobCoverageComponent, job.Status.Component)
	assert.Equal(t, []string{crtest.JobCoverageUnexplainedFailures}, job.Status.Capabilities)
	assert.Equal(t, map[string]string{"Platform": "aws", "Network": "ovn"}, job.Status.Variants)
	assert.Equal(t, crtest.Count{TotalCount: 3}, job.Status.Count)
	assert.Equal(t, baseTime.Add(2*time.Hour), job.Status.LastFailure)
	assert.Contains(t, job.Explanation, "3 of 3 run(s)")
	assert.Contains(t, job.Status.TestName, "broken")

	cell, ok := findings[cellKey(gcpVariants)]
	require.True(t, ok)
	assert.Equal(t, crtest.SignificantRegression, cell.ReportStatus)
	assert.Equal(t, []string{crtest.JobCoverageInsufficientRuns}, cell.Status.Capabilities)
	assert.Equal(t, crtest.Count{TotalCount: 2}, cell.Status.Count)
	assert.Contains(t, cell.Explanation, "Jobs: rare-a, rare-b.")
}

func TestEvaluateFindingComponent(t *testing.T) {
	withOwner := func(variants map[string]string, owner string) map[string]string {
		owned := maps.Clone(variants)
		owned[componentVariant] = owner
		return owned
	}
	tests := []struct {
		name          string
		runs          []crstatus.JobCoverageRun
		key           string
		wantComponent string
	}{
		{
			name:          "unowned job goes to the catch-all component",
			runs:          jobRuns("broken", awsVariants, repeat(unexplainedFailure, 3)...),
			key:           jobKey("broken", awsVariants),
			wantComponent: crtest.JobCoverageComponent,
		},
		{
			name:          "owned job goes to its component",
			runs:          jobRuns("broken", withOwner(awsVariants, "Installer"), repeat(unexplainedFailure, 3)...),
			key:           jobKey("broken", awsVariants),
			wantComponent: "Installer",
		},
		{
			name: "cell whose jobs share an owner goes to it",
			runs: concat(
				jobRuns("rare-a", withOwner(gcpVariants, "Etcd"), unexplainedFailure),
				jobRuns("rare-b", withOwner(gcpVariants, "Etcd"), trackedFailure),
			),
			key:           cellKey(gcpVariants),
			wantComponent: "Etcd",
		},
		{
			name: "cell with mixed owners goes to the catch-all component",
			runs: concat(
				jobRuns("rare-a", withOwner(gcpVariants, "Etcd"), unexplainedFailure),
				jobRuns("rare-b", withOwner(gcpVariants, "Installer"), trackedFailure),
			),
			key:           cellKey(gcpVariants),
			wantComponent: crtest.JobCoverageComponent,
		},
		{
			name: "cell with an unowned job goes to the catch-all component",
			runs: concat(
				jobRuns("rare-a", withOwner(gcpVariants, "Etcd"), unexplainedFailure),
				jobRuns("rare-b", gcpVariants, trackedFailure),
			),
			key:           cellKey(gcpVariants),
			wantComponent: crtest.JobCoverageComponent,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			finding, ok := Evaluate(tt.runs, 3, testDBGroupBy)[tt.key]
			require.True(t, ok)
			assert.Equal(t, tt.wantComponent, finding.Status.Component)
		})
	}
}

func TestMatchesTestFilters(t *testing.T) {
	jobStatus := crstatus.TestStatus{
		TestID:       crtest.JobCoverageUnexplainedFailuresTestID("broken"),
		Capabilities: []string{crtest.JobCoverageUnexplainedFailures},
	}
	tests := []struct {
		name string
		opts reqopts.RequestOptions
		want bool
	}{
		{name: "no filters", want: true},
		{
			name: "matching capability filter, any case",
			opts: reqopts.RequestOptions{TestOptions: reqopts.TestOptions{TestFilters: reqopts.TestFilters{Capabilities: []string{"unexplainedfailures"}}}},
			want: true,
		},
		{
			name: "other capability filter",
			opts: reqopts.RequestOptions{TestOptions: reqopts.TestOptions{TestFilters: reqopts.TestFilters{Capabilities: []string{"Scaling"}}}},
		},
		{
			name: "matching test ID",
			opts: reqopts.RequestOptions{TestOptions: reqopts.TestOptions{TestIDOptions: []reqopts.TestIdentification{{TestID: jobStatus.TestID}}}},
			want: true,
		},
		{
			name: "other test ID",
			opts: reqopts.RequestOptions{TestOptions: reqopts.TestOptions{TestIDOptions: []reqopts.TestIdentification{{TestID: "openshift-tests:abc"}}}},
		},
		{
			name: "other requested capability",
			opts: reqopts.RequestOptions{TestOptions: reqopts.TestOptions{TestIDOptions: []reqopts.TestIdentification{{Capability: crtest.JobCoverageInsufficientRuns}}}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, matchesTestFilters(tt.opts, jobStatus))
		})
	}
}

func TestTestDetails(t *testing.T) {
	runs := concat(
		jobRuns("periodic-ci-broken-5.1", awsVariants, unexplainedFailure, unexplainedFailure),
		jobRuns("periodic-ci-neighbor-5.1", awsVariants, pass),
		jobRuns("periodic-ci-elsewhere-5.1", gcpVariants, trackedFailure),
	)
	awsCell := map[string]string{"Platform": "aws", "Network": "ovn"}

	t.Run("unexplained failures covers only the named job", func(t *testing.T) {
		testID := crtest.JobCoverageUnexplainedFailuresTestID("periodic-ci-broken-5.1")
		details := TestDetails(runs, testID, awsCell, testDBGroupBy)
		require.Len(t, details, 1)
		for _, summaries := range details {
			require.Len(t, summaries, 2)
			for _, s := range summaries {
				assert.Equal(t, crtest.KeyWithVariants{TestID: testID, Variants: awsCell}.Encode(), s.TestKeyStr)
				assert.Equal(t, 1, s.Stats.FailureCount)
				require.Len(t, s.JobRuns, 1)
			}
		}
	})

	t.Run("insufficient runs covers every job in the requested cell", func(t *testing.T) {
		details := TestDetails(runs, crtest.JobCoverageInsufficientRunsTestID(), awsCell, testDBGroupBy)
		total := 0
		passes := 0
		for _, summaries := range details {
			for _, s := range summaries {
				total++
				passes += s.Stats.SuccessCount
			}
		}
		assert.Equal(t, 3, total)
		assert.Equal(t, 1, passes)
	})

	t.Run("not a job coverage test", func(t *testing.T) {
		assert.Nil(t, TestDetails(runs, "openshift-tests:abc", awsCell, testDBGroupBy))
	})
}
