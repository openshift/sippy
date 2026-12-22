package disruptionscan

import (
	"context"
	"os"
	"testing"
	"time"

	"cloud.google.com/go/bigquery"
	"cloud.google.com/go/civil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/util/sets"

	v1 "github.com/openshift/sippy/pkg/apis/sippy/v1"
	bq "github.com/openshift/sippy/pkg/bigquery"
	"github.com/openshift/sippy/pkg/bigquery/bqlabel"
)

// These functional tests run against real BigQuery data and skip unless credentials are supplied.
//
// Required environment variables:
//
//	GOOGLE_APPLICATION_CREDENTIALS - path to a GCP service account JSON key file
//	BIGQUERY_PROJECT               - GCP project to bill queries to (e.g. "openshift-gce-devel")

const (
	prevGAView  string = "openshift-ci-data-analysis.ci_data.BackendDisruptionPercentilesDeltaCurrentVsPrevGAV5"
	daysAgoView string = "openshift-ci-data-analysis.ci_data.BackendDisruptionPercentilesDeltaCurrentVs14DaysAgoV5"
)

func functionalClient(t *testing.T) *bq.Client {
	credFile := os.Getenv("GOOGLE_APPLICATION_CREDENTIALS")
	project := os.Getenv("BIGQUERY_PROJECT")
	if credFile == "" || project == "" {
		t.Skip("Set GOOGLE_APPLICATION_CREDENTIALS and BIGQUERY_PROJECT to run this test")
	}
	client, err := bq.New(context.Background(), bqlabel.OperationalContext{App: bqlabel.AppSippy, Command: "functional-test"},
		nil, credFile, project, "ci_analysis_us", "openshift-ci-data-analysis.ci_data.Releases")
	require.NoError(t, err)
	return client
}

// TestLatestRawRunsFunctional checks the actual raw table's release mapping and time window.
func TestLatestRawRunsFunctional(t *testing.T) {
	loader := bigQueryLoader{client: functionalClient(t)}
	before := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	runs, err := loader.latestRawRuns(t.Context(), []string{"5.1", "5.2"}, before)
	require.NoError(t, err)
	for _, release := range []string{"5.1", "5.2"} {
		require.Contains(t, runs, release)
		assert.False(t, runs[release].Before(before.AddDate(0, 0, -30)))
		assert.True(t, runs[release].Before(before))
	}
}

// viewRow is one row of a V5 delta view; P50, P75 and P95 hold deltas.
type viewRow struct {
	seriesRow
	LookbackDays int64                `bigquery:"LookbackDays"`
	Relevance    int64                `bigquery:"Relevance"`
	P50          bigquery.NullFloat64 `bigquery:"P50"`
	P75          bigquery.NullFloat64 `bigquery:"P75"`
	P95          bigquery.NullFloat64 `bigquery:"P95"`
}

func readView(t *testing.T, client *bq.Client, view string) []viewRow {
	q := client.Query(context.Background(), bqlabel.DisruptionDelta, `SELECT `+seriesColumns+`,
    CAST(LookbackDays AS INT64) AS LookbackDays, CAST(Relevance AS INT64) AS Relevance,
    CAST(P50 AS FLOAT64) AS P50, CAST(P75 AS FLOAT64) AS P75, CAST(P95 AS FLOAT64) AS P95
FROM `+"`"+view+"`")
	rows, err := readAll[viewRow](context.Background(), q)
	require.NoError(t, err)
	require.NotEmpty(t, rows, "view %s is empty", view)
	return rows
}

// functionalScanner tracks the given releases regardless of their capabilities, since granting
// disruptionTracking in ci_data.Releases is a data change outside these tests.
func functionalScanner(t *testing.T, client *bq.Client, track sets.Set[string]) *Scanner {
	cfg := repoConfig(t)
	s, err := NewBigQueryScanner(client, cfg)
	require.NoError(t, err)
	load := s.loaders.releases
	s.loaders.releases = func(ctx context.Context) ([]v1.Release, error) {
		releases, err := load(ctx)
		for i := range releases {
			if track.Has(releases[i].Release) {
				releases[i].Capabilities[v1.DisruptionTrackingCap] = true
			}
		}
		return releases, err
	}
	return s
}

