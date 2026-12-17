package sippyserver

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"cloud.google.com/go/storage"
	"github.com/gorilla/handlers"
	"github.com/gorilla/mux"
	"github.com/openshift/sippy/pkg/api/componentreadiness/dataprovider"
	"github.com/openshift/sippy/pkg/api/componentreadiness/utils"
	"github.com/openshift/sippy/pkg/api/jobartifacts"
	"github.com/openshift/sippy/pkg/apis/api/componentreport"
	"github.com/openshift/sippy/pkg/apis/api/componentreport/crview"
	"github.com/openshift/sippy/pkg/apis/api/componentreport/reqopts"
	"github.com/openshift/sippy/pkg/bigquery/bqlabel"
	"github.com/pkg/errors"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/push"
	log "github.com/sirupsen/logrus"
	metrics "github.com/slok/go-http-metrics/metrics/prometheus"
	"github.com/slok/go-http-metrics/middleware"
	middlewarestd "github.com/slok/go-http-metrics/middleware/std"
	"gorm.io/gorm"

	v1 "github.com/openshift/sippy/pkg/apis/config/v1"

	"github.com/andygrunwald/go-jira"

	"cloud.google.com/go/civil"
	"github.com/openshift/sippy/pkg/api"
	"github.com/openshift/sippy/pkg/api/componentreadiness"
	"github.com/openshift/sippy/pkg/api/featuregatepromotion"
	"github.com/openshift/sippy/pkg/api/jobrunevents"
	"github.com/openshift/sippy/pkg/api/jobrunintervals"
	apitype "github.com/openshift/sippy/pkg/apis/api"
	"github.com/openshift/sippy/pkg/apis/cache"
	sippyv1 "github.com/openshift/sippy/pkg/apis/sippy/v1"
	sippybq "github.com/openshift/sippy/pkg/bigquery"
	"github.com/openshift/sippy/pkg/db"
	"github.com/openshift/sippy/pkg/db/cumulativesummary"
	"github.com/openshift/sippy/pkg/db/dailysummary"
	"github.com/openshift/sippy/pkg/db/models"
	"github.com/openshift/sippy/pkg/db/query"
	"github.com/openshift/sippy/pkg/filter"
	"github.com/openshift/sippy/pkg/sippyserver/workqueue/symptomre"
	"github.com/openshift/sippy/pkg/synthetictests"
	"github.com/openshift/sippy/pkg/testidentification"
	"github.com/openshift/sippy/pkg/util"
	"github.com/openshift/sippy/pkg/util/param"
)

// Mode defines the server mode of operation, OpenShift or upstream Kubernetes.
type Mode string

const (
	ModeOpenShift  Mode = "openshift"
	ModeKubernetes Mode = "kube"
)

func NewServer(
	mode Mode,
	listenAddr string,
	corsAllowedOrigin string,
	syntheticTestManager synthetictests.SyntheticTestManager,
	variantManager testidentification.VariantManager,
	sippyNG fs.FS,
	static fs.FS,
	dbClient *db.DB,
	gcsClient *storage.Client,
	gcsBucket string,
	bigQueryClient *sippybq.Client,
	crDataProvider dataprovider.DataProvider,
	pinnedDateTime *time.Time,
	cacheClient cache.Cache,
	crTimeRoundingFactor time.Duration,
	crTimeRoundingOffset time.Duration,
	views *apitype.SippyViews,
	config *v1.SippyConfig,
	enableWriteEndpoints bool,
	jiraClient *jira.Client,
	// trustedDelegators are the exact authenticated principals allowed to act for another user
	// through the X-Acting-For header; empty enables no delegation.
	trustedDelegators []string,
) *Server {

	server := &Server{
		mode:                 mode,
		listenAddr:           listenAddr,
		corsAllowedOrigin:    corsAllowedOrigin,
		syntheticTestManager: syntheticTestManager,
		variantManager:       variantManager,
		jobartifactsManager:  jobartifacts.NewManager(context.Background()),
		sippyNG:              sippyNG,
		static:               static,
		db:                   dbClient,
		bigQueryClient:       bigQueryClient,
		crDataProvider:       crDataProvider,
		pinnedDateTime:       pinnedDateTime,
		gcsClient:            gcsClient,
		gcsBucket:            gcsBucket,
		cache:                cacheClient,
		crTimeRoundingFactor: crTimeRoundingFactor,
		crTimeRoundingOffset: crTimeRoundingOffset,
		views:                views,
		config:               config,
		enableWriteAPIs:      enableWriteEndpoints,
		jiraClient:           jiraClient,
		delegation:           newDelegationResolver(trustedDelegators),
	}
	if len(trustedDelegators) > 0 {
		log.WithField("count", len(trustedDelegators)).Info("trusted delegators configured")
	}

	if crDataProvider != nil {
		go func() {
			_, errs := componentreadiness.GetComponentTestVariants(context.Background(), server.crDataProvider)
			if len(errs) > 0 {
				log.WithField("errors", errs).Warn("errors during component test variants prefetch")
			}
		}()
	}

	return server
}

var matViewRefreshMetric = promauto.NewHistogramVec(prometheus.HistogramOpts{
	Name:    "sippy_matview_refresh_millis",
	Help:    "Milliseconds to refresh our postgresql materialized views",
	Buckets: []float64{10, 100, 200, 500, 1000, 5000, 10000, 30000, 60000, 300000},
}, []string{"view"})

var allMatViewsRefreshMetric = promauto.NewHistogram(prometheus.HistogramOpts{
	Name:    "sippy_all_matviews_refresh_millis",
	Help:    "Milliseconds to refresh our postgresql materialized views",
	Buckets: []float64{5000, 10000, 30000, 60000, 300000, 600000, 1200000, 1800000, 2400000, 3000000, 3600000},
})

var matViewUniqueNumberOfTests = promauto.NewGaugeVec(prometheus.GaugeOpts{
	Name: "sippy_matviews_unique_number_of_tests",
	Help: "Total number of tests based on lookback days",
}, []string{"lookback_days"})

var matViewUniqueNumberOfJobRuns = promauto.NewGaugeVec(prometheus.GaugeOpts{
	Name: "sippy_matviews_unique_number_of_job_runs",
	Help: "Total number of job runs based on lookback days",
}, []string{"lookback_days"})

type Server struct {
	mode                   Mode
	listenAddr             string
	corsAllowedOrigin      string
	syntheticTestManager   synthetictests.SyntheticTestManager
	variantManager         testidentification.VariantManager
	jobartifactsManager    *jobartifacts.Manager
	sippyNG                fs.FS
	static                 fs.FS
	httpServer             *http.Server
	db                     *db.DB
	bigQueryClient         *sippybq.Client
	crDataProvider         dataprovider.DataProvider
	pinnedDateTime         *time.Time
	gcsClient              *storage.Client
	gcsBucket              string
	cache                  cache.Cache
	crTimeRoundingFactor   time.Duration
	crTimeRoundingOffset   time.Duration
	capabilities           []string
	views                  *apitype.SippyViews
	config                 *v1.SippyConfig
	enableWriteAPIs        bool
	jiraClient             *jira.Client
	rateLimiters           map[string]*rateLimiter
	symptomReSubmitter     *symptomre.Submitter
	symptomReStatusQuerier *symptomre.StatusQuerier
	symptomReCanceller     *symptomre.BatchCanceller
	delegation             delegationResolver
	disruptionScanner      disruptionScanRunner
}

// SetSymptomReEvaluation wires the async symptom re-evaluation submitter,
// status querier, and batch canceller. Called during server setup when River
// is available.
func (s *Server) SetSymptomReEvaluation(submitter *symptomre.Submitter, querier *symptomre.StatusQuerier, canceller *symptomre.BatchCanceller) {
	s.symptomReSubmitter = submitter
	s.symptomReStatusQuerier = querier
	s.symptomReCanceller = canceller
}

// getReleases returns release data via the configured data provider.
func (s *Server) getReleases(ctx context.Context) ([]sippyv1.Release, error) {
	if s.crDataProvider != nil {
		return s.crDataProvider.QueryReleases(ctx)
	}
	return nil, fmt.Errorf("no data source available for releases")
}

// regressionLinkConfig gathers the configuration used to add test_details links to regressions
// embedded in triage responses. Links are a convenience on those responses, so a release lookup
// failure is logged once and returns nil, which skips the links rather than failing the triage
// request or logging an error for every GA-based regression and view pair.
func (s *Server) regressionLinkConfig(ctx context.Context) *componentreadiness.RegressionLinkConfig {
	releases, err := s.getReleases(ctx)
	if err != nil {
		log.WithError(err).Warn("unable to load releases; omitting triage regression links")
		return nil
	}
	return &componentreadiness.RegressionLinkConfig{
		Views:                s.views.ComponentReadiness,
		Releases:             releases,
		CRTimeRoundingFactor: s.crTimeRoundingFactor,
		CRTimeRoundingOffset: s.crTimeRoundingOffset,
	}
}

type rateLimiter struct {
	mu           sync.Mutex
	requestTimes []time.Time
	maxRequests  int
	period       time.Duration
}

func (rl *rateLimiter) allow() bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	now := time.Now()

	// Remove expired request times
	cutoff := now.Add(-rl.period)
	var validTimes []time.Time
	for _, t := range rl.requestTimes {
		if t.After(cutoff) {
			validTimes = append(validTimes, t)
		}
	}
	rl.requestTimes = validTimes

	log.Debugf("Rate limiter: now=%s, cutoff=%s, valid_requests=%d/%d, oldest=%v",
		now.Format("15:04:05"), cutoff.Format("15:04:05"), len(rl.requestTimes), rl.maxRequests,
		func() string {
			if len(rl.requestTimes) > 0 {
				return rl.requestTimes[0].Format("15:04:05")
			}
			return "none"
		}())

	// Check if we're at the limit
	if len(rl.requestTimes) >= rl.maxRequests {
		// Reject without recording - only successful requests count toward the limit
		log.Debugf("Rate limit REJECTED: %d requests in window (max %d)", len(rl.requestTimes), rl.maxRequests)
		return false
	}

	// Record this request as successful - it counts toward the rate limit
	rl.requestTimes = append(rl.requestTimes, now)
	log.Debugf("Rate limit ALLOWED: recorded request at %s", now.Format("15:04:05"))
	return true
}

func (s *Server) GetReportEnd() time.Time {
	return util.GetReportEnd(s.pinnedDateTime)
}

// refreshMaterializedViews updates the postgresql materialized views backing our reports. It is called by the handler
// for the /refresh API endpoint, which is called by the sidecar script which loads the new data from testgrid into the
// main postgresql tables.
//
// refreshMatviewOnlyIfEmpty is used on startup to indicate that we want to do an initial refresh *only* if
// the views appear to be empty. ctx is the caller's lifecycle; canceling it stops the remaining queries.
func refreshMaterializedViews(ctx context.Context, dbc *db.DB, cacheClient cache.Cache, refreshMatviewOnlyIfEmpty bool) {
	var promPusher *push.Pusher
	if pushgateway := os.Getenv("SIPPY_PROMETHEUS_PUSHGATEWAY"); pushgateway != "" {
		promPusher = push.New(pushgateway, "sippy-matviews")
		promPusher.Collector(matViewRefreshMetric)
		promPusher.Collector(allMatViewsRefreshMetric)
		promPusher.Collector(matViewUniqueNumberOfTests)
		promPusher.Collector(matViewUniqueNumberOfJobRuns)
	}

	log.Info("refreshing materialized views")
	allStart := time.Now()

	if dbc == nil {
		log.Info("skipping materialized view refresh as server has no db connection provided")
		return
	}

	wg := sync.WaitGroup{}
	// get our test count metrics before we begin the refresh as the matview queries dramatically impact CPU
	// 14 == 7 day lookback with comparison to previous 7 days
	// 9 == 2 day lookback with comparison to 7 previous days
	lookbacks := []int{14, 9}
	for _, lookback := range lookbacks {
		wg.Add(1)
		go func(lookback int) {
			jobRunsCount, testIDsCount, err := api.GetJobRunTestsCountByLookback(ctx, dbc, lookback)
			if err != nil {
				log.Errorf("Error getting prow job run test lookback counts: %v", err)
			} else {
				log.Infof("prow job run test ids lookback (%d) count: %d", lookback, testIDsCount)
				matViewUniqueNumberOfTests.WithLabelValues(fmt.Sprintf("%d", lookback)).Set(float64(testIDsCount))
				log.Infof("prow job run ids lookback (%d) count: %d", lookback, jobRunsCount)
				matViewUniqueNumberOfJobRuns.WithLabelValues(fmt.Sprintf("%d", lookback)).Set(float64(jobRunsCount))
			}
			wg.Done()
		}(lookback)
	}
	wg.Wait()
	db.RefreshByPhase(db.PostgresMatViews, func(phaseMatViews []db.PostgresView) {
		log.Infof("refreshing %d materialized views", len(phaseMatViews))
		refreshMatviews(ctx, dbc, cacheClient, refreshMatviewOnlyIfEmpty, phaseMatViews)
	})

	allElapsed := time.Since(allStart)
	log.WithField("elapsed", allElapsed).Info("refreshed all materialized views")
	allMatViewsRefreshMetric.Observe(float64(allElapsed.Milliseconds()))

	if promPusher != nil {
		log.Info("pushing metrics to prometheus gateway")
		if err := promPusher.Add(); err != nil {
			log.WithError(err).Error("could not push to prometheus pushgateway")
		} else {
			log.Info("successfully pushed metrics to prometheus gateway")
		}
	}
}

func refreshMatviews(ctx context.Context, dbc *db.DB, cacheClient cache.Cache, refreshMatviewOnlyIfEmpty bool, matviews []db.PostgresView) {
	ch := make(chan string)
	wg := sync.WaitGroup{}
	for t := 0; t < 2; t++ {
		wg.Add(1)
		go refreshMatview(ctx, dbc, cacheClient, refreshMatviewOnlyIfEmpty, ch, &wg)
	}
	for _, pmv := range matviews {
		ch <- pmv.Name
	}
	close(ch)
	wg.Wait()
}

func refreshMatview(ctx context.Context, dbc *db.DB, cacheClient cache.Cache, refreshMatviewOnlyIfEmpty bool, ch chan string, wg *sync.WaitGroup) {

	for matView := range ch {
		start := time.Now()
		tmpLog := log.WithField("matview", matView)

		// If requested, we only refresh the materialized view if it has no rows
		if refreshMatviewOnlyIfEmpty {
			var count int
			if err := query.ScanAll(dbc.DB.WithContext(ctx).Raw(fmt.Sprintf("SELECT COUNT(*) FROM %s", matView)), &count); err != nil {
				tmpLog.WithError(err).Warn("proceeding with refresh of matview that appears to be empty")
			} else if count > 0 {
				tmpLog.Info("skipping matview refresh as it appears to be populated")
				continue
			}
		}

		// Try to refresh concurrently, if we get an error that likely means the view has never been
		// populated (could be a developer env, or a schema migration on the view), fall back to the normal
		// refresh which locks reads.
		tmpLog.Info("refreshing materialized view")
		if res := dbc.DB.WithContext(ctx).Exec(
			fmt.Sprintf("REFRESH MATERIALIZED VIEW CONCURRENTLY %s", matView)); res.Error != nil {
			tmpLog.WithError(res.Error).Warn("error refreshing materialized view concurrently, falling back to regular refresh")

			if res := dbc.DB.WithContext(ctx).Exec(
				fmt.Sprintf("REFRESH MATERIALIZED VIEW %s", matView)); res.Error != nil {
				tmpLog.WithError(res.Error).Error("error refreshing materialized view")
			} else {
				elapsed := time.Since(start)
				tmpLog.WithField("elapsed", elapsed).Info("refreshed materialized view")
				recordMatviewRefreshTime(cacheClient, matView, tmpLog)
				matViewRefreshMetric.WithLabelValues(matView).Observe(float64(elapsed.Milliseconds()))
			}

		} else {
			elapsed := time.Since(start)
			tmpLog.WithField("elapsed", elapsed).Info("refreshed materialized view concurrently")
			recordMatviewRefreshTime(cacheClient, matView, tmpLog)
			matViewRefreshMetric.WithLabelValues(matView).Observe(float64(elapsed.Milliseconds()))
		}
	}
	wg.Done()
}

func recordMatviewRefreshTime(cacheClient cache.Cache, matView string, tmpLog *log.Entry) {
	if cacheClient == nil {
		return
	}
	// note that a matview refresh uses the source data that is present at the *start* of the refresh,
	// but the matview data updates may not be available to read until it completes; so we invalidate the cache with
	// the timestamp *after* the refresh completes.
	ts := []byte(time.Now().UTC().Format(time.RFC3339))
	if err := cacheClient.Set(context.Background(), api.RefreshMatviewKey(matView), ts, 24*time.Hour); err != nil {
		tmpLog.WithError(err).Warn("failed to record matview refresh timestamp in cache")
	}
}

// RefreshOptions controls the incremental refresh behavior.
type RefreshOptions struct {
	RefreshOnlyIfEmpty bool
}

