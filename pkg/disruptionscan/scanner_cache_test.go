package disruptionscan

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"cloud.google.com/go/civil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/semaphore"

	"github.com/openshift/sippy/pkg/api"
	v1 "github.com/openshift/sippy/pkg/apis/sippy/v1"
)

// memCache is an in-memory cache.Cache that records the TTL of each entry. It is safe for
// concurrent use, like the Redis cache it stands in for.
type memCache struct {
	mu      sync.Mutex
	entries map[string][]byte
	ttls    map[string]time.Duration
}

func newMemCache() *memCache {
	return &memCache{entries: map[string][]byte{}, ttls: map[string]time.Duration{}}
}

func (m *memCache) Get(_ context.Context, key string, _ time.Duration) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if v, ok := m.entries[key]; ok {
		return v, nil
	}
	return nil, fmt.Errorf("cache miss")
}

func (m *memCache) Set(_ context.Context, key string, content []byte, ttl time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.entries[key] = content
	m.ttls[key] = ttl
	return nil
}

// ttlsWithPrefix returns the TTLs of the entries under a key prefix.
func (m *memCache) ttlsWithPrefix(prefix string) []time.Duration {
	var out []time.Duration
	for k, ttl := range m.ttls {
		if strings.HasPrefix(k, prefix) {
			out = append(out, ttl)
		}
	}
	return out
}

// dropPrefix expires the entries under a key prefix.
func (m *memCache) dropPrefix(prefix string) {
	for k := range m.entries {
		if strings.HasPrefix(k, prefix) {
			delete(m.entries, k)
			delete(m.ttls, k)
		}
	}
}

// cachedTestScanner returns a test scanner backed by an in-memory cache, and a counter of
// report-date lookups.
func cachedTestScanner(t *testing.T, releases []v1.Release, dates ReportDates) (*Scanner, *memCache, *[]Plan, *int) {
	s, plans := testScanner(t, releases, dates)
	c := newMemCache()
	s.cache = c
	digest, err := newConfigDigest(s.cfg)
	require.NoError(t, err)
	s.configDigest = digest
	lookups := 0
	load := s.loaders.reportDates
	s.loaders.reportDates = func(ctx context.Context, rels []string, asOf *civil.Date) (ReportDates, error) {
		lookups++
		return load(ctx, rels, asOf)
	}
	return s, c, plans, &lookups
}

