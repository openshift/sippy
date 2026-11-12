package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"slices"
	"sort"
	"strings"
	"time"

	"cloud.google.com/go/civil"
	"github.com/lib/pq"
	log "github.com/sirupsen/logrus"
	"gorm.io/gorm"
	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/openshift/sippy/pkg/api"
	"github.com/openshift/sippy/pkg/api/componentreadiness/dataprovider"
	"github.com/openshift/sippy/pkg/api/componentreadiness/utils"
	"github.com/openshift/sippy/pkg/apis/api/componentreport/crstatus"
	"github.com/openshift/sippy/pkg/apis/api/componentreport/crtest"
	"github.com/openshift/sippy/pkg/apis/api/componentreport/reqopts"
	"github.com/openshift/sippy/pkg/apis/cache"
	v1 "github.com/openshift/sippy/pkg/apis/sippy/v1"
	sippyprocessingv1 "github.com/openshift/sippy/pkg/apis/sippyprocessing/v1"
	"github.com/openshift/sippy/pkg/db"
	"github.com/openshift/sippy/pkg/db/models"
	"github.com/openshift/sippy/pkg/db/query"
	"github.com/openshift/sippy/pkg/testidentification"
)

var _ dataprovider.DataProvider = &PostgresProvider{}

// PostgresProvider implements dataprovider.DataProvider using PostgreSQL.
// Designed for local development and testing — not optimized for production scale.
type PostgresProvider struct {
	dbc   *db.DB
	cache cache.Cache
}

func NewPostgresProvider(dbc *db.DB, c cache.Cache) *PostgresProvider {
	if c == nil {
		c = &noOpCache{}
	}
	return &PostgresProvider{dbc: dbc, cache: c}
}

// noOpCache never stores or returns data; no Redis needed for local dev.
type noOpCache struct{}

func (n *noOpCache) Get(_ context.Context, _ string, _ time.Duration) ([]byte, error) {
	return nil, fmt.Errorf("cache miss")
}
func (n *noOpCache) Set(_ context.Context, _ string, _ []byte, _ time.Duration) error { return nil }

func (p *PostgresProvider) Cache() cache.Cache {
	return p.cache
}

// --- Variant helpers ---

// parseVariants splits a pq.StringArray like ["Platform:aws", "Upgrade:none"] into a map.
func parseVariants(variants pq.StringArray) map[string]string {
	result := make(map[string]string, len(variants))
	for _, v := range variants {
		if k, val, ok := strings.Cut(v, ":"); ok {
			result[k] = val
		}
	}
	return result
}

// filterByDBGroupBy returns a copy of the variant map keeping only keys in dbGroupBy.
func filterByDBGroupBy(variants map[string]string, dbGroupBy sets.Set[string]) map[string]string {
	filtered := make(map[string]string, dbGroupBy.Len())
	for k, v := range variants {
		if dbGroupBy.Has(k) {
			filtered[k] = v
		}
	}
	return filtered
}

// matchRequestedVariants checks whether a row's job variants satisfy any of
// the requested variant filters for the given testID, and returns the filtered
// key. Returns ok=false if the row should be skipped.
func matchRequestedVariants(
	testID string,
	variants map[string]string,
	requestedVariants map[string][]map[string]string,
	dbGroupBy sets.Set[string],
) (crtest.KeyWithVariants, bool) {
	if requestedForTest, ok := requestedVariants[testID]; ok {
		matched := false
		for _, rv := range requestedForTest {
			optionMatched := true
			for k, v := range rv {
				if actual, exists := variants[k]; !exists || actual != v {
					optionMatched = false
					break
				}
			}
			if optionMatched {
				matched = true
				break
			}
		}
		if !matched {
			return crtest.KeyWithVariants{}, false
		}
	}
	filtered := filterByDBGroupBy(variants, dbGroupBy)
	return crtest.KeyWithVariants{
		TestID:   testID,
		Variants: filtered,
	}, true
}

// buildRequestedVariantsMap groups requested variant filters by test ID.
func buildRequestedVariantsMap(testIDOptions []reqopts.TestIdentification) map[string][]map[string]string {
	m := map[string][]map[string]string{}
	for _, tid := range testIDOptions {
		m[tid.TestID] = append(m[tid.TestID], tid.RequestedVariants)
	}
	return m
}

// matchesIncludeVariants checks if a variant map passes the include filter.
func matchesIncludeVariants(variants map[string]string, includeVariants map[string][]string) bool {
	for key, allowed := range includeVariants {
		val, exists := variants[key]
		if !exists {
			return false
		}
		if !slices.Contains(allowed, val) {
			return false
		}
	}
	return true
}

// --- MetadataQuerier ---

func (p *PostgresProvider) QueryJobVariants(ctx context.Context, _ reqopts.RequestOptions) (crtest.JobVariants, []error) {
	variants := crtest.JobVariants{Variants: map[string][]string{}}

	var pairs []string
	err := p.dbc.DB.WithContext(ctx).Raw(`SELECT DISTINCT unnest(variants) AS pair FROM prow_jobs WHERE deleted_at IS NULL`).
		Pluck("pair", &pairs).Error
	if err != nil {
		return variants, []error{fmt.Errorf("querying job variants: %w", err)}
	}

	grouped := map[string]map[string]bool{}
	for _, pair := range pairs {
		k, v, ok := strings.Cut(pair, ":")
		if !ok {
			continue
		}
		if grouped[k] == nil {
			grouped[k] = map[string]bool{}
		}
		grouped[k][v] = true
	}

	for k, vals := range grouped {
		sorted := make([]string, 0, len(vals))
		for v := range vals {
			sorted = append(sorted, v)
		}
		sort.Strings(sorted)
		variants.Variants[k] = sorted
	}
	return variants, nil
}

func (p *PostgresProvider) QueryReleases(ctx context.Context) ([]v1.Release, error) {
	return api.GetReleasesFromDB(ctx, p.dbc)
}

func (p *PostgresProvider) QueryReleaseDates(ctx context.Context, reqOptions reqopts.RequestOptions) ([]crtest.ReleaseTimeRange, []error) {
	timeRanges, err := api.GetReleaseDatesFromDB(ctx, p.dbc, reqOptions)
	if err != nil {
		return nil, []error{err}
	}
	return timeRanges, nil
}

func (p *PostgresProvider) QueryUniqueVariantValues(ctx context.Context, _ reqopts.RequestOptions, field string, nested bool) ([]string, error) {
	if nested {
		// Return all variant key names
		var pairs []string
		err := p.dbc.DB.WithContext(ctx).Raw(`
			SELECT DISTINCT unnest(variants) AS pair FROM prow_jobs
			WHERE deleted_at IS NULL
		`).Pluck("pair", &pairs).Error
		if err != nil {
			return nil, err
		}
		keys := map[string]bool{}
		for _, pair := range pairs {
			if k, _, ok := strings.Cut(pair, ":"); ok {
				keys[k] = true
			}
		}
		result := make([]string, 0, len(keys))
		for k := range keys {
			result = append(result, k)
		}
		sort.Strings(result)
		return result, nil
	}

	// Map BQ column names to variant key names
	fieldMap := map[string]string{
		"platform": "Platform",
		"network":  "Network",
		"arch":     "Architecture",
		"upgrade":  "Upgrade",
	}
	variantKey, ok := fieldMap[field]
	if !ok {
		return []string{}, nil
	}

	var pairs []string
	err := p.dbc.DB.WithContext(ctx).Raw(`
		SELECT DISTINCT unnest(variants) AS pair FROM prow_jobs
		WHERE deleted_at IS NULL
	`).Pluck("pair", &pairs).Error
	if err != nil {
		return nil, err
	}

	vals := map[string]bool{}
	for _, pair := range pairs {
		if k, v, ok := strings.Cut(pair, ":"); ok && k == variantKey {
			vals[v] = true
		}
	}
	result := make([]string, 0, len(vals))
	for v := range vals {
		result = append(result, v)
	}
	sort.Strings(result)
	return result, nil
}

