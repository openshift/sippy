package componentreadiness

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	fet "github.com/glycerine/golang-fisher-exact"
	"github.com/openshift/sippy/pkg/apis/api/componentreport/crstatus"
	"github.com/openshift/sippy/pkg/apis/api/componentreport/crtest"
	"github.com/openshift/sippy/pkg/apis/api/componentreport/reqopts"
	"github.com/openshift/sippy/pkg/apis/api/componentreport/testdetails"
	"github.com/openshift/sippy/pkg/db"
	"github.com/openshift/sippy/pkg/util"
	"github.com/sirupsen/logrus"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"

	"github.com/openshift/sippy/pkg/api"
	"github.com/openshift/sippy/pkg/api/componentreadiness/dataprovider"
	"github.com/openshift/sippy/pkg/api/componentreadiness/utils"
	v1 "github.com/openshift/sippy/pkg/apis/sippy/v1"
)

const (
	// multiTestStatusQueryRetries allows BigQuery-derived test status data to settle
	// before cache priming gives up on a partial response.
	multiTestStatusQueryRetries = 4
)

// defaultMultiTestStatusQueryBackoff defines the 1m, 2m, 4m, and 8m waits between five status queries.
func defaultMultiTestStatusQueryBackoff() wait.Backoff {
	return wait.Backoff{
		Steps:    multiTestStatusQueryRetries + 1,
		Duration: time.Minute,
		Factor:   2,
	}
}

func GetTestDetails(ctx context.Context, provider dataprovider.DataProvider, dbc *db.DB, reqOptions reqopts.RequestOptions, releases []v1.Release, baseURL string) (testdetails.Report, []error) {
	generator := NewComponentReportGenerator(provider, reqOptions, dbc, releases, baseURL)

	var report testdetails.Report
	var errs []error
	if os.Getenv("DEV_MODE") == "1" {
		report, errs = generator.GenerateTestDetailsReport(ctx)
	} else {
		report, errs = api.GetDataFromCacheOrGenerate[testdetails.Report](
			ctx,
			generator.getCache(),
			generator.ReqOptions.CacheOption,
			api.NewCacheSpec(generator.GetCacheKey(), TestDetailsReportCacheKeyPrefix, nil),
			generator.GenerateTestDetailsReport,
			testdetails.Report{})
	}
	if len(errs) > 0 {
		return report, errs
	}

	// Post-analysis runs on both paths so fresh database state such as triage is reflected.
	err := generator.PostAnalysisTestDetails(ctx, &report)
	if err != nil {
		return report, []error{err}
	}

	return report, []error{}
}

// PostAnalysisTestDetails runs the PostAnalysis method for all middleware on this test details report.
// This is done outside the caching mechanism so we can load fresh data from our db (which is fast and cheap),
// and inject it into an expensive / slow report without recalculating everything.
func (c *ComponentReportGenerator) PostAnalysisTestDetails(ctx context.Context, report *testdetails.Report) error {

	// Give middleware their chance to adjust the result
	testKey := crtest.Identification{
		RowIdentification:    report.RowIdentification,
		ColumnIdentification: report.ColumnIdentification,
	}
	for i := range report.Analyses {
		if err := c.middlewares.PostAnalysis(ctx, testKey, &report.Analyses[i].TestComparison); err != nil {
			return err
		}
	}

	return nil
}

// GenerateTestDetailsReport is the main function to generate a test details report for a request, if we miss the cache.
func (c *ComponentReportGenerator) GenerateTestDetailsReport(ctx context.Context) (testdetails.Report, []error) {
	// This function is called from the API, and we assume only one TestIDOptions entry in that case.
	testIDOptions := c.ReqOptions.TestIDOptions[0]
	if err := validateTestDetailsIdentification(testIDOptions, c.ReqOptions.VariantOption.DBGroupBy); err != nil {
		return testdetails.Report{}, []error{err}
	}
	// load all pass/fails for specific jobs, both sample, basis, and override basis if requested
	statuses, errs := c.getJobRunTestStatus(ctx)
	if len(errs) > 0 {
		return testdetails.Report{}, errs
	}

	reports, errs := c.generateTestDetailsReportsFromStatuses(ctx, statuses, []reqopts.TestIdentification{testIDOptions}, true, true)
	if len(errs) > 0 {
		return testdetails.Report{}, errs
	}
	return reports[0], nil
}

// GenerateTestDetailsReportMultiTest generates reports for several test and variant keys
// from one status fetch. It is used by cache priming to retain batched database work.
func (c *ComponentReportGenerator) GenerateTestDetailsReportMultiTest(ctx context.Context) ([]testdetails.Report, []error) {
	var validationErrs []error
	for _, testIDOption := range c.ReqOptions.TestIDOptions {
		if err := validateTestDetailsIdentification(testIDOption, c.ReqOptions.VariantOption.DBGroupBy); err != nil {
			validationErrs = append(validationErrs, err)
		}
	}
	if len(validationErrs) > 0 {
		return []testdetails.Report{}, validationErrs
	}
	if collidingKeys := collidingTestDetailsStatusKeys(c.ReqOptions.TestIDOptions, c.ReqOptions.VariantOption.DBGroupBy); collidingKeys.Len() > 0 {
		return c.generateTestDetailsReportsForCollidingKeys(ctx, collidingKeys)
	}

	statuses, errs := c.getCompleteMultiTestJobRunStatuses(ctx)
	if len(errs) > 0 {
		return []testdetails.Report{}, errs
	}

	return c.generateTestDetailsReportsFromStatuses(ctx, statuses, c.ReqOptions.TestIDOptions, false, false)
}

