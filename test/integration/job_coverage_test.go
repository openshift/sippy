package integration

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/util/sets"

	componentreadiness "github.com/openshift/sippy/pkg/api/componentreadiness"
	"github.com/openshift/sippy/pkg/api/componentreadiness/dataprovider/postgres"
	crtype "github.com/openshift/sippy/pkg/apis/api/componentreport"
	"github.com/openshift/sippy/pkg/apis/api/componentreport/crstatus"
	"github.com/openshift/sippy/pkg/apis/api/componentreport/crtest"
	"github.com/openshift/sippy/pkg/apis/api/componentreport/reqopts"
	v1 "github.com/openshift/sippy/pkg/apis/sippyprocessing/v1"
	"github.com/openshift/sippy/pkg/db"
	"github.com/openshift/sippy/pkg/db/models"
	intutil "github.com/openshift/sippy/test/integration/util"
)

const (
	jobCoverageRelease = "4.18"
	statusPass         = 1
	statusFail         = 12
)

// jobCoverageSeed holds the fixtures shared by job coverage integration tests.
type jobCoverageSeed struct {
	dbc       *db.DB
	now       time.Time
	vcAWS     models.VariantCombination
	vcGCP     models.VariantCombination
	suite     models.Suite
	ownedTest models.Test
}

func seedJobCoverage(t *testing.T) jobCoverageSeed {
	t.Helper()
	dbc := crTestDB(t)
	s := jobCoverageSeed{
		dbc: dbc,
		now: time.Now().UTC(),
		vcAWS: createVariantCombination(t, dbc, []string{
			"Platform:aws", "Network:ovn", "JobTier:standard",
		}),
		vcGCP: createVariantCombination(t, dbc, []string{
			"Platform:gcp", "Network:ovn", "JobTier:standard",
		}),
		suite: intutil.CreateSuite(t, dbc, "openshift-tests"),
	}
	s.ownedTest = intutil.CreateTest(t, dbc, "[sig-network] owned test")
	createTestOwnership(t, dbc, s.ownedTest.ID, &s.suite.ID, "owned", "Networking", []string{"Routing"})
	return s
}

// job creates a job and returns a function that adds a run to it, optionally with test results.
func (s jobCoverageSeed) job(t *testing.T, name string, vc models.VariantCombination) func(
	ago time.Duration, result v1.JobOverallResult, opts ...intutil.ProwJobRunOption) models.ProwJobRun {
	t.Helper()
	job := createProwJobWithVC(t, s.dbc, name, jobCoverageRelease, vc)
	return func(ago time.Duration, result v1.JobOverallResult, opts ...intutil.ProwJobRunOption) models.ProwJobRun {
		t.Helper()
		return intutil.CreateProwJobRun(t, s.dbc, job.ID, jobCoverageRelease, s.now.Add(-ago),
			result == v1.JobSucceeded, result, opts...)
	}
}

func (s jobCoverageSeed) testResult(t *testing.T, run models.ProwJobRun, test models.Test, status int, opts ...intutil.ProwJobRunTestOption) {
	t.Helper()
	intutil.CreateProwJobRunTest(t, s.dbc, run.ID, run.ProwJobID, test.ID, jobCoverageRelease, run.Timestamp, status, opts...)
}

func (s jobCoverageSeed) reqOptions(lifecycles ...string) reqopts.RequestOptions {
	return reqopts.RequestOptions{
		ReleaseOptions: reqopts.ReleaseOptions{SampleRelease: reqopts.Release{
			Name:  jobCoverageRelease,
			Start: s.now.Add(-7 * 24 * time.Hour),
			End:   s.now.Add(time.Hour),
		}},
		AnalysisOptions: reqopts.AnalysisOptions{VariantOption: reqopts.Variants{
			DBGroupBy:       sets.New("Platform", "Network"),
			IncludeVariants: map[string][]string{"JobTier": {"standard"}},
		}},
		TestOptions: reqopts.TestOptions{TestFilters: reqopts.TestFilters{Lifecycles: lifecycles}},
	}
}

func runsByJob(runs []crstatus.JobCoverageRun) map[string][]crstatus.JobCoverageRun {
	byJob := map[string][]crstatus.JobCoverageRun{}
	for _, run := range runs {
		byJob[run.ProwJobName] = append(byJob[run.ProwJobName], run)
	}
	return byJob
}

