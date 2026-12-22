package disruptionscan

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"cloud.google.com/go/civil"
	log "github.com/sirupsen/logrus"
	"golang.org/x/sync/semaphore"
	"golang.org/x/sync/singleflight"

	"github.com/openshift/sippy/pkg/api"
	"github.com/openshift/sippy/pkg/apis/cache"
	v1 "github.com/openshift/sippy/pkg/apis/sippy/v1"
)

// Cache key prefixes keep scan and report-date entries apart from other Sippy cache entries.
const (
	scanCachePrefix        = "DisruptionScan~"
	reportDatesCachePrefix = "DisruptionScanReportDates~"
)

// releasesFlightKey coalesces concurrent release-metadata loads. Scan and report-date flights use
// their prefixed cache keys, so they cannot collide with it.
const releasesFlightKey = "DisruptionScanReleases"

// maxConcurrentInputLoads caps concurrent percentile and range query pairs and raw freshness lookups,
// so a burst of distinct scans cannot fan out across BigQuery.
const maxConcurrentInputLoads = 4

// sharedLoadTimeout bounds a coalesced load, including any wait for an input slot. A shared load
// outlives the caller that started it, so without its own deadline a slow BigQuery could keep
// abandoned loads holding input slots indefinitely.
const sharedLoadTimeout = 5 * time.Minute

var (
	// currentScanCacheOptions expires a current scan at the next UTC midnight. Freshness compares the
	// report date with today's date, so an entry must not outlive the day it was computed on. A new
	// report date changes the key instead, through the report dates.
	currentScanCacheOptions = cache.RequestOptions{CRTimeRoundingFactor: 24 * time.Hour}
	// partialScanCacheTTL bounds caching of current scans with missing, incomplete, or stale data.
	// Report rows and raw-ingestion freshness can change without a change to the cache key.
	partialScanCacheTTL = 15 * time.Minute
	// replayCacheOptions keeps replays of settled report dates for a week, since their rows no
	// longer change. A replay of a recent date may still gain a late load, so it gets an hour.
	replayCacheOptions = cache.RequestOptions{
		Expiry:       time.Hour,
		StableAge:    48 * time.Hour,
		StableExpiry: 7 * 24 * time.Hour,
	}
	// reportDatesCacheOptions bounds how long a current scan can miss a new day of data.
	reportDatesCacheOptions = cache.RequestOptions{Expiry: 15 * time.Minute}
)

// releasesLoaderFunc returns release definitions, including capabilities and GA dates.
type releasesLoaderFunc func(ctx context.Context) ([]v1.Release, error)

// reportDatesLoaderFunc returns each release's first report date and its latest, bounded by asOf
// when non-nil.
type reportDatesLoaderFunc func(ctx context.Context, releases []string, asOf *civil.Date) (ReportDates, error)

// inputLoaderFunc loads the rows a plan needs.
type inputLoaderFunc func(ctx context.Context, plan Plan) (Input, error)

// latestRawRunsFunc reads the latest loaded disruption job start for each release within the raw-run lookback.
type latestRawRunsFunc func(ctx context.Context, releases []string, before time.Time) (map[string]time.Time, error)

// Scanner runs read-only disruption scans. Its data access sits behind function fields so the
// orchestration is testable without BigQuery.
type Scanner struct {
	cfg Config
	// cache holds computed scans and report-date lookups; nil disables caching.
	cache cache.Cache
	// configDigest identifies cfg in cache keys, so a rule change misses scans cached under old rules.
	configDigest string
	loaders      scanLoaders
	now          func() time.Time
	loads        loadLimiter
}

// scanLoaders are the data source reads a scan makes, kept together so tests can replace any of
// them without BigQuery.
type scanLoaders struct {
	releases      releasesLoaderFunc
	reportDates   reportDatesLoaderFunc
	input         inputLoaderFunc
	latestRawRuns latestRawRunsFunc
}

// loadLimiter keeps a burst of requests from multiplying BigQuery work: concurrent identical
// lookups and scans share one load, and only a few input loads run at once.
type loadLimiter struct {
	inflight singleflight.Group
	// inputSlots bounds concurrent input loads; nil leaves them unbounded.
	inputSlots *semaphore.Weighted
	// timeout bounds each shared load; zero leaves them unbounded.
	timeout time.Duration
}