// generateTestDetailsReportsForCollidingKeys isolates requests that share provider keys while batching the remaining requests.
func (c *ComponentReportGenerator) generateTestDetailsReportsForCollidingKeys(ctx context.Context, collidingKeys sets.Set[string]) ([]testdetails.Report, []error) {
	reports := make([]testdetails.Report, 0, len(c.ReqOptions.TestIDOptions))
	var errs []error
	batchOptions := c.ReqOptions
	batchOptions.TestIDOptions = nil
	for _, testIDOption := range c.ReqOptions.TestIDOptions {
		if !collidingKeys.Has(testDetailsStatusKey(testIDOption, c.ReqOptions.VariantOption.DBGroupBy).Encode()) {
			batchOptions.TestIDOptions = append(batchOptions.TestIDOptions, testIDOption)
		}
	}
	var batchGenerator ComponentReportGenerator
	var batchStatusesByKey map[string]crstatus.TestJobRunStatuses
	var batchErrs []error
	if len(batchOptions.TestIDOptions) > 0 {
		batchGenerator = NewComponentReportGenerator(c.dataProvider, batchOptions, c.dbc, c.releaseConfigs, c.baseURL)
		batchGenerator.jobRunTestStatusFetcher = c.jobRunTestStatusFetcher
		batchGenerator.multiTestStatusBackoff = c.multiTestStatusBackoff
		var batchStatuses crstatus.TestJobRunStatuses
		batchStatuses, batchErrs = batchGenerator.getCompleteMultiTestJobRunStatuses(ctx)
		batchStatusesByKey = splitTestJobRunStatusesByTestKey(batchStatuses, batchOptions.TestIDOptions, batchOptions.VariantOption.DBGroupBy, false)
		errs = append(errs, batchErrs...)
	}

	for _, testIDOption := range c.ReqOptions.TestIDOptions {
		key := testDetailsStatusKey(testIDOption, c.ReqOptions.VariantOption.DBGroupBy).Encode()
		generator := &batchGenerator
		statuses := batchStatusesByKey[key]
		if collidingKeys.Has(key) {
			reqOptions := c.ReqOptions
			reqOptions.TestIDOptions = []reqopts.TestIdentification{testIDOption}
			singleGenerator := NewComponentReportGenerator(c.dataProvider, reqOptions, c.dbc, c.releaseConfigs, c.baseURL)
			singleGenerator.jobRunTestStatusFetcher = c.jobRunTestStatusFetcher
			singleGenerator.multiTestStatusBackoff = c.multiTestStatusBackoff
			generator = &singleGenerator
			var statusErrs []error
			statuses, statusErrs = generator.getCompleteMultiTestJobRunStatuses(ctx)
			if len(statusErrs) > 0 {
				errs = append(errs, statusErrs...)
				continue
			}
		} else if len(batchErrs) > 0 {
			continue
		}

		perTestReports, reportErrs := generator.generateTestDetailsReportsFromStatuses(
			ctx, statuses, []reqopts.TestIdentification{testIDOption}, false, false)
		if len(reportErrs) > 0 {
			errs = append(errs, reportErrs...)
			continue
		}
		reports = append(reports, perTestReports...)
	}
	return reports, errs
}

// generateTestDetailsReportsFromStatuses separates one batched status response
// into ordinary per-test inputs before using the shared report generator.
func (c *ComponentReportGenerator) generateTestDetailsReportsFromStatuses(
	ctx context.Context,
	statuses crstatus.TestJobRunStatuses,
	testIDOptions []reqopts.TestIdentification,
	allowUnregressedReports bool,
	initializeEmptyStatuses bool,
) ([]testdetails.Report, []error) {
	dbGroupBy := c.ReqOptions.VariantOption.DBGroupBy
	statusesByTestKey := splitTestJobRunStatusesByTestKey(statuses, testIDOptions, dbGroupBy, initializeEmptyStatuses)
	reports := make([]testdetails.Report, 0, len(testIDOptions))
	var errs []error
	for _, testIDOption := range testIDOptions {
		testKey := testDetailsStatusKey(testIDOption, dbGroupBy)
		status, ok := statusesByTestKey[testKey.Encode()]
		if !ok {
			errs = append(errs, fmt.Errorf("missing test key in results: %s", testKey.Encode()))
			continue
		}

		report, reportErrs := c.GenerateDetailsReportForTest(ctx, testIDOption, status, allowUnregressedReports)
		if len(reportErrs) > 0 {
			errs = append(errs, reportErrs...)
			continue
		}
		reports = append(reports, report)
	}
	return reports, errs
}

