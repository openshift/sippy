package utils

import (
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/openshift/sippy/pkg/api"
	"github.com/openshift/sippy/pkg/apis/api/componentreport/crtest"
	"github.com/openshift/sippy/pkg/apis/api/componentreport/crview"
	"github.com/openshift/sippy/pkg/apis/api/componentreport/reqopts"
	"github.com/openshift/sippy/pkg/apis/cache"
	v1 "github.com/openshift/sippy/pkg/apis/sippy/v1"
	"github.com/openshift/sippy/pkg/util"
	"github.com/openshift/sippy/pkg/util/param"
	"k8s.io/apimachinery/pkg/util/sets"
)

func ParseComponentReportRequest(
	views []crview.View,
	releases []v1.Release,
	req *http.Request,
	allJobVariants crtest.JobVariants,
	crTimeRoundingFactor, crTimeRoundingOffset time.Duration,
) (
	opts reqopts.RequestOptions,
	warnings []string,
	err error,
) {
	view, err := getRequestedView(req, views)
	if err != nil {
		return
	}
	if view != nil {
		opts, warnings, err = applyViewDefaults(view, releases, allJobVariants, crTimeRoundingFactor, crTimeRoundingOffset)
		if err != nil {
			return
		}
	}

	if err = parseRequiredReleases(req, view, &opts); err != nil {
		return
	}

	if prOpts := parsePROptions(req); prOpts != nil {
		opts.SampleRelease.PullRequestOptions = prOpts
	}
	if payloadOpts := parsePayloadOptions(req); payloadOpts != nil {
		opts.SampleRelease.PayloadOptions = payloadOpts
	}

	if testCaps := req.URL.Query()["testCapabilities"]; len(testCaps) > 0 {
		opts.Capabilities = testCaps
	}
	if testLifecycles := req.URL.Query()["testLifecycles"]; len(testLifecycles) > 0 {
		opts.Lifecycles = testLifecycles
	}

	variantOpts, vWarnings, vErr := parseVariantOptions(req, allJobVariants)
	if vErr != nil {
		return opts, warnings, vErr
	}
	warnings = append(warnings, vWarnings...)
	opts.VariantOption = mergeVariantOptions(req, view != nil, opts.VariantOption, variantOpts)

	advOpts, advErr := parseAdvancedOptions(req)
	if advErr != nil {
		return opts, warnings, advErr
	}
	opts.AdvancedOption = mergeAdvancedOptions(req, view != nil, opts.AdvancedOption, advOpts)

	if hasDateRangeInURL(req, "baseStartTime", "baseEndTime") {
		opts.BaseRelease, err = parseDateRange(releases, req, opts.BaseRelease, "baseStartTime", "baseEndTime", 0, 0)
		if err != nil {
			return
		}
	}
	if hasDateRangeInURL(req, "sampleStartTime", "sampleEndTime") {
		opts.SampleRelease, err = parseDateRange(releases, req, opts.SampleRelease, "sampleStartTime", "sampleEndTime", crTimeRoundingFactor, crTimeRoundingOffset)
		if err != nil {
			return
		}
	}

	// Resolve spot-check samples after all URL overrides (sampleRelease, date ranges)
	// so they use the final release name and time context.
	if view != nil {
		opts.SpotCheckJobSamples, err = resolveSpotCheckJobSamples(time.Now(), releases, opts.SampleRelease.Name,
			view.SpotCheckJobSamples, crTimeRoundingFactor, crTimeRoundingOffset)
		if err != nil {
			return
		}
	}

	opts.TestIDOptions = parseTestIDOptions(req, releases, opts.BaseRelease, opts.AdvancedOption, opts.VariantOption)
	// A drill-down on a job coverage finding needs the check even without a view (e.g. historical links).
	for _, tid := range opts.TestIDOptions {
		if !crtest.IsJobCoverageTestID(tid.TestID) {
			continue
		}
		// Reject malformed IDs rather than reporting them as a healthy finding.
		if _, _, ok := crtest.ParseJobCoverageTestID(tid.TestID); !ok {
			err = &api.ValidationError{Message: fmt.Sprintf("invalid job coverage test ID %q", tid.TestID)}
			return
		}
		opts.JobCoverage = true
	}

	opts.IncludeAllTests, err = ParseBoolArg(req, "includeAllTests", false)
	if err != nil {
		return
	}

	if dataSource := param.SafeRead(req, "dataSource"); dataSource != "" {
		opts.DataSource = dataSource
	}

	// A view without spot-check samples has spot-check disabled, and ordinary custom reports never ask for it.
	// Only a drill-down on a spot-check test with no configured samples needs a default, taken from the
	// sample release dates, so the test details can still be queried.
	if len(opts.SpotCheckJobSamples) == 0 && !opts.SampleRelease.Start.IsZero() && !opts.SampleRelease.End.IsZero() {
		opts.SpotCheckJobSamples = fallbackSpotCheckSamples(opts.TestIDOptions, opts.SampleRelease)
	}

	opts.CacheOption = cache.NewStandardCROptions(crTimeRoundingFactor, crTimeRoundingOffset)
	opts.CacheOption.ForceRefresh, err = ParseBoolArg(req, "forceRefresh", false)
	if err != nil {
		return
	}

	return
}