// fetchJobVariantsByIDs loads ProwJob variant maps for the given job IDs.
func (p *PostgresProvider) fetchJobVariantsByIDs(ctx context.Context, ids []uint) (map[uint]map[string]string, error) {
	if len(ids) == 0 {
		return map[uint]map[string]string{}, nil
	}

	type jobRow struct {
		ID       uint           `gorm:"column:id"`
		Variants pq.StringArray `gorm:"column:variants;type:text[]"`
	}

	var jobRows []jobRow
	q := p.dbc.DB.WithContext(ctx).Raw(`SELECT id, variants FROM prow_jobs WHERE id IN (?)`, ids)
	if err := query.ScanAll(q, &jobRows); err != nil {
		return nil, fmt.Errorf("fetching job variants: %w", err)
	}

	result := make(map[uint]map[string]string, len(jobRows))
	for _, jr := range jobRows {
		result[jr.ID] = parseVariants(jr.Variants)
	}
	return result, nil
}

// gaWindowSelection separates the requested GA window from snapshot availability.
type gaWindowSelection struct {
	matchesWindow bool
	hasSnapshot   bool
}

// baseMatchesGAWindow identifies a GA window and checks for its snapshot.
func (p *PostgresProvider) baseMatchesGAWindow(ctx context.Context, release string, baseRange query.DateRange) (gaWindowSelection, error) {
	var rd models.ReleaseDefinition
	err := p.dbc.DB.WithContext(ctx).
		Select("ga_date").
		Where("release = ?", release).
		First(&rd).Error
	if err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			log.WithError(err).WithField("release", release).
				Warn("failed to query GA date, falling back to prefix-sum query")
		}
		return gaWindowSelection{}, nil
	}
	if rd.GADate == nil {
		return gaWindowSelection{}, nil
	}

	gaDate := *rd.GADate
	if gaDate.After(civil.DateOf(time.Now().UTC())) {
		return gaWindowSelection{}, nil
	}
	if baseRange.End != utils.GAWindowEnd(gaDate) {
		return gaWindowSelection{}, nil
	}

	windowDays := gaDate.DaysSince(baseRange.Start)
	if !slices.Contains(utils.GAWindows, windowDays) {
		return gaWindowSelection{}, nil
	}

	var exists bool
	if err := p.dbc.DB.WithContext(ctx).Raw(`SELECT EXISTS (
		SELECT 1 FROM prow_ga_raw_test_data WHERE release = ? AND window_days = ?
	)`, release, windowDays).Scan(&exists).Error; err != nil {
		return gaWindowSelection{}, fmt.Errorf("checking GA snapshot for release %s and %d-day window: %w", release, windowDays, err)
	}
	return gaWindowSelection{matchesWindow: true, hasSnapshot: exists}, nil
}

func (p *PostgresProvider) QueryBaseTestStatus(ctx context.Context, reqOptions reqopts.RequestOptions) (map[string]crstatus.TestStatus, []error) {
	baseRange := query.DateRange{
		Start: civil.DateOf(reqOptions.BaseRelease.Start.UTC()),
		End:   civil.DateOf(reqOptions.BaseRelease.End.UTC()).AddDays(1),
	}
	gaWindow, err := p.baseMatchesGAWindow(ctx, reqOptions.BaseRelease.Name, baseRange)
	if err != nil {
		return nil, []error{err}
	}
	if gaWindow.hasSnapshot {
		return p.queryBaseTestStatusGA(ctx, reqOptions, baseRange)
	}
	return p.queryTestStatusPrefixSum(ctx, reqOptions,
		reqOptions.BaseRelease.Name,
		nil,
		reqOptions.VariantOption.IncludeVariants,
		baseRange)
}

// mergeCompareVariants returns a copy of includeVariants with CompareVariants
// merged in for cross-compare views. For cross-compare, IncludeVariants holds
// base-side values (e.g. Topology:[ha]) while CompareVariants holds sample-side
// values (e.g. Topology:[single]). Sample queries need the merged set.
func mergeCompareVariants(reqOptions reqopts.RequestOptions, includeVariants map[string][]string) map[string][]string {
	if len(reqOptions.VariantOption.VariantCrossCompare) == 0 {
		return includeVariants
	}
	merged := make(map[string][]string, len(includeVariants))
	for k, v := range includeVariants {
		merged[k] = v
	}
	for _, k := range reqOptions.VariantOption.VariantCrossCompare {
		if v, ok := reqOptions.VariantOption.CompareVariants[k]; ok {
			merged[k] = v
		}
	}
	return merged
}

// spotCheckTierVariant is the variant a spot-check sample uses to select its jobs. The sample replaces any
// tier the request filters on, since the request's tiers describe ordinary jobs.
const spotCheckTierVariant = "JobTier"

// spotCheckSampleVariants returns the job variant filter for a spot-check sample, and false if no job can
// match it. Spot-check results belong to the sample side of a report, so this starts from the sample-side
// variants (which for cross-compare views differ from IncludeVariants). The sample's tier replaces the
// request's. Any other variant the sample sets narrows the request's values instead, so that an explicit
// environment restriction in the request is never widened by the sample's configuration. A sample that
// selects no tier matches nothing, rather than falling back to the request's ordinary tiers.
func spotCheckSampleVariants(reqOptions reqopts.RequestOptions, sampleVariants map[string][]string) (map[string][]string, bool) {
	if len(sampleVariants[spotCheckTierVariant]) == 0 {
		return nil, false
	}
	sideVariants := mergeCompareVariants(reqOptions, reqOptions.VariantOption.IncludeVariants)
	merged := make(map[string][]string, len(sideVariants)+len(sampleVariants))
	maps.Copy(merged, sideVariants)
	for name, sampleValues := range sampleVariants {
		requestValues := merged[name]
		if name == spotCheckTierVariant || len(requestValues) == 0 {
			merged[name] = sampleValues
			continue
		}
		narrowed := slices.DeleteFunc(slices.Clone(sampleValues), func(v string) bool {
			return !slices.Contains(requestValues, v)
		})
		if len(narrowed) == 0 {
			return nil, false
		}
		merged[name] = narrowed
	}
	return merged, true
}

func (p *PostgresProvider) QueryTestStatus(
	ctx context.Context,
	reqOptions reqopts.RequestOptions,
) (baseStatus, sampleStatus map[string]crstatus.TestStatus, errs []error) {
	return p.queryCombinedTestStatus(ctx, reqOptions)
}

// --- TestDetailsQuerier ---

type testDetailRow struct {
	TestID          string         `gorm:"column:test_id"`
	TestName        string         `gorm:"column:test_name"`
	ProwJobName     string         `gorm:"column:prowjob_name"`
	ProwJobRunID    string         `gorm:"column:prowjob_run_id"`
	ProwJobURL      string         `gorm:"column:prowjob_url"`
	ProwJobStart    time.Time      `gorm:"column:prowjob_start"`
	ProwJobID       uint           `gorm:"column:prow_job_id"`
	JobLabels       pq.StringArray `gorm:"column:job_labels;type:text[]"`
	TestFailures    int            `gorm:"column:test_failures"`
	Status          int            `gorm:"column:status"`
	JiraComponent   string         `gorm:"column:jira_component"`
	JiraComponentID *uint          `gorm:"column:jira_component_id"`
}