// splitTestJobRunStatusesByTestKey returns per-test status maps under provider grouping keys.
// It can also create empty entries for single-test requests with no returned rows.
func splitTestJobRunStatusesByTestKey(
	statuses crstatus.TestJobRunStatuses,
	testIDOptions []reqopts.TestIdentification,
	dbGroupBy sets.Set[string],
	initializeEmptyStatuses bool,
) map[string]crstatus.TestJobRunStatuses {
	statusesByTestKey := map[string]crstatus.TestJobRunStatuses{}
	newStatuses := func() crstatus.TestJobRunStatuses {
		return crstatus.TestJobRunStatuses{
			BaseStatus:         map[string][]crstatus.TestDetailsSummary{},
			BaseOverrideStatus: map[string][]crstatus.TestDetailsSummary{},
			SampleStatus:       map[string][]crstatus.TestDetailsSummary{},
			GeneratedAt:        statuses.GeneratedAt,
		}
	}
	for _, testIDOption := range testIDOptions {
		// Synthetic tests never appear in junit results, and may legitimately have no runs to show.
		if initializeEmptyStatuses || crtest.IsSpotCheckTestID(testIDOption.TestID) ||
			crtest.IsJobCoverageTestID(testIDOption.TestID) {
			key := testDetailsStatusKey(testIDOption, dbGroupBy).Encode()
			if _, ok := statusesByTestKey[key]; !ok {
				statusesByTestKey[key] = newStatuses()
			}
		}
	}

	splitByTestKey := func(
		source map[string][]crstatus.TestDetailsSummary,
		getTarget func(*crstatus.TestJobRunStatuses) map[string][]crstatus.TestDetailsSummary,
	) {
		for jobName, summaries := range source {
			for _, summary := range summaries {
				key := summary.TestKeyStr
				perTestStatuses, ok := statusesByTestKey[key]
				if !ok {
					perTestStatuses = newStatuses()
				}
				target := getTarget(&perTestStatuses)
				target[jobName] = append(target[jobName], summary)
				statusesByTestKey[key] = perTestStatuses
			}
		}
	}
	splitByTestKey(statuses.BaseStatus, func(s *crstatus.TestJobRunStatuses) map[string][]crstatus.TestDetailsSummary { return s.BaseStatus })
	splitByTestKey(statuses.BaseOverrideStatus, func(s *crstatus.TestJobRunStatuses) map[string][]crstatus.TestDetailsSummary {
		return s.BaseOverrideStatus
	})
	splitByTestKey(statuses.SampleStatus, func(s *crstatus.TestJobRunStatuses) map[string][]crstatus.TestDetailsSummary { return s.SampleStatus })
	return statusesByTestKey
}

// testDetailsStatusKey projects a request onto the variant dimensions providers use to group rows.
func testDetailsStatusKey(testIDOption reqopts.TestIdentification, dbGroupBy sets.Set[string]) crtest.KeyWithVariants {
	variants := make(map[string]string, dbGroupBy.Len())
	for variant := range dbGroupBy {
		if value, ok := testIDOption.RequestedVariants[variant]; ok {
			variants[variant] = value
		}
	}
	return crtest.KeyWithVariants{TestID: testIDOption.TestID, Variants: variants}
}

// collidingTestDetailsStatusKeys identifies provider grouping keys shared by distinct requests.
func collidingTestDetailsStatusKeys(testIDOptions []reqopts.TestIdentification, dbGroupBy sets.Set[string]) sets.Set[string] {
	optionsByKey := make(map[string]reqopts.TestIdentification, len(testIDOptions))
	collidingKeys := sets.New[string]()
	for _, testIDOption := range testIDOptions {
		key := testDetailsStatusKey(testIDOption, dbGroupBy).Encode()
		if previous, ok := optionsByKey[key]; ok && !sameTestDetailsIdentification(previous, testIDOption) {
			collidingKeys.Insert(key)
		}
		optionsByKey[key] = testIDOption
	}
	return collidingKeys
}

// sameTestDetailsIdentification compares the fields that distinguish test detail requests.
func sameTestDetailsIdentification(first, second reqopts.TestIdentification) bool {
	return first.Component == second.Component &&
		first.Capability == second.Capability &&
		first.TestID == second.TestID &&
		maps.Equal(first.RequestedVariants, second.RequestedVariants) &&
		first.BaseOverrideRelease == second.BaseOverrideRelease
}

// validateTestDetailsIdentification requires the dimensions used for provider grouping.
func validateTestDetailsIdentification(testIDOption reqopts.TestIdentification, dbGroupBy sets.Set[string]) error {
	if testIDOption.TestID == "" {
		return &api.ValidationError{Message: "test_id has to be defined for test details"}
	}
	// Spot-check synthetic tests are keyed by component and capability, not by the dbGroupBy variants.
	if crtest.IsSpotCheckTestID(testIDOption.TestID) {
		return nil
	}
	for _, variant := range sets.List(dbGroupBy) {
		if _, ok := testIDOption.RequestedVariants[variant]; !ok {
			return &api.ValidationError{Message: fmt.Sprintf(
				"all dbGroupBy variants have to be defined for test details: %s is missing in %v",
				variant, testIDOption.RequestedVariants)}
		}
	}
	return nil
}

