package disruptionepisodes

import (
	"context"
	"fmt"
	"time"

	"cloud.google.com/go/civil"
	log "github.com/sirupsen/logrus"
	"gorm.io/gorm"

	"github.com/openshift/sippy/pkg/disruptionscan"
)

// maxReprocessReportDays bounds the number of reports buffered before reconciliation locks the store.
const maxReprocessReportDays int = 31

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

// Reprocess replaces checkpoints from an inclusive date if no snapshots or later episode writes would be affected.
// Reports are evaluated before locking, then the reset and writes share a transaction.
func (store *Store) Reprocess(ctx context.Context, scanner ReportSource, from civil.Date, actor string) error {
	if from.Year < 1 || !from.IsValid() {
		return fmt.Errorf("reprocessing requires a valid start date with a positive year, got %s", from)
	}
	if actor == "" {
		return fmt.Errorf("reprocessing from %s requires an operator identity", from)
	}
	scans, err := scanner.EpisodeScans(ctx)
	if err != nil {
		return err
	}
	if err := validateReprocessDates(from, scans.Latest); err != nil {
		return err
	}
	database := store.db.WithContext(ctx)
	if err := checkReprocessRange(database, from, scans.Latest); err != nil {
		return fmt.Errorf("reprocess disruption episodes from %s: %w", from, err)
	}
	type datedReport struct {
		date   civil.Date
		report disruptionscan.EpisodeReport
	}
	var reports []datedReport
	if err := processReports(ctx, scans, from, func(date civil.Date, report disruptionscan.EpisodeReport) error {
		reports = append(reports, datedReport{date: date, report: report})
		return nil
	}); err != nil {
		return fmt.Errorf("reprocess disruption episodes from %s: %w", from, err)
	}
	cfg := scanner.EpisodeSettings()
	err = database.Transaction(func(tx *gorm.DB) error {
		if err := lockReconciliation(tx); err != nil {
			return err
		}
		if err := checkReprocessRange(tx, from, scans.Latest); err != nil {
			return err
		}
		if err := tx.Where("report_date >= ?", from).Delete(&scanRun{}).Error; err != nil {
			return fmt.Errorf("delete disruption scan checkpoints: %w", err)
		}
		for _, planned := range reports {
			if err := writeReport(tx, planned.report, cfg, planned.date, "reprocess", actor); err != nil {
				return fmt.Errorf("apply disruption report %s: %w", planned.date, err)
			}
		}
		return closeGraduatedInTx(tx, scans.Graduated, actor)
	})
	if err != nil {
		return fmt.Errorf("reprocess disruption episodes from %s: %w", from, err)
	}
	log.WithFields(log.Fields{"reprocess_from": from, "through_report_date": scans.Latest, "actor": actor}).Info("reprocessed disruption episodes")
	return nil
}

// validateReprocessDates rejects unavailable or oversized replay windows before buffering reports.
func validateReprocessDates(from, latest civil.Date) error {
	if latest.IsZero() || from.After(latest) {
		return fmt.Errorf("cannot reprocess from %s: no available report on or after that date", from)
	}
	earliest := latest.AddDays(1 - maxReprocessReportDays)
	if from.Before(earliest) {
		return fmt.Errorf("cannot reprocess from %s through %s: replay is limited to %d report days; start on or after %s", from, latest, maxReprocessReportDays, earliest)
	}
	return nil
}

// checkReprocessRange protects snapshots and episode changes, including manual writes and GA closures.
// Call it again under the reconciliation lock before changing checkpoints.
func checkReprocessRange(database *gorm.DB, from, latest civil.Date) error {
	var snapshot Snapshot
	if err := database.Select("report_date").Where("report_date >= ?", from).Order("report_date").Limit(1).Find(&snapshot).Error; err != nil {
		return fmt.Errorf("check disruption snapshots: %w", err)
	}
	if !snapshot.ReportDate.IsZero() {
		return fmt.Errorf("report %s wrote episode snapshots or changes; reprocessing would require undoing them", snapshot.ReportDate)
	}
	last, err := latestReport(database)
	if err != nil {
		return err
	}
	if last.After(latest) {
		return fmt.Errorf("latest checkpoint %s is newer than the available report %s; retry with up-to-date reports", last, latest)
	}
	if !last.IsZero() && from.After(last.AddDays(1)) {
		return fmt.Errorf("start date %s would leave a gap after checkpoint %s", from, last)
	}
	var episode Episode
	result := database.Select("id").Where("updated_at >= ?", from.In(time.UTC)).Limit(1).Find(&episode)
	if result.Error != nil {
		return fmt.Errorf("check disruption episode updates: %w", result.Error)
	}
	if result.RowsAffected > 0 {
		return fmt.Errorf("episode %d was updated on or after replay start %s (UTC); reprocessing could overwrite newer episode state", episode.ID, from)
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