// RefreshData refreshes materialized views. Summary tables
// (test_daily_totals, test_cumulative_summaries) are updated
// incrementally by the prow loader; use "sippy backfill" to repair them.
// ctx bounds the refresh queries so the caller's shutdown can cancel them.
func RefreshData(ctx context.Context, dbc *db.DB, cacheClient cache.Cache, opts RefreshOptions) error {
	log.Infof("Refreshing data")
	refreshMaterializedViews(ctx, dbc, cacheClient, opts.RefreshOnlyIfEmpty)
	// refreshMaterializedViews logs per-view failures, so cancellation would otherwise look like success
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("refresh canceled: %w", err)
	}
	log.Info("Refresh complete")
	return nil
}

// BackfillData refreshes a specific table for a given date range and the
// supplied releases, bypassing the normal incremental logic.
func BackfillData(dbc *db.DB, table string, startDate, endDate civil.Date, releases []string) error {
	log.WithFields(log.Fields{
		"table": table,
		"start": startDate,
		"end":   endDate,
	}).Info("Backfilling table")

	switch table {
	case "daily-totals":
		return dailysummary.Backfill(dbc, startDate, endDate, releases)
	case "cumulative-summaries":
		return cumulativesummary.Backfill(dbc, startDate, endDate, releases)
	default:
		return fmt.Errorf("unknown table: %s", table)
	}
}

