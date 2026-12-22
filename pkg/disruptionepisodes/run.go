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
	EpisodeScans(context.Context) (disruptionscan.EpisodeScanPlan, error)
	EpisodeSettings() disruptionscan.EpisodeConfig
}

// Run processes outstanding reports in order, then closes episodes for releases that reached GA by today.
func (store *Store) Run(ctx context.Context, scanner ReportSource, actor string) error {
	scans, err := scanner.EpisodeScans(ctx)
	if err != nil {
		return err
	}
	latest := scans.Latest
	if latest.IsZero() {
		return store.closeGraduated(ctx, scans.Graduated, actor)
	}
	last, err := latestReport(store.db.WithContext(ctx))
	if err != nil {
		return err
	}
	for date := firstReportDate(last, latest); !date.After(latest); date = date.AddDays(1) {
		report, err := scans.Evaluate(ctx, date)
		if err != nil {
			return err
		}
		if report.Scan.ReportDate == nil || *report.Scan.ReportDate != date {
			return fmt.Errorf("episode scanner did not evaluate requested report %s", date)
		}
		applied, err := store.ApplyReport(ctx, report, scanner.EpisodeSettings(), actor)
		if err != nil {
			return err
		}
		if applied {
			log.WithFields(log.Fields{"report_date": date, "actor": actor, "status": report.Scan.Status}).Info("processed disruption episodes")
		}
	}
	return store.closeGraduated(ctx, scans.Graduated, actor)
}

// firstReportDate bootstraps from latest, or continues immediately after the last commit.
func firstReportDate(last, latest civil.Date) civil.Date {
	if last.IsZero() {
		return latest
	}
	return last.AddDays(1)
}
