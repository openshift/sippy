package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"cloud.google.com/go/civil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/openshift/sippy/pkg/api/componentreadiness/dataprovider/postgres"
	"github.com/openshift/sippy/pkg/db/models"
	"github.com/openshift/sippy/pkg/disruptionepisodes"
	"github.com/openshift/sippy/pkg/disruptionscan"
	"github.com/openshift/sippy/pkg/sippyserver"
	"github.com/openshift/sippy/test/e2e/util"
)

// episodePath is the public collection route under test.
const episodePath = "/api/disruption/episodes"

// TestDisruptionEpisodesRequireCapability verifies episode routes are disabled on a public server.
func TestDisruptionEpisodesRequireCapability(t *testing.T) {
	if disruptionScanEnabled(t) {
		t.Skip("the remote e2e server serves disruption scans")
	}
	for _, route := range []struct{ method, path string }{
		{http.MethodGet, episodePath}, {http.MethodGet, episodePath + "/1"},
		{http.MethodPatch, episodePath + "/1"}, {http.MethodPost, episodePath + "/1/investigations"},
	} {
		status, body, err := util.SippyRequestWithHeaders(route.method, route.path, nil, nil)
		require.NoError(t, err)
		assert.Equal(t, http.StatusNotImplemented, status, "%s %s: %s", route.method, route.path, body)
	}
	var endpoints []struct{ Path string }
	require.NoError(t, util.SippyGet("/api", &endpoints))
	for _, endpoint := range endpoints {
		assert.False(t, strings.HasPrefix(endpoint.Path, episodePath))
	}
}

// TestDisruptionEpisodesReconcileAfterConcurrentClosure checks that report selection sees a manual closure committed while reconciliation waits.
func TestDisruptionEpisodesReconcileAfterConcurrentClosure(t *testing.T) {
	database := util.CreateE2EPostgresConnection(t).DB
	prepareEpisodeTables(t, database)
	store := disruptionepisodes.NewStore(database)
	date := civil.DateOf(time.Now().UTC())
	closedAt := date.AddDays(-1).In(time.UTC)
	key := disruptionscan.EpisodeKey{Release: "9.98", SeriesKey: disruptionscan.SeriesKey{BackendName: "ingress"}}
	older := disruptionepisodes.Episode{
		EpisodeKey: key, State: disruptionepisodes.Open, OpenedAt: date.AddDays(-10).In(time.UTC), UpdatedBy: "daily",
	}
	newer := disruptionepisodes.Episode{
		EpisodeKey: key, State: disruptionepisodes.Recovered, CloseReason: disruptionepisodes.Recovery,
		OpenedAt: date.AddDays(-2).In(time.UTC), ClosedAt: &closedAt, UpdatedBy: "daily",
	}
	older.Latest.Data = disruptionscan.Series{Release: key.Release, SeriesKey: key.SeriesKey, ReportDate: civil.DateOf(older.OpenedAt)}
	newer.Latest.Data = disruptionscan.Series{Release: key.Release, SeriesKey: key.SeriesKey, ReportDate: civil.DateOf(newer.OpenedAt)}
	require.NoError(t, database.Create(&older).Error)
	require.NoError(t, database.Create(&newer).Error)
	report := disruptionscan.EpisodeReport{Scan: disruptionscan.Scan{
		Provenance: disruptionscan.Provenance{ReportDate: &date, GeneratedAt: date.In(time.UTC)},
		Status:     disruptionscan.StatusQualifying,
		Releases:   []disruptionscan.Release{{Release: key.Release, Freshness: disruptionscan.Freshness{State: disruptionscan.FreshnessFresh}}},
		Series: []disruptionscan.Series{{
			Release: key.Release, SeriesKey: key.SeriesKey, ReportDate: date, Severity: 5,
			Matches: []disruptionscan.RuleMatch{{Rule: "prev-ga", DeltaSeconds: 5}},
		}},
	}}
	cfg := (&episodeReports{}).EpisodeSettings()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	var reconciled chan struct{}
	var reconcileErr error
	defer func() {
		cancel()
		if reconciled != nil {
			<-reconciled
		}
	}()
	require.NoError(t, database.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var writerPID int
		require.NoError(t, tx.Raw("SELECT pg_backend_pid()").Scan(&writerPID).Error)
		dismissed := disruptionepisodes.Dismissed
		_, err := disruptionepisodes.NewStore(tx).Update(ctx, older.ID, disruptionepisodes.UpdateInput{State: &dismissed}, "jane")
		require.NoError(t, err)

		reconciled = make(chan struct{})
		go func() {
			defer close(reconciled)
			applied, err := store.ApplyReport(ctx, report, cfg, "daily")
			if err == nil && !applied {
				err = fmt.Errorf("disruption report was not applied")
			}
			reconcileErr = err
		}()
		require.EventuallyWithT(t, func(collect *assert.CollectT) {
			var blocked bool
			err := database.WithContext(ctx).Raw(`SELECT EXISTS (
				SELECT FROM pg_stat_activity WHERE ? = ANY(pg_blocking_pids(pid))
			)`, writerPID).Scan(&blocked).Error
			if assert.NoError(collect, err) {
				assert.True(collect, blocked, "reconciliation has not blocked on the manual write")
			}
		}, 5*time.Second, 10*time.Millisecond)
		return nil
	}))
	<-reconciled
	require.NoError(t, reconcileErr)

	closed, err := store.Get(t.Context(), older.ID)
	require.NoError(t, err)
	assert.Equal(t, disruptionepisodes.Dismissed, closed.State)
	assert.Empty(t, closed.Snapshots)
	reopened, err := store.Get(t.Context(), newer.ID)
	require.NoError(t, err)
	assert.Equal(t, disruptionepisodes.Open, reopened.State)
	require.Len(t, reopened.Snapshots, 1)
	assert.Equal(t, date, reopened.Snapshots[0].ReportDate)
}

