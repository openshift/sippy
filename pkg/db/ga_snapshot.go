package db

import (
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"
)

// ErrGARawWindowIncomplete indicates that the retained raw partition tree
// does not cover a GA window completely.
var ErrGARawWindowIncomplete = errors.New("incomplete GA raw window")

// GASnapshotWindowDays is the longest GA lookback window in days. Raw runs in
// [ga_date - GASnapshotWindowDays, ga_date + 1) affect a release's snapshot.
const GASnapshotWindowDays = 90

// MarkGASnapshotDirtyForRun marks a built GA snapshot stale when a changed run
// timestamp falls inside its window. Batch writers with the rows already staged in
// a temp table should drive the update from that table instead of calling this.
func MarkGASnapshotDirtyForRun(tx *gorm.DB, release string, runTimestamp time.Time) error {
	if err := tx.Exec(`UPDATE release_definitions SET ga_snapshot_dirty = true
		WHERE release = ?
		  AND ga_date IS NOT NULL AND ga_data_loaded_date IS NOT NULL
		  AND ga_snapshot_raw_rows IS NOT NULL
		  AND ga_snapshot_dirty = false
		  AND ?::timestamptz < ((ga_date + 1)::timestamp AT TIME ZONE 'UTC')
		  AND ?::timestamptz >= ((ga_date - make_interval(days => ?::int))::timestamp AT TIME ZONE 'UTC')`,
		release, runTimestamp.UTC(), runTimestamp.UTC(), GASnapshotWindowDays).Error; err != nil {
		return fmt.Errorf("marking GA snapshot dirty for %s: %w", release, err)
	}
	return nil
}

// CheckGARawWindow verifies that attached run and test partitions cover the
// entire UTC interval. It does not establish whether ingestion was complete.
func CheckGARawWindow(tx *gorm.DB, release string, start, end time.Time) error {
	for _, table := range []string{"prow_job_runs", "prow_job_run_tests"} {
		if err := ensureGATableWindow(tx, table, release, start, end); err != nil {
			return err
		}
	}
	return nil
}

type partitionRange struct {
	Start time.Time
	End   time.Time
}

// ensureGATableWindow checks catalog bounds, including empty but attached partitions.
// Missing or detached partitions must never be mistaken for an empty snapshot.
func ensureGATableWindow(tx *gorm.DB, table, release string, start, end time.Time) error {
	var ranges []partitionRange
	err := tx.Raw(`
        SELECT bounds[1]::timestamptz AS start, bounds[2]::timestamptz AS "end"
        FROM pg_class root
        JOIN pg_inherits ri ON ri.inhparent = root.oid
        JOIN pg_class release_partition ON release_partition.oid = ri.inhrelid
        JOIN pg_inherits di ON di.inhparent = release_partition.oid
        JOIN pg_class daily ON daily.oid = di.inhrelid
        CROSS JOIN LATERAL regexp_match(pg_get_expr(daily.relpartbound, daily.oid),
             $re$FROM \('([^']+)'\) TO \('([^']+)'\)$re$) AS matches(bounds)
        WHERE root.oid = ?::regclass
          AND NOT ri.inhdetachpending AND NOT di.inhdetachpending
          AND pg_get_expr(release_partition.relpartbound, release_partition.oid) = format('FOR VALUES IN (%L)', ?::text)
        ORDER BY 1`, table, release).Scan(&ranges).Error
	if err != nil {
		return fmt.Errorf("checking %s partitions: %w", table, err)
	}
	covered, complete := gaWindowCoverageEnd(ranges, start, end)
	if complete {
		return nil
	}
	return fmt.Errorf("%w: %s partitions for %s at %s", ErrGARawWindowIncomplete, table, release, covered.UTC().Format(time.RFC3339))
}

// gaWindowCoverageEnd returns the last covered point and whether the sorted
// partition ranges fully cover the requested window.
func gaWindowCoverageEnd(ranges []partitionRange, start, end time.Time) (time.Time, bool) {
	covered := start
	for _, r := range ranges {
		if !r.End.After(covered) {
			continue
		}
		if r.Start.After(covered) {
			break
		}
		covered = r.End
		if !covered.Before(end) {
			return covered, true
		}
	}
	return covered, false
}
