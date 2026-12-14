package dataprovider

import (
	"context"
	"time"

	"github.com/openshift/sippy/pkg/apis/api/componentreport/crstatus"
	"github.com/openshift/sippy/pkg/apis/api/componentreport/crtest"
	"github.com/openshift/sippy/pkg/apis/api/componentreport/reqopts"
	"github.com/openshift/sippy/pkg/apis/cache"
	v1 "github.com/openshift/sippy/pkg/apis/sippy/v1"
)

// TestStatusQuerier fetches aggregated test pass/fail counts.
type TestStatusQuerier interface {
	// QueryBaseTestStatus returns test status for the basis release.
	QueryBaseTestStatus(ctx context.Context, reqOptions reqopts.RequestOptions) (map[string]crstatus.TestStatus, []error)

	// QueryTestStatus returns both base and sample test status.
	// Providers may execute this as a single optimized query or by
	// delegating to QueryBaseTestStatus and a provider-internal sample query.
	QueryTestStatus(ctx context.Context, reqOptions reqopts.RequestOptions) (baseStatus, sampleStatus map[string]crstatus.TestStatus, errs []error)
}

// TestDetailsQuerier fetches per-job test breakdowns used for test details reports.
type TestDetailsQuerier interface {
	QueryBaseJobRunTestStatus(ctx context.Context, reqOptions reqopts.RequestOptions) (map[string][]crstatus.TestDetailsSummary, []error)

	QuerySampleJobRunTestStatus(ctx context.Context, reqOptions reqopts.RequestOptions,
		includeVariants map[string][]string,
		start, end time.Time) (map[string][]crstatus.TestDetailsSummary, []error)
}

// MetadataQuerier fetches reference data used to configure and parameterize reports.
type MetadataQuerier interface {
	// QueryJobVariants returns all variant names and their possible values.
	QueryJobVariants(ctx context.Context, reqOptions reqopts.RequestOptions) (crtest.JobVariants, []error)

	// QueryReleaseDates returns the time ranges for each known release.
	QueryReleaseDates(ctx context.Context, reqOptions reqopts.RequestOptions) ([]crtest.ReleaseTimeRange, []error)

	// QueryReleases returns known release configurations.
	QueryReleases(ctx context.Context) ([]v1.Release, error)

	// QueryUniqueVariantValues returns distinct values for a variant column
	// from the past 60 days.
	QueryUniqueVariantValues(ctx context.Context, reqOptions reqopts.RequestOptions, field string, nested bool) ([]string, error)
}

// JobQuerier fetches job-level data for the view-jobs and diagnose endpoints.
type JobQuerier interface {
	// QueryJobRuns returns pass/fail statistics per job for a release in a time window.
	QueryJobRuns(ctx context.Context, reqOptions reqopts.RequestOptions,
		release string, start, end time.Time) (map[string]JobRunStats, error)

	// QueryJobVariantValues returns variant key/value pairs for the given jobs.
	QueryJobVariantValues(ctx context.Context, reqOptions reqopts.RequestOptions, jobNames []string,
		variantKeys []string) (map[string]map[string]string, error)

	// LookupJobVariants returns all variant key/value pairs for a single job.
	LookupJobVariants(ctx context.Context, reqOptions reqopts.RequestOptions, jobName string) (map[string]string, error)
}

// SpotCheckQuerier fetches test status for spot-check jobs using the
// [sig-sippy] openshift-tests should work synthetic test.
type SpotCheckQuerier interface {
	// QuerySpotCheckTestStatus queries the synthetic openshift-tests test for
	// spot-check jobs, returning results keyed by synthetic test IDs with
	// component/capability derived from job variants.
	QuerySpotCheckTestStatus(ctx context.Context, reqOptions reqopts.RequestOptions,
		sampleName string, includeVariants map[string][]string,
		start, end time.Time) (map[string]crstatus.TestStatus, error)

	// QuerySpotCheckTestDetails returns per-job-run test details for spot-check
	// jobs, used for the test details drill-down page.
	QuerySpotCheckTestDetails(ctx context.Context, reqOptions reqopts.RequestOptions,
		syntheticTestID string,
		includeVariants map[string][]string,
		requestedVariants map[string]string,
		start, end time.Time) (map[string][]crstatus.TestDetailsSummary, error)
}

// JobCoverageQuerier fetches the job runs behind job coverage findings: jobs and variant combinations a
// view appears to cover that cannot produce a regression.
type JobCoverageQuerier interface {
	// QueryJobCoverageRuns returns every completed run in the sample window for jobs matching the
	// request's sample-side variants, and whether each run failed a test Component Readiness tracks.
	QueryJobCoverageRuns(ctx context.Context, reqOptions reqopts.RequestOptions) ([]crstatus.JobCoverageRun, error)
}

// DataProvider combines all query capabilities needed by Component Readiness.
type DataProvider interface {
	TestStatusQuerier
	TestDetailsQuerier
	MetadataQuerier
	JobQuerier
	SpotCheckQuerier
	JobCoverageQuerier

	// Cache returns the cache implementation for storing/retrieving computed results.
	Cache() cache.Cache
}

// JobRunStats contains pass/fail statistics for a single concrete job name.
// Defined here so both the interface and implementations share the same type.
type JobRunStats struct {
	JobName        string  `json:"job_name"`
	TotalRuns      int     `json:"total_runs"`
	SuccessfulRuns int     `json:"successful_runs"`
	PassRate       float64 `json:"pass_rate"`
}