// episodeReports supplies deterministic report dates to exercise the real REST router and PostgreSQL.
type episodeReports struct {
	latest    civil.Date
	graduated sets.Set[string]
	reports   map[civil.Date]disruptionscan.EpisodeReport
	read      []civil.Date
}

// Scan serves a side-effect-free historical GET from the same fixtures as the report source.
func (source *episodeReports) Scan(_ context.Context, req disruptionscan.Request) (disruptionscan.Scan, error) {
	date := source.latest
	if req.AsOf != nil {
		date = *req.AsOf
	}
	scan := source.reports[date].Scan
	scan.Replay = req.AsOf != nil
	return scan, nil
}

// EpisodeSettings supplies short thresholds so the fixture can exercise the full lifecycle.
func (source *episodeReports) EpisodeSettings() disruptionscan.EpisodeConfig {
	return disruptionscan.EpisodeConfig{RecoveryReports: 2, ReopenWindowDays: 5, ReopenDeltaSeconds: 5, ReopenSeverityDelta: 1}
}

// EpisodeScans records the actual order of date evaluation, independent of the store checkpoint.
func (source *episodeReports) EpisodeScans(context.Context) (disruptionscan.EpisodeScanPlan, error) {
	return disruptionscan.EpisodeScanPlan{
		Latest: source.latest, Graduated: source.graduated,
		Evaluate: func(_ context.Context, date civil.Date) (disruptionscan.EpisodeReport, error) {
			source.read = append(source.read, date)
			return source.reports[date], nil
		},
	}, nil
}

// prepareEpisodeTables checks the fixture starts without report history and cleans up after it.
func prepareEpisodeTables(t *testing.T, database *gorm.DB) {
	t.Helper()
	var count int64
	require.NoError(t, database.Table("disruption_scan_runs").Count(&count).Error)
	require.Zero(t, count, "requires a test database without processed disruption scan reports")
	t.Cleanup(func() {
		assert.NoError(t, database.Where("table_name = ?", "disruption_episodes").Delete(&models.AuditLog{}).Error)
		for _, statement := range []string{
			"DELETE FROM disruption_investigations", "DELETE FROM disruption_episode_snapshots",
			"DELETE FROM disruption_episodes", "DELETE FROM disruption_scan_runs",
		} {
			assert.NoError(t, database.Exec(statement).Error)
		}
	})
}