// buildTestDetailsRunScope keeps the sample details query on the same run
// selection as its report while preserving release scoping for ordinary and
// basis details. Both timestamp predicates support the partitioned run tables.
func buildTestDetailsRunScope(release string, start, end time.Time, runFilter string, runArgs []any) (string, []any) {
	clause := `pjr.timestamp >= ? AND pjr.timestamp < ?
        AND pjrt.prow_job_run_timestamp >= ? AND pjrt.prow_job_run_timestamp < ?`
	args := []any{start, end, start, end}
	if runFilter == "" {
		clause += ` AND pjr.prow_job_release = ? AND pjrt.prow_job_run_release = ?`
		args = append(args, release, release)
	} else {
		clause += " AND " + runFilter
		args = append(args, runArgs...)
	}
	return clause, args
}

// testDetailsJobNameSQL uses releaseJobName to group PR-filtered test runs
// under their canonical release job while limiting the partitioned annotation
// lookup to the requested sample range.
func testDetailsJobNameSQL(useReleaseJobName bool, start, end time.Time) (string, string, []any) {
	if !useReleaseJobName {
		return "pj.name", "", nil
	}

	return "COALESCE(NULLIF(split_part(release_job_name.value, ',', 1), ''), pj.name)", `
LEFT JOIN prow_job_run_annotations release_job_name
    ON release_job_name.prow_job_run_id = pjr.id
    AND release_job_name.prow_job_run_release = pjr.prow_job_release
    AND release_job_name.prow_job_run_timestamp = pjr.timestamp
    AND release_job_name.key = 'releaseJobName'
    AND release_job_name.deleted_at IS NULL
    AND release_job_name.prow_job_run_timestamp >= ?
    AND release_job_name.prow_job_run_timestamp < ?`, []any{start, end}
}

func (p *PostgresProvider) queryTestDetails(ctx context.Context, release string, start, end time.Time,
	reqOptions reqopts.RequestOptions,
	includeVariants map[string][]string,
	lifecycles []string,
	runFilter string, runArgs []any, sampleReleases []string, useReleaseJobName bool) (map[string][]crstatus.TestDetailsSummary, []error) {
	if includeVariants == nil {
		includeVariants = map[string][]string{}
	}

	// MATERIALIZED CTE forces the planner to resolve test_ids first, then
	// drive prow_job_run_tests via the test_id index. Without it, the global
	// work_mem=128MB setting causes the planner to choose a prow_jobs-first
	// plan that scans ~20K runs × 30 partitions and never completes.
	testIDs := make([]string, 0, len(reqOptions.TestIDOptions))
	for _, tid := range reqOptions.TestIDOptions {
		if tid.TestID == "" {
			continue
		}
		testIDs = append(testIDs, tid.TestID)
	}

	sqlQuery := `WITH target_tests AS MATERIALIZED (
    SELECT test_id, suite_id, unique_id, jira_component, jira_component_id
    FROM test_ownerships
    WHERE staff_approved_obsolete = false`

	var args []any
	if len(testIDs) > 0 {
		sqlQuery += ` AND unique_id IN (?)`
		args = append(args, testIDs)
	}

	testFailuresExpr, testFailuresArgs := testFailuresExpression(release, start, end, lifecycles, sampleReleases)
	scope, scopeArgs := buildTestDetailsRunScope(release, start, end, runFilter, runArgs)
	jobNameExpr, jobNameJoin, jobNameArgs := testDetailsJobNameSQL(useReleaseJobName, start, end)

	sqlQuery += fmt.Sprintf(`)
SELECT
    tt.unique_id AS test_id,
    t.name AS test_name,
    %s AS prowjob_name,
    CAST(pjr.id AS TEXT) AS prowjob_run_id,
    COALESCE(pjr.url, '') AS prowjob_url,
    pjr.timestamp AS prowjob_start,
    pj.id AS prow_job_id,
    pjr.labels AS job_labels,
    %s,
    pjrt.status,
    COALESCE(tt.jira_component, '') AS jira_component,
    tt.jira_component_id
FROM target_tests tt
JOIN prow_job_run_tests pjrt ON pjrt.test_id = tt.test_id
    AND (tt.suite_id = pjrt.suite_id OR (tt.suite_id IS NULL AND pjrt.suite_id IS NULL))
JOIN prow_job_runs pjr ON pjr.id = pjrt.prow_job_run_id
    AND pjr.prow_job_release = pjrt.prow_job_run_release
    AND pjr.timestamp = pjrt.prow_job_run_timestamp
JOIN prow_jobs pj ON pj.id = pjr.prow_job_id
%s
JOIN tests t ON t.id = pjrt.test_id
WHERE %s
    AND pjrt.deleted_at IS NULL AND pjr.deleted_at IS NULL AND pj.deleted_at IS NULL
    AND (pjr.labels IS NULL OR NOT pjr.labels @> ARRAY['InfraFailure'])`, jobNameExpr, testFailuresExpr, jobNameJoin, scope)

	args = append(args, testFailuresArgs...)
	args = append(args, jobNameArgs...)
	args = append(args, scopeArgs...)
	sqlQuery, args = appendTestDetailsLifecycleFilter(sqlQuery, args, lifecycles)

	if len(includeVariants) > 0 {
		filterClause, filterArgs := buildVariantFilterClause(includeVariants)
		if filterClause != "" {
			sqlQuery += " AND pj.variant_combination_id IN (SELECT vc.id FROM variant_combinations vc WHERE " + filterClause + ")"
			args = append(args, filterArgs...)
		}
	}

	sqlQuery += " ORDER BY pjr.timestamp"

	var rows []testDetailRow
	if err := query.ScanAll(p.dbc.DB.WithContext(ctx).Raw(sqlQuery, args...), &rows); err != nil {
		return nil, []error{fmt.Errorf("querying test details: %w", err)}
	}

	dbGroupBy := reqOptions.VariantOption.DBGroupBy

	// Batch-fetch job variants for per-test requested variant filtering
	jobIDs := sets.New[uint]()
	for _, r := range rows {
		jobIDs.Insert(r.ProwJobID)
	}
	ids := jobIDs.UnsortedList()
	jobVariantMap, err := p.fetchJobVariantsByIDs(ctx, ids)
	if err != nil {
		return nil, []error{err}
	}

	requestedVariantsByTestID := buildRequestedVariantsMap(reqOptions.TestIDOptions)

	result := map[string][]crstatus.TestJobRunRows{}
	for _, row := range rows {
		variants, ok := jobVariantMap[row.ProwJobID]
		if !ok {
			continue
		}

		key, matched := matchRequestedVariants(row.TestID, variants, requestedVariantsByTestID, dbGroupBy)
		if !matched {
			continue
		}

		successCount := 0
		statsSuccessCount := 0
		flakeCount := 0
		if row.Status == int(sippyprocessingv1.TestStatusSuccess) {
			successCount = 1
			statsSuccessCount = 1
		}
		if row.Status == int(sippyprocessingv1.TestStatusFlake) {
			successCount = 1
			flakeCount = 1
		}

		var jiraComponentID *big.Rat
		if row.JiraComponentID != nil {
			jiraComponentID = new(big.Rat).SetUint64(uint64(*row.JiraComponentID))
		}

		normalizedName := utils.NormalizeProwJobName(row.ProwJobName)
		entry := crstatus.TestJobRunRows{
			TestIdentification: crstatus.TestIdentification{
				TestKey:    key,
				TestKeyStr: key.Encode(),
				TestName:   row.TestName,
			},
			JobRunIdentification: crstatus.JobRunIdentification{
				ProwJob:      row.ProwJobName,
				ProwJobRunID: row.ProwJobRunID,
				ProwJobURL:   row.ProwJobURL,
				StartTime:    row.ProwJobStart,
			},
			TestJobRunCounts: crstatus.TestJobRunCounts{
				Count:      crtest.Count{TotalCount: 1, SuccessCount: successCount, FlakeCount: flakeCount},
				StatsCount: &crtest.Count{TotalCount: 1, SuccessCount: statsSuccessCount, FlakeCount: flakeCount},
			},
			TestJobRunMetadata: crstatus.TestJobRunMetadata{
				JobLabels:       []string(row.JobLabels),
				TestFailures:    row.TestFailures,
				JiraComponent:   row.JiraComponent,
				JiraComponentID: jiraComponentID,
			},
		}

		result[normalizedName] = append(result[normalizedName], entry)
	}

	return crstatus.SummarizeTestJobRuns(result), nil
}

