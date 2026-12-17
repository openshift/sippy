package disruptionepisodes

import (
	"cloud.google.com/go/civil"

	"github.com/openshift/sippy/pkg/disruptionscan"
)

// observation is the information about a series that can change its lifecycle on one report.
type observation string

const (
	qualifying  observation = "qualifying"
	quiet       observation = "non_qualifying"
	unavailable observation = "unavailable"
	graduated   observation = ReleaseGA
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

// advance applies one ordered report observation and reports whether to persist the episode change.
func (episode *Episode) advance(date civil.Date, kind observation, evidence *disruptionscan.Series, cfg disruptionscan.EpisodeConfig) bool {
	switch kind {
	case graduated:
		if episode.State.closed() {
			return false
		}
		episode.State, episode.CloseReason, episode.RecheckAfter = Recovered, ReleaseGA, nil
	case quiet:
		if episode.State.closed() {
			return false
		}
		episode.RecoveryCount++
		if episode.RecoveryCount >= cfg.RecoveryReports {
			episode.State, episode.CloseReason, episode.RecheckAfter = Recovered, string(Recovered), nil
		}
	case qualifying:
		reopen := episode.State == Recovered || episode.Anchor.Data.grew(*evidence, cfg)
		if episode.State == FixPending {
			reopen = episode.RecheckAfter != nil && !date.Before(episode.RecheckAfter.Date)
		}
		if episode.State.closed() && !reopen {
			return false
		}
		episode.Latest.Data, episode.LatestSeverity, episode.RecoveryCount = *evidence, evidence.Severity, 0
		if reopen || episode.ID == 0 {
			episode.State, episode.CloseReason, episode.RecheckAfter = Open, "", nil
			episode.remember()
		}
	default:
		return false
	}
	return true
}
