package disruptionscan

import (
	"context"
	"os"
	"testing"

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
	cfg, err := DefaultConfig()
	require.NoError(t, err)
	s := NewBigQueryScanner(client, cfg)
	load := s.loadReleases
	s.loadReleases = func(ctx context.Context) ([]v1.Release, error) {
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
	dates, err := s.loadReportDates(context.Background(), tracked, nil)
	require.NoError(t, err)
	plan := newPlan(s.cfg, Request{}, releases, tracked, dates)
	plan.CurrentLookbacks = sets.List(lookbacks.Insert(plan.CurrentLookbacks...))
	return plan
}

func viewKey(r viewRow) DeltaKey {
	return DeltaKey{Release: r.Release, Key: r.key(), LookbackDays: int(r.LookbackDays)}
}

// TestDeltaParityWithViewsFunctional checks that deltas computed for the latest report date match
// both V5 delta views. Every view row must have a computed counterpart; extra computed rows can come
// from releases already granted disruptionTracking.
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
	releases, err := s.loadReleases(context.Background())
	require.NoError(t, err)
	plan := latestPlan(t, s, releases, track, lookbacks)
	require.NotNil(t, plan.PrevGA, "no previous GA release found")
	in, err := s.loadInput(context.Background(), plan)
	require.NoError(t, err)
	t.Logf("report date %s, prev GA %s on %s, %d rows", plan.ReportDate, plan.PrevGA.Release, plan.PrevGA.GADate, len(in.Rows))

	for kind, rows := range views {
		t.Run(string(kind), func(t *testing.T) {
			if kind == BaselineDaysAgo {
				// The view joins without FeatureSet, pairing default rows with techpreview rows, so it
				// has more rows than keys. The scan joins on FeatureSet; the view fix is tracked on TRT-3145.
				t.Skip("DeltaCurrentVs14DaysAgoV5 joins without FeatureSet (TRT-3145)")
			}
			computed := Deltas(s.cfg, plan, in, kind)
			mismatches := 0
			for _, r := range rows {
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
			t.Logf("%d view rows compared against %d computed deltas", len(rows), len(computed))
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

// TestReplayKnownIncreaseFunctional replays the TRT-3145 cases: the OCPBUGS-136964 increase on Azure,
// the quiet window, and the reports whose job runs collapsed.
func TestReplayKnownIncreaseFunctional(t *testing.T) {
	client := functionalClient(t)
	s := functionalScanner(t, client, sets.New(replayRelease))

	type seriesCheck struct {
		platform, upgradeType string
		// matchesAll requires every 3-day prev-GA rule to match; otherwise none may match.
		matchesAll bool
	}
	tests := []struct {
		asOf   string
		series []seriesCheck
		// noPrevGA3D requires no series in the scan to match a 3-day prev-GA rule. The 7-day rules may
		// still match series whose 3-day rows fall below the relevance floor.
		noPrevGA3D bool
		// incomplete requires the release to be incomplete, so the scan cannot read as no change.
		incomplete bool
	}{
		{asOf: "2026-10-27", series: []seriesCheck{{platform: "azure"}}},
		{asOf: "2026-10-31", series: []seriesCheck{
			{platform: "azure", upgradeType: "minor", matchesAll: true},
			{platform: "azure", upgradeType: "micro", matchesAll: true},
			{platform: "aws", upgradeType: "minor"},
			{platform: "aws", upgradeType: "micro"},
		}},
		{asOf: "2026-11-10", series: []seriesCheck{{platform: "azure", upgradeType: "micro"}}},
		{asOf: "2026-11-19", incomplete: true},
		{asOf: "2026-11-20", incomplete: true},
		{asOf: "2026-11-21", incomplete: true},
		{asOf: "2026-12-01", noPrevGA3D: true},
		{asOf: "2026-12-02", noPrevGA3D: true},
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
			if tt.incomplete {
				assert.Equal(t, FreshnessIncomplete, rel.Freshness.State, "reasons: %v", rel.Freshness.Reasons)
				assert.NotEqual(t, StatusNoQualifyingChange, scan.Status)
			}
		})
	}
}
