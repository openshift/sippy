package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/civil"
	"github.com/jackc/pgx/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/openshift/sippy/pkg/db"
	"github.com/openshift/sippy/pkg/db/models"
	"github.com/openshift/sippy/pkg/disruptionepisodes"
	"github.com/openshift/sippy/pkg/disruptionscan"
	"github.com/openshift/sippy/pkg/sippyserver"
	"github.com/openshift/sippy/test/e2e/util"
)

// episodePath is the public collection route under test.
const episodePath = "/api/disruption/episodes"

// disruptionEpisodesEnabled reports whether the running e2e server opted in to episode routes.
func disruptionEpisodesEnabled(t *testing.T) bool {
	t.Helper()
	var capabilities []string
	require.NoError(t, util.SippyGet("/api/capabilities", &capabilities))
	return slices.Contains(capabilities, sippyserver.DisruptionEpisodesCapability)
}

// TestDisruptionEpisodesRequireCapability verifies episode routes are disabled on a public server.
func TestDisruptionEpisodesRequireCapability(t *testing.T) {
	if disruptionEpisodesEnabled(t) {
		t.Skip("the e2e server opted in to episode routes")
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

// TestSeededDisruptionEpisodeEndpoints follows episode links and verifies mutations persist in PostgreSQL.
func TestSeededDisruptionEpisodeEndpoints(t *testing.T) {
	if !disruptionEpisodesEnabled(t) {
		t.Skip("the e2e server did not opt in to episode routes")
	}
	database := util.CreateE2EPostgresConnection(t).DB
	type episodeRecord struct {
		disruptionepisodes.Episode
		Links disruptionscan.Links `json:"links"`
	}
	type episodePage struct {
		Episodes []episodeRecord
		Links    disruptionscan.Links
	}
	getPage := func(path string) episodePage {
		t.Helper()
		require.NotEmpty(t, path)
		var page episodePage
		require.NoError(t, util.SippyGet(path, &page))
		return page
	}
	page := getPage(episodePath + "?release=4.22&limit=1")
	require.Len(t, page.Episodes, 1)
	target := page.Episodes[0]
	require.Equal(t, "kube-api-new-connections", target.BackendName)
	require.Equal(t, disruptionepisodes.Open, target.State)
	assert.Equal(t, "aws", target.Platform)
	require.Len(t, target.Latest.Data.Deltas, 1)
	assert.Equal(t, 18.0, target.Latest.Data.Deltas[0].Delta.P95)
	assert.Equal(t, disruptionScanEnabled(t), page.Links["scan"] != "")
	page = getPage(page.Links["next"])
	require.Len(t, page.Episodes, 1)
	assert.Equal(t, disruptionepisodes.Filed, page.Episodes[0].State)
	var filed disruptionepisodes.Detail
	require.NoError(t, util.SippyGet(page.Episodes[0].Links["self"], &filed))
	require.Len(t, filed.Investigations, 1)
	assert.Equal(t, "seed-oauth-azure-01", filed.Investigations[0].RequestID)
	page = getPage(page.Links["next"])
	require.Len(t, page.Episodes, 1)
	assert.NotContains(t, page.Links, "next")
	assert.Equal(t, disruptionepisodes.Recovered, page.Episodes[0].State)
	var recovered disruptionepisodes.Detail
	require.NoError(t, util.SippyGet(page.Episodes[0].Links["self"], &recovered))
	require.Len(t, recovered.Snapshots, 4)
	assert.Equal(t, disruptionepisodes.Recovery, recovered.CloseReason)

	var original disruptionepisodes.Episode
	require.NoError(t, database.First(&original, target.ID).Error)
	const actor = "episode-e2e"
	const requestID = "e2e-api-disruption-01"
	t.Cleanup(func() {
		assert.NoError(t, database.Where("episode_id = ? AND actor = ? AND request_id = ?", target.ID, actor, requestID).
			Delete(&disruptionepisodes.Investigation{}).Error)
		assert.NoError(t, database.Where(`table_name = ? AND row_id = ? AND "user" = ?`, "disruption_episodes", target.ID, actor).
			Delete(&models.AuditLog{}).Error)
		assert.NoError(t, database.Session(&gorm.Session{SkipHooks: true}).Save(&original).Error)
	})
	headers := map[string]string{util.ForwardedUserHeader: util.TrustedDelegator, util.ActingForHeader: actor}
	input := disruptionepisodes.InvestigationInput{
		Verdict: "regression", Summary: "Confirmed elevated API server disruption during AWS upgrades.",
		RequestID: requestID, Payload: json.RawMessage(`{"p95_delta_seconds":18}`),
	}
	require.NotEmpty(t, target.Links["record_investigation"])
	status, body, err := util.SippyRequestWithHeaders(http.MethodPost, target.Links["record_investigation"], headers, input)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status, string(body))
	var posted struct {
		disruptionepisodes.Investigation
		Links disruptionscan.Links
	}
	require.NoError(t, json.Unmarshal(body, &posted))
	assert.Equal(t, actor, posted.Actor)
	assert.Equal(t, target.Links["self"], posted.Links["episode"])

	state := disruptionepisodes.FixPending
	recheck := target.Latest.Data.ReportDate.AddDays(2)
	require.NotEmpty(t, target.Links["update"])
	status, body, err = util.SippyRequestWithHeaders(http.MethodPatch, target.Links["update"], headers,
		disruptionepisodes.UpdateInput{State: &state, RecheckAfter: &recheck})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status, string(body))
	var updated episodeRecord
	require.NoError(t, json.Unmarshal(body, &updated))
	assert.Equal(t, state, updated.State)
	assert.Equal(t, &recheck, updated.RecheckAfter)
	var detail disruptionepisodes.Detail
	require.NoError(t, util.SippyGet(updated.Links["self"], &detail))
	assert.Equal(t, updated.Episode, detail.Episode)
	require.Len(t, detail.Investigations, 1)
	assert.Equal(t, posted.ID, detail.Investigations[0].ID)
	assert.Equal(t, requestID, detail.Investigations[0].RequestID)
}