func TestScannerCache(t *testing.T) {
	releases := []v1.Release{
		release("5.0", nil, v1.DisruptionTrackingCap),
		release("4.22", datePtr("2026-10-01"), v1.MetricsCap),
	}
	dates := ReportDates{
		Latest: map[string]civil.Date{"5.0": date("2026-12-01")},
		First:  map[string]civil.Date{"5.0": date("2026-06-01")},
	}
	ctx := context.Background()

	t.Run("equal requests run one scan and the hit is marked cached", func(t *testing.T) {
		for _, req := range []Request{{}, {AsOf: datePtr("2026-11-15")}} {
			s, _, plans, _ := cachedTestScanner(t, releases, dates)
			first, err := s.Scan(ctx, req)
			require.NoError(t, err)
			second, err := s.Scan(ctx, req)
			require.NoError(t, err)
			assert.Len(t, *plans, 1, "the second request is served from the cache")
			assert.False(t, first.Cached)
			assert.True(t, second.Cached)
			second.Cached = false
			first.Config, second.Config = Config{}, Config{}
			assert.Equal(t, first, second, "a cached scan keeps the original generated_at and results")
		}
	})

	t.Run("a release filter naming the only tracked release shares the entry", func(t *testing.T) {
		s, _, plans, _ := cachedTestScanner(t, releases, dates)
		_, err := s.Scan(ctx, Request{})
		require.NoError(t, err)
		_, err = s.Scan(ctx, Request{Release: "5.0"})
		require.NoError(t, err)
		assert.Len(t, *plans, 1)
	})

	t.Run("a config change misses", func(t *testing.T) {
		s, c, plans, _ := cachedTestScanner(t, releases, dates)
		_, err := s.Scan(ctx, Request{})
		require.NoError(t, err)

		changed, _, _, _ := cachedTestScanner(t, releases, dates)
		changed.cache = c
		changed.cfg.Rules[0].ThresholdSeconds++
		changed.configDigest, err = newConfigDigest(changed.cfg)
		require.NoError(t, err)
		changed.loaders.input = s.loaders.input
		scan, err := changed.Scan(ctx, Request{})
		require.NoError(t, err)
		assert.False(t, scan.Cached)
		assert.Len(t, *plans, 2)
	})

	t.Run("release metadata changes", func(t *testing.T) {
		// A scan whose releases are all skipped loads no rows, so the scanner records no plan for it.
		tests := []struct {
			name       string
			mutate     func([]v1.Release) []v1.Release
			wantCached bool
			check      func(t *testing.T, scan Scan, plans []Plan)
		}{
			{
				name:   "a new predecessor misses",
				mutate: func(r []v1.Release) []v1.Release { r[0].PreviousRelease = "4.22"; return r },
				check: func(t *testing.T, _ Scan, plans []Plan) {
					require.Len(t, plans, 2)
					assert.Equal(t, map[string]string{"5.0": "4.22"}, plans[1].PreviousReleases)
				},
			},
			{
				name:   "a tracked release's GA date misses",
				mutate: func(r []v1.Release) []v1.Release { r[0].GADate = datePtr("2026-11-01"); return r },
				check: func(t *testing.T, scan Scan, _ []Plan) {
					assert.Equal(t, StatusAllReleasesSkipped, scan.Status, "the release went GA by the report date")
				},
			},
			{
				name:   "a later development start date misses",
				mutate: func(r []v1.Release) []v1.Release { r[0].DevelopmentStartDate = datePtr("2026-12-05"); return r },
				check: func(t *testing.T, scan Scan, _ []Plan) {
					assert.Equal(t, StatusAllReleasesSkipped, scan.Status, "development starts after the report date")
				},
			},
			{
				name: "losing the baseline's metrics capability misses",
				mutate: func(r []v1.Release) []v1.Release {
					r[1].Capabilities = map[v1.ReleaseCapability]bool{}
					return r
				},
				check: func(t *testing.T, _ Scan, plans []Plan) {
					require.Len(t, plans, 2)
					assert.Nil(t, plans[1].PrevGAs.Current)
				},
			},
			{
				name:       "a status change hits",
				mutate:     func(r []v1.Release) []v1.Release { r[1].Status = "Full Support"; return r },
				wantCached: true,
				check: func(t *testing.T, _ Scan, plans []Plan) {
					assert.Len(t, plans, 1)
				},
			},
			{
				name:       "a different load order hits",
				mutate:     func(r []v1.Release) []v1.Release { slices.Reverse(r); return r },
				wantCached: true,
				check: func(t *testing.T, _ Scan, plans []Plan) {
					assert.Len(t, plans, 1)
				},
			},
		}
		for _, tt := range tests {
			for _, req := range []Request{{}, {AsOf: datePtr("2026-11-15")}} {
				t.Run(fmt.Sprintf("%s/replay=%t", tt.name, req.AsOf != nil), func(t *testing.T) {
					s, _, plans, _ := cachedTestScanner(t, releases, dates)
					_, err := s.Scan(ctx, req)
					require.NoError(t, err)

					changed := tt.mutate(cloneReleases(releases))
					s.loaders.releases = func(context.Context) ([]v1.Release, error) { return changed, nil }
					scan, err := s.Scan(ctx, req)
					require.NoError(t, err)
					assert.Equal(t, tt.wantCached, scan.Cached)
					tt.check(t, scan, *plans)
				})
			}
		}
	})

	t.Run("a new day of data misses once the report-date lookup expires", func(t *testing.T) {
		s, c, plans, lookups := cachedTestScanner(t, releases, dates)
		_, err := s.Scan(ctx, Request{})
		require.NoError(t, err)
		_, err = s.Scan(ctx, Request{})
		require.NoError(t, err)
		assert.Equal(t, 1, *lookups, "the report-date lookup is cached too")
		assert.Len(t, *plans, 1)

		dates.Latest["5.0"] = date("2026-12-02")
		defer func() { dates.Latest["5.0"] = date("2026-12-01") }()
		c.dropPrefix(reportDatesCachePrefix)
		scan, err := s.Scan(ctx, Request{})
		require.NoError(t, err)
		assert.False(t, scan.Cached)
		require.Len(t, *plans, 2)
		assert.Equal(t, date("2026-12-02"), (*plans)[1].ReportDate)
	})

	t.Run("a current scan evaluated on an earlier day misses", func(t *testing.T) {
		s, _, plans, _ := cachedTestScanner(t, releases, dates)
		evaluated := time.Date(2026, 12, 2, 23, 59, 59, 0, time.UTC)
		s.now = func() time.Time { return evaluated }
		_, err := s.Scan(ctx, Request{})
		require.NoError(t, err)

		evaluated = evaluated.Add(time.Second)
		scan, err := s.Scan(ctx, Request{})
		require.NoError(t, err)
		assert.False(t, scan.Cached, "the next day's request must not reuse the prior day's freshness")
		assert.Len(t, *plans, 2)

		replay := Request{AsOf: datePtr("2026-11-15")}
		_, err = s.Scan(ctx, replay)
		require.NoError(t, err)
		evaluated = evaluated.Add(24 * time.Hour)
		scan, err = s.Scan(ctx, replay)
		require.NoError(t, err)
		assert.True(t, scan.Cached, "a replay's key does not depend on the evaluation date")
	})

	t.Run("TTLs follow the data's stability", func(t *testing.T) {
		s, c, _, _ := cachedTestScanner(t, releases, dates)
		_, err := s.Scan(ctx, Request{AsOf: datePtr("2026-11-15")})
		require.NoError(t, err)
		assert.Equal(t, []time.Duration{replayCacheOptions.StableExpiry}, c.ttlsWithPrefix(scanCachePrefix), "settled replay")

		s, c, _, _ = cachedTestScanner(t, releases, dates)
		s.now = time.Now
		_, err = s.Scan(ctx, Request{AsOf: civilToday()})
		require.NoError(t, err)
		assert.Equal(t, []time.Duration{replayCacheOptions.Expiry}, c.ttlsWithPrefix(scanCachePrefix), "replay of today")

		s, c, _, _ = cachedTestScanner(t, releases, dates)
		scan, err := s.Scan(ctx, Request{})
		require.NoError(t, err)
		require.Equal(t, StatusMissing, scan.Status, "the test loader returns no rows")
		ttls := c.ttlsWithPrefix(scanCachePrefix)
		require.Len(t, ttls, 1)
		assert.Positive(t, ttls[0])
		assert.LessOrEqual(t, ttls[0], partialScanCacheTTL, "a partial current scan is cached briefly")
		assert.Equal(t, []time.Duration{reportDatesCacheOptions.Expiry}, c.ttlsWithPrefix(reportDatesCachePrefix))
	})

	t.Run("a partial current scan picks up a same-date correction once it expires", func(t *testing.T) {
		s, c, plans, _ := cachedTestScanner(t, releases, dates)
		first, err := s.Scan(ctx, Request{})
		require.NoError(t, err)
		require.Equal(t, StatusMissing, first.Status)

		c.dropPrefix(scanCachePrefix) // the short TTL elapses; the report date is unchanged
		second, err := s.Scan(ctx, Request{})
		require.NoError(t, err)
		assert.False(t, second.Cached)
		require.Len(t, *plans, 2)
		assert.Equal(t, (*plans)[0].ReportDate, (*plans)[1].ReportDate)
	})

	t.Run("report-date backfills miss", func(t *testing.T) {
		tests := []struct {
			name       string
			req        Request
			before     ReportDates
			after      ReportDates
			wantBefore Status
			wantAfter  Status
		}{
			{
				name:       "a replay admits a release once its first report date is backfilled",
				req:        Request{AsOf: datePtr("2026-11-15")},
				before:     ReportDates{First: map[string]civil.Date{"5.0": date("2026-11-16")}, Latest: map[string]civil.Date{"5.0": date("2026-12-01")}},
				after:      ReportDates{First: map[string]civil.Date{"5.0": date("2026-11-14")}, Latest: map[string]civil.Date{"5.0": date("2026-12-01")}},
				wantBefore: StatusAllReleasesSkipped,
				wantAfter:  StatusMissing,
			},
			{
				name:       "a current scan skips a release whose first report date moves past the report date",
				req:        Request{},
				before:     ReportDates{First: map[string]civil.Date{"5.0": date("2026-11-17")}, Latest: map[string]civil.Date{"5.0": date("2026-12-01")}},
				after:      ReportDates{First: map[string]civil.Date{"5.0": date("2026-12-02")}, Latest: map[string]civil.Date{"5.0": date("2026-12-01")}},
				wantBefore: StatusMissing,
				wantAfter:  StatusAllReleasesSkipped,
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				current := tt.before
				s, c, _, _ := cachedTestScanner(t, releases, ReportDates{})
				s.loaders.reportDates = func(context.Context, []string, *civil.Date) (ReportDates, error) { return current, nil }
				scan, err := s.Scan(ctx, tt.req)
				require.NoError(t, err)
				require.Equal(t, tt.wantBefore, scan.Status)

				current = tt.after
				c.dropPrefix(reportDatesCachePrefix)
				scan, err = s.Scan(ctx, tt.req)
				require.NoError(t, err)
				assert.False(t, scan.Cached)
				assert.Equal(t, tt.wantAfter, scan.Status)
			})
		}
	})

	t.Run("failures are not cached", func(t *testing.T) {
		s, c, _, _ := cachedTestScanner(t, releases, dates)
		boom := errors.New("boom")
		s.loaders.input = func(context.Context, Plan) (Input, error) { return Input{}, boom }
		_, err := s.Scan(ctx, Request{})
		assert.ErrorIs(t, err, boom)
		assert.Empty(t, c.ttlsWithPrefix(scanCachePrefix))
	})
}