// TestDisruptionEpisodesRoundTrip verifies enabled endpoints without requiring BigQuery credentials.
func TestDisruptionEpisodesRoundTrip(t *testing.T) {
	t.Setenv("DEV_MODE", "0")
	database := util.CreateE2EPostgresConnection(t)
	store := disruptionepisodes.NewStore(database.DB)
	prepareEpisodeTables(t, database.DB)
	begin := civil.DateOf(time.Now().UTC()).AddDays(-30)
	key := disruptionscan.EpisodeKey{Release: "9.98", SeriesKey: disruptionscan.SeriesKey{
		BackendName: "ingress", Platform: "aws", Architecture: "amd64", Topology: "ha", Network: "ovn",
		IPMode: "ipv4", UpgradeType: "minor", MasterNodesUpdated: "Y", FeatureSet: "default",
	}}
	otherKey := key
	otherKey.FeatureSet = "techpreview"
	report := func(offset int, freshness disruptionscan.FreshnessState, qualifies, assessable, ga bool) disruptionscan.EpisodeReport {
		date := begin.AddDays(offset)
		result := disruptionscan.EpisodeReport{
			Scan: disruptionscan.Scan{
				Provenance: disruptionscan.Provenance{ReportDate: &date, GeneratedAt: date.In(time.UTC)},
				Releases:   []disruptionscan.Release{{Release: key.Release, Freshness: disruptionscan.Freshness{State: freshness}}},
			},
		}
		if ga {
			result.GA = sets.New(key.Release)
		}
		if assessable {
			result.Quiet = sets.New(key, otherKey)
		}
		if qualifies {
			for index, identity := range []disruptionscan.EpisodeKey{key, otherKey} {
				severity := float64(5 - index)
				result.Scan.Series = append(result.Scan.Series, disruptionscan.Series{
					Release: identity.Release, SeriesKey: identity.SeriesKey, ReportDate: date,
					Severity: severity, Matches: []disruptionscan.RuleMatch{{Rule: "prev-ga", DeltaSeconds: severity}},
				})
			}
		}
		return result
	}
	reports := &episodeReports{latest: begin, reports: map[civil.Date]disruptionscan.EpisodeReport{}}
	for index, fixture := range []disruptionscan.EpisodeReport{
		report(0, disruptionscan.FreshnessFresh, true, false, false),
		report(1, disruptionscan.FreshnessFresh, false, true, false),
		report(2, disruptionscan.FreshnessStale, false, true, false),
		report(3, disruptionscan.FreshnessMissing, false, false, false),
		report(4, disruptionscan.FreshnessIncomplete, true, false, false),
		report(5, disruptionscan.FreshnessFresh, false, false, false),
		report(6, disruptionscan.FreshnessFresh, false, true, false),
		report(7, disruptionscan.FreshnessFresh, true, false, false),
		report(8, disruptionscan.FreshnessFresh, true, false, false),
		report(9, disruptionscan.FreshnessFresh, true, false, false),
		report(10, disruptionscan.FreshnessFresh, false, true, false),
		report(11, disruptionscan.FreshnessFresh, false, true, false),
		report(12, disruptionscan.FreshnessFresh, false, true, false),
		report(13, disruptionscan.FreshnessFresh, false, true, false),
		report(14, disruptionscan.FreshnessFresh, false, true, false),
		report(15, disruptionscan.FreshnessFresh, false, true, false),
		report(16, disruptionscan.FreshnessFresh, true, false, false),
		report(17, disruptionscan.FreshnessFresh, false, true, false),
		report(18, disruptionscan.FreshnessFresh, false, true, false),
		report(19, disruptionscan.FreshnessFresh, true, false, false),
		report(20, disruptionscan.FreshnessFresh, true, false, false),
		report(21, "", false, false, true),
	} {
		reports.reports[begin.AddDays(index)] = fixture
	}
	server := sippyserver.NewServer(sippyserver.ModeOpenShift, "", "", nil, nil, nil, fstest.MapFS{}, database,
		nil, "", nil, postgres.NewPostgresProvider(database, nil), nil, nil, 0, 0, nil, nil, true, nil, []string{util.TrustedDelegator})
	server.SetDisruptionScanner(reports)
	handler := server.Handler()
	call := func(method, path, body, actor, actingFor string, status int, into any) {
		t.Helper()
		request := httptest.NewRequest(method, path, strings.NewReader(body))
		request.Header.Set(util.ForwardedUserHeader, actor)
		request.Header.Set(util.ActingForHeader, actingFor)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		require.Equal(t, status, response.Code, "%s %s: %s", method, path, response.Body.String())
		if into != nil {
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), into))
		}
	}

	call(http.MethodPost, "/api/disruption/scan", "", util.TrustedDelegator, "jane", http.StatusNotFound, nil)
	require.NoError(t, store.Run(t.Context(), reports, "daily"))
	require.NoError(t, store.Run(t.Context(), reports, "daily"))
	require.Equal(t, []civil.Date{begin}, reports.read, "processed dates do not get evaluated again")
	var list struct {
		Episodes []disruptionepisodes.Episode
		Links    disruptionscan.Links
	}
	call(http.MethodGet, episodePath+"?release=9.98&backend=ingress&state=open&limit=1&needs_investigation=true", "", "", "", http.StatusOK, &list)
	require.Len(t, list.Episodes, 1)
	assert.Equal(t, key, list.Episodes[0].EpisodeKey)
	require.Len(t, list.Episodes[0].Latest.Data.Matches, 1)
	assert.Equal(t, 5.0, list.Episodes[0].Latest.Data.Matches[0].DeltaSeconds)
	assert.Contains(t, list.Links["next"], "offset=1")
	id := list.Episodes[0].ID
	path := fmt.Sprintf("%s/%d", episodePath, id)
	call(http.MethodGet, list.Links["next"], "", "", "", http.StatusOK, &list)
	require.Len(t, list.Episodes, 1)
	assert.Equal(t, otherKey, list.Episodes[0].EpisodeKey)
	dismissedID := list.Episodes[0].ID
	dismissedPath := fmt.Sprintf("%s/%d", episodePath, dismissedID)
	call(http.MethodGet, episodePath+"?state=unknown", "", "", "", http.StatusBadRequest, nil)
	call(http.MethodGet, episodePath+"/bad-id", "", "", "", http.StatusBadRequest, nil)
	call(http.MethodGet, episodePath+"/9999999", "", "", "", http.StatusNotFound, nil)
	call(http.MethodPatch, path, `{"state":"fix_pending"}`, "jane", "", http.StatusBadRequest, nil)
	call(http.MethodPatch, path, `{"state":"filed"}`, "", "spoof", http.StatusUnauthorized, nil)
	call(http.MethodPatch, path, `{"state":"filed"}`, util.TrustedDelegator, "", http.StatusBadRequest, nil)

	for _, body := range []string{
		`{"verdict":"noise","summary":"Checked history","payload":"\u0000"}`,
		`{"verdict":"noise","summary":"Checked history","payload":"\ud800"}`,
		`{"verdict":"noise","summary":"Checked history","payload":1e1000000}`,
		`{"verdict":"noise\u0000","summary":"Checked history","payload":{}}`,
		`{"verdict":"noise","summary":"Checked\u0000 history","payload":{}}`,
		`{"verdict":"noise","summary":"Checked history","request_id":"run\u0000id","payload":{}}`,
	} {
		call(http.MethodPost, path+"/investigations", body, util.TrustedDelegator, "jane", http.StatusBadRequest, nil)
	}
	var unchanged disruptionepisodes.Detail
	call(http.MethodGet, path, "", "", "", http.StatusOK, &unchanged)
	assert.Equal(t, disruptionepisodes.Open, unchanged.State)
	assert.Empty(t, unchanged.Investigations)
	const evidence = `{"verdict":"noise","summary":"Checked history","request_id":"chai-request-7","payload":{"rows":[1,2]}}`
	call(http.MethodPost, path+"/investigations", evidence, util.TrustedDelegator, "jane", http.StatusOK, nil)
	call(http.MethodGet, episodePath+"?release=9.98&state=investigated&verdict=noise&backend=ingress", "", "", "", http.StatusOK, &list)
	require.Len(t, list.Episodes, 1)
	assert.Equal(t, id, list.Episodes[0].ID)
	var detail struct {
		disruptionepisodes.Detail
		Links disruptionscan.Links
	}
	call(http.MethodGet, path, "", "", "", http.StatusOK, &detail)
	require.Len(t, detail.Snapshots, 1)
	require.NotNil(t, detail.Snapshots[0].Evidence)
	assert.Equal(t, begin, detail.Snapshots[0].Evidence.Data.ReportDate)
	require.Len(t, detail.Investigations, 1)
	assert.Equal(t, "jane", detail.Investigations[0].Actor)
	assert.Equal(t, "chai-request-7", detail.Investigations[0].RequestID)
	assert.Empty(t, detail.Investigations[0].JiraLink)
	assert.JSONEq(t, `{"rows":[1,2]}`, string(detail.Investigations[0].Payload.Data))
	assert.Equal(t, path+"/investigations", detail.Links["record_investigation"])
	audits := func() []models.AuditLog {
		t.Helper()
		var entries []models.AuditLog
		require.NoError(t, database.DB.Where("table_name = ? AND row_id = ?", "disruption_episodes", id).Order("id").Find(&entries).Error)
		return entries
	}
	entries := audits()
	require.Len(t, entries, 1, "rejected investigations and daily opens do not write audit entries")
	assert.Equal(t, "jane", entries[0].User)
	assert.Equal(t, string(models.Update), entries[0].Operation)
	assert.Contains(t, string(entries[0].OldData), `"state": "open"`)
	assert.Contains(t, string(entries[0].NewData), `"state": "investigated"`)
	assert.Contains(t, string(entries[0].NewData), `"verdict": "noise"`)
	call(http.MethodPost, dismissedPath+"/investigations", evidence, "jane", "", http.StatusOK, nil)
	call(http.MethodPatch, dismissedPath, `{"state":"dismissed","jira_link":"TRT-3169"}`, "jane", "", http.StatusOK, nil)

	reports.latest = begin.AddDays(5)
	call(http.MethodGet, "/api/disruption/scan?as_of="+begin.String(), "", "", "", http.StatusOK, nil)
	require.NoError(t, store.Run(t.Context(), reports, "daily"))
	require.Equal(t, []civil.Date{begin, begin.AddDays(1), begin.AddDays(2), begin.AddDays(3), begin.AddDays(4), begin.AddDays(5)}, reports.read)
	applied, err := store.ApplyReport(t.Context(), reports.reports[begin], reports.EpisodeSettings(), "daily")
	require.NoError(t, err)
	assert.False(t, applied, "even a direct replay cannot rewrite processed dates")
	call(http.MethodGet, path, "", "", "", http.StatusOK, &detail)
	assert.Equal(t, disruptionepisodes.Investigated, detail.State)
	assert.Equal(t, 1, detail.RecoveryCount, "unavailable reports neither recover nor reset")
	require.Len(t, detail.Snapshots, 6)
	assert.Equal(t, begin.AddDays(5), detail.Snapshots[0].ReportDate)
	call(http.MethodPatch, path, `{"state":"investigated"}`, "jane", "", http.StatusOK, nil)
	dismissed, err := store.Get(t.Context(), dismissedID)
	require.NoError(t, err)
	assert.Equal(t, disruptionepisodes.Dismissed, dismissed.State)
	assert.Equal(t, 1, dismissed.RecoveryCount, "stale and unassessable reports do not count toward a dismissal's quiet streak")

	advance := func(offset int) {
		t.Helper()
		reports.latest = begin.AddDays(offset)
		previousReads := len(reports.read)
		require.NoError(t, store.Run(t.Context(), reports, "daily"))
		require.Equal(t, []civil.Date{reports.latest}, reports.read[previousReads:])
		detail.Detail = disruptionepisodes.Detail{}
		call(http.MethodGet, path, "", "", "", http.StatusOK, &detail)
	}
	advance(6)
	assert.Equal(t, disruptionepisodes.Recovered, detail.State)
	require.NotNil(t, detail.ClosedAt)
	assert.Equal(t, begin.AddDays(6).In(time.UTC), detail.ClosedAt.UTC())
	advance(7)
	assert.Equal(t, disruptionepisodes.Open, detail.State)
	assert.Nil(t, detail.ClosedAt)
	assert.Len(t, detail.Investigations, 1)
	spent, err := store.Get(t.Context(), dismissedID)
	require.NoError(t, err)
	assert.Equal(t, disruptionepisodes.Dismissed, spent.State)
	assert.Equal(t, dismissed.ClosedAt, spent.ClosedAt)
	assert.Equal(t, reports.EpisodeSettings().RecoveryReports, spent.RecoveryCount)
	assert.Equal(t, "noise", spent.Verdict)
	assert.Equal(t, "TRT-3169", spent.JiraLink)
	assert.Len(t, spent.Investigations, 1)
	require.Len(t, spent.Snapshots, 3)
	assert.Equal(t, begin.AddDays(6), spent.Snapshots[0].ReportDate)
	call(http.MethodGet, episodePath+"?release=9.98&state=open", "", "", "", http.StatusOK, &list)
	require.Len(t, list.Episodes, 2)
	assert.Equal(t, otherKey, list.Episodes[1].EpisodeKey)
	recurrent, err := store.Get(t.Context(), list.Episodes[1].ID)
	require.NoError(t, err)
	assert.NotEqual(t, dismissedID, recurrent.ID)
	assert.Equal(t, begin.AddDays(7).In(time.UTC), recurrent.OpenedAt.UTC())
	assert.Empty(t, recurrent.Verdict)
	assert.Empty(t, recurrent.JiraLink)
	assert.Empty(t, recurrent.Investigations)
	require.Len(t, recurrent.Snapshots, 1)
	assert.Equal(t, begin.AddDays(7), recurrent.Snapshots[0].ReportDate)
	type episodeResponse struct {
		disruptionepisodes.Episode
		Links disruptionscan.Links
	}
	var updated, persisted episodeResponse
	call(http.MethodPatch, path, fmt.Sprintf(`{"state":"fix_pending","recheck_after":%q,"jira_link":"TRT-3169"}`, begin.AddDays(9)), util.TrustedDelegator, "jane", http.StatusOK, &updated)
	assert.Equal(t, id, updated.ID)
	assert.Equal(t, disruptionepisodes.FixPending, updated.State)
	require.NotNil(t, updated.RecheckAfter)
	assert.Equal(t, begin.AddDays(9), *updated.RecheckAfter)
	assert.Equal(t, "TRT-3169", updated.JiraLink)
	assert.Equal(t, "jane", updated.UpdatedBy)
	assert.Equal(t, path, updated.Links["self"])
	call(http.MethodGet, path, "", "", "", http.StatusOK, &persisted)
	assert.Equal(t, persisted.Episode, updated.Episode)
	advance(8)
	assert.Equal(t, disruptionepisodes.FixPending, detail.State)
	require.NotNil(t, detail.RecheckAfter)
	assert.Equal(t, begin.AddDays(9), *detail.RecheckAfter)
	assert.Equal(t, "TRT-3169", detail.JiraLink)
	entries = audits()
	require.Len(t, entries, 3, "daily updates do not enter the user audit log")
	assert.Equal(t, "jane", entries[2].User)
	assert.Contains(t, string(entries[2].OldData), `"state": "open"`)
	assert.Contains(t, string(entries[2].NewData), `"state": "fix_pending"`)
	assert.Contains(t, string(entries[2].NewData), `"recheck_after": `)
	assert.Contains(t, string(entries[2].NewData), `"jira_link": "TRT-3169"`)
	advance(9)
	assert.Equal(t, disruptionepisodes.Open, detail.State)
	assert.Nil(t, detail.RecheckAfter)
	active, err := store.Active(t.Context())
	require.NoError(t, err)
	require.Len(t, active, 2)
	for offset := 10; offset <= 16; offset++ {
		advance(offset)
	}
	assert.Equal(t, disruptionepisodes.Recovered, detail.State, "the historical episode stays closed")
	assert.Equal(t, "noise", detail.Verdict)
	assert.Equal(t, "TRT-3169", detail.JiraLink)
	assert.Len(t, detail.Investigations, 1)
	require.NotNil(t, detail.ClosedAt)
	assert.Equal(t, begin.AddDays(11).In(time.UTC), detail.ClosedAt.UTC())
	beforeConflict := detail.Detail
	auditsBeforeConflict := audits()
	var conflict struct{ Message string }
	call(http.MethodPatch, path, `{"state":"open"}`, "jane", "", http.StatusBadRequest, &conflict)
	assert.Equal(t, "another episode for this series is already active", conflict.Message)
	var afterConflict disruptionepisodes.Detail
	call(http.MethodGet, path, "", "", "", http.StatusOK, &afterConflict)
	assert.Equal(t, beforeConflict, afterConflict)
	assert.Equal(t, auditsBeforeConflict, audits())
	list.Episodes = nil
	call(http.MethodGet, episodePath+"?release=9.98&backend=ingress&state=open", "", "", "", http.StatusOK, &list)
	require.Len(t, list.Episodes, 2)
	assert.NotEqual(t, id, list.Episodes[0].ID)
	historicalPath := path
	path = fmt.Sprintf("%s/%d", episodePath, list.Episodes[0].ID)
	detail.Detail = disruptionepisodes.Detail{}
	call(http.MethodGet, path, "", "", "", http.StatusOK, &detail)
	assert.Equal(t, key, detail.EpisodeKey)
	assert.Equal(t, begin.AddDays(16).In(time.UTC), detail.OpenedAt.UTC())
	assert.Empty(t, detail.Verdict)
	assert.Empty(t, detail.JiraLink)
	assert.Empty(t, detail.Investigations)
	require.Len(t, detail.Snapshots, 1)
	advance(17)
	advance(18)
	require.Equal(t, disruptionepisodes.Recovered, detail.State)
	call(http.MethodPatch, historicalPath, `{"state":"dismissed"}`, "jane", "", http.StatusOK, nil)
	advance(19)
	require.Equal(t, disruptionepisodes.Open, detail.State, "editing an older closure does not redirect a recurrence")
	call(http.MethodPatch, path, `{"state":"recovered"}`, "jane", "", http.StatusOK, nil)
	advance(20)
	assert.Equal(t, disruptionepisodes.Recovered, detail.State)
	require.Len(t, detail.Snapshots, 4)
	assert.Equal(t, begin.AddDays(19), detail.Snapshots[0].ReportDate)
	active, err = store.Active(t.Context())
	require.NoError(t, err)
	for _, episode := range active {
		assert.NotEqual(t, key, episode.EpisodeKey, "pre-closure evidence must not create a new episode")
	}
	call(http.MethodPatch, path, fmt.Sprintf(`{"state":"fix_pending","recheck_after":%q}`, begin.AddDays(22)), "jane", "", http.StatusOK, nil)
	reports.latest = civil.Date{}
	reports.graduated = sets.New(key.Release)
	previousReads := len(reports.read)
	require.NoError(t, store.Run(t.Context(), reports, "ga-reconciliation"))
	assert.Len(t, reports.read, previousReads)
	detail.Detail = disruptionepisodes.Detail{}
	call(http.MethodGet, path, "", "", "", http.StatusOK, &detail)
	assert.Equal(t, disruptionepisodes.Recovered, detail.State)
	assert.Equal(t, disruptionepisodes.ReleaseGA, detail.CloseReason)
	assert.Nil(t, detail.RecheckAfter)
	assert.Equal(t, "ga-reconciliation", detail.UpdatedBy)
	assert.NotNil(t, detail.ClosedAt)
	require.Len(t, detail.Snapshots, 4)
	assert.Equal(t, begin.AddDays(19), detail.Snapshots[0].ReportDate)
	advance(21)
	assert.Equal(t, disruptionepisodes.Recovered, detail.State)
	assert.Equal(t, disruptionepisodes.ReleaseGA, detail.CloseReason)
	active, err = store.Active(t.Context())
	require.NoError(t, err)
	assert.Empty(t, active)
}