func (s *Server) hasCapabilities(capabilities []string) bool {
	for _, cap := range capabilities {
		found := false
		for _, sCap := range s.capabilities {
			if cap == sCap {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func (s *Server) determineCapabilities() {
	capabilities := make([]string, 0)
	if s.mode == ModeOpenShift {
		capabilities = append(capabilities, OpenshiftCapability)
	}

	if s.bigQueryClient != nil || s.crDataProvider != nil {
		capabilities = append(capabilities, ComponentReadinessCapability)
	}
	if s.db != nil {
		capabilities = append(capabilities, LocalDBCapability)

		hasBuildCluster := false
		backoff := 1 * time.Second
		for attempt := 1; attempt <= 3; attempt++ {
			buildClusterRelease, err := query.CurrentActiveRelease(context.Background(), s.db)
			if err != nil {
				log.WithError(err).WithField("attempt", attempt).Warningf("could not determine active release for build cluster check")
				time.Sleep(backoff)
				backoff *= 2
				continue
			}
			hasBuildCluster, err = query.HasBuildClusterData(context.Background(), s.db, buildClusterRelease, time.Now().Add(-14*24*time.Hour))
			if err != nil {
				log.WithError(err).WithField("attempt", attempt).Warningf("could not fetch build cluster data")
				time.Sleep(backoff)
				backoff *= 2
				continue
			}
			break
		}
		if hasBuildCluster {
			capabilities = append(capabilities, BuildClusterCapability)
		}
	}

	if s.db != nil && s.enableWriteAPIs {
		capabilities = append(capabilities, WriteEndpointsCapability)
	}

	if s.disruptionScanner != nil {
		capabilities = append(capabilities, DisruptionScanCapability)
	}

	s.capabilities = capabilities
}

func failureResponse(w http.ResponseWriter, code int, message string) {
	api.RespondWithJSON(code, w, map[string]interface{}{
		"code":    code,
		"message": message,
	})
}

func failureResponseWithError(w http.ResponseWriter, message string, err error) {
	code := http.StatusInternalServerError
	if api.IsBadRequestError(err) {
		code = http.StatusBadRequest
	}
	log.WithError(err).Error(message)
	failureResponse(w, code, message)
}

// some standard error types
const APIConfigError = "APIConfigError"
const ParameterMissing = "ParameterMissing"
const ParameterInvalid = "ParameterInvalid"

func typedFailureResponse(w http.ResponseWriter, code int, errorType, errorParam, message string) {
	response := map[string]interface{}{
		"code":      code,
		"errorType": errorType,
		"message":   message,
	}
	if errorParam != "" {
		response["errorParam"] = errorParam
	}
	api.RespondWithJSON(code, w, response)
}

func (s *Server) jsonCapabilitiesReport(w http.ResponseWriter, _ *http.Request) {
	api.RespondWithJSON(http.StatusOK, w, s.capabilities)
}

func (s *Server) jsonAutocompleteFromDB(w http.ResponseWriter, req *http.Request) {
	api.PrintAutocompleteFromDB(w, req, s.db)
}

func (s *Server) jsonReleaseTagsReport(w http.ResponseWriter, req *http.Request) {
	api.PrintReleasesReport(w, req, s.db)
}

func (s *Server) jsonIncidentEvent(w http.ResponseWriter, req *http.Request) {
	start, err := getISO8601Date("start", req)
	if err != nil {
		failureResponse(w, http.StatusBadRequest, "couldn't parse start param: "+err.Error())
		return
	}

	end, err := getISO8601Date("end", req)
	if err != nil {
		failureResponse(w, http.StatusBadRequest, "couldn't parse end param: "+err.Error())
		return
	}

	results, err := api.GetJIRAIncidentsFromDB(s.db, start, end)
	if err != nil {
		failureResponse(w, http.StatusInternalServerError, "couldn't fetch events: "+err.Error())
		return
	}

	api.RespondWithJSON(http.StatusOK, w, results)
}

func (s *Server) jsonReleaseTagsEvent(w http.ResponseWriter, req *http.Request) {
	release := s.getParamOrFail(w, req, "release")
	if release != "" {
		filterOpts, err := filter.FilterOptionsFromRequest(req, "release_time", apitype.SortDescending)
		if err != nil {
			failureResponse(w, http.StatusBadRequest, "couldn't parse filter opts: "+err.Error())
			return
		}

		start, err := getISO8601Date("start", req)
		if err != nil {
			failureResponse(w, http.StatusBadRequest, "couldn't parse start param: "+err.Error())
			return
		}

		end, err := getISO8601Date("end", req)
		if err != nil {
			failureResponse(w, http.StatusBadRequest, "couldn't parse end param: "+err.Error())
			return
		}

		results, err := api.GetPayloadEvents(s.db, release, filterOpts, start, end)
		if err != nil {
			failureResponseWithError(w, "couldn't get payload events", err)
			return
		}

		api.RespondWithJSON(http.StatusOK, w, results)
	}
}

func (s *Server) jsonReleasePullRequestsReport(w http.ResponseWriter, req *http.Request) {
	api.PrintPullRequestsReport(w, req, s.db)
}

func (s *Server) jsonListPayloadJobRuns(w http.ResponseWriter, req *http.Request) {
	// Release appears optional here, perhaps when listing all job runs for all payloads
	// in the release, but this may not make sense. Likely this API call should be
	// moved away from filters and possible support for multiple payloads at once to
	// URL encoded single payload.
	filterOpts, err := filter.FilterOptionsFromRequest(req, "id", apitype.SortDescending)
	if err != nil {
		log.WithError(err).Error("error")
		failureResponse(w, http.StatusBadRequest, "Error building job run report: "+err.Error())
		return
	}

	payloadJobRuns, err := api.ListPayloadJobRuns(s.db, filterOpts, param.SafeRead(req, "release"))
	if err != nil {
		failureResponseWithError(w, "error listing payload job runs", err)
		return
	}
	api.RespondWithJSON(http.StatusOK, w, payloadJobRuns)
}

// TODO: may want to merge with jsonReleaseHealthReport, but this is a fair bit slower, and release health is run
// on startup many times over when we calculate the metrics.
// if we could boil the go logic for building this down into a query, it could become another matview and then
// could be run quickly, assembling into the health api much more easily
func (s *Server) jsonGetPayloadAnalysis(w http.ResponseWriter, req *http.Request) {
	release := s.getParamOrFail(w, req, "release")
	if release == "" {
		return
	}
	stream := s.getParamOrFail(w, req, "stream")
	if stream == "" {
		return
	}
	arch := s.getParamOrFail(w, req, "arch")
	if arch == "" {
		return
	}

	filterOpts, err := filter.FilterOptionsFromRequest(req, "", "")
	if err != nil {
		failureResponse(w, http.StatusBadRequest, err.Error())
		return
	}
	if filterOpts.SortField != "" || filterOpts.Sort != "" {
		failureResponse(w, http.StatusBadRequest, "sorting is not supported for this endpoint")
		return
	}
	if filterOpts.Limit > 0 {
		failureResponse(w, http.StatusBadRequest, "limit is not supported for this endpoint")
		return
	}

	log.WithFields(log.Fields{
		"release": release,
		"stream":  stream,
		"arch":    arch,
	}).Info("analyzing payload stream")

	result, err := api.GetPayloadStreamTestFailures(req.Context(), s.db, release, stream, arch, filterOpts, s.GetReportEnd())
	if err != nil {
		failureResponseWithError(w, "error analyzing payload", err)
		return
	}

	api.RespondWithJSON(http.StatusOK, w, result)
}

// jsonGetPayloadTestFailures is an api to fetch information about what tests failed across all jobs in a specific
// payload.
func (s *Server) jsonGetPayloadTestFailures(w http.ResponseWriter, req *http.Request) {
	payload := s.getParamOrFail(w, req, "payload")
	if payload == "" {
		return
	}

	logger := log.WithFields(log.Fields{
		"payload": payload,
	})
	logger.Info("checking for test failures in payload")

	result, err := api.GetPayloadTestFailures(req.Context(), s.db, payload, logger)
	if err != nil {
		log.WithError(err).Error("error")
		failureResponse(w, http.StatusInternalServerError, "Error looking up test failures for payload: "+err.Error())
		return
	}

	api.RespondWithJSON(http.StatusOK, w, result)
}

func (s *Server) jsonReleaseHealthReport(w http.ResponseWriter, req *http.Request) {
	release := s.getParamOrFail(w, req, "release")
	if release == "" {
		return
	}

	results, err := api.ReleaseHealthReports(req.Context(), s.db, release, s.GetReportEnd())
	if err != nil {
		log.WithError(err).Error("error generating release health report")
		failureResponse(w, http.StatusInternalServerError, err.Error())
		return
	}

	api.RespondWithJSON(http.StatusOK, w, results)
}

func (s *Server) jsonPayloadDiff(w http.ResponseWriter, req *http.Request) {
	fromPayload := param.SafeRead(req, "fromPayload")
	toPayload := param.SafeRead(req, "toPayload")

	// If fromPayload is not specified, look up the previous payload in the same stream
	if fromPayload == "" && toPayload != "" {
		prevPayload, err := query.GetPreviousPayload(req.Context(), s.db.DB, toPayload)
		if err != nil {
			log.WithError(err).Error("error looking up previous payload")
			failureResponse(w, http.StatusBadRequest, "could not find previous payload for: "+toPayload)
			return
		}
		fromPayload = prevPayload.ReleaseTag
	}

	results, err := api.GetPayloadDiffPullRequests(req.Context(), s.db, fromPayload, toPayload)

	if err != nil {
		log.WithError(err).Error("error generating payload diff")
		failureResponse(w, http.StatusInternalServerError, err.Error())
		return
	}

	api.RespondWithJSON(http.StatusOK, w, results)
}

func (s *Server) jsonFeatureGates(w http.ResponseWriter, req *http.Request) {
	release := s.getParamOrFail(w, req, "release")
	if release != "" {
		filterOpts, err := filter.FilterOptionsFromRequest(req, "unique_test_count", apitype.SortAscending)
		if err != nil {
			failureResponse(w, http.StatusBadRequest, "couldn't parse filter opts: "+err.Error())
			return
		}
		gates, err := query.GetFeatureGatesFromDB(req.Context(), s.db, release, filterOpts)
		if err != nil {
			failureResponseWithError(w, "couldn't query feature gates", err)
			return
		}
		baseAPIURL := api.GetBaseURL(req)
		baseFrontendURL := api.GetBaseFrontendURL(req)
		for i := range gates {
			injectFeatureGateListLinks(&gates[i], release, baseAPIURL, baseFrontendURL)
		}
		api.RespondWithJSON(http.StatusOK, w, gates)
	}
}

func (s *Server) jsonFeatureGateDetail(w http.ResponseWriter, req *http.Request) {
	release := s.getParamOrFail(w, req, "release")
	if release == "" {
		return
	}
	featureGate := mux.Vars(req)["feature_gate"]

	filterOpts := &filter.FilterOptions{
		Filter: &filter.Filter{
			Items: []filter.FilterItem{
				{Field: "feature_gate", Operator: filter.OperatorEquals, Value: featureGate},
			},
		},
	}
	gates, err := query.GetFeatureGatesFromDB(req.Context(), s.db, release, filterOpts)
	if err != nil {
		failureResponseWithError(w, "couldn't query feature gate", err)
		return
	}
	if len(gates) == 0 {
		failureResponse(w, http.StatusNotFound, fmt.Sprintf("feature gate %q not found in release %s", featureGate, release))
		return
	}

	matchingJobs, err := query.GetMatchingJobsForCapability(req.Context(), s.db, release, featureGate)
	if err != nil {
		failureResponseWithError(w, "couldn't query matching jobs for capability", err)
		return
	}
	gates[0].MatchingJobs = matchingJobs

	promotionStatus, err := featuregatepromotion.GetPromotionStatus(req.Context(), s.db, s.cache, release, featureGate)
	if err != nil {
		failureResponseWithError(w, "couldn't compute feature gate promotion status", err)
		return
	}
	gates[0].Promotion = convertPromotionStatus(promotionStatus)

	baseAPIURL := api.GetBaseURL(req)
	baseFrontendURL := api.GetBaseFrontendURL(req)
	injectFeatureGateDetailLinks(&gates[0], release, baseAPIURL, baseFrontendURL)
	api.RespondWithJSON(http.StatusOK, w, gates[0])
}

func injectFeatureGateListLinks(fg *apitype.FeatureGate, release, baseAPIURL, baseFrontendURL string) {
	fg.Links = map[string]string{
		"ui_detail": fmt.Sprintf(
			"%s/sippy-ng/feature_gates/%s/%s",
			baseFrontendURL, release, url.PathEscape(fg.FeatureGate)),
		"api_detail": fmt.Sprintf(
			"%s/api/feature_gates/%s?release=%s",
			baseAPIURL, url.PathEscape(fg.FeatureGate), url.QueryEscape(release)),
	}
}

func injectFeatureGateDetailLinks(fg *apitype.FeatureGate, release, baseAPIURL, baseFrontendURL string) {
	fg.Links = make(map[string]string, 6)

	gateFilter := featuregatepromotion.GateTestFilter(fg.FeatureGate)
	fg.Links["gate_tests"] = buildFilteredTestsURL(baseAPIURL, release, gateFilter)

	if strings.Contains(fg.FeatureGate, "Install") {
		installFilter := featuregatepromotion.InstallTestFilter(fg.FeatureGate)
		fg.Links["install_tests"] = buildFilteredTestsURL(baseAPIURL, release, installFilter)
	}

	capabilityRegressionFilter := featuregatepromotion.CapabilityRegressionsFilter(fg.FeatureGate)
	fg.Links["gate_job_tests"] = buildFilteredTestsURL(baseAPIURL, release, capabilityRegressionFilter)

	fg.Links["ui_detail"] = fmt.Sprintf(
		"%s/sippy-ng/feature_gates/%s/%s",
		baseFrontendURL, release, url.PathEscape(fg.FeatureGate))
}

func convertPromotionStatus(status *featuregatepromotion.PromotionStatus) *apitype.FeatureGatePromotion {
	if status == nil {
		return nil
	}
	promotion := &apitype.FeatureGatePromotion{
		Sufficient: status.Sufficient,
		Warnings:   status.Warnings,
		Errors:     status.Errors,
	}
	for _, r := range status.CapabilityTestRegressions {
		promotion.CapabilityTestRegressions = append(promotion.CapabilityTestRegressions, apitype.FeatureGateCapabilityTestRegression{
			TestName:          r.TestName,
			WorkingPercentage: r.WorkingPercentage,
			Ignored:           r.Ignored,
			IgnoredReason:     r.IgnoredReason,
		})
	}
	for _, vr := range status.ResultsByVariant {
		variant := apitype.FeatureGateVariantResult{
			Variants:    vr.Variants,
			Optional:    vr.Optional,
			Sufficient:  vr.Sufficient,
			TestResults: []apitype.FeatureGateTestResult{},
			Warnings:    vr.Warnings,
			Errors:      vr.Errors,
		}
		for _, tr := range vr.TestResults {
			variant.TestResults = append(variant.TestResults, apitype.FeatureGateTestResult{
				TestName:       tr.TestName,
				TotalRuns:      tr.TotalRuns,
				SuccessfulRuns: tr.SuccessfulRuns,
				FailedRuns:     tr.FailedRuns,
				FlakedRuns:     tr.FlakedRuns,
				PassPercent:    tr.PassPercent,
				Sufficient:     tr.Sufficient,
				Links:          tr.Links,
			})
		}
		promotion.ResultsByVariant = append(promotion.ResultsByVariant, variant)
	}
	return promotion
}

func buildFilteredTestsURL(baseAPIURL, release string, f filter.Filter) string {
	filterJSON, _ := json.Marshal(f)
	return fmt.Sprintf("%s/api/tests?release=%s&filter=%s",
		baseAPIURL, url.QueryEscape(release), url.QueryEscape(string(filterJSON)))
}

func (s *Server) jsonTestAnalysis(w http.ResponseWriter, req *http.Request, dbFN func(*db.DB, *filter.Filter, string, string, time.Time) (map[string][]api.CountByDate, error)) {
	testName := s.getParamOrFail(w, req, "test")
	if testName == "" {
		return
	}
	release := s.getParamOrFail(w, req, "release")
	if release != "" {
		filters, err := filter.ExtractFilters(req)
		if err != nil {
			failureResponse(w, http.StatusBadRequest, "couldn't parse filter opts: "+err.Error())
			return
		}
		results, err := dbFN(s.db, filters, release, testName, s.GetReportEnd())
		if err != nil {
			failureResponseWithError(w, "error querying test analysis", err)
			return
		}
		api.RespondWithJSON(200, w, results)
	}
}

func (s *Server) jsonTestAnalysisByJobFromDB(w http.ResponseWriter, req *http.Request) {
	s.jsonTestAnalysis(w, req, api.GetTestAnalysisByJobFromDB)
}

func (s *Server) jsonTestAnalysisByVariantFromDB(w http.ResponseWriter, req *http.Request) {
	s.jsonTestAnalysis(w, req, api.GetTestAnalysisByVariantFromDB)
}

func (s *Server) jsonTestAnalysisOverallFromDB(w http.ResponseWriter, req *http.Request) {
	s.jsonTestAnalysis(w, req, api.GetTestAnalysisOverallFromDB)
}

func (s *Server) jsonTestBugsFromDB(w http.ResponseWriter, req *http.Request) {
	testName := s.getParamOrFail(w, req, "test")
	if testName == "" {
		return
	}

	bugs, err := query.LoadBugsForTest(req.Context(), s.db, testName, false)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			api.RespondWithJSON(http.StatusOK, w, []models.Bug{})
			return
		}
		log.WithError(err).Error("error querying test bugs from db")
		failureResponse(w, http.StatusInternalServerError, "error querying test bugs from db")
		return
	}
	api.RespondWithJSON(http.StatusOK, w, bugs)
}

func (s *Server) jsonTestDurationsFromDB(w http.ResponseWriter, req *http.Request) {
	release := s.getParamOrFail(w, req, "release")
	if release == "" {
		return
	}

	testName := s.getParamOrFail(w, req, "test")
	if testName == "" {
		return
	}

	filters, err := filter.ExtractFilters(req)
	if err != nil {
		failureResponse(w, http.StatusBadRequest, "error processing filter options")
		return
	}

	outputs, err := api.GetTestDurationsFromDB(req.Context(), s.db, release, testName, filters)
	if err != nil {
		failureResponseWithError(w, "error querying test durations from db", err)
		return
	}
	api.RespondWithJSON(http.StatusOK, w, outputs)
}

func (s *Server) jsonTestOutputsFromDB(w http.ResponseWriter, req *http.Request) {
	release := s.getParamOrFail(w, req, "release")
	if release == "" {
		return
	}

	testName := s.getParamOrFail(w, req, "test")
	if testName == "" {
		return
	}

	filters, err := filter.ExtractFilters(req)
	if err != nil {
		failureResponse(w, http.StatusBadRequest, "error processing filter options")
		return
	}

	outputs, err := api.GetTestOutputsFromDB(req.Context(), s.db, release, testName, filters, 10)
	if err != nil {
		failureResponseWithError(w, "error querying test outputs from db", err)
		return
	}
	api.RespondWithJSON(http.StatusOK, w, outputs)
}

func (s *Server) jsonGetRecentTestFailures(w http.ResponseWriter, req *http.Request) {
	release := s.getParamOrFail(w, req, "release")
	if release == "" {
		return
	}

	periodStr := s.getParamOrFail(w, req, "period")
	if periodStr == "" {
		return
	}
	period, err := time.ParseDuration(periodStr)
	if err != nil {
		failureResponse(w, http.StatusBadRequest, fmt.Sprintf("invalid period duration: %s", err.Error()))
		return
	}
	if period <= 0 {
		failureResponse(w, http.StatusBadRequest, "period must be a positive duration")
		return
	}

	var previousPeriod *time.Duration
	if pp := param.SafeRead(req, "previousPeriod"); pp != "" {
		d, err := time.ParseDuration(pp)
		if err != nil {
			failureResponse(w, http.StatusBadRequest, fmt.Sprintf("invalid previousPeriod duration: %s", err.Error()))
			return
		}
		if d <= 0 {
			failureResponse(w, http.StatusBadRequest, "previousPeriod must be a positive duration")
			return
		}
		previousPeriod = &d
	}

	includeOutputs, err := param.ReadBool(req, "includeOutputs", false)
	if err != nil {
		failureResponse(w, http.StatusBadRequest, fmt.Sprintf("invalid includeOutputs value: %s", err.Error()))
		return
	}

	filterOpts, err := filter.FilterOptionsFromRequest(req, "failure_count", apitype.SortDescending)
	if err != nil {
		failureResponse(w, http.StatusBadRequest, "could not parse filter options: "+err.Error())
		return
	}

	pagination, err := getPaginationParams(req)
	if err != nil {
		failureResponse(w, http.StatusBadRequest, "could not parse pagination options: "+err.Error())
		return
	}

	result, err := api.GetRecentTestFailures(s.db, release, period, previousPeriod, includeOutputs, filterOpts, pagination, s.GetReportEnd())
	if err != nil {
		failureResponseWithError(w, "error querying recent test failures", err)
		return
	}

	api.RespondWithJSON(http.StatusOK, w, result)
}

func (s *Server) jsonBackendDisruptionByRun(w http.ResponseWriter, req *http.Request) {
	if s.bigQueryClient == nil {
		failureResponse(w, http.StatusBadRequest, "backend disruption API requires BigQuery configuration")
		return
	}

	jobRunNamesParam := param.SafeRead(req, "job_run_names")
	if jobRunNamesParam == "" {
		failureResponse(w, http.StatusBadRequest, "job_run_names parameter is required (comma-separated prow build IDs)")
		return
	}
	jobRunNames := strings.Split(jobRunNamesParam, ",")

	backendName := param.SafeRead(req, "backend_name")

	var minTime, maxTime time.Time
	if s.db != nil {
		row := s.db.DB.Raw("SELECT MIN(timestamp), MAX(timestamp) FROM prow_job_run_id_map WHERE id IN ?", jobRunNames).Row()
		if err := row.Scan(&minTime, &maxTime); err != nil {
			log.WithError(err).Warn("could not look up job run timestamps from postgres, falling back to no time bound")
		}
	}

	result, err := api.GetBackendDisruptionByRun(req.Context(), s.bigQueryClient, jobRunNames, backendName, minTime, maxTime)
	if err != nil {
		log.WithError(err).Error("error querying backend disruption")
		failureResponse(w, http.StatusInternalServerError, "error querying backend disruption")
		return
	}

	baseURL := api.GetBaseURL(req)
	result.Links = map[string]string{
		"self": fmt.Sprintf("%s/api/jobs/runs/disruption?%s", baseURL, req.URL.Query().Encode()),
	}

	api.RespondWithJSON(http.StatusOK, w, result)
}

func (s *Server) jsonTestRunsAndOutputsFromBigQuery(w http.ResponseWriter, req *http.Request) {
	if s.bigQueryClient == nil {
		failureResponse(w, http.StatusBadRequest, "test runs API is only available when google-service-account-credential-file is configured")
		return
	}

	testID := param.SafeRead(req, "test_id")
	if testID == "" {
		failureResponse(w, http.StatusBadRequest, "test_id parameter is required")
		return
	}

	// Parse optional comma-separated prow job run IDs
	var prowJobRunIDList []string
	if prowJobRunIDs := param.SafeRead(req, "prow_job_run_ids"); prowJobRunIDs != "" {
		prowJobRunIDList = strings.Split(prowJobRunIDs, ",")
	}

	// Parse optional multi-valued prowjob_name parameter. Substring matching.
	prowJobNames := req.URL.Query()["prowjob_name"]

	// Parse include_success parameter (defaults to false)
	includeSuccess, err := param.ReadBool(req, "include_success", false)
	if err != nil {
		failureResponse(w, http.StatusBadRequest, err.Error())
		return
	}

	// Parse date parameters with defaults
	var startDate, endDate time.Time
	startDateParam := getDateParam("start_date", req)
	endDateParam := getDateParam("end_date", req)

	if endDateParam != nil {
		endDate = time.Date(endDateParam.Year, endDateParam.Month, endDateParam.Day, 23, 59, 59, 0, time.UTC)
	} else {
		now := time.Now().UTC()
		endDate = time.Date(now.Year(), now.Month(), now.Day(), 23, 59, 59, 0, time.UTC)
	}

	if startDateParam != nil {
		startDate = startDateParam.In(time.UTC)
	} else {
		startDate = endDate.AddDate(0, 0, -7)
		startDate = time.Date(startDate.Year(), startDate.Month(), startDate.Day(), 0, 0, 0, 0, time.UTC)
	}

	// Validate date range does not exceed 30 days (expensive query)
	dateRange := endDate.Sub(startDate)
	maxRange := 30 * 24 * time.Hour
	if dateRange > maxRange {
		failureResponse(w, http.StatusBadRequest, fmt.Sprintf("date range exceeds maximum of 30 days (requested: %.0f days)", dateRange.Hours()/24))
		return
	}

	outputs, err := api.GetTestRunsAndOutputsFromBigQuery(req.Context(), s.bigQueryClient, testID, prowJobRunIDList, prowJobNames, includeSuccess, startDate, endDate)
	if err != nil {
		log.WithError(err).Error("error querying test runs")
		failureResponse(w, http.StatusInternalServerError, "error querying test runs")
		return
	}

	api.RespondWithJSON(http.StatusOK, w, outputs)
}

func (s *Server) jsonComponentTestVariantsFromBigQuery(w http.ResponseWriter, req *http.Request) {
	if s.crDataProvider == nil {
		failureResponse(w, http.StatusBadRequest, "component report API is only available when a data provider is configured")
		return
	}
	outputs, errs := componentreadiness.GetComponentTestVariants(req.Context(), s.crDataProvider)
	if len(errs) > 0 {
		log.Warningf("%d errors were encountered while querying test variants:", len(errs))
		for _, err := range errs {
			log.Error(err.Error())
		}
		failureResponse(w, http.StatusInternalServerError, fmt.Sprintf("error querying test variants: %v", errs))
		return
	}
	api.RespondWithJSON(http.StatusOK, w, outputs)
}

func (s *Server) jsonJobVariants(w http.ResponseWriter, req *http.Request) {
	if s.crDataProvider == nil {
		failureResponse(w, http.StatusBadRequest, "job variants API is only available when a data provider is configured")
		return
	}
	dataSource := param.SafeRead(req, "dataSource")
	if err := validateCRDataSource(dataSource); err != nil {
		failureResponse(w, http.StatusBadRequest, err.Error())
		return
	}
	reqOptions := reqopts.RequestOptions{DataSource: dataSource}
	outputs, errs := componentreadiness.GetJobVariants(req.Context(), s.crDataProvider, reqOptions)
	if len(errs) > 0 {
		log.Warningf("%d errors were encountered while querying job variants:", len(errs))
		for _, err := range errs {
			log.Error(err.Error())
		}
		failureResponse(w, http.StatusInternalServerError, fmt.Sprintf("error querying job variants: %v", errs))
		return
	}
	api.RespondWithJSON(http.StatusOK, w, outputs)
}

func (s *Server) jsonComponentReadinessViews(w http.ResponseWriter, req *http.Request) {
	allReleases, err := s.getReleases(req.Context())
	if err != nil {
		failureResponse(w, http.StatusBadRequest, err.Error())
		return
	}

	// deep copy the views and then we'll inject a fixed start/end time using the relative times
	// the view is configured with, so the UI can pre-populate the pickers
	viewsCopy := make([]crview.View, len(s.views.ComponentReadiness))
	copy(viewsCopy, s.views.ComponentReadiness)
	for i := range viewsCopy {
		rro, err := utils.GetViewReleaseOptions(allReleases, "basis", viewsCopy[i].BaseRelease, 0, 0)
		if err != nil {
			failureResponse(w, http.StatusBadRequest, err.Error())
			return
		}
		viewsCopy[i].BaseRelease.Start = rro.Start
		viewsCopy[i].BaseRelease.End = rro.End

		rro, err = utils.GetViewReleaseOptions(allReleases, "sample", viewsCopy[i].SampleRelease, s.crTimeRoundingFactor, s.crTimeRoundingOffset)
		if err != nil {
			failureResponse(w, http.StatusBadRequest, err.Error())
			return
		}
		viewsCopy[i].SampleRelease.Start = rro.Start
		viewsCopy[i].SampleRelease.End = rro.End
	}
	api.RespondWithJSON(http.StatusOK, w, viewsCopy)
}

func (s *Server) getRegressedTestsForRegressions(req *http.Request, regressions []models.TestRegression) ([]componentreport.ReportTestSummary, error) {
	viewName := req.URL.Query().Get("view")
	if viewName == "" {
		return nil, fmt.Errorf("view parameter is required")
	}

	report, err := s.getComponentReportFromRequest(req)
	if err != nil {
		return nil, fmt.Errorf("error getting component report for view %s: %v", viewName, err)
	}

	var result []componentreport.ReportTestSummary
	for _, regression := range regressions {
		regressedTest := componentreadiness.GetMatchingRegressedTestForRegression(regression, report)
		if regressedTest != nil {
			result = append(result, *regressedTest)
		}
	}
	return result, nil
}

// parseCRRequest validates the data provider, resolves variants and releases,
// and parses query parameters into RequestOptions. Shared by all CR handlers.
func validateCRDataSource(dataSource string) error {
	switch dataSource {
	case "", reqopts.DataSourceBigQuery, reqopts.DataSourcePostgres:
		return nil
	default:
		return &api.ValidationError{
			Message: fmt.Sprintf("invalid dataSource %q, must be empty, %q, or %q", dataSource, reqopts.DataSourceBigQuery, reqopts.DataSourcePostgres),
		}
	}
}

func (s *Server) parseCRRequest(req *http.Request) (reqopts.RequestOptions, []sippyv1.Release, []string, error) {
	if s.crDataProvider == nil {
		return reqopts.RequestOptions{}, nil, nil, &api.ValidationError{
			Message: "component report API is only available when a data provider is configured",
		}
	}

	dataSource := param.SafeRead(req, "dataSource")
	if err := validateCRDataSource(dataSource); err != nil {
		return reqopts.RequestOptions{}, nil, nil, err
	}
	variantReqOptions := reqopts.RequestOptions{DataSource: dataSource}
	allJobVariants, errs := componentreadiness.GetJobVariants(req.Context(), s.crDataProvider, variantReqOptions)
	if len(errs) > 0 {
		return reqopts.RequestOptions{}, nil, nil, fmt.Errorf("failed to get job variants: %v", errs)
	}

	allReleases, err := s.getReleases(req.Context())
	if err != nil {
		return reqopts.RequestOptions{}, nil, nil, err
	}

	options, warnings, err := utils.ParseComponentReportRequest(s.views.ComponentReadiness, allReleases, req, allJobVariants, s.crTimeRoundingFactor, s.crTimeRoundingOffset)
	if err != nil {
		return reqopts.RequestOptions{}, nil, nil, err
	}

	return options, allReleases, warnings, nil
}

// getComponentReportFromRequest creates a component report based on the HTTP request parameters
func (s *Server) getComponentReportFromRequest(req *http.Request) (componentreport.ComponentReport, error) {
	options, _, warnings, err := s.parseCRRequest(req)
	if err != nil {
		return componentreport.ComponentReport{}, err
	}

	baseURL := api.GetBaseFrontendURL(req)

	outputs, errs := componentreadiness.GetComponentReport(
		req.Context(),
		s.crDataProvider,
		s.db,
		options,
		baseURL,
	)
	if len(errs) > 0 {
		return componentreport.ComponentReport{}, fmt.Errorf("error querying component: %v", errs)
	}

	outputs.Warnings = warnings

	return outputs, nil
}

func (s *Server) jsonComponentReport(w http.ResponseWriter, req *http.Request) {
	outputs, err := s.getComponentReportFromRequest(req)
	if err != nil {
		failureResponseWithError(w, "error generating component report", err)
		return
	}

	api.RespondWithJSON(http.StatusOK, w, outputs)
}

func (s *Server) jsonComponentReportTestDetails(w http.ResponseWriter, req *http.Request) {
	reqOptions, allReleases, _, err := s.parseCRRequest(req)
	if err != nil {
		failureResponseWithError(w, "error querying component test details", err)
		return
	}

	baseURL := api.GetBaseFrontendURL(req)
	outputs, errs := componentreadiness.GetTestDetails(req.Context(), s.crDataProvider, s.db, reqOptions, allReleases, baseURL)
	if len(errs) > 0 {
		for _, e := range errs[1:] {
			log.WithError(e).Error("additional error querying component test details")
		}
		failureResponseWithError(w, "error querying component test details", errs[0])
		return
	}
	api.RespondWithJSON(http.StatusOK, w, outputs)
}

func (s *Server) jsonJobBugsFromDB(w http.ResponseWriter, req *http.Request) {
	release := param.SafeRead(req, "release")

	fil, err := filter.ExtractFilters(req)
	if err != nil {
		failureResponse(w, http.StatusBadRequest, "Could not marshal query: "+err.Error())
		return
	}
	jobFilter, _ := splitJobAndJobRunFilters(fil)

	start, boundary, end := getPeriodDates("default", req, s.GetReportEnd())
	limit := getLimitParam(req)
	sortField, sort := getSortParams(req)

	jobIDs, err := query.ListFilteredJobIDs(req.Context(), s.db, release, jobFilter, start, boundary, end, limit, sortField, sort)
	if err != nil {
		failureResponseWithError(w, "error querying jobs", err)
		return
	}

	bugs, err := query.LoadBugsForJobs(req.Context(), s.db, jobIDs, false)
	if err != nil {
		log.WithError(err).Error("error querying job bugs from db")
		failureResponse(w, http.StatusInternalServerError, "error querying job bugs from db")
		return
	}
	api.RespondWithJSON(http.StatusOK, w, bugs)
}

func (s *Server) jsonTestsReportFromDB(w http.ResponseWriter, req *http.Request) {
	release := s.getParamOrFail(w, req, "release")
	if release != "" {
		api.PrintTestsJSONFromDB(w, req, s.db, s.cache, release)
	}
}

func (s *Server) jsonTestsReportFromBigQuery(w http.ResponseWriter, req *http.Request) {
	// Fall back to postgres if dataset is not ci_analysis_us
	if s.bigQueryClient == nil || s.bigQueryClient.Dataset != "ci_analysis_us" {
		s.jsonTestsReportFromDB(w, req)
		return
	}
	release := s.getParamOrFail(w, req, "release")
	if release != "" {
		api.PrintTestsJSONFromBigQuery(release, w, req, s.bigQueryClient)
	}
}

func (s *Server) jsonTestDetailsReportFromDB(w http.ResponseWriter, req *http.Request) {
	// Filter to test names containing this query param:
	testSubstring := req.URL.Query()["test"]
	release := s.getParamOrFail(w, req, "release")
	if release != "" {
		api.PrintTestsDetailsJSONFromDB(req.Context(), w, release, testSubstring, s.db)
	}
}

func (s *Server) jsonReleasesReportFromDB(w http.ResponseWriter, req *http.Request) {
	releases, err := s.getReleases(req.Context())
	if err != nil {
		log.WithError(err).Error("error querying releases")
		failureResponse(w, http.StatusInternalServerError, "error querying releases")
		return
	}

	// Get last updated time if available
	var lastUpdated time.Time
	if s.db != nil {
		var err error
		lastUpdated, err = api.GetLastUpdateTime(req.Context(), s.db)
		if err != nil {
			log.WithError(err).Error("error querying last updated from db")
			failureResponse(w, http.StatusInternalServerError, "error querying last updated from db")
			return
		}
	}

	// Build response using shared function
	response := api.BuildReleasesResponse(releases, lastUpdated)
	api.RespondWithJSON(http.StatusOK, w, response)
}

func (s *Server) jsonTestCapabilitiesFromDB(w http.ResponseWriter, req *http.Request) {
	capabilities, err := api.GetTestCapabilitiesFromDB(req.Context(), s.db)
	if err != nil {
		log.WithError(err).Error("error querying test capabilities")
		failureResponse(w, http.StatusInternalServerError, "error querying test capabilities")
		return
	}

	api.RespondWithJSON(http.StatusOK, w, capabilities)
}

func (s *Server) jsonTestLifecyclesFromDB(w http.ResponseWriter, req *http.Request) {
	lifecycles, err := api.GetTestLifecyclesFromDB(req.Context(), s.db)
	if err != nil {
		log.WithError(err).Error("error querying test lifecycles")
		failureResponse(w, http.StatusInternalServerError, "error querying test lifecycles")
		return
	}

	api.RespondWithJSON(http.StatusOK, w, lifecycles)
}

func (s *Server) jsonHealthReportFromDB(w http.ResponseWriter, req *http.Request) {
	release := s.getParamOrFail(w, req, "release")
	if release == "" {
		return
	}
	health, err := api.OverallReleaseHealthFromDB(req.Context(), s.db, release, s.GetReportEnd())
	if err != nil {
		failureResponseWithError(w, "error building release health report", err)
		return
	}
	api.RespondWithJSON(http.StatusOK, w, health)
}

func (s *Server) jsonBuildClusterHealth(w http.ResponseWriter, req *http.Request) {
	start, boundary, end := getPeriodDates("default", req, s.GetReportEnd())

	release := param.SafeRead(req, "release")
	if release == "" {
		var err error
		release, err = query.CurrentActiveRelease(req.Context(), s.db)
		if err != nil {
			log.WithError(err).Error("error determining release for build cluster health")
			failureResponse(w, http.StatusInternalServerError, "error determining release: "+err.Error())
			return
		}
	}

	results, err := api.GetBuildClusterHealthReport(req.Context(), s.db, release, start, boundary, end)
	if err != nil {
		log.WithError(err).Error("error querying build cluster health from db")
		failureResponse(w, http.StatusInternalServerError, "error querying build cluster health from db: "+err.Error())
		return
	}

	api.RespondWithJSON(200, w, results)
}

func (s *Server) jsonBuildClusterHealthAnalysis(w http.ResponseWriter, req *http.Request) {
	period := getPeriod(req, api.PeriodDay)

	release := param.SafeRead(req, "release")
	if release == "" {
		var err error
		release, err = query.CurrentActiveRelease(req.Context(), s.db)
		if err != nil {
			log.WithError(err).Error("error determining release for build cluster analysis")
			failureResponse(w, http.StatusInternalServerError, "error determining release: "+err.Error())
			return
		}
	}

	results, err := api.GetBuildClusterHealthAnalysis(req.Context(), s.db, release, period)
	if err != nil {
		log.WithError(err).Error("error querying build cluster health from db")
		failureResponse(w, http.StatusInternalServerError, "error querying build cluster health from db: "+err.Error())
		return
	}

	api.RespondWithJSON(200, w, results)
}

// getParamOrFail returns the parameter requested; if it's empty, it also issues a failure response as a convenience
// (this does not complete the request; caller still must check for empty string and return up the stack accordingly)
func (s *Server) getParamOrFail(w http.ResponseWriter, req *http.Request, name string) string {
	value := param.SafeRead(req, name)
	if value == "" {
		failureResponse(w, http.StatusBadRequest, fmt.Sprintf("param '%s' is required", name))
	}
	return value
}

func (s *Server) jsonJobsDetailsReportFromDB(w http.ResponseWriter, req *http.Request) {
	release := s.getParamOrFail(w, req, "release")
	jobName := s.getParamOrFail(w, req, "job")
	if release != "" && jobName != "" {
		err := api.PrintJobDetailsReportFromDB(w, req, s.db, release, jobName, s.GetReportEnd())
		if err != nil {
			log.Errorf("Error from PrintJobDetailsReportFromDB: %v", err)
		}
	}
}

func (s *Server) printReportDate(w http.ResponseWriter, req *http.Request) {
	reportDate := ""
	if s.pinnedDateTime != nil {
		reportDate = s.pinnedDateTime.Format(time.RFC3339)
	}
	api.RespondWithJSON(http.StatusOK, w, map[string]interface{}{"pinnedDateTime": reportDate})
}

func (s *Server) jsonVariantsReportFromDB(w http.ResponseWriter, req *http.Request) {
	release := s.getParamOrFail(w, req, "release")
	if release != "" {
		api.PrintVariantReportFromDB(w, req, s.db, release, s.GetReportEnd())
	}
}

func (s *Server) jsonJobsReportFromDB(w http.ResponseWriter, req *http.Request) {
	release := s.getParamOrFail(w, req, "release")
	if release != "" {
		api.PrintJobsReportFromDB(w, req, s.db, release, s.GetReportEnd())
	}
}

func (s *Server) jsonRepositoriesReportFromDB(w http.ResponseWriter, req *http.Request) {
	release := s.getParamOrFail(w, req, "release")
	if release != "" {
		filterOpts, err := filter.FilterOptionsFromRequest(req, "premerge_job_failures", apitype.SortDescending)
		if err != nil {
			failureResponse(w, http.StatusBadRequest, "couldn't parse filter opts: "+err.Error())
			return
		}

		results, err := api.GetRepositoriesReportFromDB(req.Context(), s.db, release, filterOpts, s.GetReportEnd())
		if err != nil {
			failureResponseWithError(w, "error fetching repositories", err)
			return
		}

		api.RespondWithJSON(http.StatusOK, w, results)
	}
}

func (s *Server) jsonPullRequestsReportFromDB(w http.ResponseWriter, req *http.Request) {
	release := s.getParamOrFail(w, req, "release")
	if release != "" {
		filterOpts, err := filter.FilterOptionsFromRequest(req, "merged_at", apitype.SortDescending)
		if err != nil {
			failureResponse(w, http.StatusBadRequest, "couldn't parse filter opts: "+err.Error())
			return
		}

		results, err := api.GetPullRequestsReportFromDB(req.Context(), s.db, release, filterOpts)
		if err != nil {
			failureResponseWithError(w, "error fetching pull requests", err)
			return
		}

		api.RespondWithJSON(http.StatusOK, w, results)
	}
}

func (s *Server) jsonPullRequestTestResults(w http.ResponseWriter, req *http.Request) {
	api.PrintPRTestResultsJSON(w, req, s.db)
}

func (s *Server) jsonJobRunSummary(w http.ResponseWriter, req *http.Request) {
	jobRunIDStr := s.getParamOrFail(w, req, "prow_job_run_id")
	if jobRunIDStr == "" {
		return
	}

	jobRunID, err := strconv.ParseInt(jobRunIDStr, 10, 64)
	if err != nil {
		failureResponse(w, http.StatusBadRequest, "unable to parse prow_job_run_id: "+err.Error())
		return
	}

	summary, err := api.GetJobRunSummary(req.Context(), s.db, s.gcsClient, jobRunID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			api.RespondWithJSON(http.StatusNotFound, w, "job run not found")
			return
		}
		api.RespondWithJSON(http.StatusInternalServerError, w, err.Error())
		return
	}

	api.RespondWithJSON(http.StatusOK, w, summary)
}

// jsonJobRunPayload returns the payload release tag that was used for a given job run.
func (s *Server) jsonJobRunPayload(w http.ResponseWriter, req *http.Request) {
	jobRunIDStr := s.getParamOrFail(w, req, "prow_job_run_id")
	if jobRunIDStr == "" {
		return
	}

	results, err := api.PayloadForJobRun(s.db, jobRunIDStr)
	if err != nil {
		failureResponse(w, http.StatusInternalServerError, err.Error())
		return
	}

	api.RespondWithJSON(http.StatusOK, w, results)
}

func (s *Server) jsonJobRunsReportFromDB(w http.ResponseWriter, req *http.Request) {
	release := param.SafeRead(req, "release")
	useCurrentRelease := param.SafeRead(req, "useCurrentRelease") == "true"

	if release != "" && useCurrentRelease {
		failureResponse(w, http.StatusBadRequest, "release and useCurrentRelease are mutually exclusive")
		return
	}
	if useCurrentRelease {
		var err error
		release, err = query.CurrentActiveRelease(req.Context(), s.db)
		if err != nil {
			failureResponse(w, http.StatusInternalServerError, "determining current release: "+err.Error())
			return
		}
	}

	filterOpts, err := filter.FilterOptionsFromRequest(req, "timestamp", "desc")
	if err != nil {
		failureResponse(w, http.StatusBadRequest, "Could not marshal query: "+err.Error())
		return
	}

	pagination, err := getPaginationParams(req)
	if err != nil {
		failureResponse(w, http.StatusBadRequest, "Could not parse pagination options: "+err.Error())
		return
	}

	result, err := api.JobsRunsReportFromDB(s.db, filterOpts, release, pagination, s.GetReportEnd())
	if err != nil {
		failureResponse(w, http.StatusBadRequest, err.Error())
		return
	}

	api.RespondWithJSON(http.StatusOK, w, result)
}

// jsonJobRunRiskAnalysis is an API to make a guess at the severity of failures in a prow job run, based on historical
// pass rates for each failed test, on-going incidents, and other factors.
//
// This API can be called in two ways, a GET with a prow_job_run_id query param, or a GET with a
// partial ProwJobRun struct serialized as json in the request body. The ID version will return the
// stored analysis for the job when it was imported into sippy. The other version is a transient
// request to be used when sippy has not yet imported the job, but we wish to analyze the failure risk.
// Soon, we expect the transient version is called from CI to get a risk analysis json result, which will
// be stored in the job run artifacts, then imported with the job run, and will ultimately be the
// data that is returned by the get by ID version.
func (s *Server) jsonJobRunRiskAnalysis(w http.ResponseWriter, req *http.Request) {

	logger := log.WithField("func", "jsonJobRunRiskAnalysis")

	jobRun := &models.ProwJobRun{}

	// API path one where we return a risk analysis for a prow job run ID we already know about:
	jobRunIDStr := req.URL.Query().Get("prow_job_run_id")
	if jobRunIDStr != "" {

		jobRunID, err := strconv.ParseInt(jobRunIDStr, 10, 64)
		if err != nil {
			failureResponse(w, http.StatusBadRequest, "unable to parse prow_job_run_id: "+err.Error())
			return
		}

		logger = logger.WithField("jobRunID", jobRunID)

		// lookup prowjob and run count
		jobRun, err = api.FetchJobRun(req.Context(), s.db, jobRunID, false, nil, logger)

		if err != nil {
			failureResponse(w, http.StatusBadRequest, err.Error())
			return
		}

	} else {
		err := json.NewDecoder(req.Body).Decode(&jobRun)
		if err != nil {
			failureResponse(w, http.StatusBadRequest, fmt.Sprintf("error decoding prow job run json in request body: %s", err))
			return
		}

		// validate the jobRun isn't empty
		// valid case where test artifacts are not available
		// we want to mark this as a high risk
		if isValid, detailReason := isValidProwJobRun(jobRun); !isValid {

			log.Warn("Invalid ProwJob provided for analysis, returning elevated risk")
			result := apitype.ProwJobRunRiskAnalysis{
				OverallRisk: apitype.JobFailureRisk{
					Level:   apitype.FailureRiskLevelMissingData,
					Reasons: []string{fmt.Sprintf("Invalid ProwJob provided for analysis: %s", detailReason)},
				},
			}

			// respond ok since we handle it
			api.RespondWithJSON(http.StatusOK, w, result)
			return
		}

		// We don't expect the caller to fully populate the ProwJob, just its name;
		// override the input by looking up the actual ProwJob so we have access to release and variants.
		job := &models.ProwJob{}
		res := s.db.DB.Where("name = ?", jobRun.ProwJob.Name).First(job)
		if res.Error != nil {
			if errors.Is(res.Error, gorm.ErrRecordNotFound) {
				// sippy does not import all jobs to its prow_jobs table; for context see
				// https://redhat-internal.slack.com/archives/C02K89U2EV8/p1736972504210699
				// for example, PR jobs on GA releases are excluded, and various other jobs
				errMsg := fmt.Sprintf("ProwJob '%s' is not included in imported jobs so risk analysis will not run.", jobRun.ProwJob.Name)
				result := apitype.ProwJobRunRiskAnalysis{
					OverallRisk: apitype.JobFailureRisk{Level: apitype.FailureRiskLevelUnknown, Reasons: []string{errMsg}},
				}
				api.RespondWithJSON(http.StatusOK, w, result)
			} else {
				failureResponse(w, http.StatusBadRequest, fmt.Sprintf("unable to find ProwJob '%s': %v", jobRun.ProwJob.Name, res.Error))
			}
			return
		}
		jobRun.ProwJob = *job

		jobRun.ProwJob.Variants = s.variantManager.IdentifyVariants(jobRun.ProwJob.Name)
		logger = logger.WithField("jobRunID", jobRun.ID)
	}

	logger.Infof("job run = %+v", *jobRun)
	result, err := api.JobRunRiskAnalysis(req.Context(), logger, s.db, s.bigQueryClient, s.cache, jobRun, false)
	if err != nil {
		failureResponse(w, http.StatusBadRequest, err.Error())
		return
	}

	api.RespondWithJSON(http.StatusOK, w, result)
}

// jsonJobRunRiskAnalysis is an API to return the intervals origin builds for interesting things that occurred during
// the test run.
//
// This API is used by the job run intervals chart in the UI.
func (s *Server) jsonJobRunIntervals(w http.ResponseWriter, req *http.Request) {

	logger := log.WithField("func", "jsonJobRunIntervals")

	if s.gcsClient == nil {
		failureResponse(w, http.StatusBadRequest, "server not configured for GCS, unable to use this API")
		return
	}

	jobRunIDStr := s.getParamOrFail(w, req, "prow_job_run_id")
	if jobRunIDStr == "" {
		return
	}

	jobRunID, err := strconv.ParseInt(jobRunIDStr, 10, 64)
	if err != nil {
		failureResponse(w, http.StatusBadRequest, "unable to parse prow_job_run_id: "+err.Error())
		return
	}
	logger = logger.WithField("jobRunID", jobRunID)

	jobName := param.SafeRead(req, "job_name")
	repoInfo := param.SafeRead(req, "repo_info")
	pullNumber := param.SafeRead(req, "pull_number")
	intervalFile := param.SafeRead(req, "file")

	// Attempt to calculate a GCS path based on a passed in jobName.
	var gcsPath string
	if len(jobName) > 0 {
		if len(repoInfo) > 0 {
			if repoInfo == "openshift_origin" {
				// GCS bucket path for openshift/origin PRs
				gcsPath = fmt.Sprintf("pr-logs/pull/%s/%s/%s", pullNumber, jobName, jobRunIDStr)
			} else {
				// GCS bucket path for repos other than origin PRs.
				gcsPath = fmt.Sprintf("pr-logs/pull/%s/%s/%s/%s", repoInfo, pullNumber, jobName, jobRunIDStr)
			}
		} else {
			// GCS bucket for periodics
			gcsPath = fmt.Sprintf("logs/%s/%s", jobName, jobRunIDStr)
		}
	} else {
		// JobName was not passed.
		gcsPath = ""
	}
	result, err := jobrunintervals.JobRunIntervals(req.Context(), s.gcsClient, s.db, jobRunID, s.gcsBucket, gcsPath,
		intervalFile, logger.WithField("func", "JobRunIntervals"))
	if err != nil {
		failureResponse(w, http.StatusBadRequest, err.Error())
		return
	}

	api.RespondWithJSON(http.StatusOK, w, result)
}

// jsonJobRunEvents fetches Kubernetes events from events.json in the job run's GCS artifacts.
// The file is located at artifacts/*e2e*/gather-extra/artifacts/events.json
func (s *Server) jsonJobRunEvents(w http.ResponseWriter, req *http.Request) {
	logger := log.WithField("func", "jsonJobRunEvents")

	if s.gcsClient == nil {
		failureResponse(w, http.StatusBadRequest, "server not configured for GCS, unable to use this API")
		return
	}

	jobRunIDStr := s.getParamOrFail(w, req, "prow_job_run_id")
	if jobRunIDStr == "" {
		return
	}

	jobRunID, err := strconv.ParseInt(jobRunIDStr, 10, 64)
	if err != nil {
		failureResponse(w, http.StatusBadRequest, "unable to parse prow_job_run_id: "+err.Error())
		return
	}
	logger = logger.WithField("jobRunID", jobRunID)

	jobName := param.SafeRead(req, "job_name")
	repoInfo := param.SafeRead(req, "repo_info")
	pullNumber := param.SafeRead(req, "pull_number")

	var gcsPath string
	if len(jobName) > 0 {
		if len(repoInfo) > 0 {
			if repoInfo == "openshift_origin" {
				gcsPath = fmt.Sprintf("pr-logs/pull/%s/%s/%s", pullNumber, jobName, jobRunIDStr)
			} else {
				gcsPath = fmt.Sprintf("pr-logs/pull/%s/%s/%s/%s", repoInfo, pullNumber, jobName, jobRunIDStr)
			}
		} else {
			gcsPath = fmt.Sprintf("logs/%s/%s", jobName, jobRunIDStr)
		}
	}

	result, err := jobrunevents.JobRunEvents(req.Context(), s.gcsClient, s.db, jobRunID, s.gcsBucket, gcsPath,
		logger.WithField("func", "JobRunEvents"))
	if err != nil {
		failureResponse(w, http.StatusBadRequest, err.Error())
		return
	}

	api.RespondWithJSON(http.StatusOK, w, result)
}

func isValidProwJobRun(jobRun *models.ProwJobRun) (bool, string) {
	if (jobRun == nil || jobRun == &models.ProwJobRun{} || &jobRun.ProwJob == &models.ProwJob{} || jobRun.ProwJob.Name == "") {

		detailReason := "empty ProwJobRun"

		if (jobRun != nil && jobRun != &models.ProwJobRun{}) {

			// not likely to be empty when we have a non empty ProwJobRun
			detailReason = "empty ProwJob"

			if (&jobRun.ProwJob != &models.ProwJob{}) {
				detailReason = "missing ProwJob Name"
			}
		}

		return false, detailReason
	}

	return true, ""
}

func (s *Server) jsonJobsAnalysisFromDB(w http.ResponseWriter, req *http.Request) {
	release := param.SafeRead(req, "release")

	fil, err := filter.ExtractFilters(req)
	if err != nil {
		failureResponse(w, http.StatusBadRequest, "Could not marshal query: "+err.Error())
		return
	}
	jobFilter, jobRunsFilter := splitJobAndJobRunFilters(fil)

	start, boundary, end := getPeriodDates("default", req, s.GetReportEnd())
	limit := getLimitParam(req)
	sortField, sort := getSortParams(req)
	period := getPeriod(req, api.PeriodDay)

	results, err := api.PrintJobAnalysisJSONFromDB(req.Context(), s.db, release, jobFilter, jobRunsFilter,
		start, boundary, end, limit, sortField, sort, period, s.GetReportEnd())
	if err != nil {
		failureResponseWithError(w, "error in job analysis", err)
		return
	}

	api.RespondWithJSON(http.StatusOK, w, results)
}

func (s *Server) jsonGetTriages(w http.ResponseWriter, req *http.Request) {
	fields, err := api.ParseFieldSelection(req.URL.Query().Get("fields"), models.Triage{})
	if err != nil {
		failureResponse(w, http.StatusBadRequest, err.Error())
		return
	}
	if fields.Len() > 0 {
		// Keep discoverability links available even in sparse responses.
		fields.Insert("links")
	}
	includeArchived := req.URL.Query().Get("include_archived") == "true"
	// The release lookup only feeds regression links, so skip it when the response omits regressions.
	var linkConfig *componentreadiness.RegressionLinkConfig
	if fields.Includes("regressions") {
		linkConfig = s.regressionLinkConfig(req.Context())
	}
	triages, err := componentreadiness.ListTriages(s.db, req, includeArchived, linkConfig)
	if err != nil {
		failureResponse(w, http.StatusInternalServerError, err.Error())
		return
	}
	response, err := fields.Project(triages)
	if err != nil {
		failureResponse(w, http.StatusInternalServerError, err.Error())
		return
	}
	api.RespondWithJSON(http.StatusOK, w, response)
}

// ExpandedTriage allows for additional information to be included in the triage response.
type ExpandedTriage struct {
	*models.Triage
	RegressedTests map[string][]*componentreport.ReportTestSummary `json:"regressed_tests"`
}

func (s *Server) jsonGetTriageByID(w http.ResponseWriter, req *http.Request) {
	vars := mux.Vars(req)
	idStr := vars["id"]

	expandFields := make(map[string]bool)
	for _, field := range strings.Split(req.URL.Query().Get("expand"), ",") {
		if f := strings.TrimSpace(field); f != "" {
			expandFields[f] = true
		}
	}
	triageID, err := strconv.Atoi(idStr)
	if err != nil {
		failureResponse(w, http.StatusBadRequest, "invalid ID format: "+idStr)
		return
	}

	triage, err := componentreadiness.GetTriage(s.db, triageID, req, s.regressionLinkConfig(req.Context()))
	if err != nil {
		failureResponse(w, http.StatusInternalServerError, err.Error())
		return
	}
	if triage == nil {
		failureResponse(w, http.StatusNotFound, "triage not found")
		return
	}

	if !expandFields["regressions"] {
		api.RespondWithJSON(http.StatusOK, w, triage)
		return
	}

	et := ExpandedTriage{
		Triage: triage,
	}

	if expandFields["regressions"] {
		et.RegressedTests = make(map[string][]*componentreport.ReportTestSummary)
		viewNames := componentreadiness.GetViewsForTriage(triage)
		for _, viewName := range viewNames {
			if _, ok := componentreadiness.FindViewByName(viewName, s.views.ComponentReadiness); !ok {
				log.WithField("view", viewName).WithField("triageID", triage.ID).Warn("skipping unknown view for triage regression enrichment")
				continue
			}
			q := req.URL.Query()
			q.Set("view", viewName)
			req.URL.RawQuery = q.Encode()
			componentReport, err := s.getComponentReportFromRequest(req)
			if err != nil {
				failureResponse(w, http.StatusInternalServerError, fmt.Sprintf("unable to get component report: %v", err))
				return
			}
			var regressedTests []*componentreport.ReportTestSummary
			for _, regression := range triage.Regressions {
				regressedTest := componentreadiness.GetMatchingRegressedTestForRegression(regression, componentReport)
				if regressedTest != nil {
					regressedTests = append(regressedTests, regressedTest)
				}
			}
			if len(regressedTests) > 0 {
				et.RegressedTests[viewName] = regressedTests
			}
		}
	}

	api.RespondWithJSON(http.StatusOK, w, et)
}

// requireTriageWriteUser returns the effective user for a triage mutation, writing 401 Unauthorized
// when it cannot be determined. Triage audit records must name a user, so an unauthenticated
// mutation is refused rather than recorded with an empty user.
func requireTriageWriteUser(w http.ResponseWriter, req *http.Request) (string, bool) {
	user := getUserForRequest(req)
	if user == "" {
		failureResponse(w, http.StatusUnauthorized, "cannot determine user for triage change; authentication is required")
		return "", false
	}
	return user, true
}

func (s *Server) jsonCreateTriage(w http.ResponseWriter, req *http.Request) {
	user, ok := requireTriageWriteUser(w, req)
	if !ok {
		return
	}
	log.Infof("triage POST made by user: %s", user)
	var triage models.Triage
	if err := json.NewDecoder(req.Body).Decode(&triage); err != nil {
		log.WithError(err).Error("error parsing new triage record")
		failureResponse(w, http.StatusBadRequest, err.Error())
		return
	}
	ctx := context.WithValue(req.Context(), models.CurrentUserKey, user)
	triage, err := componentreadiness.CreateTriage(s.db.DB.WithContext(ctx), s.jiraClient, triage, req)
	if err != nil {
		failureResponse(w, http.StatusBadRequest, err.Error())
		return
	}
	api.RespondWithJSON(http.StatusOK, w, triage)
}

func (s *Server) jsonUpdateTriage(w http.ResponseWriter, req *http.Request) {
	vars := mux.Vars(req)
	idStr := vars["id"]
	triageID, err := strconv.Atoi(idStr)
	if err != nil {
		failureResponse(w, http.StatusBadRequest, "invalid ID format: "+idStr)
		return
	}

	user, ok := requireTriageWriteUser(w, req)
	if !ok {
		return
	}
	log.Infof("triage PUT made by user: %s", user)
	var triage models.Triage
	if err := json.NewDecoder(req.Body).Decode(&triage); err != nil {
		log.WithError(err).Error("error parsing new triage record")
		failureResponse(w, http.StatusBadRequest, err.Error())
		return
	}
	if triageID != int(triage.ID) { // nolint:gosec
		failureResponse(w, http.StatusBadRequest, "resource triage ID does not match URL")
		return
	}
	ctx := context.WithValue(req.Context(), models.CurrentUserKey, user)
	triage, err = componentreadiness.UpdateTriage(s.db.DB.WithContext(ctx), s.jiraClient, triage, req)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			failureResponse(w, http.StatusNotFound, fmt.Sprintf("triage %d not found", triageID))
			return
		}
		log.WithError(err).Error("error updating triage")
		failureResponse(w, http.StatusBadRequest, err.Error())
		return
	}
	api.RespondWithJSON(http.StatusOK, w, triage)
}

