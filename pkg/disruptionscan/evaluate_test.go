package disruptionscan

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/civil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	trackedRelease = "5.0"
	gaRelease      = "4.22"
	reportDay      = "2026-12-01"
)

var (
	gaDate   = date("2026-10-01")
	awsKey   = SeriesKey{BackendName: "ingress-to-console-new-connections", Platform: "aws", Architecture: "amd64", Topology: "ha", Network: "ovn", IPMode: "ipv4", UpgradeType: "none", MasterNodesUpdated: "N", FeatureSet: "default"}
	azureKey = withPlatform(awsKey, "azure")
)

func withPlatform(k SeriesKey, p string) SeriesKey {
	k.Platform = p
	return k
}

func withBackend(k SeriesKey, b string) SeriesKey {
	k.BackendName = b
	return k
}

// fixture builds input rows for one tracked release with a quiet baseline of 1s at every percentile.
type fixture struct {
	t    *testing.T
	cfg  Config
	rows []PercentileRow
}

func newFixture(t *testing.T) *fixture {
	cfg := repoConfig(t)
	return &fixture{t: t, cfg: cfg}
}

func (f *fixture) add(release string, key SeriesKey, day civil.Date, lookback, jobRuns int, p Percentiles) {
	f.rows = append(f.rows, PercentileRow{
		Release: release, Key: key, ReportDate: day, LookbackDays: lookback,
		JobRuns: jobRuns, Relevance: min(jobRuns/10, 10), Values: p,
	})
}

// series adds a complete series: both baselines at 1s, and current rows for the report date and the
// two prior days. current maps days before the report date (0, 1, 2) to the current value; missing
// days get the baseline value.
func (f *fixture) series(key SeriesKey, jobRuns int, current map[int]Percentiles) *fixture {
	quiet := Percentiles{P50: 1, P75: 1, P95: 1}
	f.add(gaRelease, key, gaDate, 30, 500, quiet)
	rd := date(reportDay)
	for back := 0; back < 3; back++ {
		day := rd.AddDays(-back)
		f.add(trackedRelease, key, daysAgoDate(f.cfg, day), 14, 100, quiet)
		v, ok := current[back]
		if !ok {
			v = quiet
		}
		for _, lb := range []int{3, 7} {
			f.add(trackedRelease, key, day, lb, jobRuns, v)
		}
	}
	return f
}

// history adds n quiet series with both baselines and current rows on the report date and every
// date of the freshness history. jobRuns gives each series' job runs, and so its Relevance, by days
// before the report date and series index.
func (f *fixture) history(n int, jobRuns func(back, i int) int) {
	quiet := Percentiles{P50: 1, P75: 1, P95: 1}
	rd := date(reportDay)
	for i := 0; i < n; i++ {
		key := withBackend(awsKey, fmt.Sprintf("backend-%d-new-connections", i))
		f.add(gaRelease, key, gaDate, 30, 500, quiet)
		for back := 0; back <= f.cfg.Freshness.HistoryReports; back++ {
			day := rd.AddDays(-back)
			f.add(trackedRelease, key, daysAgoDate(f.cfg, day), 14, 100, quiet)
			for _, lb := range []int{3, 7} {
				f.add(trackedRelease, key, day, lb, jobRuns(back, i), quiet)
			}
		}
	}
}

// dropLookback removes the tracked release's rows at a lookback.
func (f *fixture) dropLookback(lookback int) {
	f.rows = slices.DeleteFunc(f.rows, func(r PercentileRow) bool {
		return r.Release == trackedRelease && r.LookbackDays == lookback
	})
}

func (f *fixture) plan(replay bool) Plan {
	return Plan{
		ReportDate:       date(reportDay),
		Replay:           replay,
		Releases:         []string{trackedRelease},
		CurrentLookbacks: f.cfg.currentLookbacks(),
		ReportDates:      ReportDates{Latest: map[string]civil.Date{trackedRelease: date(reportDay)}},
		PrevGAs:          PrevGABaselines{Current: &PrevGABaseline{Release: gaRelease, GADate: gaDate}},
		PreviousReleases: map[string]string{trackedRelease: gaRelease},
	}
}

// evaluate runs a replay so results do not depend on the wall clock.
func (f *fixture) evaluate() Scan {
	return Evaluate(f.cfg, f.plan(true), Input{Rows: f.rows}, time.Now())
}

func ruleNames(s Series) []string {
	var names []string
	for _, m := range s.Matches {
		names = append(names, m.Rule)
	}
	return names
}

