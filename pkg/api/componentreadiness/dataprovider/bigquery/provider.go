package bigquery

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/bigquery"
	log "github.com/sirupsen/logrus"
	"google.golang.org/api/iterator"
	"k8s.io/apimachinery/pkg/util/sets"

	apiPkg "github.com/openshift/sippy/pkg/api"
	"github.com/openshift/sippy/pkg/api/componentreadiness/dataprovider"
	"github.com/openshift/sippy/pkg/apis/api/componentreport/crstatus"
	"github.com/openshift/sippy/pkg/apis/api/componentreport/crtest"
	"github.com/openshift/sippy/pkg/apis/api/componentreport/reqopts"
	apiCache "github.com/openshift/sippy/pkg/apis/cache"
	v1 "github.com/openshift/sippy/pkg/apis/sippy/v1"
	bqcachedclient "github.com/openshift/sippy/pkg/bigquery"
	"github.com/openshift/sippy/pkg/bigquery/bqlabel"
	"github.com/openshift/sippy/pkg/util/param"
)

var _ dataprovider.DataProvider = &BigQueryProvider{}

// BigQueryProvider implements dataprovider.DataProvider using Google BigQuery
// as the backing data store, wrapping the existing query generators.
type BigQueryProvider struct {
	client *bqcachedclient.Client
}

func NewBigQueryProvider(client *bqcachedclient.Client) *BigQueryProvider {
	return &BigQueryProvider{client: client}
}

// Client returns the underlying BigQuery client for callers that still need direct access
// during the migration period.
func (p *BigQueryProvider) Client() *bqcachedclient.Client {
	return p.client
}

func (p *BigQueryProvider) Cache() apiCache.Cache {
	return p.client.Cache
}

// --- TestStatusQuerier ---

func (p *BigQueryProvider) QueryBaseTestStatus(ctx context.Context, reqOptions reqopts.RequestOptions) (map[string]crstatus.TestStatus, []error) {
	allJobVariants, errs := p.QueryJobVariants(ctx, reqOptions)
	if len(errs) > 0 {
		return nil, errs
	}

	generator := NewBaseQueryGenerator(p.client, reqOptions, allJobVariants)
	result, errs := apiPkg.GetDataFromCacheOrGenerate[crstatus.ReportTestStatus](
		ctx, p.client.Cache, reqOptions.CacheOption,
		apiPkg.NewCacheSpec(generator, "BaseTestStatus~", &reqOptions.BaseRelease.End),
		generator.QueryTestStatus, crstatus.ReportTestStatus{})
	if len(errs) > 0 {
		return nil, errs
	}
	return result.BaseStatus, nil
}

func (p *BigQueryProvider) querySampleTestStatus(ctx context.Context, reqOptions reqopts.RequestOptions) (map[string]crstatus.TestStatus, []error) {
	allJobVariants, errs := p.QueryJobVariants(ctx, reqOptions)
	if len(errs) > 0 {
		return nil, errs
	}

	generator := NewSampleQueryGenerator(p.client, reqOptions, allJobVariants,
		reqOptions.VariantOption.IncludeVariants,
		reqOptions.SampleRelease.Start, reqOptions.SampleRelease.End)
	result, errs := apiPkg.GetDataFromCacheOrGenerate[crstatus.ReportTestStatus](
		ctx, p.client.Cache, reqOptions.CacheOption,
		apiPkg.NewCacheSpec(generator, "SampleTestStatus~", &reqOptions.SampleRelease.End),
		generator.QueryTestStatus, crstatus.ReportTestStatus{})
	if len(errs) > 0 {
		return nil, errs
	}
	return result.SampleStatus, nil
}

func (p *BigQueryProvider) QueryTestStatus(ctx context.Context, reqOptions reqopts.RequestOptions) (baseStatus, sampleStatus map[string]crstatus.TestStatus, errs []error) {
	var baseErrs, sampleErrs []error
	var wg sync.WaitGroup
	wg.Go(func() {
		baseStatus, baseErrs = p.QueryBaseTestStatus(ctx, reqOptions)
	})
	wg.Go(func() {
		sampleStatus, sampleErrs = p.querySampleTestStatus(ctx, reqOptions)
	})
	wg.Wait()
	errs = append(errs, baseErrs...)
	errs = append(errs, sampleErrs...)
	if len(errs) > 0 {
		return nil, nil, errs
	}
	return baseStatus, sampleStatus, nil
}

// --- TestDetailsQuerier ---