func TestQueryJobCoverageRunsClassifiesFailures(t *testing.T) {
	s := seedJobCoverage(t)
	dbc := s.dbc
	day := 24 * time.Hour

	unownedTest := intutil.CreateTest(t, dbc, "Run multi-stage step test")
	obsoleteTest := intutil.CreateTest(t, dbc, "[sig-network] obsolete test")
	obsolete := createTestOwnership(t, dbc, obsoleteTest.ID, &s.suite.ID, "obsolete", "Networking", nil)
	require.NoError(t, dbc.DB.Model(&obsolete).Update("staff_approved_obsolete", true).Error)
	otherSuite := intutil.CreateSuite(t, dbc, "other-suite")

	run := s.job(t, "job-passed", s.vcAWS)(day, v1.JobSucceeded, intutil.WithURL("https://prow/passed"))
	s.testResult(t, run, s.ownedTest, statusPass, intutil.WithSuiteID(s.suite.ID))

	run = s.job(t, "job-tracked-failure", s.vcAWS)(day, v1.JobTestFailure)
	s.testResult(t, run, s.ownedTest, statusFail, intutil.WithSuiteID(s.suite.ID))

	run = s.job(t, "job-unowned-failure", s.vcAWS)(day, v1.JobTestFailure)
	s.testResult(t, run, unownedTest, statusFail)
	// A tracked test that passed does not explain the run's failure.
	s.testResult(t, run, s.ownedTest, statusPass, intutil.WithSuiteID(s.suite.ID))

	run = s.job(t, "job-obsolete-failure", s.vcAWS)(day, v1.JobTestFailure)
	s.testResult(t, run, obsoleteTest, statusFail, intutil.WithSuiteID(s.suite.ID))

	run = s.job(t, "job-other-suite-failure", s.vcAWS)(day, v1.JobTestFailure)
	s.testResult(t, run, s.ownedTest, statusFail, intutil.WithSuiteID(otherSuite.ID))

	run = s.job(t, "job-informing-failure", s.vcAWS)(day, v1.JobTestFailure)
	s.testResult(t, run, s.ownedTest, statusFail, intutil.WithSuiteID(s.suite.ID), intutil.WithLifecycle("informing"))

	disruptionTest := intutil.CreateTest(t, dbc, "[sig-network] disruption/ingress-to-console connection")
	createTestOwnership(t, dbc, disruptionTest.ID, &s.suite.ID, "disruption", "Networking", []string{"Disruption"})
	run = s.job(t, "job-disruption-failure", s.vcAWS)(day, v1.JobTestFailure)
	s.testResult(t, run, disruptionTest, statusFail, intutil.WithSuiteID(s.suite.ID))

	// An internal infrastructure failure ('n') with no test results at all.
	s.job(t, "job-no-results", s.vcGCP)(day, v1.JobInternalInfrastructureFailure)

	provider := postgres.NewPostgresProvider(dbc, nil)

	t.Run("blocking lifecycle filter", func(t *testing.T) {
		runs, err := provider.QueryJobCoverageRuns(context.Background(), s.reqOptions("blocking"))
		require.NoError(t, err)
		byJob := runsByJob(runs)

		want := map[string]struct{ passed, tracked bool }{
			"job-passed":              {passed: true},
			"job-tracked-failure":     {tracked: true},
			"job-unowned-failure":     {},
			"job-obsolete-failure":    {},
			"job-other-suite-failure": {},
			"job-informing-failure":   {},
			"job-disruption-failure":  {tracked: true},
			"job-no-results":          {},
		}
		require.Len(t, byJob, len(want))
		for job, w := range want {
			require.Len(t, byJob[job], 1, job)
			assert.Equal(t, w.passed, byJob[job][0].Passed, "%s passed", job)
			assert.Equal(t, w.tracked, byJob[job][0].HasTrackedFailure, "%s has tracked failure", job)
		}

		passed := byJob["job-passed"][0]
		assert.Equal(t, "https://prow/passed", passed.ProwJobURL)
		assert.Equal(t, "aws", passed.JobVariants["Platform"])
		assert.Equal(t, "standard", passed.JobVariants["JobTier"])
		assert.NotEmpty(t, passed.ProwJobRunID)
	})

	t.Run("disruption tests are not tracked when disruption is ignored", func(t *testing.T) {
		opts := s.reqOptions("blocking")
		opts.AdvancedOption.IgnoreDisruption = true
		runs, err := provider.QueryJobCoverageRuns(context.Background(), opts)
		require.NoError(t, err)
		byJob := runsByJob(runs)
		require.Len(t, byJob["job-disruption-failure"], 1)
		assert.False(t, byJob["job-disruption-failure"][0].HasTrackedFailure)
		require.Len(t, byJob["job-tracked-failure"], 1)
		assert.True(t, byJob["job-tracked-failure"][0].HasTrackedFailure, "other tracked tests still count")
	})

	t.Run("no lifecycle filter counts any lifecycle", func(t *testing.T) {
		runs, err := provider.QueryJobCoverageRuns(context.Background(), s.reqOptions())
		require.NoError(t, err)
		byJob := runsByJob(runs)
		require.Len(t, byJob["job-informing-failure"], 1)
		assert.True(t, byJob["job-informing-failure"][0].HasTrackedFailure)
	})
}