// TestDisruptionEpisodesReconcileAfterConcurrentClosure checks that report selection sees a manual closure committed while reconciliation waits.
func TestDisruptionEpisodesReconcileAfterConcurrentClosure(t *testing.T) {
	database := isolatedEpisodeDatabase(t)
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

// episodeReports supplies deterministic report dates for PostgreSQL store tests.
type episodeReports struct {
	latest     civil.Date
	graduated  sets.Set[string]
	reports    map[civil.Date]disruptionscan.EpisodeReport
	read       []civil.Date
	onEvaluate func(context.Context) error
}

// EpisodeSettings supplies short thresholds so the fixture can exercise the full lifecycle.
func (source *episodeReports) EpisodeSettings() disruptionscan.EpisodeConfig {
	return disruptionscan.EpisodeConfig{RecoveryReports: 2, ReopenWindowDays: 5, ReopenDeltaSeconds: 5, ReopenSeverityDelta: 1}
}

// EpisodeScans records the actual order of date evaluation, independent of the store checkpoint.
func (source *episodeReports) EpisodeScans(context.Context) (disruptionscan.EpisodeScanPlan, error) {
	return disruptionscan.EpisodeScanPlan{
		Latest: source.latest, Graduated: source.graduated,
		Evaluate: func(ctx context.Context, date civil.Date) (disruptionscan.EpisodeReport, error) {
			source.read = append(source.read, date)
			if source.onEvaluate != nil {
				if err := source.onEvaluate(ctx); err != nil {
					return disruptionscan.EpisodeReport{}, err
				}
			}
			return source.reports[date], nil
		},
	}, nil
}

// isolatedEpisodeDatabase migrates a fresh database so store tests use the full Sippy schema without seeded checkpoints.
// Cleanup terminates any connections still held by the migration driver.
func isolatedEpisodeDatabase(t *testing.T) *gorm.DB {
	t.Helper()
	base := util.CreateE2EPostgresConnection(t).DB
	basePool, err := base.DB()
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, basePool.Close()) })

	dsn, err := url.Parse(os.Getenv("SIPPY_E2E_DSN"))
	require.True(t, err == nil, "could not parse e2e PostgreSQL URL")
	require.Contains(t, []string{"postgres", "postgresql"}, dsn.Scheme, "e2e PostgreSQL DSN must be a URL")
	databaseName := fmt.Sprintf("episode_e2e_%d", time.Now().UnixNano())
	identifier := pgx.Identifier{databaseName}.Sanitize()
	require.NoError(t, base.Exec("CREATE DATABASE "+identifier+" TEMPLATE template0").Error)
	t.Cleanup(func() {
		assert.NoError(t, base.Exec("DROP DATABASE "+identifier+" WITH (FORCE)").Error)
	})

	dsn.Path = "/" + databaseName
	params := dsn.Query()
	params.Del("dbname")
	params.Del("database")
	dsn.RawQuery = params.Encode()
	database, err := db.New(dsn.String(), logger.Warn)
	require.NoError(t, err)
	pool, err := database.DB.DB()
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, pool.Close()) })
	require.NoError(t, database.UpdateSchema(nil))
	return database.DB
}

