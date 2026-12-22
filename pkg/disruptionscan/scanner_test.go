package disruptionscan

import (
	"context"
	"errors"
	"testing"
	"time"

	"cloud.google.com/go/civil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/openshift/sippy/pkg/apis/sippy/v1"
)

func TestAnnotateRawFreshness(t *testing.T) {
	now := time.Date(2026, 12, 21, 18, 34, 0, 0, time.UTC)
	reason := "0 series with a 3-day lookback pass the relevance floor"
	for _, test := range []struct {
		name           string
		state          FreshnessState
		replay         bool
		before, newest time.Time
		loadErr        error
		wantReason     string
	}{
		{name: "incomplete with an old raw run", state: FreshnessIncomplete, before: now,
			newest: now.Add(-72 * time.Hour).In(time.FixedZone("EST", -5*60*60)), wantReason: "no disruption job runs loaded since 2026-12-18 18:34Z"},
		{name: "stale with an old raw run", state: FreshnessStale, before: now,
			newest: now.Add(-72 * time.Hour), wantReason: "no disruption job runs loaded since 2026-12-18 18:34Z"},
		{name: "recent load at the configured cutoff", state: FreshnessIncomplete, before: now, newest: now.Add(-48 * time.Hour), wantReason: reason},
		{name: "incomplete with no raw runs in the window", state: FreshnessIncomplete, before: now,
			wantReason: "no disruption job runs loaded in the last 30 days"},
		{name: "stale with no raw runs in the window", state: FreshnessStale, before: now,
			wantReason: "no disruption job runs loaded in the last 30 days"},
		{name: "lookup failure", state: FreshnessStale, before: now, loadErr: errors.New("raw table unavailable"), wantReason: reason},
		{name: "replay compares to the end of the report day", state: FreshnessIncomplete, replay: true,
			before: date("2026-12-20").In(time.UTC), newest: now.Add(-72 * time.Hour), wantReason: reason},
		{name: "fresh release skips lookup", state: FreshnessFresh, wantReason: reason},
		{name: "missing release skips lookup", state: FreshnessMissing, wantReason: reason},
	} {
		t.Run(test.name, func(t *testing.T) {
			scanner := Scanner{cfg: Config{Freshness: FreshnessConfig{MaxRawRunAgeHours: 48}}}
			var called bool
			scanner.loaders.latestRawRuns = func(_ context.Context, releases []string, before time.Time) (map[string]time.Time, error) {
				called = true
				assert.Equal(t, []string{"5.1"}, releases)
				assert.Equal(t, test.before, before)
				latest := map[string]time.Time{"5.2": now.Add(-72 * time.Hour)}
				if !test.newest.IsZero() {
					latest["5.1"] = test.newest
				}
				return latest, test.loadErr
			}
			scan := Scan{Provenance: Provenance{ReportDate: datePtr("2026-12-19"), Replay: test.replay}, Releases: []Release{
				{Release: "5.1", Freshness: Freshness{State: test.state, Reasons: []string{reason}}},
				{Release: "5.2", Freshness: Freshness{State: FreshnessFresh}},
			}}
			scanner.annotateRawFreshness(t.Context(), &scan, now)
			assert.Equal(t, !test.before.IsZero(), called)
			assert.Equal(t, test.state, scan.Releases[0].Freshness.State)
			assert.Equal(t, []string{test.wantReason}, scan.Releases[0].Freshness.Reasons)
			assert.Empty(t, scan.Releases[1].Freshness.Reasons)
		})
	}
}

func testScanner(t *testing.T, releases []v1.Release, dates ReportDates) (*Scanner, *[]Plan) {
	cfg := repoConfig(t)
	var plans []Plan
	return &Scanner{
		cfg: cfg,
		loaders: scanLoaders{
			releases: func(context.Context) ([]v1.Release, error) { return releases, nil },
			reportDates: func(_ context.Context, rels []string, asOf *civil.Date) (ReportDates, error) {
				out := ReportDates{Latest: map[string]civil.Date{}, First: map[string]civil.Date{}}
				for _, r := range rels {
					if d, ok := dates.Latest[r]; ok && (asOf == nil || !d.After(*asOf)) {
						out.Latest[r] = d
					}
					if d, ok := dates.First[r]; ok {
						out.First[r] = d
					}
				}
				return out, nil
			},
			input: func(_ context.Context, p Plan) (Input, error) {
				plans = append(plans, p)
				return Input{}, nil
			},
		},
		now: func() time.Time { return time.Date(2026, 12, 2, 8, 0, 0, 0, time.UTC) },
	}, &plans
}

