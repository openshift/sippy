package main

import (
	"database/sql"
	stderrors "errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"cloud.google.com/go/civil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	componentreadiness "github.com/openshift/sippy/pkg/api/componentreadiness"
	"github.com/openshift/sippy/pkg/api/componentreadiness/utils"
	apitype "github.com/openshift/sippy/pkg/apis/api"
	"github.com/openshift/sippy/pkg/apis/api/componentreport/reqopts"
	v1 "github.com/openshift/sippy/pkg/apis/sippyprocessing/v1"
	"github.com/openshift/sippy/pkg/db"
	"github.com/openshift/sippy/pkg/db/models"
	"github.com/openshift/sippy/pkg/flags"
)

// TestSeedDisruptionReport checks the seed's report-date evidence and recovery inputs.
func TestSeedDisruptionReport(t *testing.T) {
	date := civil.Date{Year: 2026, Month: time.December, Day: 17}
	previousGA := date.AddDays(-57)
	for _, test := range []struct {
		name              string
		consoleQualifies  bool
		qualifying, quiet int
	}{
		{name: "initial console spike", consoleQualifies: true, qualifying: 3},
		{name: "console returns to baseline", qualifying: 2, quiet: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			report := seedDisruptionReport(date, previousGA, test.consoleQualifies)
			require.Len(t, report.Scan.Series, test.qualifying)
			require.Len(t, report.Quiet, test.quiet)
			assert.Equal(t, &date, report.Scan.ReportDate)
			assert.Equal(t, test.qualifying, report.Scan.Releases[0].Coverage.Qualifying)
			for _, series := range report.Scan.Series {
				match, delta := series.Matches[0], series.Deltas[0]
				assert.Equal(t, previousGA, delta.Compare.ReportDate)
				assert.Equal(t, match.DeltaSeconds, delta.Current.P95-delta.Compare.Values.P95)
				assert.Equal(t, series.Severity, match.DeltaSeconds/match.ThresholdSeconds)
			}
		})
	}
}

// defaultRounding is the serving default, which seed-data also uses unless overridden.
var defaultRounding = flags.NewCRTimeRoundingFlags()

// testSeedViews loads the real seed views file so tests follow the view the seed reads.
func testSeedViews(t *testing.T) apitype.SippyViews {
	t.Helper()
	views, err := loadSeedViews(filepath.Join("..", "..", syntheticViewsFile))
	require.NoError(t, err)
	return views
}

// testSeedClock builds the seed clock the command would build at now with the given rounding.
func testSeedClock(t *testing.T, views apitype.SippyViews, now time.Time, factor, offset time.Duration) seedClock {
	t.Helper()
	clock, err := newSeedClock(now, flags.CRTimeRoundingFlags{Factor: factor, Offset: offset}, views)
	require.NoError(t, err)
	return clock
}

// tallySeededStatuses counts the statuses seededTestStatus assigns across all of counts.total results.
func tallySeededStatuses(counts testCount) map[int]int {
	got := map[int]int{}
	for i := 0; i < counts.total; i++ {
		got[seededTestStatus(i, counts)]++
	}
	return got
}

// assertStatusTally checks a status tally holds exactly the passes, flakes and failures counts declared.
func assertStatusTally(t *testing.T, counts testCount, got map[int]int, surface string) {
	t.Helper()
	assert.Equal(t, counts.success-counts.flake, got[int(v1.TestStatusSuccess)], "%s passes", surface)
	assert.Equal(t, counts.flake, got[int(v1.TestStatusFlake)], "%s flakes", surface)
	assert.Equal(t, counts.total-counts.success, got[int(v1.TestStatusFailure)], "%s failures", surface)
}

// assertSeededStatusCounts checks seededTestStatus produces exactly the declared counts.
func assertSeededStatusCounts(t *testing.T, counts testCount) {
	t.Helper()
	assertStatusTally(t, counts, tallySeededStatuses(counts), "seeded")
}

