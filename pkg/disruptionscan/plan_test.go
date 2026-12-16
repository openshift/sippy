package disruptionscan

import (
	"errors"
	"slices"
	"testing"

	"cloud.google.com/go/civil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/openshift/sippy/pkg/apis/sippy/v1"
)

func release(name string, ga *civil.Date, caps ...v1.ReleaseCapability) v1.Release {
	r := v1.Release{Release: name, GADate: ga, Capabilities: map[v1.ReleaseCapability]bool{}}
	for _, c := range caps {
		r.Capabilities[c] = true
	}
	return r
}

func date(s string) civil.Date {
	d, err := civil.ParseDate(s)
	if err != nil {
		panic(err)
	}
	return d
}

func datePtr(s string) *civil.Date {
	d := date(s)
	return &d
}

func TestTrackedReleases(t *testing.T) {
	releases := []v1.Release{
		release("5.0", nil, v1.DisruptionTrackingCap),
		release("4.23", nil, v1.DisruptionTrackingCap, v1.MetricsCap),
		release("4.22", datePtr("2026-10-01"), v1.MetricsCap),
	}
	tests := []struct {
		name    string
		only    string
		want    []string
		wantErr bool
	}{
		{"all tracked", "", []string{"5.0", "4.23"}, false},
		{"one tracked", "4.23", []string{"4.23"}, false},
		{"untracked release", "4.22", nil, true},
		{"unknown release", "3.11", nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := trackedReleases(releases, tt.only)
			if tt.wantErr {
				var reqErr *RequestError
				require.True(t, errors.As(err, &reqErr), "want RequestError, got %v", err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestSelectPrevGA(t *testing.T) {
	releases := []v1.Release{
		release("4.21", datePtr("2026-03-01"), v1.MetricsCap),
		release("4.22", datePtr("2026-10-01"), v1.MetricsCap),
		release("4.23", datePtr("2027-03-01"), v1.MetricsCap),        // GA after the report date
		release("4.22-okd", datePtr("2026-11-01")),                   // no metrics capability
		release("5.0", nil, v1.MetricsCap, v1.DisruptionTrackingCap), // not GA
	}
	tests := []struct {
		name       string
		reportDate string
		want       *PrevGABaseline
	}{
		{"latest GA with metrics", "2026-12-01", &PrevGABaseline{Release: "4.22", GADate: date("2026-10-01")}},
		{"replay before latest GA", "2026-09-30", &PrevGABaseline{Release: "4.21", GADate: date("2026-03-01")}},
		{"GA on the report date counts", "2026-10-01", &PrevGABaseline{Release: "4.22", GADate: date("2026-10-01")}},
		{"no GA yet", "2025-01-01", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, selectPrevGA(releases, date(tt.reportDate)))
		})
	}
}

// TestSelectPrevGATieIsOrderIndependent checks that releases sharing a GA date resolve to the
// same baseline whatever order they load in.
func TestSelectPrevGATieIsOrderIndependent(t *testing.T) {
	tests := []struct {
		name     string
		releases []v1.Release
		want     string
	}{
		{
			name: "higher minor wins",
			releases: []v1.Release{
				release("4.22", datePtr("2026-10-01"), v1.MetricsCap),
				release("4.23", datePtr("2026-10-01"), v1.MetricsCap),
			},
			want: "4.23",
		},
		{
			name: "versions compare numerically, not as strings",
			releases: []v1.Release{
				release("4.9", datePtr("2026-10-01"), v1.MetricsCap),
				release("4.10", datePtr("2026-10-01"), v1.MetricsCap),
			},
			want: "4.10",
		},
		{
			name: "a version beats an unparseable name",
			releases: []v1.Release{
				release("4.22", datePtr("2026-10-01"), v1.MetricsCap),
				release("Presubmits", datePtr("2026-10-01"), v1.MetricsCap),
			},
			want: "4.22",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reversed := slices.Clone(tt.releases)
			slices.Reverse(reversed)
			reportDate := date("2026-12-01")
			want := &PrevGABaseline{Release: tt.want, GADate: date("2026-10-01")}
			assert.Equal(t, want, selectPrevGA(tt.releases, reportDate), "forward order")
			assert.Equal(t, want, selectPrevGA(reversed, reportDate), "reversed order")
		})
	}
}

func TestCompareReleases(t *testing.T) {
	tests := []struct {
		a, b string
		want int
	}{
		{"4.10", "4.9", 1},
		{"5.0", "4.23", 1},
		{"4.22", "4.22", 0},
		{"4.22", "4.22.0", -1}, // equal versions fall back to the string order
		{"Presubmits", "4.22", -1},
		{"aaa", "bbb", -1},
	}
	for _, tt := range tests {
		t.Run(tt.a+" vs "+tt.b, func(t *testing.T) {
			assert.Equal(t, tt.want, compareReleases(tt.a, tt.b))
			assert.Equal(t, -tt.want, compareReleases(tt.b, tt.a), "antisymmetric")
		})
	}
}

// TestPlanIsIndependentOfReleaseOrder checks that the release load order changes neither the
// tracked releases, which are part of the scan cache key, nor the plan.
func TestPlanIsIndependentOfReleaseOrder(t *testing.T) {
	cfg := repoConfig(t)
	releases := []v1.Release{
		release("4.9", nil, v1.DisruptionTrackingCap),
		release("5.0", nil, v1.DisruptionTrackingCap),
		release("4.22", datePtr("2026-10-01"), v1.MetricsCap),
		release("4.23", datePtr("2026-10-01"), v1.MetricsCap, v1.DisruptionTrackingCap),
		release("4.10", nil, v1.DisruptionTrackingCap),
	}
	reversed := slices.Clone(releases)
	slices.Reverse(reversed)
	dates := ReportDates{Latest: map[string]civil.Date{"5.0": date("2026-12-01")}}

	tracked, err := trackedReleases(releases, "")
	require.NoError(t, err)
	trackedReversed, err := trackedReleases(reversed, "")
	require.NoError(t, err)
	assert.Equal(t, []string{"5.0", "4.23", "4.10", "4.9"}, tracked, "newest first")
	assert.Equal(t, tracked, trackedReversed)
	assert.Equal(t, planningMetadata(releases), planningMetadata(reversed))

	plan := newPlan(cfg, Request{}, releases, tracked, dates)
	planReversed := newPlan(cfg, Request{}, reversed, trackedReversed, dates)
	assert.Equal(t, plan, planReversed)
	assert.Equal(t, &PrevGABaseline{Release: "4.23", GADate: date("2026-10-01")}, plan.PrevGAs.Current)
}

func TestNewPlan(t *testing.T) {
	cfg := repoConfig(t)
	releases := []v1.Release{
		release("5.0", nil, v1.DisruptionTrackingCap),
		release("4.22", datePtr("2026-10-01"), v1.MetricsCap),
	}
	releases[0].PreviousRelease = "4.22"
	latest := ReportDates{Latest: map[string]civil.Date{"5.0": date("2026-12-01"), "4.23": date("2026-11-28")}}

	current := newPlan(cfg, Request{}, releases, []string{"5.0", "4.23"}, latest)
	assert.Equal(t, date("2026-12-01"), current.ReportDate, "current scan uses the latest report date")
	assert.False(t, current.Replay)
	assert.Equal(t, &PrevGABaseline{Release: "4.22", GADate: date("2026-10-01")}, current.PrevGAs.Current)
	assert.Equal(t, []int{3, 7}, current.CurrentLookbacks)
	assert.Equal(t, date("2026-11-17"), current.earliestCurrentDate(cfg), "covers the 14-report freshness history")
	assert.Equal(t, date("2026-11-29"), current.holdStart(cfg), "covers the 3-report hold")
	assert.Equal(t, map[string]string{"5.0": "4.22"}, current.PreviousReleases, "releases without a predecessor are left out")

	replay := newPlan(cfg, Request{AsOf: datePtr("2026-11-15")}, releases, []string{"5.0"}, latest)
	assert.Equal(t, date("2026-11-15"), replay.ReportDate)
	assert.True(t, replay.Replay)

	empty := newPlan(cfg, Request{}, releases, []string{"5.0"}, ReportDates{})
	assert.True(t, empty.ReportDate.IsZero())
	assert.Nil(t, empty.PrevGAs.Current)
}

func TestNewPlanHeldPrevGAs(t *testing.T) {
	cfg := repoConfig(t)
	releases := []v1.Release{
		release("5.0", nil, v1.DisruptionTrackingCap),
		release("4.22", datePtr("2026-10-01"), v1.MetricsCap),
		release("4.23", datePtr("2026-11-30"), v1.MetricsCap),
	}
	old := PrevGABaseline{Release: "4.22", GADate: date("2026-10-01")}
	newer := PrevGABaseline{Release: "4.23", GADate: date("2026-11-30")}
	tests := []struct {
		name       string
		reportDate string
		wantPrevGA *PrevGABaseline
		wantHeld   []PrevGABaseline
	}{
		{"GA inside the hold window keeps the old baseline for earlier reports", "2026-12-01", &newer, []PrevGABaseline{old}},
		{"GA on the report date", "2026-11-30", &newer, []PrevGABaseline{old}},
		{"GA before the hold window", "2026-12-03", &newer, nil},
		{"no GA inside the hold window", "2026-11-15", &old, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plan := newPlan(cfg, Request{AsOf: datePtr(tt.reportDate)}, releases, []string{"5.0"}, ReportDates{})
			assert.Equal(t, tt.wantPrevGA, plan.PrevGAs.Current)
			assert.Equal(t, tt.wantHeld, plan.PrevGAs.Held)
			for d := plan.holdStart(cfg); !d.After(plan.ReportDate); d = d.AddDays(1) {
				assert.Equal(t, selectPrevGA(releases, d), plan.PrevGAs.on(d), "baseline on %s", d)
			}
		})
	}
}

func TestPrevGABaselinesOn(t *testing.T) {
	old := PrevGABaseline{Release: "4.22", GADate: date("2026-10-01")}
	newer := PrevGABaseline{Release: "4.23", GADate: date("2026-11-30")}
	baselines := PrevGABaselines{Current: &newer, Held: []PrevGABaseline{old}}
	assert.Equal(t, &old, baselines.on(date("2026-11-29")))
	assert.Equal(t, &newer, baselines.on(date("2026-11-30")))
	assert.Nil(t, baselines.on(date("2026-09-30")), "no baseline before the first GA")
	assert.Nil(t, PrevGABaselines{}.on(date("2026-11-30")))
}

func TestNewPlanSkipsReleasesNotInDevelopment(t *testing.T) {
	cfg := repoConfig(t)
	devStart := func(r v1.Release, d string) v1.Release {
		r.DevelopmentStartDate = datePtr(d)
		return r
	}
	releases := []v1.Release{
		release("4.22", datePtr("2026-10-01"), v1.MetricsCap),
		release("5.0", datePtr("2026-11-03"), v1.DisruptionTrackingCap, v1.MetricsCap),
		devStart(release("5.1", nil, v1.DisruptionTrackingCap), "2026-08-01"),
		devStart(release("5.2", nil, v1.DisruptionTrackingCap), "2026-11-15"),
	}
	tracked := []string{"5.0", "5.1", "5.2"}
	first := map[string]civil.Date{"5.0": date("2026-03-01"), "5.1": date("2026-08-05"), "5.2": date("2026-11-24")}
	tests := []struct {
		name       string
		reportDate string
		want       []string
		// wantSkipped maps skipped releases to a fragment of their reason.
		wantSkipped map[string]string
	}{
		{"before GA every release that has started reporting is scanned", "2026-11-02", []string{"5.0", "5.1"},
			map[string]string{"5.2": "development starts on 2026-11-15"}},
		{"GA on the report date skips the release", "2026-11-03", []string{"5.1"},
			map[string]string{"5.0": "went GA on 2026-11-03", "5.2": "development starts"}},
		{"development started but no report yet", "2026-11-20", []string{"5.1"},
			map[string]string{"5.0": "went GA", "5.2": "first reported on 2026-11-24"}},
		{"every release in development is scanned", "2026-12-01", []string{"5.1", "5.2"},
			map[string]string{"5.0": "went GA"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plan := newPlan(cfg, Request{AsOf: datePtr(tt.reportDate)}, releases, tracked, ReportDates{First: first})
			assert.Equal(t, tt.want, plan.Releases)
			require.Len(t, plan.Skipped, len(tt.wantSkipped))
			for _, s := range plan.Skipped {
				assert.Contains(t, s.Reason, tt.wantSkipped[s.Release], s.Release)
			}
		})
	}
}