// forceCloseRegressionsRequest is the request body for the force close regressions endpoint.
type forceCloseRegressionsRequest struct {
	// Reason is a required user supplied explanation for force closing the triage's regressions.
	Reason string `json:"reason"`
}

func (s *Server) jsonForceCloseRegressions(w http.ResponseWriter, req *http.Request) {
	vars := mux.Vars(req)
	idStr := vars["id"]
	// ParseUint rejects negative and non-numeric IDs before we touch the database.
	triageID, err := strconv.ParseUint(idStr, 10, 64)
	if err != nil {
		failureResponse(w, http.StatusBadRequest, "invalid ID format: "+idStr)
		return
	}

	user := getUserForRequest(req)
	// Force closing records who closed each regression for attribution and audit, so we refuse to
	// proceed when we cannot determine the user rather than recording an empty ForceClosedBy.
	if strings.TrimSpace(user) == "" {
		failureResponse(w, http.StatusUnauthorized, "cannot determine user for force close request; authentication is required")
		return
	}

	var forceCloseReq forceCloseRegressionsRequest
	decoder := json.NewDecoder(req.Body)
	if err := decoder.Decode(&forceCloseReq); err != nil {
		log.WithError(err).Error("error parsing force close regressions request")
		failureResponse(w, http.StatusBadRequest, "invalid request body")
		return
	}
	// Reject any trailing data after the JSON object so bodies like {"reason":"first"}{"reason":"second"}
	// are not silently accepted with only the first object honored. A well formed body decodes to exactly
	// one value, after which the next decode must report io.EOF.
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		failureResponse(w, http.StatusBadRequest, "request body must contain a single JSON object")
		return
	}
	if strings.TrimSpace(forceCloseReq.Reason) == "" {
		failureResponse(w, http.StatusBadRequest, "reason is required to force close regressions")
		return
	}

	tracker := componentreadiness.NewPostgresRegressionStore(s.db, s.jiraClient)
	result, err := tracker.ForceCloseRegressions(uint(triageID), user, forceCloseReq.Reason) // nolint:gosec
	if err != nil {
		if errors.Is(err, componentreadiness.ErrTriageNotResolved) {
			failureResponse(w, http.StatusBadRequest, "Cannot force-close regressions for an unresolved triage. Resolve the triage first.")
			return
		}
		if errors.Is(err, gorm.ErrRecordNotFound) {
			failureResponse(w, http.StatusNotFound, fmt.Sprintf("triage %d not found", triageID))
			return
		}
		log.WithError(err).Error("error force closing regressions")
		failureResponse(w, http.StatusInternalServerError, "failed to force close regressions")
		return
	}
	componentreadiness.InjectForceCloseHATEOASLinks(result, api.GetBaseURL(req), uint(triageID)) // nolint:gosec
	api.RespondWithJSON(http.StatusOK, w, result)
}