// TestDisruptionEpisodeReprocess verifies ordered replay and protects checkpoints with effects.
func TestDisruptionEpisodeReprocess(t *testing.T) {
	database := isolatedEpisodeDatabase(t)
	store := disruptionepisodes.NewStore(database)
	ctx := t.Context()
	begin := civil.DateOf(time.Now().UTC()).AddDays(-30)
	from, latest := begin.AddDays(1), begin.AddDays(3)
	reports := &episodeReports{latest: begin, reports: map[civil.Date]disruptionscan.EpisodeReport{}}
	report := func(date civil.Date, severity float64) disruptionscan.EpisodeReport {
		result := disruptionscan.EpisodeReport{Scan: disruptionscan.Scan{
			Provenance: disruptionscan.Provenance{ReportDate: &date, GeneratedAt: date.In(time.UTC)},
			Status:     disruptionscan.StatusIncomplete,
			Releases:   []disruptionscan.Release{{Release: "5.1", Freshness: disruptionscan.Freshness{State: disruptionscan.FreshnessIncomplete}}},
		}}
		if severity > 0 {
			result.Scan.Status = disruptionscan.StatusQualifying
			result.Scan.Releases[0].Freshness.State = disruptionscan.FreshnessFresh
			result.Scan.Series = []disruptionscan.Series{{Release: "5.1", SeriesKey: disruptionscan.SeriesKey{BackendName: "ingress"}, ReportDate: date, Severity: severity}}
		}
		return result
	}
	for date := begin; !date.After(latest); date = date.AddDays(1) {
		reports.reports[date] = report(date, 0)
	}
	type checkpointRecord struct {
		ReportDate  civil.Date
		ProcessedAt time.Time
		Source      string
		Actor       string
	}
	checkpoints := func() []checkpointRecord {
		t.Helper()
		var rows []checkpointRecord
		require.NoError(t, database.Table("disruption_scan_runs").Order("report_date").Find(&rows).Error)
		return rows
	}
	listEpisodes := func() []disruptionepisodes.Episode {
		t.Helper()
		items, err := store.List(ctx, disruptionepisodes.Filters{Limit: 10})
		require.NoError(t, err)
		return items
	}
	require.NoError(t, store.Run(ctx, reports, "daily"))
	reports.latest = latest
	require.NoError(t, store.Run(ctx, reports, "daily"))
	initial := checkpoints()
	require.Len(t, initial, 4)
	require.Empty(t, listEpisodes())
	reports.read = nil
	reports.reports[from] = report(from, 5)
	delete(reports.reports, from.AddDays(1))
	require.ErrorContains(t, store.Reprocess(ctx, reports, from, "operator"), "did not evaluate requested report")
	assert.Equal(t, initial, checkpoints(), "failed replay must retain all previous checkpoints")
	require.Empty(t, listEpisodes(), "failed replay must also roll back episodes")

	reports.reports[from.AddDays(1)] = report(from.AddDays(1), 7)
	reports.read = nil
	require.NoError(t, store.Run(ctx, reports, "daily"))
	assert.Empty(t, reports.read, "regenerated reports do not affect an ordinary rerun")
	require.NoError(t, store.Reprocess(ctx, reports, from, "operator"))
	assert.Equal(t, []civil.Date{from, from.AddDays(1), latest}, reports.read)
	committed := checkpoints()
	require.Len(t, committed, 4)
	assert.Equal(t, initial[0], committed[0])
	for _, checkpoint := range committed[1:] {
		assert.Equal(t, "reprocess", checkpoint.Source)
		assert.Equal(t, "operator", checkpoint.Actor)
	}
	episodes := listEpisodes()
	require.Len(t, episodes, 1)
	assert.Equal(t, from.In(time.UTC), episodes[0].OpenedAt.UTC())
	assert.Equal(t, float64(7), episodes[0].LatestSeverity)
	detail, err := store.Get(ctx, episodes[0].ID)
	require.NoError(t, err)
	require.Len(t, detail.Snapshots, 3)
	assert.Equal(t, latest, detail.Snapshots[0].ReportDate)
	assert.Equal(t, "unavailable", fmt.Sprint(detail.Snapshots[0].Observation))

	for _, start := range []civil.Date{begin, latest} {
		reports.read = nil
		require.ErrorContains(t, store.Reprocess(ctx, reports, start, "operator"), "wrote episode snapshots or changes")
		assert.Empty(t, reports.read)
		assert.Equal(t, committed, checkpoints())
		unchanged, err := store.Get(ctx, episodes[0].ID)
		require.NoError(t, err)
		assert.Equal(t, detail, unchanged)
	}
}