// getCompleteMultiTestJobRunStatuses retries a partial status response because
// recently ingested BigQuery data can briefly omit regressions found by the view query.
func (c *ComponentReportGenerator) getCompleteMultiTestJobRunStatuses(ctx context.Context) (crstatus.TestJobRunStatuses, []error) {
	var statuses crstatus.TestJobRunStatuses
	var queryErrs []error
	var missingKeys []string
	attempt := 0
	fetchStatuses := c.jobRunTestStatusFetcher
	if fetchStatuses == nil {
		fetchStatuses = (*ComponentReportGenerator).getJobRunTestStatus
	}
	backoff := c.multiTestStatusBackoff
	if backoff.Steps == 0 {
		backoff = defaultMultiTestStatusQueryBackoff()
	}
	err := wait.ExponentialBackoffWithContext(ctx, backoff, func(ctx context.Context) (bool, error) {
		attempt++
		before := time.Now()
		statuses, queryErrs = fetchStatuses(c, ctx)
		if len(queryErrs) > 0 {
			return false, queryErrs[0]
		}
		logrus.Infof("getJobRunTestStatus completed in %s with %d sample results and %d base results",
			time.Since(before), len(statuses.SampleStatus), len(statuses.BaseStatus))

		missingKeys = missingMultiTestStatusKeys(statuses, c.ReqOptions.TestIDOptions, c.ReqOptions.VariantOption.DBGroupBy)
		if len(missingKeys) == 0 {
			return true, nil
		}

		logrus.WithFields(logrus.Fields{
			"attempt":     attempt,
			"maxAttempts": backoff.Steps,
			"missingKeys": missingKeys,
			"backoff":     backoff,
		}).Warn("test details status query was incomplete, retrying")
		return false, nil
	})
	if len(queryErrs) > 0 {
		return crstatus.TestJobRunStatuses{}, queryErrs
	}
	if err != nil {
		if wait.Interrupted(err) && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			return crstatus.TestJobRunStatuses{}, []error{fmt.Errorf(
				"test details status query remained incomplete after %d attempts, missing test keys: %s",
				attempt, strings.Join(missingKeys, ", "))}
		}
		return crstatus.TestJobRunStatuses{}, []error{fmt.Errorf("wait for complete multi-test job run statuses: %w", err)}
	}
	return statuses, nil
}

// missingMultiTestStatusKeys returns requested test keys absent from the returned status response.
func missingMultiTestStatusKeys(
	statuses crstatus.TestJobRunStatuses,
	testIDOptions []reqopts.TestIdentification,
	dbGroupBy sets.Set[string],
) []string {
	availableKeys := sets.New[string]()
	for _, statusByJob := range []map[string][]crstatus.TestDetailsSummary{
		statuses.BaseStatus,
		statuses.BaseOverrideStatus,
		statuses.SampleStatus,
	} {
		for _, summaries := range statusByJob {
			for _, summary := range summaries {
				availableKeys.Insert(summary.TestKeyStr)
			}
		}
	}

	missingKeys := make([]string, 0)
	for _, testIDOption := range testIDOptions {
		// Job coverage runs come from PostgreSQL directly, so there is no ingestion lag to wait out, and a
		// finding that has cleared legitimately has no runs.
		if crtest.IsJobCoverageTestID(testIDOption.TestID) {
			continue
		}
		testKey := testDetailsStatusKey(testIDOption, dbGroupBy).Encode()
		if !availableKeys.Has(testKey) {
			missingKeys = append(missingKeys, testKey)
		}
	}
	return missingKeys
}