func (s *Server) jsonForceClosePreview(w http.ResponseWriter, req *http.Request) {
	vars := mux.Vars(req)
	idStr := vars["id"]
	// ParseUint rejects negative and non-numeric IDs before we touch the database.
	triageID, err := strconv.ParseUint(idStr, 10, 64)
	if err != nil {
		failureResponse(w, http.StatusBadRequest, "invalid ID format: "+idStr)
		return
	}

	tracker := componentreadiness.NewPostgresRegressionStore(s.db, s.jiraClient)
	preview, err := tracker.ForceClosePreview(uint(triageID)) // nolint:gosec
	if err != nil {
		if errors.Is(err, componentreadiness.ErrTriageNotResolved) {
			failureResponse(w, http.StatusBadRequest, "Cannot force-close regressions for an unresolved triage. Resolve the triage first.")
			return
		}
		if errors.Is(err, gorm.ErrRecordNotFound) {
			failureResponse(w, http.StatusNotFound, fmt.Sprintf("triage %d not found", triageID))
			return
		}
		log.WithError(err).Error("error building force close preview")
		failureResponse(w, http.StatusInternalServerError, "failed to build force close preview")
		return
	}
	componentreadiness.InjectForceClosePreviewHATEOASLinks(preview, api.GetBaseURL(req))
	api.RespondWithJSON(http.StatusOK, w, preview)
}

func (s *Server) jsonDeleteTriage(w http.ResponseWriter, req *http.Request) {
	vars := mux.Vars(req)
	idStr := vars["id"]
	triageID, err := strconv.Atoi(idStr)
	if err != nil {
		failureResponse(w, http.StatusBadRequest, "invalid ID format: "+idStr)
		return
	}

	user, ok := requireTriageWriteUser(w, req)
	if !ok {
		return
	}
	log.Infof("triage DELETE made by user: %s", user)
	ctx := context.WithValue(req.Context(), models.CurrentUserKey, user)
	if err := componentreadiness.DeleteTriage(s.db.DB.WithContext(ctx), triageID); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			failureResponse(w, http.StatusNotFound, fmt.Sprintf("triage %d not found", triageID))
			return
		}
		failureResponse(w, http.StatusInternalServerError, err.Error())
		return
	}
	api.RespondWithJSON(http.StatusOK, w, nil)
}