// fallbackSpotCheckSamples builds one sample spanning the sample release dates for each sample name in the
// requested spot-check test IDs. Without a view there is no sample config to say which tier a name selects,
// so the name stands in for its tier, as configured views name each sample after its tier.
func fallbackSpotCheckSamples(testIDOptions []reqopts.TestIdentification, sampleRelease reqopts.Release) []reqopts.SpotCheckJobSampleOpts {
	var samples []reqopts.SpotCheckJobSampleOpts
	seen := sets.New[string]()
	for _, tid := range testIDOptions {
		if !crtest.IsSpotCheckTestID(tid.TestID) {
			continue
		}
		name, _, _ := crtest.ParseSpotCheckTestID(tid.TestID)
		if name == "" || seen.Has(name) {
			continue
		}
		seen.Insert(name)
		samples = append(samples, reqopts.SpotCheckJobSampleOpts{
			Name: name,
			Release: reqopts.Release{
				Name:  sampleRelease.Name,
				Start: sampleRelease.Start,
				End:   sampleRelease.End,
			},
			IncludeVariants: map[string][]string{
				"JobTier": {name},
			},
		})
	}
	return samples
}

func applyViewDefaults(
	view *crview.View,
	releases []v1.Release,
	allJobVariants crtest.JobVariants,
	crTimeRoundingFactor, crTimeRoundingOffset time.Duration,
) (opts reqopts.RequestOptions, warnings []string, err error) {
	opts, err = ViewRequestOptions(*view, releases, cache.NewStandardCROptions(crTimeRoundingFactor, crTimeRoundingOffset))
	if err != nil {
		return
	}
	// URL parameters may still change the sample release, so spot-check samples are resolved after them.
	opts.SpotCheckJobSamples = nil
	if opts.VariantOption.IncludeVariants != nil {
		viewWarnings := api.ValidateVariants(allJobVariants, opts.VariantOption.IncludeVariants, " from view")
		warnings = append(warnings, viewWarnings...)
	}
	return
}

// ViewRequestOptions resolves a view into the request options for its component report.
// Every caller that builds a report for a configured view (API, metrics, cache priming, regression
// tracking, Jira automation) must use it so they all produce the same report and share cache entries.
func ViewRequestOptions(view crview.View, releases []v1.Release, cacheOpts cache.RequestOptions) (reqopts.RequestOptions, error) {
	return ViewRequestOptionsAt(time.Now(), view, releases, cacheOpts)
}

