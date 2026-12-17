package disruptionepisodes

import (
	"context"
	"fmt"

	"cloud.google.com/go/civil"
	log "github.com/sirupsen/logrus"

	"github.com/openshift/sippy/pkg/disruptionscan"
)

// ReportSource prepares a consistent set of scans using the current report date as an upper bound.
type ReportSource interface {
	EpisodeScans(context.Context) (civil.Date, func(context.Context, civil.Date) (disruptionscan.EpisodeReport, error), error)
	EpisodeSettings() disruptionscan.EpisodeConfig
}

// RunResult exposes whether any report dates were committed by this invocation.
type RunResult struct {
	ReportDate *civil.Date  `json:"report_date"`
	Processed  []civil.Date `json:"processed_report_dates"`
}

// Run processes each date since the last committed report through the latest available date.
// A forced run can only write the current, unfiltered report and never skips a checkpoint.
func (store *Store) Run(ctx context.Context, scanner ReportSource, forced bool, asOf *civil.Date, actor string) (RunResult, error) {
	result := RunResult{Processed: []civil.Date{}}
	latest, evaluate, err := scanner.EpisodeScans(ctx)
	if err != nil {
		return result, err
	}
	if forced && asOf != nil && *asOf != latest {
		return result, invalid("only the current report date can update episodes")
	}
	if latest.IsZero() {
		return result, nil
	}
	result.ReportDate = &latest
	last, err := latestReport(store.db.WithContext(ctx))
	if err != nil {
		return result, err
	}
	source := "daily"
	if forced {
		source = "forced"
	}
	first, err := firstReportDate(last, latest, forced)
	if err != nil {
		return result, err
	}
	for date := first; !date.After(latest); date = date.AddDays(1) {
		report, err := evaluate(ctx, date)
		if err != nil {
			return result, err
		}
		if report.Scan.ReportDate == nil || *report.Scan.ReportDate != date {
			return result, fmt.Errorf("episode scanner did not evaluate requested report %s", date)
		}
		applied, err := store.ApplyReport(ctx, report, scanner.EpisodeSettings(), source, actor)
		if err != nil {
			return result, err
		}
		if applied {
			result.Processed = append(result.Processed, date)
			log.WithFields(log.Fields{"report_date": date, "source": source, "actor": actor, "status": report.Scan.Status}).Info("processed disruption episodes")
		}
	}
	return result, nil
}

// firstReportDate bootstraps from latest, or continues immediately after the last commit.
func firstReportDate(last, latest civil.Date, forced bool) (civil.Date, error) {
	if last.IsZero() {
		return latest, nil
	}
	next := last.AddDays(1)
	if forced && next.Before(latest) {
		return civil.Date{}, ErrReportGap
	}
	return next, nil
}
