package disruptionepisodes

import (
	"encoding/json"
	"testing"
	"time"

	"cloud.google.com/go/civil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openshift/sippy/pkg/disruptionscan"
)

// lifecycleTestDate anchors the relative dates in the lifecycle test cases.
var lifecycleTestDate = civil.Date{Year: 2026, Month: time.December, Day: 10}

// ruleEvidence builds qualifying evidence with one matched rule.
func ruleEvidence(rule string, seconds, severity float64) *disruptionscan.Series {
	return &disruptionscan.Series{Severity: severity, Matches: []disruptionscan.RuleMatch{{Rule: rule, DeltaSeconds: seconds}}}
}

func TestAdvance(t *testing.T) {
	date := lifecycleTestDate
	settings := disruptionscan.EpisodeConfig{RecoveryReports: 3, ReopenWindowDays: 5, ReopenDeltaSeconds: 5, ReopenSeverityDelta: 1}
	old := ruleEvidence("prev-ga", 8, 2)
	nextDay := date.AddDays(1)
	for _, test := range []struct {
		name        string
		initial     State
		count       int
		observation observation
		evidence    *disruptionscan.Series
		recheck     *civil.Date
		state       State
		wantCount   int
		reason      CloseReason
		changed     bool
		closedDays  int
	}{
		{name: "unchanged investigated", initial: Investigated, observation: qualifying, evidence: old, state: Investigated, changed: true},
		{name: "unchanged dismissed", initial: Dismissed, observation: qualifying, evidence: old, state: Dismissed, reason: "dismissed", changed: false},
		{name: "dismissed counts quiet report", initial: Dismissed, count: 1, observation: quiet, state: Dismissed, wantCount: 2, reason: "dismissed", changed: true},
		{name: "dismissed stays closed at the quiet threshold", initial: Dismissed, count: 2, observation: quiet, state: Dismissed, wantCount: 3, reason: "dismissed", changed: true},
		{name: "spent dismissal ignores more quiet reports", initial: Dismissed, count: 3, observation: quiet, state: Dismissed, wantCount: 3, reason: "dismissed"},
		{name: "unavailable report preserves dismissed streak", initial: Dismissed, count: 1, observation: unavailable, state: Dismissed, wantCount: 1, reason: "dismissed"},
		{name: "qualifying report refreshes evidence and resets dismissed streak", initial: Dismissed, count: 2, observation: qualifying, evidence: ruleEvidence("prev-ga", 11, 2.5), state: Dismissed, reason: "dismissed", changed: true},
		{name: "growth reopens dismissal before quiet threshold", initial: Dismissed, count: 2, observation: qualifying, evidence: ruleEvidence("prev-ga", 14, 2), state: Open, changed: true},
		{name: "new rule reopens dismissal before quiet threshold", initial: Dismissed, count: 2, observation: qualifying, evidence: ruleEvidence("days-ago", 8, 2), state: Open, changed: true},
		{name: "qualifying recurrence leaves spent dismissal unchanged even with growth", initial: Dismissed, count: 3, observation: qualifying, evidence: ruleEvidence("days-ago", 14, 4), state: Dismissed, wantCount: 3, reason: "dismissed"},
		{name: "threshold equality does not reopen", initial: Filed, observation: qualifying, evidence: ruleEvidence("prev-ga", 13, 3), state: Filed, changed: true},
		{name: "growth in delta", initial: Filed, observation: qualifying, evidence: ruleEvidence("prev-ga", 14, 3), state: Open, changed: true},
		{name: "growth in severity", initial: Investigated, observation: qualifying, evidence: ruleEvidence("prev-ga", 9, 3.1), state: Open, changed: true},
		{name: "new rule", initial: Investigated, observation: qualifying, evidence: ruleEvidence("days-ago", 8, 2), state: Open, changed: true},
		{name: "missing report leaves streak alone", initial: Filed, count: 2, observation: unavailable, state: Filed, wantCount: 2},
		{name: "qualifying report resets streak", initial: Filed, count: 2, observation: qualifying, evidence: old, state: Filed, changed: true},
		{name: "quiet report counts", initial: Investigated, count: 1, observation: quiet, state: Investigated, wantCount: 2, changed: true},
		{name: "quiet enough recovers", initial: Investigated, count: 2, observation: quiet, state: Recovered, wantCount: 3, reason: "recovered", changed: true},
		{name: "renewed qualification within window", initial: Recovered, count: 3, observation: qualifying, evidence: old, state: Open, changed: true, closedDays: 4},
		{name: "renewed qualification at window end leaves historical episode unchanged", initial: Recovered, count: 3, observation: qualifying, evidence: old, state: Recovered, wantCount: 3, reason: "recovered", closedDays: 5},
		{name: "fix pending suppresses growth and new rules", initial: FixPending, observation: qualifying, evidence: ruleEvidence("days-ago", 28, 10), recheck: &nextDay, state: FixPending, changed: true},
		{name: "qualifying at recheck", initial: FixPending, observation: qualifying, evidence: old, recheck: &date, state: Open, changed: true},
		{name: "unavailable at recheck", initial: FixPending, observation: unavailable, recheck: &date, state: FixPending},
		{name: "GA closes fix pending", initial: FixPending, observation: graduated, recheck: &nextDay, state: Recovered, reason: ReleaseGA, changed: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			episode := Episode{ID: 1, State: test.initial, RecoveryCount: test.count, Latest: jsonColumn[disruptionscan.Series]{*old}, LatestSeverity: old.Severity, RecheckAfter: test.recheck}
			switch test.initial {
			case Recovered:
				episode.close(Recovered, Recovery, date.AddDays(-test.closedDays).In(time.UTC))
			case Dismissed:
				episode.close(Dismissed, Dismissal, date.In(time.UTC))
			}
			episode.remember()
			anchor, closedAt := episode.Anchor, episode.ClosedAt
			assert.Equal(t, test.changed, episode.advance(date, test.observation, test.evidence, settings))
			assert.Equal(t, test.state, episode.State)
			assert.Equal(t, test.reason, episode.CloseReason)
			assert.Equal(t, test.wantCount, episode.RecoveryCount)
			assert.Equal(t, test.state.closed(), episode.ClosedAt != nil)
			wantLatest := old
			if test.changed && test.observation == qualifying {
				wantLatest = test.evidence
			}
			assert.Equal(t, *wantLatest, episode.Latest.Data)
			assert.Equal(t, wantLatest.Severity, episode.LatestSeverity)
			if test.state == Dismissed {
				assert.Equal(t, anchor, episode.Anchor)
				assert.Equal(t, closedAt, episode.ClosedAt)
			}
			if test.state != FixPending {
				assert.Nil(t, episode.RecheckAfter)
			}
		})
	}
}