// testFailuresExpression returns the SQL expression and any additional query
// arguments for the test_failures column. Without a lifecycle filter, it uses
// the pre-computed prow_job_runs.test_failures count. With a filter, it returns
// a correlated subquery that counts DISTINCT test_id values matching the
// lifecycle. Ordinary requests bind the release explicitly so PostgreSQL can
// prune partitions; filtered samples bind their candidate release set and also
// correlate to the outer run's release.
func testFailuresExpression(release string, start, end time.Time, lifecycles, sampleReleases []string) (string, []any) {
	if len(lifecycles) == 0 {
		return "COALESCE(pjr.test_failures, 0) AS test_failures", nil
	}

	var releasePredicate string
	var args []any
	if sampleReleases == nil {
		releasePredicate = "lf.prow_job_run_release = ?"
		args = append(args, release)
	} else {
		releasePredicate = "lf.prow_job_run_release = ANY(?) AND lf.prow_job_run_release = pjr.prow_job_release"
		args = append(args, pq.Array(sampleReleases))
	}
	args = append(args, start, end, int(sippyprocessingv1.TestStatusFailure), pq.Array(lifecycles))

	return `(SELECT COUNT(DISTINCT lf.test_id) FROM prow_job_run_tests lf
            WHERE lf.prow_job_run_id = pjr.id
            AND ` + releasePredicate + `
            AND lf.prow_job_run_timestamp >= ? AND lf.prow_job_run_timestamp < ?
            AND lf.prow_job_run_timestamp = pjr.timestamp
            AND lf.status = ?
            AND lf.lifecycle = ANY(?)
            AND lf.deleted_at IS NULL) AS test_failures`,
		args
}

// appendTestDetailsLifecycleFilter keeps sample test details aligned with the
// lifecycle-filtered component report that selected the tests for analysis.
func appendTestDetailsLifecycleFilter(sqlQuery string, args []any, lifecycles []string) (string, []any) {
	if len(lifecycles) == 0 {
		return sqlQuery, args
	}

	return sqlQuery + " AND pjrt.lifecycle = ANY(?)", append(args, pq.Array(lifecycles))
}

func (p *PostgresProvider) QueryBaseJobRunTestStatus(ctx context.Context, reqOptions reqopts.RequestOptions) (map[string][]crstatus.TestDetailsSummary, []error) {
	baseRange := query.DateRange{Start: civil.DateOf(reqOptions.BaseRelease.Start.UTC()), End: civil.DateOf(reqOptions.BaseRelease.End.UTC()).AddDays(1)}
	gaWindow, err := p.baseMatchesGAWindow(ctx, reqOptions.BaseRelease.Name, baseRange)
	if err != nil {
		return nil, []error{err}
	}
	return p.queryBaseRunDetails(ctx, reqOptions, gaWindow)
}

func (p *PostgresProvider) queryBaseRunDetails(ctx context.Context, reqOptions reqopts.RequestOptions, gaWindow gaWindowSelection) (map[string][]crstatus.TestDetailsSummary, []error) {
	rawIncludeVariants := mergeRequestedVariants(reqOptions.VariantOption.IncludeVariants, reqOptions)
	start, end := reqOptions.BaseRelease.Start, reqOptions.BaseRelease.End
	if gaWindow.matchesWindow {
		start = civil.DateOf(start.UTC()).In(time.UTC)
		end = civil.DateOf(end.UTC()).AddDays(1).In(time.UTC)
	}
	if gaWindow.hasSnapshot {
		aggregate, errs := p.queryBaseAggregateTestDetails(ctx, reqOptions, aggregateSourceGASnapshot)
		if len(errs) > 0 || reqOptions.SkipGABaseJobRuns {
			return aggregate, errs
		}
		raw, errs := p.queryTestDetails(
			ctx, reqOptions.BaseRelease.Name, start, end,
			reqOptions, rawIncludeVariants, nil, "", nil, nil, false,
		)
		if len(errs) > 0 {
			return nil, errs
		}
		return mergeGASnapshotAndRawDetails(aggregate, raw), nil
	}
	result, errs := p.queryTestDetails(
		ctx,
		reqOptions.BaseRelease.Name,
		start, end,
		reqOptions, rawIncludeVariants, nil, "", nil, nil, false,
	)
	if len(errs) > 0 {
		return result, errs
	}
	log.WithField("release", reqOptions.BaseRelease.Name).
		Info("querying cumulative base test details")
	aggregate, aggregateErrs := p.queryBaseAggregateTestDetails(ctx, reqOptions, aggregateSourceCumulativeSummary)
	if len(aggregateErrs) > 0 {
		return result, aggregateErrs
	}
	merged, err := mergeCumulativeSummaryAndRawDetails(aggregate, result, reqOptions.BaseRelease.Name)
	if err != nil {
		return nil, []error{err}
	}
	return merged, nil
}

// mergeCumulativeSummaryAndRawDetails combines authoritative cumulative
// statistics with retained raw job-run details. A raw detail without a matching
// cumulative summary indicates the two data sources are inconsistent.
func mergeCumulativeSummaryAndRawDetails(cumulativeByNormalizedJobName, rawByNormalizedJobName map[string][]crstatus.TestDetailsSummary, release string) (map[string][]crstatus.TestDetailsSummary, error) {
	merged := make(map[string][]crstatus.TestDetailsSummary, len(cumulativeByNormalizedJobName))
	indexByIdentity := make(map[string]detailSummaryLocation)
	for normalizedJobName, summaries := range cumulativeByNormalizedJobName {
		merged[normalizedJobName] = make([]crstatus.TestDetailsSummary, len(summaries))
		for i, summary := range summaries {
			summary.JobRuns = slices.Clone(summary.JobRuns)
			merged[normalizedJobName][i] = summary
			identity := detailSummaryIdentity(summary)
			if _, exists := indexByIdentity[identity]; !exists {
				indexByIdentity[identity] = detailSummaryLocation{normalizedJobName: normalizedJobName, index: i}
			}
		}
	}

	for _, summaries := range rawByNormalizedJobName {
		for _, summary := range summaries {
			location, exists := indexByIdentity[detailSummaryIdentity(summary)]
			if !exists {
				return nil, fmt.Errorf("base test details data integrity error: raw detail has no cumulative summary (release=%s test=%s job=%s)", release, summary.TestKeyStr, summary.ProwJob)
			}
			merged[location.normalizedJobName][location.index].JobRuns = append(merged[location.normalizedJobName][location.index].JobRuns, summary.JobRuns...)
		}
	}

	return merged, nil
}