func TestScannerScan(t *testing.T) {
	releases := []v1.Release{
		release("5.0", nil, v1.DisruptionTrackingCap),
		release("4.22", datePtr("2026-10-01"), v1.MetricsCap),
	}
	latest := ReportDates{
		Latest: map[string]civil.Date{"5.0": date("2026-12-01")},
		First:  map[string]civil.Date{"5.0": date("2026-06-01")},
	}

	t.Run("current scan plans the latest report date", func(t *testing.T) {
		s, plans := testScanner(t, releases, latest)
		scan, err := s.Scan(context.Background(), Request{})
		require.NoError(t, err)
		require.Len(t, *plans, 1)
		p := (*plans)[0]
		assert.Equal(t, date("2026-12-01"), p.ReportDate)
		assert.Equal(t, []string{"5.0"}, p.Releases)
		assert.Equal(t, &PrevGABaseline{Release: "4.22", GADate: date("2026-10-01")}, p.PrevGAs.Current)
		assert.False(t, scan.Replay)
		assert.Equal(t, StatusMissing, scan.Status, "no in-scope rows on the latest report date")
	})

	t.Run("as_of replays a past date", func(t *testing.T) {
		s, plans := testScanner(t, releases, latest)
		scan, err := s.Scan(context.Background(), Request{AsOf: datePtr("2026-11-15")})
		require.NoError(t, err)
		require.Len(t, *plans, 1)
		assert.Equal(t, date("2026-11-15"), (*plans)[0].ReportDate)
		assert.True(t, scan.Replay)
		assert.Equal(t, StatusMissing, scan.Status)
	})

	t.Run("a current scan bounds report dates by today", func(t *testing.T) {
		future := ReportDates{
			Latest: map[string]civil.Date{"5.0": date("2026-12-05")},
			First:  map[string]civil.Date{"5.0": date("2026-06-01")},
		}
		s, plans := testScanner(t, releases, future)
		var bounds []*civil.Date
		load := s.loaders.reportDates
		s.loaders.reportDates = func(ctx context.Context, rels []string, asOf *civil.Date) (ReportDates, error) {
			bounds = append(bounds, asOf)
			return load(ctx, rels, asOf)
		}
		scan, err := s.Scan(context.Background(), Request{})
		require.NoError(t, err)
		assert.Equal(t, []*civil.Date{datePtr("2026-12-02")}, bounds, "the lookup is bounded by the evaluation date")
		assert.Empty(t, *plans, "a future report date is not evaluated as the current, fresh one")
		assert.Nil(t, scan.ReportDate)
		assert.Equal(t, StatusMissing, scan.Status)
	})

	t.Run("future as_of is a request error", func(t *testing.T) {
		s, plans := testScanner(t, releases, latest)
		_, err := s.Scan(context.Background(), Request{AsOf: datePtr("2026-12-03")})
		var reqErr *RequestError
		require.True(t, errors.As(err, &reqErr), "got %v", err)
		assert.Empty(t, *plans)
	})

	t.Run("untracked release is a request error", func(t *testing.T) {
		s, _ := testScanner(t, releases, latest)
		_, err := s.Scan(context.Background(), Request{Release: "4.22"})
		var reqErr *RequestError
		require.True(t, errors.As(err, &reqErr), "got %v", err)
	})

	t.Run("no tracked releases skips data loading", func(t *testing.T) {
		s, plans := testScanner(t, []v1.Release{release("4.22", datePtr("2026-10-01"), v1.MetricsCap)}, latest)
		scan, err := s.Scan(context.Background(), Request{})
		require.NoError(t, err)
		assert.Equal(t, StatusNoTrackedReleases, scan.Status)
		assert.Empty(t, *plans)
	})

	t.Run("no report dates skips data loading", func(t *testing.T) {
		s, plans := testScanner(t, releases, ReportDates{})
		scan, err := s.Scan(context.Background(), Request{})
		require.NoError(t, err)
		assert.Equal(t, StatusMissing, scan.Status)
		assert.Nil(t, scan.ReportDate)
		assert.Empty(t, *plans)
	})

	t.Run("releases not in development skip data loading", func(t *testing.T) {
		withGA := []v1.Release{
			release("5.0", datePtr("2026-11-20"), v1.DisruptionTrackingCap, v1.MetricsCap),
			release("4.22", datePtr("2026-10-01"), v1.MetricsCap),
		}
		s, plans := testScanner(t, withGA, latest)
		scan, err := s.Scan(context.Background(), Request{})
		require.NoError(t, err)
		assert.Empty(t, *plans)
		assert.Equal(t, StatusAllReleasesSkipped, scan.Status)
		require.Len(t, scan.Releases, 1)
		assert.Equal(t, StatusSkipped, scan.Releases[0].Status)
		assert.Contains(t, scan.Releases[0].SkipReason, "went GA on 2026-11-20")
	})

	t.Run("loader failures are wrapped", func(t *testing.T) {
		s, _ := testScanner(t, releases, latest)
		boom := errors.New("boom")
		s.loaders.input = func(context.Context, Plan) (Input, error) { return Input{}, boom }
		_, err := s.Scan(context.Background(), Request{})
		assert.ErrorIs(t, err, boom)
		var reqErr *RequestError
		assert.False(t, errors.As(err, &reqErr))
	})
}
