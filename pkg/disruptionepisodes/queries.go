package disruptionepisodes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"cloud.google.com/go/civil"
	"github.com/jackc/pgconn"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/openshift/sippy/pkg/db/models"
)

// InvalidInput describes a rejected episode mutation without leaking storage errors.
type InvalidInput string

// Error returns the safe validation message.
func (err InvalidInput) Error() string { return string(err) }

// invalid constructs a client-visible validation error.
func invalid(message string) error { return InvalidInput(message) }

// Filters narrow an episode list; needs-investigation selects only open episodes.
type Filters struct {
	Release, Verdict, Backend string
	State                     State
	NeedsInvestigation        bool
	Limit, Offset             int
}

// List returns episodes in descending order of their latest qualifying severity.
func (store *Store) List(ctx context.Context, filters Filters) ([]Episode, error) {
	query := store.db.WithContext(ctx).Order("latest_severity DESC, id ASC").Offset(filters.Offset).Limit(filters.Limit)
	if filters.Release != "" {
		query = query.Where("release = ?", filters.Release)
	}
	if filters.Verdict != "" {
		query = query.Where("verdict = ?", filters.Verdict)
	}
	if filters.Backend != "" {
		query = query.Where("backend_name = ?", filters.Backend)
	}
	if filters.State != "" {
		query = query.Where("state = ?", filters.State)
	}
	if filters.NeedsInvestigation {
		query = query.Where("state = ?", Open)
	}
	var episodes []Episode
	if err := query.Find(&episodes).Error; err != nil {
		return nil, fmt.Errorf("list disruption episodes: %w", err)
	}
	return episodes, nil
}

// Active returns only non-closed episodes for the Prometheus refresh; it does not call BigQuery.
func (store *Store) Active(ctx context.Context) ([]Episode, error) {
	var episodes []Episode
	if err := store.db.WithContext(ctx).Where("state NOT IN ?", []State{Recovered, Dismissed}).Find(&episodes).Error; err != nil {
		return nil, fmt.Errorf("read non-closed disruption episodes: %w", err)
	}
	return episodes, nil
}

// Detail combines one episode with its dated snapshots and immutable investigations.
type Detail struct {
	Episode
	Snapshots      []Snapshot      `json:"snapshots"`
	Investigations []Investigation `json:"investigations"`
}

// Get reads the episode and its history using one consistent database snapshot.
func (store *Store) Get(ctx context.Context, id uint64) (Detail, error) {
	var detail Detail
	err := store.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.Locking{Strength: "SHARE"}).First(&detail.Episode, id).Error; err != nil {
			return err
		}
		if err := tx.Where("episode_id = ?", id).Order("report_date DESC").Find(&detail.Snapshots).Error; err != nil {
			return err
		}
		return tx.Where("episode_id = ?", id).Order("id DESC").Find(&detail.Investigations).Error
	})
	if err != nil {
		return Detail{}, fmt.Errorf("get disruption episode %d: %w", id, err)
	}
	return detail, nil
}

// InvestigationInput keeps opaque caller evidence separate from indexed metadata.
type InvestigationInput struct {
	Verdict   string          `json:"verdict"`
	Summary   string          `json:"summary"`
	JiraLink  string          `json:"jira_link,omitempty"`
	RequestID string          `json:"request_id,omitempty"`
	Payload   json.RawMessage `json:"payload"`
}

// jiraKey matches issue keys when a caller supplies a key instead of a web link.
var jiraKey = regexp.MustCompile(`^[A-Z][A-Z0-9_]*-[0-9]+$`)

// validJiraLink accepts an issue key, an absolute web link, or an omitted link.
func validJiraLink(link string) bool {
	if len(link) > 2048 {
		return false
	}
	if link == "" || jiraKey.MatchString(link) {
		return true
	}
	parsed, err := url.Parse(link)
	return err == nil && (parsed.Scheme == "https" || parsed.Scheme == "http") && parsed.Hostname() != "" && parsed.User == nil
}

// validate checks caller metadata and requires a non-null JSON payload before the database checks JSONB compatibility.
func (input InvestigationInput) validate() error {
	switch {
	case strings.TrimSpace(input.Verdict) == "" || len(input.Verdict) > 100:
		return invalid("verdict is required and must be at most 100 bytes")
	case strings.ContainsRune(input.Verdict, 0):
		return invalid("verdict must not contain a NUL character")
	case strings.TrimSpace(input.Summary) == "" || len(input.Summary) > 1000:
		return invalid("summary is required and must be at most 1000 bytes")
	case strings.ContainsRune(input.Summary, 0):
		return invalid("summary must not contain a NUL character")
	case len(input.RequestID) > 256:
		return invalid("request_id must be at most 256 bytes")
	case strings.ContainsRune(input.RequestID, 0):
		return invalid("request_id must not contain a NUL character")
	case !validJiraLink(input.JiraLink):
		return invalid("jira_link must be a Jira issue key or an absolute HTTP(S) URL")
	case !json.Valid(input.Payload) || bytes.Equal(bytes.TrimSpace(input.Payload), []byte("null")):
		return invalid("payload must contain a non-null JSON value")
	}
	return nil
}

// investigationInsertError translates only value errors from PostgreSQL's input conversion.
func investigationInsertError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "22003", "22P02", "22P05":
			return invalid("payload must be representable as PostgreSQL JSONB")
		case "22021":
			return invalid("investigation contains invalid text or JSON characters")
		}
	}
	return err
}