// TestDisruptionEpisodeReprocessProtectsUnsnappedWrites checks replay against episode state changed outside a report.
func TestDisruptionEpisodeReprocessProtectsUnsnappedWrites(t *testing.T) {
	for _, test := range []struct {
		name           string
		closeReason    disruptionepisodes.CloseReason
		duringEvaluate bool
	}{
		{"prior dismissal", disruptionepisodes.Dismissal, false},
		{"prior GA closure", disruptionepisodes.ReleaseGA, false},
		{"dismissal while loading replay reports", disruptionepisodes.Dismissal, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			database := isolatedEpisodeDatabase(t)
			store := disruptionepisodes.NewStore(database)
			ctx := t.Context()
			from := civil.DateOf(time.Now().UTC()).AddDays(-1)
			before := from.AddDays(-1).In(time.UTC)
			report := disruptionscan.EpisodeReport{Scan: disruptionscan.Scan{
				Provenance: disruptionscan.Provenance{ReportDate: &from, GeneratedAt: from.In(time.UTC)},
				Status:     disruptionscan.StatusIncomplete,
			}}
			reports := &episodeReports{latest: from, reports: map[civil.Date]disruptionscan.EpisodeReport{from: report}}
			require.NoError(t, store.Run(ctx, reports, "daily"))
			key := disruptionscan.EpisodeKey{Release: "5.1", SeriesKey: disruptionscan.SeriesKey{BackendName: "ingress"}}
			episode := disruptionepisodes.Episode{
				EpisodeKey: key, State: disruptionepisodes.Open, OpenedAt: before, UpdatedAt: before, UpdatedBy: "daily",
			}
			episode.Latest.Data = disruptionscan.Series{Release: key.Release, SeriesKey: key.SeriesKey, ReportDate: civil.DateOf(before), Severity: 1}
			episode.LatestSeverity = episode.Latest.Data.Severity
			require.NoError(t, database.Create(&episode).Error)
			closeEpisode := func(ctx context.Context) error {
				if test.closeReason == disruptionepisodes.Dismissal {
					dismissed := disruptionepisodes.Dismissed
					_, err := store.Update(ctx, episode.ID, disruptionepisodes.UpdateInput{State: &dismissed}, "operator")
					return err
				}
				return store.Run(ctx, &episodeReports{graduated: sets.New(key.Release)}, "daily")
			}
			if test.duringEvaluate {
				reports.onEvaluate = func(ctx context.Context) error {
					ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
					defer cancel()
					return closeEpisode(ctx)
				}
			} else {
				require.NoError(t, closeEpisode(ctx))
			}

			report.Scan.Status = disruptionscan.StatusQualifying
			report.Scan.Releases = []disruptionscan.Release{{Release: key.Release, Freshness: disruptionscan.Freshness{State: disruptionscan.FreshnessFresh}}}
			report.Scan.Series = []disruptionscan.Series{{Release: key.Release, SeriesKey: key.SeriesKey, ReportDate: from, Severity: 10}}
			reports.reports[from] = report
			reports.read = nil
			require.ErrorContains(t, store.Reprocess(ctx, reports, from, "operator"), "updated on or after replay start")
			if test.duringEvaluate {
				assert.Equal(t, []civil.Date{from}, reports.read)
			} else {
				assert.Empty(t, reports.read)
			}
			var source string
			require.NoError(t, database.Table("disruption_scan_runs").Select("source").Where("report_date = ?", from).Row().Scan(&source))
			assert.Equal(t, "daily", source)
			unchanged, err := store.Get(ctx, episode.ID)
			require.NoError(t, err)
			assert.Equal(t, test.closeReason, unchanged.CloseReason)
			assert.Equal(t, episode.LatestSeverity, unchanged.LatestSeverity)
			assert.Empty(t, unchanged.Snapshots)
		})
	}
}

