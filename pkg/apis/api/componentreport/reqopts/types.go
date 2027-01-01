package reqopts

import (
	"time"

	"github.com/openshift/sippy/pkg/apis/cache"
	"k8s.io/apimachinery/pkg/util/sets"
)

// These types represent report options requested by the user,
// which need to be serialized as part of caching the report results.

const (
	DataSourceBigQuery = "bigquery"
	DataSourcePostgres = "postgres"
)

// RequestOptions is a struct packaging all the options for a CR request.
type RequestOptions struct {
	ReleaseOptions        `yaml:",inline"`
	AnalysisOptions       `yaml:",inline"`
	CacheOptions          `yaml:",inline"`
	TestOptions           `yaml:",inline"`
	JobRunOptions         `yaml:",inline"`
	ReportContentOptions  `yaml:",inline"`
	ViewDataSourceOptions `yaml:",inline"`
}

// ReleaseOptions identifies the releases and time windows compared by a report.
type ReleaseOptions struct {
	BaseRelease   Release
	SampleRelease Release
}

// AnalysisOptions configures report grouping and regression analysis.
type AnalysisOptions struct {
	VariantOption  Variants
	AdvancedOption Advanced
	// JobCoverage enables job coverage findings (see crview.JobCoverage) for the sample window.
	JobCoverage bool `json:"job_coverage,omitempty" yaml:"job_coverage,omitempty"`
}

// CacheOptions controls report caching behavior.
type CacheOptions struct {
	CacheOption cache.RequestOptions
}

// TestOptions limits the tests returned and analyzed by a report.
type TestOptions struct {
	TestFilters
	TestIDOptions []TestIdentification
}

// JobRunOptions configures job-run detail retrieval for a report.
type JobRunOptions struct {
	// SkipGABaseJobRuns omits PostgreSQL GA base run details for internal
	// consumers that need only snapshot statistics. Sample runs remain available.
	SkipGABaseJobRuns bool `json:"-" yaml:"-"`
	// SpotCheckJobSamples defines resolved sample windows for spot-check job analysis.
	// Each entry specifies a tier name, time window, and variant filters to select jobs.
	SpotCheckJobSamples []SpotCheckJobSampleOpts `json:"spot_check_job_samples,omitempty" yaml:"spot_check_job_samples,omitempty"`
}

// ReportContentOptions selects the portions of a report returned to a caller.
type ReportContentOptions struct {
	IncludeAllTests bool `json:"include_all_tests,omitempty"`
}

// ViewDataSourceOptions records the named view and optional backend for a report.
type ViewDataSourceOptions struct {
	// ViewName is the name of the view used for this request, if any.
	// When generating test details URLs, if a view is present, we include just the view parameter
	// plus test-specific overrides, rather than expanding all view parameters into the URL.
	ViewName string `json:"view_name,omitempty" yaml:"view_name,omitempty"`
	// DataSource optionally overrides the backend used for CR test queries.
	// DataSourceBigQuery and DataSourcePostgres explicitly select the
	// corresponding backend.
	DataSource string `json:"data_source,omitempty" yaml:"data_source,omitempty"`
}

// PullRequest specifies a specific pull request to use as the
// basis or (more often) sample for the report.
type PullRequest struct {
	Org      string
	Repo     string
	PRNumber string
}

// Payload specifies a specific payload tag to use as the
// sample for the report. This is only used for sample, not basis.
type Payload struct {
	Tags []string
}

type Release struct {
	Name               string       `json:"release" yaml:"release"`
	PullRequestOptions *PullRequest `json:"pull_request_options,omitempty" yaml:"pull_request_options,omitempty"`
	PayloadOptions     *Payload     `json:"payload_options,omitempty" yaml:"payload_options,omitempty"`
	Start              time.Time    `json:"start,omitempty" yaml:"start,omitempty"`
	End                time.Time    `json:"end,omitempty" yaml:"end,omitempty"`
}

// RelativeRelease is an unfortunate necessity for views where we do not have
// a fixed time, rather a relative time to now/ga. It is translated to the above normal struct before use.
//
// When returned in the API, it should include the concrete start/end calculated from relative
// for the point in time when the request was made. This is used in the UI to pre-populate the
// date picks to transition from view based to custom reporting.
type RelativeRelease struct {
	Release `json:",inline" yaml:",inline"` //nolint:revive
	// inline is a known option
	RelativeStart string `json:"relative_start,omitempty" yaml:"relative_start,omitempty"`
	RelativeEnd   string `json:"relative_end,omitempty" yaml:"relative_end,omitempty"`
}

