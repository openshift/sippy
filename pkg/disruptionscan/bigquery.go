package disruptionscan

import (
	"context"
	"errors"
	"fmt"
	"time"

	"cloud.google.com/go/bigquery"
	"cloud.google.com/go/civil"
	log "github.com/sirupsen/logrus"
	"golang.org/x/sync/semaphore"
	"google.golang.org/api/iterator"

	"github.com/openshift/sippy/pkg/api"
	v1 "github.com/openshift/sippy/pkg/apis/sippy/v1"
	bq "github.com/openshift/sippy/pkg/bigquery"
	"github.com/openshift/sippy/pkg/bigquery/bqlabel"
)

// seriesColumns are the columns identifying a series, in the order queries select them.
const seriesColumns string = `Release, BackendName, Platform, Architecture, Topology, Network, IPMode,
    UpgradeType, MasterNodesUpdated, FeatureSet`

// These tables provide raw disruption observations and the preferred release attribution.
const (
	backendDisruptionTable string = "`openshift-ci-data-analysis.ci_data.BackendDisruption`"
	jobsTable              string = "`openshift-ci-data-analysis.ci_data.Jobs`"
)

// NewBigQueryScanner builds a scanner over the configured percentiles table and ci_data.Releases,
// caching scans in the client's cache.
func NewBigQueryScanner(client *bq.Client, cfg Config) (*Scanner, error) {
	digest, err := newConfigDigest(cfg)
	if err != nil {
		return nil, err
	}
	loader := bigQueryLoader{client: client, cfg: cfg}
	return &Scanner{
		cfg:          cfg,
		cache:        client.Cache,
		configDigest: digest,
		loaders: scanLoaders{
			releases: func(ctx context.Context) ([]v1.Release, error) {
				return api.GetReleasesFromBigQuery(ctx, client)
			},
			reportDates:   loader.reportDates,
			input:         loader.input,
			latestRawRuns: loader.latestRawRuns,
		},
		now:   time.Now,
		loads: loadLimiter{inputSlots: semaphore.NewWeighted(maxConcurrentInputLoads), timeout: sharedLoadTimeout},
	}, nil
}

// bigQueryLoader reads report percentiles and raw disruption run metadata.
type bigQueryLoader struct {
	client *bq.Client
	cfg    Config
}

// seriesRow holds the series columns, which can be NULL in the source.
type seriesRow struct {
	Release            string              `bigquery:"Release"`
	BackendName        string              `bigquery:"BackendName"`
	Platform           bigquery.NullString `bigquery:"Platform"`
	Architecture       bigquery.NullString `bigquery:"Architecture"`
	Topology           bigquery.NullString `bigquery:"Topology"`
	Network            bigquery.NullString `bigquery:"Network"`
	IPMode             bigquery.NullString `bigquery:"IPMode"`
	UpgradeType        bigquery.NullString `bigquery:"UpgradeType"`
	MasterNodesUpdated bigquery.NullString `bigquery:"MasterNodesUpdated"`
	FeatureSet         bigquery.NullString `bigquery:"FeatureSet"`
}

func (r seriesRow) key() SeriesKey {
	return SeriesKey{
		BackendName:        r.BackendName,
		Platform:           r.Platform.StringVal,
		Architecture:       r.Architecture.StringVal,
		Topology:           r.Topology.StringVal,
		Network:            r.Network.StringVal,
		IPMode:             r.IPMode.StringVal,
		UpgradeType:        r.UpgradeType.StringVal,
		MasterNodesUpdated: r.MasterNodesUpdated.StringVal,
		FeatureSet:         r.FeatureSet.StringVal,
	}
}

type percentileBQRow struct {
	seriesRow
	FromRelease  bigquery.NullString  `bigquery:"FromRelease"`
	ReportDate   civil.Date           `bigquery:"ReportDate"`
	LookbackDays int64                `bigquery:"LookbackDays"`
	JobRuns      int64                `bigquery:"JobRuns"`
	Relevance    int64                `bigquery:"Relevance"`
	P50          bigquery.NullFloat64 `bigquery:"P50"`
	P75          bigquery.NullFloat64 `bigquery:"P75"`
	P95          bigquery.NullFloat64 `bigquery:"P95"`
}

type rangeBQRow struct {
	seriesRow
	LookbackDays int64   `bigquery:"LookbackDays"`
	MinP50       float64 `bigquery:"MinP50"`
	MaxP50       float64 `bigquery:"MaxP50"`
	MinP75       float64 `bigquery:"MinP75"`
	MaxP75       float64 `bigquery:"MaxP75"`
	MinP95       float64 `bigquery:"MinP95"`
	MaxP95       float64 `bigquery:"MaxP95"`
	Reports      int64   `bigquery:"Reports"`
}