func (p *BigQueryProvider) QueryBaseJobRunTestStatus(ctx context.Context, reqOptions reqopts.RequestOptions) (map[string][]crstatus.TestDetailsSummary, []error) {
	allJobVariants, errs := p.QueryJobVariants(ctx, reqOptions)
	if len(errs) > 0 {
		return nil, errs
	}

	generator := NewBaseTestDetailsQueryGenerator(
		log.WithField("func", "QueryBaseJobRunTestStatus"),
		p.client, reqOptions, allJobVariants,
		reqOptions.BaseRelease.Name, reqOptions.BaseRelease.Start, reqOptions.BaseRelease.End,
		reqOptions.TestIDOptions)

	result, errs := apiPkg.GetDataFromCacheOrGenerate[crstatus.TestJobRunStatuses](
		ctx, p.client.Cache, reqOptions.CacheOption,
		apiPkg.NewCacheSpec(generator, "BaseJobRunTestStatusV3~", &reqOptions.BaseRelease.End),
		generator.QueryTestStatus, crstatus.TestJobRunStatuses{})
	if len(errs) > 0 {
		return nil, errs
	}
	return result.BaseStatus, nil
}

func (p *BigQueryProvider) QuerySampleJobRunTestStatus(ctx context.Context, reqOptions reqopts.RequestOptions,
	includeVariants map[string][]string,
	start, end time.Time) (map[string][]crstatus.TestDetailsSummary, []error) {
	allJobVariants, errs := p.QueryJobVariants(ctx, reqOptions)
	if len(errs) > 0 {
		return nil, errs
	}

	generator := NewSampleTestDetailsQueryGenerator(p.client, reqOptions, allJobVariants, includeVariants, start, end)
	result, errs := apiPkg.GetDataFromCacheOrGenerate[crstatus.TestJobRunStatuses](
		ctx, p.client.Cache, reqOptions.CacheOption,
		apiPkg.NewCacheSpec(generator, "SampleJobRunTestStatusV4~", &end),
		generator.QueryTestStatus, crstatus.TestJobRunStatuses{})
	if len(errs) > 0 {
		return nil, errs
	}
	return result.SampleStatus, nil
}

// --- MetadataQuerier ---

type jobVariantsCacheKey struct {
	Dataset string
}

// QueryJobVariants reuses the provider cache while honoring the caller's
// read-only cache options during source comparisons.
func (p *BigQueryProvider) QueryJobVariants(ctx context.Context, reqOptions reqopts.RequestOptions) (crtest.JobVariants, []error) {
	return apiPkg.GetDataFromCacheOrGenerate[crtest.JobVariants](
		ctx, p.client.Cache, jobVariantsCacheOptions(reqOptions),
		apiPkg.NewCacheSpec(jobVariantsCacheKey{Dataset: p.client.Dataset}, "BQJobVariants~", nil),
		p.queryJobVariantsFromBQ, crtest.JobVariants{})
}

// jobVariantsCacheOptions preserves explicit refresh and write policy while
// allowing cache reads for the variants lookup, which has no query end date.
func jobVariantsCacheOptions(reqOptions reqopts.RequestOptions) apiCache.RequestOptions {
	options := reqOptions.CacheOption
	options.RefreshRecent = false
	return options
}

func (p *BigQueryProvider) queryJobVariantsFromBQ(ctx context.Context) (crtest.JobVariants, []error) {
	variants := crtest.JobVariants{Variants: map[string][]string{}}
	queryString := fmt.Sprintf(`SELECT variant_name, ARRAY_AGG(DISTINCT variant_value ORDER BY variant_value) AS variant_values
					FROM
						%s.job_variants
					WHERE
						variant_value!=""
					GROUP BY
						variant_name`, p.client.Dataset)
	q := p.client.Query(ctx, bqlabel.CRJobVariants, queryString)
	it, err := q.Read(ctx)
	if err != nil {
		log.WithError(err).Errorf("error querying variants from bigquery")
		return variants, []error{err}
	}

	floatVariants := sets.New("FromRelease", "FromReleaseMajor", "FromReleaseMinor", "Release", "ReleaseMajor", "ReleaseMinor")
	for {
		row := crstatus.JobVariant{}
		err := it.Next(&row)
		if err == iterator.Done {
			break
		}
		if err != nil {
			log.WithError(err).Error("error fetching variants from bigquery")
			return variants, []error{err}
		}

		if floatVariants.Has(row.VariantName) {
			sort.Slice(row.VariantValues, func(i, j int) bool {
				iStrings := strings.Split(row.VariantValues[i], ".")
				jStrings := strings.Split(row.VariantValues[j], ".")
				for idx, iString := range iStrings {
					if idx >= len(jStrings) {
						return false
					}
					if iValue, err := strconv.ParseInt(iString, 10, 32); err == nil {
						if jValue, err := strconv.ParseInt(jStrings[idx], 10, 32); err == nil {
							if iValue != jValue {
								return iValue < jValue
							}
						}
					}
				}
				return len(iStrings) < len(jStrings)
			})
		}
		variants.Variants[row.VariantName] = row.VariantValues
	}
	return variants, nil
}