func TestEvaluateRules(t *testing.T) {
	up := func(p50, p75, p95 float64) Percentiles { return Percentiles{P50: 1 + p50, P75: 1 + p75, P95: 1 + p95} }
	tests := []struct {
		name      string
		key       SeriesKey
		jobRuns   int
		current   map[int]Percentiles
		wantRules []string
		// wantAssessable is false when the series fails the floor or has no baseline.
		wantAssessable bool
	}{
		{
			name: "quiet series", key: awsKey, jobRuns: 100,
			wantAssessable: true,
		},
		{
			name: "P50 increase matches without a hold", key: awsKey, jobRuns: 100,
			current:   map[int]Percentiles{0: up(1.5, 0, 0)},
			wantRules: []string{"prev-ga-3d-p50", "prev-ga-7d-p50", "days-ago-3d-p50"}, wantAssessable: true,
		},
		{
			name: "Azure uses its higher P50 threshold", key: azureKey, jobRuns: 100,
			current: map[int]Percentiles{0: up(1.5, 0, 0)}, wantAssessable: true,
		},
		{
			name: "Azure past its threshold", key: azureKey, jobRuns: 100,
			current:   map[int]Percentiles{0: up(2, 0, 0)},
			wantRules: []string{"prev-ga-3d-p50", "prev-ga-7d-p50", "days-ago-3d-p50"}, wantAssessable: true,
		},
		{
			name: "P75 on one report does not satisfy a 2-report hold", key: awsKey, jobRuns: 100,
			current: map[int]Percentiles{0: up(0, 3.5, 0)}, wantAssessable: true,
		},
		{
			name: "P75 held for 2 reports", key: awsKey, jobRuns: 100,
			current:   map[int]Percentiles{0: up(0, 3.5, 0), 1: up(0, 3, 0)},
			wantRules: []string{"prev-ga-3d-p75", "prev-ga-7d-p75", "days-ago-3d-p75"}, wantAssessable: true,
		},
		{
			name: "P95 held for 2 of 3 reports", key: awsKey, jobRuns: 100,
			current: map[int]Percentiles{0: up(0, 0, 6), 1: up(0, 0, 6)}, wantAssessable: true,
		},
		{
			name: "P95 held for 3 reports", key: awsKey, jobRuns: 100,
			current:   map[int]Percentiles{0: up(0, 0, 6), 1: up(0, 0, 6), 2: up(0, 0, 5)},
			wantRules: []string{"prev-ga-3d-p95", "prev-ga-7d-p95", "days-ago-3d-p95"}, wantAssessable: true,
		},
		{
			name: "relevance below the floor", key: awsKey, jobRuns: 19,
			current: map[int]Percentiles{0: up(5, 5, 10), 1: up(5, 5, 10), 2: up(5, 5, 10)},
		},
		{
			name: "excluded backend", key: withBackend(awsKey, "host-to-pod-network-liveness-new-connections"), jobRuns: 100,
			current: map[int]Percentiles{0: up(5, 5, 10), 1: up(5, 5, 10), 2: up(5, 5, 10)},
		},
		{
			name: "a decrease never matches", key: awsKey, jobRuns: 100,
			current: map[int]Percentiles{0: {P50: 0, P75: 0, P95: 0}}, wantAssessable: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t).series(tt.key, tt.jobRuns, tt.current)
			scan := f.evaluate()
			require.Len(t, scan.Releases, 1)
			cov := scan.Releases[0].Coverage
			assert.Equal(t, 1, cov.Scanned)
			assert.Equal(t, boolToInt(tt.wantAssessable), cov.Assessable)
			if len(tt.wantRules) == 0 {
				assert.Empty(t, scan.Series)
				assert.Equal(t, 0, cov.Qualifying)
				return
			}
			require.Len(t, scan.Series, 1)
			assert.Equal(t, 1, cov.Qualifying)
			assert.Equal(t, tt.wantRules, ruleNames(scan.Series[0]))
			assert.Equal(t, StatusQualifying, scan.Status)
		})
	}
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func TestEvaluateSeriesEvidence(t *testing.T) {
	f := newFixture(t).series(awsKey, 100, map[int]Percentiles{0: {P50: 2.5, P75: 1, P95: 1}})
	scan := Evaluate(f.cfg, f.plan(true), Input{
		Rows: f.rows,
		Ranges: []RangeRow{
			{Release: trackedRelease, Key: awsKey, LookbackDays: 3, Min: Percentiles{P50: 0.5}, Max: Percentiles{P50: 1.2}, Reports: 88},
			{Release: trackedRelease, Key: awsKey, LookbackDays: 7, Min: Percentiles{P50: 0.5}, Max: Percentiles{P50: 3}, Reports: 88},
		},
	}, time.Now())
	require.Len(t, scan.Series, 1)
	s := scan.Series[0]

	assert.Equal(t, 1, s.Rank)
	assert.Equal(t, trackedRelease, s.Release)
	assert.Equal(t, awsKey, s.SeriesKey)
	assert.Equal(t, date(reportDay), s.ReportDate)
	assert.Equal(t, 10, s.Relevance)
	assert.Equal(t, 100, s.JobRuns)
	assert.InDelta(t, 1.5, s.Severity, 1e-9)

	require.Len(t, s.Deltas, 3, "one delta per baseline and lookback the rules use")
	prevGA3 := s.Deltas[0]
	assert.Equal(t, BaselinePrevGA, prevGA3.Baseline)
	assert.Equal(t, 3, prevGA3.LookbackDays)
	assert.Equal(t, BaselineRow{Release: gaRelease, ReportDate: gaDate, LookbackDays: 30, JobRuns: 500, Values: Percentiles{P50: 1, P75: 1, P95: 1}}, prevGA3.Compare)
	assert.InDelta(t, 1.5, prevGA3.Delta.P50, 1e-9)
	daysAgo := s.Deltas[2]
	assert.Equal(t, BaselineDaysAgo, daysAgo.Baseline)
	assert.Equal(t, date("2026-11-17"), daysAgo.Compare.ReportDate)
	assert.Equal(t, 14, daysAgo.Compare.LookbackDays)

	require.Len(t, s.Ranges, 2)
	assert.Equal(t, 3, s.Ranges[0].LookbackDays)
	require.NotNil(t, s.Ranges[0].Within)
	assert.False(t, *s.Ranges[0].Within, "2.5s is above the 3-day range")
	require.NotNil(t, s.Ranges[1].Within)
	assert.True(t, *s.Ranges[1].Within, "2.5s is inside the 7-day range")
	assert.Equal(t, 88, s.Ranges[1].Reports)
}

func TestEvaluateRangeWithoutHistory(t *testing.T) {
	f := newFixture(t).series(awsKey, 100, map[int]Percentiles{0: {P50: 2.5, P75: 1, P95: 1}})
	scan := f.evaluate()
	require.Len(t, scan.Series, 1)
	for _, r := range scan.Series[0].Ranges {
		assert.Nil(t, r.Within)
		assert.Nil(t, r.Min)
	}
}

func TestEvaluateRanksBySeverity(t *testing.T) {
	gcpKey := withPlatform(awsKey, "gcp")
	f := newFixture(t).
		series(awsKey, 100, map[int]Percentiles{0: {P50: 2.5, P75: 1, P95: 1}}). // 1.5x the P50 threshold
		series(gcpKey, 100, map[int]Percentiles{0: {P50: 4, P75: 1, P95: 1}}).   // 3x
		series(azureKey, 100, map[int]Percentiles{0: {P50: 4, P75: 1, P95: 1}})  // 1.5x the Azure threshold, larger delta
	scan := f.evaluate()
	require.Len(t, scan.Series, 3)
	assert.Equal(t, []string{"gcp", "azure", "aws"}, []string{scan.Series[0].Platform, scan.Series[1].Platform, scan.Series[2].Platform})
	for i, s := range scan.Series {
		assert.Equal(t, i+1, s.Rank)
	}
}

