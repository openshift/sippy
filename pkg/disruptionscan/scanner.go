package disruptionscan

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"cloud.google.com/go/civil"
	log "github.com/sirupsen/logrus"

	"github.com/openshift/sippy/pkg/api"
	"github.com/openshift/sippy/pkg/apis/cache"
	v1 "github.com/openshift/sippy/pkg/apis/sippy/v1"
)

// Cache key prefixes keep scan and report-date entries apart from other Sippy cache entries.
const (
	scanCachePrefix        = "DisruptionScan~"
	reportDatesCachePrefix = "DisruptionScanReportDates~"
)

var (
	// currentScanCacheOptions expires a current scan at the next UTC midnight. Freshness compares the
	// report date with today's date, so an entry must not outlive the day it was computed on. New
	// data within the day changes the key instead, through the latest report dates.
	currentScanCacheOptions = cache.RequestOptions{CRTimeRoundingFactor: 24 * time.Hour}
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

// Scanner runs read-only disruption scans. Its data access sits behind function fields so the
// orchestration is testable without BigQuery.
type Scanner struct {
	cfg Config
	// cache holds computed scans and report-date lookups; nil disables caching.
	cache cache.Cache
	// configDigest identifies cfg in cache keys, so a rule change misses scans cached under old rules.
	configDigest    string
	loadReleases    releasesLoaderFunc
	loadReportDates reportDatesLoaderFunc
	loadInput       inputLoaderFunc
	now             func() time.Time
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
	// LatestReportDates are each release's latest report date for a current scan. They fix the
	// resolved report date, and change when a new day of data lands.
	LatestReportDates map[string]civil.Date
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
	if req.AsOf != nil && req.AsOf.After(civil.DateOf(now.UTC())) {
		return Scan{}, requestErrorf("as_of %s is in the future", req.AsOf)
	}

	releases, err := s.loadReleases(ctx)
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
	opts := currentScanCacheOptions
	var stableFrom *time.Time
	var dates ReportDates
	if req.AsOf != nil {
		opts = replayCacheOptions
		// The day after as_of, when the report date's rows are complete.
		end := req.AsOf.AddDays(1).In(time.UTC)
		stableFrom = &end
	} else if len(tracked) > 0 {
		if dates, err = s.reportDates(ctx, tracked, nil); err != nil {
			return Scan{}, err
		}
		key.LatestReportDates = dates.Latest
	}
	if req.AsOf == nil {
		today := civil.DateOf(now.UTC())
		key.EvaluatedOn = &today
	}

	generated := false
	scan, errs := api.GetDataFromCacheOrGenerate(ctx, s.cache, opts, api.NewCacheSpec(key, scanCachePrefix, stableFrom),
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
	scan.Cached = !generated
	return scan, nil
}

// evaluate plans and runs a scan. A current scan passes the report dates its cache key used; a
// replay loads them bounded by as_of.
func (s *Scanner) evaluate(ctx context.Context, req Request, releases []v1.Release, tracked []string, dates ReportDates, now time.Time) (Scan, error) {
	if req.AsOf != nil && len(tracked) > 0 {
		var err error
		if dates, err = s.reportDates(ctx, tracked, req.AsOf); err != nil {
			return Scan{}, err
		}
	}
	plan := newPlan(s.cfg, req, releases, tracked, dates)

	var in Input
	if len(plan.Releases) > 0 && !plan.ReportDate.IsZero() {
		var err error
		in, err = s.loadInput(ctx, plan)
		if err != nil {
			return Scan{}, fmt.Errorf("unable to load disruption percentiles: %w", err)
		}
	}

	scan := Evaluate(s.cfg, plan, in, now)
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

// reportDates loads report dates through a short-lived cache, since a current scan needs them for
// its cache key on every request.
func (s *Scanner) reportDates(ctx context.Context, tracked []string, asOf *civil.Date) (ReportDates, error) {
	key := reportDatesCacheKey{ConfigDigest: s.configDigest, Releases: tracked, AsOf: asOf}
	dates, errs := api.GetDataFromCacheOrGenerate(ctx, s.cache, reportDatesCacheOptions, api.NewCacheSpec(key, reportDatesCachePrefix, nil),
		func(ctx context.Context) (ReportDates, []error) {
			dates, err := s.loadReportDates(ctx, tracked, asOf)
			if err != nil {
				return ReportDates{}, []error{err}
			}
			return dates, nil
		}, ReportDates{})
	if len(errs) > 0 {
		return ReportDates{}, fmt.Errorf("unable to load report dates: %w", errors.Join(errs...))
	}
	return dates, nil
}
