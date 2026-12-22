package disruptionscan

import (
	"context"
	"fmt"

	"cloud.google.com/go/civil"
	"k8s.io/apimachinery/pkg/util/sets"

	v1 "github.com/openshift/sippy/pkg/apis/sippy/v1"
)

// EpisodeKey is the full series identity, including the release being compared.
type EpisodeKey struct {
	Release string `json:"release"`
	SeriesKey
}

// EpisodeReport carries the scan plus write-only lifecycle evidence. A series
// absent from both Quiet and Scan.Series cannot count toward recovery.
type EpisodeReport struct {
	Scan  Scan
	Quiet sets.Set[EpisodeKey]
	GA    sets.Set[string]
}

// EpisodeScanPlan pins the latest available report and today's GA releases for a reconciliation run.
type EpisodeScanPlan struct {
	Latest    civil.Date
	Graduated sets.Set[string]
	Evaluate  func(context.Context, civil.Date) (EpisodeReport, error)
}

// EpisodeScans loads GA metadata even without tracked releases or reports.
// The plan's evaluator reads the same source as GET scans, without their output cache.
func (s *Scanner) EpisodeScans(ctx context.Context) (EpisodeScanPlan, error) {
	now := s.now().UTC()
	today := civil.DateOf(now)
	releases, err := s.loaders.releases(ctx)
	if err != nil {
		return EpisodeScanPlan{}, fmt.Errorf("load episode releases: %w", err)
	}
	scans := EpisodeScanPlan{Graduated: graduatedReleases(releases, today)}
	tracked, err := trackedReleases(releases, "")
	if err != nil || len(tracked) == 0 {
		return scans, err
	}
	dates, err := s.loaders.reportDates(ctx, tracked, &today)
	if err != nil {
		return EpisodeScanPlan{}, fmt.Errorf("load current episode report date: %w", err)
	}
	latest := newPlan(s.cfg, Request{}, releases, tracked, dates).ReportDate
	scans.Latest = latest
	scans.Evaluate = func(ctx context.Context, date civil.Date) (EpisodeReport, error) {
		req, dateMetadata := Request{}, dates
		if date != latest {
			req.AsOf = &date
			var err error
			dateMetadata, err = s.loaders.reportDates(ctx, tracked, &date)
			if err != nil {
				return EpisodeReport{}, fmt.Errorf("load report dates as of %s: %w", date, err)
			}
		}
		plan := newPlan(s.cfg, req, releases, tracked, dateMetadata)
		var input Input
		if len(plan.Releases) > 0 {
			var err error
			input, err = s.loads.input(ctx, plan, s.loaders.input)
			if err != nil {
				return EpisodeReport{}, fmt.Errorf("load episode input for %s: %w", date, err)
			}
		}
		quiet := sets.New[EpisodeKey]()
		scan := evaluatePlan(s.cfg, plan, input, now, quiet)
		s.annotateRawFreshness(ctx, &scan, now)
		return EpisodeReport{Scan: scan, Quiet: quiet, GA: graduatedReleases(releases, date)}, nil
	}
	return scans, nil
}

// graduatedReleases uses release dates rather than tracking capability to identify GA by the given UTC date.
func graduatedReleases(releases []v1.Release, date civil.Date) sets.Set[string] {
	graduated := sets.New[string]()
	for _, release := range releases {
		if release.GADate != nil && !date.Before(*release.GADate) {
			graduated.Insert(release.Release)
		}
	}
	return graduated
}

// EpisodeSettings returns the validated lifecycle settings used by this scanner.
func (s *Scanner) EpisodeSettings() EpisodeConfig {
	return s.cfg.Episodes
}