func TestSeedClockWindow4_22(t *testing.T) {
	views := testSeedViews(t)
	tests := []struct {
		name      string
		now       time.Time
		factor    time.Duration
		offset    time.Duration
		wantStart time.Time
		wantEnd   time.Time
	}{
		{
			name:      "just after 04:00 boundary ends at 04:00",
			now:       time.Date(2026, 11, 4, 7, 30, 0, 0, time.UTC),
			factor:    defaultRounding.Factor,
			offset:    defaultRounding.Offset,
			wantStart: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
			wantEnd:   time.Date(2026, 11, 4, 4, 0, 0, 0, time.UTC),
		},
		{
			name:      "before first boundary of the day ends at previous day 16:00",
			now:       time.Date(2026, 11, 4, 2, 0, 0, 0, time.UTC),
			factor:    defaultRounding.Factor,
			offset:    defaultRounding.Offset,
			wantStart: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
			wantEnd:   time.Date(2026, 11, 3, 16, 0, 0, 0, time.UTC),
		},
		{
			name:      "exactly on 16:00 boundary",
			now:       time.Date(2026, 11, 4, 16, 0, 0, 0, time.UTC),
			factor:    defaultRounding.Factor,
			offset:    defaultRounding.Offset,
			wantStart: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
			wantEnd:   time.Date(2026, 11, 4, 16, 0, 0, 0, time.UTC),
		},
		{
			name:      "late evening ends at 16:00",
			now:       time.Date(2026, 11, 4, 23, 59, 0, 0, time.UTC),
			factor:    defaultRounding.Factor,
			offset:    defaultRounding.Offset,
			wantStart: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
			wantEnd:   time.Date(2026, 11, 4, 16, 0, 0, 0, time.UTC),
		},
		{
			name:      "non-UTC input is normalized",
			now:       time.Date(2026, 11, 4, 3, 30, 0, 0, time.FixedZone("EST", -5*3600)),
			factor:    defaultRounding.Factor,
			offset:    defaultRounding.Offset,
			wantStart: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
			wantEnd:   time.Date(2026, 11, 4, 4, 0, 0, 0, time.UTC),
		},
		{
			name:      "daily rounding at midnight UTC ends at today 00:00",
			now:       time.Date(2026, 11, 4, 7, 30, 0, 0, time.UTC),
			factor:    24 * time.Hour,
			offset:    0,
			wantStart: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
			wantEnd:   time.Date(2026, 11, 4, 0, 0, 0, 0, time.UTC),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clock := testSeedClock(t, views, tt.now, tt.factor, tt.offset)
			assert.Equal(t, time.UTC, clock.now.Location(), "clock time must be normalized to UTC")
			start, end := clock.window("4.22")
			assert.Equal(t, tt.wantStart, start)
			assert.Equal(t, tt.wantEnd, end)
		})
	}
}

func TestSeedClockWindowHistoricalReleases(t *testing.T) {
	views := testSeedViews(t)
	clock := testSeedClock(t, views, time.Date(2026, 11, 4, 7, 30, 0, 0, time.UTC), defaultRounding.Factor, defaultRounding.Offset)
	tests := []struct {
		release   string
		wantStart time.Time
		wantEnd   time.Time
	}{
		{release: "4.21", wantStart: time.Date(2026, 9, 5, 7, 0, 0, 0, time.UTC), wantEnd: time.Date(2026, 10, 5, 7, 0, 0, 0, time.UTC)},
		{release: "4.20", wantStart: time.Date(2026, 7, 7, 7, 0, 0, 0, time.UTC), wantEnd: time.Date(2026, 8, 6, 7, 0, 0, 0, time.UTC)},
		{release: "4.19", wantStart: time.Date(2026, 5, 8, 7, 0, 0, 0, time.UTC), wantEnd: time.Date(2026, 6, 7, 7, 0, 0, 0, time.UTC)},
		{release: "4.18", wantStart: time.Date(2026, 10, 21, 7, 0, 0, 0, time.UTC), wantEnd: time.Date(2026, 11, 4, 7, 0, 0, 0, time.UTC)},
	}
	for _, tt := range tests {
		t.Run(tt.release, func(t *testing.T) {
			start, end := clock.window(tt.release)
			assert.Equal(t, tt.wantStart, start)
			assert.Equal(t, tt.wantEnd, end)
		})
	}
}

func TestNewSeedClockRequiresSampleView(t *testing.T) {
	_, err := newSeedClock(time.Now(), defaultRounding, apitype.SippyViews{})
	assert.ErrorContains(t, err, seedSampleView)
}