// TestEvaluateOverflowIsPercentileSpecific checks that a percentile delta that overflows only stops
// the rules on that percentile: finite rules on the same comparison still qualify, the overflow is
// counted per rule, and the scan encodes as JSON. A baseline is a gap only when every rule on it
// overflows.
func TestEvaluateOverflowIsPercentileSpecific(t *testing.T) {
	const big = math.MaxFloat64
	p50Overflow := func(cur, base float64) (Percentiles, Percentiles) {
		return Percentiles{P50: cur, P75: 10, P95: 10}, Percentiles{P50: base, P75: 1, P95: 1}
	}
	tests := []struct {
		name string
		// current and overflowing are the current rows and the baseline whose delta overflows; the
		// other baseline equals the current rows so none of its rules match.
		current, overflowing Percentiles
		overflowed           BaselineKind
		// overflowOn lists days before the report date with the overflowing values; other days use
		// finite values that pass every threshold. Empty means every day.
		overflowOn        []int
		overflowedPercent []Percentile
		wantMatched       []Percentile
	}{
		{
			name:              "P50 overflow on prev-GA keeps P75 and P95",
			overflowed:        BaselinePrevGA,
			overflowedPercent: []Percentile{P50},
			wantMatched:       []Percentile{P75, P95},
		},
		{
			name:              "P50 overflow on days-ago keeps P75 and P95",
			overflowed:        BaselineDaysAgo,
			overflowedPercent: []Percentile{P50},
			wantMatched:       []Percentile{P75, P95},
		},
		{
			name:              "P50 overflowing downward keeps P75 and P95",
			current:           Percentiles{P50: -big, P75: 10, P95: 10},
			overflowing:       Percentiles{P50: big, P75: 1, P95: 1},
			overflowed:        BaselinePrevGA,
			overflowedPercent: []Percentile{P50},
			wantMatched:       []Percentile{P75, P95},
		},
		{
			name:              "every percentile overflowing is a baseline gap",
			current:           Percentiles{P50: big, P75: big, P95: big},
			overflowing:       Percentiles{P50: -big, P75: -big, P95: -big},
			overflowed:        BaselinePrevGA,
			overflowedPercent: []Percentile{P50, P75, P95},
		},
		{
			name:              "P95 overflow on a held report stops only the P95 rules",
			current:           Percentiles{P50: 10, P75: 10, P95: big},
			overflowing:       Percentiles{P50: 1, P75: 1, P95: -big},
			overflowed:        BaselinePrevGA,
			overflowOn:        []int{2},
			overflowedPercent: []Percentile{P95},
			wantMatched:       []Percentile{P50, P75},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.current == (Percentiles{}) {
				tt.current, tt.overflowing = p50Overflow(big, -big)
			}
			finite := Percentiles{P50: 10, P75: 10, P95: 10}
			overflowsOn := func(back int) bool { return len(tt.overflowOn) == 0 || slices.Contains(tt.overflowOn, back) }

			f := newFixture(t)
			rd := date(reportDay)
			// The prev-GA baseline is one row, so a held-report overflow is staged through the
			// current rows: finite days compare 10 with the baseline, which stays at 1 elsewhere.
			prevGA, daysAgoBase := tt.current, tt.overflowing
			if tt.overflowed == BaselinePrevGA {
				prevGA = tt.overflowing
			}
			f.add(gaRelease, awsKey, gaDate, 30, 500, prevGA)
			for back := 0; back < 3; back++ {
				day := rd.AddDays(-back)
				cur, ago := tt.current, tt.current
				if tt.overflowed == BaselineDaysAgo {
					ago = daysAgoBase
				}
				if !overflowsOn(back) {
					cur = finite
				}
				f.add(trackedRelease, awsKey, daysAgoDate(f.cfg, day), 14, 100, ago)
				for _, lb := range []int{3, 7} {
					f.add(trackedRelease, awsKey, day, lb, 100, cur)
				}
			}

			scan := f.evaluate()
			_, err := json.Marshal(scan)
			require.NoError(t, err, "the scan must encode as JSON")

			var wantMatches, wantOverflows []string
			var wantGaps []OverflowGap
			for _, r := range f.cfg.Rules {
				if r.Baseline != tt.overflowed {
					continue
				}
				if slices.Contains(tt.wantMatched, r.Percentile) {
					wantMatches = append(wantMatches, r.Name)
				}
				// A held overflow only reaches rules that hold over that report.
				if slices.Contains(tt.overflowedPercent, r.Percentile) && (len(tt.overflowOn) == 0 || r.HoldReports > slices.Max(tt.overflowOn)) {
					wantOverflows = append(wantOverflows, r.Name)
					wantGaps = append(wantGaps, OverflowGap{Rule: r.Name, Series: 1})
				}
			}
			require.NotEmpty(t, wantOverflows)
			rel := scan.Releases[0]
			assert.Equal(t, wantGaps, rel.Coverage.OverflowGaps)

			if len(wantMatches) == 0 {
				assert.Empty(t, scan.Series)
				assert.Empty(t, Deltas(f.cfg, f.plan(true), Input{Rows: f.rows}, tt.overflowed))
				assert.Equal(t, []BaselineGap{{Baseline: tt.overflowed, UpgradeType: "none", Series: 1, RelevantSeries: 1}}, rel.Coverage.BaselineGaps)
				assert.Equal(t, FreshnessIncomplete, rel.Freshness.State, "no rule can compare the overflowed baseline")
				return
			}
			require.Len(t, scan.Series, 1)
			s := scan.Series[0]
			assert.ElementsMatch(t, wantMatches, ruleNames(s))
			for _, m := range s.Matches {
				assert.False(t, math.IsInf(m.DeltaSeconds, 0), "rule %s", m.Rule)
			}
			assert.False(t, math.IsInf(s.Severity, 0))
			assert.Empty(t, rel.Coverage.BaselineGaps, "finite rules still compare the baseline")
			if len(tt.overflowOn) == 0 {
				assert.Empty(t, Deltas(f.cfg, f.plan(true), Input{Rows: f.rows}, tt.overflowed), "an overflowing delta is not encoded")
				for _, d := range s.Deltas {
					assert.NotEqual(t, tt.overflowed, d.Baseline, "an overflowing delta is not encoded")
				}
			}
		})
	}
}

func TestSeverity(t *testing.T) {
	tests := []struct {
		name  string
		match RuleMatch
		want  float64
	}{
		{"ratio to the threshold", RuleMatch{DeltaSeconds: 3, ThresholdSeconds: 2}, 1.5},
		{"zero threshold uses the delta", RuleMatch{DeltaSeconds: 3}, 3},
		{"overflow is capped", RuleMatch{DeltaSeconds: 1e10, ThresholdSeconds: 1e-300}, math.MaxFloat64},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, severity(tt.match))
		})
	}
}

// TestEvaluateSeverityOverflowEncodes checks that a finite delta past a tiny threshold still
// qualifies, ranks first, and encodes as JSON.
func TestEvaluateSeverityOverflowEncodes(t *testing.T) {
	gcpKey := withPlatform(awsKey, "gcp")
	f := newFixture(t).
		series(awsKey, 100, map[int]Percentiles{0: {P50: 1e10, P75: 1, P95: 1}}).
		series(gcpKey, 100, map[int]Percentiles{0: {P50: 4, P75: 1, P95: 1}})
	for i := range f.cfg.Rules {
		if f.cfg.Rules[i].Name == "days-ago-3d-p50" {
			f.cfg.Rules[i].ThresholdSeconds = 1e-300
		}
	}
	scan := f.evaluate()
	_, err := json.Marshal(scan)
	require.NoError(t, err)
	require.Len(t, scan.Series, 2)
	assert.Equal(t, "aws", scan.Series[0].Platform)
	assert.Equal(t, math.MaxFloat64, scan.Series[0].Severity)
}

func TestEvaluateBaselineSelection(t *testing.T) {
	f := newFixture(t)
	rd := date(reportDay)
	// Rows that must not serve as baselines.
	f.add(gaRelease, awsKey, gaDate, 14, 500, Percentiles{})                                 // wrong prev-GA lookback
	f.add(gaRelease, awsKey, gaDate.AddDays(1), 30, 500, Percentiles{})                      // not on the GA date
	f.add(trackedRelease, awsKey, daysAgoDate(f.cfg, rd), 14, 9, Percentiles{})              // below min job runs
	f.add(trackedRelease, awsKey, daysAgoDate(f.cfg, rd).AddDays(1), 14, 100, Percentiles{}) // wrong date
	f.add(trackedRelease, awsKey, rd, 3, 100, Percentiles{P50: 9, P75: 9, P95: 9})

	plan := f.plan(true)
	assert.Empty(t, Deltas(f.cfg, plan, Input{Rows: f.rows}, BaselinePrevGA))
	assert.Empty(t, Deltas(f.cfg, plan, Input{Rows: f.rows}, BaselineDaysAgo))

	f.add(gaRelease, awsKey, gaDate, 30, 500, Percentiles{P50: 1, P75: 2, P95: 3})
	f.add(trackedRelease, awsKey, daysAgoDate(f.cfg, rd), 14, 10, Percentiles{P50: 4, P75: 5, P95: 6})
	prev := Deltas(f.cfg, plan, Input{Rows: f.rows}, BaselinePrevGA)
	ago := Deltas(f.cfg, plan, Input{Rows: f.rows}, BaselineDaysAgo)
	k := DeltaKey{Release: trackedRelease, Key: awsKey, LookbackDays: 3}
	require.Contains(t, prev, k)
	require.Contains(t, ago, k)
	assert.Equal(t, Percentiles{P50: 8, P75: 7, P95: 6}, prev[k].Delta)
	assert.Equal(t, Percentiles{P50: 5, P75: 4, P95: 3}, ago[k].Delta)
	assert.Equal(t, 10, ago[k].Compare.JobRuns, "min_job_runs is inclusive")
}