// jsonTriagePotentialMatchingRegressions returns a json response containing potential matching regressions that to be
// added to the given triage. These are grouped by existing associated regression(s), and given a confidence level
func (s *Server) jsonTriagePotentialMatchingRegressions(w http.ResponseWriter, req *http.Request) {
	vars := mux.Vars(req)
	idStr := vars["id"]

	triageID, err := strconv.Atoi(idStr)
	if err != nil {
		failureResponse(w, http.StatusBadRequest, "invalid ID format: "+idStr)
		return
	}

	triage, err := componentreadiness.GetTriage(s.db, triageID, req, nil)
	if err != nil {
		failureResponse(w, http.StatusInternalServerError, fmt.Sprintf("error getting triages: %v", err))
		return
	}
	if triage == nil {
		failureResponse(w, http.StatusNotFound, "triage not found")
		return
	}
	viewName := req.URL.Query().Get("view")
	if viewName == "" {
		failureResponse(w, http.StatusBadRequest, "no view provided")
		return
	}
	view, ok := componentreadiness.FindViewByName(viewName, s.views.ComponentReadiness)
	if !ok {
		failureResponse(w, http.StatusBadRequest, fmt.Sprintf("view not found: %s", viewName))
		return
	}
	allReleases, err := s.getReleases(req.Context())
	if err != nil {
		failureResponse(w, http.StatusInternalServerError, err.Error())
		return
	}
	regressions, err := componentreadiness.ListRegressions(s.db, view.SampleRelease.Name, s.views.ComponentReadiness, allReleases, s.crTimeRoundingFactor, s.crTimeRoundingOffset, req)
	if err != nil {
		failureResponse(w, http.StatusInternalServerError, err.Error())
		return
	}
	regressedTests, err := s.getRegressedTestsForRegressions(req, regressions)
	if err != nil {
		failureResponse(w, http.StatusInternalServerError, err.Error())
		return
	}

	potentialMatches, err := componentreadiness.GetTriagePotentialMatches(triage, regressions, regressedTests, req)
	if err != nil {
		failureResponse(w, http.StatusInternalServerError, err.Error())
		return
	}
	api.RespondWithJSON(http.StatusOK, w, potentialMatches)
}

func (s *Server) jsonGetTriageAuditDetails(w http.ResponseWriter, req *http.Request) {
	vars := mux.Vars(req)
	idStr := vars["id"]

	triageID, err := strconv.Atoi(idStr)
	if err != nil {
		failureResponse(w, http.StatusBadRequest, "invalid ID format: "+idStr)
		return
	}

	responseAuditLogs, err := componentreadiness.GetTriageAuditDetails(s.db.DB, triageID, req)
	if err != nil {
		failureResponse(w, http.StatusInternalServerError, err.Error())
		return
	}

	api.RespondWithJSON(http.StatusOK, w, responseAuditLogs)
}

// jsonGetRegressions handles GET requests for listing component readiness regression records.
func (s *Server) jsonGetRegressions(w http.ResponseWriter, req *http.Request) {
	// Get releases for view processing
	allReleases, err := s.getReleases(req.Context())
	if err != nil {
		failureResponse(w, http.StatusInternalServerError, fmt.Sprintf("error getting releases: %v", err))
		return
	}

	// Read query parameters for listing
	view := param.SafeRead(req, "view")
	release := param.SafeRead(req, "release")
	testName := param.SafeRead(req, "test")

	// Error if both view and release are specified
	if view != "" && release != "" {
		failureResponse(w, http.StatusBadRequest, "Cannot specify both 'view' and 'release' parameters. Please use only one.")
		return
	}
	views := s.views.ComponentReadiness
	if view != "" {
		foundView := false
		for _, v := range s.views.ComponentReadiness {
			if v.Name == view {
				views = []crview.View{v}
				release = v.SampleRelease.Name
				foundView = true
				break
			}
		}
		if !foundView {
			failureResponse(w, http.StatusBadRequest, fmt.Sprintf("View '%s' not found in views", view))
			return
		}
	}

	var regressions []models.TestRegression
	if testName != "" {
		regressions, err = componentreadiness.GetRegressionsForTest(s.db, release, testName, views, allReleases, s.crTimeRoundingFactor, s.crTimeRoundingOffset, req)
	} else {
		regressions, err = componentreadiness.ListRegressions(s.db, release, views, allReleases, s.crTimeRoundingFactor, s.crTimeRoundingOffset, req)
	}
	if err != nil {
		failureResponse(w, http.StatusInternalServerError, err.Error())
		return
	}
	api.RespondWithJSON(http.StatusOK, w, regressions)
}

// jsonGetRegressionByID handles GET requests for a specific component readiness regression record by ID.
func (s *Server) jsonGetRegressionByID(w http.ResponseWriter, req *http.Request) {
	vars := mux.Vars(req)
	idStr := vars["id"]

	regressionID, err := strconv.Atoi(idStr)
	if err != nil {
		failureResponse(w, http.StatusBadRequest, "invalid ID format: "+idStr)
		return
	}

	// Get releases for view processing
	allReleases, err := s.getReleases(req.Context())
	if err != nil {
		failureResponse(w, http.StatusInternalServerError, fmt.Sprintf("error getting releases: %v", err))
		return
	}

	regression, err := componentreadiness.GetRegression(s.db, regressionID, s.views.ComponentReadiness, allReleases, s.crTimeRoundingFactor, s.crTimeRoundingOffset, req)
	if err != nil {
		failureResponse(w, http.StatusInternalServerError, err.Error())
		return
	}
	if regression == nil {
		failureResponse(w, http.StatusNotFound, "regression not found")
		return
	}
	api.RespondWithJSON(http.StatusOK, w, regression)
}

// jsonRegressionPotentialMatchingTriages finds the triage entries that currently have regressions that match
// the regression in question. These matches are based on test name and last failure time similarity.
func (s *Server) jsonRegressionPotentialMatchingTriages(w http.ResponseWriter, req *http.Request) {
	vars := mux.Vars(req)
	idStr := vars["id"]

	regressionID, err := strconv.Atoi(idStr)
	if err != nil {
		failureResponse(w, http.StatusBadRequest, "invalid ID format: "+idStr)
		return
	}
	// Get releases for view processing
	allReleases, err := s.getReleases(req.Context())
	if err != nil {
		failureResponse(w, http.StatusInternalServerError, fmt.Sprintf("error getting releases: %v", err))
		return
	}
	regression, err := componentreadiness.GetRegression(s.db, regressionID, s.views.ComponentReadiness, allReleases, s.crTimeRoundingFactor, s.crTimeRoundingOffset, req)
	if err != nil {
		failureResponse(w, http.StatusInternalServerError, fmt.Sprintf("error getting regression: %v", err))
	}
	// Potential matches retain historical candidates independently of listing archival.
	triages, err := componentreadiness.ListTriages(s.db, req, true, nil)
	if err != nil {
		failureResponse(w, http.StatusInternalServerError, fmt.Sprintf("failed to list triages: %v", err))
		return
	}
	matches, err := componentreadiness.GetRegressionPotentialMatchingTriages(*regression, triages, req)
	if err != nil {
		failureResponse(w, http.StatusInternalServerError, fmt.Sprintf("failed to list potential matches: %v", err))
	}
	api.RespondWithJSON(http.StatusOK, w, matches)
}

// jsonFileJiraBug allows for a Jira "OCPBUGS" card to be created for the given FileBugRequest
// If successful, the response is a jsonified FileBugResponse
func (s *Server) jsonFileJiraBug(w http.ResponseWriter, req *http.Request) {
	switch req.Method {
	case http.MethodPost:
		if s.jiraClient == nil {
			log.Warn("jira client not initialized, will not create jira bug, dry run only")
		}

		user := getUserForRequest(req)
		if user == "" {
			failureResponse(w, http.StatusUnauthorized, "User authentication required")
			return
		}
		log.Infof("jira bug creation requested by user: %s", user)

		var bugRequest util.FileBugRequest
		if err := json.NewDecoder(req.Body).Decode(&bugRequest); err != nil {
			log.WithError(err).Error("error parsing jira bug request")
			failureResponse(w, http.StatusBadRequest, fmt.Sprintf("Invalid JSON: %s", err.Error()))
			return
		}

		var validationErrors []string
		if bugRequest.Summary == "" {
			validationErrors = append(validationErrors, "Summary is required")
		}
		if bugRequest.Description == "" {
			validationErrors = append(validationErrors, "Description is required")
		}
		if len(bugRequest.AffectsVersions) == 0 {
			validationErrors = append(validationErrors, "AffectsVersions is required")
		}
		if bugRequest.ComponentID == "" && len(bugRequest.Components) == 0 {
			validationErrors = append(validationErrors, "At least one Component is required when there is no computed component ID available")
		}

		if len(validationErrors) > 0 {
			failureResponse(w, http.StatusBadRequest, strings.Join(validationErrors, "; "))
			return
		}

		issue, err := util.PopulateJiraIssue(s.jiraClient, bugRequest, user)
		if err != nil && s.jiraClient != nil {
			failureResponse(w, http.StatusInternalServerError, err.Error())
			return
		}

		var createdIssue *jira.Issue
		dryRun := false
		if s.jiraClient != nil {
			var res *jira.Response
			var err error
			createdIssue, res, err = s.jiraClient.Issue.Create(&issue)
			if err != nil {
				logJiraError(res, err)
				failureResponse(w, http.StatusBadRequest, fmt.Sprintf("couldn't create jira issue: %s", err.Error()))
				return
			}
		} else {
			// No jiraClient, results in dry run for local development and testing
			issue.Key = "OCPBUGS-1234"
			createdIssue = &issue
			dryRun = true
		}

		log.Infof("created jira issue %s for user %s (dryrun:%v)", createdIssue.Key, user, dryRun)

		jiraURL := fmt.Sprintf("https://redhat.atlassian.net/browse/%s", createdIssue.Key)
		response := util.FileBugResponse{
			Success: true,
			DryRun:  dryRun,
			JiraKey: createdIssue.Key,
			JiraURL: jiraURL,
		}
		api.RespondWithJSON(http.StatusOK, w, response)
	case http.MethodOptions:
		// TODO(sgoeddel): should we enable CORS? If so, we will have to do some special logic to allow localhost as well until gorilla is utilized
		// w.Header().Set("Access-Control-Allow-Origin", "https://sippy-auth.dptools.openshift.org")
		w.Header().Set("Access-Control-Allow-Methods", "POST, OPTIONS")
		api.RespondWithJSON(http.StatusOK, w, nil)
	default:
		failureResponse(w, http.StatusMethodNotAllowed, "Only POST method is allowed")
		return
	}
}

func logJiraError(response *jira.Response, err error) {
	body, readErr := io.ReadAll(response.Body)
	if readErr != nil {
		log.WithError(readErr).Errorf("error reading response body. original error is: %v", err)
	} else {
		log.WithError(err).Errorf("error creating or updating jira issue: %q", body)
	}
}

// queryJobArtifacts is an API to query GCS for artifacts from a set of job runs. Parameters:
// - prowJobRuns (required): a comma-separated list of prow job run IDs to query
// - pathGlob (required): a glob pattern to match against the GCS path (ref. https://cloud.google.com/storage/docs/json_api/v1/objects/list#list-object-glob)
// - textContains: a string to search for in the contents of the artifacts, returning the containing line
// - textRegex: a regex string to match in the contents of the artifacts, returning the matching line
// - beforeContext: a positive integer indicating how many lines before the matched line to return
// - afterContext: a positive integer indicating how many lines after the matched line to return
// - maxFileMatches: a positive integer indicating maximum number of matches to return per file
// Returns a JSON jobartifacts.QueryResponse object listing the job runs, the artifacts that matched the glob,
// and (optionally) lines within those artifacts that matched. Errors that occurred are also listed per job run.
// To prevent (accidental) DoS, the number of artifacts and matches returned are limited.
func (s *Server) queryJobArtifacts(w http.ResponseWriter, req *http.Request) {
	if s.gcsClient == nil {
		typedFailureResponse(w, http.StatusServiceUnavailable, APIConfigError, "", "server not configured for GCS, unable to use this API")
		return
	}

	contentMatcher, failed := contentMatcherFromParams(w, req)
	if failed {
		return
	}

	q := &jobartifacts.JobArtifactQuery{
		GcsClient:      s.gcsClient,
		DbClient:       s.db,
		Cache:          s.cache,
		JobRunIDs:      []int64{},
		ContentMatcher: contentMatcher,
	}

	jobRunIDStr := param.SafeRead(req, "prowJobRuns")
	if jobRunIDStr == "" {
		typedFailureResponse(w, http.StatusBadRequest, ParameterMissing, "prowJobRuns",
			"required parameter is missing")
		return
	}
	for _, jobRunIDStr := range strings.Split(jobRunIDStr, ",") {
		id, err := strconv.ParseInt(jobRunIDStr, 10, 64)
		if err != nil {
			typedFailureResponse(w, http.StatusBadRequest, ParameterInvalid, "prowJobRuns",
				fmt.Sprintf("unable to parse prowJobRuns id %q: %s", id, err.Error()))
			return
		}
		q.JobRunIDs = append(q.JobRunIDs, id)
	}

	q.PathGlob = param.SafeRead(req, "pathGlob")
	if q.PathGlob == "" {
		typedFailureResponse(w, http.StatusBadRequest, ParameterMissing, "pathGlob",
			"required parameter is missing")
		return
	}

	// The query looks good to run
	result := s.jobartifactsManager.Query(req.Context(), q)
	// But there's one user input we can't validate without querying: pathGlob. Look for that error and treat it as a bad request.
	if len(result.JobRuns) == 0 && len(result.Errors) > 0 && strings.HasPrefix(result.Errors[0].Error, "googleapi: Error 400: Glob pattern") {
		// the pattern is built differently per run, but a single failure should be representative for all
		typedFailureResponse(w, http.StatusBadRequest, ParameterInvalid, "pathGlob", "invalid pattern according to "+result.Errors[0].Error)
		return
	}
	// The request is good, return as OK; even if we fail at getting results, just note errors
	api.RespondWithJSON(http.StatusOK, w, result)
}

func contentMatcherFromParams(w http.ResponseWriter, req *http.Request) (contentMatcher jobartifacts.ContentMatcher, failed bool) {
	if contains := param.SafeRead(req, "textContains"); contains != "" {
		contextBefore, contextAfter, maxMatches, errs := jobartifacts.ParseLineMatcherParams(req)
		if contentMatcherParamFailure(w, errs) {
			return nil, true
		}
		contentMatcher = jobartifacts.NewStringMatcher(contains, contextBefore, contextAfter, maxMatches)
	} else if regexStr := param.SafeRead(req, "textRegex"); regexStr != "" {
		re, err := regexp.Compile(regexStr)
		if err != nil {
			typedFailureResponse(w, http.StatusBadRequest, ParameterInvalid, "textRegex", fmt.Sprintf("error parsing regex: %q", err))
			return nil, true
		}
		contextBefore, contextAfter, maxMatches, errs := jobartifacts.ParseLineMatcherParams(req)
		if contentMatcherParamFailure(w, errs) {
			return nil, true
		}
		contentMatcher = jobartifacts.NewRegexMatcher(re, contextBefore, contextAfter, maxMatches)
	}

	return // nil matcher means don't bother reading the artifacts, just return metadata without any matching
}

func contentMatcherParamFailure(w http.ResponseWriter, errs map[string]error) (failed bool) {
	if len(errs) == 0 {
		return false
	}
	response := map[string]interface{}{
		"code":      http.StatusBadRequest,
		"errorType": ParameterInvalid,
	}
	for name, err := range errs {
		response[name] = err.Error()  // include all the errors if multiple
		response["errorParam"] = name // but only one will be "the" error
		response["message"] = err.Error()
	}
	api.RespondWithJSON(http.StatusBadRequest, w, response)
	return true
}

func (s *Server) requireCapabilities(capabilities []string, implFn func(w http.ResponseWriter, req *http.Request)) func(http.ResponseWriter, *http.Request) {
	if s.hasCapabilities(capabilities) {
		return implFn
	}

	return func(w http.ResponseWriter, req *http.Request) {
		failureResponse(w, http.StatusNotImplemented, "This Sippy server is not capable of responding to this request.")
	}
}

func (s *Server) rateLimit(endpointPath string, maxRequests int, period time.Duration, handler func(w http.ResponseWriter, r *http.Request)) func(http.ResponseWriter, *http.Request) {
	// Initialize rate limiter map if needed
	if s.rateLimiters == nil {
		s.rateLimiters = make(map[string]*rateLimiter)
	}

	// Create or get rate limiter for this endpoint
	if s.rateLimiters[endpointPath] == nil {
		s.rateLimiters[endpointPath] = &rateLimiter{
			maxRequests: maxRequests,
			period:      period,
		}
	}

	rl := s.rateLimiters[endpointPath]

	return func(w http.ResponseWriter, r *http.Request) {
		if !rl.allow() {
			failureResponse(w, http.StatusTooManyRequests, fmt.Sprintf("Rate limit exceeded. Maximum %d requests per %s. Please try again later.", maxRequests, period))
			return
		}
		handler(w, r)
	}
}