// TestFilters are query filters on attributes of the tests themselves, as opposed to the jobs they run in
type TestFilters struct {
	Capabilities []string `json:"capabilities,omitempty" yaml:"capabilities,omitempty"`
	Lifecycles   []string `json:"lifecycles,omitempty" yaml:"lifecycles,omitempty"`
}

// TestIdentification handles options used in the test details report when we focus in
// on a specific test and variants combo, typically because it is or was regressed.
// BaseOverrideRelease is the counterpart to Advanced.IncludeMultiReleaseAnalysis
// When multi release analysis is enabled we 'fallback' to the release that has the highest
// threshold for indicating a regression.  If a release prior to the selected BaseRelease has a
// higher standard it will be set as the BaseOverrideRelease to be included in the TestDetails analysis
type TestIdentification struct {
	Component  string `json:"component,omitempty" yaml:"component,omitempty"`
	Capability string `json:"capability,omitempty" yaml:"capability,omitempty"`
	// TestID is a unique identification for the test defined in the DB.
	// It matches the test_id in the bigquery ci_analysis_us.junit table.
	TestID string `json:"test_id,omitempty" yaml:"test_id,omitempty"`
	// RequestedVariants are used for filtering the test details view down to a specific set.
	RequestedVariants map[string]string `json:"requested_variants,omitempty" yaml:"requested_variants,omitempty"`
	// BaseOverrideRelease is used when we're requesting a test details report for both the base release, and a fallback override that had a better pass rate.
	BaseOverrideRelease string `json:"base_override_release,omitempty" yaml:"base_override_release,omitempty"`
}

func AnyAreBaseOverrides(opts []TestIdentification) bool {
	for _, tid := range opts {
		if tid.BaseOverrideRelease != "" {
			return true
		}
	}
	return false
}

type Variants struct {
	ColumnGroupBy       sets.Set[string]    `json:"column_group_by" yaml:"column_group_by"`
	DBGroupBy           sets.Set[string]    `json:"db_group_by" yaml:"db_group_by"`
	IncludeVariants     map[string][]string `json:"include_variants" yaml:"include_variants"`
	CompareVariants     map[string][]string `json:"compare_variants,omitempty" yaml:"compare_variants,omitempty"`
	VariantCrossCompare []string            `json:"variant_cross_compare,omitempty" yaml:"variant_cross_compare,omitempty"`
}

type Advanced struct {
	MinimumFailure              int  `json:"minimum_failure" yaml:"minimum_failure"`
	Confidence                  int  `json:"confidence" yaml:"confidence"`
	PityFactor                  int  `json:"pity_factor" yaml:"pity_factor"`
	PassRateRequiredNewTests    int  `json:"pass_rate_required_new_tests" yaml:"pass_rate_required_new_tests"`
	PassRateRequiredAllTests    int  `json:"pass_rate_required_all_tests" yaml:"pass_rate_required_all_tests"`
	IgnoreMissing               bool `json:"ignore_missing" yaml:"ignore_missing"`
	IgnoreDisruption            bool `json:"ignore_disruption" yaml:"ignore_disruption"`
	FlakeAsFailure              bool `json:"flake_as_failure" yaml:"flake_as_failure"`
	IncludeMultiReleaseAnalysis bool `json:"include_multi_release_analysis" yaml:"include_multi_release_analysis"`
	// KeyTestNames contains test names that, when they fail in a job, cause all other test failures
	// in that job to be excluded from regression analysis. This is used to filter out mass failures
	// caused by fundamental infrastructure issues (e.g., install failures, upgrade failures).
	// When multiple key tests fail in the same job, only the highest priority (earliest in list) test is included.
	KeyTestNames []string `json:"key_test_names,omitempty" yaml:"key_test_names,omitempty"`
}

// SpotCheckJobSampleOpts is a resolved spot-check sample entry with absolute times.
type SpotCheckJobSampleOpts struct {
	Name            string                          `json:"name"`
	Release         `json:",inline" yaml:",inline"` //nolint:revive
	IncludeVariants map[string][]string             `json:"include_variants,omitempty" yaml:"include_variants,omitempty"`
}
