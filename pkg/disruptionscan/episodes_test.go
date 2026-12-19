package disruptionscan

import (
	"context"
	"slices"
	"testing"
	"time"

	"cloud.google.com/go/civil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/semaphore"
	"k8s.io/apimachinery/pkg/util/sets"

	v1 "github.com/openshift/sippy/pkg/apis/sippy/v1"
)

func TestConfirmedQuiet(t *testing.T) {
	for _, test := range []struct {
		name    string
		remove  func(PercentileRow) bool
		jobRuns int
		current map[int]Percentiles
		quiet   bool
	}{
		{name: "complete and below threshold", jobRuns: 100, quiet: true},
		{name: "no previous GA baseline", jobRuns: 100, remove: func(row PercentileRow) bool { return row.Release == gaRelease }, quiet: true},
		{name: "no days ago baseline", jobRuns: 100, remove: func(row PercentileRow) bool { return row.LookbackDays == 14 }, quiet: true},
		{name: "no usable baseline", jobRuns: 100, remove: func(row PercentileRow) bool { return row.Release == gaRelease || row.LookbackDays == 14 }},
		{name: "no current long lookback", jobRuns: 100, remove: func(row PercentileRow) bool { return row.LookbackDays == 7 }},
		{name: "below relevance", jobRuns: 1},
		{name: "missing hold evidence cannot rule out a match", jobRuns: 100, current: map[int]Percentiles{0: {P50: 1, P75: 12, P95: 1}},
			remove: func(row PercentileRow) bool { return row.ReportDate == date(reportDay).AddDays(-1) }},
		{name: "assessable hold interval rules out a match", jobRuns: 100, current: map[int]Percentiles{0: {P50: 1, P75: 12, P95: 1}}, quiet: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newFixture(t).series(awsKey, test.jobRuns, test.current)
			if test.remove != nil {
				fixture.rows = slices.DeleteFunc(fixture.rows, test.remove)
			}
			quiet := sets.New[EpisodeKey]()
			evaluatePlan(fixture.cfg, fixture.plan(false), Input{Rows: fixture.rows}, date(reportDay).In(time.UTC), quiet)
			assert.Equal(t, test.quiet, quiet.Has(EpisodeKey{Release: trackedRelease, SeriesKey: awsKey}))
		})
	}
}

func TestDaysAgoSeriesCanQualifyThenBeQuietWithoutPreviousGA(t *testing.T) {
	for _, qualifies := range []bool{true, false} {
		fixture := newFixture(t)
		current := map[int]Percentiles{}
		if qualifies {
			current[0] = Percentiles{P50: 50, P75: 50, P95: 50}
		}
		fixture.series(awsKey, 100, current)
		fixture.rows = slices.DeleteFunc(fixture.rows, func(row PercentileRow) bool { return row.Release == gaRelease })
		quiet := sets.New[EpisodeKey]()
		scan := evaluatePlan(fixture.cfg, fixture.plan(false), Input{Rows: fixture.rows}, date(reportDay).In(time.UTC), quiet)
		if qualifies {
			require.Len(t, scan.Series, 1)
			for _, match := range scan.Series[0].Matches {
				assert.Equal(t, BaselineDaysAgo, match.Baseline)
			}
		} else {
			assert.Empty(t, scan.Series)
		}
		assert.Equal(t, !qualifies, quiet.Has(EpisodeKey{Release: trackedRelease, SeriesKey: awsKey}))
	}
}

func TestEpisodeScansPinsReportDateAndGAMetadata(t *testing.T) {
	fixture := newFixture(t).series(awsKey, 100, nil)
	day := date(reportDay)
	var bounds []civil.Date
	scanner := Scanner{
		cfg: fixture.cfg,
		now: func() time.Time { return day.AddDays(1).In(time.UTC) },
		loaders: scanLoaders{
			releases: func(context.Context) ([]v1.Release, error) {
				return []v1.Release{
					{Release: trackedRelease, Capabilities: map[v1.ReleaseCapability]bool{v1.DisruptionTrackingCap: true}},
					{Release: gaRelease, GADate: &gaDate, Capabilities: map[v1.ReleaseCapability]bool{v1.MetricsCap: true}},
				}, nil
			},
			reportDates: func(_ context.Context, _ []string, bound *civil.Date) (ReportDates, error) {
				bounds = append(bounds, *bound)
				return ReportDates{Latest: map[string]civil.Date{trackedRelease: day}}, nil
			},
			input: func(_ context.Context, _ Plan) (Input, error) { return Input{Rows: fixture.rows}, nil },
		},
		loads: loadLimiter{inputSlots: semaphore.NewWeighted(1), timeout: time.Minute},
	}
	plan, err := scanner.EpisodeScans(t.Context())
	require.NoError(t, err)
	assert.Equal(t, day, plan.Latest)
	assert.True(t, plan.Graduated.Has(gaRelease))
	current, err := plan.Evaluate(t.Context(), day)
	require.NoError(t, err)
	assert.False(t, current.Scan.Replay)
	assert.True(t, current.GA.Has(gaRelease), "GA closure works even if a release lost tracking capability")
	assert.True(t, current.Quiet.Has(EpisodeKey{Release: trackedRelease, SeriesKey: awsKey}))
	historical, err := plan.Evaluate(t.Context(), day.AddDays(-1))
	require.NoError(t, err)
	assert.True(t, historical.Scan.Replay)
	assert.Equal(t, day.AddDays(-1), *historical.Scan.ReportDate)
	assert.Equal(t, []civil.Date{day.AddDays(1), day.AddDays(-1)}, bounds)
	assert.Equal(t, fixture.cfg.Episodes, scanner.EpisodeSettings())
}

func TestEpisodeScansReturnsGAWithNoTrackedReleases(t *testing.T) {
	today := date(reportDay)
	tomorrow := today.AddDays(1)
	scanner := Scanner{
		now: func() time.Time { return today.In(time.UTC) },
		loaders: scanLoaders{
			releases: func(context.Context) ([]v1.Release, error) {
				return []v1.Release{
					{Release: gaRelease, GADate: &today},
					{Release: trackedRelease, GADate: &tomorrow},
					{Release: "untracked"},
				}, nil
			},
		},
	}
	plan, err := scanner.EpisodeScans(t.Context())
	require.NoError(t, err)
	assert.True(t, plan.Latest.IsZero())
	assert.Equal(t, sets.New(gaRelease), plan.Graduated)
	assert.Nil(t, plan.Evaluate)
}