type reportDatesBQRow struct {
	Release         string     `bigquery:"Release"`
	FirstReportDate civil.Date `bigquery:"FirstReportDate"`
	// LatestReportDate is NULL in a replay when the release has no report on or before as_of.
	LatestReportDate bigquery.NullDate `bigquery:"LatestReportDate"`
}

func (l bigQueryLoader) table() string {
	return "`" + l.cfg.Source.Table + "`"
}

// reportDates reads each release's first report date over all time, so a replay can tell a release
// that had not started reporting, and its latest report date on or before as_of.
func (l bigQueryLoader) reportDates(ctx context.Context, releases []string, asOf *civil.Date) (ReportDates, error) {
	params := []bigquery.QueryParameter{{Name: "Releases", Value: releases}}
	latest := "MAX(ReportDate)"
	if asOf != nil {
		latest = "MAX(IF(ReportDate <= @AsOf, ReportDate, NULL))"
		params = append(params, bigquery.QueryParameter{Name: "AsOf", Value: *asOf})
	}
	q := l.client.Query(ctx, bqlabel.DisruptionScanLatestDates, `SELECT Release,
    MIN(ReportDate) AS FirstReportDate,
    `+latest+` AS LatestReportDate
FROM `+l.table()+`
WHERE Release IN UNNEST(@Releases)
GROUP BY Release`)
	q.Parameters = params
	rows, err := readAll[reportDatesBQRow](ctx, q)
	if err != nil {
		return ReportDates{}, err
	}
	dates := ReportDates{Latest: make(map[string]civil.Date, len(rows)), First: make(map[string]civil.Date, len(rows))}
	for _, r := range rows {
		dates.First[r.Release] = r.FirstReportDate
		if r.LatestReportDate.Valid {
			dates.Latest[r.Release] = r.LatestReportDate.Date
		}
	}
	return dates, nil
}

// rawJobUpgradeFromSeparator introduces the source release, which cannot be used for target attribution.
const rawJobUpgradeFromSeparator string = "-upgrade-from-"

// rawJobReleasePattern captures the last major.minor token before any upgrade-from suffix.
const rawJobReleasePattern string = `^(?:.*-)?([0-9]+\.[0-9]+)(?:-|$)`

// rawRunLookbackDays bounds the raw disruption partitions read by each freshness lookup.
const rawRunLookbackDays = 30

// latestRawRuns checks the 30 days ending at the cutoff, using the Jobs mapping when present
// and inferring the target release only for unmapped jobs.
func (l bigQueryLoader) latestRawRuns(ctx context.Context, releases []string, before time.Time) (map[string]time.Time, error) {
	query := l.client.Query(ctx, bqlabel.DisruptionScanLatestRawRuns, `WITH attributed_runs AS (
    SELECT COALESCE(NULLIF(jobs.Release, ''),
        REGEXP_EXTRACT(SPLIT(raw.JobName, '`+rawJobUpgradeFromSeparator+`')[OFFSET(0)], r'`+rawJobReleasePattern+`')) AS Release,
        raw.JobRunStartTime
    FROM `+backendDisruptionTable+` raw
    LEFT JOIN `+jobsTable+` jobs ON jobs.JobName = raw.JobName
    WHERE raw.JobRunStartTime >= @Since AND raw.JobRunStartTime < @Before
      AND (jobs.Release IN UNNEST(@Releases) OR NULLIF(jobs.Release, '') IS NULL)
)
SELECT Release, MAX(JobRunStartTime) AS LatestRun
FROM attributed_runs
WHERE Release IN UNNEST(@Releases)
GROUP BY Release`)
	query.Parameters = []bigquery.QueryParameter{
		{Name: "Releases", Value: releases},
		{Name: "Since", Value: before.UTC().AddDate(0, 0, -rawRunLookbackDays)},
		{Name: "Before", Value: before},
	}
	rows, err := readAll[struct {
		Release   string    `bigquery:"Release"`
		LatestRun time.Time `bigquery:"LatestRun"`
	}](ctx, query)
	if err != nil {
		return nil, err
	}
	latest := make(map[string]time.Time, len(rows))
	for _, row := range rows {
		latest[row.Release] = row.LatestRun
	}
	return latest, nil
}

func (l bigQueryLoader) input(ctx context.Context, plan Plan) (Input, error) {
	rows, err := l.percentileRows(ctx, plan)
	if err != nil {
		return Input{}, err
	}
	ranges, err := l.rangeRows(ctx, plan)
	if err != nil {
		return Input{}, err
	}
	return Input{Rows: rows, Ranges: ranges}, nil
}

