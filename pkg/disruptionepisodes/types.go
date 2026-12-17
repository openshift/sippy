// Package disruptionepisodes reconciles disruption scan reports into durable episodes.
package disruptionepisodes

import (
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"time"

	"cloud.google.com/go/civil"

	"github.com/openshift/sippy/pkg/disruptionscan"
)

// State denotes the lifecycle stage of an episode.
type State string

const (
	Open         State = "open"
	Investigated State = "investigated"
	Filed        State = "filed"
	FixPending   State = "fix_pending"
	Recovered    State = "recovered"
	Dismissed    State = "dismissed"

	// ReleaseGA is a terminal close reason, distinct from recovery based on evidence.
	ReleaseGA = "release_ga"
)

// Valid reports whether state is part of the public episode contract.
func (state State) Valid() bool {
	switch state {
	case Open, Investigated, Filed, FixPending, Recovered, Dismissed:
		return true
	}
	return false
}

// closed identifies states omitted from Prometheus.
func (state State) closed() bool { return state == Recovered || state == Dismissed }

// dateColumn adapts a civil date to database/sql without converting API dates to timestamps.
type dateColumn struct{ civil.Date }

// Value sends a date in the SQL DATE column's wire format.
func (date dateColumn) Value() (driver.Value, error) { return date.String(), nil }

// Scan converts a SQL DATE back to a civil date.
func (date *dateColumn) Scan(value any) error {
	switch value := value.(type) {
	case time.Time:
		date.Date = civil.DateOf(value)
	case string:
		return date.UnmarshalText([]byte(value))
	default:
		return fmt.Errorf("unsupported episode date type %T", value)
	}
	return nil
}

// jsonColumn preserves a typed JSON value across both PostgreSQL and API serialization.
type jsonColumn[T any] struct{ Data T }

// MarshalJSON exposes the value itself, not a storage envelope.
func (column jsonColumn[T]) MarshalJSON() ([]byte, error) { return json.Marshal(column.Data) }

// UnmarshalJSON decodes into the column's typed value.
func (column *jsonColumn[T]) UnmarshalJSON(data []byte) error {
	return json.Unmarshal(data, &column.Data)
}

// Value encodes the value as text for the SQL JSONB parameter.
func (column jsonColumn[T]) Value() (driver.Value, error) {
	data, err := column.MarshalJSON()
	if err != nil {
		return nil, fmt.Errorf("encode JSON column: %w", err)
	}
	return string(data), nil
}

// Scan decodes the bytes returned by PostgreSQL instead of relying on GORM serializers.
func (column *jsonColumn[T]) Scan(value any) error {
	switch value := value.(type) {
	case []byte:
		return column.UnmarshalJSON(value)
	case string:
		return column.UnmarshalJSON([]byte(value))
	default:
		return fmt.Errorf("unsupported episode JSON type %T", value)
	}
}

// Episode is one disruption occurrence for a release and series, including its latest qualifying evidence.
type Episode struct {
	ID                        uint64 `json:"id"`
	disruptionscan.EpisodeKey `gorm:"embedded"`
	State                     State                             `json:"state"`
	CloseReason               string                            `json:"close_reason,omitempty"`
	RecheckAfter              *dateColumn                       `json:"recheck_after,omitempty" gorm:"type:date"`
	RecoveryCount             int                               `json:"recovery_count"`
	Latest                    jsonColumn[disruptionscan.Series] `json:"latest" gorm:"type:jsonb"`
	LatestSeverity            float64                           `json:"latest_severity"`
	Anchor                    jsonColumn[evidenceAnchor]        `json:"-" gorm:"type:jsonb"`
	Verdict                   string                            `json:"verdict,omitempty"`
	JiraLink                  string                            `json:"jira_link,omitempty"`
	OpenedAt                  time.Time                         `json:"opened_at"`
	ClosedAt                  *time.Time                        `json:"closed_at,omitempty"`
	UpdatedAt                 time.Time                         `json:"updated_at"`
	UpdatedBy                 string                            `json:"updated_by"`
}

// evidenceAnchor keeps the last acknowledged evidence so gradual growth is detectable.
type evidenceAnchor struct {
	Severity float64                    `json:"severity"`
	Matches  []disruptionscan.RuleMatch `json:"matches"`
}

// TableName shares the versioned migration's table name across all episode queries.
func (Episode) TableName() string { return "disruption_episodes" }

// Snapshot records what happened to an active or newly reopened episode on one report date.
type Snapshot struct {
	EpisodeID     uint64                             `json:"-" gorm:"primaryKey"`
	ReportDate    dateColumn                         `json:"report_date" gorm:"primaryKey;type:date"`
	State         State                              `json:"state"`
	Observation   observation                        `json:"observation"`
	RecoveryCount int                                `json:"recovery_count"`
	Evidence      *jsonColumn[disruptionscan.Series] `json:"evidence,omitempty" gorm:"type:jsonb"`
}

// TableName shares the versioned migration's table name for snapshots.
func (Snapshot) TableName() string { return "disruption_episode_snapshots" }

// Investigation is an immutable caller submission, attributed to the effective user.
type Investigation struct {
	ID        uint64                      `json:"id"`
	EpisodeID uint64                      `json:"episode_id"`
	CreatedAt time.Time                   `json:"created_at"`
	Actor     string                      `json:"actor"`
	RequestID string                      `json:"request_id,omitempty"`
	Verdict   string                      `json:"verdict"`
	Summary   string                      `json:"summary"`
	JiraLink  string                      `json:"jira_link,omitempty"`
	Payload   jsonColumn[json.RawMessage] `json:"payload" gorm:"type:jsonb"`
}

// TableName shares the versioned migration's table name for investigations.
func (Investigation) TableName() string { return "disruption_investigations" }

// scanRun is the checkpoint for a report; its insertion commits with all episode changes.
type scanRun struct {
	ReportDate  dateColumn `gorm:"primaryKey;type:date"`
	GeneratedAt time.Time
	ProcessedAt time.Time
	Status      disruptionscan.Status
	Releases    jsonColumn[[]disruptionscan.Release] `gorm:"type:jsonb"`
	Source      string
	Actor       string
}

// TableName shares the versioned migration's table name for scan runs.
func (scanRun) TableName() string { return "disruption_scan_runs" }