// ViewRequestOptionsAt is ViewRequestOptions resolved against the given reference time.
func ViewRequestOptionsAt(now time.Time, view crview.View, releases []v1.Release, cacheOpts cache.RequestOptions) (reqopts.RequestOptions, error) {
	opts := reqopts.RequestOptions{
		ViewDataSourceOptions: reqopts.ViewDataSourceOptions{ViewName: view.Name},
		AnalysisOptions: reqopts.AnalysisOptions{
			VariantOption:  view.VariantOptions,
			AdvancedOption: view.AdvancedOptions,
			JobCoverage:    view.JobCoverage.Enabled,
		},
		TestOptions:  reqopts.TestOptions{TestFilters: view.TestFilters},
		CacheOptions: reqopts.CacheOptions{CacheOption: cacheOpts},
	}
	var err error
	// The basis is a fixed historical window, so it is never rounded.
	opts.BaseRelease, err = GetViewReleaseOptionsAt(now, releases, "basis", view.BaseRelease, 0, 0)
	if err != nil {
		return opts, err
	}
	opts.SampleRelease, err = GetViewReleaseOptionsAt(now, releases, "sample", view.SampleRelease,
		cacheOpts.CRTimeRoundingFactor, cacheOpts.CRTimeRoundingOffset)
	if err != nil {
		return opts, err
	}
	opts.SpotCheckJobSamples, err = resolveSpotCheckJobSamples(now, releases, opts.SampleRelease.Name,
		view.SpotCheckJobSamples, cacheOpts.CRTimeRoundingFactor, cacheOpts.CRTimeRoundingOffset)
	return opts, err
}

// resolveSpotCheckJobSamples turns a view's relative spot-check windows into concrete sample options
// for the given sample release, ordered by name.
func resolveSpotCheckJobSamples(
	now time.Time,
	releases []v1.Release,
	sampleReleaseName string,
	samples map[string]crview.SpotCheckJobSample,
	roundingFactor, roundingOffset time.Duration,
) ([]reqopts.SpotCheckJobSampleOpts, error) {
	var resolved []reqopts.SpotCheckJobSampleOpts
	for _, name := range slices.Sorted(maps.Keys(samples)) {
		sample := samples[name]
		relative := reqopts.RelativeRelease{
			Release:       reqopts.Release{Name: sampleReleaseName},
			RelativeStart: sample.RelativeStart,
			RelativeEnd:   sample.RelativeEnd,
		}
		release, err := GetViewReleaseOptionsAt(now, releases, "spot_check_"+name, relative, roundingFactor, roundingOffset)
		if err != nil {
			return nil, err
		}
		resolved = append(resolved, reqopts.SpotCheckJobSampleOpts{
			Name:            name,
			Release:         release,
			IncludeVariants: sample.IncludeVariants,
		})
	}
	return resolved, nil
}

func parseRequiredReleases(req *http.Request, view *crview.View, opts *reqopts.RequestOptions) error {
	if baseRelease := param.SafeRead(req, "baseRelease"); baseRelease != "" {
		opts.BaseRelease.Name = baseRelease
	} else if view == nil {
		return &api.ValidationError{Message: "missing baseRelease"}
	}
	if sampleRelease := param.SafeRead(req, "sampleRelease"); sampleRelease != "" {
		opts.SampleRelease.Name = sampleRelease
	} else if view == nil {
		return &api.ValidationError{Message: "missing sampleRelease"}
	}
	return nil
}

func mergeVariantOptions(req *http.Request, hasView bool, viewOpts, parsedOpts reqopts.Variants) reqopts.Variants {
	if !hasView {
		return parsedOpts
	}
	if req.URL.Query().Get("columnGroupBy") != "" {
		viewOpts.ColumnGroupBy = parsedOpts.ColumnGroupBy
	}
	if req.URL.Query().Get("dbGroupBy") != "" {
		viewOpts.DBGroupBy = parsedOpts.DBGroupBy
	}
	if len(req.URL.Query()["includeVariant"]) > 0 {
		viewOpts.IncludeVariants = parsedOpts.IncludeVariants
	}
	if len(req.URL.Query()["compareVariant"]) > 0 || len(req.URL.Query()["variantCrossCompare"]) > 0 {
		viewOpts.CompareVariants = parsedOpts.CompareVariants
		viewOpts.VariantCrossCompare = parsedOpts.VariantCrossCompare
	}
	return viewOpts
}