func TestSeededRegressionOpened(t *testing.T) {
	views := testSeedViews(t)
	tests := []struct {
		name       string
		now        time.Time
		release    string
		wantOpened time.Time
	}{
		{
			name:       "4.22 opens at the start of the three day sample window",
			now:        time.Date(2026, 11, 4, 7, 30, 0, 0, time.UTC),
			release:    "4.22",
			wantOpened: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
		},
		{
			name:       "4.22 just after midnight still leaves whole days before today",
			now:        time.Date(2026, 11, 4, 0, 5, 0, 0, time.UTC),
			release:    "4.22",
			wantOpened: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
		},
		{
			name:       "4.21 opens at the start of its historical window",
			now:        time.Date(2026, 11, 4, 7, 30, 0, 0, time.UTC),
			release:    "4.21",
			wantOpened: time.Date(2026, 9, 5, 7, 0, 0, 0, time.UTC),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clock := testSeedClock(t, views, tt.now, defaultRounding.Factor, defaultRounding.Offset)
			opened := seededRegressionOpened(clock, tt.release)
			assert.Equal(t, tt.wantOpened, opened)

			// Force close requires opened < resolved, and a user picks a resolution date before today.
			today := civil.DateOf(tt.now.UTC()).In(time.UTC)
			resolved := today.Add(-24 * time.Hour)
			assert.True(t, opened.Before(resolved), "opened %v should precede representative resolution %v", opened, resolved)
		})
	}
}

func TestSeededTestStatusCounts(t *testing.T) {
	tests := []struct {
		name   string
		counts testCount
	}{
		{name: "extreme regression arm64", counts: testCount{200, 170, 0}},
		{name: "extreme regression amd64", counts: testCount{200, 140, 0}},
		{name: "all passing", counts: testCount{100, 100, 0}},
		{name: "all failing", counts: testCount{10, 0, 0}},
		{name: "with flakes", counts: testCount{100, 90, 7}},
		{name: "single run failing", counts: testCount{1, 0, 0}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertSeededStatusCounts(t, tt.counts)
		})
	}
}

func TestSyntheticGASeedReleasesDropsImportedReleases(t *testing.T) {
	gaDate := civil.Date{Year: 2024, Month: 1, Day: 1}
	got := syntheticGASeedReleases([]models.ReleaseDefinition{
		{Release: "4.21", GADate: &gaDate},
		{Release: "4.18", GADate: &gaDate},
		{Release: "9.99", GADate: &gaDate},
	})
	require.Len(t, got, 1, "only releases this seed run creates may be refreshed")
	assert.Equal(t, "4.21", got[0].Release)
}

func TestFixtureReleasesWithoutRows(t *testing.T) {
	rows := []models.ProwGARawTestDatum{
		{Release: "4.20"},
		{Release: "4.20"},
	}
	missing := fixtureReleasesWithoutRows([]models.ReleaseDefinition{
		{Release: "4.21"},
		{Release: "4.20"},
		{Release: "4.19"},
	}, rows)
	assert.Equal(t, []string{"4.19", "4.21"}, missing, "releases without generated rows are reported in sorted order")
}

func TestRequiresGAFixture(t *testing.T) {
	tests := []struct {
		name            string
		windowErr       error
		hasEligibleRows bool
		wantFixture     bool
		wantErr         error
	}{
		{
			name:        "incomplete window needs fixtures",
			windowErr:   db.ErrGARawWindowIncomplete,
			wantFixture: true,
		},
		{
			// selectGAFixtureReleases passes hasEligibleRows=true when the coverage check
			// fails, because it cannot evaluate eligibility then. An incomplete window must
			// still produce a fixture.
			name:            "wrapped incomplete window ignores eligible-row check",
			windowErr:       fmt.Errorf("checking window: %w", db.ErrGARawWindowIncomplete),
			hasEligibleRows: true,
			wantFixture:     true,
		},
		{
			name:        "complete but empty window needs fixtures",
			wantFixture: true,
		},
		{
			name:            "complete window with eligible rows preserves raw data",
			hasEligibleRows: true,
		},
		{
			name:      "unexpected window error is returned",
			windowErr: stderrors.New("catalog unavailable"),
			wantErr:   stderrors.New("catalog unavailable"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotFixture, err := requiresGAFixture(tt.windowErr, tt.hasEligibleRows)
			assert.Equal(t, tt.wantFixture, gotFixture)
			if tt.wantErr != nil {
				assert.ErrorContains(t, err, tt.wantErr.Error())
				return
			}
			assert.NoError(t, err)
		})
	}
}