// GenerateDetailsReportForTest generates a test detail report for a per-test + variant combo.
func (c *ComponentReportGenerator) GenerateDetailsReportForTest(
	ctx context.Context,
	testIDOption reqopts.TestIdentification,
	componentJobRunTestReportStatus crstatus.TestJobRunStatuses,
	allowUnregressedReports bool,
) (testdetails.Report, []error) {
	if err := validateTestDetailsIdentification(testIDOption, c.ReqOptions.VariantOption.DBGroupBy); err != nil {
		return testdetails.Report{}, []error{err}
	}

	timeRanges, errs := c.dataProvider.QueryReleaseDates(ctx, c.ReqOptions)
	if errs != nil {
		return testdetails.Report{}, errs
	}

	now := time.Now().UTC()
	componentJobRunTestReportStatus.GeneratedAt = &now

	// Let middleware inject data (e.g. spot-check job runs) before generating reports.
	testKey := crtest.KeyWithVariants{
		TestID:   testIDOption.TestID,
		Variants: testIDOption.RequestedVariants,
	}
	if err := c.middlewares.PreTestDetailsAnalysis(testKey, &componentJobRunTestReportStatus); err != nil {
		return testdetails.Report{}, []error{err}
	}

	// Generate the report for the main release that was originally requested:
	report := c.internalGenerateTestDetailsReport(
		c.ReqOptions.BaseRelease.Name,
		&c.ReqOptions.BaseRelease.Start, &c.ReqOptions.BaseRelease.End,
		componentJobRunTestReportStatus.BaseStatus, componentJobRunTestReportStatus.SampleStatus,
		testIDOption)
	report.GeneratedAt = componentJobRunTestReportStatus.GeneratedAt

	// Generate the report for the fallback release if one was found:
	// TODO: this belongs in the releasefallback middleware, but our goal to return and display multiple
	// reports means the PreAnalysis state cannot be used for test details. The second call to
	// internalGenerateTestDetailsReport does not extract easily off "c". We cannot pass a ref to "c" due
	// to a circular dep. This is an unfortunate compromise in the middleware goal I didn't have time to unwind.
	// For now, the middleware does the querying for test details, and passes the override status out
	// by adding it to componentJobRunTestReportStatus.BaseOverrideStatus.
	// Spot-check and job coverage tests have no basis to override.
	var baseOverrideReport *testdetails.Report
	if testIDOption.BaseOverrideRelease != "" &&
		testIDOption.BaseOverrideRelease != c.ReqOptions.BaseRelease.Name &&
		!crtest.IsSpotCheckTestID(testIDOption.TestID) && !crtest.IsJobCoverageTestID(testIDOption.TestID) {

		start, end, err := utils.FindStartEndTimesForRelease(timeRanges, testIDOption.BaseOverrideRelease)
		if err != nil {
			return testdetails.Report{}, []error{err}
		}

		overrideReport := c.internalGenerateTestDetailsReport(
			testIDOption.BaseOverrideRelease,
			start, end,
			componentJobRunTestReportStatus.BaseOverrideStatus, componentJobRunTestReportStatus.SampleStatus,
			testIDOption)
		// swap out the base dates for the override
		overrideReport.GeneratedAt = componentJobRunTestReportStatus.GeneratedAt
		baseOverrideReport = &overrideReport

		// Inject the override report stats into the first position on the main report,
		// which callers will interpret as the authoritative report in the event multiple are returned
		report.Analyses = append([]testdetails.Analysis{baseOverrideReport.Analyses[0]}, report.Analyses...)
	}

	if !allowUnregressedReports {
		regressed := false
		for _, analysis := range report.Analyses {
			if analysis.ReportStatus < crtest.NotSignificant {
				regressed = true
				break
			}
		}
		if !regressed {
			return testdetails.Report{}, []error{fmt.Errorf(
				"report for test is not regressed as expected in release %s; ID=%v", c.ReqOptions.SampleRelease.Name, testIDOption,
			)}
		}
	}

	// Add a "latest" link if the requested sample data is more than 48 hours old
	if time.Since(c.ReqOptions.SampleRelease.End) > 48*time.Hour {
		if report.Links == nil {
			report.Links = make(map[string]string)
		}

		// Calculate default sample date range: 7 days ago to now, rounded to nearest rounding factor
		roundingFactor := c.ReqOptions.CacheOption.CRTimeRoundingFactor
		if roundingFactor == 0 {
			roundingFactor = 12 * time.Hour // default from flags/component_readiness.go
		}
		roundingOffset := c.ReqOptions.CacheOption.CRTimeRoundingOffset

		// Create updated sample release options with the newer date range
		// End time: now, rounded down to nearest rounding factor
		now := time.Now().UTC()
		newSampleEnd := util.TruncateAligned(now, roundingFactor, roundingOffset)

		// Start time: 7 days before the end time, rounded to start of day
		newSampleStart := newSampleEnd.Add(-7 * 24 * time.Hour)
		newSampleStart = time.Date(newSampleStart.Year(), newSampleStart.Month(), newSampleStart.Day(), 0, 0, 0, 0, time.UTC)

		// Create a copy of the sample release with updated dates
		newSampleRelease := reqopts.Release{
			Name:               c.ReqOptions.SampleRelease.Name,
			PullRequestOptions: c.ReqOptions.SampleRelease.PullRequestOptions,
			PayloadOptions:     c.ReqOptions.SampleRelease.PayloadOptions,
			Start:              newSampleStart,
			End:                newSampleEnd,
		}

		// Convert variants map to string slice for GenerateTestDetailsURL
		variants := utils.VariantsMapToStringSlice(testIDOption.RequestedVariants)

		// Determine base release override if one was used
		baseReleaseOverride := ""
		if baseOverrideReport != nil && baseOverrideReport.Analyses[0].BaseStats != nil {
			baseReleaseOverride = baseOverrideReport.Analyses[0].BaseStats.Release
		}

		// Generate test details URL with the newer sample date range
		// For the "latest" link, we should not use the view (as the view's date range may be stale)
		// Instead, we generate a full URL with updated sample dates
		latestURL, err := utils.GenerateTestDetailsURL(
			testIDOption.TestID,
			c.baseURL,
			"", // Don't use view for "latest" link - we want fresh dates, not view's dates
			c.ReqOptions.BaseRelease,
			newSampleRelease,
			c.ReqOptions.AdvancedOption,
			c.ReqOptions.VariantOption,
			c.ReqOptions.TestFilters,
			testIDOption.Component,
			testIDOption.Capability,
			variants,
			baseReleaseOverride,
			c.ReqOptions.DataSource,
		)
		if err != nil {
			logrus.WithError(err).Warnf("failed to generate latest test details URL for test %s", testIDOption.TestID)
		} else {
			report.Links["latest"] = latestURL
		}
	}

	return report, nil
}