// percentileRows loads current rows for the hold and freshness history windows, plus both baselines,
// in one query. FromRelease is loaded so the evaluator can admit major upgrades from the immediate
// predecessor. Only parameter names are formatted into the SQL; every value is a parameter.
func (l bigQueryLoader) percentileRows(ctx context.Context, plan Plan) ([]PercentileRow, error) {
	currentStart := plan.earliestCurrentDate(l.cfg)
	ago := l.cfg.Baselines.DaysAgo
	params := []bigquery.QueryParameter{
		{Name: "Releases", Value: plan.Releases},
		{Name: "CurrentStart", Value: currentStart},
		{Name: "ReportDate", Value: plan.ReportDate},
		{Name: "CurrentLookbacks", Value: toInt64s(plan.CurrentLookbacks)},
		{Name: "DaysAgoStart", Value: daysAgoDate(l.cfg, plan.holdStart(l.cfg))},
		{Name: "DaysAgoEnd", Value: daysAgoDate(l.cfg, plan.ReportDate)},
		{Name: "DaysAgoLookback", Value: ago.LookbackDays},
		{Name: "DaysAgoMinJobRuns", Value: ago.MinJobRuns},
	}
	prevGA := ""
	baselines := plan.PrevGAs.all()
	if len(baselines) > 0 {
		params = append(params, bigquery.QueryParameter{Name: "PrevGALookback", Value: l.cfg.Baselines.PrevGA.LookbackDays})
	}
	for i, b := range baselines {
		release, gaDate := fmt.Sprintf("PrevGARelease%d", i), fmt.Sprintf("PrevGADate%d", i)
		prevGA += fmt.Sprintf(`
   OR (Release = @%s AND ReportDate = @%s AND LookbackDays = @PrevGALookback)`, release, gaDate)
		params = append(params,
			bigquery.QueryParameter{Name: release, Value: b.Release},
			bigquery.QueryParameter{Name: gaDate, Value: b.GADate},
		)
	}
	q := l.client.Query(ctx, bqlabel.DisruptionScanPercentiles, `SELECT `+seriesColumns+`,
    FromRelease,
    ReportDate,
    CAST(LookbackDays AS INT64) AS LookbackDays,
    CAST(JobRuns AS INT64) AS JobRuns,
    CAST(Relevance AS INT64) AS Relevance,
    CAST(P50 AS FLOAT64) AS P50,
    CAST(P75 AS FLOAT64) AS P75,
    CAST(P95 AS FLOAT64) AS P95
FROM `+l.table()+`
WHERE (Release IN UNNEST(@Releases) AND ReportDate BETWEEN @CurrentStart AND @ReportDate
       AND LookbackDays IN UNNEST(@CurrentLookbacks))
   OR (Release IN UNNEST(@Releases) AND ReportDate BETWEEN @DaysAgoStart AND @DaysAgoEnd
       AND LookbackDays = @DaysAgoLookback AND JobRuns >= @DaysAgoMinJobRuns)`+prevGA)
	q.Parameters = params
	bq.LogQueryWithParamsReplaced(log.WithField("type", "DisruptionScanPercentiles"), q)

	raw, err := readAll[percentileBQRow](ctx, q)
	if err != nil {
		return nil, err
	}
	rows, skipped := toPercentileRows(raw)
	if skipped > 0 {
		log.WithField("rows", skipped).Warn("skipped disruption percentile rows with NULL, NaN or infinite percentiles")
	}
	return rows, nil
}

// toPercentileRows converts query rows, dropping and counting rows with a NULL, NaN or infinite
// percentile. Such rows cannot be compared, and a NaN would also fail JSON encoding.
func toPercentileRows(raw []percentileBQRow) ([]PercentileRow, int) {
	rows := make([]PercentileRow, 0, len(raw))
	skipped := 0
	for _, r := range raw {
		if !r.P50.Valid || !r.P75.Valid || !r.P95.Valid {
			skipped++
			continue
		}
		values := Percentiles{P50: r.P50.Float64, P75: r.P75.Float64, P95: r.P95.Float64}
		if !values.finite() {
			skipped++
			continue
		}
		rows = append(rows, PercentileRow{
			Release:      r.Release,
			FromRelease:  r.FromRelease.StringVal,
			Key:          r.key(),
			ReportDate:   r.ReportDate,
			LookbackDays: int(r.LookbackDays),
			JobRuns:      int(r.JobRuns),
			Relevance:    int(r.Relevance),
			Values:       values,
		})
	}
	return rows, skipped
}

// predecessorPair is a release and its immediate predecessor, passed to the range query as an
// array of structs.
type predecessorPair struct {
	Release     string `bigquery:"Release"`
	FromRelease string `bigquery:"FromRelease"`
}