// With no results to distribute, the guard must report success rather than divide by zero.
func TestSeededTestStatusZeroRuns(t *testing.T) {
	assert.Equal(t, int(v1.TestStatusSuccess), seededTestStatus(0, testCount{0, 0, 0}))
}

// Every synthetic spec must still produce exactly its declared counts.
func TestSeededTestStatusMatchesSyntheticSpecs(t *testing.T) {
	for _, ts := range syntheticTests {
		for jobTpl, releaseCounts := range ts.jobCounts {
			for release, counts := range releaseCounts {
				t.Run(fmt.Sprintf("%s %s %s", ts.testID, jobTpl, release), func(t *testing.T) {
					assertSeededStatusCounts(t, counts)
				})
			}
		}
	}
}

// Failures and flakes must be spread across the window, not concentrated in the latest runs.
func TestSeededTestStatusSpreads(t *testing.T) {
	const slice int = 40
	tests := []struct {
		name         string
		counts       testCount
		wantFailures int
		wantFlakes   int
	}{
		{name: "failures only", counts: testCount{200, 170, 0}, wantFailures: 6, wantFlakes: 0},
		{name: "failures and flakes", counts: testCount{200, 170, 10}, wantFailures: 6, wantFlakes: 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for from := 0; from+slice <= tt.counts.total; from += slice {
				got := map[int]int{}
				for i := from; i < from+slice; i++ {
					got[seededTestStatus(i, tt.counts)]++
				}
				assert.Equal(t, tt.wantFailures, got[int(v1.TestStatusFailure)], "failures in runs [%d,%d)", from, from+slice)
				assert.Equal(t, tt.wantFlakes, got[int(v1.TestStatusFlake)], "flakes in runs [%d,%d)", from, from+slice)
			}
		})
	}
}

func TestSeededRunTimestamps(t *testing.T) {
	start := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 11, 4, 4, 0, 0, 0, time.UTC)
	tests := []struct {
		name  string
		count int
	}{
		{name: "runs plus infra runs", count: 200 + seededInfraRuns},
		{name: "single run", count: 1},
		{name: "zero runs", count: 0},
		{name: "negative count", count: -1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts := seededRunTimestamps(start, end, tt.count)
			if tt.count <= 0 {
				assert.Nil(t, ts)
				return
			}
			require.Len(t, ts, tt.count)
			assert.Equal(t, start, ts[0])
			interval := end.Sub(start) / time.Duration(tt.count)
			for i, tm := range ts {
				assert.False(t, tm.Before(start), "run %d before start", i)
				assert.True(t, tm.Before(end), "run %d not before end", i)
				if i > 0 {
					assert.Equal(t, interval, tm.Sub(ts[i-1]), "spacing before run %d", i)
				}
			}
		})
	}
}

// TestSeedClockWindow4_22SampleConsistentAcrossSurfaces models how the component report
// (whole UTC days through the sample end date) and test details (exact run
// timestamps up to the rounded sample end) count the seeded 4.22 results, and
// checks both see the same intended counts for the life of the seed: at seed
// time, and later the same day as rounding boundaries pass. The server's sample
// window comes from the seed view through the server's own parser, so a change to
// the view or the parser that the seed does not follow fails here. The server and
// the seed share the rounding settings, so each config is applied to both.
func TestSeedClockWindow4_22SampleConsistentAcrossSurfaces(t *testing.T) {
	const runCount int = 200
	views := testSeedViews(t)
	sampleRelease, err := seedViewSampleRelease(views, seedSampleView)
	require.NoError(t, err)

	roundings := []struct {
		name   string
		factor time.Duration
		offset time.Duration
	}{
		{name: "default 12h/4h", factor: defaultRounding.Factor, offset: defaultRounding.Offset},
		{name: "daily 24h/0h", factor: 24 * time.Hour, offset: 0},
	}
	countCases := []struct {
		name   string
		counts testCount
	}{
		{name: "regression without flakes", counts: testCount{200, 170, 0}}, // test-extreme-regression on aws/arm64/ovn
		{name: "regression with flakes", counts: testCount{200, 170, 9}},
	}
	seedTimes := []time.Time{
		time.Date(2026, 11, 4, 7, 30, 0, 0, time.UTC), // reported reproduction: sample end 04:00
		time.Date(2026, 11, 4, 2, 0, 0, 0, time.UTC),
		time.Date(2026, 11, 4, 4, 0, 0, 0, time.UTC),
		time.Date(2026, 11, 4, 15, 59, 0, 0, time.UTC),
		time.Date(2026, 11, 4, 16, 0, 0, 0, time.UTC),
		time.Date(2026, 11, 4, 23, 0, 0, 0, time.UTC),
	}
	laterOffsets := []time.Duration{0, time.Hour, 5 * time.Hour}

	for _, rounding := range roundings {
		for _, cc := range countCases {
			counts := cc.counts
			for _, seedAt := range seedTimes {
				clock := testSeedClock(t, views, seedAt, rounding.factor, rounding.offset)
				start, end := clock.window(sampleRelease.Name)
				timestamps := seededRunTimestamps(start, end, runCount+seededInfraRuns)

				for _, later := range laterOffsets {
					queryAt := seedAt.Add(later)
					if civil.DateOf(queryAt) != civil.DateOf(seedAt) {
						continue // the start-of-window day moves at midnight; reseed is expected
					}
					name := rounding.name + "/" + cc.name + "/" + seedAt.Format(time.RFC3339) + "+" + later.String()
					t.Run(name, func(t *testing.T) {
						server, err := utils.GetViewReleaseOptionsAt(queryAt, nil, "sample", sampleRelease, rounding.factor, rounding.offset)
						require.NoError(t, err)
						assertSurfacesAgree(t, server, counts, timestamps)
					})
				}
			}
		}
	}
}