// latestPlan builds the plan for the latest report date, loading every lookback the views expose.
func latestPlan(t *testing.T, s *Scanner, releases []v1.Release, track sets.Set[string], lookbacks sets.Set[int]) Plan {
	tracked, err := trackedReleases(releases, "")
	require.NoError(t, err)
	// Releases already granted disruptionTracking are tracked too; their extra deltas are allowed.
	require.Subset(t, tracked, sets.List(track))
	dates, err := s.loaders.reportDates(context.Background(), tracked, nil)
	require.NoError(t, err)
	plan := newPlan(s.cfg, Request{}, releases, tracked, dates)
	plan.CurrentLookbacks = sets.List(lookbacks.Insert(plan.CurrentLookbacks...))
	return plan
}

func viewKey(r viewRow) DeltaKey {
	return DeltaKey{Release: r.Release, Key: r.key(), LookbackDays: int(r.LookbackDays)}
}

// TestDeltaParityWithViewsFunctional checks that deltas computed for the latest report date match
// both V5 delta views. Every view row for a scanned release must have a computed counterpart; extra
// computed rows can come from releases already granted disruptionTracking.
func TestDeltaParityWithViewsFunctional(t *testing.T) {
	client := functionalClient(t)
	views := map[BaselineKind][]viewRow{
		BaselinePrevGA:  readView(t, client, prevGAView),
		BaselineDaysAgo: readView(t, client, daysAgoView),
	}
	track, lookbacks := sets.New[string](), sets.New[int]()
	for _, rows := range views {
		for _, r := range rows {
			track.Insert(r.Release)
			lookbacks.Insert(int(r.LookbackDays))
		}
	}

	s := functionalScanner(t, client, track)
	releases, err := s.loaders.releases(context.Background())
	require.NoError(t, err)
	plan := latestPlan(t, s, releases, track, lookbacks)
	require.NotNil(t, plan.PrevGAs.Current, "no previous GA release found")
	in, err := s.loaders.input(context.Background(), plan)
	require.NoError(t, err)
	t.Logf("report date %s, prev GA %s on %s, %d rows", plan.ReportDate, plan.PrevGAs.Current.Release, plan.PrevGAs.Current.GADate, len(in.Rows))
	// The views have no release-status filter (the alerts apply releaseStatus="Development" in the
	// rule), so they keep rows for releases the plan skips, such as ones that have gone GA.
	scanned := sets.New(plan.Releases...)
	t.Logf("scanned releases %v, skipped %+v", plan.Releases, plan.Skipped)

	for kind, rows := range views {
		t.Run(string(kind), func(t *testing.T) {
			if kind == BaselineDaysAgo {
				// The view joins without FeatureSet, pairing default rows with techpreview rows, so it
				// has more rows than keys. The scan joins on FeatureSet; the view fix is tracked on TRT-3151.
				t.Skip("DeltaCurrentVs14DaysAgoV5 joins without FeatureSet (TRT-3151)")
			}
			computed := Deltas(s.cfg, plan, in, kind)
			compared, mismatches := 0, 0
			for _, r := range rows {
				if !scanned.Has(r.Release) {
					continue
				}
				compared++
				d, ok := computed[viewKey(r)]
				if !assert.True(t, ok, "no computed delta for view row %+v", viewKey(r)) {
					mismatches++
					continue
				}
				for _, pc := range []struct {
					name string
					view bigquery.NullFloat64
					got  float64
				}{{"P50", r.P50, d.Delta.P50}, {"P75", r.P75, d.Delta.P75}, {"P95", r.P95, d.Delta.P95}} {
					if pc.view.Valid && !assert.InDelta(t, pc.view.Float64, pc.got, 1e-6, "%s for %+v", pc.name, viewKey(r)) {
						mismatches++
					}
				}
				if mismatches > 20 {
					t.Fatal("too many mismatches")
				}
			}
			require.NotZero(t, compared, "no view rows for the scanned releases %v", plan.Releases)
			t.Logf("%d of %d view rows compared against %d computed deltas", compared, len(rows), len(computed))
		})
	}
}