// TestEvaluateHoldUsesBaselineOfEachReportDate checks that a release going GA inside a hold does not
// rewrite the earlier reports: each held report compares against the baseline in effect that day.
func TestEvaluateHoldUsesBaselineOfEachReportDate(t *testing.T) {
	rd := date(reportDay)
	old := PrevGABaseline{Release: gaRelease, GADate: gaDate}
	cur := Percentiles{P50: 1, P75: 4, P95: 1}
	tests := []struct {
		name      string
		newGADate civil.Date
		wantRules []string
	}{
		{"GA on the report date leaves the preceding report at a 0s delta", rd, nil},
		{"GA before both held reports satisfies the hold", rd.AddDays(-1), []string{"prev-ga-3d-p75", "prev-ga-7d-p75"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			newer := PrevGABaseline{Release: "4.23", GADate: tt.newGADate}
			f.add(old.Release, awsKey, old.GADate, 30, 500, cur)
			f.add(newer.Release, awsKey, newer.GADate, 30, 500, Percentiles{P50: 1, P75: 1, P95: 1})
			for back := 0; back < 3; back++ {
				day := rd.AddDays(-back)
				f.add(trackedRelease, awsKey, daysAgoDate(f.cfg, day), 14, 100, cur)
				for _, lb := range []int{3, 7} {
					f.add(trackedRelease, awsKey, day, lb, 100, cur)
				}
			}
			plan := f.plan(true)
			plan.PrevGAs.Current = &newer
			plan.PrevGAs.Held = []PrevGABaseline{old}

			scan := Evaluate(f.cfg, plan, Input{Rows: f.rows}, time.Now())
			assert.Equal(t, &newer, scan.Baselines.PrevGA)
			if tt.wantRules == nil {
				assert.Empty(t, scan.Series)
			} else {
				require.Len(t, scan.Series, 1)
				assert.Equal(t, tt.wantRules, ruleNames(scan.Series[0]))
			}
			k := DeltaKey{Release: trackedRelease, Key: awsKey, LookbackDays: 3}
			prev := Deltas(f.cfg, plan, Input{Rows: f.rows}, BaselinePrevGA)
			require.Contains(t, prev, k)
			assert.Equal(t, newer.Release, prev[k].Compare.Release, "the report date compares against the new baseline")
		})
	}
}

func TestEvaluatePrefersRowWithMoreJobRuns(t *testing.T) {
	f := newFixture(t).series(awsKey, 100, nil)
	// A duplicate current row with fewer runs must not replace the original, whatever the order.
	f.add(trackedRelease, awsKey, date(reportDay), 3, 50, Percentiles{P50: 9, P75: 9, P95: 9})
	assert.Empty(t, f.evaluate().Series)
	slices.Reverse(f.rows)
	assert.Empty(t, f.evaluate().Series)
}

func TestPreferredIsIndependentOfRowOrder(t *testing.T) {
	base := PercentileRow{Release: trackedRelease, Key: awsKey, ReportDate: date(reportDay), LookbackDays: 3, JobRuns: 100, Relevance: 10}
	with := func(jobRuns, relevance int, p Percentiles) PercentileRow {
		r := base
		r.JobRuns, r.Relevance, r.Values = jobRuns, relevance, p
		return r
	}
	from := func(fromRelease, upgradeType string, p Percentiles) PercentileRow {
		r := with(100, 10, p)
		r.FromRelease, r.Key.UpgradeType = fromRelease, upgradeType
		return r
	}
	quiet, loud := Percentiles{P50: 1, P75: 1, P95: 1}, Percentiles{P50: 9, P75: 1, P95: 1}
	tests := []struct {
		name string
		role rowRole
		a, b PercentileRow
		want PercentileRow
	}{
		{"more job runs wins", roleCurrent, with(100, 10, quiet), with(50, 5, loud), with(100, 10, quiet)},
		{"more job runs wins for a baseline too", roleBaseline, with(100, 10, loud), with(50, 5, quiet), with(100, 10, loud)},
		{"tied job runs fall back to relevance", roleCurrent, with(100, 9, loud), with(100, 10, quiet), with(100, 10, quiet)},
		{"tied counts keep the larger current percentiles", roleCurrent, with(100, 10, quiet), with(100, 10, loud), with(100, 10, loud)},
		{"tied counts keep the smaller baseline percentiles", roleBaseline, with(100, 10, quiet), with(100, 10, loud), with(100, 10, quiet)},
		{"tied current rows keep the larger value at each percentile", roleCurrent, with(100, 10, Percentiles{P50: 1, P75: 2, P95: 1}), with(100, 10, Percentiles{P50: 1, P75: 1, P95: 3}), with(100, 10, Percentiles{P50: 1, P75: 2, P95: 3})},
		{"tied baseline rows keep the smaller value at each percentile", roleBaseline, with(100, 10, Percentiles{P50: 1, P75: 2, P95: 20}), with(100, 10, Percentiles{P50: 2, P75: 2, P95: 2}), with(100, 10, Percentiles{P50: 1, P75: 2, P95: 2})},
		{"identical rows", roleBaseline, with(100, 10, quiet), with(100, 10, quiet), with(100, 10, quiet)},
		{"tied rows from different starting releases keep the smaller one", roleBaseline, from("4.22", upgradeMajor, quiet), from("5.0", upgradeMinor, loud), from("4.22", upgradeMajor, quiet)},
	}
	for _, tt := range tests {
		for _, order := range []struct {
			name        string
			first, then PercentileRow
		}{{"a then b", tt.a, tt.b}, {"b then a", tt.b, tt.a}} {
			t.Run(tt.name+"/"+order.name, func(t *testing.T) {
				m := map[int]PercentileRow{}
				m[0] = preferred(m, 0, order.first, tt.role)
				m[0] = preferred(m, 0, order.then, tt.role)
				assert.Equal(t, tt.want, m[0])
			})
		}
	}
}

func TestEvaluateTiedDuplicatesCannotHideRegression(t *testing.T) {
	// The current P50 of 2.5 is 1.5 over the quiet prev-GA baseline, above the 1s threshold. A tied
	// duplicate baseline row at 2 must not shrink the delta to 0.5, nor a tied current row at 2.
	f := newFixture(t).series(awsKey, 100, map[int]Percentiles{0: {P50: 2.5, P75: 1, P95: 1}})
	f.add(gaRelease, awsKey, gaDate, 30, 500, Percentiles{P50: 2, P75: 1, P95: 1})
	f.add(trackedRelease, awsKey, date(reportDay), 3, 100, Percentiles{P50: 2, P75: 1, P95: 1})
	for _, reversed := range []bool{false, true} {
		if reversed {
			slices.Reverse(f.rows)
		}
		deltas := Deltas(f.cfg, f.plan(true), Input{Rows: f.rows}, BaselinePrevGA)
		k := DeltaKey{Release: trackedRelease, Key: awsKey, LookbackDays: 3}
		require.Contains(t, deltas, k)
		assert.InDelta(t, 1.5, deltas[k].Delta.P50, 1e-9, "reversed=%t", reversed)
		scan := f.evaluate()
		require.Len(t, scan.Series, 1, "reversed=%t", reversed)
		assert.Contains(t, ruleNames(scan.Series[0]), "prev-ga-3d-p50")
	}
}