func (c *ComponentReportGenerator) getBaseJobRunTestStatus(
	ctx context.Context,
	baseRelease string,
	baseStart time.Time,
	baseEnd time.Time) (map[string][]crstatus.TestDetailsSummary, []error) {

	reqOpts := c.ReqOptions
	reqOpts.BaseRelease.Name = baseRelease
	reqOpts.BaseRelease.Start = baseStart
	reqOpts.BaseRelease.End = baseEnd
	return c.dataProvider.QueryBaseJobRunTestStatus(ctx, reqOpts)
}

func (c *ComponentReportGenerator) getSampleJobRunTestStatus(
	ctx context.Context,
	includeVariants map[string][]string,
	start, end time.Time) (map[string][]crstatus.TestDetailsSummary, []error) {

	return c.dataProvider.QuerySampleJobRunTestStatus(ctx, c.ReqOptions, includeVariants, start, end)
}

func (c *ComponentReportGenerator) getJobRunTestStatus(ctx context.Context) (crstatus.TestJobRunStatuses, []error) {
	fLog := logrus.WithField("func", "getJobRunTestStatus")
	var baseStatus, sampleStatus map[string][]crstatus.TestDetailsSummary
	var baseErrs, sampleErrs []error
	wg := sync.WaitGroup{}

	errCh := make(chan error)

	c.middlewares.QueryTestDetails(ctx, &wg, errCh)

	wg.Add(1)
	go func() {
		defer wg.Done()
		select {
		case <-ctx.Done():
			logrus.Infof("Context canceled while fetching base job run test status")
			return
		default:
			baseStatus, baseErrs = c.getBaseJobRunTestStatus(ctx, c.ReqOptions.BaseRelease.Name, c.ReqOptions.BaseRelease.Start, c.ReqOptions.BaseRelease.End)
		}
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		select {
		case <-ctx.Done():
			logrus.Infof("Context canceled while fetching sample job run test status")
			return
		default:
			fLog.Infof("running sample status query with includeVariants: %+v", c.ReqOptions.VariantOption.IncludeVariants)
			status, errs := c.getSampleJobRunTestStatus(ctx, c.ReqOptions.VariantOption.IncludeVariants,
				c.ReqOptions.SampleRelease.Start, c.ReqOptions.SampleRelease.End)
			fLog.Infof("received %d test statuses and %d errors from sample query", len(status), len(errs))
			sampleStatus = status
			sampleErrs = errs
		}
	}()

	// Query spot-check test details for any spot-check test IDs in the request.
	var spotCheckMu sync.Mutex
	var spotCheckDetails []map[string][]crstatus.TestDetailsSummary
	for _, tOpt := range c.ReqOptions.TestIDOptions {
		if !crtest.IsSpotCheckTestID(tOpt.TestID) {
			continue
		}
		sampleName, _, _ := crtest.ParseSpotCheckTestID(tOpt.TestID)
		for _, sample := range c.ReqOptions.SpotCheckJobSamples {
			if sample.Name != sampleName {
				continue
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				details, err := c.dataProvider.QuerySpotCheckTestDetails(ctx, c.ReqOptions,
					tOpt.TestID, sample.IncludeVariants, tOpt.RequestedVariants,
					sample.Start, sample.End)
				if err != nil {
					errCh <- fmt.Errorf("spot-check test details for %s: %w", tOpt.TestID, err)
					return
				}
				if len(details) > 0 {
					spotCheckMu.Lock()
					spotCheckDetails = append(spotCheckDetails, details)
					spotCheckMu.Unlock()
				}
			}()
		}
	}

	go func() {
		wg.Wait()
		close(errCh)
	}()

	var middlewareErrs []error
	for err := range errCh {
		middlewareErrs = append(middlewareErrs, err)
	}

	// Merge spot-check details into sample status.
	if len(spotCheckDetails) > 0 && sampleStatus == nil {
		sampleStatus = make(map[string][]crstatus.TestDetailsSummary)
	}
	for _, scDetails := range spotCheckDetails {
		for jobName, summaries := range scDetails {
			sampleStatus[jobName] = append(sampleStatus[jobName], summaries...)
		}
	}
	if c.jobCoverage != nil {
		for jobName, summaries := range c.jobCoverage.TestDetails() {
			if sampleStatus == nil {
				sampleStatus = make(map[string][]crstatus.TestDetailsSummary)
			}
			sampleStatus[jobName] = append(sampleStatus[jobName], summaries...)
		}
	}

	fLog.Infof("total test statuses: %d", len(sampleStatus))
	var errs []error
	if len(baseErrs) != 0 || len(sampleErrs) != 0 || len(middlewareErrs) != 0 {
		errs = append(errs, baseErrs...)
		errs = append(errs, sampleErrs...)
		errs = append(errs, middlewareErrs...)
	}

	return crstatus.TestJobRunStatuses{BaseStatus: baseStatus, SampleStatus: sampleStatus}, errs
}