type detailSummaryLocation struct {
	normalizedJobName string
	index             int
}

// mergeGASnapshotAndRawDetails attaches raw run metadata to GA snapshot counts.
// The map keys are normalized job names, while summary identities retain stored
// Prow job names so separately stored jobs sharing a display key stay distinct.
func mergeGASnapshotAndRawDetails(snapshotByNormalizedJobName, rawByNormalizedJobName map[string][]crstatus.TestDetailsSummary) map[string][]crstatus.TestDetailsSummary {
	merged := make(map[string][]crstatus.TestDetailsSummary, len(snapshotByNormalizedJobName)+len(rawByNormalizedJobName))
	for normalizedJobName, summaries := range snapshotByNormalizedJobName {
		merged[normalizedJobName] = make([]crstatus.TestDetailsSummary, len(summaries))
		for i, summary := range summaries {
			summary.JobRuns = slices.Clone(summary.JobRuns)
			merged[normalizedJobName][i] = summary
		}
	}
	for normalizedJobName, rawSummaries := range rawByNormalizedJobName {
		summaries := merged[normalizedJobName]
		indexByIdentity := make(map[string]int, len(summaries))
		for i, summary := range summaries {
			identity := detailSummaryIdentity(summary)
			if _, exists := indexByIdentity[identity]; !exists {
				indexByIdentity[identity] = i
			}
		}
		for _, summary := range rawSummaries {
			identity := detailSummaryIdentity(summary)
			if i, exists := indexByIdentity[identity]; exists {
				summaries[i].JobRuns = append(summaries[i].JobRuns, summary.JobRuns...)
				continue
			}
			// A raw-only key has no snapshot counts, but its run metadata is useful.
			summary.Stats = crtest.Stats{}
			summary.JobRuns = slices.Clone(summary.JobRuns)
			indexByIdentity[identity] = len(summaries)
			summaries = append(summaries, summary)
		}
		merged[normalizedJobName] = summaries
	}
	return merged
}

// detailSummaryIdentity keeps snapshot and raw details distinct when jobs
// share a normalized map key but differ in their stored job names.
func detailSummaryIdentity(summary crstatus.TestDetailsSummary) string {
	return summary.TestKeyStr + "\x00" + summary.ProwJob
}

// aggregateSource selects the persisted aggregate containing base test counts.
type aggregateSource int

const (
	aggregateSourceCumulativeSummary aggregateSource = iota
	aggregateSourceGASnapshot
)

type aggregateTestDetailRow struct {
	TestID          string `gorm:"column:test_id"`
	TestName        string `gorm:"column:test_name"`
	ProwJobName     string `gorm:"column:prowjob_name"`
	ProwJobID       uint   `gorm:"column:prow_job_id"`
	JiraComponent   string `gorm:"column:jira_component"`
	JiraComponentID *uint  `gorm:"column:jira_component_id"`
	TotalCount      int    `gorm:"column:total_count"`
	SuccessCount    int    `gorm:"column:success_count"`
	FlakeCount      int    `gorm:"column:flake_count"`
}

// queryBaseAggregateTestDetails queries the selected GA snapshot or cumulative
// summary source for authoritative base counts. Aggregate rows do not contain
// individual JobRuns because those tables have no per-run identifiers.
func (p *PostgresProvider) queryBaseAggregateTestDetails(ctx context.Context, reqOptions reqopts.RequestOptions, source aggregateSource) (map[string][]crstatus.TestDetailsSummary, []error) {
	includeVariants := reqOptions.VariantOption.IncludeVariants
	if includeVariants == nil {
		includeVariants = map[string][]string{}
	}
	includeVariants = mergeRequestedVariants(includeVariants, reqOptions)

	testIDs := make([]string, 0, len(reqOptions.TestIDOptions))
	for _, tid := range reqOptions.TestIDOptions {
		if tid.TestID == "" {
			continue
		}
		testIDs = append(testIDs, tid.TestID)
	}

	cte := `WITH target_tests AS MATERIALIZED (
    SELECT test_id, suite_id, unique_id, jira_component, jira_component_id
    FROM test_ownerships
    WHERE staff_approved_obsolete = false`

	var cteArgs []any
	if len(testIDs) > 0 {
		cte += ` AND unique_id IN (?)`
		cteArgs = append(cteArgs, testIDs)
	}
	cte += ")"

	baseRange := query.DateRange{
		Start: civil.DateOf(reqOptions.BaseRelease.Start.UTC()),
		End:   civil.DateOf(reqOptions.BaseRelease.End.UTC()).AddDays(1),
	}

	var sqlQuery string
	var queryArgs []any

	if source == aggregateSourceGASnapshot {
		windowDays := baseRange.End.AddDays(-1).DaysSince(baseRange.Start)
		sqlQuery, queryArgs = p.buildAggregateGAQuery(cte, cteArgs, reqOptions.BaseRelease.Name, windowDays, includeVariants)
	} else {
		var err error
		sqlQuery, queryArgs, err = p.buildAggregatePrefixSumQuery(ctx, cte, cteArgs, reqOptions.BaseRelease.Name, baseRange, includeVariants)
		if err != nil {
			return nil, []error{err}
		}
	}

	var rows []aggregateTestDetailRow
	if err := query.ScanAll(p.dbc.DB.WithContext(ctx).Raw(sqlQuery, queryArgs...), &rows); err != nil {
		return nil, []error{fmt.Errorf("querying aggregate test details: %w", err)}
	}

	return p.processAggregateRows(ctx, rows, reqOptions)
}

func (p *PostgresProvider) buildAggregatePrefixSumQuery(ctx context.Context, cte string, cteArgs []any, release string, dateRange query.DateRange, includeVariants map[string][]string) (string, []any, error) {
	if err := query.ResolveDateRanges(ctx, p.dbc, release, &dateRange); err != nil {
		return "", nil, fmt.Errorf("resolving date ranges: %w", err)
	}
	lookupEnd := dateRange.End.AddDays(-1)
	lookupStart := dateRange.Start.AddDays(-1)

	sqlQuery := cte + `
SELECT
    tt.unique_id AS test_id,
    t.name AS test_name,
    pj.name AS prowjob_name,
    pj.id AS prow_job_id,
    COALESCE(tt.jira_component, '') AS jira_component,
    tt.jira_component_id,
    SUM(e.prefix_sum_runs - COALESCE(s.prefix_sum_runs, 0)) AS total_count,
    SUM(e.prefix_sum_successes - COALESCE(s.prefix_sum_successes, 0)) AS success_count,
    SUM(e.prefix_sum_flakes - COALESCE(s.prefix_sum_flakes, 0)) AS flake_count
FROM target_tests tt
JOIN test_cumulative_summaries e ON e.test_id = tt.test_id
    AND (e.suite_id = tt.suite_id OR (tt.suite_id IS NULL AND e.suite_id = 0))
LEFT JOIN test_cumulative_summaries s
    ON s.release = e.release AND s.test_id = e.test_id
    AND s.prow_job_id = e.prow_job_id AND s.suite_id = e.suite_id
    AND s.lifecycle = e.lifecycle
    AND s.date = ?
JOIN prow_jobs pj ON pj.id = e.prow_job_id AND pj.deleted_at IS NULL
JOIN tests t ON t.id = tt.test_id
WHERE e.release = ? AND e.date = ?`

	args := make([]any, 0, len(cteArgs)+10)
	args = append(args, cteArgs...)
	args = append(args, lookupStart, release, lookupEnd)

	if len(includeVariants) > 0 {
		filterClause, filterArgs := buildVariantFilterClause(includeVariants)
		if filterClause != "" {
			sqlQuery += " AND pj.variant_combination_id IN (SELECT vc.id FROM variant_combinations vc WHERE " + filterClause + ")"
			args = append(args, filterArgs...)
		}
	}

	sqlQuery += `
GROUP BY tt.unique_id, t.name, pj.name, pj.id, tt.jira_component, tt.jira_component_id
HAVING SUM(e.prefix_sum_runs - COALESCE(s.prefix_sum_runs, 0)) > 0`

	return sqlQuery, args, nil
}