func TestEvaluateTiedDuplicatesCompareEachPercentile(t *testing.T) {
	// Tied prev-GA rows (1, 2, 20) and (2, 2, 2): the row with the smaller P50 carries the larger
	// P95. Against the current (1.5, 2, 10) on every held report, the P95 delta must be 10 - 2 = 8,
	// over the 5s threshold, not 10 - 20.
	cur := Percentiles{P50: 1.5, P75: 2, P95: 10}
	f := newFixture(t).series(awsKey, 100, map[int]Percentiles{0: cur, 1: cur, 2: cur})
	f.add(gaRelease, awsKey, gaDate, 30, 600, Percentiles{P50: 1, P75: 2, P95: 20})
	f.add(gaRelease, awsKey, gaDate, 30, 600, Percentiles{P50: 2, P75: 2, P95: 2})
	for _, reversed := range []bool{false, true} {
		if reversed {
			slices.Reverse(f.rows)
		}
		deltas := Deltas(f.cfg, f.plan(true), Input{Rows: f.rows}, BaselinePrevGA)
		k := DeltaKey{Release: trackedRelease, Key: awsKey, LookbackDays: 3}
		require.Contains(t, deltas, k)
		d := deltas[k]
		assert.Equal(t, Percentiles{P50: 1, P75: 2, P95: 2}, d.Compare.Values, "reversed=%t", reversed)
		assert.InDelta(t, d.Current.P95-d.Compare.Values.P95, d.Delta.P95, 1e-9, "the evidence matches the delta")
		assert.InDelta(t, 8, d.Delta.P95, 1e-9, "reversed=%t", reversed)
		scan := f.evaluate()
		require.Len(t, scan.Series, 1, "reversed=%t", reversed)
		assert.Contains(t, ruleNames(scan.Series[0]), "prev-ga-3d-p95")
		assert.NotContains(t, ruleNames(scan.Series[0]), "prev-ga-3d-p50")
	}
}

func TestEvaluateScope(t *testing.T) {
	f := newFixture(t).
		series(awsKey, 100, map[int]Percentiles{0: {P50: 3, P75: 1, P95: 1}}).
		series(withPlatform(awsKey, "metal"), 100, map[int]Percentiles{0: {P50: 3, P75: 1, P95: 1}})
	f.cfg.Scope.Platforms = []string{"aws"}
	scan := f.evaluate()
	assert.Equal(t, 1, scan.Releases[0].Coverage.Scanned)
	require.Len(t, scan.Series, 1)
	assert.Equal(t, "aws", scan.Series[0].Platform)
}

func TestEvaluateFreshness(t *testing.T) {
	rd := date(reportDay)
	onTime := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name        string
		build       func(f *fixture)
		plan        func(p *Plan)
		now         time.Time
		wantState   FreshnessState
		wantRelease Status
		wantScan    Status
		// wantReason is a fragment one of the freshness reasons must contain.
		wantReason string
	}{
		{
			name:      "fresh with no change",
			build:     func(f *fixture) { f.series(awsKey, 100, nil) },
			now:       onTime,
			wantState: FreshnessFresh, wantRelease: StatusNoQualifyingChange, wantScan: StatusNoQualifyingChange,
		},
		{
			name:      "current scan of an old report date is stale",
			build:     func(f *fixture) { f.series(awsKey, 100, nil) },
			now:       onTime.AddDate(0, 0, 2),
			wantState: FreshnessStale, wantRelease: StatusStale, wantScan: StatusStale,
		},
		{
			name:      "replay never goes stale with age",
			build:     func(f *fixture) { f.series(awsKey, 100, nil) },
			plan:      func(p *Plan) { p.Replay = true },
			now:       onTime.AddDate(1, 0, 0),
			wantState: FreshnessFresh, wantRelease: StatusNoQualifyingChange, wantScan: StatusNoQualifyingChange,
		},
		{
			name:  "release behind the latest report date is stale",
			build: func(f *fixture) {},
			plan: func(p *Plan) {
				p.ReportDates.Latest = map[string]civil.Date{trackedRelease: rd.AddDays(-3)}
			},
			now:       onTime,
			wantState: FreshnessStale, wantRelease: StatusStale, wantScan: StatusStale,
		},
		{
			name: "rows only outside the scope are missing, not stale",
			build: func(f *fixture) {
				f.series(withPlatform(awsKey, "metal"), 100, nil)
				f.cfg.Scope.Platforms = []string{"aws"}
			},
			now:       onTime,
			wantState: FreshnessMissing, wantRelease: StatusMissing, wantScan: StatusMissing,
		},
		{
			name:      "replay of a date without rows is missing",
			build:     func(f *fixture) {},
			plan:      func(p *Plan) { p.Replay = true },
			now:       onTime,
			wantState: FreshnessMissing, wantRelease: StatusMissing, wantScan: StatusMissing,
		},
		{
			name:  "no report date at all is missing",
			build: func(f *fixture) {},
			plan: func(p *Plan) {
				p.ReportDate = civil.Date{}
				p.ReportDates.Latest = nil
				p.PrevGAs.Current = nil
			},
			now:       onTime,
			wantState: FreshnessMissing, wantRelease: StatusMissing, wantScan: StatusMissing,
		},
		{
			name: "series count drop is incomplete",
			build: func(f *fixture) {
				f.series(awsKey, 100, nil)
				for _, p := range []string{"gcp", "metal", "vsphere"} {
					f.add(trackedRelease, withPlatform(awsKey, p), rd.AddDays(-1), 3, 100, Percentiles{})
				}
			},
			now:       onTime,
			wantState: FreshnessIncomplete, wantRelease: StatusIncomplete, wantScan: StatusIncomplete,
		},
		{
			name: "missing lookback with an unchanged series count is incomplete",
			build: func(f *fixture) {
				f.series(awsKey, 100, nil)
				f.rows = slices.DeleteFunc(f.rows, func(r PercentileRow) bool {
					return r.Release == trackedRelease && r.ReportDate == rd && r.LookbackDays == 3
				})
			},
			now:       onTime,
			wantState: FreshnessIncomplete, wantRelease: StatusIncomplete, wantScan: StatusIncomplete,
		},
		{
			name: "baselines that join to no current series are incomplete",
			build: func(f *fixture) {
				// Azure has only baseline rows and AWS has only current rows.
				f.series(azureKey, 100, nil)
				f.rows = slices.DeleteFunc(f.rows, func(r PercentileRow) bool {
					return r.Release == trackedRelease && r.Key == azureKey && r.LookbackDays != 14
				})
				for back := 0; back < 3; back++ {
					for _, lb := range []int{3, 7} {
						f.add(trackedRelease, awsKey, rd.AddDays(-back), lb, 100, Percentiles{P50: 1, P75: 1, P95: 1})
					}
				}
			},
			now:       onTime,
			wantState: FreshnessIncomplete, wantRelease: StatusIncomplete, wantScan: StatusIncomplete,
		},
		{
			name:      "missing prev-GA baseline is incomplete",
			build:     func(f *fixture) { f.series(awsKey, 100, nil) },
			plan:      func(p *Plan) { p.PrevGAs.Current = nil },
			now:       onTime,
			wantState: FreshnessIncomplete, wantRelease: StatusIncomplete, wantScan: StatusIncomplete,
		},
		{
			name: "relevance collapse with every row present is incomplete",
			build: func(f *fixture) {
				f.history(10, func(back, i int) int {
					if back == 0 && i >= 2 {
						return 10 // Relevance 1, below the floor
					}
					return 100
				})
			},
			now:       onTime,
			wantState: FreshnessIncomplete, wantRelease: StatusIncomplete, wantScan: StatusIncomplete,
			wantReason: "2 series with a 3-day lookback pass the relevance floor on the report date versus a median of 10",
		},
		{
			// TRT-3145: 130, 218 and 338 of about 1,100 series passed the floor on consecutive reports.
			name: "gradual recovery from a relevance collapse stays incomplete",
			build: func(f *fixture) {
				relevantOn := map[int]int{2: 2, 1: 4, 0: 6}
				f.history(10, func(back, i int) int {
					if n, ok := relevantOn[back]; ok && i >= n {
						return 10
					}
					return 100
				})
			},
			now:       onTime,
			wantState: FreshnessIncomplete, wantRelease: StatusIncomplete, wantScan: StatusIncomplete,
			wantReason: "6 series with a 3-day lookback pass the relevance floor on the report date versus a median of 10",
		},
		{
			name: "relevance within the ratio of the median is fresh",
			build: func(f *fixture) {
				f.history(10, func(back, i int) int {
					if back == 0 && i >= 8 {
						return 10
					}
					return 100
				})
			},
			now:       onTime,
			wantState: FreshnessFresh, wantRelease: StatusNoQualifyingChange, wantScan: StatusNoQualifyingChange,
		},
		{
			name:      "missing days-ago baseline is incomplete",
			build:     func(f *fixture) { f.series(awsKey, 100, nil).dropLookback(14) },
			now:       onTime,
			wantState: FreshnessIncomplete, wantRelease: StatusIncomplete, wantScan: StatusIncomplete,
			wantReason: "no series on the report date joins to a 14-days-ago baseline row",
		},
		{
			name:  "new release without a days-ago baseline yet is fresh",
			build: func(f *fixture) { f.series(awsKey, 100, nil).dropLookback(14) },
			plan: func(p *Plan) {
				p.ReportDates.First = map[string]civil.Date{trackedRelease: rd.AddDays(-5)}
			},
			now:       onTime,
			wantState: FreshnessFresh, wantRelease: StatusNoQualifyingChange, wantScan: StatusNoQualifyingChange,
			wantReason: "no 14-days-ago baseline yet: the release first reported on 2026-11-26",
		},
		{
			name:      "qualifying changes are reported even when incomplete",
			build:     func(f *fixture) { f.series(awsKey, 100, map[int]Percentiles{0: {P50: 3, P75: 1, P95: 1}}) },
			plan:      func(p *Plan) { p.PrevGAs.Current = nil },
			now:       onTime,
			wantState: FreshnessIncomplete, wantRelease: StatusQualifying, wantScan: StatusQualifying,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			tt.build(f)
			plan := f.plan(false)
			if tt.plan != nil {
				tt.plan(&plan)
			}
			scan := Evaluate(f.cfg, plan, Input{Rows: f.rows}, tt.now)
			require.Len(t, scan.Releases, 1)
			rel := scan.Releases[0]
			assert.Equal(t, tt.wantState, rel.Freshness.State, "reasons: %v", rel.Freshness.Reasons)
			assert.Equal(t, tt.wantRelease, rel.Status)
			assert.Equal(t, tt.wantScan, scan.Status)
			if tt.wantState != FreshnessFresh {
				assert.NotEmpty(t, rel.Freshness.Reasons)
			}
			if tt.wantReason != "" {
				assert.True(t, slices.ContainsFunc(rel.Freshness.Reasons, func(r string) bool { return strings.Contains(r, tt.wantReason) }),
					"want a reason containing %q, got %v", tt.wantReason, rel.Freshness.Reasons)
			}
		})
	}
}