func TestScannerCoalescesConcurrentMisses(t *testing.T) {
	releases := []v1.Release{
		release("5.0", nil, v1.DisruptionTrackingCap),
		release("4.22", datePtr("2026-10-01"), v1.MetricsCap),
	}
	dates := ReportDates{
		Latest: map[string]civil.Date{"5.0": date("2026-12-01")},
		First:  map[string]civil.Date{"5.0": date("2026-06-01")},
	}
	const callers = 3

	// synctest.Wait returns only once every caller is durably blocked, which for a caller past the
	// cache lookup means waiting on a shared flight. Each stage's load stays blocked until then, so
	// every caller is known to have joined it, independent of scheduling delays.
	synctest.Test(t, func(t *testing.T) {
		s, _, _, _ := cachedTestScanner(t, releases, dates)
		var releaseLoads, dateLoads, inputLoads atomic.Int32
		releasesBlocked, inputBlocked := make(chan struct{}), make(chan struct{})
		load := s.loaders.releases
		s.loaders.releases = func(ctx context.Context) ([]v1.Release, error) {
			releaseLoads.Add(1)
			<-releasesBlocked
			return load(ctx)
		}
		loadDates := s.loaders.reportDates
		s.loaders.reportDates = func(ctx context.Context, rels []string, asOf *civil.Date) (ReportDates, error) {
			dateLoads.Add(1)
			return loadDates(ctx, rels, asOf)
		}
		s.loaders.input = func(context.Context, Plan) (Input, error) {
			inputLoads.Add(1)
			<-inputBlocked
			return Input{}, nil
		}

		var wg sync.WaitGroup
		scans := make([]Scan, callers)
		errs := make([]error, callers)
		for i := range callers {
			wg.Go(func() {
				scans[i], errs[i] = s.Scan(context.Background(), Request{})
			})
		}
		synctest.Wait()
		close(releasesBlocked)
		// Report dates are not blocked: a caller arriving after their flight finished gets the
		// cached result, so they are still loaded once.
		synctest.Wait()
		close(inputBlocked)
		wg.Wait()

		for i := range callers {
			require.NoError(t, errs[i])
			assert.False(t, scans[i].Cached, "every caller shares the generated scan")
		}
		assert.Equal(t, int32(1), releaseLoads.Load())
		assert.Equal(t, int32(1), dateLoads.Load())
		assert.Equal(t, int32(1), inputLoads.Load())
	})
}

