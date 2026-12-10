package integration

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/openshift/sippy/pkg/api/componentreadiness/dataprovider/postgres"
	"github.com/openshift/sippy/pkg/apis/api/componentreport/crstatus"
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
		SampleRelease: reqopts.Release{
			Name:  jobCoverageRelease,
			Start: s.now.Add(-7 * 24 * time.Hour),
			End:   s.now.Add(time.Hour),
		},
		VariantOption: reqopts.Variants{
			DBGroupBy:       sets.New("Platform", "Network"),
			IncludeVariants: map[string][]string{"JobTier": {"standard"}},
		},
		TestFilters: reqopts.TestFilters{Lifecycles: lifecycles},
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