func TestEvaluateNoTrackedReleases(t *testing.T) {
	f := newFixture(t)
	plan := f.plan(false)
	plan.Releases = nil
	scan := Evaluate(f.cfg, plan, Input{}, time.Now())
	assert.Equal(t, StatusNoTrackedReleases, scan.Status)
	assert.Empty(t, scan.Releases)
	assert.NotNil(t, scan.Series, "series serializes as an empty list")
}

func TestScanStatusPrecedence(t *testing.T) {
	rel := func(state FreshnessState, qualifying int) Release {
		return Release{Freshness: Freshness{State: state}, Coverage: Coverage{Qualifying: qualifying}}
	}
	tests := []struct {
		name     string
		releases []Release
		want     Status
	}{
		{"qualifying wins", []Release{rel(FreshnessMissing, 0), rel(FreshnessFresh, 2)}, StatusQualifying},
		{"all fresh", []Release{rel(FreshnessFresh, 0), rel(FreshnessFresh, 0)}, StatusNoQualifyingChange},
		{"missing beats stale", []Release{rel(FreshnessStale, 0), rel(FreshnessMissing, 0)}, StatusMissing},
		{"stale beats incomplete", []Release{rel(FreshnessIncomplete, 0), rel(FreshnessStale, 0)}, StatusStale},
		{"one incomplete", []Release{rel(FreshnessFresh, 0), rel(FreshnessIncomplete, 0)}, StatusIncomplete},
		{"skipped releases do not affect the status", []Release{rel(FreshnessFresh, 0), {Status: StatusSkipped}}, StatusNoQualifyingChange},
		{"every release skipped", []Release{{Status: StatusSkipped}, {Status: StatusSkipped}}, StatusAllReleasesSkipped},
		{"none", nil, StatusNoTrackedReleases},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, scanStatus(tt.releases))
		})
	}
}

// TestReplaySelectsIncreaseAndNotQuietWindow models the replay acceptance check on synthetic data:
// a step increase is flagged once its holds are satisfied, and the days before it select nothing.
func TestReplaySelectsIncreaseAndNotQuietWindow(t *testing.T) {
	f := newFixture(t)
	start := date("2026-11-01")
	stepDay := date("2026-11-20")
	affected := withBackend(awsKey, "kube-api-new-connections")
	for d := start.AddDays(-20); !d.After(date("2026-11-30")); d = d.AddDays(1) {
		for _, k := range []SeriesKey{awsKey, affected} {
			v := Percentiles{P50: 1, P75: 2, P95: 3}
			if k == affected && !d.Before(stepDay) {
				v = Percentiles{P50: 1.2, P75: 2.5, P95: 9}
			}
			for _, lb := range []int{3, 7, 14} {
				f.add(trackedRelease, k, d, lb, 100, v)
			}
		}
	}
	for _, k := range []SeriesKey{awsKey, affected} {
		f.add(gaRelease, k, gaDate, 30, 500, Percentiles{P50: 1, P75: 2, P95: 3})
	}

	replay := func(day civil.Date) Scan {
		plan := f.plan(true)
		plan.ReportDate = day
		return Evaluate(f.cfg, plan, Input{Rows: f.rows}, time.Now())
	}
	for d := start; d.Before(stepDay); d = d.AddDays(1) {
		scan := replay(d)
		assert.Empty(t, scan.Series, "quiet day %s", d)
		assert.Equal(t, StatusNoQualifyingChange, scan.Status, "quiet day %s", d)
	}
	assert.Empty(t, replay(stepDay.AddDays(1)).Series, "P95 hold not yet satisfied on the second report")
	scan := replay(stepDay.AddDays(2))
	require.Len(t, scan.Series, 1)
	assert.Equal(t, affected, scan.Series[0].SeriesKey)
	assert.Equal(t, []string{"prev-ga-3d-p95", "prev-ga-7d-p95", "days-ago-3d-p95"}, ruleNames(scan.Series[0]))
}

