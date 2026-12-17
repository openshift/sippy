package disruptionepisodes

import (
	"time"

	"cloud.google.com/go/civil"

	"github.com/openshift/sippy/pkg/disruptionscan"
)

// observation is the information about a series that can change its lifecycle on one report.
type observation string

const (
	qualifying  observation = "qualifying"
	quiet       observation = "non_qualifying"
	unavailable observation = "unavailable"
	graduated   observation = "release_ga"
)

// remember records what was known when the episode was opened or acknowledged.
func (episode *Episode) remember() {
	episode.Anchor.Data = evidenceAnchor{Severity: episode.Latest.Data.Severity, Matches: episode.Latest.Data.Matches}
}

// grew reports material growth against the acknowledged evidence, not the previous day.
func (anchor evidenceAnchor) grew(series disruptionscan.Series, cfg disruptionscan.EpisodeConfig) bool {
	if series.Severity-anchor.Severity > cfg.ReopenSeverityDelta {
		return true
	}
	previous := make(map[string]float64, len(anchor.Matches))
	for _, match := range anchor.Matches {
		previous[match.Rule] = match.DeltaSeconds
	}
	for _, match := range series.Matches {
		old, present := previous[match.Rule]
		if !present || match.DeltaSeconds-old > cfg.ReopenDeltaSeconds {
			return true
		}
	}
	return false
}

// close records the reason and time while clearing fields that apply only to active episodes.
func (episode *Episode) close(state State, reason CloseReason, at time.Time) {
	episode.State, episode.CloseReason, episode.ClosedAt, episode.RecheckAfter = state, reason, &at, nil
}

// recoveryWindow distinguishes reports before, inside, and after a recovered episode's reopening window.
func (episode Episode) recoveryWindow(date civil.Date, windowDays int) (within, elapsed bool) {
	if episode.State != Recovered || episode.CloseReason == ReleaseGA || episode.ClosedAt == nil {
		return false, false
	}
	closed := civil.DateOf(episode.ClosedAt.UTC())
	if date.Before(closed) {
		return false, false
	}
	elapsed = !date.Before(closed.AddDays(windowDays))
	return !elapsed, elapsed
}

// dismissalSpent reports whether a quiet streak ended the dismissed occurrence.
func (episode Episode) dismissalSpent(cfg disruptionscan.EpisodeConfig) bool {
	return episode.State == Dismissed && episode.RecoveryCount >= cfg.RecoveryReports
}

// advance applies one ordered report observation and reports whether to persist the episode change.
func (episode *Episode) advance(date civil.Date, kind observation, evidence *disruptionscan.Series, cfg disruptionscan.EpisodeConfig) bool {
	switch kind {
	case graduated:
		if episode.State.closed() {
			return false
		}
		episode.close(Recovered, ReleaseGA, date.In(time.UTC))
	case quiet:
		if episode.State == Recovered || episode.dismissalSpent(cfg) {
			return false
		}
		episode.RecoveryCount++
		if episode.State != Dismissed && episode.RecoveryCount >= cfg.RecoveryReports {
			episode.close(Recovered, Recovery, date.In(time.UTC))
		}
	case qualifying:
		reopen := episode.Anchor.Data.grew(*evidence, cfg)
		switch episode.State {
		case Recovered:
			reopen, _ = episode.recoveryWindow(date, cfg.ReopenWindowDays)
		case Dismissed:
			if episode.dismissalSpent(cfg) {
				return false
			}
			if !reopen && episode.RecoveryCount > 0 {
				episode.RecoveryCount = 0
				return true
			}
		case FixPending:
			reopen = episode.RecheckAfter != nil && !date.Before(*episode.RecheckAfter)
		}
		if episode.State.closed() && !reopen {
			return false
		}
		episode.Latest.Data, episode.LatestSeverity, episode.RecoveryCount = *evidence, evidence.Severity, 0
		if reopen || episode.ID == 0 {
			episode.State, episode.CloseReason, episode.RecheckAfter, episode.ClosedAt = Open, "", nil, nil
			episode.remember()
		}
	default:
		return false
	}
	return true
}
