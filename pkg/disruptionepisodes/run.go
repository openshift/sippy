package disruptionepisodes

import (
	"context"
	"fmt"

	"cloud.google.com/go/civil"
	log "github.com/sirupsen/logrus"
	"gorm.io/gorm"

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
	cfg := scanner.EpisodeSettings()
	err = processReports(ctx, scans, firstReportDate(last, latest), func(date civil.Date, report disruptionscan.EpisodeReport) error {
		applied, err := store.ApplyReport(ctx, report, cfg, actor)
		if applied {
			log.WithFields(log.Fields{"report_date": date, "actor": actor, "status": report.Scan.Status}).Info("processed disruption episodes")
		}
		return err
	})
	if err != nil {
		return err
	}
	return store.closeGraduated(ctx, scans.Graduated, actor)
}

// Reprocess replaces checkpoints from an inclusive date if no report in the range left effects.
// The reset and catch-up share a transaction so failure cannot leave dates deleted or partially replayed.
func (store *Store) Reprocess(ctx context.Context, scanner ReportSource, from civil.Date, actor string) error {
	if !from.IsValid() || actor == "" {
		return fmt.Errorf("reprocessing requires a valid start date and an operator identity")
	}
	scans, err := scanner.EpisodeScans(ctx)
	if err != nil {
		return err
	}
	if scans.Latest.IsZero() || from.After(scans.Latest) {
		return fmt.Errorf("cannot reprocess from %s: no available report on or after that date", from)
	}
	cfg := scanner.EpisodeSettings()
	err = store.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockReconciliation(tx); err != nil {
			return err
		}
		if err := resetCheckpoints(tx, from, scans.Latest); err != nil {
			return err
		}
		if err := processReports(ctx, scans, from, func(date civil.Date, report disruptionscan.EpisodeReport) error {
			return writeReport(tx, report, cfg, date, "reprocess", actor)
		}); err != nil {
			return err
		}
		return closeGraduated(tx, scans.Graduated, actor)
	})
	if err != nil {
		return fmt.Errorf("reprocess disruption episodes from %s: %w", from, err)
	}
	log.WithFields(log.Fields{"reprocess_from": from, "through_report_date": scans.Latest, "actor": actor}).Info("reprocessed disruption episodes")
	return nil
}

// resetCheckpoints refuses to delete snapshots or undo associated episode updates. Every report
// that changes an episode also writes a snapshot in the same transaction.
func resetCheckpoints(tx *gorm.DB, from, latest civil.Date) error {
	var snapshot Snapshot
	if err := tx.Select("report_date").Where("report_date >= ?", from).Order("report_date").Limit(1).Find(&snapshot).Error; err != nil {
		return fmt.Errorf("check disruption snapshots: %w", err)
	}
	if !snapshot.ReportDate.IsZero() {
		return fmt.Errorf("report %s wrote episode snapshots or changes; reprocessing would require undoing them", snapshot.ReportDate)
	}
	last, err := latestReport(tx)
	if err != nil {
		return err
	}
	if last.After(latest) {
		return fmt.Errorf("latest checkpoint %s is newer than the available report %s; retry with up-to-date reports", last, latest)
	}
	if !last.IsZero() && from.After(last.AddDays(1)) {
		return fmt.Errorf("start date %s would leave a gap after checkpoint %s", from, last)
	}
	if err := tx.Where("report_date >= ?", from).Delete(&scanRun{}).Error; err != nil {
		return fmt.Errorf("delete disruption scan checkpoints: %w", err)
	}
	return nil
}

// processReports evaluates every date in order and validates the actual date before writing it.
func processReports(ctx context.Context, scans disruptionscan.EpisodeScanPlan, first civil.Date, apply func(civil.Date, disruptionscan.EpisodeReport) error) error {
	for date := first; !date.After(scans.Latest); date = date.AddDays(1) {
		report, err := scans.Evaluate(ctx, date)
		if err != nil {
			return fmt.Errorf("evaluate disruption report %s: %w", date, err)
		}
		if report.Scan.ReportDate == nil || *report.Scan.ReportDate != date {
			return fmt.Errorf("episode scanner did not evaluate requested report %s", date)
		}
		if err := apply(date, report); err != nil {
			return fmt.Errorf("apply disruption report %s: %w", date, err)
		}
	}
	return nil
}

// firstReportDate bootstraps from latest, or continues immediately after the last commit.
func firstReportDate(last, latest civil.Date) civil.Date {
	if last.IsZero() {
		return latest
	}
	return last.AddDays(1)
}