func (p *BigQueryProvider) QueryReleaseDates(ctx context.Context, reqOptions reqopts.RequestOptions) ([]crtest.ReleaseTimeRange, []error) {
	return GetReleaseDatesFromBigQuery(ctx, p.client, reqOptions)
}

func (p *BigQueryProvider) QueryReleases(ctx context.Context) ([]v1.Release, error) {
	return apiPkg.GetReleasesFromBigQuery(ctx, p.client)
}

func (p *BigQueryProvider) QueryUniqueVariantValues(ctx context.Context, _ reqopts.RequestOptions, field string, nested bool) ([]string, error) {
	unnest := ""
	if nested {
		unnest = fmt.Sprintf(", UNNEST(%s) nested", field)
		field = "nested"
	}

	queryString := fmt.Sprintf(`SELECT
						DISTINCT %s as name
					FROM
						%s.junit %s
					WHERE
						modified_time > DATETIME_SUB(CURRENT_DATETIME(), INTERVAL 60 DAY)
					ORDER BY
						name`, field, p.client.Dataset, unnest)

	q := p.client.Query(ctx, bqlabel.CRJunitColumnCount, queryString)
	return getSingleColumnResultToSlice(ctx, q)
}

// --- JobQuerier ---

func (p *BigQueryProvider) QueryJobRuns(ctx context.Context, reqOptions reqopts.RequestOptions,
	release string, start, end time.Time) (map[string]dataprovider.JobRunStats, error) {
	allJobVariants, errs := p.QueryJobVariants(ctx, reqOptions)
	if len(errs) > 0 {
		return nil, fmt.Errorf("fetching job variants: %w", errors.Join(errs...))
	}

	joinVariants := ""
	for _, v := range sortedKeys(allJobVariants.Variants) {
		cleanV := param.Cleanse(v)
		joinVariants += fmt.Sprintf(
			"LEFT JOIN %s.job_variants jv_%s ON jobs.prowjob_job_name = jv_%s.job_name AND jv_%s.variant_name = '%s'\n",
			p.client.Dataset, cleanV, cleanV, cleanV, cleanV)
	}

	variantFilters := ""
	var params []bigquery.QueryParameter

	includeVariants := reqOptions.VariantOption.IncludeVariants
	if includeVariants == nil {
		includeVariants = map[string][]string{}
	}
	for _, group := range sortedKeys(includeVariants) {
		cleanGroup := param.Cleanse(group)
		paramName := fmt.Sprintf("variantGroup_%s", cleanGroup)
		variantFilters += fmt.Sprintf(" AND (jv_%s.variant_value IN UNNEST(@%s))", cleanGroup, paramName)
		params = append(params, bigquery.QueryParameter{
			Name:  paramName,
			Value: includeVariants[group],
		})
	}

	queryString := fmt.Sprintf(`
		SELECT
			jobs.prowjob_job_name AS job_name,
			COUNT(DISTINCT jobs.prowjob_build_id) AS total_runs,
			COUNT(DISTINCT IF(jobs.prowjob_state = 'success', jobs.prowjob_build_id, NULL)) AS successful_runs
		FROM %s.jobs jobs
		%s
		WHERE jobs.prowjob_start >= DATETIME(@From)
			AND jobs.prowjob_start < DATETIME(@To)
			AND jv_Release.variant_value = @Release
			AND (jobs.prowjob_job_name LIKE 'periodic-%%' OR jobs.prowjob_job_name LIKE 'release-%%' OR jobs.prowjob_job_name LIKE 'aggregator-%%')
			%s
		GROUP BY jobs.prowjob_job_name
		ORDER BY jobs.prowjob_job_name
	`, p.client.Dataset, joinVariants, variantFilters)

	params = append(params,
		bigquery.QueryParameter{Name: "From", Value: start},
		bigquery.QueryParameter{Name: "To", Value: end},
		bigquery.QueryParameter{Name: "Release", Value: release},
	)

	q := p.client.Query(ctx, bqlabel.CRViewJobs, queryString)
	q.Parameters = params

	it, err := q.Read(ctx)
	if err != nil {
		return nil, fmt.Errorf("error executing view jobs query: %w", err)
	}

	type jobRunRow struct {
		JobName    string `bigquery:"job_name"`
		TotalRuns  int    `bigquery:"total_runs"`
		Successful int    `bigquery:"successful_runs"`
	}

	results := map[string]dataprovider.JobRunStats{}
	for {
		var row jobRunRow
		err := it.Next(&row)
		if err == iterator.Done {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("error reading view jobs row: %w", err)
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

func (p *BigQueryProvider) QueryJobVariantValues(ctx context.Context, _ reqopts.RequestOptions, jobNames []string,
	variantKeys []string) (map[string]map[string]string, error) {
	if len(jobNames) == 0 {
		return map[string]map[string]string{}, nil
	}

	queryString := fmt.Sprintf(`
		SELECT job_name, variant_name, variant_value
		FROM %s.job_variants
		WHERE job_name IN UNNEST(@JobNames)
			AND variant_name IN UNNEST(@VariantNames)
	`, p.client.Dataset)

	q := p.client.Query(ctx, bqlabel.CRViewJobs, queryString)
	q.Parameters = []bigquery.QueryParameter{
		{Name: "JobNames", Value: jobNames},
		{Name: "VariantNames", Value: variantKeys},
	}

	it, err := q.Read(ctx)
	if err != nil {
		return nil, fmt.Errorf("error querying job variant values: %w", err)
	}

	type variantRow struct {
		JobName      string `bigquery:"job_name"`
		VariantName  string `bigquery:"variant_name"`
		VariantValue string `bigquery:"variant_value"`
	}

	results := map[string]map[string]string{}
	for {
		var row variantRow
		err := it.Next(&row)
		if err == iterator.Done {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("error reading job variant row: %w", err)
		}
		if results[row.JobName] == nil {
			results[row.JobName] = map[string]string{}
		}
		results[row.JobName][row.VariantName] = row.VariantValue
	}
	return results, nil
}

func (p *BigQueryProvider) LookupJobVariants(ctx context.Context, _ reqopts.RequestOptions, jobName string) (map[string]string, error) {
	queryString := fmt.Sprintf(`
		SELECT variant_name, variant_value
		FROM %s.job_variants
		WHERE job_name = @JobName
	`, p.client.Dataset)

	q := p.client.Query(ctx, bqlabel.CRViewJobs, queryString)
	q.Parameters = []bigquery.QueryParameter{
		{Name: "JobName", Value: jobName},
	}

	it, err := q.Read(ctx)
	if err != nil {
		return nil, fmt.Errorf("error querying job variants: %w", err)
	}

	type row struct {
		VariantName  string `bigquery:"variant_name"`
		VariantValue string `bigquery:"variant_value"`
	}

	variants := map[string]string{}
	for {
		var r row
		err := it.Next(&r)
		if err == iterator.Done {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("error reading variant row: %w", err)
		}
		variants[r.VariantName] = r.VariantValue
	}
	return variants, nil
}

// --- SpotCheckQuerier ---

func (p *BigQueryProvider) QuerySpotCheckTestStatus(_ context.Context, _ reqopts.RequestOptions,
	_ string, _ map[string][]string, _, _ time.Time) (map[string]crstatus.TestStatus, error) {
	return nil, nil
}

func (p *BigQueryProvider) QuerySpotCheckTestDetails(_ context.Context, _ reqopts.RequestOptions,
	_ string, _ map[string][]string, _ map[string]string, _, _ time.Time) (map[string][]crstatus.TestDetailsSummary, error) {
	return nil, nil
}

// --- JobCoverageQuerier ---

// QueryJobCoverageRuns returns nothing: job coverage analysis is implemented for PostgreSQL only.
func (p *BigQueryProvider) QueryJobCoverageRuns(_ context.Context, _ reqopts.RequestOptions) ([]crstatus.JobCoverageRun, error) {
	return nil, nil
}

// --- Helpers ---

func getSingleColumnResultToSlice(ctx context.Context, q *bigquery.Query) ([]string, error) {
	names := []string{}
	it, err := q.Read(ctx)
	if err != nil {
		log.WithError(err).Error("error querying from bigquery")
		return names, err
	}
	for {
		row := struct{ Name string }{}
		err := it.Next(&row)
		if err == iterator.Done {
			break
		}
		if err != nil {
			log.WithError(err).Error("error parsing row from bigquery")
			return names, err
		}
		names = append(names, row.Name)
	}
	return names, nil
}