func TestRecoveryWindow(t *testing.T) {
	date := lifecycleTestDate
	closed := date.In(time.UTC)
	for _, test := range []struct {
		name    string
		episode Episode
		offset  int
		within  bool
		elapsed bool
	}{
		{"before closure", Episode{State: Recovered, CloseReason: Recovery, ClosedAt: &closed}, -1, false, false},
		{"closure date", Episode{State: Recovered, CloseReason: Recovery, ClosedAt: &closed}, 0, true, false},
		{"last day inside", Episode{State: Recovered, CloseReason: Recovery, ClosedAt: &closed}, 4, true, false},
		{"first day outside", Episode{State: Recovered, CloseReason: Recovery, ClosedAt: &closed}, 5, false, true},
		{"GA closure", Episode{State: Recovered, CloseReason: ReleaseGA, ClosedAt: &closed}, 5, false, false},
		{"dismissal", Episode{State: Dismissed, CloseReason: Dismissal, ClosedAt: &closed}, 5, false, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			within, elapsed := test.episode.recoveryWindow(date.AddDays(test.offset), 5)
			assert.Equal(t, test.within, within)
			assert.Equal(t, test.elapsed, elapsed)
		})
	}
}

func TestFirstReportDate(t *testing.T) {
	latest := lifecycleTestDate
	for _, test := range []struct {
		name string
		last civil.Date
		want civil.Date
	}{
		{"bootstrap at latest", civil.Date{}, latest},
		{"start at earliest gap", latest.AddDays(-4), latest.AddDays(-3)},
		{"idempotent latest", latest, latest.AddDays(1)},
	} {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.want, firstReportDate(test.last, latest))
		})
	}
}