// Handler builds the API and frontend routes with the configured capabilities and identity middleware.
func (s *Server) Handler() http.Handler {
	s.determineCapabilities()

	router := mux.NewRouter()
	router.StrictSlash(true)

	// Handle serving React version of frontend with support for browser router, i.e. anything not found
	// goes to index.html.  Uses "/sippy-ng" (no trailing slash) so that a bare
	// /sippy-ng request is captured and redirected to /sippy-ng/ instead of 404-ing.
	router.PathPrefix("/sippy-ng").HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/sippy-ng" {
			target := "/sippy-ng/"
			if r.URL.RawQuery != "" {
				target += "?" + r.URL.RawQuery
			}
			http.Redirect(w, r, target, http.StatusMovedPermanently) //nolint:gosec // G710: path is fixed to /sippy-ng/, only the query string is user-supplied
			return
		}
		fs := s.sippyNG
		if r.URL.Path != "/sippy-ng/" {
			fullPath := strings.TrimPrefix(r.URL.Path, "/sippy-ng/")
			if _, err := fs.Open(fullPath); err != nil {
				if !os.IsNotExist(err) {
					w.WriteHeader(http.StatusNotFound)
					w.Header().Set("Content-Type", "text/plain")
					if _, err := fmt.Fprintf(w, "404 Not Found: %s", fullPath); err != nil { //nolint:gosec // G705: Content-Type is text/plain (set on line above), browsers will not execute script in plain text
						log.WithError(err).Warningf("could not write response")
					}
					return
				}
				r.URL.Path = "/sippy-ng/"
			}
		}
		http.StripPrefix("/sippy-ng/", http.FileServer(http.FS(fs))).ServeHTTP(w, r)
	})

	router.PathPrefix("/static/").Handler(http.FileServer(http.FS(s.static)))

	type apiEndpoints struct {
		EndpointPath      string                                       `json:"path"`
		Description       string                                       `json:"description"`
		Capabilities      []string                                     `json:"required_capabilities"`
		CacheTime         time.Duration                                `json:"cache_time"`
		Methods           []string                                     `json:"methods,omitempty"`
		HandlerFunc       func(w http.ResponseWriter, r *http.Request) `json:"-"`
		RateLimitRequests int                                          `json:"-"` // Maximum number of requests
		RateLimitPeriod   time.Duration                                `json:"-"` // Time period for rate limit
	}

	var endpoints []apiEndpoints
	endpoints = []apiEndpoints{
		{
			EndpointPath: "/api",
			Description:  "API docs",
			Methods:      []string{http.MethodGet},
			HandlerFunc: func(w http.ResponseWriter, r *http.Request) {
				var availableEndpoints []apiEndpoints
				for _, ep := range endpoints {
					if s.hasCapabilities(ep.Capabilities) {
						availableEndpoints = append(availableEndpoints, ep)
					}
				}
				api.RespondWithJSON(http.StatusOK, w, availableEndpoints)
			},
		},
		{
			EndpointPath: "/api/job/run/summary",
			Description:  "Returns raw job run summary data including test failures and cluster operators",
			Capabilities: []string{LocalDBCapability},
			HandlerFunc:  s.jsonJobRunSummary,
		},
		{
			EndpointPath: "/api/job/run/payload",
			Description:  "Returns the payload a job run was using",
			Capabilities: []string{LocalDBCapability},
			HandlerFunc:  s.jsonJobRunPayload,
			CacheTime:    4 * time.Hour,
		},
		{
			EndpointPath: "/api/autocomplete/{field}",
			Description:  "Autocompletes queries",
			Capabilities: []string{LocalDBCapability},
			HandlerFunc:  s.jsonAutocompleteFromDB,
		},
		{
			EndpointPath: "/api/jobs",
			Description:  "Returns a list of jobs",
			Capabilities: []string{LocalDBCapability},
			HandlerFunc:  s.jsonJobsReportFromDB,
		},
		{
			EndpointPath: "/api/jobs/runs",
			Description:  "Returns a report of job runs",
			Capabilities: []string{LocalDBCapability},
			HandlerFunc:  s.jsonJobRunsReportFromDB,
		},
		{
			EndpointPath: "/api/jobs/runs/risk_analysis",
			Description:  "Analyzes risks of job runs",
			Capabilities: []string{LocalDBCapability},
			HandlerFunc:  s.jsonJobRunRiskAnalysis,
		},
		{
			EndpointPath: "/api/jobs/runs/intervals",
			Description:  "Reports intervals of job runs",
			Capabilities: []string{LocalDBCapability},
			CacheTime:    4 * time.Hour,
			HandlerFunc:  s.jsonJobRunIntervals,
		},
		{
			EndpointPath: "/api/jobs/runs/events",
			Description:  "Returns Kubernetes events from job run artifacts (events.json)",
			Capabilities: []string{LocalDBCapability},
			CacheTime:    4 * time.Hour,
			HandlerFunc:  s.jsonJobRunEvents,
		},
		{
			EndpointPath: "/api/jobs/analysis",
			Description:  "Analyzes jobs from the database",
			Capabilities: []string{LocalDBCapability},
			HandlerFunc:  s.jsonJobsAnalysisFromDB,
		},
		{
			EndpointPath: "/api/jobs/details",
			Description:  "Reports details of jobs",
			Capabilities: []string{LocalDBCapability},
			HandlerFunc:  s.jsonJobsDetailsReportFromDB,
		},
		{
			EndpointPath: "/api/jobs/bugs",
			Description:  "Reports bugs related to jobs",
			Capabilities: []string{LocalDBCapability},
			HandlerFunc:  s.jsonJobBugsFromDB,
		},
		{
			EndpointPath: "/api/jobs/artifacts",
			Description:  "Queries job artifacts and their contents",
			Capabilities: []string{LocalDBCapability},
			HandlerFunc:  s.queryJobArtifacts,
		},
		{
			EndpointPath: "/api/jobs/labels",
			Description:  "List all job run label definitions",
			Methods:      []string{http.MethodGet},
			Capabilities: []string{LocalDBCapability},
			HandlerFunc:  s.jsonListLabels,
		},
		{
			EndpointPath: "/api/jobs/labels",
			Description:  "Create a new job run label definition",
			Methods:      []string{http.MethodPost},
			Capabilities: []string{LocalDBCapability, WriteEndpointsCapability},
			HandlerFunc:  s.jsonCreateLabel,
		},
		{
			EndpointPath: "/api/jobs/labels/{id}",
			Description:  "Get a specific job run label definition",
			Methods:      []string{http.MethodGet},
			Capabilities: []string{LocalDBCapability},
			HandlerFunc:  s.jsonGetLabel,
		},
		{
			EndpointPath: "/api/jobs/labels/{id}",
			Description:  "Update a job run label definition",
			Methods:      []string{http.MethodPut},
			Capabilities: []string{LocalDBCapability, WriteEndpointsCapability},
			HandlerFunc:  s.jsonUpdateLabel,
		},
		{
			EndpointPath: "/api/jobs/labels/{id}",
			Description:  "Delete a job run label definition",
			Methods:      []string{http.MethodDelete},
			Capabilities: []string{LocalDBCapability, WriteEndpointsCapability},
			HandlerFunc:  s.jsonDeleteLabel,
		},
		{
			EndpointPath: "/api/jobs/symptoms",
			Description:  "List all job run symptom definitions",
			Methods:      []string{http.MethodGet},
			Capabilities: []string{LocalDBCapability},
			HandlerFunc:  s.jsonListSymptoms,
		},
		{
			EndpointPath: "/api/jobs/symptoms",
			Description:  "Create a new job run symptom definition",
			Methods:      []string{http.MethodPost},
			Capabilities: []string{LocalDBCapability, WriteEndpointsCapability},
			HandlerFunc:  s.jsonCreateSymptom,
		},
		{
			EndpointPath: "/api/jobs/symptoms/{id}",
			Description:  "Get a specific job run symptom definition",
			Methods:      []string{http.MethodGet},
			Capabilities: []string{LocalDBCapability},
			HandlerFunc:  s.jsonGetSymptom,
		},
		{
			EndpointPath: "/api/jobs/symptoms/{id}",
			Description:  "Update a job run symptom definition",
			Methods:      []string{http.MethodPut},
			Capabilities: []string{LocalDBCapability, WriteEndpointsCapability},
			HandlerFunc:  s.jsonUpdateSymptom,
		},
		{
			EndpointPath: "/api/jobs/symptoms/{id}",
			Description:  "Delete a job run symptom definition",
			Methods:      []string{http.MethodDelete},
			Capabilities: []string{LocalDBCapability, WriteEndpointsCapability},
			HandlerFunc:  s.jsonDeleteSymptom,
		},
		{
			EndpointPath: "/api/jobs/runs/reevaluate",
			Description:  "Re-evaluate symptom matches for specified job runs",
			Methods:      []string{http.MethodPost},
			Capabilities: []string{LocalDBCapability, WriteEndpointsCapability},
			HandlerFunc:  s.jsonReEvaluateJobRunSymptoms,
		},
		{
			EndpointPath: "/api/jobs/runs/reevaluate/{batch_id}",
			Description:  "Get status of an async symptom re-evaluation batch",
			Methods:      []string{http.MethodGet},
			Capabilities: []string{LocalDBCapability},
			HandlerFunc:  s.jsonGetReEvaluateBatchStatus,
		},
		{
			EndpointPath: "/api/jobs/runs/reevaluate/{batch_id}",
			Description:  "Cancel an in-flight symptom re-evaluation batch",
			Methods:      []string{http.MethodDelete},
			Capabilities: []string{LocalDBCapability, WriteEndpointsCapability},
			HandlerFunc:  s.jsonCancelReEvaluateBatch,
		},
		{
			EndpointPath: "/api/job_variants",
			Description:  "Reports all job variants",
			Capabilities: []string{ComponentReadinessCapability},
			HandlerFunc:  s.jsonJobVariants,
		},
		{
			EndpointPath: "/api/pull_requests",
			Description:  "Reports on pull requests",
			Capabilities: []string{LocalDBCapability},
			CacheTime:    1 * time.Hour,
			HandlerFunc:  s.jsonPullRequestsReportFromDB,
		},
		{
			EndpointPath: "/api/pull_requests/test_results",
			Description:  "Fetches test results for a specific pull request from PostgreSQL (presubmit and /payload jobs)",
			Capabilities: []string{LocalDBCapability},
			HandlerFunc:  s.jsonPullRequestTestResults,
			CacheTime:    1 * time.Minute,
		},
		{
			EndpointPath: "/api/repositories",
			Description:  "Reports on repositories",
			Capabilities: []string{LocalDBCapability},
			HandlerFunc:  s.jsonRepositoriesReportFromDB,
		},
		{
			EndpointPath: "/api/tests",
			Description:  "Reports on tests",
			Capabilities: []string{LocalDBCapability},
			HandlerFunc:  s.jsonTestsReportFromDB,
		},
		{
			EndpointPath: "/api/tests/v2",
			Description:  "Reports on tests",
			Capabilities: []string{LocalDBCapability},
			HandlerFunc:  s.jsonTestsReportFromBigQuery,
		},
		{
			EndpointPath: "/api/tests/details",
			Description:  "Details of tests",
			Capabilities: []string{LocalDBCapability},
			CacheTime:    1 * time.Hour,
			HandlerFunc:  s.jsonTestDetailsReportFromDB,
		},
		{
			EndpointPath: "/api/tests/analysis/overall",
			Description:  "Overall analysis of tests",
			Capabilities: []string{LocalDBCapability},
			CacheTime:    1 * time.Hour,
			HandlerFunc:  s.jsonTestAnalysisOverallFromDB,
		},
		{
			EndpointPath: "/api/tests/analysis/variants",
			Description:  "Analysis of test by variants",
			Capabilities: []string{LocalDBCapability},
			CacheTime:    1 * time.Hour,
			HandlerFunc:  s.jsonTestAnalysisByVariantFromDB,
		},
		{
			EndpointPath: "/api/tests/analysis/jobs",
			Description:  "Analysis of tests by job",
			Capabilities: []string{LocalDBCapability},
			CacheTime:    1 * time.Hour,
			HandlerFunc:  s.jsonTestAnalysisByJobFromDB,
		},
		{
			EndpointPath: "/api/tests/bugs",
			Description:  "Reports bugs in tests",
			Capabilities: []string{LocalDBCapability},
			CacheTime:    1 * time.Hour,
			HandlerFunc:  s.jsonTestBugsFromDB,
		},
		{
			EndpointPath: "/api/tests/outputs",
			Description:  "Outputs of tests",
			Capabilities: []string{LocalDBCapability},
			CacheTime:    1 * time.Hour,
			HandlerFunc:  s.jsonTestOutputsFromDB,
		},
		{
			EndpointPath: "/api/tests/recent_failures",
			Description:  "Lists tests that recently started failing with configurable time windows",
			Capabilities: []string{LocalDBCapability},
			CacheTime:    1 * time.Hour,
			HandlerFunc:  s.jsonGetRecentTestFailures,
		},
		{
			EndpointPath:      "/api/tests/v2/runs",
			Description:       "Test runs from BigQuery with optional filtering by prow job run IDs and job names",
			Capabilities:      []string{ComponentReadinessCapability},
			CacheTime:         1 * time.Hour,
			HandlerFunc:       s.jsonTestRunsAndOutputsFromBigQuery,
			RateLimitRequests: 25,
			RateLimitPeriod:   1 * time.Hour,
		},
		{
			EndpointPath:      "/api/jobs/runs/disruption",
			Description:       "Returns per-run backend disruption seconds from BigQuery",
			Capabilities:      []string{ComponentReadinessCapability},
			CacheTime:         1 * time.Hour,
			HandlerFunc:       s.jsonBackendDisruptionByRun,
			RateLimitRequests: 50,
			RateLimitPeriod:   1 * time.Hour,
		},
		{
			EndpointPath:      disruptionScanPath,
			Description:       "Scans disruption percentiles against alert-parity rules for the latest or an as_of report date",
			Capabilities:      disruptionScanCapabilities,
			HandlerFunc:       s.jsonDisruptionScan,
			Methods:           []string{http.MethodGet},
			RateLimitRequests: 50,
			RateLimitPeriod:   1 * time.Hour,
		},
		{
			EndpointPath:      disruptionScanPath,
			Description:       "Updates episodes from the current disruption report",
			Capabilities:      episodeWriteCapabilities,
			HandlerFunc:       s.jsonApplyDisruptionScan,
			Methods:           []string{http.MethodPost},
			RateLimitRequests: 50,
			RateLimitPeriod:   time.Hour,
		},
		{
			EndpointPath: disruptionEpisodesPath,
			Description:  "Lists disruption episodes by latest severity",
			Capabilities: episodeReadCapabilities,
			HandlerFunc:  s.jsonDisruptionEpisodes,
			Methods:      []string{http.MethodGet},
		},
		{
			EndpointPath: disruptionEpisodesPath + "/{id}",
			Description:  "Reads a disruption episode and its history",
			Capabilities: episodeReadCapabilities,
			HandlerFunc:  s.jsonDisruptionEpisode,
			Methods:      []string{http.MethodGet},
		},
		{
			EndpointPath: disruptionEpisodesPath + "/{id}",
			Description:  "Updates a disruption episode",
			Capabilities: episodeWriteCapabilities,
			HandlerFunc:  s.jsonUpdateDisruptionEpisode,
			Methods:      []string{http.MethodPatch},
		},
		{
			EndpointPath: disruptionEpisodesPath + "/{id}/investigations",
			Description:  "Records an investigation for a disruption episode",
			Capabilities: episodeWriteCapabilities,
			HandlerFunc:  s.jsonRecordDisruptionInvestigation,
			Methods:      []string{http.MethodPost},
		},
		{
			EndpointPath: "/api/tests/durations",
			Description:  "Durations of tests",
			Capabilities: []string{LocalDBCapability},
			CacheTime:    1 * time.Hour,
			HandlerFunc:  s.jsonTestDurationsFromDB,
		},
		{
			EndpointPath: "/api/tests/capabilities",
			Description:  "Returns list of available test capabilities",
			Capabilities: []string{ComponentReadinessCapability},
			CacheTime:    1 * time.Hour,
			HandlerFunc:  s.jsonTestCapabilitiesFromDB,
		},
		{
			EndpointPath: "/api/tests/lifecycles",
			Description:  "Returns list of available test lifecycles",
			Capabilities: []string{ComponentReadinessCapability},
			CacheTime:    1 * time.Hour,
			HandlerFunc:  s.jsonTestLifecyclesFromDB,
		},
		{
			EndpointPath: "/api/install",
			Description:  "Reports on installations",
			Capabilities: []string{LocalDBCapability},
			CacheTime:    1 * time.Hour,
			HandlerFunc:  s.jsonInstallReportFromDB,
		},
		{
			EndpointPath: "/api/upgrade",
			Description:  "Reports on upgrades",
			Capabilities: []string{LocalDBCapability},
			CacheTime:    1 * time.Hour,
			HandlerFunc:  s.jsonUpgradeReportFromDB,
		},
		{
			EndpointPath: "/api/releases",
			Description:  "Reports on releases",
			Capabilities: []string{},
			HandlerFunc:  s.jsonReleasesReportFromDB,
		},
		{
			EndpointPath: "/api/health/build_cluster/analysis",
			Description:  "Analyzes build cluster health",
			Capabilities: []string{LocalDBCapability, BuildClusterCapability},
			HandlerFunc:  s.jsonBuildClusterHealthAnalysis,
		},
		{
			EndpointPath: "/api/health/build_cluster",
			Description:  "Reports health of build cluster",
			Capabilities: []string{LocalDBCapability, BuildClusterCapability},
			HandlerFunc:  s.jsonBuildClusterHealth,
		},
		{
			EndpointPath: "/api/health",
			Description:  "Reports general health from DB",
			Capabilities: []string{LocalDBCapability},
			CacheTime:    1 * time.Hour,
			HandlerFunc:  s.jsonHealthReportFromDB,
		},
		{
			EndpointPath: "/api/variants",
			Description:  "Reports on variants",
			Capabilities: []string{LocalDBCapability},
			HandlerFunc:  s.jsonVariantsReportFromDB,
		},
		{
			EndpointPath: "/api/report_date",
			Description:  "Displays report date",
			HandlerFunc:  s.printReportDate,
		},
		{
			EndpointPath: "/api/component_readiness",
			Description:  "Reports component readiness",
			Capabilities: []string{ComponentReadinessCapability},
			HandlerFunc:  s.jsonComponentReport,
		},
		{
			EndpointPath: "/api/component_readiness/test_details",
			Description:  "Reports test details for component readiness",
			Capabilities: []string{ComponentReadinessCapability},
			HandlerFunc:  s.jsonComponentReportTestDetails,
		},
		{
			EndpointPath: "/api/component_readiness/variants",
			Description:  "Reports test variants for component readiness from BigQuery",
			Capabilities: []string{ComponentReadinessCapability},
			HandlerFunc:  s.jsonComponentTestVariantsFromBigQuery,
		},
		{
			EndpointPath: "/api/component_readiness/views",
			Description:  "Lists all predefined server-side views over ComponentReadiness data",
			Capabilities: []string{ComponentReadinessCapability},
			HandlerFunc:  s.jsonComponentReadinessViews,
		},
		{
			EndpointPath: "/api/component_readiness/triages",
			Description:  "List component readiness regression triage records",
			Methods:      []string{http.MethodGet},
			Capabilities: []string{LocalDBCapability, ComponentReadinessCapability},
			HandlerFunc:  s.jsonGetTriages,
		},
		{
			EndpointPath: "/api/component_readiness/triages",
			Description:  "Create component readiness regression triage record",
			Methods:      []string{http.MethodPost},
			Capabilities: []string{LocalDBCapability, ComponentReadinessCapability, WriteEndpointsCapability},
			HandlerFunc:  s.jsonCreateTriage,
		},
		{
			EndpointPath: "/api/component_readiness/triages/{id}",
			Description:  "Get specific component readiness regression triage record",
			Methods:      []string{http.MethodGet},
			Capabilities: []string{LocalDBCapability, ComponentReadinessCapability},
			HandlerFunc:  s.jsonGetTriageByID,
		},
		{
			EndpointPath: "/api/component_readiness/triages/{id}",
			Description:  "Update component readiness regression triage record",
			Methods:      []string{http.MethodPut},
			Capabilities: []string{LocalDBCapability, ComponentReadinessCapability, WriteEndpointsCapability},
			HandlerFunc:  s.jsonUpdateTriage,
		},
		{
			EndpointPath: "/api/component_readiness/triages/{id}",
			Description:  "Delete component readiness regression triage record",
			Methods:      []string{http.MethodDelete},
			Capabilities: []string{LocalDBCapability, ComponentReadinessCapability, WriteEndpointsCapability},
			HandlerFunc:  s.jsonDeleteTriage,
		},
		{
			EndpointPath: "/api/component_readiness/triages/{id}/force_close_regressions",
			Description:  "Force close the open regressions that existed at a resolved triage's resolution time so they are excluded from the regression reuse window",
			Methods:      []string{http.MethodPost},
			Capabilities: []string{LocalDBCapability, ComponentReadinessCapability, WriteEndpointsCapability},
			HandlerFunc:  s.jsonForceCloseRegressions,
		},
		{
			EndpointPath: "/api/component_readiness/triages/{id}/force_close_preview",
			Description:  "Preview which regressions would be force closed for a resolved triage, with failure gap data, without modifying anything",
			Methods:      []string{http.MethodGet},
			Capabilities: []string{LocalDBCapability, ComponentReadinessCapability},
			HandlerFunc:  s.jsonForceClosePreview,
		},
		{
			EndpointPath: "/api/component_readiness/triages/{id}/matches",
			Description:  "List potential matching regressions for a given triage.",
			Methods:      []string{http.MethodGet},
			Capabilities: []string{LocalDBCapability, ComponentReadinessCapability},
			HandlerFunc:  s.jsonTriagePotentialMatchingRegressions,
		},
		{
			EndpointPath: "/api/component_readiness/triages/{id}/audit",
			Description:  "Get audit logs for a given triage.",
			Methods:      []string{http.MethodGet},
			Capabilities: []string{LocalDBCapability, ComponentReadinessCapability},
			HandlerFunc:  s.jsonGetTriageAuditDetails,
		},
		{
			EndpointPath: "/api/component_readiness/regressions",
			Description:  "List component readiness test regressions. Supports view OR release query parameters (not both). Optional test parameter filters by exact test name.",
			Capabilities: []string{LocalDBCapability, ComponentReadinessCapability},
			HandlerFunc:  s.jsonGetRegressions,
		},
		{
			EndpointPath: "/api/component_readiness/regressions/{id}",
			Description:  "Get specific component readiness regression record",
			Methods:      []string{http.MethodGet},
			Capabilities: []string{LocalDBCapability, ComponentReadinessCapability},
			HandlerFunc:  s.jsonGetRegressionByID,
		},
		{
			EndpointPath: "/api/component_readiness/regressions/{id}/matches",
			Description:  "List potential matching regressions for a given triage.",
			Methods:      []string{http.MethodGet},
			Capabilities: []string{LocalDBCapability, ComponentReadinessCapability},
			HandlerFunc:  s.jsonRegressionPotentialMatchingTriages,
		},
		{
			EndpointPath: "/api/component_readiness/bugs",
			Description:  "Create Jira Bugs from component readiness",
			Capabilities: []string{WriteEndpointsCapability, ComponentReadinessCapability},
			HandlerFunc:  s.jsonFileJiraBug,
		},
		{
			EndpointPath: "/api/capabilities",
			Description:  "Lists available API capabilities",
			Capabilities: []string{},
			HandlerFunc:  s.jsonCapabilitiesReport,
		},
		{
			EndpointPath: "/api/releases/health",
			Description:  "Reports health of releases",
			Capabilities: []string{LocalDBCapability},
			HandlerFunc:  s.jsonReleaseHealthReport,
		},
		{
			EndpointPath: "/api/releases/tags/events",
			Description:  "Lists events for release tags",
			Capabilities: []string{LocalDBCapability},
			HandlerFunc:  s.jsonReleaseTagsEvent,
		},
		{
			EndpointPath: "/api/releases/tags",
			Description:  "Lists release tags",
			Capabilities: []string{LocalDBCapability},
			HandlerFunc:  s.jsonReleaseTagsReport,
		},
		{
			EndpointPath: "/api/releases/pull_requests",
			Description:  "Reports pull requests for releases",
			Capabilities: []string{LocalDBCapability},
			HandlerFunc:  s.jsonReleasePullRequestsReport,
		},
		{
			EndpointPath: "/api/releases/job_runs",
			Description:  "Lists job runs for releases",
			Capabilities: []string{LocalDBCapability},
			HandlerFunc:  s.jsonListPayloadJobRuns,
		},
		{
			EndpointPath: "/api/incidents",
			Description:  "Reports incident events",
			Capabilities: []string{LocalDBCapability},
			HandlerFunc:  s.jsonIncidentEvent,
		},
		{
			EndpointPath: "/api/releases/test_failures",
			Description:  "Analysis of test failures for releases",
			Capabilities: []string{LocalDBCapability},
			HandlerFunc:  s.jsonGetPayloadAnalysis,
		},
		{
			EndpointPath: "/api/payloads/test_failures",
			Description:  "Analysis of test failures in payloads",
			Capabilities: []string{LocalDBCapability},
			HandlerFunc:  s.jsonGetPayloadTestFailures,
		},
		{
			EndpointPath: "/api/payloads/diff",
			Description:  "Reports pull requests that differ between payloads",
			Capabilities: []string{LocalDBCapability},
			HandlerFunc:  s.jsonPayloadDiff,
		},
		{
			EndpointPath: "/api/feature_gates",
			Description:  "Reports feature gates and their test counts for a particular release",
			Capabilities: []string{LocalDBCapability},
			CacheTime:    4 * time.Hour,
			HandlerFunc:  s.jsonFeatureGates,
		},
		{
			EndpointPath: "/api/feature_gates/{feature_gate}",
			Description:  "Reports details and test links for a specific feature gate",
			Capabilities: []string{LocalDBCapability},
			CacheTime:    4 * time.Hour,
			HandlerFunc:  s.jsonFeatureGateDetail,
		},
	}

	for _, ep := range endpoints {
		fn := ep.HandlerFunc
		// Apply rate limiting first (innermost middleware)
		// This ensures cached responses bypass rate limiting
		if ep.RateLimitRequests > 0 && ep.RateLimitPeriod > 0 {
			fn = s.rateLimit(ep.EndpointPath, ep.RateLimitRequests, ep.RateLimitPeriod, fn)
		}
		// Apply caching second - wraps rate-limited handler
		// Cache hits return early without calling the rate-limited handler
		if ep.CacheTime > 0 {
			fn = s.cached(ep.CacheTime, fn)
		}
		// Apply capability checks last (outermost middleware)
		if len(ep.Capabilities) > 0 {
			fn = s.requireCapabilities(ep.Capabilities, fn)
		}

		// Register endpoint with proper HTTP methods
		route := router.HandleFunc(ep.EndpointPath, fn)
		if len(ep.Methods) > 0 {
			route.Methods(ep.Methods...)
		}
	}

	// Catch-all fallback: serve static files for any unmatched routes, or redirect to sippy-ng
	router.PathPrefix("/").HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Try to open the file from static filesystem (embedded FS keeps directory structure)
		filePath := "static" + r.URL.Path
		if _, err := s.static.Open(filePath); err != nil {
			// File doesn't exist in static, redirect to sippy-ng
			if r.URL.Path == "/" {
				http.Redirect(w, r, "/sippy-ng/", http.StatusMovedPermanently)
			} else {
				http.NotFound(w, r)
			}
			return
		}
		// File exists, rewrite path to include /static prefix and serve
		r.URL.Path = "/static" + r.URL.Path
		http.FileServer(http.FS(s.static)).ServeHTTP(w, r)
	})

	handler := s.delegation.withRequestIdentity(router)

	// Middleware for http metrics
	metricsMiddleware := middleware.New(middleware.Config{
		Recorder: metrics.NewRecorder(metrics.Config{
			DurationBuckets: []float64{.1, .25, .5, 1, 2.5, 5, 10, 30, 60, 120, 300},
		}),
	})
	handler = middlewarestd.Handler("", metricsMiddleware, handler)
	cors := handlers.CORS(
		handlers.AllowedOrigins([]string{s.corsAllowedOrigin}),
		handlers.AllowedMethods([]string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions}),
		handlers.AllowedHeaders([]string{"Content-Type", "X-Forwarded-User", "X-Forwarded-For", "X-Real-IP", "Authorization"}))
	return cors(handler)
}

