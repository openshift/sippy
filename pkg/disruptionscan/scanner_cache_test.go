package disruptionscan

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/civil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/openshift/sippy/pkg/apis/sippy/v1"
)

// memCache is an in-memory cache.Cache that records the TTL of each entry.
type memCache struct {
	entries map[string][]byte
	ttls    map[string]time.Duration
}

func newMemCache() *memCache {
	return &memCache{entries: map[string][]byte{}, ttls: map[string]time.Duration{}}
}

func (m *memCache) Get(_ context.Context, key string, _ time.Duration) ([]byte, error) {
	if v, ok := m.entries[key]; ok {
		return v, nil
	}
	return nil, fmt.Errorf("cache miss")
}

func (m *memCache) Set(_ context.Context, key string, content []byte, ttl time.Duration) error {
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
	load := s.loadReportDates
	s.loadReportDates = func(ctx context.Context, rels []string, asOf *civil.Date) (ReportDates, error) {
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
		changed.loadInput = s.loadInput
		scan, err := changed.Scan(ctx, Request{})
		require.NoError(t, err)
		assert.False(t, scan.Cached)
		assert.Len(t, *plans, 2)
	})

	t.Run("a predecessor change misses", func(t *testing.T) {
		for _, req := range []Request{{}, {AsOf: datePtr("2026-11-15")}} {
			s, _, plans, _ := cachedTestScanner(t, releases, dates)
			_, err := s.Scan(ctx, req)
			require.NoError(t, err)

			withPredecessor := append([]v1.Release{}, releases...)
			withPredecessor[0].PreviousRelease = "4.22"
			s.loadReleases = func(context.Context) ([]v1.Release, error) { return withPredecessor, nil }
			scan, err := s.Scan(ctx, req)
			require.NoError(t, err)
			assert.False(t, scan.Cached, "a newly admitted major upgrade origin must be evaluated")
			require.Len(t, *plans, 2)
			assert.Equal(t, map[string]string{"5.0": "4.22"}, (*plans)[1].PreviousReleases)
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
		_, err = s.Scan(ctx, Request{})
		require.NoError(t, err)
		ttls := c.ttlsWithPrefix(scanCachePrefix)
		require.Len(t, ttls, 1)
		assert.Positive(t, ttls[0])
		assert.LessOrEqual(t, ttls[0], 24*time.Hour, "a current scan expires by the next UTC midnight")
		assert.Equal(t, []time.Duration{reportDatesCacheOptions.Expiry}, c.ttlsWithPrefix(reportDatesCachePrefix))
	})

	t.Run("failures are not cached", func(t *testing.T) {
		s, c, _, _ := cachedTestScanner(t, releases, dates)
		boom := errors.New("boom")
		s.loadInput = func(context.Context, Plan) (Input, error) { return Input{}, boom }
		_, err := s.Scan(ctx, Request{})
		assert.ErrorIs(t, err, boom)
		assert.Empty(t, c.ttlsWithPrefix(scanCachePrefix))
	})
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