func TestMutationValidation(t *testing.T) {
	date := lifecycleTestDate
	garbage, jira := State("garbage"), "TRT-3169"
	fix, open := FixPending, Open
	for _, test := range []struct {
		name    string
		input   UpdateInput
		episode Episode
		valid   bool
	}{
		{"reject empty patch", UpdateInput{}, Episode{State: Open}, false},
		{"reject unknown state", UpdateInput{State: &garbage}, Episode{State: Open}, false},
		{"fix pending requires date", UpdateInput{State: &fix}, Episode{State: Open}, false},
		{"reject recheck on any other state", UpdateInput{RecheckAfter: &date}, Episode{State: Open}, false},
		{"fix pending accepts report date", UpdateInput{State: &fix, RecheckAfter: &date}, Episode{State: Open}, true},
		{"GA closure cannot be lifted", UpdateInput{State: &open}, Episode{State: Recovered, CloseReason: ReleaseGA}, false},
		{"Jira link without state change", UpdateInput{JiraLink: &jira}, Episode{State: Open, RecoveryCount: 2}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := test.input.apply(&test.episode, date.In(time.UTC))
			assert.Equal(t, test.valid, err == nil, "%v", err)
			if test.valid && test.input.State != nil {
				assert.Equal(t, *test.input.State, test.episode.State)
				require.NotNil(t, test.episode.RecheckAfter)
				assert.Equal(t, date, *test.episode.RecheckAfter)
			}
			if test.valid && test.input.JiraLink != nil {
				assert.Equal(t, jira, test.episode.JiraLink)
				assert.Equal(t, 2, test.episode.RecoveryCount)
			}
		})
	}
	for _, test := range []struct {
		name, jira, payload string
		valid               bool
	}{
		{"no Jira required", "", `{"arbitrary": [1, false]}`, true},
		{"absolute Jira URL", "https://jira.example.test/browse/TRT-1", `[]`, true},
		{"reject nonweb links", "javascript:1", `{}`, false},
		{"reject null payload", "TRT-1", `null`, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			input := InvestigationInput{Verdict: "not_a_regression", Summary: "Evidence captured", JiraLink: test.jira, Payload: json.RawMessage(test.payload)}
			assert.Equal(t, test.valid, input.validate() == nil)
		})
	}
}

func TestUpdateRefreshesAcknowledgementOnlyOnStateChange(t *testing.T) {
	jira := "TRT-3169"
	for _, test := range []struct {
		name         string
		state        State
		wantRecovery int
		wantSeverity float64
	}{
		{name: "same state keeps streak and anchor", state: Investigated, wantRecovery: 1, wantSeverity: 3},
		{name: "changed state resets streak and anchor", state: Filed, wantRecovery: 0, wantSeverity: 5},
	} {
		t.Run(test.name, func(t *testing.T) {
			episode := Episode{State: Investigated, RecoveryCount: 1}
			episode.Anchor.Data.Severity = 3
			episode.Latest.Data.Severity = 5
			require.NoError(t, (UpdateInput{State: &test.state, JiraLink: &jira}).apply(&episode, time.Now().UTC()))
			assert.Equal(t, test.state, episode.State)
			assert.Equal(t, jira, episode.JiraLink)
			assert.Equal(t, test.wantRecovery, episode.RecoveryCount)
			assert.Equal(t, test.wantSeverity, episode.Anchor.Data.Severity)
		})
	}
}