// TestScanJSONContract pins the field names and date formats REST and MCP clients rely on.
func TestScanJSONContract(t *testing.T) {
	f := newFixture(t).series(awsKey, 100, map[int]Percentiles{0: {P50: 2.5, P75: 1, P95: 1}})
	scan := f.evaluate()
	scan.Links = Links{"self": "http://sippy/api/disruption/scan"}
	b, err := json.Marshal(scan)
	require.NoError(t, err)
	assert.NotContains(t, string(b), "0000-00-00")

	var got map[string]any
	require.NoError(t, json.Unmarshal(b, &got))
	for _, field := range []string{"report_date", "replay", "generated_at", "cached", "status", "baselines", "releases", "series", "config", "links"} {
		assert.Contains(t, got, field)
	}
	assert.Equal(t, reportDay, got["report_date"])
	assert.Equal(t, "2026-11-17", got["baselines"].(map[string]any)["days_ago_report_date"])
	assert.NotContains(t, got["config"], "source", "the source table is internal")

	rel := got["releases"].([]any)[0].(map[string]any)
	assert.Equal(t, map[string]any{"scanned": 1.0, "assessable": 1.0, "qualifying": 1.0, "baseline_gaps": []any{}, "overflow_gaps": []any{}, "held_baseline_gaps": []any{}}, rel["coverage"])
	assert.Equal(t, "fresh", rel["freshness"].(map[string]any)["state"])

	series := got["series"].([]any)[0].(map[string]any)
	for _, field := range []string{"rank", "release", "backend_name", "platform", "ip_mode", "report_date", "relevance", "job_runs", "severity", "matched_rules", "deltas", "ranges"} {
		assert.Contains(t, series, field)
	}
	match := series["matched_rules"].([]any)[0].(map[string]any)
	assert.Equal(t, "prev-ga-3d-p50", match["rule"])
	assert.Equal(t, "prev_ga", match["baseline"])
}

// TestEvaluateBaselineGaps checks that coverage counts scanned series no rule on a baseline can
// compare, such as minor upgrades the prev-GA release has no upgrade-class row for.
func TestEvaluateBaselineGaps(t *testing.T) {
	minor := awsKey
	minor.UpgradeType = "minor"
	minorLowRelevance := withPlatform(minor, "gcp")
	excluded := withBackend(minor, "kube-api-localhost-new-connections")
	f := newFixture(t).
		series(awsKey, 100, nil).
		series(minor, 100, nil).
		series(minorLowRelevance, 15, nil).
		series(excluded, 100, nil)
	f.rows = slices.DeleteFunc(f.rows, func(r PercentileRow) bool {
		return r.Release == gaRelease && r.Key.UpgradeType == "minor"
	})

	scan := f.evaluate()
	require.Len(t, scan.Releases, 1)
	rel := scan.Releases[0]
	assert.Equal(t, []BaselineGap{{Baseline: BaselinePrevGA, UpgradeType: "minor", Series: 2, RelevantSeries: 1}}, rel.Coverage.BaselineGaps,
		"excluded backends are not counted")
	assert.Equal(t, FreshnessFresh, rel.Freshness.State, "a partial gap is reported without changing freshness")
}

// TestEvaluateHeldBaselineGaps checks that a held report with a current row but no baseline row is
// counted once per rule, without changing matches from other rules, freshness or status.
func TestEvaluateHeldBaselineGaps(t *testing.T) {
	rd := date(reportDay)
	high := Percentiles{P50: 5, P75: 5, P95: 7}
	isDaysAgoBaselineOn := func(days ...int) func(f *fixture, r PercentileRow) bool {
		return func(f *fixture, r PercentileRow) bool {
			for _, back := range days {
				if r.Release == trackedRelease && r.Key == awsKey && r.LookbackDays == 14 && r.ReportDate == daysAgoDate(f.cfg, rd.AddDays(-back)) {
					return true
				}
			}
			return false
		}
	}
	tests := []struct {
		name string
		// gaTransition makes a newer release GA on the report date, so held reports compare with an
		// older previous GA that has no row for the series.
		gaTransition bool
		drop         func(f *fixture, r PercentileRow) bool
		wantGaps     []HeldBaselineGap
		wantMatches  []string
		wantBaseline []BaselineGap
	}{
		{
			name:         "older previous GA missing on held reports counts each held rule once",
			gaTransition: true,
			wantGaps: []HeldBaselineGap{
				{Rule: "prev-ga-3d-p75", Series: 1}, {Rule: "prev-ga-3d-p95", Series: 1},
				{Rule: "prev-ga-7d-p75", Series: 1}, {Rule: "prev-ga-7d-p95", Series: 1},
			},
			wantMatches:  []string{"prev-ga-3d-p50", "prev-ga-7d-p50", "days-ago-3d-p50", "days-ago-3d-p75", "days-ago-3d-p95"},
			wantBaseline: []BaselineGap{},
		},
		{
			name:         "days-ago baseline missing on both held reports",
			drop:         isDaysAgoBaselineOn(1, 2),
			wantGaps:     []HeldBaselineGap{{Rule: "days-ago-3d-p75", Series: 1}, {Rule: "days-ago-3d-p95", Series: 1}},
			wantMatches:  []string{"prev-ga-3d-p50", "prev-ga-3d-p75", "prev-ga-3d-p95", "prev-ga-7d-p50", "prev-ga-7d-p75", "prev-ga-7d-p95", "days-ago-3d-p50"},
			wantBaseline: []BaselineGap{},
		},
		{
			name: "held reports missing the current row are not counted",
			drop: func(f *fixture, r PercentileRow) bool {
				missingCurrent := r.Release == trackedRelease && r.Key == awsKey && r.LookbackDays != 14 && r.ReportDate.Before(rd)
				return missingCurrent || isDaysAgoBaselineOn(1, 2)(f, r)
			},
			wantGaps:     []HeldBaselineGap{},
			wantMatches:  []string{"prev-ga-3d-p50", "prev-ga-7d-p50", "days-ago-3d-p50"},
			wantBaseline: []BaselineGap{},
		},
		{
			name:         "a baseline missing only on the report date is a baseline gap",
			drop:         isDaysAgoBaselineOn(0),
			wantGaps:     []HeldBaselineGap{},
			wantMatches:  []string{"prev-ga-3d-p50", "prev-ga-3d-p75", "prev-ga-3d-p95", "prev-ga-7d-p50", "prev-ga-7d-p75", "prev-ga-7d-p95"},
			wantBaseline: []BaselineGap{{Baseline: BaselineDaysAgo, UpgradeType: "none", Series: 1, RelevantSeries: 1}},
		},
		{
			name:         "a baseline missing on the report date and held reports is only a baseline gap",
			drop:         isDaysAgoBaselineOn(0, 1, 2),
			wantGaps:     []HeldBaselineGap{},
			wantMatches:  []string{"prev-ga-3d-p50", "prev-ga-3d-p75", "prev-ga-3d-p95", "prev-ga-7d-p50", "prev-ga-7d-p75", "prev-ga-7d-p95"},
			wantBaseline: []BaselineGap{{Baseline: BaselineDaysAgo, UpgradeType: "none", Series: 1, RelevantSeries: 1}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// The quiet azure series keeps both baselines joined, so the release stays fresh.
			f := newFixture(t).series(awsKey, 100, map[int]Percentiles{0: high, 1: high, 2: high}).series(azureKey, 100, nil)
			plan := f.plan(true)
			if tt.gaTransition {
				newer := PrevGABaseline{Release: "4.23", GADate: rd}
				f.rows = slices.DeleteFunc(f.rows, func(r PercentileRow) bool { return r.Release == gaRelease && r.Key == awsKey })
				for _, k := range []SeriesKey{awsKey, azureKey} {
					f.add(newer.Release, k, newer.GADate, 30, 500, Percentiles{P50: 1, P75: 1, P95: 1})
				}
				plan.PrevGAs = PrevGABaselines{Current: &newer, Held: []PrevGABaseline{{Release: gaRelease, GADate: gaDate}}}
			}
			if tt.drop != nil {
				f.rows = slices.DeleteFunc(f.rows, func(r PercentileRow) bool { return tt.drop(f, r) })
			}

			scan := Evaluate(f.cfg, plan, Input{Rows: f.rows}, time.Now())
			require.Len(t, scan.Releases, 1)
			rel := scan.Releases[0]
			assert.Equal(t, tt.wantGaps, rel.Coverage.HeldBaselineGaps)
			assert.Equal(t, tt.wantBaseline, rel.Coverage.BaselineGaps)
			assert.Equal(t, FreshnessFresh, rel.Freshness.State, "held baseline gaps do not change freshness")
			assert.Equal(t, StatusQualifying, scan.Status)
			require.Len(t, scan.Series, 1)
			assert.Equal(t, tt.wantMatches, ruleNames(scan.Series[0]))
		})
	}
}