// Serve starts the HTTP listener with the configured Sippy handler.
func (s *Server) Serve() {
	if mockAuthEnabled(os.Getenv) {
		log.WithField("mock_user", MockUser).
			Warn("mock authentication enabled; requests without X-Forwarded-User are attributed to the mock user")
	}

	// Store a pointer to the HTTP server for later retrieval.
	s.httpServer = &http.Server{
		Addr:              s.listenAddr,
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	log.Infof("Serving reports on %s ", s.listenAddr)

	// Handle graceful shutdown on SIGINT/SIGTERM so coverage data is flushed
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		sig := <-sigCh
		log.Infof("Received %s, shutting down server...", sig)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := s.httpServer.Shutdown(ctx); err != nil {
			log.WithError(err).Error("Error during server shutdown")
		}
	}()

	if err := s.httpServer.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		log.WithError(err).Error("Server exited")
	}
}

type statusCapturingResponseWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusCapturingResponseWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func logRequestHandler(h http.Handler) http.Handler {
	fn := func(w http.ResponseWriter, r *http.Request) {
		// add request context for any BQ queries that may be made
		bqCtx := bqlabel.RequestContext{
			User:    getUserForRequest(r),
			IP:      getRequestorIP(r),
			URIPath: r.URL.Path,
		}
		r = r.Clone(context.WithValue(r.Context(), sippybq.RequestContextKey, bqCtx))

		sw := &statusCapturingResponseWriter{ResponseWriter: w, status: http.StatusOK}
		start := time.Now()
		h.ServeHTTP(sw, r)
		log.WithFields(log.Fields{
			"uri":        r.URL.String(),
			"method":     r.Method,
			"status":     sw.status,
			"elapsed":    time.Since(start),
			"requestor":  bqCtx.IP,
			"user_agent": r.UserAgent(),
		}).Info("responded to request")
	}
	return http.HandlerFunc(fn)
}

func getRequestorIP(r *http.Request) string {
	xff := r.Header.Get("X-Forwarded-For")
	if xff != "" {
		// X-Forwarded-For may contain a list of IPs, the first one is the client's IP
		parts := strings.Split(xff, ",")
		clientIP := strings.TrimSpace(parts[0])
		if net.ParseIP(clientIP) != nil {
			return clientIP
		}
	}

	xri := r.Header.Get("X-Real-IP")
	if xri != "" && net.ParseIP(xri) != nil {
		return xri
	}

	remoteIP, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil && net.ParseIP(remoteIP) != nil {
		return remoteIP
	}

	return "unknown"
}

func (s *Server) cached(duration time.Duration, handler func(w http.ResponseWriter, r *http.Request)) func(http.ResponseWriter, *http.Request) {
	if s.cache == nil {
		log.Debugf("no cache configured, making live api call")
		return handler
	}

	return func(w http.ResponseWriter, r *http.Request) {
		content, err := s.cache.Get(context.TODO(), r.RequestURI, duration)
		if err != nil { // cache miss
			log.WithError(err).Debugf("cache miss: could not fetch data from cache for %q", r.RequestURI)
		} else if content != nil && respondFromCache(content, w, r) == nil { // cache hit
			return
		}
		recordResponse(s.cache, duration, w, r, handler)
	}
}

func respondFromCache(content []byte, w http.ResponseWriter, r *http.Request) error {
	apiResponse := cache.APIResponse{}
	if err := json.Unmarshal(content, &apiResponse); err != nil {
		log.WithError(err).Warningf("couldn't unmarshal api response")
		return err
	}
	log.Debugf("cache hit for %q", r.RequestURI)
	for k, v := range apiResponse.Headers {
		w.Header()[k] = v
	}
	w.Header().Set("X-Sippy-Cached", "true")
	w.WriteHeader(http.StatusOK)

	if _, err := w.Write(apiResponse.Response); err != nil {
		log.WithError(err).Debugf("error writing http response")
		return err
	}

	return nil
}

// cacheFillGrace bounds how long a cache-miss handler keeps running after its client disconnects.
// The public ingress drops requests with no response after 90 seconds, which cancels the request
// context. Letting the handler finish and populate the cache means a retry can be served from the
// cache instead of starting cold and timing out again.
const cacheFillGrace = 5 * time.Minute

// contextWithDisconnectGrace returns a context that carries parent's values but is canceled only
// once grace has elapsed after parent is done, or when the returned cancel function is called.
func contextWithDisconnectGrace(parent context.Context, grace time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.WithoutCancel(parent))
	stop := context.AfterFunc(parent, func() {
		timer := time.NewTimer(grace)
		defer timer.Stop()
		select {
		case <-ctx.Done():
		case <-timer.C:
			cancel()
		}
	})
	return ctx, func() {
		stop()
		cancel()
	}
}

func recordResponse(c cache.Cache, duration time.Duration, w http.ResponseWriter, r *http.Request, handler func(w http.ResponseWriter, r *http.Request)) {
	apiResponse := cache.APIResponse{}
	recorder := httptest.NewRecorder()
	ctx, cancel := contextWithDisconnectGrace(r.Context(), cacheFillGrace)
	defer cancel()
	handler(recorder, r.WithContext(ctx))
	apiResponse.Headers = w.Header()
	for k, v := range recorder.Result().Header {
		w.Header()[k] = v
	}
	w.WriteHeader(recorder.Code)
	content := recorder.Body.Bytes()
	apiResponse.Response = content

	// Only cache successful responses (2xx status codes)
	// Don't cache rate limit rejections or other errors
	if recorder.Code >= 200 && recorder.Code < 300 {
		log.Debugf("caching new page: %s for %s\n", r.RequestURI, duration)
		apiResponseBytes, err := json.Marshal(apiResponse)
		if err != nil {
			log.WithError(err).Warningf("couldn't marshal api response")
		}

		if err := c.Set(context.TODO(), r.RequestURI, apiResponseBytes, duration); err != nil {
			log.WithError(err).Warningf("could not cache page")
		}
	} else {
		log.Debugf("not caching error response (status %d) for %s\n", recorder.Code, r.RequestURI)
	}

	if _, err := w.Write(content); err != nil {
		log.WithError(err).Debugf("error writing http response")
	}
}

func (s *Server) GetHTTPServer() *http.Server {
	return s.httpServer
}