// assertSurfacesAgree tallies seeded results the way the report (whole days) and test details
// (exact timestamps) select them from the server's sample window, and checks both match counts.
func assertSurfacesAgree(t *testing.T, server reqopts.Release, counts testCount, timestamps []time.Time) {
	t.Helper()
	startDate, endDate := civil.DateOf(server.Start), civil.DateOf(server.End)
	report, details := map[int]int{}, map[int]int{}
	for i := 0; i < counts.total; i++ {
		status := seededTestStatus(i, counts)
		d := civil.DateOf(timestamps[i])
		if !d.Before(startDate) && !d.After(endDate) {
			report[status]++
		}
		if !timestamps[i].Before(server.Start) && !timestamps[i].After(server.End) {
			details[status]++
		}
	}
	assertStatusTally(t, counts, report, "report")
	assertStatusTally(t, counts, details, "details")
}

// historicalSeedReleases returns the releases a seeded historical regression is recorded against:
// the seed sample release and the basis release of the seed's first view.
func historicalSeedReleases(t *testing.T, views apitype.SippyViews, seed historicalRegressionSeed) (sample, basis string) {
	t.Helper()
	require.NotEmpty(t, seed.views)
	clock := testSeedClock(t, views, time.Date(2026, 9, 29, 0, 0, 0, 0, time.UTC), defaultRounding.Factor, defaultRounding.Offset)
	view, ok := componentreadiness.FindViewByName(seed.views[0], views.ComponentReadiness)
	require.True(t, ok, "seed view %s not found", seed.views[0])
	return clock.sample.Name, view.BaseRelease.Name
}

// withFailing returns a copy of seed with different failing-window counts.
func withFailing(seed historicalRegressionSeed, failing testCount) historicalRegressionSeed {
	seed.failing = failing
	return seed
}