// input loads a plan's rows once an input slot is free.
func (l *loadLimiter) input(ctx context.Context, plan Plan, load inputLoaderFunc) (Input, error) {
	if l.inputSlots != nil {
		if err := l.inputSlots.Acquire(ctx, 1); err != nil {
			return Input{}, err
		}
		defer l.inputSlots.Release(1)
	}
	return load(ctx, plan)
}

// coalesce runs load once for concurrent callers passing the same key. load runs detached from the
// first caller's cancellation, since other callers may be waiting on it, but within the limiter's
// timeout; each caller still stops waiting when its own context ends. A panic in load becomes an
// error for every caller: DoChan re-panics on a goroutine nothing can recover, which would crash
// the server instead of failing the requests that shared the load.
func coalesce[T any](ctx context.Context, l *loadLimiter, key string, load func(context.Context) (T, error)) (T, error) {
	var zero T
	ch := l.inflight.DoChan(key, func() (v any, err error) {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("coalesced load %q panicked: %v\n%s", key, r, debug.Stack())
			}
		}()
		loadCtx := context.WithoutCancel(ctx)
		if l.timeout > 0 {
			var cancel context.CancelFunc
			loadCtx, cancel = context.WithTimeout(loadCtx, l.timeout)
			defer cancel()
		}
		return load(loadCtx)
	})
	select {
	case <-ctx.Done():
		return zero, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return zero, res.Err
		}
		v, ok := res.Val.(T)
		if !ok {
			return zero, fmt.Errorf("coalesced load %q returned %T", key, res.Val)
		}
		return v, nil
	}
}

// scanCacheKey identifies a computed scan by what determines it. Only parsed request values are
// part of it, so unknown query parameters or their order cannot create new entries.
type scanCacheKey struct {
	ConfigDigest string
	// Releases are the tracked releases the request selects, which normalizes the release filter.
	Releases []string
	// AsOf is the replayed report date; nil for a current scan.
	AsOf *civil.Date
	// ReleaseMetadata is the release metadata newPlan reads: predecessors, GA and development
	// start dates, and baseline eligibility. A change to any of it can admit different rows, skip
	// a release, or pick a different baseline, so it must miss scans planned under the old values.
	ReleaseMetadata []releasePlanningMetadata
	// ReportDates are each release's first and latest report dates, bounded by as_of for a replay
	// and by the evaluation date for a current scan. They fix the report date and decide which
	// releases are admitted, so a new day of data or a backfill misses scans planned before it.
	ReportDates ReportDates
	// EvaluatedOn is the UTC date a current scan was evaluated on; nil for a replay. Freshness
	// depends on it, so a scan that starts before midnight and is stored after it cannot serve
	// the next day's requests.
	EvaluatedOn *civil.Date
}

// releasePlanningMetadata holds the fields of a release that affect a plan, leaving out ones
// such as Status that do not, so unrelated release edits keep cache hits.
type releasePlanningMetadata struct {
	Release              string
	PreviousRelease      string
	GADate               *civil.Date
	DevelopmentStartDate *civil.Date
	// Metrics marks a release eligible as a prev-GA baseline.
	Metrics bool
}

// planningMetadata returns the plan-affecting metadata of every release, sorted by release so the
// load order does not change the cache key.
func planningMetadata(releases []v1.Release) []releasePlanningMetadata {
	out := make([]releasePlanningMetadata, 0, len(releases))
	for _, r := range releases {
		out = append(out, releasePlanningMetadata{
			Release:              r.Release,
			PreviousRelease:      r.PreviousRelease,
			GADate:               r.GADate,
			DevelopmentStartDate: r.DevelopmentStartDate,
			Metrics:              r.Capabilities[v1.MetricsCap],
		})
	}
	slices.SortFunc(out, func(a, b releasePlanningMetadata) int { return strings.Compare(a.Release, b.Release) })
	return out
}