func mergeAdvancedOptions(req *http.Request, hasView bool, viewOpts, parsedOpts reqopts.Advanced) reqopts.Advanced {
	if !hasView {
		return parsedOpts
	}
	if req.URL.Query().Get("confidence") != "" {
		viewOpts.Confidence = parsedOpts.Confidence
	}
	if req.URL.Query().Get("pity") != "" {
		viewOpts.PityFactor = parsedOpts.PityFactor
	}
	if req.URL.Query().Get("minFail") != "" {
		viewOpts.MinimumFailure = parsedOpts.MinimumFailure
	}
	if req.URL.Query().Get("passRateNewTests") != "" {
		viewOpts.PassRateRequiredNewTests = parsedOpts.PassRateRequiredNewTests
	}
	if req.URL.Query().Get("passRateAllTests") != "" {
		viewOpts.PassRateRequiredAllTests = parsedOpts.PassRateRequiredAllTests
	}
	if req.URL.Query().Get("ignoreMissing") != "" {
		viewOpts.IgnoreMissing = parsedOpts.IgnoreMissing
	}
	if req.URL.Query().Get("ignoreDisruption") != "" {
		viewOpts.IgnoreDisruption = parsedOpts.IgnoreDisruption
	}
	if req.URL.Query().Get("flakeAsFailure") != "" {
		viewOpts.FlakeAsFailure = parsedOpts.FlakeAsFailure
	}
	if req.URL.Query().Get("includeMultiReleaseAnalysis") != "" {
		viewOpts.IncludeMultiReleaseAnalysis = parsedOpts.IncludeMultiReleaseAnalysis
	}
	if len(req.URL.Query()["keyTestName"]) > 0 {
		viewOpts.KeyTestNames = parsedOpts.KeyTestNames
	}
	return viewOpts
}

// parseTestIDOptions builds the test identification from URL params, including
// multi-release basis override and per-variant filtering.
func parseTestIDOptions(
	req *http.Request,
	releases []v1.Release,
	baseRelease reqopts.Release,
	advancedOption reqopts.Advanced,
	variantOption reqopts.Variants,
) []reqopts.TestIdentification {
	// TODO: leave nil for safer cache keys if params not set, sync with metrics and primecache.go
	// TODO: unit test that metrics and primecache cache keys match a request object here
	tid := reqopts.TestIdentification{
		Component:  req.URL.Query().Get("component"),
		Capability: req.URL.Query().Get("capability"),
		TestID:     req.URL.Query().Get("testId"),
	}
	if advancedOption.IncludeMultiReleaseAnalysis {
		testBasisRelease := param.SafeRead(req, "testBasisRelease")
		if len(testBasisRelease) > 0 && releases != nil {
			for _, release := range releases {
				if release.Release == testBasisRelease {
					if baseRelease.Name != testBasisRelease {
						tid.BaseOverrideRelease = testBasisRelease
					}
					break
				}
			}
		}
	}
	tid.RequestedVariants = map[string]string{}
	for _, variant := range sets.List(variantOption.DBGroupBy) {
		if value := req.URL.Query().Get(variant); value != "" {
			tid.RequestedVariants[variant] = value
		}
	}
	return []reqopts.TestIdentification{tid}
}

// getRequestedView returns the view requested per the view param, or nil if none.
// The view provides defaults that can be overridden by URL parameters.
func getRequestedView(req *http.Request, views []crview.View) (*crview.View, error) {
	viewRequested := req.URL.Query().Get("view") // used only to lookup by view name
	if viewRequested == "" {
		return nil, nil
	}

	// find the requested view name among our known views:
	for _, view := range views {
		if view.Name == viewRequested {
			return &view, nil
		}
	}
	return nil, &api.ValidationError{Message: fmt.Sprintf("unknown view: %s", viewRequested)}
}