func TestBuildHistoricalRegression(t *testing.T) {
	views := testSeedViews(t)
	opened := time.Date(2026, 9, 26, 0, 0, 0, 0, time.UTC)
	lastFailure := time.Date(2026, 9, 28, 17, 30, 0, 0, time.UTC)
	closed := time.Date(2026, 9, 29, 0, 0, 0, 0, time.UTC)

	tests := []struct {
		name            string
		seed            historicalRegressionSeed
		wantVariants    []string
		wantViews       []string
		wantMaxFailures int
	}{
		{
			name:            "regression tracked in two views",
			seed:            historicalRegressionSeeds[0],
			wantVariants:    []string{"Architecture:amd64", "FeatureSet:default", "Installer:ipi", "LayeredProduct:none", "Network:ovn", "Platform:gcp", "Suite:parallel", "Topology:ha", "Upgrade:none"},
			wantViews:       []string{"4.22-main", "4.22-gcp-only"},
			wantMaxFailures: 15,
		},
		{
			name:            "regression tracked in one view",
			seed:            historicalRegressionSeeds[1],
			wantVariants:    []string{"Architecture:amd64", "FeatureSet:default", "Installer:ipi", "LayeredProduct:none", "Network:ovn", "Platform:aws", "Suite:parallel", "Topology:ha", "Upgrade:none"},
			wantViews:       []string{"4.22-main"},
			wantMaxFailures: 30,
		},
		{
			name:            "flakes count toward success",
			seed:            withFailing(historicalRegressionSeeds[0], testCount{60, 55, 5}),
			wantVariants:    []string{"Architecture:amd64", "FeatureSet:default", "Installer:ipi", "LayeredProduct:none", "Network:ovn", "Platform:gcp", "Suite:parallel", "Topology:ha", "Upgrade:none"},
			wantViews:       []string{"4.22-main", "4.22-gcp-only"},
			wantMaxFailures: 5,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec, ok := findSyntheticTest(tt.seed.testID)
			require.True(t, ok)
			release, basis := historicalSeedReleases(t, views, tt.seed)
			reg, err := buildHistoricalRegression(tt.seed, spec, views, release, opened, lastFailure, closed)
			require.NoError(t, err)

			assert.Equal(t, release, reg.Release)
			assert.Equal(t, basis, reg.BaseRelease)
			assert.Equal(t, spec.testID, reg.TestID)
			assert.Equal(t, spec.testName, reg.TestName)
			assert.Equal(t, spec.component, reg.Component)
			assert.Equal(t, spec.capabilities[0], reg.Capability)
			assert.Equal(t, tt.wantVariants, []string(reg.Variants))
			assert.Equal(t, opened, reg.Opened)
			assert.Equal(t, sql.NullTime{Valid: true, Time: closed}, reg.Closed)
			assert.Equal(t, sql.NullTime{Valid: true, Time: lastFailure}, reg.LastFailure)
			assert.Equal(t, tt.wantMaxFailures, reg.MaxFailures)
			assert.False(t, reg.ForceClosed)

			require.Len(t, reg.Views, len(tt.wantViews))
			for i, rv := range reg.Views {
				assert.Equal(t, tt.wantViews[i], rv.ViewName)
				assert.False(t, rv.Active, "view %s should be closed", rv.ViewName)
				assert.Equal(t, opened, rv.OpenedAt)
				assert.Equal(t, sql.NullTime{Valid: true, Time: closed}, rv.ClosedAt)
			}
		})
	}
}

func TestBuildHistoricalRegressionErrors(t *testing.T) {
	views := testSeedViews(t)
	spec, ok := findSyntheticTest("test-not-significant")
	require.True(t, ok)
	now := time.Date(2026, 9, 29, 0, 0, 0, 0, time.UTC)
	failing := testCount{60, 45, 0}
	release, _ := historicalSeedReleases(t, views, historicalRegressionSeeds[0])

	tests := []struct {
		name string
		seed historicalRegressionSeed
	}{
		{name: "no views", seed: historicalRegressionSeed{testID: spec.testID, jobTemplate: gcpAmd64Parallel, failing: failing}},
		{name: "unknown view", seed: historicalRegressionSeed{testID: spec.testID, jobTemplate: gcpAmd64Parallel, views: []string{"no-such-view"}, failing: failing}},
		{name: "unknown job", seed: historicalRegressionSeed{testID: spec.testID, jobTemplate: "no-such-job-%s", views: []string{"4.22-main"}, failing: failing}},
		{name: "no failures", seed: historicalRegressionSeed{testID: spec.testID, jobTemplate: gcpAmd64Parallel, views: []string{"4.22-main"}, failing: testCount{60, 60, 5}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := buildHistoricalRegression(tt.seed, spec, views, release, now, now, now)
			assert.Error(t, err)
		})
	}
}

// TestHistoricalRegressionSeedsAreNotRegressed guards against regression tracking reopening a
// seeded historical regression: no seeded test may pass noticeably less often in the sample than in
// the basis.
func TestHistoricalRegressionSeedsAreNotRegressed(t *testing.T) {
	views := testSeedViews(t)
	for _, seed := range historicalRegressionSeeds {
		t.Run(seed.testID, func(t *testing.T) {
			spec, ok := findSyntheticTest(seed.testID)
			require.True(t, ok)
			sampleRelease, basisRelease := historicalSeedReleases(t, views, seed)
			counts := spec.jobCounts[seed.jobTemplate]
			basis, sample := counts[basisRelease], counts[sampleRelease]
			require.NotZero(t, basis.total)
			require.NotZero(t, sample.total)
			assert.GreaterOrEqual(t, seededPassRate(sample), seededPassRate(basis)-0.05,
				"%s should not be a significant regression in the current report", seed.testID)
		})
	}
}