func (p *PostgresProvider) buildAggregateGAQuery(cte string, cteArgs []any, release string, windowDays int, includeVariants map[string][]string) (string, []any) {
	sqlQuery := cte + `
SELECT
    tt.unique_id AS test_id,
    t.name AS test_name,
    pj.name AS prowjob_name,
    pj.id AS prow_job_id,
    COALESCE(tt.jira_component, '') AS jira_component,
    tt.jira_component_id,
    SUM(e.runs) AS total_count,
    SUM(e.passes) AS success_count,
    SUM(e.flakes) AS flake_count
FROM target_tests tt
JOIN prow_ga_raw_test_data e ON e.test_id = tt.test_id
    AND (e.suite_id = tt.suite_id OR (tt.suite_id IS NULL AND e.suite_id = 0))
JOIN prow_jobs pj ON pj.id = e.prow_job_id AND pj.deleted_at IS NULL
JOIN tests t ON t.id = tt.test_id
WHERE e.release = ? AND e.window_days = ?`

	args := make([]any, 0, len(cteArgs)+10)
	args = append(args, cteArgs...)
	args = append(args, release, windowDays)

	if len(includeVariants) > 0 {
		filterClause, filterArgs := buildVariantFilterClause(includeVariants)
		if filterClause != "" {
			sqlQuery += " AND pj.variant_combination_id IN (SELECT vc.id FROM variant_combinations vc WHERE " + filterClause + ")"
			args = append(args, filterArgs...)
		}
	}

	sqlQuery += `
GROUP BY tt.unique_id, t.name, pj.name, pj.id, tt.jira_component, tt.jira_component_id
HAVING SUM(e.runs) > 0`

	return sqlQuery, args
}

func (p *PostgresProvider) processAggregateRows(ctx context.Context, rows []aggregateTestDetailRow, reqOptions reqopts.RequestOptions) (map[string][]crstatus.TestDetailsSummary, []error) {
	dbGroupBy := reqOptions.VariantOption.DBGroupBy

	jobIDs := sets.New[uint]()
	for _, r := range rows {
		jobIDs.Insert(r.ProwJobID)
	}
	jobVariantMap, err := p.fetchJobVariantsByIDs(ctx, jobIDs.UnsortedList())
	if err != nil {
		return nil, []error{err}
	}

	requestedVariantsByTestID := buildRequestedVariantsMap(reqOptions.TestIDOptions)

	result := map[string][]crstatus.TestDetailsSummary{}
	for _, row := range rows {
		variants, ok := jobVariantMap[row.ProwJobID]
		if !ok {
			continue
		}

		key, matched := matchRequestedVariants(row.TestID, variants, requestedVariantsByTestID, dbGroupBy)
		if !matched {
			continue
		}

		var jiraComponentID *big.Rat
		if row.JiraComponentID != nil {
			jiraComponentID = new(big.Rat).SetUint64(uint64(*row.JiraComponentID))
		}

		normalizedJobName := utils.NormalizeProwJobName(row.ProwJobName)
		count := crtest.Count{TotalCount: row.TotalCount, SuccessCount: row.SuccessCount, FlakeCount: row.FlakeCount}
		stats := count.ToTestStats(false)
		entry := crstatus.TestDetailsSummary{
			TestKey:         key,
			TestKeyStr:      key.Encode(),
			ProwJob:         row.ProwJobName,
			TestName:        row.TestName,
			Stats:           stats,
			JiraComponent:   row.JiraComponent,
			JiraComponentID: jiraComponentID,
		}

		result[normalizedJobName] = append(result[normalizedJobName], entry)
	}

	return result, nil
}

func (p *PostgresProvider) QuerySampleJobRunTestStatus(ctx context.Context, reqOptions reqopts.RequestOptions,
	includeVariants map[string][]string,
	start, end time.Time) (map[string][]crstatus.TestDetailsSummary, []error) {
	runFilter, runArgs, err := buildSamplePullRequestAndPayloadRunFilter(reqOptions.SampleRelease, start, end)
	if err != nil {
		return nil, []error{err}
	}
	sampleReleases, lookupErr := findSampleReleases(ctx, p.dbc.DB, reqOptions.SampleRelease, start, end)
	if lookupErr != nil {
		return nil, []error{lookupErr}
	}
	sampleReleaseFilter, sampleReleaseArgs := buildSampleRunReleasePartitionFilter(sampleReleases, "pjrt")
	if sampleReleaseFilter != "" {
		runFilter += " AND " + sampleReleaseFilter
		runArgs = append(runArgs, sampleReleaseArgs...)
	}

	result, errs := p.queryTestDetails(
		ctx,
		reqOptions.SampleRelease.Name,
		start, end,
		reqOptions, mergeCompareVariants(reqOptions, includeVariants), reqOptions.Lifecycles, runFilter, runArgs,
		sampleReleases, reqOptions.SampleRelease.PullRequestOptions != nil,
	)
	return result, errs
}

// --- JobQuerier ---