// RecordInvestigation adds one immutable investigation and acknowledges an open episode.
func (store *Store) RecordInvestigation(ctx context.Context, id uint64, input InvestigationInput, actor string) (Investigation, error) {
	if err := input.validate(); err != nil {
		return Investigation{}, err
	}
	item := Investigation{
		EpisodeID: id, Actor: actor, CreatedAt: time.Now().UTC(), Verdict: input.Verdict, Summary: input.Summary,
		JiraLink: input.JiraLink, RequestID: input.RequestID, Payload: jsonColumn[json.RawMessage]{input.Payload},
	}
	err := store.mutate(ctx, id, actor, func(tx *gorm.DB, episode *Episode) error {
		if episode.State == Open {
			episode.State = Investigated
		}
		episode.remember()
		episode.Verdict = input.Verdict
		if input.JiraLink != "" {
			episode.JiraLink = input.JiraLink
		}
		return investigationInsertError(tx.Create(&item).Error)
	})
	if err != nil {
		return Investigation{}, fmt.Errorf("record investigation for episode %d: %w", id, err)
	}
	return item, nil
}

// UpdateInput is a partial episode update; an empty Jira link clears the stored link.
type UpdateInput struct {
	State        *State      `json:"state,omitempty"`
	RecheckAfter *civil.Date `json:"recheck_after,omitempty"`
	JiraLink     *string     `json:"jira_link,omitempty"`
}

// apply validates an update against the locked episode and refreshes its acknowledged evidence on a state change.
func (input UpdateInput) apply(episode *Episode, now time.Time) error {
	if input.State == nil && input.RecheckAfter == nil && input.JiraLink == nil {
		return invalid("provide state, recheck_after, or jira_link")
	}
	state := episode.State
	if input.State != nil {
		state = *input.State
		if !state.Valid() {
			return invalid("invalid episode state")
		}
		if episode.CloseReason == ReleaseGA && state != episode.State {
			return invalid("an episode closed at GA cannot change state")
		}
	}
	if state == FixPending {
		if input.RecheckAfter != nil {
			if !input.RecheckAfter.IsValid() {
				return invalid("recheck_after must be a valid date in YYYY-MM-DD format")
			}
			episode.RecheckAfter = &dateColumn{*input.RecheckAfter}
		}
		if episode.RecheckAfter == nil {
			return invalid("fix_pending requires recheck_after in YYYY-MM-DD format")
		}
	} else if input.RecheckAfter != nil {
		return invalid("recheck_after is only allowed for fix_pending")
	} else {
		episode.RecheckAfter = nil
	}
	if input.JiraLink != nil {
		if !validJiraLink(*input.JiraLink) {
			return invalid("jira_link must be a Jira issue key or an absolute HTTP(S) URL")
		}
		episode.JiraLink = *input.JiraLink
	}
	if state != episode.State {
		episode.State, episode.CloseReason, episode.ClosedAt, episode.RecoveryCount = state, "", nil, 0
		if state.closed() {
			episode.close(state, string(state), now)
		}
		episode.remember()
	}
	return nil
}

// Update changes an episode's state, recheck date or Jira association.
func (store *Store) Update(ctx context.Context, id uint64, input UpdateInput, actor string) error {
	return store.mutate(ctx, id, actor, func(_ *gorm.DB, episode *Episode) error { return input.apply(episode, time.Now().UTC()) })
}

// episodeAuditKey holds the already-locked episode's pre-mutation JSON for the audit hook.
type episodeAuditKey struct{}

// AfterUpdate writes manual updates to the shared audit log in the same transaction.
func (episode *Episode) AfterUpdate(tx *gorm.DB) error {
	oldData, manual := tx.Statement.Context.Value(episodeAuditKey{}).([]byte)
	if !manual {
		return nil
	}
	actor, ok := tx.Statement.Context.Value(models.CurrentUserKey).(string)
	if !ok || actor == "" {
		return fmt.Errorf("current user missing for episode audit")
	}
	newData, err := json.Marshal(episode)
	if err != nil {
		return fmt.Errorf("marshal updated episode for audit: %w", err)
	}
	return tx.Create(&models.AuditLog{
		TableName: episode.TableName(), RowID: uint(episode.ID), Operation: string(models.Update), User: actor,
		OldData: oldData, NewData: newData,
	}).Error
}

// mutate locks the row against competing investigations and daily reconciliation.
func (store *Store) mutate(ctx context.Context, id uint64, actor string, change func(*gorm.DB, *Episode) error) error {
	err := store.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var episode Episode
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&episode, id).Error; err != nil {
			return err
		}
		oldData, err := json.Marshal(episode)
		if err != nil {
			return fmt.Errorf("marshal original episode for audit: %w", err)
		}
		if err := change(tx, &episode); err != nil {
			return err
		}
		episode.UpdatedBy, episode.UpdatedAt = actor, time.Now().UTC()
		auditCtx := context.WithValue(context.WithValue(ctx, episodeAuditKey{}, oldData), models.CurrentUserKey, actor)
		if err := tx.WithContext(auditCtx).Save(&episode).Error; err != nil {
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "disruption_episodes_active_series_idx" {
				return invalid("another episode for this series is already active")
			}
			return err
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("mutate disruption episode %d: %w", id, err)
	}
	return nil
}