func TestCoalesce(t *testing.T) {
	t.Run("a canceled caller stops waiting while the load finishes for others", func(t *testing.T) {
		var l loadLimiter
		started, unblock := make(chan struct{}), make(chan struct{})
		// The shared load fails if it inherits the first caller's cancellation.
		load := func(ctx context.Context) (int, error) {
			close(started)
			<-unblock
			return 7, ctx.Err()
		}
		ctx, cancel := context.WithCancel(context.Background())
		leader := make(chan error)
		go func() {
			_, err := coalesce(ctx, &l, "k", load)
			leader <- err
		}()
		<-started
		cancel()
		assert.ErrorIs(t, <-leader, context.Canceled)

		type result struct {
			v   int
			err error
		}
		follower := make(chan result)
		go func() {
			v, err := coalesce(context.Background(), &l, "k", func(context.Context) (int, error) { return 0, errors.New("not shared") })
			follower <- result{v, err}
		}()
		time.Sleep(20 * time.Millisecond)
		close(unblock)
		got := <-follower
		require.NoError(t, got.err, "the shared load does not inherit the first caller's cancellation")
		assert.Equal(t, 7, got.v, "the follower shares the load the canceled caller started")
	})

	t.Run("a shared load ends at the limiter's timeout after its caller leaves", func(t *testing.T) {
		l := loadLimiter{timeout: 20 * time.Millisecond}
		loadErr := make(chan error, 1)
		load := func(ctx context.Context) (int, error) {
			<-ctx.Done()
			loadErr <- ctx.Err()
			return 0, ctx.Err()
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := coalesce(ctx, &l, "k", load)
		assert.ErrorIs(t, err, context.Canceled, "the caller stops waiting at once")
		select {
		case err := <-loadErr:
			assert.ErrorIs(t, err, context.DeadlineExceeded, "the detached load gets its own deadline")
		case <-time.After(5 * time.Second):
			t.Fatal("the detached load outlived the limiter's timeout")
		}
	})

	t.Run("errors are shared", func(t *testing.T) {
		var l loadLimiter
		boom := errors.New("boom")
		_, err := coalesce(context.Background(), &l, "k", func(context.Context) (int, error) { return 0, boom })
		assert.ErrorIs(t, err, boom)
	})

	// Without recovery, singleflight re-panics on its own goroutine and this test binary crashes.
	t.Run("a panicking load fails every concurrent caller", func(t *testing.T) {
		var l loadLimiter
		started, unblock := make(chan struct{}), make(chan struct{})
		load := func(context.Context) (int, error) {
			close(started)
			<-unblock
			panic("nil map")
		}
		const callers = 3
		errs := make(chan error, callers)
		go func() {
			_, err := coalesce(context.Background(), &l, "k", load)
			errs <- err
		}()
		<-started
		for range callers - 1 {
			go func() {
				_, err := coalesce(context.Background(), &l, "k", func(context.Context) (int, error) { return 0, errors.New("not shared") })
				errs <- err
			}()
		}
		time.Sleep(20 * time.Millisecond)
		close(unblock)
		for range callers {
			err := <-errs
			require.Error(t, err)
			assert.Contains(t, err.Error(), `coalesced load "k" panicked: nil map`)
		}
	})
}

func TestLoadLimiterInput(t *testing.T) {
	l := loadLimiter{inputSlots: semaphore.NewWeighted(1)}
	require.True(t, l.inputSlots.TryAcquire(1), "occupy the only slot")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	called := false
	_, err := l.input(ctx, Plan{}, func(context.Context, Plan) (Input, error) { called = true; return Input{}, nil })
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.False(t, called, "no load runs without a free slot")

	l.inputSlots.Release(1)
	_, err = l.input(context.Background(), Plan{}, func(context.Context, Plan) (Input, error) { called = true; return Input{}, nil })
	require.NoError(t, err)
	assert.True(t, called)
	assert.True(t, l.inputSlots.TryAcquire(1), "the slot is released after the load")
}

func TestCurrentScanTTL(t *testing.T) {
	untilMidnight := api.CalculateRoundedCacheDuration(currentScanCacheOptions)
	fresh := Release{Release: "5.0", Status: StatusNoQualifyingChange, Freshness: Freshness{State: FreshnessFresh}}
	withState := func(state FreshnessState, status Status) Release {
		r := fresh
		r.Freshness.State, r.Status = state, status
		return r
	}
	tests := []struct {
		name        string
		scan        Scan
		wantPartial bool
	}{
		{"fresh releases", Scan{Status: StatusNoQualifyingChange, Releases: []Release{fresh}}, false},
		{"qualifying changes on fresh data", Scan{Status: StatusQualifying, Releases: []Release{withState(FreshnessFresh, StatusQualifying)}}, false},
		{"stale data can gain a newer raw run", Scan{Status: StatusStale, Releases: []Release{withState(FreshnessStale, StatusStale)}}, true},
		{"skipped releases only", Scan{Status: StatusAllReleasesSkipped, Releases: []Release{{Release: "5.0", Status: StatusSkipped}}}, false},
		{"a missing scan", Scan{Status: StatusMissing}, true},
		{"an incomplete release", Scan{Status: StatusIncomplete, Releases: []Release{withState(FreshnessIncomplete, StatusIncomplete)}}, true},
		{"qualifying changes beside an incomplete release", Scan{Status: StatusQualifying, Releases: []Release{
			withState(FreshnessFresh, StatusQualifying), withState(FreshnessIncomplete, StatusIncomplete),
		}}, true},
		{"qualifying changes beside a stale release", Scan{Status: StatusQualifying, Releases: []Release{
			withState(FreshnessFresh, StatusQualifying), withState(FreshnessStale, StatusStale),
		}}, true},
		{"qualifying changes on a missing release", Scan{Status: StatusQualifying, Releases: []Release{withState(FreshnessMissing, StatusQualifying)}}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.wantPartial, hasPartialData(tt.scan))
			ttl := currentScanTTL(tt.scan)
			if tt.wantPartial {
				assert.Positive(t, ttl)
				assert.LessOrEqual(t, ttl, partialScanCacheTTL, "partial scans are cached briefly")
			} else {
				assert.InDelta(t, untilMidnight.Seconds(), ttl.Seconds(), 5, "complete scans last until midnight")
			}
		})
	}
}

// cloneReleases copies releases deeply enough that a test can change capabilities without
// touching the originals.
func cloneReleases(releases []v1.Release) []v1.Release {
	out := make([]v1.Release, len(releases))
	for i, r := range releases {
		r.Capabilities = maps.Clone(r.Capabilities)
		out[i] = r
	}
	return out
}

func civilToday() *civil.Date {
	d := civil.DateOf(time.Now().UTC())
	return &d
}

func TestNewConfigDigest(t *testing.T) {
	base := repoConfig(t)
	digest := func(mutate func(*Config)) string {
		cfg := repoConfig(t)
		mutate(&cfg)
		d, err := newConfigDigest(cfg)
		require.NoError(t, err)
		return d
	}
	same := digest(func(*Config) {})
	want, err := newConfigDigest(base)
	require.NoError(t, err)
	assert.Equal(t, want, same, "equal configs share a digest")
	assert.NotEqual(t, same, digest(func(c *Config) { c.Rules[0].ThresholdSeconds++ }), "rule change")
	assert.NotEqual(t, same, digest(func(c *Config) { c.Source.Table = "p.d.other" }), "source table, which the response omits")
}