func TestEvaluateSkippedRelease(t *testing.T) {
	f := newFixture(t).series(awsKey, 100, nil)
	plan := f.plan(true)
	plan.Skipped = []SkippedRelease{{Release: "4.23", Reason: "release went GA on 2026-11-20"}}
	scan := Evaluate(f.cfg, plan, Input{Rows: f.rows}, time.Now())
	assert.Equal(t, StatusNoQualifyingChange, scan.Status, "the skipped release does not affect the scan status")
	require.Len(t, scan.Releases, 2)
	assert.Equal(t, StatusSkipped, scan.Releases[1].Status)

	b, err := json.Marshal(scan.Releases[1])
	require.NoError(t, err)
	var got map[string]any
	require.NoError(t, json.Unmarshal(b, &got))
	assert.Equal(t, "skipped", got["status"])
	assert.Equal(t, "release went GA on 2026-11-20", got["skip_reason"])
	assert.NotContains(t, got, "freshness", "a skipped release's data is not evaluated")

	plan.Releases = nil
	assert.Equal(t, StatusAllReleasesSkipped, Evaluate(f.cfg, plan, Input{Rows: f.rows}, time.Now()).Status)
}

// TestEvaluatePrevGAJoinsPredecessorUpgradeClass checks that an upgrade from the immediate
// predecessor is one class, labelled minor or major, as in the prev-GA view (TRT-3151).
func TestEvaluatePrevGAJoinsPredecessorUpgradeClass(t *testing.T) {
	cfg := repoConfig(t)
	rd := date(reportDay)
	minor, major := awsKey, awsKey
	minor.UpgradeType, major.UpgradeType = "minor", "major"
	azureMajor, gcpMajor := withPlatform(major, "azure"), withPlatform(major, "gcp")
	row := func(release, from string, key SeriesKey, day civil.Date, lookback, jobRuns int, v float64) PercentileRow {
		return PercentileRow{Release: release, FromRelease: from, Key: key, ReportDate: day, LookbackDays: lookback,
			JobRuns: jobRuns, Relevance: min(jobRuns/10, 10), Values: Percentiles{P50: v, P75: v, P95: v}}
	}
	in := Input{Rows: []PercentileRow{
		// The 5.0 baseline reached 5.0 by a major upgrade from its predecessor. A minor row of the same
		// class loses on job runs, and a major upgrade from an older release stays out despite having
		// the most job runs.
		row("5.0", "4.22", major, gaDate, 30, 500, 2),
		row("5.0", "4.22", minor, gaDate, 30, 100, 5),
		row("5.0", "4.21", major, gaDate, 30, 900, 7),
		row("5.0", "4.22", azureMajor, gaDate, 30, 500, 1),
		row("5.0", "4.22", gcpMajor, gaDate, 30, 500, 1),
		// 5.1's minor upgrades from 5.0 join the baseline's major upgrade from 4.22.
		row("5.1", "5.0", minor, rd, 3, 100, 3),
		// 5.1 has no predecessor-class major upgrade, so a major row from 4.22 is not scanned.
		row("5.1", "4.22", azureMajor, rd, 3, 100, 3),
		// 6.0's major upgrades from its predecessor 5.1 keep their own upgrade type in the output.
		row("6.0", "5.1", gcpMajor, rd, 3, 100, 4),
	}}
	plan := Plan{
		ReportDate:       rd,
		Replay:           true,
		Releases:         []string{"5.1", "6.0"},
		CurrentLookbacks: cfg.currentLookbacks(),
		ReportDates:      ReportDates{Latest: map[string]civil.Date{"5.1": rd, "6.0": rd}},
		PrevGAs:          PrevGABaselines{Current: &PrevGABaseline{Release: "5.0", GADate: gaDate}},
		PreviousReleases: map[string]string{"6.0": "5.1", "5.1": "5.0", "5.0": "4.22"},
	}

	deltas := Deltas(cfg, plan, in, BaselinePrevGA)
	minorDelta, ok := deltas[DeltaKey{Release: "5.1", Key: minor, LookbackDays: 3}]
	require.True(t, ok, "a minor series joins the baseline's major upgrade from its predecessor")
	assert.Equal(t, BaselineRow{Release: "5.0", ReportDate: gaDate, LookbackDays: 30, JobRuns: 500, Values: Percentiles{P50: 2, P75: 2, P95: 2}},
		minorDelta.Compare, "the class row with the most job runs is the baseline")
	assert.Equal(t, Percentiles{P50: 1, P75: 1, P95: 1}, minorDelta.Delta)
	assert.NotContains(t, deltas, DeltaKey{Release: "5.1", Key: azureMajor, LookbackDays: 3},
		"a major upgrade from an older release is not compared")
	majorDelta, ok := deltas[DeltaKey{Release: "6.0", Key: gcpMajor, LookbackDays: 3}]
	require.True(t, ok, "a major upgrade from the predecessor joins the baseline's predecessor class")
	assert.Equal(t, Percentiles{P50: 3, P75: 3, P95: 3}, majorDelta.Delta)

	scan := Evaluate(cfg, plan, in, time.Now())
	require.Len(t, scan.Releases, 2)
	assert.Equal(t, 1, scan.Releases[0].Coverage.Scanned, "the excluded major upgrade is out of scope")
	for _, rel := range scan.Releases {
		for _, g := range rel.Coverage.BaselineGaps {
			assert.NotEqual(t, BaselinePrevGA, g.Baseline, "%s has no prev-GA gap: %+v", rel.Release, g)
		}
	}
}

func TestFreshnessProblemsState(t *testing.T) {
	tests := []struct {
		name   string
		states []FreshnessState
		want   FreshnessState
	}{
		{"no problems is fresh", nil, FreshnessFresh},
		{"incomplete alone", []FreshnessState{FreshnessIncomplete}, FreshnessIncomplete},
		{"stale outranks incomplete", []FreshnessState{FreshnessIncomplete, FreshnessStale}, FreshnessStale},
		{"missing outranks stale", []FreshnessState{FreshnessStale, FreshnessMissing, FreshnessIncomplete}, FreshnessMissing},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var p freshnessProblems
			for _, s := range tt.states {
				p.addf(s, "problem %s", s)
			}
			assert.Equal(t, tt.want, p.state())
			assert.Len(t, p.reasons, len(tt.states))
		})
	}

	t.Run("a note explains without changing the state", func(t *testing.T) {
		var p freshnessProblems
		p.notef("no baseline yet")
		assert.Equal(t, FreshnessFresh, p.state())
		assert.Equal(t, []string{"no baseline yet"}, p.reasons)
	})
}