// Translate relative start/end times to actual time.Time:
func GetViewReleaseOptions(
	releases []v1.Release,
	releaseType string,
	viewRelease reqopts.RelativeRelease,
	roundingFactor, roundingOffset time.Duration,
) (reqopts.Release, error) {
	return GetViewReleaseOptionsAt(time.Now(), releases, releaseType, viewRelease, roundingFactor, roundingOffset)
}

// GetViewReleaseOptionsAt is GetViewReleaseOptions resolved against the given reference time, for
// callers that must agree with data generated from a pinned clock.
func GetViewReleaseOptionsAt(
	now time.Time,
	releases []v1.Release,
	releaseType string,
	viewRelease reqopts.RelativeRelease,
	roundingFactor, roundingOffset time.Duration,
) (reqopts.Release, error) {
	var err error
	opts := reqopts.Release{Name: viewRelease.Name}
	opts.Start, err = util.ParseCRReleaseTimeAt(now, releases, opts.Name, viewRelease.RelativeStart, true, nil, roundingFactor, roundingOffset)
	if err != nil {
		return opts, &api.ValidationError{Message: fmt.Sprintf("%s start time %q in wrong format: %v", releaseType, viewRelease.RelativeStart, err)}
	}
	opts.End, err = util.ParseCRReleaseTimeAt(now, releases, opts.Name, viewRelease.RelativeEnd, false, nil, roundingFactor, roundingOffset)
	if err != nil {
		return opts, &api.ValidationError{Message: fmt.Sprintf("%s end time %q in wrong format: %v", releaseType, viewRelease.RelativeEnd, err)}
	}
	return opts, nil
}

func parsePROptions(req *http.Request) *reqopts.PullRequest {
	pro := reqopts.PullRequest{
		Org:      param.SafeRead(req, "samplePROrg"),
		Repo:     param.SafeRead(req, "samplePRRepo"),
		PRNumber: param.SafeRead(req, "samplePRNumber"),
	}
	if pro.Org == "" || pro.Repo == "" || pro.PRNumber == "" {
		return nil
	}
	return &pro
}

func parsePayloadOptions(req *http.Request) *reqopts.Payload {
	tags := req.URL.Query()["samplePayloadTag"]
	if len(tags) == 0 {
		return nil
	}
	return &reqopts.Payload{
		Tags: tags,
	}
}

func parseVariantOptions(req *http.Request, allJobVariants crtest.JobVariants) (opts reqopts.Variants, warnings []string, err error) {
	warnings = []string{}
	columnGroupBy := req.URL.Query().Get("columnGroupBy")
	opts.ColumnGroupBy, err = api.VariantsStringToSet(allJobVariants, columnGroupBy)
	if err != nil {
		return
	}
	dbGroupBy := req.URL.Query().Get("dbGroupBy")
	opts.DBGroupBy, err = api.VariantsStringToSet(allJobVariants, dbGroupBy)
	if err != nil {
		return
	}

	includeVariants := req.URL.Query()["includeVariant"]
	var includeWarnings []string
	opts.IncludeVariants, includeWarnings, err = api.VariantListToMapWithWarnings(allJobVariants, includeVariants)
	if err != nil {
		return
	}
	warnings = append(warnings, includeWarnings...)

	compareVariants, err := api.VariantListToMap(allJobVariants, req.URL.Query()["compareVariant"])
	if err != nil {
		return
	}

	opts.VariantCrossCompare = req.URL.Query()["variantCrossCompare"]
	if len(opts.VariantCrossCompare) > 0 {
		opts.CompareVariants = map[string][]string{}
		for group, variants := range opts.IncludeVariants {
			opts.CompareVariants[group] = variants
		}

		for _, group := range opts.VariantCrossCompare {
			if variants := compareVariants[group]; len(variants) > 0 {
				opts.CompareVariants[group] = variants
			} else {
				delete(opts.CompareVariants, group)
			}
		}
	}
	return
}

