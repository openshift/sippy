package disruptionscan

import (
	"context"
	"fmt"

	"cloud.google.com/go/civil"
	"k8s.io/apimachinery/pkg/util/sets"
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

// EpisodeScans pins release metadata and the latest report date for one run.
// The returned evaluator reads the same source as GET scans, without their output cache.
func (s *Scanner) EpisodeScans(ctx context.Context) (civil.Date, func(context.Context, civil.Date) (EpisodeReport, error), error) {
	now := s.now().UTC()
	today := civil.DateOf(now)
	releases, err := s.loaders.releases(ctx)
	if err != nil {
		return civil.Date{}, nil, fmt.Errorf("load episode releases: %w", err)
	}
	tracked, err := trackedReleases(releases, "")
	if err != nil || len(tracked) == 0 {
		return civil.Date{}, nil, err
	}
	dates, err := s.loaders.reportDates(ctx, tracked, &today)
	if err != nil {
		return civil.Date{}, nil, fmt.Errorf("load current episode report date: %w", err)
	}
	latest := newPlan(s.cfg, Request{}, releases, tracked, dates).ReportDate
	return latest, func(ctx context.Context, date civil.Date) (EpisodeReport, error) {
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
		quiet, ga := sets.New[EpisodeKey](), sets.New[string]()
		for _, release := range releases {
			if release.GADate != nil && !date.Before(*release.GADate) {
				ga.Insert(release.Release)
			}
		}
		return EpisodeReport{Scan: evaluatePlan(s.cfg, plan, input, now, quiet), Quiet: quiet, GA: ga}, nil
	}, nil
}

// EpisodeSettings returns the validated lifecycle settings used by this scanner.
func (s *Scanner) EpisodeSettings() EpisodeConfig {
	return s.cfg.Episodes
}
