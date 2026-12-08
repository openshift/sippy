package disruptionscan

import (
	"context"
	"fmt"
	"time"

	"cloud.google.com/go/civil"
	log "github.com/sirupsen/logrus"

	v1 "github.com/openshift/sippy/pkg/apis/sippy/v1"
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
	cfg             Config
	loadReleases    releasesLoaderFunc
	loadReportDates reportDatesLoaderFunc
	loadInput       inputLoaderFunc
	now             func() time.Time
}

// Scan evaluates the request. Invalid requests return a *RequestError.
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

	var dates ReportDates
	if len(tracked) > 0 {
		dates, err = s.loadReportDates(ctx, tracked, req.AsOf)
		if err != nil {
			return Scan{}, fmt.Errorf("unable to load report dates: %w", err)
		}
	}
	plan := newPlan(s.cfg, req, releases, tracked, dates)

	var in Input
	if len(plan.Releases) > 0 && !plan.ReportDate.IsZero() {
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