func TestQueryJobCoverageRunsSelectsRuns(t *testing.T) {
	s := seedJobCoverage(t)
	dbc := s.dbc
	day := 24 * time.Hour

	addRun := s.job(t, "job-standard", s.vcAWS)
	addRun(day, v1.JobTestFailure)
	addRun(2*day, v1.JobAborted)
	addRun(3*day, v1.JobRunning)
	addRun(4*day, v1.JobTestFailure, intutil.WithLabels("InfraFailure"))
	addRun(4*day, v1.JobTestFailure, intutil.WithLabels("SomeOtherLabel"))
	addRun(10*day, v1.JobTestFailure) // before the sample window

	vcCandidate := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn", "JobTier:candidate"})
	s.job(t, "job-candidate", vcCandidate)(day, v1.JobTestFailure)

	otherRelease := createProwJobWithVC(t, dbc, "job-other-release", "4.17", s.vcAWS)
	intutil.CreateProwJobRun(t, dbc, otherRelease.ID, "4.17", s.now.Add(-day), false, v1.JobTestFailure)

	provider := postgres.NewPostgresProvider(dbc, nil)

	t.Run("only completed, non-infra runs of matching jobs in the window", func(t *testing.T) {
		runs, err := provider.QueryJobCoverageRuns(context.Background(), s.reqOptions("blocking"))
		require.NoError(t, err)
		byJob := runsByJob(runs)
		assert.Equal(t, []string{"job-standard"}, keys(byJob))
		assert.Len(t, byJob["job-standard"], 2, "the in-window failure and the run with a non-infra label")
	})

	t.Run("a single test's requested variants narrow the runs", func(t *testing.T) {
		s.job(t, "job-gcp", s.vcGCP)(day, v1.JobTestFailure)
		opts := s.reqOptions("blocking")
		opts.TestIDOptions = []reqopts.TestIdentification{{
			TestID:            crtest.JobCoverageInsufficientRunsTestID(),
			RequestedVariants: map[string]string{"Platform": "gcp", "Network": "ovn"},
		}}
		runs, err := provider.QueryJobCoverageRuns(context.Background(), opts)
		require.NoError(t, err)
		assert.Equal(t, []string{"job-gcp"}, keys(runsByJob(runs)))
	})

	t.Run("pull request samples are not job coverage questions", func(t *testing.T) {
		opts := s.reqOptions("blocking")
		opts.SampleRelease.PullRequestOptions = &reqopts.PullRequest{Org: "openshift", Repo: "origin", PRNumber: "1"}
		runs, err := provider.QueryJobCoverageRuns(context.Background(), opts)
		require.NoError(t, err)
		assert.Empty(t, runs)
	})
}