// predecessorPairs lists the predecessor of each planned release that has one, so the range query
// admits major upgrade history the same way admitted admits current rows.
func predecessorPairs(plan Plan) []predecessorPair {
	pairs := []predecessorPair{}
	for _, r := range plan.Releases {
		if prev := plan.PreviousReleases[r]; prev != "" {
			pairs = append(pairs, predecessorPair{Release: r, FromRelease: prev})
		}
	}
	return pairs
}

// rangeRows summarizes each current series over the history window before the report date. Major
// upgrade history counts only from the release's immediate predecessor, matching admitted, so an
// excluded origin cannot widen the range a current value is checked against.
func (l bigQueryLoader) rangeRows(ctx context.Context, plan Plan) ([]RangeRow, error) {
	q := l.client.Query(ctx, bqlabel.DisruptionScanRanges, `SELECT `+seriesColumns+`,
    CAST(LookbackDays AS INT64) AS LookbackDays,
    CAST(MIN(P50) AS FLOAT64) AS MinP50, CAST(MAX(P50) AS FLOAT64) AS MaxP50,
    CAST(MIN(P75) AS FLOAT64) AS MinP75, CAST(MAX(P75) AS FLOAT64) AS MaxP75,
    CAST(MIN(P95) AS FLOAT64) AS MinP95, CAST(MAX(P95) AS FLOAT64) AS MaxP95,
    COUNT(*) AS Reports
FROM `+l.table()+` AS t
WHERE Release IN UNNEST(@Releases)
  AND LookbackDays IN UNNEST(@CurrentLookbacks)
  AND ReportDate BETWEEN @RangeStart AND @RangeEnd
  AND P50 IS NOT NULL AND P75 IS NOT NULL AND P95 IS NOT NULL
  AND NOT IS_NAN(CAST(P50 AS FLOAT64)) AND NOT IS_INF(CAST(P50 AS FLOAT64))
  AND NOT IS_NAN(CAST(P75 AS FLOAT64)) AND NOT IS_INF(CAST(P75 AS FLOAT64))
  AND NOT IS_NAN(CAST(P95 AS FLOAT64)) AND NOT IS_INF(CAST(P95 AS FLOAT64))
  AND (IFNULL(UpgradeType, '') != @MajorUpgrade
       OR EXISTS (SELECT 1 FROM UNNEST(@Predecessors) AS p
                  WHERE p.Release = t.Release AND p.FromRelease = t.FromRelease))
GROUP BY `+seriesColumns+`, LookbackDays`)
	q.Parameters = []bigquery.QueryParameter{
		{Name: "Releases", Value: plan.Releases},
		{Name: "CurrentLookbacks", Value: toInt64s(plan.CurrentLookbacks)},
		{Name: "RangeStart", Value: plan.ReportDate.AddDays(-l.cfg.History.RangeDays)},
		{Name: "RangeEnd", Value: plan.ReportDate.AddDays(-1)},
		{Name: "MajorUpgrade", Value: upgradeMajor},
		{Name: "Predecessors", Value: predecessorPairs(plan)},
	}
	raw, err := readAll[rangeBQRow](ctx, q)
	if err != nil {
		return nil, err
	}
	ranges, skipped := toRangeRows(raw)
	if skipped > 0 {
		log.WithField("ranges", skipped).Warn("skipped disruption ranges with NaN or infinite bounds")
	}
	return ranges, nil
}

// toRangeRows converts range query rows, dropping and counting any with a NaN or infinite bound.
// The query already excludes non-finite inputs, so this only guards the response's encoding.
func toRangeRows(raw []rangeBQRow) ([]RangeRow, int) {
	ranges := make([]RangeRow, 0, len(raw))
	skipped := 0
	for _, r := range raw {
		lo := Percentiles{P50: r.MinP50, P75: r.MinP75, P95: r.MinP95}
		hi := Percentiles{P50: r.MaxP50, P75: r.MaxP75, P95: r.MaxP95}
		if !lo.finite() || !hi.finite() {
			skipped++
			continue
		}
		ranges = append(ranges, RangeRow{
			Release:      r.Release,
			Key:          r.key(),
			LookbackDays: int(r.LookbackDays),
			Min:          lo,
			Max:          hi,
			Reports:      int(r.Reports),
		})
	}
	return ranges, skipped
}

func readAll[T any](ctx context.Context, q *bigquery.Query) ([]T, error) {
	it, err := bq.LoggedRead(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("error querying disruption percentiles: %w", err)
	}
	var out []T
	for {
		var row T
		err := it.Next(&row)
		if errors.Is(err, iterator.Done) {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("error reading disruption percentile row: %w", err)
		}
		out = append(out, row)
	}
}

func toInt64s(values []int) []int64 {
	out := make([]int64, len(values))
	for i, v := range values {
		out[i] = int64(v)
	}
	return out
}