// internalGenerateTestDetailsReport handles the report generation for the lowest level test report including
// breakdown by job as well as overall stats.
func (c *ComponentReportGenerator) internalGenerateTestDetailsReport(
	baseRelease string,
	baseStart, baseEnd *time.Time,
	baseStatus, sampleStatus map[string][]crstatus.TestDetailsSummary,
	testIDOption reqopts.TestIdentification,
) testdetails.Report {
	testKey := crtest.Identification{
		RowIdentification: crtest.RowIdentification{
			Component:  testIDOption.Component,
			Capability: testIDOption.Capability,
			TestID:     testIDOption.TestID,
		},
		ColumnIdentification: crtest.ColumnIdentification{
			Variants: testIDOption.RequestedVariants,
		},
	}

	totalBase, totalSample, report, result, lastFailure := c.summarizeRecordedTestStats(baseStatus, sampleStatus, testKey)

	testStats := testdetails.TestComparison{
		Explanations:       []string{},
		RequiredConfidence: c.ReqOptions.AdvancedOption.Confidence,
		SampleStats: testdetails.ReleaseStats{
			Release: c.ReqOptions.SampleRelease.Name,
			Start:   &c.ReqOptions.SampleRelease.Start,
			End:     &c.ReqOptions.SampleRelease.End,
			Stats:   totalSample,
		},
		BaseStats: &testdetails.ReleaseStats{
			Release: baseRelease,
			Start:   baseStart,
			End:     baseEnd,
			Stats:   totalBase,
		},
	}
	if !lastFailure.IsZero() {
		testStats.LastFailure = &lastFailure
	}
	log := logrus.WithFields(logrus.Fields{"testID": testIDOption.TestID, "variants": testIDOption.RequestedVariants})
	log.Debugf("computed test stats prior to PreAnalysis: %+v", testStats)

	if err := c.middlewares.PreAnalysis(testKey, &testStats); err != nil {
		logrus.WithError(err).Error("Failure from middleware analysis")
	}

	if _, err := c.middlewares.Analyze(testKey, &testStats); err != nil {
		logrus.WithError(err).Error("Failure from middleware Analyze")
	}
	report.TestComparison = testStats
	result.Analyses = []testdetails.Analysis{report}

	return result
}

// summarizeRecordedTestStats iterates pre-computed per-job summaries and produces
// the overall base/sample stats, per-job breakdowns, and metadata for the report.
func (c *ComponentReportGenerator) summarizeRecordedTestStats(
	baseStatus, sampleStatus map[string][]crstatus.TestDetailsSummary, testKey crtest.Identification,
) (
	totalBase, totalSample crtest.Stats,
	report testdetails.Analysis,
	result testdetails.Report,
	lastFailure time.Time,
) {
	result = testdetails.Report{Identification: testKey}
	faf := c.ReqOptions.AdvancedOption.FlakeAsFailure

	jobNames := sets.New(slices.Collect(maps.Keys(baseStatus))...)
	jobNames.Insert(slices.Collect(maps.Keys(sampleStatus))...)
	for _, job := range slices.Sorted(maps.Keys(jobNames)) {
		baseSummaries := baseStatus[job]
		sampleSummaries := sampleStatus[job]
		for _, summary := range baseSummaries {
			totalBase = totalBase.Add(summary.Stats, faf)
			c.extractMetadata(summary, &result)
		}
		for _, summary := range sampleSummaries {
			totalSample = totalSample.Add(summary.Stats, faf)
			c.extractMetadata(summary, &result)
			for _, run := range summary.JobRuns {
				start := run.StartTime.In(time.UTC)
				if start.After(lastFailure) && run.Failures() > 0 {
					lastFailure = start
				}
			}
		}

		baseByStoredJob := recordedStatsByStoredJob(baseSummaries)
		sampleByStoredJob := recordedStatsByStoredJob(sampleSummaries)
		report.JobStats = append(report.JobStats, c.pairRecordedJobStats(baseByStoredJob, sampleByStoredJob)...)

		remainingBaseJobs := slices.Sorted(maps.Keys(baseByStoredJob))
		remainingSampleJobs := slices.Sorted(maps.Keys(sampleByStoredJob))
		for _, storedJobName := range remainingBaseJobs {
			report.JobStats = append(report.JobStats, c.recordedJobStats(baseByStoredJob[storedJobName], nil))
		}
		for _, storedJobName := range remainingSampleJobs {
			report.JobStats = append(report.JobStats, c.recordedJobStats(nil, sampleByStoredJob[storedJobName]))
		}
	}

	sort.Slice(report.JobStats, func(i, j int) bool {
		return report.JobStats[i].SampleJobName+":"+report.JobStats[i].BaseJobName <
			report.JobStats[j].SampleJobName+":"+report.JobStats[j].BaseJobName
	})

	// A recovered job coverage finding has no runs to carry its name, so derive it from the ID.
	if result.TestName == "" {
		if capability, jobName, ok := crtest.ParseJobCoverageTestID(testKey.TestID); ok {
			result.TestName = crtest.JobCoverageTestName(capability, jobName)
		}
	}
	return
}

// recordedStatsByStoredJob retains physical Prow job identity within a normalized job bucket.
func recordedStatsByStoredJob(summaries []crstatus.TestDetailsSummary) map[string][]crstatus.TestDetailsSummary {
	byStoredJob := make(map[string][]crstatus.TestDetailsSummary)
	for _, summary := range summaries {
		byStoredJob[summary.ProwJob] = append(byStoredJob[summary.ProwJob], summary)
	}
	return byStoredJob
}