func keys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// TestJobCoverageReportAndDrilldown runs the whole feature through the report generator: a job failing
// without tracked failures and a cell with too few runs both appear under Test Framework, a job with an
// owning component appears under it instead, a healthy job in the broken job's cell does not hide it, and
// the drill-down agrees with the report.
func TestJobCoverageReportAndDrilldown(t *testing.T) {
	s := seedJobCoverage(t)
	hour := time.Hour

	addBroken := s.job(t, "periodic-ci-broken-deploy", s.vcAWS)
	for i := range 3 {
		addBroken(time.Duration(i+1)*hour, v1.JobInternalInfrastructureFailure)
	}
	s.job(t, "periodic-ci-healthy-neighbor", s.vcAWS)(hour, v1.JobSucceeded)
	s.job(t, "periodic-ci-rare", s.vcGCP)(hour, v1.JobTestFailure)
	vcOwned := createVariantCombination(t, s.dbc, []string{
		"Platform:azure", "Network:ovn", "JobTier:standard", "Component:Installer", "Capability:SovereignInstall",
	})
	addOwned := s.job(t, "periodic-ci-owned-install", vcOwned)
	for i := range 3 {
		addOwned(time.Duration(i+1)*hour, v1.JobInstallFailure)
	}

	opts := s.reqOptions("blocking")
	opts.BaseRelease = reqopts.Release{Name: "4.17", Start: s.now.AddDate(0, 0, -60), End: s.now.AddDate(0, 0, -30)}
	opts.VariantOption.ColumnGroupBy = sets.New("Platform")
	opts.AdvancedOption = reqopts.Advanced{MinimumFailure: 3, Confidence: 95}
	opts.JobCoverage = true
	provider := postgres.NewPostgresProvider(s.dbc, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	generator := componentreadiness.NewComponentReportGenerator(provider, opts, s.dbc, nil, "")
	report, errs := generator.GenerateReport(ctx)
	require.Empty(t, errs)

	byTestID := map[string]crtype.ReportTestSummary{}
	for _, row := range report.Rows {
		for _, col := range row.Columns {
			for _, test := range col.RegressedTests {
				byTestID[test.TestID] = test
			}
		}
	}
	brokenID := crtest.JobCoverageUnexplainedFailuresTestID("periodic-ci-broken-deploy")
	require.Contains(t, byTestID, brokenID)
	broken := byTestID[brokenID]
	assert.Equal(t, crtest.JobCoverageComponent, broken.Component)
	assert.Equal(t, crtest.ExtremeRegression, broken.ReportStatus)
	assert.Equal(t, crtest.JobCoverage, broken.Comparison)
	assert.Nil(t, broken.BaseStats)
	assert.Equal(t, 3, broken.SampleStats.Total())

	require.Contains(t, byTestID, crtest.JobCoverageInsufficientRunsTestID())
	rare := byTestID[crtest.JobCoverageInsufficientRunsTestID()]
	assert.Equal(t, crtest.SignificantRegression, rare.ReportStatus)
	assert.Equal(t, map[string]string{"Platform": "gcp", "Network": "ovn"}, rare.Variants)
	ownedID := crtest.JobCoverageUnexplainedFailuresTestID("periodic-ci-owned-install")
	require.Contains(t, byTestID, ownedID)
	assert.Equal(t, "Installer", byTestID[ownedID].Component, "routed to the job's owning component")
	assert.Equal(t, crtest.JobCoverageUnexplainedFailures, byTestID[ownedID].Capability)
	assert.Len(t, byTestID, 3, "nothing else is flagged")

	t.Run("disabled view gets no job coverage rows", func(t *testing.T) {
		disabled := opts
		disabled.JobCoverage = false
		disabledGenerator := componentreadiness.NewComponentReportGenerator(provider, disabled, s.dbc, nil, "")
		report, errs := disabledGenerator.GenerateReport(ctx)
		require.Empty(t, errs)
		for _, row := range report.Rows {
			assert.NotEqual(t, crtest.JobCoverageComponent, row.Component)
		}
	})

	t.Run("drill-down agrees with the report", func(t *testing.T) {
		detailsOpts := opts
		detailsOpts.TestIDOptions = []reqopts.TestIdentification{{
			Component:         crtest.JobCoverageComponent,
			Capability:        crtest.JobCoverageUnexplainedFailures,
			TestID:            brokenID,
			RequestedVariants: map[string]string{"Platform": "aws", "Network": "ovn"},
		}}
		detailsGenerator := componentreadiness.NewComponentReportGenerator(provider, detailsOpts, s.dbc, nil, "")
		details, errs := detailsGenerator.GenerateTestDetailsReport(ctx)
		require.Empty(t, errs)
		require.Len(t, details.Analyses, 1)
		analysis := details.Analyses[0]
		assert.Equal(t, crtest.ExtremeRegression, analysis.ReportStatus)
		assert.Equal(t, crtest.JobCoverage, analysis.Comparison)
		assert.Nil(t, analysis.BaseStats)
		assert.Equal(t, 3, analysis.SampleStats.Total())
		require.Len(t, analysis.JobStats, 1, "only the broken job, not its healthy neighbor")
		assert.Len(t, analysis.JobStats[0].SampleJobRunStats, 3)
	})
}