// TestScanFlagsLiveAlertSeriesFunctional checks that the scan flags at least every series the
// DisruptionRegression* alerts would flag from the prev-GA view's 3-day rows. The view exposes only
// the latest report, so it cannot show whether an alert's hold is met; for held rules the test
// checks that the scan sees the same threshold crossing and logs the hold outcome.
func TestScanFlagsLiveAlertSeriesFunctional(t *testing.T) {
	client := functionalClient(t)
	rows := readView(t, client, prevGAView)
	track := sets.New[string]()
	for _, r := range rows {
		track.Insert(r.Release)
	}
	s := functionalScanner(t, client, track)
	scan, err := s.Scan(context.Background(), Request{})
	require.NoError(t, err)
	t.Logf("scan status %s on %v with %d qualifying series", scan.Status, scan.ReportDate, len(scan.Series))

	matched := map[DeltaKey]sets.Set[string]{}
	for _, series := range scan.Series {
		k := DeltaKey{Release: series.Release, Key: series.SeriesKey, LookbackDays: 3}
		matched[k] = sets.New[string]()
		for _, m := range series.Matches {
			matched[k].Insert(m.Rule)
		}
	}

	rules := map[string]Rule{}
	for _, r := range s.cfg.Rules {
		rules[r.Name] = r
	}
	alerts := 0
	for _, r := range rows {
		k := viewKey(r)
		if k.LookbackDays != 3 || int(r.Relevance) < s.cfg.Filters.MinRelevance || s.cfg.excludesBackend(k.Key.BackendName) {
			continue
		}
		for _, check := range []struct {
			rule  string
			delta bigquery.NullFloat64
		}{{"prev-ga-3d-p50", r.P50}, {"prev-ga-3d-p75", r.P75}, {"prev-ga-3d-p95", r.P95}} {
			rule := rules[check.rule]
			if !check.delta.Valid || check.delta.Float64 < rule.threshold(k.Key.Platform) {
				continue
			}
			alerts++
			flagged := matched[k] != nil && matched[k].Has(check.rule)
			if rule.HoldReports == 1 {
				assert.True(t, flagged, "alert series not flagged by %s: %+v", check.rule, k)
			} else {
				t.Logf("%s crosses its threshold for %+v; held=%v", check.rule, k, flagged)
			}
		}
	}
	t.Logf("%d alert threshold crossings checked", alerts)
}

// The TRT-3145 replay cases are fixed history: the 5.1 internal load balancer API backends on HA,
// OVN, IPv4 clusters that update master nodes, with the default feature set.
const replayRelease = "5.1"

var (
	replayBackends = sets.New("openshift-api-http2-internal-lb-new-connections", "openshift-api-http2-internal-lb-reused-connections")
	prevGA3DRules  = sets.New("prev-ga-3d-p50", "prev-ga-3d-p75", "prev-ga-3d-p95")
)

// replaySeries reports whether a series is a TRT-3145 series on the platform and, when upgradeType
// is not empty, the upgrade type.
func replaySeries(s Series, platform, upgradeType string) bool {
	return replayBackends.Has(s.BackendName) && s.Platform == platform &&
		(upgradeType == "" || s.UpgradeType == upgradeType) &&
		s.Topology == "ha" && s.Network == "ovn" && s.IPMode == "ipv4" &&
		s.MasterNodesUpdated == "Y" && s.FeatureSet == "default"
}

// prevGA3DMatches returns the 3-day prev-GA rules the selected series matched.
func prevGA3DMatches(scan Scan, selected func(Series) bool) sets.Set[string] {
	matched := sets.New[string]()
	for _, series := range scan.Series {
		if !selected(series) {
			continue
		}
		for _, m := range series.Matches {
			if prevGA3DRules.Has(m.Rule) {
				matched.Insert(m.Rule)
			}
		}
	}
	return matched
}

// replayCase is one TRT-3145 report date and what the scan must report for it.
type replayCase struct {
	asOf   string
	series []replaySeriesCheck
	// noPrevGA3D requires no series in the scan to match a 3-day prev-GA rule. The 7-day rules may
	// still match series whose 3-day rows fall below the relevance floor.
	noPrevGA3D bool
	// quiet requires the scan to report no qualifying change and no series at all.
	quiet bool
	// freshness, when set, is the release's required freshness state. An incomplete release must not
	// let the scan read as no change.
	freshness FreshnessState
}