// pairRecordedJobStats pairs exact stored job names, then a single unambiguous renamed job pair.
// It removes paired entries so callers can emit the remaining base-only and sample-only jobs.
func (c *ComponentReportGenerator) pairRecordedJobStats(
	baseByStoredJob, sampleByStoredJob map[string][]crstatus.TestDetailsSummary,
) []testdetails.JobStats {
	baseRecordedJobNames := recordedStoredJobNames(baseByStoredJob)
	sampleRecordedJobNames := recordedStoredJobNames(sampleByStoredJob)
	jobStats := make([]testdetails.JobStats, 0)
	for _, storedJobName := range slices.Sorted(maps.Keys(baseRecordedJobNames.Intersection(sampleRecordedJobNames))) {
		jobStats = append(jobStats, c.recordedJobStats(baseByStoredJob[storedJobName], sampleByStoredJob[storedJobName]))
		delete(baseByStoredJob, storedJobName)
		delete(sampleByStoredJob, storedJobName)
	}

	remainingBaseJobs := slices.Sorted(maps.Keys(recordedStoredJobNames(baseByStoredJob)))
	remainingSampleJobs := slices.Sorted(maps.Keys(recordedStoredJobNames(sampleByStoredJob)))
	if baseRecordedJobNames.Len() == 1 && sampleRecordedJobNames.Len() == 1 &&
		len(remainingBaseJobs) == 1 && len(remainingSampleJobs) == 1 {
		jobStats = append(jobStats, c.recordedJobStats(baseByStoredJob[remainingBaseJobs[0]], sampleByStoredJob[remainingSampleJobs[0]]))
		delete(baseByStoredJob, remainingBaseJobs[0])
		delete(sampleByStoredJob, remainingSampleJobs[0])
	}
	return jobStats
}

// recordedStoredJobNames returns jobs with aggregate counts, excluding raw-only GA job summaries.
func recordedStoredJobNames(byStoredJob map[string][]crstatus.TestDetailsSummary) sets.Set[string] {
	recorded := sets.New[string]()
	for storedJobName, summaries := range byStoredJob {
		for _, summary := range summaries {
			if summary.Stats.Total() > 0 {
				recorded.Insert(storedJobName)
				break
			}
		}
	}
	return recorded
}

// recordedJobStats combines summaries for one exact stored base job and one exact stored sample job.
func (c *ComponentReportGenerator) recordedJobStats(
	baseSummaries, sampleSummaries []crstatus.TestDetailsSummary,
) testdetails.JobStats {
	faf := c.ReqOptions.AdvancedOption.FlakeAsFailure
	jobStats := testdetails.JobStats{}
	for _, summary := range sampleSummaries {
		jobStats.SampleJobName = summary.ProwJob
		jobStats.SampleStats = jobStats.SampleStats.Add(summary.Stats, faf)
		for _, run := range summary.JobRuns {
			jobStats.SampleJobRunStats = append(jobStats.SampleJobRunStats, c.toJobRunStats(run))
		}
	}
	for _, summary := range baseSummaries {
		jobStats.BaseJobName = summary.ProwJob
		jobStats.BaseStats = jobStats.BaseStats.Add(summary.Stats, faf)
		for _, run := range summary.JobRuns {
			jobStats.BaseJobRunStats = append(jobStats.BaseJobRunStats, c.toJobRunStats(run))
		}
	}
	sFail, sPass := jobStats.SampleStats.FailPassWithFlakes(faf)
	bFail, bPass := jobStats.BaseStats.FailPassWithFlakes(faf)
	_, _, r, _ := fet.FisherExactTest(sFail, sPass, bFail, bPass)
	jobStats.Significant = r < 1-float64(c.ReqOptions.AdvancedOption.Confidence)/100
	return jobStats
}

func (c *ComponentReportGenerator) extractMetadata(summary crstatus.TestDetailsSummary, result *testdetails.Report) {
	if result.JiraComponent == "" && summary.JiraComponent != "" {
		result.JiraComponent = summary.JiraComponent
	}
	if result.JiraComponentID == nil && summary.JiraComponentID != nil {
		result.JiraComponentID = summary.JiraComponentID
	}
	if result.TestName == "" && summary.TestName != "" {
		result.TestName = summary.TestName
	}
	result.Lifecycle = crstatus.PromoteLifecycle(result.Lifecycle, summary.Lifecycle)
}

func (c *ComponentReportGenerator) toJobRunStats(run crstatus.JobRunDetail) testdetails.JobRunStats {
	return testdetails.JobRunStats{
		TestStats: crtest.NewTestStats(
			run.SuccessCount,
			run.Failures(),
			run.FlakeCount,
			c.ReqOptions.AdvancedOption.FlakeAsFailure,
		),
		JobURL:       run.ProwJobURL,
		JobRunID:     run.ProwJobRunID,
		StartTime:    run.StartTime,
		JobLabels:    run.JobLabels,
		TestFailures: run.TestFailures,
	}
}