// TestDisruptionEpisodeStoreRoundTrip verifies lifecycle reconciliation and manual changes against PostgreSQL.
func TestDisruptionEpisodeStoreRoundTrip(t *testing.T) {
	database := isolatedEpisodeDatabase(t)
	store := disruptionepisodes.NewStore(database)
	ctx := t.Context()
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
	list := func(filters disruptionepisodes.Filters) []disruptionepisodes.Episode {
		t.Helper()
		episodes, err := store.List(ctx, filters)
		require.NoError(t, err)
		return episodes
	}
	get := func(id uint64) disruptionepisodes.Detail {
		t.Helper()
		detail, err := store.Get(ctx, id)
		require.NoError(t, err)
		return detail
	}
	update := func(id uint64, state disruptionepisodes.State, recheckAfter *civil.Date, jiraLink *string) disruptionepisodes.Episode {
		t.Helper()
		episode, err := store.Update(ctx, id, disruptionepisodes.UpdateInput{State: &state, RecheckAfter: recheckAfter, JiraLink: jiraLink}, "jane")
		require.NoError(t, err)
		return episode
	}

	require.NoError(t, store.Run(ctx, reports, "daily"))
	require.NoError(t, store.Run(ctx, reports, "daily"))
	require.Equal(t, []civil.Date{begin}, reports.read, "processed dates do not get evaluated again")
	page := disruptionepisodes.Filters{Release: key.Release, Backend: key.BackendName, State: disruptionepisodes.Open, Limit: 1, NeedsInvestigation: true}
	episodes := list(page)
	require.Len(t, episodes, 1)
	assert.Equal(t, key, episodes[0].EpisodeKey)
	require.Len(t, episodes[0].Latest.Data.Matches, 1)
	assert.Equal(t, 5.0, episodes[0].Latest.Data.Matches[0].DeltaSeconds)
	id := episodes[0].ID
	page.Offset = 1
	episodes = list(page)
	require.Len(t, episodes, 1)
	assert.Equal(t, otherKey, episodes[0].EpisodeKey)
	dismissedID := episodes[0].ID
	var invalid disruptionepisodes.InvalidInput
	fixPending := disruptionepisodes.FixPending
	_, err := store.Update(ctx, id, disruptionepisodes.UpdateInput{State: &fixPending}, "jane")
	require.ErrorAs(t, err, &invalid)

	for _, input := range []disruptionepisodes.InvestigationInput{
		{Verdict: "noise", Summary: "Checked history", Payload: json.RawMessage(`"\u0000"`)},
		{Verdict: "noise", Summary: "Checked history", Payload: json.RawMessage(`"\ud800"`)},
		{Verdict: "noise", Summary: "Checked history", Payload: json.RawMessage(`1e1000000`)},
		{Verdict: "noise\x00", Summary: "Checked history", Payload: json.RawMessage(`{}`)},
		{Verdict: "noise", Summary: "Checked\x00 history", Payload: json.RawMessage(`{}`)},
		{Verdict: "noise", Summary: "Checked history", RequestID: "run\x00id", Payload: json.RawMessage(`{}`)},
	} {
		_, err := store.RecordInvestigation(ctx, id, input, "jane")
		require.ErrorAs(t, err, &invalid)
	}
	unchanged := get(id)
	assert.Equal(t, disruptionepisodes.Open, unchanged.State)
	assert.Empty(t, unchanged.Investigations)
	evidence := disruptionepisodes.InvestigationInput{
		Verdict: "noise", Summary: "Checked history", RequestID: "chai-request-7", Payload: json.RawMessage(`{"rows":[1,2]}`),
	}
	_, err = store.RecordInvestigation(ctx, id, evidence, "jane")
	require.NoError(t, err)
	episodes = list(disruptionepisodes.Filters{Release: key.Release, State: disruptionepisodes.Investigated, Verdict: "noise", Backend: key.BackendName, Limit: 10})
	require.Len(t, episodes, 1)
	assert.Equal(t, id, episodes[0].ID)
	detail := get(id)
	require.Len(t, detail.Snapshots, 1)
	require.NotNil(t, detail.Snapshots[0].Evidence)
	assert.Equal(t, begin, detail.Snapshots[0].Evidence.Data.ReportDate)
	require.Len(t, detail.Investigations, 1)
	assert.Equal(t, "jane", detail.Investigations[0].Actor)
	assert.Equal(t, "chai-request-7", detail.Investigations[0].RequestID)
	assert.Empty(t, detail.Investigations[0].JiraLink)
	assert.JSONEq(t, `{"rows":[1,2]}`, string(detail.Investigations[0].Payload.Data))
	audits := func() []models.AuditLog {
		t.Helper()
		var entries []models.AuditLog
		require.NoError(t, database.Where("table_name = ? AND row_id = ?", "disruption_episodes", id).Order("id").Find(&entries).Error)
		return entries
	}
	entries := audits()
	require.Len(t, entries, 1, "rejected investigations and daily opens do not write audit entries")
	assert.Equal(t, "jane", entries[0].User)
	assert.Equal(t, string(models.Update), entries[0].Operation)
	assert.Contains(t, string(entries[0].OldData), `"state": "open"`)
	assert.Contains(t, string(entries[0].NewData), `"state": "investigated"`)
	assert.Contains(t, string(entries[0].NewData), `"verdict": "noise"`)
	_, err = store.RecordInvestigation(ctx, dismissedID, evidence, "jane")
	require.NoError(t, err)
	jiraLink := "TRT-3169"
	update(dismissedID, disruptionepisodes.Dismissed, nil, &jiraLink)

	reports.latest = begin.AddDays(5)
	require.NoError(t, store.Run(ctx, reports, "daily"))
	require.Equal(t, []civil.Date{begin, begin.AddDays(1), begin.AddDays(2), begin.AddDays(3), begin.AddDays(4), begin.AddDays(5)}, reports.read)
	applied, err := store.ApplyReport(ctx, reports.reports[begin], reports.EpisodeSettings(), "daily")
	require.NoError(t, err)
	assert.False(t, applied, "even a direct replay cannot rewrite processed dates")
	detail = get(id)
	assert.Equal(t, disruptionepisodes.Investigated, detail.State)
	assert.Equal(t, 1, detail.RecoveryCount, "unavailable reports neither recover nor reset")
	require.Len(t, detail.Snapshots, 6)
	assert.Equal(t, begin.AddDays(5), detail.Snapshots[0].ReportDate)
	update(id, disruptionepisodes.Investigated, nil, nil)
	dismissed := get(dismissedID)
	assert.Equal(t, disruptionepisodes.Dismissed, dismissed.State)
	assert.Equal(t, 1, dismissed.RecoveryCount, "stale and unassessable reports do not count toward a dismissal's quiet streak")

	currentID := id
	advance := func(offset int) {
		t.Helper()
		reports.latest = begin.AddDays(offset)
		previousReads := len(reports.read)
		require.NoError(t, store.Run(ctx, reports, "daily"))
		require.Equal(t, []civil.Date{reports.latest}, reports.read[previousReads:])
		detail = get(currentID)
	}
	advance(6)
	assert.Equal(t, disruptionepisodes.Recovered, detail.State)
	require.NotNil(t, detail.ClosedAt)
	assert.Equal(t, begin.AddDays(6).In(time.UTC), detail.ClosedAt.UTC())
	advance(7)
	assert.Equal(t, disruptionepisodes.Open, detail.State)
	assert.Nil(t, detail.ClosedAt)
	assert.Len(t, detail.Investigations, 1)
	spent := get(dismissedID)
	assert.Equal(t, disruptionepisodes.Dismissed, spent.State)
	assert.Equal(t, dismissed.ClosedAt, spent.ClosedAt)
	assert.Equal(t, reports.EpisodeSettings().RecoveryReports, spent.RecoveryCount)
	assert.Equal(t, "noise", spent.Verdict)
	assert.Equal(t, "TRT-3169", spent.JiraLink)
	assert.Len(t, spent.Investigations, 1)
	require.Len(t, spent.Snapshots, 3)
	assert.Equal(t, begin.AddDays(6), spent.Snapshots[0].ReportDate)
	openFilter := disruptionepisodes.Filters{Release: key.Release, State: disruptionepisodes.Open, Backend: key.BackendName, Limit: 10}
	episodes = list(openFilter)
	require.Len(t, episodes, 2)
	assert.Equal(t, otherKey, episodes[1].EpisodeKey)
	recurrent := get(episodes[1].ID)
	assert.NotEqual(t, dismissedID, recurrent.ID)
	assert.Equal(t, begin.AddDays(7).In(time.UTC), recurrent.OpenedAt.UTC())
	assert.Empty(t, recurrent.Verdict)
	assert.Empty(t, recurrent.JiraLink)
	assert.Empty(t, recurrent.Investigations)
	require.Len(t, recurrent.Snapshots, 1)
	assert.Equal(t, begin.AddDays(7), recurrent.Snapshots[0].ReportDate)
	recheck := begin.AddDays(9)
	updated := update(id, disruptionepisodes.FixPending, &recheck, &jiraLink)
	assert.Equal(t, id, updated.ID)
	assert.Equal(t, disruptionepisodes.FixPending, updated.State)
	require.NotNil(t, updated.RecheckAfter)
	assert.Equal(t, begin.AddDays(9), *updated.RecheckAfter)
	assert.Equal(t, "TRT-3169", updated.JiraLink)
	assert.Equal(t, "jane", updated.UpdatedBy)
	assert.Equal(t, get(id).Episode, updated)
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
	active, err := store.Active(ctx)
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
	beforeConflict := detail
	auditsBeforeConflict := audits()
	open := disruptionepisodes.Open
	_, err = store.Update(ctx, id, disruptionepisodes.UpdateInput{State: &open}, "jane")
	require.ErrorAs(t, err, &invalid)
	assert.EqualError(t, invalid, "another episode for this series is already active")
	assert.Equal(t, beforeConflict, get(id))
	assert.Equal(t, auditsBeforeConflict, audits())
	episodes = list(openFilter)
	require.Len(t, episodes, 2)
	currentID = episodes[0].ID
	assert.NotEqual(t, id, currentID)
	detail = get(currentID)
	assert.Equal(t, key, detail.EpisodeKey)
	assert.Equal(t, begin.AddDays(16).In(time.UTC), detail.OpenedAt.UTC())
	assert.Empty(t, detail.Verdict)
	assert.Empty(t, detail.JiraLink)
	assert.Empty(t, detail.Investigations)
	require.Len(t, detail.Snapshots, 1)
	advance(17)
	advance(18)
	require.Equal(t, disruptionepisodes.Recovered, detail.State)
	update(id, disruptionepisodes.Dismissed, nil, nil)
	advance(19)
	require.Equal(t, disruptionepisodes.Open, detail.State, "editing an older closure does not redirect a recurrence")
	update(currentID, disruptionepisodes.Recovered, nil, nil)
	advance(20)
	assert.Equal(t, disruptionepisodes.Recovered, detail.State)
	require.Len(t, detail.Snapshots, 4)
	assert.Equal(t, begin.AddDays(19), detail.Snapshots[0].ReportDate)
	active, err = store.Active(ctx)
	require.NoError(t, err)
	for _, episode := range active {
		assert.NotEqual(t, key, episode.EpisodeKey, "pre-closure evidence must not create a new episode")
	}
	gaRecheck := begin.AddDays(22)
	update(currentID, disruptionepisodes.FixPending, &gaRecheck, nil)
	reports.latest = civil.Date{}
	reports.graduated = sets.New(key.Release)
	previousReads := len(reports.read)
	require.NoError(t, store.Run(ctx, reports, "ga-reconciliation"))
	assert.Len(t, reports.read, previousReads)
	detail = get(currentID)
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
	active, err = store.Active(ctx)
	require.NoError(t, err)
	assert.Empty(t, active)
}
