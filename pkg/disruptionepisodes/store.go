package disruptionepisodes

import (
	"context"
	"fmt"
	"time"

	"cloud.google.com/go/civil"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/openshift/sippy/pkg/disruptionscan"
)

// reportLock serializes reconciliation across Sippy instances and with manual writes ("SIPPYDEP").
const reportLock int64 = 0x5349505059444550

// episodeSeriesColumns identifies a series across active and historical episodes.
const episodeSeriesColumns = "release, backend_name, platform, architecture, topology, network, ip_mode, upgrade_type, master_nodes_updated, feature_set"

// Store persists episodes in the shared PostgreSQL database.
type Store struct{ db *gorm.DB }

// NewStore uses Sippy's database without logging SQL parameters containing investigation payloads.
func NewStore(db *gorm.DB) *Store {
	return &Store{db: db.Session(&gorm.Session{Logger: db.Logger.LogMode(logger.Silent)})}
}

// latestReport reads the committed checkpoint, or a zero date before bootstrap.
func latestReport(tx *gorm.DB) (civil.Date, error) {
	var checkpoint scanRun
	result := tx.Select("report_date").Order("report_date DESC").Limit(1).Find(&checkpoint)
	if result.Error != nil {
		return civil.Date{}, fmt.Errorf("read disruption scan checkpoint: %w", result.Error)
	}
	return checkpoint.ReportDate, nil
}

// lockReconciliation waits for manual writes before reading candidate episodes and excludes other reconciliation runs.
func lockReconciliation(tx *gorm.DB) error {
	if err := tx.Exec("SELECT pg_advisory_xact_lock(?)", reportLock).Error; err != nil {
		return fmt.Errorf("lock disruption episode reconciliation: %w", err)
	}
	return nil
}

// ApplyReport writes a report, its snapshots, and its episode changes atomically.
// Already processed or older dates are no-ops, even when the report content changed.
func (store *Store) ApplyReport(ctx context.Context, report disruptionscan.EpisodeReport, cfg disruptionscan.EpisodeConfig, actor string) (bool, error) {
	if report.Scan.ReportDate == nil || !report.Scan.ReportDate.IsValid() {
		return false, fmt.Errorf("episode report requires a valid report date")
	}
	date := *report.Scan.ReportDate
	applied := false
	err := store.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockReconciliation(tx); err != nil {
			return err
		}
		last, err := latestReport(tx)
		if err != nil {
			return err
		}
		if !last.IsZero() {
			if !date.After(last) {
				return nil
			}
			if date != last.AddDays(1) {
				return fmt.Errorf("disruption episode checkpoint %s must follow %s without a gap", date, last)
			}
		}
		if err := writeReport(tx, report, cfg, date, "daily", actor); err != nil {
			return err
		}
		applied = true
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("persist disruption report %s: %w", date, err)
	}
	return applied, nil
}

// writeReport stores a checkpoint and its episode effects inside a locked reconciliation transaction.
func writeReport(tx *gorm.DB, report disruptionscan.EpisodeReport, cfg disruptionscan.EpisodeConfig, date civil.Date, source, actor string) error {
	now := time.Now().UTC()
	checkpoint := scanRun{
		ReportDate: date, GeneratedAt: report.Scan.GeneratedAt,
		ProcessedAt: now, Status: report.Scan.Status, Releases: jsonColumn[[]disruptionscan.Release]{report.Scan.Releases},
		Source: source, Actor: actor,
	}
	if err := tx.Create(&checkpoint).Error; err != nil {
		return fmt.Errorf("insert disruption scan checkpoint: %w", err)
	}
	return reconcile(tx, report, cfg, date, now, actor)
}

// closeGraduated closes active episodes without writing a report checkpoint or synthetic snapshots.
func (store *Store) closeGraduated(ctx context.Context, releases sets.Set[string], actor string) error {
	if len(releases) == 0 {
		return nil
	}
	err := store.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockReconciliation(tx); err != nil {
			return err
		}
		return closeGraduatedInTx(tx, releases, actor)
	})
	return err
}