func (p *PostgresProvider) QueryJobRuns(ctx context.Context, reqOptions reqopts.RequestOptions,
	release string, start, end time.Time) (map[string]dataprovider.JobRunStats, error) {

	type jobRunRow struct {
		JobName    string `gorm:"column:job_name"`
		TotalRuns  int    `gorm:"column:total_runs"`
		Successful int    `gorm:"column:successful_runs"`
	}

	var rows []jobRunRow
	err := query.ScanAll(p.dbc.DB.WithContext(ctx).Raw(`
		SELECT
			pj.name AS job_name,
			COUNT(DISTINCT pjr.id) AS total_runs,
			COUNT(DISTINCT CASE WHEN pjr.succeeded THEN pjr.id END) AS successful_runs
		FROM prow_jobs pj
		JOIN prow_job_runs pjr ON pjr.prow_job_id = pj.id
		WHERE pj.release = ?
			AND pjr.timestamp >= ? AND pjr.timestamp < ?
			AND pjr.prow_job_release = ?
			AND pj.deleted_at IS NULL AND pjr.deleted_at IS NULL
			AND (pj.name LIKE 'periodic-%%' OR pj.name LIKE 'release-%%' OR pj.name LIKE 'aggregator-%%')
		GROUP BY pj.name
		ORDER BY pj.name
	`, release, start, end, release), &rows)
	if err != nil {
		return nil, fmt.Errorf("querying job runs: %w", err)
	}

	// Apply variant filtering in Go
	includeVariants := reqOptions.VariantOption.IncludeVariants
	if includeVariants == nil {
		includeVariants = map[string][]string{}
	}

	// Fetch variants for all jobs
	jobNames := make([]string, 0, len(rows))
	for _, r := range rows {
		jobNames = append(jobNames, r.JobName)
	}
	jobVariantMap := map[string]map[string]string{}
	if len(jobNames) > 0 {
		type jvRow struct {
			Name     string         `gorm:"column:name"`
			Variants pq.StringArray `gorm:"column:variants;type:text[]"`
		}
		var jvRows []jvRow
		if err := query.ScanAll(p.dbc.DB.WithContext(ctx).Raw(`SELECT name, variants FROM prow_jobs WHERE name IN (?) AND deleted_at IS NULL`, jobNames), &jvRows); err != nil {
			return nil, fmt.Errorf("fetching job variants: %w", err)
		}
		for _, jr := range jvRows {
			jobVariantMap[jr.Name] = parseVariants(jr.Variants)
		}
	}

	results := map[string]dataprovider.JobRunStats{}
	for _, row := range rows {
		if variants, ok := jobVariantMap[row.JobName]; ok {
			if !matchesIncludeVariants(variants, includeVariants) {
				continue
			}
		}
		passRate := 0.0
		if row.TotalRuns > 0 {
			passRate = float64(row.Successful) / float64(row.TotalRuns) * 100
		}
		results[row.JobName] = dataprovider.JobRunStats{
			JobName:        row.JobName,
			TotalRuns:      row.TotalRuns,
			SuccessfulRuns: row.Successful,
			PassRate:       passRate,
		}
	}

	return results, nil
}

func (p *PostgresProvider) QueryJobVariantValues(ctx context.Context, _ reqopts.RequestOptions, jobNames []string,
	variantKeys []string) (map[string]map[string]string, error) {

	if len(jobNames) == 0 {
		return map[string]map[string]string{}, nil
	}

	type jvRow struct {
		Name     string         `gorm:"column:name"`
		Variants pq.StringArray `gorm:"column:variants;type:text[]"`
	}

	var rows []jvRow
	if err := query.ScanAll(p.dbc.DB.WithContext(ctx).Raw(`SELECT name, variants FROM prow_jobs WHERE name IN (?) AND deleted_at IS NULL`, jobNames), &rows); err != nil {
		return nil, fmt.Errorf("querying job variant values: %w", err)
	}

	keyFilter := map[string]bool{}
	for _, k := range variantKeys {
		keyFilter[k] = true
	}

	results := map[string]map[string]string{}
	for _, row := range rows {
		parsed := parseVariants(row.Variants)
		if len(keyFilter) > 0 {
			filtered := map[string]string{}
			for k, v := range parsed {
				if keyFilter[k] {
					filtered[k] = v
				}
			}
			results[row.Name] = filtered
		} else {
			results[row.Name] = parsed
		}
	}
	return results, nil
}

func (p *PostgresProvider) LookupJobVariants(ctx context.Context, _ reqopts.RequestOptions, jobName string) (map[string]string, error) {
	type jvRow struct {
		Variants pq.StringArray `gorm:"column:variants;type:text[]"`
	}

	var row jvRow
	err := query.ScanAll(p.dbc.DB.WithContext(ctx).Raw(`SELECT variants FROM prow_jobs WHERE name = ? AND deleted_at IS NULL LIMIT 1`, jobName), &row)
	if err != nil {
		return nil, fmt.Errorf("looking up job variants: %w", err)
	}
	return parseVariants(row.Variants), nil
}

// QuerySpotCheckTestStatus queries the [sig-sippy] openshift-tests should work
// synthetic test for spot-check jobs, returning test status entries keyed by
// synthetic spot-check test IDs. Component and Capability are derived from
// the job's variants rather than from test_ownerships.
func (p *PostgresProvider) QuerySpotCheckTestStatus(
	ctx context.Context,
	reqOptions reqopts.RequestOptions,
	sampleName string,
	includeVariants map[string][]string,
	start, end time.Time,
) (map[string]crstatus.TestStatus, error) {

	dbGroupBy := reqOptions.VariantOption.DBGroupBy

	variantFilter, ok := spotCheckSampleVariants(reqOptions, includeVariants)
	if !ok {
		return nil, nil
	}
	filterClause, filterArgs := buildVariantFilterClause(variantFilter)
	if filterClause == "" {
		return nil, nil
	}

	sqlQuery := `
		SELECT
			pj.id AS prow_job_id,
			pj.variants,
			COUNT(*) AS total_count,
			COUNT(CASE WHEN pjrt.status IN (1, 13) THEN 1 END) AS success_count,
			MAX(CASE WHEN pjrt.status NOT IN (1, 13) THEN pjr.timestamp END) AS last_failure
		FROM prow_job_run_tests pjrt
		JOIN prow_job_runs pjr ON pjr.id = pjrt.prow_job_run_id
			AND pjr.prow_job_release = pjrt.prow_job_run_release
			AND pjr.timestamp = pjrt.prow_job_run_timestamp
		JOIN prow_jobs pj ON pj.id = pjr.prow_job_id
		JOIN tests t ON t.id = pjrt.test_id
		WHERE t.name = ?
			AND pj.release = ?
			AND pjr.timestamp >= ? AND pjr.timestamp < ?
			AND pjr.prow_job_release = ?
			AND pjrt.prow_job_run_release = ?
			AND pjrt.prow_job_run_timestamp >= ? AND pjrt.prow_job_run_timestamp < ?
			AND pjrt.deleted_at IS NULL AND pjr.deleted_at IS NULL AND pj.deleted_at IS NULL
			AND pj.variant_combination_id IN (
				SELECT vc.id FROM variant_combinations vc WHERE ` + filterClause + `
			)
		GROUP BY pj.id, pj.variants`

	release := reqOptions.SampleRelease.Name
	var args []any
	args = append(args,
		testidentification.OpenShiftTestsName,
		release, start, end, release, release, start, end,
	)
	args = append(args, filterArgs...)

	type spotCheckRow struct {
		ProwJobID    uint           `gorm:"column:prow_job_id"`
		Variants     pq.StringArray `gorm:"column:variants"`
		TotalCount   int            `gorm:"column:total_count"`
		SuccessCount int            `gorm:"column:success_count"`
		LastFailure  sql.NullTime   `gorm:"column:last_failure"`
	}

	var rows []spotCheckRow
	if err := query.ScanAll(p.dbc.DB.WithContext(ctx).Raw(sqlQuery, args...), &rows); err != nil {
		return nil, fmt.Errorf("querying spot-check test status: %w", err)
	}

	// Aggregate by component + capability + DBGroupBy variants
	type groupKey struct {
		component  string
		capability string
		variants   string
	}
	type groupData struct {
		component    string
		capability   string
		variants     map[string]string
		totalCount   int
		successCount int
		lastFailure  time.Time
	}
	groups := map[groupKey]*groupData{}

	for _, row := range rows {
		jobVariants := parseVariants(row.Variants)
		component := jobVariants["Component"]
		capability := jobVariants["Capability"]
		if component == "" || capability == "" {
			continue
		}
		if !spotCheckMatchesTestFilters(reqOptions, crtest.SpotCheckTestID(sampleName, component, capability), capability) {
			continue
		}

		filteredVariants := filterByDBGroupBy(jobVariants, dbGroupBy)
		key := groupKey{
			component:  component,
			capability: capability,
			variants:   fmt.Sprintf("%v", filteredVariants),
		}

		g, ok := groups[key]
		if !ok {
			g = &groupData{
				component:  component,
				capability: capability,
				variants:   filteredVariants,
			}
			groups[key] = g
		}
		g.totalCount += row.TotalCount
		g.successCount += row.SuccessCount
		if row.LastFailure.Valid && row.LastFailure.Time.After(g.lastFailure) {
			g.lastFailure = row.LastFailure.Time
		}
	}

	result := make(map[string]crstatus.TestStatus, len(groups))
	for _, g := range groups {
		testID := crtest.SpotCheckTestID(sampleName, g.component, g.capability)
		testKey := crtest.KeyWithVariants{
			TestID:   testID,
			Variants: g.variants,
		}
		keyStr := testKey.Encode()

		result[keyStr] = crstatus.TestStatus{
			TestID:       testID,
			TestName:     crtest.SpotCheckTestName(g.component, g.capability),
			Component:    g.component,
			Capabilities: []string{g.capability},
			Variants:     g.variants,
			Count: crtest.Count{
				TotalCount:   g.totalCount,
				SuccessCount: g.successCount,
			},
			LastFailure: g.lastFailure,
		}
	}

	log.WithField("sampleName", sampleName).
		WithField("groups", len(result)).
		Info("spot-check query completed")
	return result, nil
}