// replaySeriesCheck selects TRT-3145 series by platform and, when set, upgrade type.
type replaySeriesCheck struct {
	platform, upgradeType string
	// matchesAll requires every 3-day prev-GA rule to match; otherwise none may match.
	matchesAll bool
}

// TestReplayKnownIncreaseFunctional replays the TRT-3145 cases: the OCPBUGS-136964 increase on Azure,
// the quiet reports, and the reports whose job runs collapsed.
func TestReplayKnownIncreaseFunctional(t *testing.T) {
	client := functionalClient(t)
	s := functionalScanner(t, client, sets.New(replayRelease))

	tests := []replayCase{
		{asOf: "2026-10-27", series: []replaySeriesCheck{{platform: "azure"}}},
		{asOf: "2026-10-31", series: []replaySeriesCheck{
			{platform: "azure", upgradeType: "minor", matchesAll: true},
			{platform: "azure", upgradeType: "micro", matchesAll: true},
			{platform: "aws", upgradeType: "minor"},
			{platform: "aws", upgradeType: "micro"},
		}},
		{asOf: "2026-11-10", series: []replaySeriesCheck{{platform: "azure", upgradeType: "micro"}}},
		// The only report that is both fully quiet and fresh.
		{asOf: "2026-11-23", quiet: true, freshness: FreshnessFresh},
		// Run volume dipped on these reports. 2026-10-05 has no matches at all, but only because few
		// jobs ran, so it must read as incomplete rather than no change.
		{asOf: "2026-10-05", freshness: FreshnessIncomplete},
		{asOf: "2026-11-19", freshness: FreshnessIncomplete},
		{asOf: "2026-11-20", freshness: FreshnessIncomplete},
		{asOf: "2026-11-21", freshness: FreshnessIncomplete},
		{asOf: "2026-12-01", freshness: FreshnessIncomplete},
		{asOf: "2026-12-02", freshness: FreshnessIncomplete},
	}
	// Every report from 2026-09-25 through 2026-10-03 is fresh with no 3-day prev-GA matches; the
	// 7-day rules flag a few series.
	for d := (civil.Date{Year: 2026, Month: 9, Day: 25}); !d.After(civil.Date{Year: 2026, Month: 10, Day: 3}); d = d.AddDays(1) {
		tests = append(tests, replayCase{asOf: d.String(), noPrevGA3D: true, freshness: FreshnessFresh})
	}
	for _, tt := range tests {
		t.Run(tt.asOf, func(t *testing.T) {
			d, err := civil.ParseDate(tt.asOf)
			require.NoError(t, err)
			scan, err := s.Scan(context.Background(), Request{AsOf: &d, Release: replayRelease})
			require.NoError(t, err)
			require.Len(t, scan.Releases, 1)
			rel := scan.Releases[0]
			t.Logf("status %s, coverage %+v, freshness %+v, %d series", scan.Status, rel.Coverage, rel.Freshness, len(scan.Series))
			require.NotEqual(t, StatusSkipped, rel.Status, "release skipped: %s", rel.SkipReason)

			for _, c := range tt.series {
				matched := prevGA3DMatches(scan, func(s Series) bool { return replaySeries(s, c.platform, c.upgradeType) })
				if c.matchesAll {
					assert.Equal(t, prevGA3DRules, matched, "%s %s", c.platform, c.upgradeType)
				} else {
					assert.Empty(t, matched, "%s %s", c.platform, c.upgradeType)
				}
			}
			if tt.noPrevGA3D {
				assert.Empty(t, prevGA3DMatches(scan, func(Series) bool { return true }))
				for _, series := range scan.Series {
					t.Logf("flagged by %v: %+v", ruleNames(series), series.SeriesKey)
				}
			}
			if tt.quiet {
				assert.Equal(t, StatusNoQualifyingChange, scan.Status)
				assert.Empty(t, scan.Series)
			}
			if tt.freshness != "" {
				assert.Equal(t, tt.freshness, rel.Freshness.State, "reasons: %v", rel.Freshness.Reasons)
			}
			if tt.freshness == FreshnessIncomplete {
				assert.NotEqual(t, StatusNoQualifyingChange, scan.Status)
			}
		})
	}
}