// reportDatesCacheKey identifies a report-date lookup.
type reportDatesCacheKey struct {
	ConfigDigest string
	Releases     []string
	AsOf         *civil.Date
}

// newConfigDigest hashes the effective configuration, including the source table the response omits.
func newConfigDigest(cfg Config) (string, error) {
	b, err := json.Marshal(struct {
		Table  string
		Config Config
	}{cfg.Source.Table, cfg})
	if err != nil {
		return "", fmt.Errorf("unable to encode disruption scan config: %w", err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// Scan evaluates the request, or returns the cached scan for it. Invalid requests return a
// *RequestError.
func (s *Scanner) Scan(ctx context.Context, req Request) (Scan, error) {
	now := s.now()
	today := civil.DateOf(now.UTC())
	if req.AsOf != nil && req.AsOf.After(today) {
		return Scan{}, requestErrorf("as_of %s is in the future", req.AsOf)
	}

	releases, err := coalesce(ctx, &s.loads, releasesFlightKey, s.loaders.releases)
	if err != nil {
		return Scan{}, fmt.Errorf("unable to load releases: %w", err)
	}
	tracked, err := trackedReleases(releases, req.Release)
	if err != nil {
		return Scan{}, err
	}

	key := scanCacheKey{
		ConfigDigest:    s.configDigest,
		Releases:        tracked,
		AsOf:            req.AsOf,
		ReleaseMetadata: planningMetadata(releases),
	}
	var dates ReportDates
	if len(tracked) > 0 {
		// A current scan is bounded by today, so a row dated in the future cannot pass for the
		// latest, fresh report.
		bound := &today
		if req.AsOf != nil {
			bound = req.AsOf
		}
		if dates, err = s.reportDates(ctx, tracked, bound); err != nil {
			return Scan{}, err
		}
		key.ReportDates = dates
	}
	opts := currentScanCacheOptions
	var stableFrom *time.Time
	if req.AsOf != nil {
		opts = replayCacheOptions
		// The day after as_of, when the report date's rows are complete.
		end := req.AsOf.AddDays(1).In(time.UTC)
		stableFrom = &end
	} else {
		key.EvaluatedOn = &today
		// A current scan's TTL depends on its result, so it is written once generated.
		opts.SkipCacheWrites = true
	}

	spec := api.NewCacheSpec(key, scanCachePrefix, stableFrom)
	cacheKey, err := spec.GetCacheKey()
	if err != nil {
		return Scan{}, fmt.Errorf("unable to encode disruption scan cache key: %w", err)
	}
	return coalesce(ctx, &s.loads, string(cacheKey), func(ctx context.Context) (Scan, error) {
		generated := false
		scan, errs := api.GetDataFromCacheOrGenerate(ctx, s.cache, opts, spec,
			func(ctx context.Context) (Scan, []error) {
				generated = true
				scan, err := s.evaluate(ctx, req, releases, tracked, dates, now)
				if err != nil {
					return Scan{}, []error{err}
				}
				return scan, nil
			}, Scan{})
		if len(errs) > 0 {
			return Scan{}, errors.Join(errs...)
		}
		if generated && req.AsOf == nil && s.cache != nil {
			api.CacheSet(ctx, s.cache, scan, cacheKey, currentScanTTL(scan))
		}
		scan.Cached = !generated
		return scan, nil
	})
}

// currentScanTTL caches a current scan until the next UTC midnight, or for partialScanCacheTTL when
// its data is partial or stale.
func currentScanTTL(scan Scan) time.Duration {
	ttl := api.CalculateRoundedCacheDuration(currentScanCacheOptions)
	if hasPartialData(scan) && partialScanCacheTTL < ttl {
		return partialScanCacheTTL
	}
	return ttl
}

// hasPartialData reports whether report or raw rows arriving without a date change could affect the scan.
func hasPartialData(scan Scan) bool {
	if scan.Status == StatusMissing || scan.Status == StatusIncomplete || scan.Status == StatusStale {
		return true
	}
	return slices.ContainsFunc(scan.Releases, func(r Release) bool {
		return r.Freshness.State == FreshnessMissing || r.Freshness.State == FreshnessIncomplete || r.Freshness.State == FreshnessStale
	})
}

// evaluate plans and runs a scan with the report dates its cache key used.
func (s *Scanner) evaluate(ctx context.Context, req Request, releases []v1.Release, tracked []string, dates ReportDates, now time.Time) (Scan, error) {
	plan := newPlan(s.cfg, req, releases, tracked, dates)

	var in Input
	if len(plan.Releases) > 0 && !plan.ReportDate.IsZero() {
		var err error
		in, err = s.loads.input(ctx, plan, s.loaders.input)
		if err != nil {
			return Scan{}, fmt.Errorf("unable to load disruption percentiles: %w", err)
		}
	}

	scan := Evaluate(s.cfg, plan, in, now)
	s.annotateRawFreshness(ctx, &scan, now)
	log.WithFields(log.Fields{
		"report_date": plan.ReportDate,
		"replay":      plan.Replay,
		"releases":    len(plan.Releases),
		"skipped":     len(plan.Skipped),
		"rows":        len(in.Rows),
		"qualifying":  len(scan.Series),
		"status":      scan.Status,
	}).Info("disruption scan evaluated")
	return scan, nil
}

// annotateRawFreshness diagnoses stale or incomplete data without changing scan or release status.
// A failed diagnostic leaves the original report-based reasons intact.
func (s *Scanner) annotateRawFreshness(ctx context.Context, scan *Scan, now time.Time) {
	if s.loaders.latestRawRuns == nil {
		return
	}
	var releases []string
	var affected []*Release
	for index := range scan.Releases {
		release := &scan.Releases[index]
		if release.Freshness.State == FreshnessIncomplete || release.Freshness.State == FreshnessStale {
			releases = append(releases, release.Release)
			affected = append(affected, release)
		}
	}
	if len(releases) == 0 {
		return
	}
	before := now.UTC()
	if scan.Replay && scan.ReportDate != nil {
		end := scan.ReportDate.AddDays(1).In(time.UTC)
		if end.Before(before) {
			before = end
		}
	}
	if slots := s.loads.inputSlots; slots != nil {
		if err := slots.Acquire(ctx, 1); err != nil {
			return
		}
		defer slots.Release(1)
	}
	latest, err := s.loaders.latestRawRuns(ctx, releases, before)
	if err != nil {
		log.WithError(err).WithField("releases", releases).Warn("unable to check raw disruption freshness")
		return
	}
	for _, release := range affected {
		newest, ok := latest[release.Release]
		if !ok {
			release.Freshness.Reasons = []string{fmt.Sprintf("no disruption job runs loaded in the last %d days", rawRunLookbackDays)}
		} else if before.Sub(newest).Hours() > float64(s.cfg.Freshness.MaxRawRunAgeHours) {
			release.Freshness.Reasons = []string{"no disruption job runs loaded since " + newest.UTC().Format("2006-01-02 15:04Z")}
		}
	}
}

// reportDates loads report dates on or before asOf through a short-lived cache, since every scan
// needs them for its cache key.
func (s *Scanner) reportDates(ctx context.Context, tracked []string, asOf *civil.Date) (ReportDates, error) {
	spec := api.NewCacheSpec(reportDatesCacheKey{ConfigDigest: s.configDigest, Releases: tracked, AsOf: asOf}, reportDatesCachePrefix, nil)
	cacheKey, err := spec.GetCacheKey()
	if err != nil {
		return ReportDates{}, fmt.Errorf("unable to encode report dates cache key: %w", err)
	}
	dates, err := coalesce(ctx, &s.loads, string(cacheKey), func(ctx context.Context) (ReportDates, error) {
		dates, errs := api.GetDataFromCacheOrGenerate(ctx, s.cache, reportDatesCacheOptions, spec,
			func(ctx context.Context) (ReportDates, []error) {
				dates, err := s.loaders.reportDates(ctx, tracked, asOf)
				if err != nil {
					return ReportDates{}, []error{err}
				}
				return dates, nil
			}, ReportDates{})
		return dates, errors.Join(errs...)
	})
	if err != nil {
		return ReportDates{}, fmt.Errorf("unable to load report dates: %w", err)
	}
	return dates, nil
}