func ParseIntArg(req *http.Request, name string, defaultVal int, validator func(int) bool) (int, error) {
	valueStr := req.URL.Query().Get(name)
	if valueStr == "" {
		return defaultVal, nil
	}
	val, err := strconv.Atoi(valueStr)
	if err != nil {
		return val, &api.ValidationError{Message: name + " is not an integer"}
	}
	if !validator(val) {
		return val, &api.ValidationError{Message: name + " is not in the correct range"}
	}
	return val, nil
}

func ParseBoolArg(req *http.Request, name string, defaultVal bool) (bool, error) {
	valueStr := req.URL.Query().Get(name)
	if valueStr == "" {
		return defaultVal, nil
	}
	val, err := strconv.ParseBool(valueStr)
	if err != nil {
		return val, &api.ValidationError{Message: name + " is not a boolean"}
	}
	return val, nil
}

func parseAdvancedOptions(req *http.Request) (advancedOption reqopts.Advanced, err error) {
	advancedOption.Confidence, err = ParseIntArg(req, "confidence", 95,
		func(v int) bool { return v >= 0 && v <= 100 })
	if err != nil {
		return advancedOption, err
	}

	advancedOption.PityFactor, err = ParseIntArg(req, "pity", 5,
		func(v int) bool { return v >= 0 && v <= 100 })
	if err != nil {
		return advancedOption, err
	}

	advancedOption.MinimumFailure, err = ParseIntArg(req, "minFail", 3,
		func(v int) bool { return v >= 0 })
	if err != nil {
		return advancedOption, err
	}

	advancedOption.PassRateRequiredNewTests, err = ParseIntArg(req, "passRateNewTests", 0,
		func(v int) bool { return v >= 0 && v <= 100 })
	if err != nil {
		return advancedOption, err
	}

	advancedOption.PassRateRequiredAllTests, err = ParseIntArg(req, "passRateAllTests", 0,
		func(v int) bool { return v >= 0 && v <= 100 })
	if err != nil {
		return advancedOption, err
	}

	advancedOption.IgnoreMissing, err = ParseBoolArg(req, "ignoreMissing", false)
	if err != nil {
		return advancedOption, err
	}

	advancedOption.IgnoreDisruption, err = ParseBoolArg(req, "ignoreDisruption", true)
	if err != nil {
		return advancedOption, err
	}

	advancedOption.FlakeAsFailure, err = ParseBoolArg(req, "flakeAsFailure", false)
	if err != nil {
		return advancedOption, err
	}

	advancedOption.IncludeMultiReleaseAnalysis, err = ParseBoolArg(req, "includeMultiReleaseAnalysis", false)
	if err != nil {
		return advancedOption, err
	}

	// Parse key test names - these are tests that when they fail in a job,
	// all other test failures in that job are excluded from regression analysis
	advancedOption.KeyTestNames = req.URL.Query()["keyTestName"]

	return
}

func parseDateRange(allReleases []v1.Release, req *http.Request,
	releaseOpts reqopts.Release,
	startName string, endName string,
	roundingFactor, roundingOffset time.Duration,
) (reqopts.Release, error) {
	var err error

	timeStr := req.URL.Query().Get(startName)
	releaseOpts.Start, err = util.ParseCRReleaseTime(allReleases, releaseOpts.Name, timeStr, true, nil, roundingFactor, roundingOffset)
	if err != nil {
		return releaseOpts, &api.ValidationError{Message: startName + " in wrong format"}
	}

	timeStr = req.URL.Query().Get(endName)
	releaseOpts.End, err = util.ParseCRReleaseTime(allReleases, releaseOpts.Name, timeStr, false, nil, roundingFactor, roundingOffset)
	if err != nil {
		return releaseOpts, &api.ValidationError{Message: endName + " in wrong format"}
	}
	return releaseOpts, nil
}

// hasDateRangeInURL checks if date range parameters are provided in the URL
func hasDateRangeInURL(req *http.Request, startParam, endParam string) bool {
	return req.URL.Query().Get(startParam) != "" || req.URL.Query().Get(endParam) != ""
}