// closeGraduatedInTx applies today's GA closures inside the active reconciliation transaction.
func closeGraduatedInTx(tx *gorm.DB, releases sets.Set[string], actor string) error {
	if len(releases) == 0 {
		return nil
	}
	now := time.Now().UTC()
	err := tx.Model(&Episode{}).Where("release IN ? AND closed_at IS NULL", sets.List(releases)).
		Updates(map[string]any{
			"state": Recovered, "close_reason": ReleaseGA, "recheck_after": nil,
			"closed_at": now, "updated_at": now, "updated_by": actor,
		}).Error
	if err != nil {
		return fmt.Errorf("close disruption episodes at GA: %w", err)
	}
	return nil
}

// reconcile observes existing episodes, then opens any remaining fresh, qualifying series.
func reconcile(tx *gorm.DB, report disruptionscan.EpisodeReport, cfg disruptionscan.EpisodeConfig, date civil.Date, now time.Time, actor string) error {
	fresh := sets.New[string]()
	for _, release := range report.Scan.Releases {
		if release.Freshness.State == disruptionscan.FreshnessFresh {
			fresh.Insert(release.Release)
		}
	}
	qualified := make(map[disruptionscan.EpisodeKey]*disruptionscan.Series)
	for index := range report.Scan.Series {
		series := &report.Scan.Series[index]
		if fresh.Has(series.Release) && !report.GA.Has(series.Release) {
			qualified[disruptionscan.EpisodeKey{Release: series.Release, SeriesKey: series.SeriesKey}] = series
		}
	}
	var episodes []Episode
	preferred := tx.Model(&Episode{}).Select("DISTINCT ON (" + episodeSeriesColumns + ") id").
		Order(episodeSeriesColumns + ", (closed_at IS NULL) DESC, id DESC")
	if err := tx.Where("id IN (?)", preferred).Clauses(clause.Locking{Strength: "UPDATE"}).Order("id").Find(&episodes).Error; err != nil {
		return fmt.Errorf("load disruption episodes for reconciliation: %w", err)
	}
	snapshots := make([]Snapshot, 0, len(episodes)+len(qualified))
	for _, episode := range episodes {
		evidence := qualified[episode.EpisodeKey]
		if evidence != nil {
			_, elapsed := episode.recoveryWindow(date, cfg.ReopenWindowDays)
			if episode.dismissalSpent(cfg) || elapsed {
				continue
			}
		}
		delete(qualified, episode.EpisodeKey)
		if episode.CloseReason == ReleaseGA {
			continue
		}
		kind := unavailable
		switch {
		case report.GA.Has(episode.Release):
			kind = graduated
		case evidence != nil:
			kind = qualifying
		case fresh.Has(episode.Release) && report.Quiet.Has(episode.EpisodeKey):
			kind = quiet
		}
		if episode.advance(date, kind, evidence, cfg) {
			episode.UpdatedAt, episode.UpdatedBy = now, actor
			if err := tx.Save(&episode).Error; err != nil {
				return fmt.Errorf("update episode %d from report: %w", episode.ID, err)
			}
		} else if episode.State.closed() {
			continue
		}
		snapshots = append(snapshots, newSnapshot(episode, date, kind, evidence))
	}
	for _, series := range report.Scan.Series {
		key := disruptionscan.EpisodeKey{Release: series.Release, SeriesKey: series.SeriesKey}
		if evidence, exists := qualified[key]; exists {
			delete(qualified, key)
			episode := Episode{EpisodeKey: key, OpenedAt: date.In(time.UTC), UpdatedAt: now, UpdatedBy: actor}
			episode.advance(date, qualifying, evidence, cfg)
			if err := tx.Create(&episode).Error; err != nil {
				return fmt.Errorf("open disruption episode: %w", err)
			}
			snapshots = append(snapshots, newSnapshot(episode, date, qualifying, evidence))
		}
	}
	if len(snapshots) > 0 {
		if err := tx.CreateInBatches(snapshots, 500).Error; err != nil {
			return fmt.Errorf("insert episode snapshots: %w", err)
		}
	}
	return nil
}

// newSnapshot captures the observation and the post-reconciliation state.
func newSnapshot(episode Episode, date civil.Date, kind observation, evidence *disruptionscan.Series) Snapshot {
	snapshot := Snapshot{EpisodeID: episode.ID, ReportDate: date, State: episode.State,
		Observation: kind, RecoveryCount: episode.RecoveryCount}
	if evidence != nil {
		snapshot.Evidence = &jsonColumn[disruptionscan.Series]{*evidence}
	}
	return snapshot
}