// spotCheckMatchesTestFilters applies the requested capability and exact test filters to a synthetic
// spot-check result. The regular status queries filter on these in SQL before the report is built, and
// spot-check results are merged in afterwards, so without this they would bypass those filters.
// The component filter is intentionally not applied here, matching the regular queries, which leave it
// to report generation.
func spotCheckMatchesTestFilters(reqOptions reqopts.RequestOptions, testID, capability string) bool {
	if len(reqOptions.Capabilities) > 0 &&
		!slices.ContainsFunc(reqOptions.Capabilities, func(c string) bool { return strings.EqualFold(c, capability) }) {
		return false
	}
	if len(reqOptions.TestIDOptions) == 1 {
		tid := reqOptions.TestIDOptions[0]
		if tid.TestID != "" && tid.TestID != testID {
			return false
		}
		if tid.Capability != "" && !strings.EqualFold(tid.Capability, capability) {
			return false
		}
	}
	return true
}

// QuerySpotCheckTestDetails returns per-job-run test details for a spot-check
// synthetic test ID, used for drill-down into individual job runs.
func (p *PostgresProvider) QuerySpotCheckTestDetails(
	ctx context.Context,
	reqOptions reqopts.RequestOptions,
	syntheticTestID string,
	includeVariants map[string][]string,
	requestedVariants map[string]string,
	start, end time.Time,
) (map[string][]crstatus.TestDetailsSummary, error) {

	dbGroupBy := reqOptions.VariantOption.DBGroupBy

	variantFilter, ok := spotCheckSampleVariants(reqOptions, includeVariants)
	if !ok {
		return nil, nil
	}
	filterClause, filterArgs := buildVariantFilterClause(variantFilter)
	if filterClause == "" {
		return nil, nil
	}

	release := reqOptions.SampleRelease.Name

	sqlQuery := `
		SELECT
			pj.id AS prow_job_id,
			pj.name AS prowjob_name,
			pj.variants,
			pjrt.status,
			pjr.url AS prow_job_url,
			CAST(pjr.id AS TEXT) AS prow_job_run_id,
			pjr.timestamp AS start_time,
			pjr.test_failures
		FROM prow_job_run_tests pjrt
		JOIN prow_job_runs pjr ON pjr.id = pjrt.prow_job_run_id
			AND pjr.prow_job_release = pjrt.prow_job_run_release
			AND pjr.timestamp = pjrt.prow_job_run_timestamp
		JOIN prow_jobs pj ON pj.id = pjr.prow_job_id
		JOIN tests t ON t.id = pjrt.test_id
		WHERE t.name = ?
			AND pj.release = ?
			AND pjr.timestamp >= ? AND pjr.timestamp < ?
			AND pjr.prow_job_release = ?
			AND pjrt.prow_job_run_release = ?
			AND pjrt.prow_job_run_timestamp >= ? AND pjrt.prow_job_run_timestamp < ?
			AND pjrt.deleted_at IS NULL AND pjr.deleted_at IS NULL AND pj.deleted_at IS NULL
			AND pj.variant_combination_id IN (
				SELECT vc.id FROM variant_combinations vc WHERE ` + filterClause + `
			)
		ORDER BY pjr.timestamp`

	var args []any
	args = append(args,
		testidentification.OpenShiftTestsName,
		release, start, end, release, release, start, end,
	)
	args = append(args, filterArgs...)

	type detailRow struct {
		ProwJobID    uint           `gorm:"column:prow_job_id"`
		ProwJobName  string         `gorm:"column:prowjob_name"`
		Variants     pq.StringArray `gorm:"column:variants"`
		Status       int            `gorm:"column:status"`
		ProwJobURL   string         `gorm:"column:prow_job_url"`
		ProwJobRunID string         `gorm:"column:prow_job_run_id"`
		StartTime    time.Time      `gorm:"column:start_time"`
		TestFailures int            `gorm:"column:test_failures"`
	}

	var rows []detailRow
	if err := query.ScanAll(p.dbc.DB.WithContext(ctx).Raw(sqlQuery, args...), &rows); err != nil {
		return nil, fmt.Errorf("querying spot-check test details: %w", err)
	}

	// Parse component and capability from the synthetic test ID to filter
	// results to only the specific spot-check group being drilled into.
	_, wantComponent, wantCapability := crtest.ParseSpotCheckTestID(syntheticTestID)

	result := map[string][]crstatus.TestDetailsSummary{}
	for _, row := range rows {
		jobVariants := parseVariants(row.Variants)

		// Filter by component/capability from the synthetic test ID
		if !strings.EqualFold(jobVariants["Component"], wantComponent) ||
			!strings.EqualFold(jobVariants["Capability"], wantCapability) {
			continue
		}

		// Filter by requested variants (environment dimensions like Platform/Network)
		if requestedVariants != nil {
			match := true
			for k, v := range requestedVariants {
				if jobVariants[k] != v {
					match = false
					break
				}
			}
			if !match {
				continue
			}
		}

		filteredVariants := filterByDBGroupBy(jobVariants, dbGroupBy)

		testKey := crtest.KeyWithVariants{
			TestID:   syntheticTestID,
			Variants: filteredVariants,
		}

		successCount := 0
		if row.Status == 1 || row.Status == 13 {
			successCount = 1
		}
		failCount := 1 - successCount

		normalizedName := utils.NormalizeProwJobName(row.ProwJobName)
		entry := crstatus.TestDetailsSummary{
			TestKey:    testKey,
			TestKeyStr: testKey.Encode(),
			ProwJob:    normalizedName,
			TestName:   crtest.SpotCheckTestName(jobVariants["Component"], jobVariants["Capability"]),
			Stats:      crtest.NewTestStats(successCount, failCount, 0, false),
			JobRuns: []crstatus.JobRunDetail{
				{
					ProwJobRunID: row.ProwJobRunID,
					ProwJobURL:   row.ProwJobURL,
					StartTime:    row.StartTime,
					Count:        crtest.Count{TotalCount: 1, SuccessCount: successCount},
					TestFailures: row.TestFailures,
				},
			},
		}

		result[normalizedName] = append(result[normalizedName], entry)
	}

	return result, nil
}