// TestHistoricalRegressionSeedsWereRegressed checks that each seeded historical regression's failing
// results pass far less often than its basis, so its historical report shows it regressed.
func TestHistoricalRegressionSeedsWereRegressed(t *testing.T) {
	views := testSeedViews(t)
	for _, seed := range historicalRegressionSeeds {
		t.Run(seed.testID, func(t *testing.T) {
			spec, ok := findSyntheticTest(seed.testID)
			require.True(t, ok)
			_, basisRelease := historicalSeedReleases(t, views, seed)
			basis := spec.jobCounts[seed.jobTemplate][basisRelease]
			require.NotZero(t, basis.total)
			require.NotZero(t, seed.failing.total)
			assert.LessOrEqual(t, seededPassRate(seed.failing), seededPassRate(basis)-0.15,
				"%s should be a significant regression in its historical report", seed.testID)
		})
	}
}

// seededPassRate is the share of counts.total results that passed or flaked.
func seededPassRate(counts testCount) float64 {
	return float64(counts.success+counts.flake) / float64(counts.total)
}

// TestHistoricalFailureWindowFitsHistoricalReport checks that the historical report linked from each
// seeded historical regression covers all of its failing runs and none of the current sample runs,
// across rounding boundaries and UTC midnight.
func TestHistoricalFailureWindowFitsHistoricalReport(t *testing.T) {
	views := testSeedViews(t)
	nows := []time.Time{
		time.Date(2026, 9, 29, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 9, 29, 3, 59, 59, 0, time.UTC),
		time.Date(2026, 9, 29, 23, 59, 59, 0, time.UTC),
		time.Date(2026, 3, 1, 12, 30, 0, 0, time.UTC),
	}
	for _, now := range nows {
		clock := testSeedClock(t, views, now, defaultRounding.Factor, defaultRounding.Offset)
		failStart, failEnd := clock.historicalFailureWindow()

		runCounts := map[string]int{}
		for _, seed := range historicalRegressionSeeds {
			runCounts[seed.jobTemplate] = max(runCounts[seed.jobTemplate], seed.failing.total)
		}
		for _, seed := range historicalRegressionSeeds {
			t.Run(fmt.Sprintf("%s/%s", now.Format(time.RFC3339), seed.testID), func(t *testing.T) {
				runCount := runCounts[seed.jobTemplate]
				timestamps := seededRunTimestamps(failStart, failEnd, runCount+seededInfraRuns)
				var failures []time.Time
				for i := 0; i < seed.failing.total; i++ {
					if seededTestStatus(i, seed.failing) == int(v1.TestStatusFailure) {
						failures = append(failures, timestamps[i])
					}
				}
				require.NotEmpty(t, failures)

				start, end := componentreadiness.HistoricalSampleWindow(failures[len(failures)-1])
				assert.False(t, timestamps[0].Before(start),
					"historical report starting %s should include the first failing run at %s", start, timestamps[0])
				assert.False(t, end.After(clock.sample.Start),
					"historical report ending %s should not reach the sample window starting %s", end, clock.sample.Start)
			})
		}
	}
}

func TestSyntheticJobResults(t *testing.T) {
	results := syntheticJobResults(jobReleaseKey{jobTemplate: awsAmd64Parallel, release: "4.22"})
	byName := map[string]testCount{}
	for _, r := range results {
		byName[r.testName] = r.counts
	}

	regression, ok := findSyntheticTest("test-significant-regression")
	require.True(t, ok)
	assert.Equal(t, regression.jobCounts[awsAmd64Parallel]["4.22"], byName[regression.testName])

	missingSample, ok := findSyntheticTest("test-missing-sample")
	require.True(t, ok)
	assert.NotContains(t, byName, missingSample.testName, "tests with no runs in the release should be skipped")

	basisOnly, ok := findSyntheticTest("test-basis-only")
	require.True(t, ok)
	assert.NotContains(t, byName, basisOnly.testName, "tests without counts for the release should be skipped")
}
